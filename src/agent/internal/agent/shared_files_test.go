package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/lanaccess"
)

func postSharedFile(t *testing.T, handler http.Handler, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(part, content)
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/api/files", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestSharedFilesListingBeforeFirstUpload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	t.Setenv("AICO_SHARE_DIR", dir)
	t.Setenv("AICO_SHARE_ADDR", "")
	handler := (&Server{}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("initial listing: %d %s", response.Code, response.Body)
	}
	var listing struct {
		Files     []sharedFile `json:"files"`
		Available *int64       `json:"available_upload_bytes"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if listing.Files == nil || len(listing.Files) != 0 || listing.Available == nil || *listing.Available < 0 {
		t.Fatalf("expected empty listing with storage capacity: %s", response.Body)
	}
	if response := postSharedFile(t, handler, "first.txt", "first upload"); response.Code != http.StatusCreated {
		t.Fatalf("first upload: %d %s", response.Code, response.Body)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "first.txt")); err != nil || string(data) != "first upload" {
		t.Fatalf("first upload content: %q %v", data, err)
	}
}

func TestSharedFilesUploadDownloadAndHistory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	handler := (&Server{}).sharedFilesHandler()
	name, content := "报告 (final) #1.txt", "shared file bytes\n"
	response := postSharedFile(t, handler, name, content)
	if response.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", response.Code, response.Body)
	}
	var uploaded sharedFile
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.Path != filepath.Join(dir, name) || uploaded.Size != int64(len(content)) {
		t.Fatalf("metadata: %+v", uploaded)
	}
	duplicate := postSharedFile(t, handler, name, "second upload")
	var second sharedFile
	_ = json.Unmarshal(duplicate.Body.Bytes(), &second)
	if duplicate.Code != http.StatusCreated || second.Path == uploaded.Path {
		t.Fatalf("collision not preserved: %s", duplicate.Body)
	}
	original, _ := os.ReadFile(uploaded.Path)
	if string(original) != content {
		t.Fatal("original file overwritten")
	}

	longName := strings.Repeat("报", 78) + ".txt"
	if postSharedFile(t, handler, longName, "one").Code != 201 {
		t.Fatal("long filename rejected")
	}
	longDuplicate := postSharedFile(t, handler, longName, "two")
	var longFile sharedFile
	_ = json.Unmarshal(longDuplicate.Body.Bytes(), &longFile)
	if longDuplicate.Code != 201 {
		t.Fatal("long duplicate failed")
	}
	if _, err := sharedFileMetadata(longFile.Path); err != nil {
		t.Fatalf("renamed long filename unavailable: %v", err)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		request := httptest.NewRequest(method, uploaded.DownloadURL, nil)
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 200 || !strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") {
			t.Fatalf("download: %d %v", response.Code, response.Header())
		}
		if method == http.MethodGet && response.Body.String() != content {
			t.Fatal("download content differs")
		}
		if method == http.MethodHead && response.Body.Len() != 0 {
			t.Fatal("HEAD returned a body")
		}
	}
	request := httptest.NewRequest(http.MethodGet, uploaded.DownloadURL, nil)
	request.Header.Set("Range", "bytes=0-5")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusPartialContent || response.Body.String() != content[:6] {
		t.Fatalf("range: %d %s", response.Code, response.Body)
	}

	if uploaded.SharedBy != sharedByUser {
		t.Fatalf("upload source = %q, want user", uploaded.SharedBy)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-output.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	listing, err := listSharedFiles("")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, entry := range listing {
		sources[entry.Name] = entry.SharedBy
	}
	if sources[name] != sharedByUser || sources["agent-output.txt"] != sharedByAico || len(listing) != 5 {
		t.Fatalf("listing sources = %v (manifest must stay hidden)", sources)
	}
	deleteRequest := httptest.NewRequest(http.MethodDelete, "/api/files?path="+url.QueryEscape(name), nil)
	deleteResponse := httptest.NewRecorder()
	handler.ServeHTTP(deleteResponse, deleteRequest)
	if deleteResponse.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", deleteResponse.Code)
	}
	if err := os.WriteFile(uploaded.Path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if listing, _ = listSharedFiles(""); sharedFileSourceByName(listing, name) != sharedByAico {
		t.Fatal("a file written after deleting an upload kept the user label")
	}

	input, history, err := (&Server{}).resolveRequestInput(ChatRequest{Attachments: []MessageAttachment{{Kind: "file", Path: uploaded.Path, Name: "forged", MIMEType: "image/png", Size: 999}}})
	if err != nil {
		t.Fatal(err)
	}
	if history[0].Name != name || history[0].DownloadURL != uploaded.DownloadURL || input.Attachments[0].Path != uploaded.Path || len(input.Attachments[0].Data) != 0 {
		t.Fatalf("file input: %+v %+v", input, history)
	}
	stored := userMessageFromInput(nil, input.InputText, input.Attachments)
	if !strings.Contains(stored.Content, uploaded.Path) || len(stored.Attachments) != 0 {
		t.Fatalf("provider input: %+v", stored)
	}
	encoded, _ := json.Marshal(stored)
	var restored messages.Message
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	projected, ok := webMessageFromContextMessage(restored, "backend")
	if !ok || len(projected.Attachments) != 1 || projected.Attachments[0].DownloadURL != uploaded.DownloadURL {
		t.Fatalf("history lost shared file: %+v", projected)
	}
}

func TestChatImagesAreSavedAsSharedUploads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "photo.png"), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	png := []byte("png bytes")
	input, history, err := (&Server{}).resolveRequestInput(ChatRequest{Message: "look", Attachments: []MessageAttachment{
		{Kind: AttachmentKindImage, Name: "photo.png", MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString(png)},
		{Kind: AttachmentKindImage, Name: "../.hidden", MIMEType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(png)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for i, attachment := range input.Attachments {
		// The image still reaches the model as visual input, and its
		// shared copy is a new file next to, not over, the existing one.
		rel, err := sharedRelativePath(attachment.Path)
		if err != nil || len(attachment.Data) == 0 || rel == "photo.png" || filepath.Ext(rel) == "" || strings.HasPrefix(rel, ".") {
			t.Fatalf("attachment %d: %+v (%v)", i, attachment, err)
		}
		if data, _ := os.ReadFile(attachment.Path); string(data) != string(png) {
			t.Fatalf("shared copy %s = %q", rel, data)
		}
		if history[i].DownloadURL != sharedURLPath(rel) {
			t.Fatalf("history %d: %+v", i, history[i])
		}
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "photo.png")); string(data) != "existing" {
		t.Fatal("chat image replaced an existing shared file")
	}
	listing, _ := listSharedFiles(chatImagesDir)
	for _, attachment := range input.Attachments {
		if source := sharedFileSourceByName(listing, filepath.Base(attachment.Path)); source != sharedByUser {
			t.Fatalf("%s shared_by = %q", attachment.Path, source)
		}
	}
	if !strings.Contains(userMessageFromInput(nil, input.InputText, input.Attachments).Content, input.Attachments[0].Path) {
		t.Fatal("the model is not told where the shared copy is")
	}
}

// Realtime chat accepts the same attachments as Classic chat: the session gets
// the image with its saved path, and the user message keeps it.
func TestRealtimeChatForwardsAttachments(t *testing.T) {
	for _, target := range []string{"/api/chat", "/api/chat?stream=1"} {
		t.Run(target, func(t *testing.T) {
			t.Setenv("AICO_SHARE_DIR", t.TempDir())
			server := newHistoryPageTestServer(t, 0)
			server.pendingResults = map[string]*chatPendingResult{}
			requests := make(chan RealtimeChatRequest, 1)
			server.SetRealtimeChatHandler(func(_ context.Context, req RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
				requests <- req
				events := make(chan RealtimeChatEvent, 1)
				events <- RealtimeChatEvent{Type: RealtimeChatEventDone, Response: "a cat"}
				close(events)
				return events, nil
			})
			body, _ := json.Marshal(ChatRequest{RequestID: "photo", Attachments: []MessageAttachment{
				{Kind: AttachmentKindImage, Name: "photo.png", MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("png"))},
			}})
			rec := httptest.NewRecorder()
			server.handleChat(rec, httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body)
			}
			select {
			case req := <-requests:
				if req.Message == "" || len(req.Attachments) != 1 || string(req.Attachments[0].Data) != "png" || req.Attachments[0].Path == "" {
					t.Fatalf("realtime request = %+v", req)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the message did not reach the realtime session")
			}
			store := server.rawConversation()
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.messages) == 0 || len(store.messages[0].Attachments) != 1 || store.messages[0].Attachments[0].DownloadURL == "" {
				t.Fatalf("the user message lost its image: %+v", store.messages)
			}
		})
	}
}

func TestRealtimeChatMixedAttachments(t *testing.T) {
	photo := InputAttachment{Kind: AttachmentKindImage, Path: "/share/photo.jpg", Data: []byte("jpeg")}
	report := InputAttachment{Kind: "file", Path: "/share/report.csv"}
	text, images := RealtimeChatInput("Compare them", []InputAttachment{photo, report}, true)
	_, note, ok := strings.Cut(text, "\n\n[")
	if len(images) != 1 || !ok || !strings.Contains(note, report.Path) || strings.Contains(note, photo.Path) {
		t.Fatalf("images = %v, prompt = %q", images, text)
	}
}

func TestRealtimeChatRejectsInlineFiles(t *testing.T) {
	t.Setenv("AICO_SHARE_DIR", t.TempDir())
	server := newHistoryPageTestServer(t, 0)
	server.SetRealtimeChatHandler(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
		t.Error("an inline file reached the realtime session")
		return nil, io.EOF
	})
	body, _ := json.Marshal(ChatRequest{Message: "summarize", Attachments: []MessageAttachment{
		{Kind: "file", Name: "report.csv", MIMEType: "text/csv", Data: base64.StdEncoding.EncodeToString([]byte("a,b"))},
	}})
	rec := httptest.NewRecorder()
	server.handleChat(rec, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "/api/files") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
}

func TestSharedImageName(t *testing.T) {
	for _, tc := range []struct{ name, mimeType, want string }{
		{"diagram", "image/svg+xml", "diagram.svg"},
		{"photo", "image/avif", "photo.avif"},
		{"scan", "image/tiff", "scan.tiff"},
		{"scan.TIF", "image/tiff", "scan.TIF"},
		{"shot.jpeg", "image/png", "shot.jpeg"},
		{"notes.txt", "image/jpeg; charset=binary", "notes.txt.jpg"},
		{"mystery", "image/x-unknown", "mystery.png"},
		{"../.hidden", "image/gif", "_.hidden.gif"},
		{"", "image/webp", "image.webp"},
	} {
		if got := sharedImageName(tc.name, tc.mimeType); got != tc.want {
			t.Errorf("sharedImageName(%q, %q) = %q, want %q", tc.name, tc.mimeType, got, tc.want)
		}
	}
}

func TestSharedFilesExternalOutputsAndConfinement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	if err := os.Mkdir(filepath.Join(dir, "outputs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outputs", "report.pdf"), []byte("generated"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0600)
	if err := os.Symlink(outside, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, ".upload-incomplete"), []byte("partial"), 0600)
	handler := (&Server{}).sharedFilesHandler()
	for _, route := range []string{"/share/outputs/report.pdf", "/api/files?path=outputs", "/share/outputs/"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code != 200 {
			t.Fatalf("external output route %s: %d", route, response.Code)
		}
	}
	for _, rel := range []string{"escape.txt", ".upload-incomplete", "outputs/../../private.txt", "outputs\\report.pdf"} {
		if _, err := sharedFileMetadata(dir + "/" + rel); err == nil {
			t.Fatalf("accepted invalid attachment %q", rel)
		}
	}
	for _, route := range []string{"/share/escape.txt", "/share/.upload-incomplete", "/share/%2e%2e/private.txt", "/share/outputs%2f..%2f..%2fprivate.txt"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code == 200 || strings.Contains(response.Body.String(), "secret") {
			t.Fatalf("exposed %s: %d", route, response.Code)
		}
	}
	for _, name := range []string{"../escape.txt", ".hidden", "folder/file.txt", "folder\\file.txt"} {
		if response := postSharedFile(t, handler, name, "bad"); response.Code != http.StatusBadRequest {
			t.Fatalf("accepted filename %q: %d", name, response.Code)
		}
	}
	entries, err := listSharedFiles("")
	if err != nil || len(entries) != 1 || entries[0].Kind != "directory" {
		t.Fatalf("listing exposed hidden files or links: %+v %v", entries, err)
	}
}

func TestSharedFilesRejectIncompleteAndOversizedUploads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	// Exercise the same streaming handler with a small limit so this regression
	// test does not need a 100 MiB disk allocation.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { uploadSharedFileWithLimit(w, r, 16) })
	response := postSharedFile(t, handler, "large.txt", strings.Repeat("x", 17))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: %d", response.Code)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", "partial.txt")
	_, _ = part.Write([]byte("partial"))
	request := httptest.NewRequest(http.MethodPost, "/api/files", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("incomplete: %d", response.Code)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("failed upload left files: %v", entries)
	}
}

func TestSharedFilesRejectCrossOriginBrowserUploads(t *testing.T) {
	t.Setenv("AICO_SHARE_DIR", t.TempDir())
	handler := (&Server{}).sharedFilesHandler()
	for _, origin := range []string{"https://untrusted.example", "null"} {
		request := httptest.NewRequest(http.MethodPost, "http://board:8080/api/files", strings.NewReader("ignored"))
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden || response.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("cross-origin upload permitted: %d", response.Code)
		}
	}
}

func TestSharedFilesListenerFailureKeepsMainServerAvailable(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	t.Setenv("AICO_SHARE_DIR", t.TempDir())
	t.Setenv("AICO_SHARE_ADDR", occupied.Addr().String())
	server := &Server{addr: "127.0.0.1:0", eventBroadcaster: NewEventBroadcaster()}
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Start() }()
	var address string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		server.httpMu.Lock()
		if server.httpListener != nil {
			address = server.httpListener.Addr().String()
		}
		server.httpMu.Unlock()
		if address != "" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Agent exited on share bind failure: %v", err)
		default:
		}
		time.Sleep(time.Millisecond)
	}
	if address == "" {
		t.Fatal("main listener never started")
	}
	response, err := http.Get("http://" + address + "/api/files")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("main file routes unavailable: %d", response.StatusCode)
	}
	server.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown timed out")
	}
}

func TestSharedFilesListenerHonorsLANGuard(t *testing.T) {
	shareDir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", shareDir)
	t.Setenv("AICO_SHARE_ADDR", "127.0.0.1:0")
	if err := os.WriteFile(filepath.Join(shareDir, "report.txt"), []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	state := lanaccess.NewState(filepath.Join(stateDir, "enabled"), filepath.Join(stateDir, "password"), filepath.Join(stateDir, "secret"))
	server := &Server{addr: "127.0.0.1:0", eventBroadcaster: NewEventBroadcaster()}
	server.EnableLANGuard(state, USBIngress{})
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Start() }()
	var handler http.Handler
	var mainHandler http.Handler
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		server.httpMu.Lock()
		if server.shareServer != nil {
			handler = server.shareServer.Handler
			mainHandler = server.httpServer.Handler
		}
		server.httpMu.Unlock()
		if handler != nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Agent exited before shared listener started: %v", err)
		default:
		}
		time.Sleep(time.Millisecond)
	}
	if handler == nil {
		t.Fatal("shared listener never started")
	}
	request := httptest.NewRequest(http.MethodGet, "http://192.168.1.1:8000/share/report.txt", nil)
	request.RemoteAddr = "192.168.1.2:12345"
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.1"), Port: 8000}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("LAN request bypassed guard: %d", response.Code)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request.WithContext(lanaccess.WithUSB(request.Context(), true)))
	if response.Code != http.StatusOK || response.Body.String() != "report" {
		t.Fatalf("USB request rejected: %d %s", response.Code, response.Body.String())
	}
	if err := state.SetPassword("shared-files-test-password"); err != nil {
		t.Fatal(err)
	}
	if err := state.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated LAN request accepted: %d", response.Code)
	}
	login := httptest.NewRequest(http.MethodPost, "http://192.168.1.1:8000"+lanaccess.LoginAPI, strings.NewReader(`{"password":"shared-files-test-password"}`)).WithContext(request.Context())
	login.RemoteAddr = request.RemoteAddr
	login.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	mainHandler.ServeHTTP(response, login)
	var session struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil || response.Code != http.StatusOK || session.Token == "" {
		t.Fatalf("login failed: status=%d err=%v", response.Code, err)
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("login did not set the session cookie")
	}
	// A login on 8080 must authorize every file route on both ports. Invalid
	// credentials must be rejected before serving bytes or persisting uploads.
	for port, guarded := range map[string]http.Handler{"8080": mainHandler, "8000": handler} {
		for _, route := range []struct {
			method, path string
			status       int
		}{{http.MethodGet, "/api/files", 200}, {http.MethodGet, "/share/", 200}, {http.MethodGet, "/share/report.txt", 200}, {http.MethodHead, "/share/report.txt", 200}, {http.MethodPost, "/api/files", 201}} {
			for _, credential := range []string{"none", "invalid", "cookie", "bearer"} {
				t.Run(port+"/"+route.method+route.path+"/"+credential, func(t *testing.T) {
					var body bytes.Buffer
					writer := multipart.NewWriter(&body)
					if route.method == http.MethodPost {
						part, _ := writer.CreateFormFile("file", "upload.txt")
						_, _ = part.Write([]byte("uploaded"))
						_ = writer.Close()
					}
					r := httptest.NewRequest(route.method, "http://192.168.1.1:"+port+route.path, &body).WithContext(request.Context())
					r.RemoteAddr = request.RemoteAddr
					r.Header.Set("Content-Type", writer.FormDataContentType())
					switch credential {
					case "invalid":
						r.Header.Set("Authorization", "Bearer invalid-session")
					case "cookie":
						r.AddCookie(cookies[0])
					case "bearer":
						r.Header.Set("Authorization", "Bearer "+session.Token)
					}
					w := httptest.NewRecorder()
					guarded.ServeHTTP(w, r)
					want := route.status
					if credential == "none" || credential == "invalid" {
						want = http.StatusUnauthorized
					}
					if w.Code != want {
						t.Fatalf("status=%d, want %d", w.Code, want)
					}
				})
			}
		}
	}
	if err := state.SetPassword("replacement-test-password"); err != nil {
		t.Fatal(err)
	}
	for port, guarded := range map[string]http.Handler{"8080": mainHandler, "8000": handler} {
		for _, credential := range []string{"cookie", "bearer"} {
			t.Run(port+"/revoked-"+credential, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, "http://192.168.1.1:"+port+"/share/report.txt", nil).WithContext(request.Context())
				r.RemoteAddr = request.RemoteAddr
				if credential == "cookie" {
					r.AddCookie(cookies[0])
				} else {
					r.Header.Set("Authorization", "Bearer "+session.Token)
				}
				w := httptest.NewRecorder()
				guarded.ServeHTTP(w, r)
				if w.Code != http.StatusUnauthorized {
					t.Fatalf("revoked session accepted: %d", w.Code)
				}
			})
		}
	}
	server.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown timed out")
	}
}

func TestSharedFilesDelete(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	write := func(rel, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("报告 (final).txt", "x")
	write("outputs/report.pdf", "x")
	write(".upload-partial", "x")
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	handler := (&Server{}).sharedFilesHandler()
	del := func(path, origin string) int {
		request := httptest.NewRequest(http.MethodDelete, "http://board:8080/api/files?path="+url.QueryEscape(path), nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	exists := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(dir, rel))
		return err == nil
	}

	cases := []struct {
		name, path, origin string
		want               int
		stays              string
	}{
		{"cross-origin browser", "报告 (final).txt", "https://untrusted.example", http.StatusForbidden, "报告 (final).txt"},
		{"root", "", "", http.StatusBadRequest, "outputs"},
		{"non-empty folder", "outputs", "", http.StatusConflict, "outputs/report.pdf"},
		{"hidden entry", ".upload-partial", "", http.StatusNotFound, ".upload-partial"},
		{"symlink to a file outside", "escape.txt", "", http.StatusNotFound, "escape.txt"},
		{"through a symlinked folder", "linkdir/private.txt", "", http.StatusNotFound, "linkdir"},
		{"traversal", "outputs/../../private.txt", "", http.StatusNotFound, "outputs"},
		{"missing", "nope.txt", "", http.StatusNotFound, ""},
		{"same-origin browser file", "报告 (final).txt", "http://board:8080", http.StatusNoContent, ""},
		{"nested file", "outputs/report.pdf", "", http.StatusNoContent, ""},
		{"emptied folder", "outputs", "", http.StatusNoContent, ""},
		{"empty folder, trailing slash", "empty/", "", http.StatusNoContent, ""},
	}
	for _, tc := range cases {
		if got := del(tc.path, tc.origin); got != tc.want {
			t.Fatalf("%s: DELETE %q = %d, want %d", tc.name, tc.path, got, tc.want)
		}
		if tc.stays != "" && !exists(tc.stays) {
			t.Fatalf("%s: %q was removed", tc.name, tc.stays)
		}
	}
	for _, gone := range []string{"报告 (final).txt", "outputs", "empty"} {
		if exists(gone) {
			t.Fatalf("%q still exists after delete", gone)
		}
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "secret" {
		t.Fatalf("file outside the shared root changed: %q %v", data, err)
	}
}

func TestSharedFilesDeleteStaysInValidatedFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	for _, rel := range []string{"outputs/report.pdf", "archive/report.pdf"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(rel), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// After validation, outputs moves away and a link to archive takes its name.
	sharedRemoveHook = func() {
		if err := os.Rename(filepath.Join(dir, "outputs"), filepath.Join(dir, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("archive", filepath.Join(dir, "outputs")); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { sharedRemoveHook = nil })
	request := httptest.NewRequest(http.MethodDelete, "http://board:8080/api/files?path=outputs/report.pdf", nil)
	response := httptest.NewRecorder()
	(&Server{}).sharedFilesHandler().ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want %d", response.Code, http.StatusNoContent)
	}
	if info, err := os.Lstat(filepath.Join(dir, "outputs")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("folder swap did not run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "archive", "report.pdf")); err != nil {
		t.Fatalf("file in the swapped-in folder was removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "moved", "report.pdf")); !os.IsNotExist(err) {
		t.Fatalf("validated file still exists: %v", err)
	}
}

func sharedFileSourceByName(files []sharedFile, name string) string {
	for _, file := range files {
		if file.Name == name {
			return file.SharedBy
		}
	}
	return ""
}

// A same-name upload that arrives while a delete is removing the file keeps
// its "shared by user" record once both finish.
func TestSharedFilesDeleteKeepsRecordOfSameNameUpload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	handler := (&Server{}).sharedFilesHandler()
	if response := postSharedFile(t, handler, "report.txt", "old"); response.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", response.Code, response.Body)
	}
	// While the delete holds the lock, between validating report.txt and
	// removing it, a same-name upload reaches the point where it publishes.
	uploaded := make(chan *httptest.ResponseRecorder)
	publishing := make(chan struct{})
	sharedPublishHook = func() { close(publishing) }
	sharedRemoveHook = func() {
		sharedRemoveHook = nil
		go func() { uploaded <- postSharedFile(t, handler, "report.txt", "new") }()
		<-publishing
	}
	t.Cleanup(func() { sharedRemoveHook, sharedPublishHook = nil, nil })
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/files?path=report.txt", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", response.Code)
	}
	if upload := <-uploaded; upload.Code != http.StatusCreated {
		t.Fatalf("second upload: %d %s", upload.Code, upload.Body)
	}
	listing, err := listSharedFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if got := sharedFileSourceByName(listing, "report.txt"); got != sharedByUser {
		t.Fatalf("re-uploaded report.txt shared_by = %q, want user", got)
	}
}

// Unknown lengths and concurrent disk consumers must not fill the reserved space.
func TestSharedFilesStorageBudgetAndDeclaredSize(t *testing.T) {
	for _, tc := range []struct {
		name, declared string
		free           int64
		consume        bool
		inspectErrorAt int
		want           int
	}{
		{name: "known too large for disk", declared: "8", free: 7, want: 507},
		{name: "unknown length disk full", free: 7, want: 507},
		{name: "space consumed after preflight", declared: "8", free: 8, consume: true, want: 507},
		{name: "inspection fails during preflight", declared: "8", free: 8, inspectErrorAt: 1, want: 503},
		{name: "inspection fails during copy", declared: "8", free: 8, inspectErrorAt: 2, want: 503},
		{name: "size mismatch", declared: "7", free: 100, want: 400},
		{name: "invalid size", declared: "-2", free: 100, want: 400},
		{name: "advertised limit", declared: "17", free: 100, want: 413},
		{name: "exact budget", declared: "8", free: 8, want: 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AICO_SHARE_DIR", dir)
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			part, _ := form.CreateFormFile("file", "report.txt")
			io.WriteString(part, "12345678")
			form.Close()
			request := httptest.NewRequest(http.MethodPost, "/api/files", &body)
			request.Header.Set("Content-Type", form.FormDataContentType())
			if tc.declared != "" {
				request.Header.Set("X-Aico-File-Size", tc.declared)
			}
			calls := 0
			space := func() (int64, error) {
				calls++
				if calls == tc.inspectErrorAt {
					return 0, syscall.EIO
				}
				if tc.consume && calls > 1 {
					return 0, nil
				}
				return tc.free, nil
			}
			response := httptest.NewRecorder()
			uploadSharedFileWithStorage(response, request, 16, space)
			if response.Code != tc.want {
				t.Fatalf("status=%d body=%s", response.Code, response.Body)
			}
			entries, _ := os.ReadDir(dir)
			if tc.want != 201 && len(entries) != 0 {
				t.Fatalf("failed upload left files: %v", entries)
			}
		})
	}
}

// A generated multipart stream exercises the production handler above the old
// cap without first allocating either the file or the multipart body in RAM.
func TestSharedFilesLargeStreamingUpload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	const size = 101 << 20
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	sent := make(chan error, 1)
	expected := sha256.New()
	go func() {
		part, err := form.CreateFormFile("file", "large.pdf")
		if err == nil {
			chunk := bytes.Repeat([]byte("a"), 256<<10)
			for remaining := int64(size); remaining > 0 && err == nil; {
				count := min(int64(len(chunk)), remaining)
				_, err = part.Write(chunk[:count])
				expected.Write(chunk[:count])
				remaining -= count
			}
		}
		if err == nil {
			err = form.Close()
		}
		writer.CloseWithError(err)
		sent <- err
	}()
	defer reader.Close()
	request := httptest.NewRequest(http.MethodPost, "/api/files", reader)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("X-Aico-File-Size", strconv.Itoa(size))
	response := httptest.NewRecorder()
	(&Server{}).sharedFilesHandler().ServeHTTP(response, request)
	reader.Close()
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if response.Code != 201 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	source, err := os.Open(filepath.Join(dir, "large.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	actual := sha256.New()
	copied, err := io.Copy(actual, source)
	if err != nil || copied != size || !bytes.Equal(actual.Sum(nil), expected.Sum(nil)) {
		t.Fatalf("stream corrupted: size=%d err=%v", copied, err)
	}
}

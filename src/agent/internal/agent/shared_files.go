package agent

import (
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const maxSharedFileBytes int64 = 1 << 30
const sharedStorageReserveBytes int64 = 128 << 20
const sharedUploadTimeout = 30 * time.Minute

var errSharedStorageFull = errors.New("shared storage has insufficient free space")
var errSharedStorageInspection = errors.New("cannot inspect shared storage")
var sharedStorageWriteMu sync.Mutex

// Recheck free space while writing, including clients that did not declare a size.
// Serialize each bounded write with its check so concurrent API uploads cannot
// spend the same free bytes. Other processes can still consume space; ENOSPC
// is handled as a storage failure and the unpublished file is removed.
type sharedStorageWriter struct {
	writer    io.Writer
	available func() (int64, error)
}

func (s sharedStorageWriter) Write(data []byte) (int, error) {
	sharedStorageWriteMu.Lock()
	defer sharedStorageWriteMu.Unlock()
	available, err := s.available()
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errSharedStorageInspection, err)
	}
	if int64(len(data)) > available {
		return 0, errSharedStorageFull
	}
	return s.writer.Write(data)
}

func sharedUploadAvailable() (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(sharedFilesDir(), &stat); err != nil {
		return 0, err
	}
	available := int64(stat.Bavail)*int64(stat.Bsize) - sharedStorageReserveBytes
	if available < 0 {
		available = 0
	}
	return available, nil
}

// The device mounts persistent userdata here; tests and desktop runs may override it.
func sharedFilesDir() string {
	if dir := os.Getenv("AICO_SHARE_DIR"); filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return "/share"
}

type sharedFile struct {
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Size        int64     `json:"size"`
	MIMEType    string    `json:"mime_type,omitempty"`
	DownloadURL string    `json:"download_url,omitempty"`
	Modified    time.Time `json:"modified"`
	// SharedBy is "user" for uploads and "aico" for files the Agent wrote.
	SharedBy string `json:"shared_by,omitempty"`
}

func validSharedName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && len(name) <= 240 &&
		!strings.ContainsAny(name, "/\\") && !strings.ContainsFunc(name, unicode.IsControl)
}

func validSharedRelative(name string) bool {
	if name == "" {
		return true
	}
	for _, part := range strings.Split(name, "/") {
		if !validSharedName(part) {
			return false
		}
	}
	return true
}

func sharedRelativePath(filename string) (string, error) {
	prefix := sharedFilesDir() + string(filepath.Separator)
	if !strings.HasPrefix(filename, prefix) {
		return "", fmt.Errorf("file must be inside %s", sharedFilesDir())
	}
	rel := strings.TrimPrefix(filename, prefix)
	if rel == "" || !validSharedRelative(rel) {
		return "", fmt.Errorf("invalid shared file path")
	}
	return rel, nil
}

func sharedDownloadURL(filename string) string {
	rel, err := sharedRelativePath(filename)
	if err != nil {
		return ""
	}
	return sharedURLPath(rel)
}

func sharedURLPath(rel string) string {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "/share/" + strings.Join(parts, "/")
}

func sharedCollisionName(name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	// Keep the result inside both the upload and filesystem filename limits.
	if len(ext) > 32 {
		ext = ""
		stem = name
	}
	maxStem := 240 - 9 - len(ext)
	if len(stem) > maxStem {
		stem = stem[:maxStem]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
	}
	return stem + "-" + uuid.NewString()[:8] + ext
}

func sharedFileInfo(rel string, info os.FileInfo) sharedFile {
	item := sharedFile{Kind: "file", Name: info.Name(), Path: filepath.Join(sharedFilesDir(), rel), Size: info.Size(), Modified: info.ModTime()}
	if info.IsDir() {
		item.Kind = "directory"
		return item
	}
	item.MIMEType = mime.TypeByExtension(filepath.Ext(info.Name()))
	if item.MIMEType == "" {
		item.MIMEType = "application/octet-stream"
	}
	item.DownloadURL = sharedDownloadURL(item.Path)
	return item
}

func openSharedFile(root *os.Root, rel string) (*os.File, error) {
	return openSharedFileWithFlags(root, rel, os.O_RDONLY)
}

// os.Root confines resolution even if another process swaps a path for a symlink.
// Reject symlinks as well so only explicitly shared regular files are exposed.
func openSharedFileWithFlags(root *os.Root, rel string, flags int) (*os.File, error) {
	if rel == "" {
		return root.Open(".")
	}
	if !validSharedRelative(rel) {
		return nil, os.ErrNotExist
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		info, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return nil, os.ErrNotExist
		}
	}
	return root.OpenFile(rel, flags, 0)
}

func sharedFileMetadata(filename string) (sharedFile, error) {
	rel, err := sharedRelativePath(filename)
	if err != nil {
		return sharedFile{}, err
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		return sharedFile{}, err
	}
	defer root.Close()
	file, err := openSharedFile(root, rel)
	if err != nil {
		return sharedFile{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return sharedFile{}, err
	}
	if !info.Mode().IsRegular() {
		return sharedFile{}, fmt.Errorf("attachment must be a regular file")
	}
	return sharedFileInfo(rel, info), nil
}

func (s *Server) sharedFilesHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/files", s.handleSharedFiles)
	mux.HandleFunc("/share/", s.handleSharedDownload)
	return mux
}

func sharedFileHeaders(w http.ResponseWriter, r *http.Request) bool {
	// Web transfers use the current origin; native clients do not send Origin.
	// Reject cross-origin browser writes: multipart POST can skip preflight,
	// and DELETE gets the same check rather than relying on CORS alone.
	if r.Method == http.MethodPost || r.Method == http.MethodDelete {
		origin := r.Header.Get("Origin")
		parsed, err := url.Parse(origin)
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" || (origin != "" && (err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host != r.Host)) {
			http.Error(w, "Cross-origin writes are not allowed", http.StatusForbidden)
			return true
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

func (s *Server) handleSharedFiles(w http.ResponseWriter, r *http.Request) {
	if sharedFileHeaders(w, r) {
		return
	}
	switch r.Method {
	case http.MethodPost:
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(sharedUploadTimeout))
		uploadSharedFile(w, r)
	case http.MethodGet:
		if err := os.MkdirAll(sharedFilesDir(), 0755); err != nil {
			http.Error(w, "Shared storage unavailable", http.StatusServiceUnavailable)
			return
		}
		entries, err := listSharedFiles(r.URL.Query().Get("path"))
		if err != nil {
			http.Error(w, "Shared directory unavailable", http.StatusNotFound)
			return
		}
		available, err := sharedUploadAvailable()
		if err != nil {
			http.Error(w, "Cannot inspect shared storage", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"files": entries, "max_upload_bytes": maxSharedFileBytes,
			"available_upload_bytes": available, "reserved_storage_bytes": sharedStorageReserveBytes})
	case http.MethodDelete:
		deleteSharedFile(w, r, r.URL.Query().Get("path"))
	default:
		w.Header().Set("Allow", "GET, POST, DELETE, OPTIONS")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func uploadSharedFile(w http.ResponseWriter, r *http.Request) {
	uploadSharedFileWithLimit(w, r, maxSharedFileBytes)
}

func uploadSharedFileWithLimit(w http.ResponseWriter, r *http.Request, limit int64) {
	uploadSharedFileWithStorage(w, r, limit, sharedUploadAvailable)
}

func uploadSharedFileWithStorage(w http.ResponseWriter, r *http.Request, limit int64, available func() (int64, error)) {
	r.Body = http.MaxBytesReader(w, r.Body, limit+(1<<20))
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "Expected multipart/form-data with one file field", http.StatusBadRequest)
		return
	}
	part, err := reader.NextPart()
	if err != nil {
		http.Error(w, "Missing file", http.StatusBadRequest)
		return
	}
	// FileName() strips directory components, so validate the original header too.
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	name := params["filename"]
	if err != nil || part.FormName() != "file" || !validSharedName(name) {
		http.Error(w, "Invalid file name or field (expected file)", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(sharedFilesDir(), 0755); err != nil {
		http.Error(w, "Shared storage unavailable", http.StatusServiceUnavailable)
		return
	}
	declared := int64(-1)
	if header := r.Header.Get("X-Aico-File-Size"); header != "" {
		declared, err = strconv.ParseInt(header, 10, 64)
		if err != nil || declared < 0 {
			http.Error(w, "Invalid file size", http.StatusBadRequest)
			return
		}
		if declared > limit {
			http.Error(w, fmt.Sprintf("File exceeds upload limit (%d bytes)", limit), http.StatusRequestEntityTooLarge)
			return
		}
	}
	free, err := available()
	if err != nil {
		http.Error(w, "Cannot inspect shared storage", http.StatusServiceUnavailable)
		return
	}
	if free <= 0 || declared > free {
		http.Error(w, "Not enough shared storage; delete files and try again", http.StatusInsufficientStorage)
		return
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		http.Error(w, "Shared storage unavailable", http.StatusServiceUnavailable)
		return
	}
	defer root.Close()
	temp := ".upload-" + uuid.NewString()
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		http.Error(w, "Cannot create upload", http.StatusInsufficientStorage)
		return
	}
	defer root.Remove(temp)
	defer file.Close()
	size, err := io.CopyBuffer(sharedStorageWriter{writer: file, available: available}, io.LimitReader(part, limit+1), make([]byte, 256<<10))
	var limitErr *http.MaxBytesError
	if size > limit || errors.As(err, &limitErr) {
		http.Error(w, fmt.Sprintf("File exceeds upload limit (%d bytes)", limit), http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, errSharedStorageInspection) {
		http.Error(w, "Cannot inspect shared storage", http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, errSharedStorageFull) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		http.Error(w, "Not enough shared storage; delete files and try again", http.StatusInsufficientStorage)
		return
	}
	if err != nil {
		http.Error(w, "Upload failed", http.StatusBadRequest)
		return
	}
	if declared >= 0 && size != declared {
		http.Error(w, "File size changed during upload", http.StatusBadRequest)
		return
	}
	if _, err := reader.NextPart(); err != io.EOF {
		http.Error(w, "Upload exactly one file per request", http.StatusBadRequest)
		return
	}
	if err := file.Sync(); err != nil {
		http.Error(w, "Cannot persist upload", http.StatusInsufficientStorage)
		return
	}
	if err := file.Close(); err != nil {
		http.Error(w, "Cannot persist upload", http.StatusInsufficientStorage)
		return
	}
	published, err := publishSharedUpload(root, temp, name)
	if err != nil {
		http.Error(w, "Cannot publish upload", http.StatusInsufficientStorage)
		return
	}
	info, err := root.Stat(published)
	if err != nil {
		http.Error(w, "Cannot inspect upload", http.StatusInternalServerError)
		return
	}
	item := sharedFileInfo(published, info)
	item.SharedBy = sharedByUser
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, item)
}

// publishSharedUpload links the completed temporary file to name, or to a
// suffixed name when name is taken, and records it as shared by the user.
// Link publishes the file atomically and never replaces an existing file.
// Publishing and recording the name happen under one lock with deletes.
func publishSharedUpload(root *os.Root, temp, name string) (string, error) {
	if sharedPublishHook != nil {
		sharedPublishHook()
	}
	sharedUploadsMu.Lock()
	defer sharedUploadsMu.Unlock()
	published := name
	for attempts := 0; ; attempts++ {
		err := root.Link(temp, published)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || attempts >= 8 {
			return "", err
		}
		published = sharedCollisionName(name)
	}
	recordSharedUploadLocked(root, published)
	return published, nil
}

// saveSharedUpload stores data as a file the user shared, as an upload through
// POST /api/files would. Chat images use it so they appear in /share too.
func saveSharedUpload(name string, data []byte) (sharedFile, error) {
	if !validSharedName(name) {
		return sharedFile{}, fmt.Errorf("invalid shared file name")
	}
	if int64(len(data)) > maxSharedFileBytes {
		return sharedFile{}, fmt.Errorf("file exceeds the shared file limit")
	}
	if err := os.MkdirAll(sharedFilesDir(), 0755); err != nil {
		return sharedFile{}, err
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		return sharedFile{}, err
	}
	defer root.Close()
	temp := ".upload-" + uuid.NewString()
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return sharedFile{}, err
	}
	defer root.Remove(temp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return sharedFile{}, err
	}
	published, err := publishSharedUpload(root, temp, name)
	if err != nil {
		return sharedFile{}, err
	}
	info, err := root.Stat(published)
	if err != nil {
		return sharedFile{}, err
	}
	item := sharedFileInfo(published, info)
	item.SharedBy = sharedByUser
	return item, nil
}

// sharedImageName turns a chat image's name into a valid shared file name
// that ends in an image extension. A name without one gets the extension of
// its MIME type.
func sharedImageName(name, mimeType string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	name = strings.TrimLeft(name, ".")
	ext := strings.ToLower(filepath.Ext(name))
	if !sharedImageExtensionKnown(ext) {
		ext = sharedImageExtension(mimeType)
		name += ext
	}
	if strings.TrimSuffix(name, ext) == "" {
		name = "image" + ext
	}
	if len(name) > 240 {
		stem := strings.TrimSuffix(name, ext)[:240-len(ext)]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
		name = stem + ext
	}
	return name
}

// sharedImageExtensions maps image MIME types to the extension a saved chat
// image gets. Unknown image types fall back to .png.
var sharedImageExtensions = map[string]string{
	"image/png":     ".png",
	"image/jpeg":    ".jpg",
	"image/jpg":     ".jpg",
	"image/gif":     ".gif",
	"image/webp":    ".webp",
	"image/bmp":     ".bmp",
	"image/svg+xml": ".svg",
	"image/avif":    ".avif",
	"image/tiff":    ".tiff",
	"image/heic":    ".heic",
	"image/heif":    ".heif",
}

func sharedImageExtension(mimeType string) string {
	mimeType, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mimeType)), ";")
	if ext, ok := sharedImageExtensions[strings.TrimSpace(mimeType)]; ok {
		return ext
	}
	return ".png"
}

// sharedImageExtensionKnown reports whether ext already names an image type,
// so the name is kept as is. The system MIME table may lack some image
// types, so the extensions above count too.
func sharedImageExtensionKnown(ext string) bool {
	if ext == "" {
		return false
	}
	if strings.HasPrefix(mime.TypeByExtension(ext), "image/") || ext == ".jpeg" || ext == ".tif" {
		return true
	}
	for _, known := range sharedImageExtensions {
		if ext == known {
			return true
		}
	}
	return false
}

// deleteSharedFile removes one regular file or one empty folder below the
// shared root. Like downloads, it never follows or removes symbolic links,
// hidden entries, or special files; those answer 404 as if absent. A folder
// that still has entries answers 409, so a single request never removes a
// whole tree.
func deleteSharedFile(w http.ResponseWriter, r *http.Request, rel string) {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	if !validSharedRelative(rel) {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	// Removing the file and forgetting its record happen under one lock with
	// uploads, so a same-name upload in between keeps its record.
	sharedUploadsMu.Lock()
	err = removeSharedEntry(root, rel)
	if err == nil {
		forgetSharedUploadLocked(root, rel)
	}
	sharedUploadsMu.Unlock()
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			http.NotFound(w, r)
		case errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST):
			http.Error(w, "Folder is not empty", http.StatusConflict)
		default:
			http.Error(w, "Cannot delete file", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sharedRemoveHook runs between validating the parent folder and removing the
// entry; tests use it to swap folders in that window.
var sharedRemoveHook func()

// sharedPublishHook, when set by a test, runs just before an upload takes
// the lock to publish its file.
var sharedPublishHook func()

// removeSharedEntry removes rel without following symbolic links. It opens each
// parent folder in turn and checks that the open handle is the folder Lstat saw,
// then removes the last name inside that handle. Swapping a parent for a link
// afterwards cannot redirect the removal to another folder.
func removeSharedEntry(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	dir := root
	defer func() {
		if dir != root {
			dir.Close()
		}
	}()
	for _, name := range parts[:len(parts)-1] {
		info, err := dir.Lstat(name)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return os.ErrNotExist
		}
		next, err := dir.OpenRoot(name)
		if err != nil {
			return err
		}
		if dir != root {
			dir.Close()
		}
		dir = next
		opened, err := dir.Stat(".")
		if err != nil {
			return err
		}
		if !os.SameFile(info, opened) {
			return os.ErrNotExist
		}
	}
	name := parts[len(parts)-1]
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	if sharedRemoveHook != nil {
		sharedRemoveHook()
	}
	return dir.Remove(name)
}

func listSharedFiles(rel string) ([]sharedFile, error) {
	if !validSharedRelative(rel) {
		return nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if errors.Is(err, os.ErrNotExist) && rel == "" {
		return []sharedFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := openSharedFile(root, rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sharedUploadsMu.Lock()
	uploads := readSharedUploads(root)
	sharedUploadsMu.Unlock()
	result := make([]sharedFile, 0, len(entries))
	for _, entry := range entries {
		if !validSharedName(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
			continue
		}
		item := sharedFileInfo(path.Join(rel, entry.Name()), info)
		if item.Kind == "file" {
			item.SharedBy = sharedFileSource(uploads, path.Join(rel, entry.Name()))
		}
		result = append(result, item)
	}
	return result, nil
}

var sharePage = template.Must(template.New("share").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Shared files</title><style>body{font:16px system-ui;max-width:900px;margin:32px auto;padding:0 20px}li{margin:18px 0;overflow-wrap:anywhere}a{color:#315bdd}small{color:#666}</style><h1>Shared files</h1><p>Uploaded files and Agent outputs. Select a file to download.</p><a href="/share/">Root</a><ul>{{range .}}<li>{{if eq .Kind "directory"}}<a href="{{.URL}}">{{.Name}}/</a>{{else}}<a href="{{.URL}}" download>{{.Name}}</a> <small>{{.Size}} bytes</small>{{end}}</li>{{else}}<li>No files yet.</li>{{end}}</ul></html>`))

func (s *Server) handleSharedDownload(w http.ResponseWriter, r *http.Request) {
	if sharedFileHeaders(w, r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rel := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/share/"), "/")
	if !validSharedRelative(rel) {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	file, err := openSharedFile(root, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if info.IsDir() {
		if !strings.HasSuffix(r.URL.Path, "/") {
			http.Redirect(w, r, (&url.URL{Path: r.URL.Path + "/"}).String(), http.StatusMovedPermanently)
			return
		}
		entries, err := listSharedFiles(rel)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		type row struct {
			Name, Kind, URL string
			Size            int64
		}
		rows := make([]row, 0, len(entries))
		for _, entry := range entries {
			link := sharedURLPath(path.Join(rel, entry.Name))
			if entry.Kind == "directory" {
				link += "/"
			}
			rows = append(rows, row{entry.Name, entry.Kind, link, entry.Size})
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		if r.Method != http.MethodHead {
			_ = sharePage.Execute(w, rows)
		}
		return
	}
	if !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

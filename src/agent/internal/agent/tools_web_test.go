package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"aico-agent/internal/agent/tokencounter"
)

type fakeSearchBackend struct {
	query string
	out   string
	err   error
}

func TestWebSearchPropagatesContextErrors(t *testing.T) {
	for _, wantErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(wantErr.Error(), func(t *testing.T) {
			tool := &WebSearchTool{backend: &fakeSearchBackend{err: wantErr}, provider: "fake"}
			_, err := tool.Call(context.Background(), `{"query":"golang"}`)
			if !errors.Is(err, wantErr) {
				t.Fatalf("Call error = %v, want %v", err, wantErr)
			}
		})
	}
}

func (b *fakeSearchBackend) Search(ctx context.Context, query string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		return "", errors.New("missing deadline")
	}
	b.query = query
	return b.out, b.err
}

func TestWebSearchAcceptsJSONAndTruncatesOutput(t *testing.T) {
	backend := &fakeSearchBackend{out: strings.Repeat("x", maxWebToolOutputBytes+100)}
	tool := &WebSearchTool{backend: backend, provider: "duckduckgo"}

	out, err := tool.Call(context.Background(), `{"query":"golang testing"}`)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if backend.query != "golang testing" {
		t.Fatalf("query = %q, want golang testing", backend.query)
	}
	if !strings.Contains(out, "output truncated") {
		t.Fatalf("expected truncated output marker, got %q", out[len(out)-80:])
	}
}

func TestWebSearchRejectsUnconfiguredProvider(t *testing.T) {
	tool := NewWebSearchTool(SearchConfig{Provider: "tavily"}, ProxyConfig{})

	out, err := tool.Call(context.Background(), "test")
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if !strings.Contains(out, "provider=tavily") {
		t.Fatalf("output = %q, want provider=tavily", out)
	}
}

func TestWebSearchConfiguresBraveProvider(t *testing.T) {
	t.Setenv(braveSearchAPIKeyEnv, "")

	tool := NewWebSearchTool(SearchConfig{Provider: "brave", APIKey: "BSA-token"}, ProxyConfig{})
	if tool.provider != searchProviderBrave {
		t.Fatalf("provider = %q, want %q", tool.provider, searchProviderBrave)
	}
	if _, ok := tool.backend.(*braveBackend); !ok {
		t.Fatalf("backend = %T, want *braveBackend", tool.backend)
	}
}

func TestWebSearchConfiguresBraveProviderFromEnv(t *testing.T) {
	t.Setenv(braveSearchAPIKeyEnv, "BSA-env-token")

	tool := NewWebSearchTool(SearchConfig{Provider: "brave-search"}, ProxyConfig{})
	if tool.provider != searchProviderBrave {
		t.Fatalf("provider = %q, want %q", tool.provider, searchProviderBrave)
	}
	backend, ok := tool.backend.(*braveBackend)
	if !ok {
		t.Fatalf("backend = %T, want *braveBackend", tool.backend)
	}
	if backend.apiKey != "BSA-env-token" {
		t.Fatalf("apiKey = %q, want env token", backend.apiKey)
	}
}

func TestBraveSearchBackendSendsTokenAndFormatsResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if got := r.Header.Get("X-Subscription-Token"); got != "BSA-token" {
			t.Errorf("X-Subscription-Token = %q, want BSA-token", got)
		}
		if got := r.URL.Query().Get("q"); got != "golang testing" {
			t.Errorf("q = %q, want golang testing", got)
		}
		if got := r.URL.Query().Get("count"); got != "5" {
			t.Errorf("count = %q, want 5", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"A","url":"https://a.example.com","description":"desc A"},{"title":"B","url":"https://b.example.com","description":"desc B"}]}}`))
	}))
	defer server.Close()

	backend := &braveBackend{
		apiKey:   "BSA-token",
		client:   *server.Client(),
		endpoint: server.URL,
	}
	out, err := backend.Search(context.Background(), "golang testing")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	for _, want := range []string{"[1] A", "https://a.example.com", "desc A", "[2] B"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want substring %q", out, want)
		}
	}
}

func TestWebSearchConfiguresKeenableProviderFromEnv(t *testing.T) {
	t.Setenv(keenableSearchAPIKeyEnv, "keen-env-token")

	tool := NewWebSearchTool(SearchConfig{Provider: "Keenable"}, ProxyConfig{})
	backend, ok := tool.backend.(*keenableBackend)
	if tool.provider != searchProviderKeenable || !ok {
		t.Fatalf("provider = %q, backend = %T, want keenable", tool.provider, tool.backend)
	}
	if backend.apiKey != "keen-env-token" {
		t.Fatalf("apiKey = %q, want env token", backend.apiKey)
	}
}

func TestKeenableSearchBackendSendsKeyAndFormatsResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if got := r.Header.Get("X-API-Key"); got != "keen-token" {
			t.Errorf("X-API-Key = %q, want keen-token", got)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"query":"golang testing"`) || !strings.Contains(string(body), `"max_results":5`) {
			t.Errorf("body = %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"A","url":"https://a.example.com","description":"desc A","snippet":"long A"},{"title":"no url","url":""},{"title":"B","url":"https://b.example.com","description":"","snippet":"snippet B"}]}`))
	}))
	defer server.Close()

	backend := &keenableBackend{apiKey: "keen-token", client: *server.Client(), endpoint: server.URL}
	out, err := backend.Search(context.Background(), "golang testing")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	for _, want := range []string{"[1] A", "https://a.example.com", "desc A", "[2] B", "snippet B"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want substring %q", out, want)
		}
	}
	if strings.Contains(out, "no url") {
		t.Fatalf("output = %q, result without URL should be skipped", out)
	}
}

func TestBraveSearchBackendReportsHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer server.Close()

	backend := &braveBackend{
		apiKey:   "BSA-token",
		client:   *server.Client(),
		endpoint: server.URL,
	}
	_, err := backend.Search(context.Background(), "golang testing")
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWebScraperRejectsInvalidURL(t *testing.T) {
	ctx, _ := WithToolError(context.Background())
	out, err := NewWebScraperTool(ProxyConfig{}).Call(ctx, `{"url":"not a url"}`)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if out != "invalid url scheme: only http/https allowed" {
		t.Fatalf("output = %q, want invalid URL error message", out)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments || got.Message != out {
		t.Fatalf("ToolError = %+v, want invalid_arguments with output message", got)
	}
}

func TestWebScraperRejectsHostnamesResolvingToPrivateIPs(t *testing.T) {
	original := lookupScrapeHostIPs
	lookupScrapeHostIPs = func(host string) ([]net.IP, error) {
		if host != "public.example" {
			t.Fatalf("lookup host = %q, want public.example", host)
		}
		return []net.IP{net.ParseIP("169.254.169.254")}, nil
	}
	defer func() { lookupScrapeHostIPs = original }()

	ctx, _ := WithToolError(context.Background())
	out, err := NewWebScraperTool(ProxyConfig{}).Call(ctx, `{"url":"https://public.example/page"}`)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if out != "url host resolves to a private or link-local address" {
		t.Fatalf("output = %q", out)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments || got.Message != out {
		t.Fatalf("ToolError = %+v, want invalid_arguments with output message", got)
	}
}

func TestWebScraperRejectsHostnamesRebindingToPrivateIPsAtDialTime(t *testing.T) {
	for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
		t.Setenv(env, "")
	}

	originalDelay := webScraperRequestDelay
	webScraperRequestDelay = 0
	defer func() { webScraperRequestDelay = originalDelay }()

	original := lookupScrapeHostIPs
	lookupCalls := 0
	lookupScrapeHostIPs = func(host string) ([]net.IP, error) {
		if host != "rebind.invalid" {
			t.Fatalf("lookup host = %q, want rebind.invalid", host)
		}
		lookupCalls++
		if lookupCalls < 3 {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		return []net.IP{net.ParseIP("169.254.169.254")}, nil
	}
	defer func() { lookupScrapeHostIPs = original }()

	ctx, _ := WithToolError(context.Background())
	out, err := NewWebScraperTool(ProxyConfig{}).Call(ctx, `{"url":"http://rebind.invalid/"}`)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if lookupCalls < 3 {
		t.Fatalf("lookup calls = %d, want dial-time validation", lookupCalls)
	}
	if !strings.Contains(out, "url host resolves to a private or link-local address") {
		t.Fatalf("output = %q, want private IP rejection", out)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeToolExecutionFailed || got.Message != out {
		t.Fatalf("ToolError = %+v, want tool_execution_failed with output message", got)
	}
}

func TestWebScraperDialsLoopbackProxyForPublicTarget(t *testing.T) {
	originalDelay := webScraperRequestDelay
	webScraperRequestDelay = 0
	defer func() { webScraperRequestDelay = originalDelay }()

	lookups := 0
	original := lookupScrapeHostIPs
	lookupScrapeHostIPs = func(host string) ([]net.IP, error) {
		lookups++
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	defer func() { lookupScrapeHostIPs = original }()

	var proxiedURL string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedURL = r.URL.String()
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><head><title>Proxied</title></head><body><p>hello</p>")
		if r.URL.Path == "/links" {
			_, _ = io.WriteString(w, `<a href="/related">Related page</a>`)
		}
		_, _ = io.WriteString(w, "</body></html>")
	}))
	defer proxy.Close()

	ctx, _ := WithToolError(context.Background())
	tool := NewWebScraperTool(ProxyConfig{HTTPProxy: proxy.URL})
	out, err := tool.Call(ctx, `{"url":"http://public.example/"}`)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	if got := ToolErrorFromContext(ctx); got != nil {
		t.Fatalf("ToolError = %+v, output = %q", got, out)
	}
	if proxiedURL != "http://public.example/" || !strings.Contains(out, "Page Title: Proxied") {
		t.Fatalf("proxied URL = %q, output = %q", proxiedURL, out)
	}
	baseline := lookups
	lookups = 0
	out, err = tool.Call(ctx, `{"url":"http://public.example/links"}`)
	if err != nil || !strings.Contains(out, "Link: /related") {
		t.Fatalf("linked page output = %q, err = %v", out, err)
	}
	if lookups != baseline {
		t.Fatalf("lookups for a page with links = %d, without links = %d", lookups, baseline)
	}
}

func TestCanonicalProxyAddrMatchesNetHTTPDialAddress(t *testing.T) {
	for raw, want := range map[string]string{
		"http://bücher.example:7890": "xn--bcher-kva.example:7890",
		"http://PROXY.example:7890":  "PROXY.example:7890",
		"http://192.168.1.2":         "192.168.1.2:80",
		"socks5h://[::1]":            "[::1]:1080",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := canonicalProxyAddr(u); got != want {
			t.Errorf("canonicalProxyAddr(%q) = %q, want %q", raw, got, want)
		}
	}
}

func stubPublicScrapeLookup(t *testing.T) {
	t.Helper()
	original := lookupScrapeHostIPs
	lookupScrapeHostIPs = func(string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.34")}, nil }
	t.Cleanup(func() { lookupScrapeHostIPs = original })
}

func scrapedLines(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "Line %s #%04d\n", strings.Repeat("x", 60), i)
	}
	return b.String()
}

func scrapedChineseLines(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "第%04d行：今天杭州有小雨，气温八到十二度，西北风三级，湿度百分之九十三。\n", i)
	}
	return b.String()
}

// A long page is returned in windows that stay inline in the model context,
// by bytes and by estimated tokens, and following the next offset reads the
// whole page without gaps or overlaps.
func TestWebScraperPagesLongPages(t *testing.T) {
	stubPublicScrapeLookup(t)
	for name, page := range map[string]string{
		"latin":          scrapedLines(400),            // ~27 KB
		"cjk":            scrapedChineseLines(400),     // ~43 KB, about one token per character
		"cjk-unbroken":   strings.Repeat("天气预报", 3000), // no line breaks
		"mixed-unbroken": strings.Repeat("Hangzhou 杭州 rain 小雨 ", 1500),
	} {
		t.Run(name, func(t *testing.T) {
			tool := NewWebScraperTool(ProxyConfig{})
			tool.fetch = func(context.Context, string) (string, error) { return page, nil }
			var read strings.Builder
			offset, version := 0, ""
			for calls := 0; ; calls++ {
				if calls > 100 {
					t.Fatal("paging did not terminate")
				}
				out, err := tool.Call(context.Background(), `{"url":"https://public.example/doc","offset":`+strconv.Itoa(offset)+`,"page":"`+version+`"}`)
				if err != nil {
					t.Fatal(err)
				}
				if len(out) > toolResultInlineMaxBytes || tokencounter.EstimateTextTokens(out) > toolResultInlineMaxTokens {
					t.Fatalf("window of %d bytes / %d tokens would be previewed by the result policy", len(out), tokencounter.EstimateTextTokens(out))
				}
				body, footer, _ := strings.Cut(out, "\n\n[web_scraper: ")
				if !utf8.ValidString(body) {
					t.Fatalf("window at offset %d splits a character", offset)
				}
				read.WriteString(body)
				next := strings.Index(footer, "offset=")
				if next < 0 {
					if !strings.Contains(footer, "end of page") {
						t.Fatalf("last window footer = %q", footer)
					}
					break
				}
				rest := footer[next+len("offset="):]
				n, err := strconv.Atoi(rest[:strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })])
				if err != nil {
					t.Fatalf("footer = %q: %v", footer, err)
				}
				if n <= offset {
					t.Fatalf("next offset %d does not advance from %d", n, offset)
				}
				offset, version = n, scraperNoteField(t, footer, "page=")
			}
			if read.String() != page {
				t.Fatalf("paged text differs from the page: got %d bytes, want %d", read.Len(), len(page))
			}
		})
	}
}

func TestWebScraperShortPageIsUnchanged(t *testing.T) {
	stubPublicScrapeLookup(t)
	tool := NewWebScraperTool(ProxyConfig{})
	tool.fetch = func(context.Context, string) (string, error) { return "Page Title: Short\nContent:\nhello", nil }
	out, err := tool.Call(context.Background(), `{"url":"https://public.example/doc"}`)
	if err != nil || out != "Page Title: Short\nContent:\nhello" {
		t.Fatalf("output = %q, err = %v", out, err)
	}
}

func TestWebScraperRejectsAnOffsetPastThePage(t *testing.T) {
	stubPublicScrapeLookup(t)
	tool := NewWebScraperTool(ProxyConfig{})
	tool.fetch = func(context.Context, string) (string, error) { return "short page", nil }
	for _, input := range []string{`{"url":"https://public.example/doc","offset":99}`, `{"url":"https://public.example/doc","offset":-1}`} {
		ctx, _ := WithToolError(context.Background())
		if _, err := tool.Call(ctx, input); err != nil {
			t.Fatal(err)
		}
		if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments {
			t.Fatalf("%s: ToolError = %+v, want invalid_arguments", input, got)
		}
	}
}

func scraperNoteField(t *testing.T, note, key string) string {
	t.Helper()
	i := strings.Index(note, key)
	if i < 0 {
		t.Fatalf("note %q has no %s", note, key)
	}
	rest := note[i+len(key):]
	if end := strings.IndexAny(rest, " ]"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func continuation(url string, offset int, version string) string {
	return `{"url":"` + url + `","offset":` + strconv.Itoa(offset) + `,"page":"` + version + `"}`
}

// Reading on from an offset reuses the page fetched for the earlier part
// instead of scraping it again.
func TestWebScraperPagingFetchesThePageOnce(t *testing.T) {
	stubPublicScrapeLookup(t)
	page := scrapedLines(200)
	fetches := 0
	tool := NewWebScraperTool(ProxyConfig{})
	tool.fetch = func(context.Context, string) (string, error) { fetches++; return page, nil }
	version := webScraperPageVersion(page)
	for _, input := range []string{
		`{"url":"https://public.example/doc"}`,
		continuation("https://public.example/doc", 6000, version),
		continuation("https://public.example/doc", 12000, version),
		`{"url":"https://public.example/doc"}`,
	} {
		if _, err := tool.Call(context.Background(), input); err != nil {
			t.Fatal(err)
		}
	}
	if fetches != 1 {
		t.Fatalf("fetches = %d, want 1", fetches)
	}
	if _, err := tool.Call(context.Background(), `{"url":"https://public.example/other"}`); err != nil || fetches != 2 {
		t.Fatalf("a different url fetches = %d, err = %v", fetches, err)
	}
}

// A continuation is bound to the page text its offset was computed on. When
// that text is no longer cached, the page is fetched again: an unchanged page
// continues, and a changed one asks the model to start over instead of
// applying the old offset to new text.
func TestWebScraperContinuationIsBoundToThePageVersion(t *testing.T) {
	stubPublicScrapeLookup(t)
	original := scrapedLines(200)
	current := original
	tool := NewWebScraperTool(ProxyConfig{})
	tool.fetch = func(context.Context, string) (string, error) { return current, nil }

	first, err := tool.Call(context.Background(), `{"url":"https://public.example/doc"}`)
	if err != nil {
		t.Fatal(err)
	}
	offset, _ := strconv.Atoi(scraperNoteField(t, first, "offset="))
	version := scraperNoteField(t, first, "page=")

	// Evicted but unchanged: the refetched page has the same version.
	tool.pages = nil
	out, err := tool.Call(context.Background(), continuation("https://public.example/doc", offset, version))
	if err != nil || !strings.HasPrefix(original[offset:], strings.SplitN(out, "\n\n[web_scraper: ", 2)[0]) {
		t.Fatalf("unchanged page did not continue: err=%v out=%.80q", err, out)
	}

	// Evicted and changed: 100 bytes were removed before the offset.
	tool.pages = nil
	current = original[100:]
	ctx, _ := WithToolError(context.Background())
	out, err = tool.Call(ctx, continuation("https://public.example/doc", offset, version))
	if err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments || !strings.Contains(out, "changed") {
		t.Fatalf("changed page continued: ToolError=%+v out=%.120q", got, out)
	}

	// A continuation without a page version is rejected.
	ctx, _ = WithToolError(context.Background())
	if _, err := tool.Call(ctx, `{"url":"https://public.example/doc","offset":`+strconv.Itoa(offset)+`}`); err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments {
		t.Fatalf("continuation without page: ToolError=%+v", got)
	}
}

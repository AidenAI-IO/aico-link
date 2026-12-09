package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aico-agent/internal/agent/tokencounter"

	"github.com/gocolly/colly"
	"github.com/tmc/langchaingo/tools/duckduckgo"
	"github.com/tmc/langchaingo/tools/wikipedia"
	"golang.org/x/net/idna"
)

const defaultWebSearchMaxResults = 5
const defaultUserAgent = "aico/1.0 (+https://aico.link)"
const defaultWebToolTimeout = 15 * time.Second
const maxWebToolOutputBytes = 12_000
const braveSearchEndpoint = "https://api.search.brave.com/res/v1/web/search"
const keenableSearchEndpoint = "https://api.keenable.ai/v1/search"

var lookupScrapeHostIPs = net.LookupIP
var webScraperRequestDelay = 3 * time.Second

// searchBackend abstracts the actual search call.
type searchBackend interface {
	Search(ctx context.Context, query string) (string, error)
}

// --- Web Search Tool ---

type WebSearchTool struct {
	backend  searchBackend
	provider string
}

func NewWebSearchTool(cfg SearchConfig, proxy ProxyConfig) *WebSearchTool {
	provider := cfg.ProviderOrDefault()
	var backend searchBackend

	httpClient := newProxyHTTPClient(proxy)
	httpClient.Timeout = defaultWebToolTimeout

	switch provider {
	case searchProviderDuckDuckGo:
		inner, err := duckduckgo.New(
			defaultWebSearchMaxResults,
			defaultUserAgent,
			duckduckgo.WithHTTPClient(httpClient),
		)
		if err == nil {
			backend = &duckduckgoBackend{inner: inner}
		}
	case searchProviderTavily:
		apiKey := searchAPIKeyOrEnv(cfg.APIKey)
		if apiKey != "" {
			backend = &tavilyBackend{
				apiKey: apiKey,
				client: *httpClient,
			}
		}
	case searchProviderBrave:
		apiKey := searchAPIKeyOrEnv(cfg.APIKey, braveSearchAPIKeyEnv)
		if apiKey != "" {
			backend = &braveBackend{
				apiKey:   apiKey,
				client:   *httpClient,
				endpoint: braveSearchEndpoint,
			}
		}
	case searchProviderKeenable:
		apiKey := searchAPIKeyOrEnv(cfg.APIKey, keenableSearchAPIKeyEnv)
		if apiKey != "" {
			backend = &keenableBackend{
				apiKey:   apiKey,
				client:   *httpClient,
				endpoint: keenableSearchEndpoint,
			}
		}
	}

	return &WebSearchTool{backend: backend, provider: provider}
}

func (t *WebSearchTool) Name() string { return "web_search" }

func (t *WebSearchTool) Description() string {
	return `Search the public web and return result snippets. ` +
		`Use when you need information that is not on the device, such as ` +
		`looking up product details, news, current events, or how a UI element should look.`
}

func (t *WebSearchTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"query": stringArgSchema("Search query."),
	}, "query")
}

func (t *WebSearchTool) Call(ctx context.Context, input string) (string, error) {
	if t.backend == nil {
		return toolErrorResultString(ctx, CodeModuleUnavailable, "web_search tool is not configured (provider="+t.provider+")"), nil
	}

	query := strings.TrimSpace(input)
	if query == "" {
		return toolErrorResultString(ctx, CodeInvalidArguments, "query is required"), nil
	}

	if strings.HasPrefix(query, "{") {
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(query), &args); err == nil && strings.TrimSpace(args.Query) != "" {
			query = strings.TrimSpace(args.Query)
		}
	}

	callCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	result, err := t.backend.Search(callCtx, query)
	if err != nil {
		if contextErr := contextError(callCtx, err); contextErr != nil {
			return "", contextErr
		}
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
	}
	return truncateToolOutput(result), nil
}

// --- DuckDuckGo backend ---

type duckduckgoBackend struct {
	inner *duckduckgo.Tool
}

func (b *duckduckgoBackend) Search(ctx context.Context, query string) (string, error) {
	return b.inner.Call(ctx, query)
}

// --- Tavily backend ---

type tavilyBackend struct {
	apiKey string
	client http.Client
}

func (b *tavilyBackend) Search(ctx context.Context, query string) (string, error) {
	reqBody, _ := json.Marshal(map[string]interface{}{
		"api_key":             b.apiKey,
		"query":               query,
		"max_results":         defaultWebSearchMaxResults,
		"include_answer":      true,
		"include_raw_content": false,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tavily API returned %d: %s", resp.StatusCode, string(body))
	}

	var result tavilyResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse tavily response: %w", err)
	}

	return result.Format(), nil
}

type tavilyResponse struct {
	Answer  string         `json:"answer"`
	Results []tavilyResult `json:"results"`
}

type tavilyResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

func (r *tavilyResponse) Format() string {
	var sb strings.Builder
	if r.Answer != "" {
		sb.WriteString("Answer: ")
		sb.WriteString(r.Answer)
		sb.WriteString("\n\n")
	}
	for i, res := range r.Results {
		sb.WriteString(fmt.Sprintf("[%d] %s\n%s\n%s\n\n", i+1, res.Title, res.URL, res.Content))
	}
	return strings.TrimSpace(sb.String())
}

// --- Keenable backend ---

type keenableBackend struct {
	apiKey   string
	client   http.Client
	endpoint string
}

func (b *keenableBackend) Search(ctx context.Context, query string) (string, error) {
	endpoint := b.endpoint
	if endpoint == "" {
		endpoint = keenableSearchEndpoint
	}
	reqBody, _ := json.Marshal(map[string]interface{}{
		"query":       query,
		"max_results": defaultWebSearchMaxResults,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", b.apiKey)

	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("keenable API returned %d: %s", resp.StatusCode, string(body))
	}

	var result keenableSearchResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse keenable response: %w", err)
	}
	return result.Format(), nil
}

type keenableSearchResponse struct {
	Results []keenableSearchResult `json:"results"`
}

type keenableSearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Snippet     string `json:"snippet"`
}

// keenableSnippetMaxRunes caps each snippet: Keenable's `snippet` can be a
// long Markdown excerpt of the page, while `description` is short.
const keenableSnippetMaxRunes = 300

func (r *keenableSearchResponse) Format() string {
	var sb strings.Builder
	position := 1
	for _, res := range r.Results {
		pageURL := strings.TrimSpace(res.URL)
		if pageURL == "" {
			continue
		}
		text := strings.TrimSpace(res.Description)
		if text == "" {
			text = strings.TrimSpace(res.Snippet)
		}
		if runes := []rune(text); len(runes) > keenableSnippetMaxRunes {
			text = string(runes[:keenableSnippetMaxRunes]) + "…"
		}
		sb.WriteString(fmt.Sprintf("[%d] %s\n%s\n%s\n\n", position, strings.TrimSpace(res.Title), pageURL, text))
		position++
	}
	return strings.TrimSpace(sb.String())
}

// --- Brave Search backend ---

type braveBackend struct {
	apiKey   string
	client   http.Client
	endpoint string
}

func (b *braveBackend) Search(ctx context.Context, query string) (string, error) {
	endpoint := b.endpoint
	if endpoint == "" {
		endpoint = braveSearchEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}

	params := req.URL.Query()
	params.Set("q", query)
	params.Set("count", fmt.Sprintf("%d", defaultWebSearchMaxResults))
	req.URL.RawQuery = params.Encode()
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", b.apiKey)

	resp, err := b.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("brave search API returned %d: %s", resp.StatusCode, string(body))
	}

	var result braveSearchResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse brave search response: %w", err)
	}
	return result.Format(), nil
}

type braveSearchResponse struct {
	Web struct {
		Results []braveSearchResult `json:"results"`
	} `json:"web"`
}

type braveSearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

func (r *braveSearchResponse) Format() string {
	var sb strings.Builder
	position := 1
	for _, res := range r.Web.Results {
		title := strings.TrimSpace(res.Title)
		pageURL := strings.TrimSpace(res.URL)
		description := strings.TrimSpace(res.Description)
		if title == "" && pageURL == "" && description == "" {
			continue
		}
		sb.WriteString(fmt.Sprintf("[%d] %s\n%s\n%s\n\n", position, title, pageURL, description))
		position++
	}
	return strings.TrimSpace(sb.String())
}

// --- Wikipedia ---

type WikipediaTool struct {
	inner wikipedia.Tool
}

func NewWikipediaTool(proxy ProxyConfig) *WikipediaTool {
	httpClient := newProxyHTTPClient(proxy)
	httpClient.Timeout = defaultWebToolTimeout
	return &WikipediaTool{
		inner: wikipedia.New(
			defaultUserAgent,
			wikipedia.WithHTTPClient(httpClient),
		),
	}
}

func (t *WikipediaTool) Name() string { return "wikipedia" }

func (t *WikipediaTool) Description() string {
	return `Search Wikipedia for factual information about people, places, companies, ` +
		`historical events, or other subjects.`
}

func (t *WikipediaTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"query": stringArgSchema("Wikipedia search query."),
	}, "query")
}

func (t *WikipediaTool) Call(ctx context.Context, input string) (string, error) {
	query := strings.TrimSpace(input)
	if query == "" {
		return toolErrorResultString(ctx, CodeInvalidArguments, "query is required"), nil
	}

	if strings.HasPrefix(query, "{") {
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(query), &args); err == nil && strings.TrimSpace(args.Query) != "" {
			query = strings.TrimSpace(args.Query)
		}
	}

	callCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	result, err := t.inner.Call(callCtx, query)
	if err != nil {
		if contextErr := contextError(callCtx, err); contextErr != nil {
			return "", contextErr
		}
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
	}
	return truncateToolOutput(result), nil
}

// --- Web Scraper ---

type WebScraperTool struct {
	proxy ProxyConfig
	// fetch extracts a page's text; nil scrapes it. Tests replace it.
	fetch func(context.Context, string) (string, error)

	// pages keeps recently fetched page text, so reading on from an offset
	// does not scrape the page again.
	pagesMu sync.Mutex
	pages   []scrapedPage
}

type scrapedPage struct {
	url       string
	text      string
	fetchedAt time.Time
}

const (
	webScraperCachedPages   = 4
	webScraperCacheTTL      = 5 * time.Minute
	webScraperCacheMaxBytes = 1 << 20
)

// webScraperWindowBytes and webScraperWindowTokens bound the page text one
// call returns, so a window and its paging note stay within the tool result
// policy's inline limits instead of being previewed by it, whose recovery
// needs an artifact store and shell access that not every worker has. Tokens
// matter for CJK text, which the policy counts at about one per character.
const (
	webScraperWindowBytes  = 6_000
	webScraperWindowTokens = 1_500
)

func NewWebScraperTool(proxy ProxyConfig) *WebScraperTool {
	return &WebScraperTool{proxy: proxy}
}

func (t *WebScraperTool) Name() string { return "web_scraper" }

func (t *WebScraperTool) Description() string {
	return `Fetch and extract the text content of a web page. ` +
		`Returns page title, headers, paragraphs, and links. ` +
		`Use when you need the full content of a specific page rather than search snippets. ` +
		`A long page is returned in parts: the result then ends with the offset of the next part and a page value; call again with the same url, that offset and that page to read on.`
}

func (t *WebScraperTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"url":    stringArgSchema("HTTP or HTTPS URL to fetch."),
		"offset": integerArgSchema("Byte offset in the page text to continue from, as given at the end of the previous part. Omit for the start of the page.", 6000),
		"page":   stringArgSchema("The page value given with the offset at the end of the previous part. Required with an offset."),
	}, "url")
}

func (t *WebScraperTool) Call(ctx context.Context, input string) (string, error) {
	rawURL := strings.TrimSpace(input)
	if rawURL == "" {
		return toolErrorResultString(ctx, CodeInvalidArguments, "url is required"), nil
	}

	offset, version := 0, ""
	if strings.HasPrefix(rawURL, "{") {
		var args struct {
			URL    string `json:"url"`
			Offset int    `json:"offset"`
			Page   string `json:"page"`
		}
		if err := json.Unmarshal([]byte(rawURL), &args); err == nil && strings.TrimSpace(args.URL) != "" {
			rawURL = strings.TrimSpace(args.URL)
			offset, version = args.Offset, strings.TrimSpace(args.Page)
		}
	}
	if offset < 0 {
		return toolErrorResultString(ctx, CodeInvalidArguments, "offset must not be negative"), nil
	}
	if offset > 0 && version == "" {
		return toolErrorResultString(ctx, CodeInvalidArguments, "an offset needs the page value given with it at the end of the previous part"), nil
	}

	if err := validateScrapeURL(rawURL); err != nil {
		return toolErrorResultf(ctx, CodeInvalidArguments, "%v", err), nil
	}

	callCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	// An offset is only meaningful on the page text it was computed on. A
	// cached page of another version is fetched again, and a page whose
	// current text differs from that version is not read from the old offset.
	result, cached := t.cachedPage(rawURL)
	if cached && offset > 0 && webScraperPageVersion(result) != version {
		cached = false
	}
	if !cached {
		fetch := t.fetch
		if fetch == nil {
			fetch = t.scrape
		}
		var err error
		result, err = fetch(callCtx, rawURL)
		if err != nil {
			if contextErr := contextError(callCtx, err); contextErr != nil {
				return "", contextErr
			}
			return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
		}
		t.cachePage(rawURL, result)
	}
	if offset > 0 && webScraperPageVersion(result) != version {
		return toolErrorResultString(ctx, CodeInvalidArguments, "the page changed since the previous part was read; read it again from the start without an offset"), nil
	}
	window, ok := webScraperWindow(result, offset)
	if !ok {
		return toolErrorResultf(ctx, CodeInvalidArguments, "offset %d is past the end of the page (%d bytes)", offset, len(result)), nil
	}
	return window, nil
}

func (t *WebScraperTool) cachedPage(url string) (string, bool) {
	t.pagesMu.Lock()
	defer t.pagesMu.Unlock()
	for _, page := range t.pages {
		if page.url == url && time.Since(page.fetchedAt) < webScraperCacheTTL {
			return page.text, true
		}
	}
	return "", false
}

func (t *WebScraperTool) cachePage(url, text string) {
	if len(text) > webScraperCacheMaxBytes {
		return
	}
	t.pagesMu.Lock()
	defer t.pagesMu.Unlock()
	pages := slices.DeleteFunc(t.pages, func(page scrapedPage) bool {
		return page.url == url || time.Since(page.fetchedAt) >= webScraperCacheTTL
	})
	if len(pages) >= webScraperCachedPages {
		pages = pages[1:]
	}
	t.pages = append(pages, scrapedPage{url: url, text: text, fetchedAt: time.Now()})
}

// webScraperWindow returns the part of the page text that starts at offset,
// ending at a line break when one is near the window limit and always on a
// UTF-8 boundary, followed by a note with the next offset. A page that fits
// in one window is returned unchanged.
func webScraperWindow(page string, offset int) (string, bool) {
	fits := func(text string) bool {
		return len(text) <= webScraperWindowBytes && tokencounter.EstimateTextTokens(text) <= webScraperWindowTokens
	}
	if offset == 0 && fits(page) {
		return page, true
	}
	if offset > len(page) {
		return "", false
	}
	if fits(page[offset:]) {
		return page[offset:] + fmt.Sprintf("\n\n[web_scraper: bytes %d-%d of %d, end of page]", offset, len(page), len(page)), true
	}
	// The longest prefix within both limits; the token estimate only grows
	// with length, so a binary search over byte positions finds it.
	end := offset + sort.Search(min(webScraperWindowBytes, len(page)-offset)+1, func(n int) bool {
		return !fits(page[offset : offset+n])
	}) - 1
	for end > offset && !utf8.RuneStart(page[end]) {
		end--
	}
	if end == offset {
		// A single character always fits; never return an empty window.
		_, size := utf8.DecodeRuneInString(page[offset:])
		end = offset + size
	}
	if newline := strings.LastIndexByte(page[offset:end], '\n'); newline >= (end-offset)/2 {
		end = offset + newline + 1
	}
	return page[offset:end] + fmt.Sprintf("\n\n[web_scraper: bytes %d-%d of %d; call again with the same url, offset=%d and page=%s for the rest]", offset, end, len(page), end, webScraperPageVersion(page)), true
}

// webScraperPageVersion identifies page text, binding a continuation offset to
// the text it was computed on.
func webScraperPageVersion(page string) string {
	sum := sha256.Sum256([]byte(page))
	return hex.EncodeToString(sum[:6])
}

func (t *WebScraperTool) scrape(ctx context.Context, targetURL string) (string, error) {
	c := colly.NewCollector(
		colly.MaxDepth(1),
		colly.Async(false),
	)
	c.WithTransport(newScrapeTransport(t.proxy))
	// Requests sent through a proxy never reach the dial-time guard with the
	// target host, so validate every redirect target here as well.
	c.RedirectHandler = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return validateScrapeURL(req.URL.String())
	}

	if err := c.Limit(&colly.LimitRule{
		DomainGlob:  "*",
		Parallelism: 2,
		Delay:       webScraperRequestDelay,
	}); err != nil {
		return "", err
	}

	var siteData strings.Builder
	scrapedLinks := make(map[string]bool)
	scrapedLinksMutex := sync.RWMutex{}
	pageCount := 0
	pageCountMutex := sync.Mutex{}
	var requestErr error
	const maxPages = 1

	blacklist := []string{"login", "signup", "signin", "register", "logout", "download", "redirect"}

	c.OnRequest(func(r *colly.Request) {
		if ctx.Err() != nil {
			r.Abort()
			return
		}
		if err := validateScrapeURL(r.URL.String()); err != nil {
			requestErr = err
			r.Abort()
			return
		}
		pageCountMutex.Lock()
		if pageCount >= maxPages {
			r.Abort()
			pageCountMutex.Unlock()
			return
		}
		pageCount++
		pageCountMutex.Unlock()
	})

	c.OnHTML("html", func(e *colly.HTMLElement) {
		currentURL := e.Request.URL.String()

		scrapedLinksMutex.Lock()
		if scrapedLinks[currentURL] {
			scrapedLinksMutex.Unlock()
			return
		}
		scrapedLinks[currentURL] = true
		scrapedLinksMutex.Unlock()

		siteData.WriteString("\n\nPage URL: ")
		siteData.WriteString(currentURL)

		if title := e.ChildText("title"); title != "" {
			siteData.WriteString("\nPage Title: ")
			siteData.WriteString(title)
		}
		if desc := e.ChildAttr("meta[name=description]", "content"); desc != "" {
			siteData.WriteString("\nPage Description: ")
			siteData.WriteString(desc)
		}

		siteData.WriteString("\nHeaders:")
		e.ForEach("h1, h2, h3, h4, h5, h6", func(_ int, el *colly.HTMLElement) {
			siteData.WriteString("\n")
			siteData.WriteString(el.Text)
		})

		siteData.WriteString("\nContent:")
		e.ForEach("p", func(_ int, el *colly.HTMLElement) {
			siteData.WriteString("\n")
			siteData.WriteString(el.Text)
		})

		if currentURL == targetURL {
			e.ForEach("a", func(_ int, el *colly.HTMLElement) {
				link := el.Attr("href")
				if link != "" {
					siteData.WriteString("\nLink: ")
					siteData.WriteString(link)
				}
			})
		}
	})

	c.OnHTML("a[href]", func(e *colly.HTMLElement) {
		link := e.Request.AbsoluteURL(e.Attr("href"))
		u, err := url.Parse(link)
		if err != nil || u.Hostname() != e.Request.URL.Hostname() {
			return
		}
		for _, item := range blacklist {
			if strings.Contains(u.Path, item) {
				return
			}
		}
		if u.Path == "/index.html" || u.Path == "" {
			u.Path = "/"
		}
		scrapedLinksMutex.RLock()
		visited := scrapedLinks[u.String()]
		scrapedLinksMutex.RUnlock()
		if !visited {
			_ = c.Visit(u.String())
		}
	})

	if err := c.Visit(targetURL); err != nil {
		if requestErr != nil {
			return "", requestErr
		}
		return "", err
	}

	done := make(chan struct{})
	go func() {
		c.Wait()
		close(done)
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
	}
	if requestErr != nil {
		return "", requestErr
	}

	return siteData.String(), nil
}

func validateScrapeURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid url: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid url scheme: only http/https allowed")
	}
	_, err = lookupAllowedScrapeHostIPs(u.Hostname())
	return err
}

func newScrapeTransport(proxy ProxyConfig) http.RoundTripper {
	transport := newProxyTransport(proxy)
	httpTransport, ok := transport.(*http.Transport)
	if !ok {
		return transport
	}

	baseDialContext := httpTransport.DialContext
	if baseDialContext == nil {
		baseDialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}

	// The transport dials the proxy through DialContext too, and operator
	// proxies normally live on loopback or the LAN. Record the proxy addresses
	// the transport selects so those dials skip the destination guard; the
	// target host is still validated before each request and redirect. The
	// proxy resolves the target itself, so it is trusted to refuse private
	// destinations (see docs/05-agent/configuration.md).
	var proxyAddrs sync.Map
	if baseProxy := httpTransport.Proxy; baseProxy != nil {
		httpTransport.Proxy = func(req *http.Request) (*url.URL, error) {
			u, err := baseProxy(req)
			if err == nil && u != nil {
				if addr := canonicalProxyAddr(u); addr != "" {
					proxyAddrs.Store(addr, struct{}{})
				}
			}
			return u, err
		}
	}
	httpTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if _, ok := proxyAddrs.Load(address); ok {
			return baseDialContext(ctx, network, address)
		}
		return dialAllowedScrapeAddress(ctx, baseDialContext, network, address)
	}
	return httpTransport
}

// canonicalProxyAddr returns the host:port net/http dials for proxy URL u,
// mirroring net/http's canonicalAddr, including its IDNA conversion.
func canonicalProxyAddr(u *url.URL) string {
	host := u.Hostname()
	if host == "" {
		return ""
	}
	if !isASCII(host) {
		if ascii, err := idna.Lookup.ToASCII(host); err == nil {
			host = ascii
		}
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			return ""
		}
	}
	return net.JoinHostPort(host, port)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func dialAllowedScrapeAddress(ctx context.Context, dialContext func(context.Context, string, string) (net.Conn, error), network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs, err := lookupAllowedScrapeHostIPs(host)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for _, ip := range addrs {
		conn, err := dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
	}
	return nil, lastErr
}

func lookupAllowedScrapeHostIPs(host string) ([]net.IP, error) {
	host = strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	if host == "" {
		return nil, fmt.Errorf("invalid url: empty host")
	}
	if host == "localhost" {
		return nil, fmt.Errorf("url host is not allowed")
	}
	if ip := net.ParseIP(host); ip != nil {
		if scrapeIPIsDisallowed(ip) {
			return nil, fmt.Errorf("url host is not allowed")
		}
		return []net.IP{ip}, nil
	}
	addrs, err := lookupScrapeHostIPs(host)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("resolve url host: %w", err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolve url host: no addresses")
	}
	for _, ip := range addrs {
		if scrapeIPIsDisallowed(ip) {
			return nil, fmt.Errorf("url host resolves to a private or link-local address")
		}
	}
	return addrs, nil
}

func scrapeIPIsDisallowed(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func contextWithDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultWebToolTimeout)
}

func truncateToolOutput(output string) string {
	if len(output) <= maxWebToolOutputBytes {
		return output
	}

	cut := maxWebToolOutputBytes
	for cut > 0 && !utf8.RuneStart(output[cut]) {
		cut--
	}
	if cut == 0 {
		cut = maxWebToolOutputBytes
	}
	return output[:cut] + fmt.Sprintf("\n\n[output truncated to %d bytes]", cut)
}

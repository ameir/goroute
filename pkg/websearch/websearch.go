package websearch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

type FetchRequest struct {
	URL             string `json:"url"`
	Provider        string `json:"provider,omitempty"`
	Format          string `json:"format,omitempty"` // "markdown", "text", "html"
	Depth           int    `json:"depth,omitempty"`
	WaitForSelector string `json:"wait_for_selector,omitempty"`
	IncludeMetadata bool   `json:"include_metadata,omitempty"`
}

type FetchMetadata struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Language    string `json:"language,omitempty"`
	StatusCode  int    `json:"statusCode,omitempty"`
}

type FetchResponse struct {
	Provider      string         `json:"provider"`
	URL           string         `json:"url"`
	Content       string         `json:"content"`
	Links         []string       `json:"links,omitempty"`
	Metadata      *FetchMetadata `json:"metadata,omitempty"`
	ScreenshotURL string         `json:"screenshot_url,omitempty"`
}

type MapRequest struct {
	URL                   string `json:"url"`
	Limit                 int    `json:"limit,omitempty"`
	Search                string `json:"search,omitempty"`
	Sitemap               string `json:"sitemap,omitempty"`
	IncludeSubdomains     bool   `json:"includeSubdomains,omitempty"`
	IgnoreQueryParameters bool   `json:"ignoreQueryParameters,omitempty"`
}

type MapResponse struct {
	Success bool     `json:"success"`
	Links   []string `json:"links"`
}

type SearchRequest struct {
	Query      string `json:"query"`
	Provider   string `json:"provider,omitempty"`
	MaxResults int    `json:"max_results,omitempty"`
	SearchType string `json:"search_type,omitempty"`
}

type SearchResultItem struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Content string `json:"content,omitempty"`
}

type SearchResponse struct {
	Query    string             `json:"query"`
	Provider string             `json:"provider"`
	Results  []SearchResultItem `json:"results"`
	Total    int                `json:"total"`
}

// ErrInvalidRequest marks client-input validation errors returned by
// Search (empty query, unknown provider). Callers such as the HTTP
// handlers map it to HTTP 400 via errors.Is; every other Search error
// (engine failures, zero results) is an upstream failure and stays 5xx.
var ErrInvalidRequest = errors.New("invalid request")

// invalidRequestError carries a client-input validation message while
// matching ErrInvalidRequest under errors.Is, so the message text seen
// by clients stays exactly the historical validation string.
type invalidRequestError struct {
	msg string
}

func (e *invalidRequestError) Error() string { return e.msg }

func (e *invalidRequestError) Is(target error) bool { return target == ErrInvalidRequest }

var (
	titleRegex   = regexp.MustCompile(`(?i)<title[^>]*>([\s\S]*?)</title>`)
	metaDescRe   = regexp.MustCompile(`(?i)<meta[^>]+name=["']description["'][^>]+content=["']([^"']*)["']`)
	scriptRegex  = regexp.MustCompile(`(?i)<script[\s\S]*?</script>|<style[\s\S]*?</style>|<svg[\s\S]*?</svg>|<noscript[\s\S]*?</noscript>`)
	linkRegex    = regexp.MustCompile(`(?i)<a[^>]+href=["']([^"']+)["'][^>]*>([\s\S]*?)</a>`)
	tagRegex     = regexp.MustCompile(`<[^>]+>`)
	wsRegex      = regexp.MustCompile(`[ \t]+`)
	newlineRegex = regexp.MustCompile(`\n{3,}`)
)

const userAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36 GoRoute/1.0"

// bingUserAgent is a plain Chrome UA used only for Bing search requests.
// Verified against live Bing (HTTP 200 with li.b_algo results); the
// GoRoute/1.0 suffix from userAgent is intentionally omitted here. Fetch
// continues to use userAgent unchanged.
const bingUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36"

// BingSearchURL is the Bing search endpoint. It is exported as a test seam
// so tests in other packages can point Search at an httptest server.
// Tests that mutate it must not run in parallel.
var BingSearchURL = "https://www.bing.com/search"

// Fetch extracts readable content and metadata from a target web URL.
func Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if req.URL == "" {
		return nil, fmt.Errorf("url parameter is required")
	}

	parsedURL, err := url.Parse(req.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return nil, fmt.Errorf("invalid http/https url: %s", req.URL)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", userAgent)
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("web fetch failed: %w", err)
	}
	defer resp.Body.Close()

	// Read up to 2MB to prevent memory exhaustion
	limitReader := io.LimitReader(resp.Body, 2*1024*1024)
	bodyBytes, err := io.ReadAll(limitReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	rawHTML := string(bodyBytes)

	// Extract Title and Meta description
	var meta FetchMetadata
	meta.StatusCode = resp.StatusCode
	if match := titleRegex.FindStringSubmatch(rawHTML); len(match) > 1 {
		meta.Title = strings.TrimSpace(html.UnescapeString(match[1]))
	}
	if match := metaDescRe.FindStringSubmatch(rawHTML); len(match) > 1 {
		meta.Description = strings.TrimSpace(html.UnescapeString(match[1]))
	}

	// Extract outbound links
	linksFound := extractLinks(rawHTML, parsedURL)

	// Format content
	var content string
	switch req.Format {
	case "html":
		content = rawHTML
	default:
		// Convert HTML to clean readable text/markdown
		clean := scriptRegex.ReplaceAllString(rawHTML, " ")
		clean = tagRegex.ReplaceAllString(clean, "\n")
		clean = html.UnescapeString(clean)

		var lines []string
		for _, line := range strings.Split(clean, "\n") {
			l := strings.TrimSpace(wsRegex.ReplaceAllString(line, " "))
			if l != "" {
				lines = append(lines, l)
			}
		}
		content = newlineRegex.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
		if meta.Title != "" {
			content = "# " + meta.Title + "\n\n" + content
		}
	}

	return &FetchResponse{
		Provider: "direct",
		URL:      req.URL,
		Content:  content,
		Links:    linksFound,
		Metadata: &meta,
	}, nil
}

// Map extracts links and sitemap information from a web domain.
func Map(ctx context.Context, req MapRequest) (*MapResponse, error) {
	if req.URL == "" {
		return nil, fmt.Errorf("url parameter is required")
	}

	parsedURL, err := url.Parse(req.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}

	limit := req.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}

	fetchResp, err := Fetch(ctx, FetchRequest{URL: req.URL, Format: "html"})
	if err != nil {
		return nil, err
	}

	var matched []string
	seen := make(map[string]bool)

	for _, link := range fetchResp.Links {
		u, err := url.Parse(link)
		if err != nil {
			continue
		}
		if !req.IncludeSubdomains && u.Host != parsedURL.Host {
			continue
		}
		if req.Search != "" && !strings.Contains(strings.ToLower(link), strings.ToLower(req.Search)) {
			continue
		}
		normalized := link
		if req.IgnoreQueryParameters {
			u.RawQuery = ""
			normalized = u.String()
		}
		if !seen[normalized] {
			seen[normalized] = true
			matched = append(matched, normalized)
			if len(matched) >= limit {
				break
			}
		}
	}

	return &MapResponse{
		Success: true,
		Links:   matched,
	}, nil
}

var (
	bingBlockRe   = regexp.MustCompile(`(?i)<li\b[^>]*\bclass=["'][^"']*\bb_algo\b[^"']*["'][^>]*>`)
	bingTitleRe   = regexp.MustCompile(`(?i)<h2\b[^>]*>\s*<a\b[^>]*\bhref=["']([^"']+)["'][^>]*>([\s\S]*?)</a\s*>`)
	bingSnippetRe = regexp.MustCompile(`(?i)<p\b[^>]*\bclass=["'][^"']*\bb_lineclamp[^"']*["'][^>]*>([\s\S]*?)</p\s*>`)
)

// decodeBingRedirect resolves a Bing /ck/a redirect href to its destination
// URL. The "u" query parameter is "a1" followed by base64url-encoded real
// URL; everything is HTML-unescaped first (hrefs carry &amp; entities).
// On any failure the raw (unescaped) href is returned unchanged.
func decodeBingRedirect(href string) string {
	href = html.UnescapeString(strings.TrimSpace(href))
	if !strings.Contains(href, "/ck/a") {
		return href
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return href
	}
	u := parsed.Query().Get("u")
	if !strings.HasPrefix(u, "a1") {
		return href
	}
	payload := strings.TrimPrefix(u, "a1")
	if payload == "" {
		return href
	}
	if rem := len(payload) % 4; rem != 0 {
		payload += strings.Repeat("=", 4-rem)
	}
	decoded, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
		if err != nil {
			return href
		}
	}
	dest := string(decoded)
	if du, err := url.Parse(dest); err == nil && (du.Scheme == "http" || du.Scheme == "https") && du.Host != "" {
		return dest
	}
	return href
}

// parseBingResults extracts search results from a Bing SERP page, one per
// li.b_algo block: title from h2 > a, snippet from the b_lineclamp*
// paragraph inside .b_caption (empty if absent), and URL decoded from the
// Bing /ck/a redirect. Results are deduped by final URL, order-preserving,
// and capped at maxResults.
func parseBingResults(body string, maxResults int) []SearchResultItem {
	if maxResults <= 0 {
		maxResults = 10
	}
	items := make([]SearchResultItem, 0)
	seen := make(map[string]bool)

	locs := bingBlockRe.FindAllStringIndex(body, -1)
	for i, loc := range locs {
		if len(items) >= maxResults {
			break
		}
		end := len(body)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		block := body[loc[0]:end]

		m := bingTitleRe.FindStringSubmatch(block)
		if m == nil {
			continue
		}
		title := stripTags(html.UnescapeString(m[2]))
		realURL := decodeBingRedirect(m[1])
		if title == "" || realURL == "" || seen[realURL] {
			continue
		}
		seen[realURL] = true

		snippet := ""
		if sm := bingSnippetRe.FindStringSubmatch(block); sm != nil {
			snippet = stripTags(html.UnescapeString(sm[1]))
		}

		items = append(items, SearchResultItem{
			Title:   title,
			URL:     realURL,
			Snippet: snippet,
			Content: snippet,
		})
	}
	return items
}

// looksLikeBingChallenge reports whether a response body looks like a
// Bing anti-bot challenge page rather than a normal results page. This is
// only used to phrase the zero-results error; an unclassified zero-results
// page is an error either way.
func looksLikeBingChallenge(body string) bool {
	lower := strings.ToLower(body)
	for _, marker := range []string{
		"unusual traffic",
		"verify you are a human",
		"please solve the challenge",
		"are you a robot",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// engineTimeout bounds each engine's fetch within Search. The engines
// run in parallel, so Search latency is bounded by the slowest engine
// rather than their sum.
const engineTimeout = 8 * time.Second

// Search conducts web search across HTML search engines with zero API key
// dependencies, ddgs-style: the selected engines (Yahoo and Yandex by
// default; see selectEngines) run in parallel, their results are merged,
// deduped by final URL (first occurrence wins), ranked by query-token
// match (wikipedia.org first, then title+snippet, title-only,
// snippet-only), and capped at maxResults.
//
// Failures are loud: if every selected engine fails or returns no
// results parsed, Search returns an error naming each engine's failure
// rather than an empty successful response. If some engines fail but at
// least one returns results, Search succeeds with those results and logs
// one line per failed engine. The response Provider lists, in the order
// the engines were selected, those that contributed results.
func Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if req.Query == "" {
		return nil, &invalidRequestError{msg: "query parameter is required"}
	}

	maxResults := req.MaxResults
	if maxResults <= 0 || maxResults > 50 {
		maxResults = 10
	}

	names, err := selectEngines(req.Provider)
	if err != nil {
		return nil, err
	}

	type engineOutcome struct {
		items []SearchResultItem
		err   error
	}
	outcomes := make([]engineOutcome, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			ectx, cancel := context.WithTimeout(ctx, engineTimeout)
			defer cancel()
			items, err := searchEngines[name].fetch(ectx, req.Query, maxResults, nil)
			outcomes[i] = engineOutcome{items: items, err: err}
		}(i, name)
	}
	wg.Wait()

	// Merge in selected-engine order so the result is deterministic
	// regardless of goroutine completion order; first occurrence of a
	// URL wins.
	merged := make([]SearchResultItem, 0)
	seen := make(map[string]bool)
	var contributors []string
	var failures []string
	for i, name := range names {
		o := outcomes[i]
		if o.err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", name, o.err))
			continue
		}
		added := 0
		for _, it := range o.items {
			if !seen[it.URL] {
				seen[it.URL] = true
				merged = append(merged, it)
				added++
			}
		}
		if added > 0 {
			contributors = append(contributors, name)
		}
	}

	if len(merged) == 0 {
		if len(failures) > 0 {
			return nil, fmt.Errorf("web search failed for all engines: %s", strings.Join(failures, "; "))
		}
		return nil, fmt.Errorf("web search failed: no results from engines %s", strings.Join(names, ","))
	}
	for i, name := range names {
		if outcomes[i].err != nil {
			log.Printf("[GoRoute] websearch: engine %s failed: %v", name, outcomes[i].err)
		}
	}

	ranked := rankResults(req.Query, merged)
	if len(ranked) > maxResults {
		ranked = ranked[:maxResults]
	}

	return &SearchResponse{
		Query:    req.Query,
		Provider: strings.Join(contributors, ","),
		Results:  ranked,
		Total:    len(ranked),
	}, nil
}

func extractLinks(rawHTML string, base *url.URL) []string {
	matches := linkRegex.FindAllStringSubmatch(rawHTML, -1)
	var links []string
	seen := make(map[string]bool)

	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		href := strings.TrimSpace(m[1])
		if href == "" || strings.HasPrefix(href, "javascript:") || strings.HasPrefix(href, "#") || strings.HasPrefix(href, "mailto:") {
			continue
		}

		u, err := url.Parse(href)
		if err != nil {
			continue
		}
		resolved := base.ResolveReference(u).String()
		if !seen[resolved] {
			seen[resolved] = true
			links = append(links, resolved)
		}
	}
	return links
}

func stripTags(s string) string {
	s = tagRegex.ReplaceAllString(s, " ")
	s = wsRegex.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

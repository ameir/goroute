package websearch

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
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

// Search conducts web search via Bing HTML with zero API key dependencies.
// Failures are loud: transport errors, non-200 statuses, and pages from
// which no results can be parsed all return an error rather than an empty
// successful response.
func Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if req.Query == "" {
		return nil, fmt.Errorf("query parameter is required")
	}

	maxResults := req.MaxResults
	if maxResults <= 0 || maxResults > 50 {
		maxResults = 10
	}

	params := url.Values{}
	params.Set("q", req.Query)
	params.Set("count", strconv.Itoa(maxResults))
	sep := "?"
	if strings.Contains(BingSearchURL, "?") {
		sep = "&"
	}
	endpoint := BingSearchURL + sep + params.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("bing search failed: %w", err)
	}
	httpReq.Header.Set("User-Agent", bingUserAgent)
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("bing search failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bing search failed: unexpected HTTP status %d (%s)", resp.StatusCode, resp.Status)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("bing search failed: %w", err)
	}
	body := string(bodyBytes)

	items := parseBingResults(body, maxResults)
	if len(items) == 0 {
		if looksLikeBingChallenge(body) {
			return nil, fmt.Errorf("bing search blocked: challenge page detected, no results parsed")
		}
		return nil, fmt.Errorf("bing search failed: no results parsed from response")
	}

	return &SearchResponse{
		Query:    req.Query,
		Provider: "bing",
		Results:  items,
		Total:    len(items),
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

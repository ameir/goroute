package websearch

import (
	"context"
	"fmt"
	"html"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/netx"
)

// Multi-engine HTML web search (ddgs-style), implemented natively in Go:
// Yahoo and Yandex are fetched through the uTLS BrowserHello transport
// (netx.NewUTLSTransport) because plain TLS fingerprints are blocked by
// those engines, while Bing keeps its existing plain-client path. Search
// queries the selected engines in parallel, merges and dedupes by final
// URL, then ranks ddgs SimpleFilterRanker-style. Failures are loud: an
// error is returned when every selected engine fails or nothing parses.
//
// Browser headers sent to Yahoo/Yandex (verified against the live engines
// alongside the uTLS transport).
const (
	browserUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
	browserAccept         = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
	browserAcceptLanguage = "en-US,en;q=0.9"
)

// YahooSearchURL and YandexSearchURL are test seams, mirroring
// BingSearchURL: tests may point them at an httptest server (plain http://
// on loopback works through the shared uTLS client, which falls back to a
// plain dial for non-TLS URLs). Tests that mutate them must not run in
// parallel.
var YahooSearchURL = "https://search.yahoo.com/search"

var YandexSearchURL = "https://yandex.com/search/site/"

// sharedUTLSClient is the single http.Client used by the Yahoo and Yandex
// engines, built lazily once. Per-request deadlines are applied with
// context (see Search), not a client-wide timeout.
var (
	utlsClientOnce   sync.Once
	sharedUTLSClient *http.Client
)

func utlsSearchClient() *http.Client {
	utlsClientOnce.Do(func() {
		sharedUTLSClient = &http.Client{
			Transport: netx.NewUTLSTransport(netx.TransportOptions{}),
		}
	})
	return sharedUTLSClient
}

// searchEngine is one upstream HTML search engine. fetch returns the
// parsed results in page order, or an error if the request failed or no
// results could be parsed (zero results is a failure, never an empty
// success).
type searchEngine struct {
	name  string
	fetch func(ctx context.Context, query string, maxResults int, client *http.Client) ([]SearchResultItem, error)
}

// defaultEngines is the "auto"/"all"/empty selection. Bing is selectable
// but deliberately not in the default set: from datacenter IPs it returns
// largely irrelevant results for obscure queries.
var defaultEngines = []string{"yahoo", "yandex"}

var searchEngines = map[string]searchEngine{
	"yahoo":  {name: "yahoo", fetch: fetchYahoo},
	"yandex": {name: "yandex", fetch: fetchYandex},
	"bing":   {name: "bing", fetch: fetchBing},
}

// selectEngines resolves a SearchRequest.Provider value to the ordered
// engine list. Empty, "auto" and "all" select the default set; otherwise
// Provider is a single engine name or a comma-separated list. Unknown
// names are an error.
func selectEngines(provider string) ([]string, error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" || p == "auto" || p == "all" {
		return append([]string(nil), defaultEngines...), nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, part := range strings.Split(p, ",") {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		switch t {
		case "auto", "all":
			for _, d := range defaultEngines {
				add(d)
			}
		default:
			if _, ok := searchEngines[t]; !ok {
				return nil, &invalidRequestError{msg: fmt.Sprintf("web search: unknown provider %q (want yahoo, yandex or bing)", t)}
			}
			add(t)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), defaultEngines...), nil
	}
	return out, nil
}

// appendSearchQuery joins a search endpoint and query values, honouring a
// seam URL that already carries a query string.
func appendSearchQuery(base string, v url.Values) string {
	sep := "?"
	if strings.Contains(base, "?") {
		if strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&") {
			sep = ""
		} else {
			sep = "&"
		}
	}
	return base + sep + v.Encode()
}

// getSearchPage performs one browser-headed GET through client and returns
// the body. Non-200 statuses are errors.
func getSearchPage(ctx context.Context, endpoint string, client *http.Client) (string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("User-Agent", browserUserAgent)
	httpReq.Header.Set("Accept", browserAccept)
	httpReq.Header.Set("Accept-Language", browserAcceptLanguage)

	resp, err := client.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected HTTP status %d (%s)", resp.StatusCode, resp.Status)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	return string(bodyBytes), nil
}

// fetchYahoo searches Yahoo HTML (p=<query>) through the shared uTLS
// client.
func fetchYahoo(ctx context.Context, query string, maxResults int, client *http.Client) ([]SearchResultItem, error) {
	if client == nil {
		client = utlsSearchClient()
	}
	params := url.Values{}
	params.Set("p", query)
	body, err := getSearchPage(ctx, appendSearchQuery(YahooSearchURL, params), client)
	if err != nil {
		return nil, fmt.Errorf("yahoo search failed: %w", err)
	}
	items := parseYahooResults(body, maxResults)
	if len(items) == 0 {
		return nil, fmt.Errorf("yahoo search failed: no results parsed from response")
	}
	return items, nil
}

// fetchYandex searches Yandex HTML (text=<query>&web=1&searchid=<random>)
// through the shared uTLS client. The random searchid is load-bearing:
// without it Yandex serves an empty shell page with no results.
func fetchYandex(ctx context.Context, query string, maxResults int, client *http.Client) ([]SearchResultItem, error) {
	if client == nil {
		client = utlsSearchClient()
	}
	params := url.Values{}
	params.Set("text", query)
	params.Set("web", "1")
	params.Set("searchid", fmt.Sprintf("%d", rand.IntN(9000000)+1000000))
	body, err := getSearchPage(ctx, appendSearchQuery(YandexSearchURL, params), client)
	if err != nil {
		return nil, fmt.Errorf("yandex search failed: %w", err)
	}
	items := parseYandexResults(body, maxResults)
	if len(items) == 0 {
		return nil, fmt.Errorf("yandex search failed: no results parsed from response")
	}
	return items, nil
}

// fetchBing searches Bing HTML with the plain client, exactly as Search
// behaved before multi-engine support (bingUserAgent, 10s client timeout,
// challenge-page error phrasing). The client argument is unused.
func fetchBing(ctx context.Context, query string, maxResults int, _ *http.Client) ([]SearchResultItem, error) {
	params := url.Values{}
	params.Set("q", query)
	params.Set("count", fmt.Sprintf("%d", maxResults))
	endpoint := appendSearchQuery(BingSearchURL, params)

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
	return items, nil
}

var (
	yahooBlockRe       = regexp.MustCompile(`(?i)<div\b[^>]*\bclass=["'][^"']*relsrch[^"']*["'][^>]*>`)
	yahooTitleDivRe    = regexp.MustCompile(`(?i)<div\b[^>]*\bclass=["'][^"']*Title[^"']*["'][^>]*>`)
	yahooHrefRe        = regexp.MustCompile(`(?i)<a\b[^>]*\bhref=["']([^"']+)["']`)
	yahooH3Re          = regexp.MustCompile(`(?i)<h3\b[^>]*>([\s\S]*?)</h3\s*>`)
	yahooSnippetDivRe  = regexp.MustCompile(`(?i)<div\b[^>]*\bclass=["'][^"']*Text[^"']*["'][^>]*>([\s\S]*?)</div\s*>`)
	yandexBlockRe      = regexp.MustCompile(`(?i)<li\b[^>]*\bclass=["']([^"']+)["'][^>]*>`)
	yandexTitleRe      = regexp.MustCompile(`(?i)<h3\b[^>]*>(?:\s|<[^>]*>)*<a\b[^>]*\bhref=["']([^"']+)["'][^>]*>([\s\S]*?)</a\s*>`)
	yandexSnippetDivRe = regexp.MustCompile(`(?i)<div\b[^>]*\bclass=["'][^"']*text[^"']*["'][^>]*>([\s\S]*?)</div\s*>`)
)

// decodeYahooRedirect resolves a Yahoo redirect href
// (https://r.search.yahoo.com/.../RU=<urlencoded target>/RK=.../RS=...) to
// its destination URL. Direct hrefs pass through unchanged (after HTML
// unescaping); on any decode failure the raw href is returned unchanged.
func decodeYahooRedirect(href string) string {
	href = html.UnescapeString(strings.TrimSpace(href))
	idx := strings.Index(href, "/RU=")
	if idx < 0 {
		return href
	}
	rest := href[idx+len("/RU="):]
	// The encoded target contains no literal '/', so the segment ends at
	// the first '/' (the /RK=, /RS= separators that follow it).
	if i := strings.Index(rest, "/"); i >= 0 {
		rest = rest[:i]
	}
	if rest == "" {
		return href
	}
	decoded, err := url.QueryUnescape(rest)
	if err != nil {
		decoded, err = url.PathUnescape(rest)
		if err != nil {
			return href
		}
	}
	if du, err := url.Parse(decoded); err == nil && (du.Scheme == "http" || du.Scheme == "https") && du.Host != "" {
		return decoded
	}
	return href
}

// parseYahooResults extracts search results from a Yahoo SERP page, one
// per div.relsrch block: title from the h3 inside the *Title div, href
// from that div's a[href] (RU=-decoded), snippet from the *Text div
// (empty if absent). Ads whose decoded href is a bing.com/aclick redirect
// are skipped. Results are deduped by final URL, order-preserving, and
// capped at maxResults. Block slicing (next relsrch start bounds the
// block) avoids lazy-regex truncation on nested divs.
func parseYahooResults(body string, maxResults int) []SearchResultItem {
	if maxResults <= 0 {
		maxResults = 10
	}
	items := make([]SearchResultItem, 0)
	seen := make(map[string]bool)

	locs := yahooBlockRe.FindAllStringIndex(body, -1)
	for i, loc := range locs {
		if len(items) >= maxResults {
			break
		}
		end := len(body)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		block := body[loc[0]:end]

		td := yahooTitleDivRe.FindStringIndex(block)
		if td == nil {
			continue
		}
		seg := block[td[0]:]
		hm := yahooH3Re.FindStringSubmatch(seg)
		am := yahooHrefRe.FindStringSubmatch(seg)
		if hm == nil || am == nil {
			continue
		}
		title := stripTags(html.UnescapeString(hm[1]))
		realURL := decodeYahooRedirect(am[1])
		if title == "" || realURL == "" || seen[realURL] {
			continue
		}
		// Yahoo ad blocks decode to Bing aclick redirects; skip them.
		if strings.Contains(realURL, "bing.com/aclick") || strings.Contains(am[1], "bing.com/aclick") {
			continue
		}
		seen[realURL] = true

		snippet := ""
		if sm := yahooSnippetDivRe.FindStringSubmatch(block); sm != nil {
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

// parseYandexResults extracts search results from a Yandex SERP page, one
// per li.serp-item block: title and href from h3 a, snippet from the
// descendant div whose class contains "text" (empty if absent). Blocks
// without an h3 a link, ad blocks (adv class marker or a /clck/ redirect
// href), and empty titles are skipped. Block slicing by next serp-item
// start handles nested li elements inside a block. Results are deduped
// by final URL, order-preserving, and capped at maxResults.
func parseYandexResults(body string, maxResults int) []SearchResultItem {
	if maxResults <= 0 {
		maxResults = 10
	}
	items := make([]SearchResultItem, 0)
	seen := make(map[string]bool)

	// Block boundaries are li elements carrying a serp-item block class
	// ("serp-item", "b-serp-item", "b-serp-item_adv", ...): a class field
	// containing "serp-item" not followed by "__". Element classes such
	// as b-serp-item__sub also occur on the page, including nested inside
	// result blocks; treating those as boundaries would truncate blocks
	// early, while excluding adv-marked boundaries would let an ad's
	// title leak into the preceding block's slice.
	type blockLoc struct{ start, tagEnd int }
	var locs []blockLoc
	for _, m := range yandexBlockRe.FindAllStringSubmatchIndex(body, -1) {
		cls := strings.ToLower(body[m[2]:m[3]])
		isBlock := false
		for _, f := range strings.Fields(cls) {
			if idx := strings.Index(f, "serp-item"); idx >= 0 && !strings.HasPrefix(f[idx+len("serp-item"):], "__") {
				isBlock = true
				break
			}
		}
		if isBlock {
			locs = append(locs, blockLoc{start: m[0], tagEnd: m[1]})
		}
	}
	for i, loc := range locs {
		if len(items) >= maxResults {
			break
		}
		end := len(body)
		if i+1 < len(locs) {
			end = locs[i+1].start
		}
		block := body[loc.start:end]

		// Ad blocks carry an adv marker on the li class.
		if strings.Contains(strings.ToLower(body[loc.start:loc.tagEnd]), "adv") {
			continue
		}

		m := yandexTitleRe.FindStringSubmatch(block)
		if m == nil {
			continue
		}
		title := stripTags(html.UnescapeString(m[2]))
		realURL := html.UnescapeString(strings.TrimSpace(m[1]))
		if title == "" || realURL == "" || seen[realURL] {
			continue
		}
		// Ad hrefs redirect through Yandex's /clck/ tracker; organic
		// hrefs are direct.
		if strings.Contains(realURL, "/clck/") {
			continue
		}
		seen[realURL] = true

		snippet := ""
		if sm := yandexSnippetDivRe.FindStringSubmatch(block); sm != nil {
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

var nonWordQueryRe = regexp.MustCompile(`[^\p{L}\p{N}_]+`)

// queryTokens splits a query into lowercase tokens of at least 3 runes,
// mirroring ddgs SimpleFilterRanker tokenisation.
func queryTokens(query string) []string {
	parts := nonWordQueryRe.Split(strings.ToLower(query), -1)
	tokens := make([]string, 0, len(parts))
	for _, p := range parts {
		if len([]rune(p)) >= 3 {
			tokens = append(tokens, p)
		}
	}
	return tokens
}

// rankResults orders merged results ddgs SimpleFilterRanker-style, stable
// within buckets: wikipedia.org URLs first, then items whose title and
// snippet both contain a query token, title-only, snippet-only, neither.
func rankResults(query string, items []SearchResultItem) []SearchResultItem {
	tokens := queryTokens(query)
	containsAny := func(s string) bool {
		for _, t := range tokens {
			if strings.Contains(s, t) {
				return true
			}
		}
		return false
	}
	bucket := func(it SearchResultItem) int {
		if strings.Contains(strings.ToLower(it.URL), "wikipedia.org") {
			return 0
		}
		title := strings.ToLower(it.Title)
		bodyText := strings.ToLower(it.Snippet)
		if bodyText == "" {
			bodyText = strings.ToLower(it.Content)
		}
		inTitle := containsAny(title)
		inBody := containsAny(bodyText)
		switch {
		case inTitle && inBody:
			return 1
		case inTitle:
			return 2
		case inBody:
			return 3
		default:
			return 4
		}
	}

	ranked := append([]SearchResultItem(nil), items...)
	sort.SliceStable(ranked, func(i, j int) bool {
		return bucket(ranked[i]) < bucket(ranked[j])
	})
	return ranked
}

package websearch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// syntheticBlock builds one li.b_algo block like Bing serves. destB64 must be
// the base64url payload already prefixed with "a1" in the u= parameter, or
// pass rawHref for a direct link.
func bingBlock(title, uParam, snippet string) string {
	href := "https://www.bing.com/ck/a?!&amp;&amp;p=deadbeef&amp;u=" + uParam + "&amp;ntb=1"
	snip := ""
	if snippet != "" {
		snip = `<div class="b_caption"><p class="b_lineclamp2">` + snippet + `</p></div>`
	}
	return `<li class="b_algo"><h2><a target="_blank" href="` + href + `"><strong>` + title + `</strong></a></h2>` + snip + `</li>`
}

func TestParseBingResultsRealFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/bing_results.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	items := parseBingResults(string(data), 10)
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(items), items)
	}
	if items[0].Title != "OpenCode | The open source coding agent for any model" {
		t.Errorf("item0 title = %q", items[0].Title)
	}
	if items[0].URL != "https://opencode.ai/" {
		t.Errorf("item0 URL = %q, want decoded https://opencode.ai/", items[0].URL)
	}
	if !strings.Contains(items[0].Snippet, "open source coding agent") {
		t.Errorf("item0 snippet = %q", items[0].Snippet)
	}
	if items[1].Title != "OpenCode | Download" {
		t.Errorf("item1 title = %q", items[1].Title)
	}
	if items[1].URL != "https://opencode.ai/download" {
		t.Errorf("item1 URL = %q, want https://opencode.ai/download", items[1].URL)
	}
	if !strings.Contains(items[1].Snippet, "helps you write and run code") {
		t.Errorf("item1 snippet = %q", items[1].Snippet)
	}
}

func TestDecodeBingRedirect(t *testing.T) {
	// Synthetic href in the escaped form Bing serves (&amp; entities).
	escaped := "https://www.bing.com/ck/a?!&amp;&amp;p=abc123&amp;u=a1aHR0cHM6Ly9vcGVuY29kZS5haS8&amp;ntb=1"
	if got := decodeBingRedirect(escaped); got != "https://opencode.ai/" {
		t.Errorf("escaped: got %q want https://opencode.ai/", got)
	}
	// Unescaped form.
	plain := "https://www.bing.com/ck/a?!&&p=abc123&u=a1aHR0cHM6Ly9vcGVuY29kZS5haS8&ntb=1"
	if got := decodeBingRedirect(plain); got != "https://opencode.ai/" {
		t.Errorf("plain: got %q want https://opencode.ai/", got)
	}
	// Non-redirect href passes through unchanged.
	direct := "https://example.com/page?a=1&amp;b=2"
	if got := decodeBingRedirect(direct); got != "https://example.com/page?a=1&b=2" {
		t.Errorf("direct: got %q", got)
	}
	// Bad payload falls back to the raw href.
	bad := "https://www.bing.com/ck/a?!&&p=x&u=a1!!!not-base64!!!&ntb=1"
	if got := decodeBingRedirect(bad); got != bad {
		t.Errorf("bad payload: got %q want raw href %q", got, bad)
	}
	// ck/a href without an a1 u= param falls back to raw href.
	noU := "https://www.bing.com/ck/a?!&&p=x&ntb=1"
	if got := decodeBingRedirect(noU); got != noU {
		t.Errorf("no u param: got %q want %q", got, noU)
	}
}

func TestParseBingResultsCapAndDedupe(t *testing.T) {
	// u= payloads are "a1" + base64url(destination) with padding stripped.
	// https://example.com/a -> aHR0cHM6Ly9leGFtcGxlLmNvbS9h
	// https://example.com/b -> aHR0cHM6Ly9leGFtcGxlLmNvbS9i
	body := bingBlock("Alpha", "a1aHR0cHM6Ly9leGFtcGxlLmNvbS9h", "first") +
		bingBlock("Alpha duplicate", "a1aHR0cHM6Ly9leGFtcGxlLmNvbS9h", "dup snippet") +
		bingBlock("Beta", "a1aHR0cHM6Ly9leGFtcGxlLmNvbS9i", "second")

	items := parseBingResults(body, 10)
	if len(items) != 2 {
		t.Fatalf("dedupe: got %d items, want 2: %+v", len(items), items)
	}
	if items[0].URL != "https://example.com/a" || items[1].URL != "https://example.com/b" {
		t.Errorf("order/URLs: %+v", items)
	}
	if items[0].Title != "Alpha" {
		t.Errorf("first occurrence must win, title = %q", items[0].Title)
	}

	capped := parseBingResults(body, 1)
	if len(capped) != 1 {
		t.Fatalf("cap: got %d items, want 1", len(capped))
	}
}

func TestParseBingResultsMissingSnippetTolerated(t *testing.T) {
	body := bingBlock("No Snippet Here", "a1aHR0cHM6Ly9leGFtcGxlLmNvbS9h", "")
	items := parseBingResults(body, 10)
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1: %+v", len(items), items)
	}
	if items[0].Snippet != "" {
		t.Errorf("snippet = %q, want empty", items[0].Snippet)
	}
	if items[0].URL != "https://example.com/a" {
		t.Errorf("URL = %q", items[0].URL)
	}
}

func TestParseBingResultsNoResults(t *testing.T) {
	challenge := "<html><body><p>Our systems have detected unusual traffic from your network. Please verify you are a human.</p></body></html>"
	if items := parseBingResults(challenge, 10); len(items) != 0 {
		t.Errorf("challenge page: got %d items, want 0", len(items))
	}
	if items := parseBingResults("", 10); len(items) != 0 {
		t.Errorf("empty body: got %d items, want 0", len(items))
	}
	if !looksLikeBingChallenge(challenge) {
		t.Error("challenge fixture should be classified as a challenge page")
	}
	if looksLikeBingChallenge("<html><body>nothing here</body></html>") {
		t.Error("plain empty page should not be classified as a challenge")
	}
}

func setSearchURL(t *testing.T, url string) {
	t.Helper()
	old := BingSearchURL
	BingSearchURL = url
	t.Cleanup(func() { BingSearchURL = old })
}

func TestSearchBingSuccess(t *testing.T) {
	data, err := os.ReadFile("testdata/bing_results.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var gotUA, gotQ, gotCount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotQ = r.URL.Query().Get("q")
		gotCount = r.URL.Query().Get("count")
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	setSearchURL(t, srv.URL+"/search")

	resp, err := Search(context.Background(), SearchRequest{Query: "opencode ai", Provider: "bing", MaxResults: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if resp.Provider != "bing" {
		t.Errorf("Provider = %q, want bing", resp.Provider)
	}
	if resp.Results == nil {
		t.Fatal("Results must be non-nil on success")
	}
	if resp.Total != len(resp.Results) || len(resp.Results) != 2 {
		t.Errorf("Total/len = %d/%d, want 2/2", resp.Total, len(resp.Results))
	}
	if resp.Results[0].URL != "https://opencode.ai/" {
		t.Errorf("first URL = %q, want decoded https://opencode.ai/", resp.Results[0].URL)
	}
	if gotQ != "opencode ai" {
		t.Errorf("q param = %q, want %q", gotQ, "opencode ai")
	}
	if gotCount != "10" {
		t.Errorf("count param = %q, want 10", gotCount)
	}
	if gotUA != bingUserAgent {
		t.Errorf("UA sent = %q, want bingUserAgent %q", gotUA, bingUserAgent)
	}
	if strings.Contains(gotUA, "GoRoute") {
		t.Errorf("Bing UA must not carry the GoRoute suffix, got %q", gotUA)
	}
}

func TestSearchNon200IsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "blocked", http.StatusForbidden)
	}))
	defer srv.Close()
	setSearchURL(t, srv.URL+"/search")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything", Provider: "bing"})
	if err == nil {
		t.Fatalf("want error for 403, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil on error, got %+v", resp)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error must include status, got %q", err.Error())
	}
}

func TestSearchZeroResultsIsError(t *testing.T) {
	cases := map[string]string{
		"challenge": "<html><body>unusual traffic detected, please verify you are a human</body></html>",
		"empty":     "",
		"no blocks": "<html><body><p>no results found</p></body></html>",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			setSearchURL(t, srv.URL+"/search")

			resp, err := Search(context.Background(), SearchRequest{Query: "anything", Provider: "bing"})
			if err == nil {
				t.Fatalf("want error for zero parsed results, got resp=%+v", resp)
			}
			if resp != nil {
				t.Errorf("resp must be nil on error, got %+v", resp)
			}
		})
	}
}

func TestSearchTransportErrorIsError(t *testing.T) {
	// Loopback port 1 refuses connections; hermetic, no external network.
	setSearchURL(t, "http://127.0.0.1:1/search")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything", Provider: "bing"})
	if err == nil {
		t.Fatalf("want error for transport failure, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil on error (no silent empty fallback), got %+v", resp)
	}
	if errors.Is(err, ErrInvalidRequest) {
		t.Errorf("transport failure must not match ErrInvalidRequest, got %v", err)
	}
}

func TestSearchEmptyQueryIsError(t *testing.T) {
	resp, err := Search(context.Background(), SearchRequest{Query: ""})
	if err == nil {
		t.Fatalf("want error for empty query, got resp=%+v", resp)
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("want errors.Is(err, ErrInvalidRequest), got %v", err)
	}
	if err.Error() != "query parameter is required" {
		t.Errorf("error = %q, want %q", err.Error(), "query parameter is required")
	}
}

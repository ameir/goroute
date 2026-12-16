package websearch

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// yahooRU builds a Yahoo redirect href for target, shaped like the real
// r.search.yahoo.com links (/RU=<urlencoded>/RK=../RS=.. suffixes).
func yahooRU(target string) string {
	return "https://rd.search.yahoo.com/_ylt=abc;_ylu=xyz/RV=2/RE=1798580321/RO=10/RU=" +
		url.QueryEscape(target) + "/RK=0/RS=deadbeef-"
}

func yahooBlock(title, href, snippet string) string {
	snip := ""
	if snippet != "" {
		snip = `<div class="compText aAbs"><p>` + snippet + `</p></div>`
	}
	return `<div class="dd fst relsrch"><div class="compTitle options-toggle"><a href="` + href +
		`"><h3 class="title"><span>` + title + `</span></h3></a></div>` + snip + `</div>`
}

func yandexBlock(title, href, snippet string) string {
	snip := ""
	if snippet != "" {
		snip = `<div class="b-serp-item__text">` + snippet + `</div>`
	}
	return `<li class="b-serp-item"><div class="b-serp-item__content"><h3 class="b-serp-item__title">` +
		`<a class="b-serp-item__title-link" href="` + href + `"><span>` + title + `</span></a></h3>` +
		snip + `</div></li>`
}

func setYahooURL(t *testing.T, u string) {
	t.Helper()
	old := YahooSearchURL
	YahooSearchURL = u
	t.Cleanup(func() { YahooSearchURL = old })
}

func setYandexURL(t *testing.T, u string) {
	t.Helper()
	old := YandexSearchURL
	YandexSearchURL = u
	t.Cleanup(func() { YandexSearchURL = old })
}

// htmlServer serves body for every request and records the last request's
// headers and query in the returned capture funcs' backing variables.
type reqCapture struct {
	hits       int
	userAgent  string
	accept     string
	acceptLang string
	rawURL     string
	query      url.Values
}

func captureServer(t *testing.T, cap_ *reqCapture, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap_.hits++
		cap_.userAgent = r.Header.Get("User-Agent")
		cap_.accept = r.Header.Get("Accept")
		cap_.acceptLang = r.Header.Get("Accept-Language")
		cap_.rawURL = r.URL.String()
		cap_.query = r.URL.Query()
		if status != http.StatusOK {
			http.Error(w, "engine down", status)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestParseYahooResultsRealFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/yahoo_results.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	items := parseYahooResults(string(data), 10)
	// Fixture holds one Bing-aclick ad block first (must be skipped) plus
	// three organic results.
	if len(items) != 3 {
		t.Fatalf("got %d items, want 3: %+v", len(items), items)
	}
	want := []struct{ title, url string }{
		{"OpenCode | The open source coding agent for any model", "https://opencode.ai/"},
		{"OpenCode | Download", "https://opencode.ai/download"},
		{"OpenCode | Open Source AI Coding Agent", "https://opencode-ai.com/en/"},
	}
	for i, w := range want {
		if items[i].Title != w.title {
			t.Errorf("item%d title = %q, want %q", i, items[i].Title, w.title)
		}
		if items[i].URL != w.url {
			t.Errorf("item%d URL = %q, want decoded %q", i, items[i].URL, w.url)
		}
		if items[i].Snippet == "" {
			t.Errorf("item%d snippet unexpectedly empty", i)
		}
	}
	if !strings.Contains(items[0].Snippet, "open source coding agent") {
		t.Errorf("item0 snippet = %q", items[0].Snippet)
	}
	if items[0].Content != items[0].Snippet {
		t.Errorf("Content must mirror Snippet, got %q vs %q", items[0].Content, items[0].Snippet)
	}
}

func TestParseYahooResultsSynthetic(t *testing.T) {
	body := yahooBlock("Ad Result", yahooRU("https://www.bing.com/aclick?ld=xyz"), "buy things") +
		yahooBlock("Direct Link", "https://example.com/direct?a=1&amp;b=2", "direct snippet") +
		yahooBlock("Redirect Link", yahooRU("https://example.com/redirect?x=1&y=2"), "") +
		yahooBlock("Redirect Link Dup", yahooRU("https://example.com/redirect?x=1&y=2"), "dup")

	items := parseYahooResults(body, 10)
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2 (aclick skipped, dupe dropped): %+v", len(items), items)
	}
	if items[0].Title != "Direct Link" || items[0].URL != "https://example.com/direct?a=1&b=2" {
		t.Errorf("item0 = %+v, want direct href passed through unescaped", items[0])
	}
	if items[0].Snippet != "direct snippet" {
		t.Errorf("item0 snippet = %q", items[0].Snippet)
	}
	if items[1].Title != "Redirect Link" || items[1].URL != "https://example.com/redirect?x=1&y=2" {
		t.Errorf("item1 = %+v, want RU-decoded URL with first occurrence winning", items[1])
	}
	if items[1].Snippet != "" {
		t.Errorf("item1 snippet = %q, want empty (missing snippet tolerated)", items[1].Snippet)
	}

	capped := parseYahooResults(body, 1)
	if len(capped) != 1 {
		t.Fatalf("cap: got %d items, want 1", len(capped))
	}
	if items := parseYahooResults("<html><body>no results here</body></html>", 10); len(items) != 0 {
		t.Errorf("empty page: got %d items, want 0", len(items))
	}
}

func TestDecodeYahooRedirect(t *testing.T) {
	cases := []struct{ in, want string }{
		{yahooRU("https://example.com/a/b?x=1&y=2"), "https://example.com/a/b?x=1&y=2"},
		{"https://example.com/plain?a=1&amp;b=2", "https://example.com/plain?a=1&b=2"},
		{"https://example.com/no-ru-here", "https://example.com/no-ru-here"},
		// RU segment with a bad escape falls back to the raw href.
		{"https://rd.search.yahoo.com/x/RU=%zz/RK=0/RS=y", "https://rd.search.yahoo.com/x/RU=%zz/RK=0/RS=y"},
		// RU= with an empty segment falls back to the raw href.
		{"https://rd.search.yahoo.com/x/RU=/RK=0", "https://rd.search.yahoo.com/x/RU=/RK=0"},
	}
	for _, c := range cases {
		if got := decodeYahooRedirect(c.in); got != c.want {
			t.Errorf("decodeYahooRedirect(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseYandexResultsRealFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/yandex_results.html")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	items := parseYandexResults(string(data), 10)
	if len(items) != 3 {
		t.Fatalf("got %d items, want 3: %+v", len(items), items)
	}
	if items[0].Title != "OpenCode | The open source coding agent for any model" {
		t.Errorf("item0 title = %q", items[0].Title)
	}
	if items[0].URL != "https://opencode.ai/" {
		t.Errorf("item0 URL = %q, want https://opencode.ai/", items[0].URL)
	}
	if !strings.Contains(items[0].Snippet, "open source coding agent") {
		t.Errorf("item0 snippet = %q", items[0].Snippet)
	}
	if items[1].URL != "https://github.com/anomalyco/opencode" {
		t.Errorf("item1 URL = %q", items[1].URL)
	}
	if !strings.Contains(items[1].Title, "anomalyco") {
		t.Errorf("item1 title = %q", items[1].Title)
	}
	if items[2].URL != "https://www.youtube.com/watch?v=QzqaZshQcJI" {
		t.Errorf("item2 URL = %q", items[2].URL)
	}
	if !strings.Contains(items[2].Title, "YouTube") {
		t.Errorf("item2 title = %q", items[2].Title)
	}
	if items[0].Content != items[0].Snippet {
		t.Errorf("Content must mirror Snippet, got %q vs %q", items[0].Content, items[0].Snippet)
	}
}

func TestParseYandexResultsSynthetic(t *testing.T) {
	// Block 1 contains a nested li before its text div; block-boundary
	// slicing must keep it inside block 1. The orphan block has no h3 a
	// and must be skipped without disturbing its neighbours.
	nested := `<li class="b-serp-item"><div class="b-serp-item__content">` +
		`<h3 class="b-serp-item__title"><a href="https://example.com/a"><span>Alpha</span></a></h3>` +
		`<ul><li class="b-serp-item__sub">nested junk</li></ul>` +
		`<div class="b-serp-item__text">alpha snippet</div></div></li>`
	orphan := `<li class="b-serp-item"><div class="b-serp-item__text">orphan text</div></li>`
	adv := `<li class="b-serp-item_adv"><h3><a href="https://example.com/ad">Sponsored</a></h3>` +
		`<div class="b-serp-item__text">ad text</div></li>`
	clck := yandexBlock("Clickbait", "https://yandex.com/clck/jsredir?from=x", "clck text")
	good := yandexBlock("Beta", "https://example.com/b", "")

	body := nested + orphan + adv + clck + good
	items := parseYandexResults(body, 10)
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2 (orphan/adv/clck skipped): %+v", len(items), items)
	}
	if items[0].Title != "Alpha" || items[0].URL != "https://example.com/a" {
		t.Errorf("item0 = %+v, want nested-li block parsed as Alpha", items[0])
	}
	if items[0].Snippet != "alpha snippet" {
		t.Errorf("item0 snippet = %q", items[0].Snippet)
	}
	if items[1].Title != "Beta" || items[1].URL != "https://example.com/b" {
		t.Errorf("item1 = %+v", items[1])
	}
	if items[1].Snippet != "" {
		t.Errorf("item1 snippet = %q, want empty (missing snippet tolerated)", items[1].Snippet)
	}
	if got := parseYandexResults("", 10); len(got) != 0 {
		t.Errorf("empty body: got %d items, want 0", len(got))
	}
}

func TestSelectEngines(t *testing.T) {
	cases := []struct {
		provider string
		want     []string
		wantErr  bool
	}{
		{"", []string{"yahoo", "yandex"}, false},
		{"auto", []string{"yahoo", "yandex"}, false},
		{"all", []string{"yahoo", "yandex"}, false},
		{"AUTO", []string{"yahoo", "yandex"}, false},
		{"yahoo", []string{"yahoo"}, false},
		{"yandex", []string{"yandex"}, false},
		{"bing", []string{"bing"}, false},
		{"yahoo,yandex", []string{"yahoo", "yandex"}, false},
		{"yandex,yahoo", []string{"yandex", "yahoo"}, false},
		{" yahoo , bing ", []string{"yahoo", "bing"}, false},
		{"yahoo,yahoo", []string{"yahoo"}, false},
		{"google", nil, true},
		{"yahoo,google", nil, true},
	}
	for _, c := range cases {
		got, err := selectEngines(c.provider)
		if c.wantErr {
			if err == nil {
				t.Errorf("selectEngines(%q): want error, got %v", c.provider, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("selectEngines(%q): unexpected error %v", c.provider, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("selectEngines(%q) = %v, want %v", c.provider, got, c.want)
		}
	}
}

func TestRankResultsBuckets(t *testing.T) {
	items := []SearchResultItem{
		{Title: "unrelated", URL: "https://example.com/none", Snippet: "nothing here"},
		{Title: "kubernetes only title", URL: "https://example.com/title", Snippet: "nothing"},
		{Title: "plain", URL: "https://example.com/body", Snippet: "kubernetes inside"},
		{Title: "kubernetes both", URL: "https://example.com/both", Snippet: "kubernetes too"},
		{Title: "plain wiki", URL: "https://en.wikipedia.org/wiki/Kubernetes", Snippet: "nothing"},
	}
	ranked := rankResults("kubernetes guide", items)
	want := []string{
		"https://en.wikipedia.org/wiki/Kubernetes",
		"https://example.com/both",
		"https://example.com/title",
		"https://example.com/body",
		"https://example.com/none",
	}
	var got []string
	for _, it := range ranked {
		got = append(got, it.URL)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ranked URLs = %v, want %v", got, want)
	}
	// Input slice must not be reordered.
	if items[0].URL != "https://example.com/none" {
		t.Errorf("rankResults mutated its input: %+v", items[0])
	}
}

// The default (no Provider) search must query Yahoo and Yandex in
// parallel over plain-http httptest seams (proving the shared uTLS client
// works for http:// URLs), merge, dedupe by URL, rank wikipedia-first
// then by token match, and send the verified browser headers/params.
func TestSearchDefaultMergeDedupeRank(t *testing.T) {
	const query = "kubernetes ingress controller"

	yahooBody := yahooBlock("Random Hotel Deals", yahooRU("https://example.com/hotel"), "book cheap hotels now") +
		yahooBlock("Kubernetes Ingress Guide", yahooRU("https://example.com/k8s-ingress"), "all about kubernetes routing")
	yandexBody := yandexBlock("Ingress Controller Reference", "https://example.com/ingress-ref", "reference for controller setup") +
		yandexBlock("Hotel Deals Dupe", "https://example.com/hotel", "duplicate hotel snippet") +
		yandexBlock("Some Page", "https://en.wikipedia.org/wiki/Ingress_(networking)", "encyclopedia entry")

	var yCap, xCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusOK, yahooBody)
	xSrv := captureServer(t, &xCap, http.StatusOK, yandexBody)
	setYahooURL(t, ySrv.URL+"/search")
	setYandexURL(t, xSrv.URL+"/search/site/")

	resp, err := Search(context.Background(), SearchRequest{Query: query, MaxResults: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if resp == nil || resp.Results == nil {
		t.Fatal("resp and Results must be non-nil on success")
	}
	if resp.Provider != "yahoo,yandex" {
		t.Errorf("Provider = %q, want yahoo,yandex", resp.Provider)
	}
	if resp.Query != query {
		t.Errorf("Query echoed = %q, want %q", resp.Query, query)
	}
	wantURLs := []string{
		"https://en.wikipedia.org/wiki/Ingress_(networking)", // wikipedia first
		"https://example.com/k8s-ingress",                    // title+snippet token match
		"https://example.com/ingress-ref",                    // title+snippet token match, stable after
		"https://example.com/hotel",                          // no token match; yahoo copy wins the dedupe
	}
	if resp.Total != len(wantURLs) || len(resp.Results) != len(wantURLs) {
		t.Fatalf("Total/len = %d/%d, want %d: %+v", resp.Total, len(resp.Results), len(wantURLs), resp.Results)
	}
	for i, w := range wantURLs {
		if resp.Results[i].URL != w {
			t.Errorf("result[%d].URL = %q, want %q (full order: %+v)", i, resp.Results[i].URL, w, resp.Results)
		}
	}
	if resp.Results[3].Title != "Random Hotel Deals" {
		t.Errorf("deduped hotel title = %q, want the first (yahoo) occurrence", resp.Results[3].Title)
	}

	// Verified request shapes.
	if yCap.hits != 1 || xCap.hits != 1 {
		t.Errorf("hits yahoo=%d yandex=%d, want 1/1", yCap.hits, xCap.hits)
	}
	for name, c := range map[string]*reqCapture{"yahoo": &yCap, "yandex": &xCap} {
		if c.userAgent != browserUserAgent {
			t.Errorf("%s UA = %q, want browser UA %q", name, c.userAgent, browserUserAgent)
		}
		if c.acceptLang != browserAcceptLanguage {
			t.Errorf("%s Accept-Language = %q, want %q", name, c.acceptLang, browserAcceptLanguage)
		}
		if !strings.Contains(c.accept, "text/html") {
			t.Errorf("%s Accept = %q, want an html Accept header", name, c.accept)
		}
	}
	if got := yCap.query.Get("p"); got != query {
		t.Errorf("yahoo p param = %q, want %q", got, query)
	}
	if got := xCap.query.Get("text"); got != query {
		t.Errorf("yandex text param = %q, want %q", got, query)
	}
	if got := xCap.query.Get("web"); got != "1" {
		t.Errorf("yandex web param = %q, want 1", got)
	}
	sid, err := strconv.Atoi(xCap.query.Get("searchid"))
	if err != nil || sid < 1000000 || sid > 9999999 {
		t.Errorf("yandex searchid = %q (err %v), want numeric in [1000000,9999999]", xCap.query.Get("searchid"), err)
	}
}

func TestSearchProviderSelection(t *testing.T) {
	yahooBody := yahooBlock("Yahoo Only", yahooRU("https://example.com/y"), "yahoo snippet")
	yandexBody := yandexBlock("Yandex Only", "https://example.com/x", "yandex snippet")

	tests := []struct {
		name         string
		provider     string
		wantProvider string
		wantYHits    int
		wantXHits    int
		wantAnywhere string
	}{
		{"yahoo only", "yahoo", "yahoo", 1, 0, "https://example.com/y"},
		{"yandex only", "yandex", "yandex", 0, 1, "https://example.com/x"},
		{"both listed", "yahoo,yandex", "yahoo,yandex", 1, 1, ""},
		{"reversed order", "yandex,yahoo", "yandex,yahoo", 1, 1, ""},
		{"auto is default set", "auto", "yahoo,yandex", 1, 1, ""},
		{"all is default set", "all", "yahoo,yandex", 1, 1, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var yCap, xCap reqCapture
			ySrv := captureServer(t, &yCap, http.StatusOK, yahooBody)
			xSrv := captureServer(t, &xCap, http.StatusOK, yandexBody)
			setYahooURL(t, ySrv.URL+"/search")
			setYandexURL(t, xSrv.URL+"/search/site/")

			resp, err := Search(context.Background(), SearchRequest{Query: "anything goes", Provider: tc.provider})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if resp.Provider != tc.wantProvider {
				t.Errorf("Provider = %q, want %q", resp.Provider, tc.wantProvider)
			}
			if yCap.hits != tc.wantYHits || xCap.hits != tc.wantXHits {
				t.Errorf("hits yahoo=%d yandex=%d, want %d/%d", yCap.hits, xCap.hits, tc.wantYHits, tc.wantXHits)
			}
			if tc.wantAnywhere != "" {
				found := false
				for _, r := range resp.Results {
					if r.URL == tc.wantAnywhere {
						found = true
					}
				}
				if !found {
					t.Errorf("results %+v do not contain %q", resp.Results, tc.wantAnywhere)
				}
			}
		})
	}
}

func TestSearchUnknownProviderIsError(t *testing.T) {
	resp, err := Search(context.Background(), SearchRequest{Query: "anything", Provider: "google"})
	if err == nil {
		t.Fatalf("want error for unknown provider, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil on error, got %+v", resp)
	}
	if !strings.Contains(err.Error(), "google") {
		t.Errorf("error should name the unknown provider, got %q", err.Error())
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("want errors.Is(err, ErrInvalidRequest), got %v", err)
	}
}

func TestSearchOneEngineFailsStillSucceeds(t *testing.T) {
	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	var yCap, xCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusInternalServerError, "")
	xSrv := captureServer(t, &xCap, http.StatusOK, yandexBlock("Yandex Only", "https://example.com/x", "yandex snippet"))
	setYahooURL(t, ySrv.URL+"/search")
	setYandexURL(t, xSrv.URL+"/search/site/")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything goes"})
	if err != nil {
		t.Fatalf("Search with one failed engine: %v", err)
	}
	if resp.Provider != "yandex" {
		t.Errorf("Provider = %q, want yandex (only contributor)", resp.Provider)
	}
	if resp.Total != 1 || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/x" {
		t.Fatalf("want the single yandex result, got %+v", resp)
	}
	if !strings.Contains(logBuf.String(), "engine yahoo failed") {
		t.Errorf("expected a log line for the failed yahoo engine, got %q", logBuf.String())
	}
}

func TestSearchAllEnginesFailIsError(t *testing.T) {
	var yCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusInternalServerError, "")
	setYahooURL(t, ySrv.URL+"/search")
	// Loopback port 1 refuses connections: hermetic transport failure.
	setYandexURL(t, "http://127.0.0.1:1/search/site/")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything goes"})
	if err == nil {
		t.Fatalf("want error when every engine fails, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil when every engine fails, got %+v", resp)
	}
	for _, name := range []string{"yahoo", "yandex"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error must include the %s failure, got %q", name, err.Error())
		}
	}
}

func TestSearchZeroResultsEverywhereIsError(t *testing.T) {
	var yCap, xCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusOK, "<html><body>nothing</body></html>")
	xSrv := captureServer(t, &xCap, http.StatusOK, "<html><body>empty shell</body></html>")
	setYahooURL(t, ySrv.URL+"/search")
	setYandexURL(t, xSrv.URL+"/search/site/")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything goes"})
	if err == nil {
		t.Fatalf("want error when every engine parses zero results, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil on zero results, got %+v", resp)
	}
}

func TestSearchMaxResultsCap(t *testing.T) {
	var yBody, xBody strings.Builder
	for i := 0; i < 3; i++ {
		yBody.WriteString(yahooBlock("Yahoo "+strconv.Itoa(i), yahooRU("https://example.com/y"+strconv.Itoa(i)), "snip"))
		xBody.WriteString(yandexBlock("Yandex "+strconv.Itoa(i), "https://example.com/x"+strconv.Itoa(i), "snip"))
	}
	var yCap, xCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusOK, yBody.String())
	xSrv := captureServer(t, &xCap, http.StatusOK, xBody.String())
	setYahooURL(t, ySrv.URL+"/search")
	setYandexURL(t, xSrv.URL+"/search/site/")

	resp, err := Search(context.Background(), SearchRequest{Query: "anything goes", MaxResults: 3})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if resp.Total != 3 || len(resp.Results) != 3 {
		t.Fatalf("capped Total/len = %d/%d, want 3/3: %+v", resp.Total, len(resp.Results), resp.Results)
	}
	if resp.Results == nil {
		t.Fatal("Results must be non-nil on success")
	}
}

func TestSearchContextCancelled(t *testing.T) {
	var yCap reqCapture
	ySrv := captureServer(t, &yCap, http.StatusOK, yahooBlock("Slow", yahooRU("https://example.com/y"), "snip"))
	setYahooURL(t, ySrv.URL+"/search")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	resp, err := Search(ctx, SearchRequest{Query: "anything", Provider: "yahoo"})
	if err == nil {
		t.Fatalf("want error for cancelled context, got resp=%+v", resp)
	}
	if resp != nil {
		t.Errorf("resp must be nil on cancellation, got %+v", resp)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("cancelled Search took %v, want prompt return", elapsed)
	}
}

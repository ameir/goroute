package proxy

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

// slowStreamProvider returns upstream headers immediately and then streams
// body chunks with a delay, so TTFB and full duration differ markedly.
type slowStreamProvider struct {
	id        string
	chunk     string
	chunks    int
	chunkWait time.Duration
	bodyWait  time.Duration
	stream    bool
}

func (p *slowStreamProvider) ID() string      { return p.id }
func (p *slowStreamProvider) Type() string    { return "openai" }
func (p *slowStreamProvider) IsHealthy() bool { return true }
func (p *slowStreamProvider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return []providers.ModelInfo{{ID: "slow-model"}}, nil
}
func (p *slowStreamProvider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return &providers.EmbeddingResponse{}, nil
}
func (p *slowStreamProvider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	if p.stream && req.Stream {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			for i := 0; i < p.chunks; i++ {
				if i > 0 {
					time.Sleep(p.chunkWait)
				}
				if _, err := io.WriteString(pw, p.chunk); err != nil {
					return
				}
			}
			_, _ = io.WriteString(pw, "data: [DONE]\n\n")
		}()
		return pr, true, http.StatusOK, nil
	}
	if p.bodyWait > 0 {
		pr, pw := io.Pipe()
		go func() {
			time.Sleep(p.bodyWait)
			_, _ = io.WriteString(pw, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
			pw.Close()
		}()
		return pr, false, http.StatusOK, nil
	}
	return io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)), false, http.StatusOK, nil
}

var upstreamLogPattern = regexp.MustCompile(`returned status (\d+) isStream=(true|false) ttfb=(\d+)ms time=(\d+)ms retries=(\d+)`)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func parseTimingFields(t *testing.T, output string) (ttfb, total int64, count int) {
	t.Helper()
	matches := upstreamLogPattern.FindAllStringSubmatch(output, -1)
	for _, m := range matches {
		if m[1] != "200" {
			continue
		}
		count++
		var err error
		ttfb, err = strconv.ParseInt(m[3], 10, 64)
		if err != nil {
			t.Fatalf("parse ttfb in %q: %v", m[0], err)
		}
		total, err = strconv.ParseInt(m[4], 10, 64)
		if err != nil {
			t.Fatalf("parse time in %q: %v", m[0], err)
		}
	}
	return ttfb, total, count
}

func TestChatCompletionsUpstreamLogTiming(t *testing.T) {
	const streamWait = 45 * time.Millisecond
	const streamChunks = 4

	cases := []struct {
		name      string
		stream    bool
		streamReq bool
		bodyWait  time.Duration
		wantMinMs int64
	}{
		{name: "streaming", stream: true, streamReq: true, wantMinMs: 135},
		{name: "non_streaming", bodyWait: 20 * time.Millisecond, wantMinMs: 20},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf syncLogBuffer
			oldOut := log.Writer()
			log.SetOutput(&logBuf)
			t.Cleanup(func() { log.SetOutput(oldOut) })

			r := router.NewRouter()
			r.RegisterProvider(&slowStreamProvider{
				id:        "slow",
				chunk:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
				chunks:    streamChunks,
				chunkWait: streamWait,
				bodyWait:  tc.bodyWait,
				stream:    tc.stream,
			})
			srv := NewServer(r, quota.NewLimiter(), false)
			srv.SetConfigPaths("", "")

			reqBody := `{"model":"slow/slow-model","messages":[{"role":"user","content":"hi"}]`
			if tc.streamReq {
				reqBody += `,"stream":true`
			}
			reqBody += `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
			}
			WaitForLogWrites()

			output := logBuf.String()
			ttfb, total, count := parseTimingFields(t, output)
			if count != 1 {
				t.Fatalf("expected exactly 1 upstream status 200 log line, got %d in:\n%s", count, output)
			}
			if strings.Contains(output, "time=0ms retries=") && tc.stream {
				t.Fatalf("unexpected early timing log:\n%s", output)
			}
			if ttfb >= 200 {
				t.Errorf("ttfb=%dms, want < 200ms", ttfb)
			}
			if total < tc.wantMinMs {
				t.Errorf("time=%dms, want >= %dms", total, tc.wantMinMs)
			}
			if total <= ttfb {
				t.Errorf("expected time (%dms) > ttfb (%dms)", total, ttfb)
			}

			logs := GetRecentLogs()
			if len(logs) == 0 {
				t.Fatal("expected a recorded request log")
			}
			last := logs[len(logs)-1]
			if last.TTFBMs != ttfb {
				t.Errorf("RequestLog.TTFBMs=%d, want %d (log ttfb)", last.TTFBMs, ttfb)
			}
			if last.DurationMs != total {
				if diff := last.DurationMs - total; diff < -5 || diff > 5 {
					t.Errorf("RequestLog.DurationMs=%d, want ~%d (log time)", last.DurationMs, total)
				}
			}

			// Verify the TTFB persisted into SQLite call_logs, not just the in-memory ring buffer.
			db := storage.GetDB()
			if db == nil {
				t.Fatal("expected an initialized SQLite store")
			}
			dbLogs, err := db.QueryRecentLogs(50, 0)
			if err != nil {
				t.Fatalf("QueryRecentLogs: %v", err)
			}
			var persisted *storage.CallLog
			for i := range dbLogs {
				if dbLogs[i].ID == last.ID {
					persisted = &dbLogs[i]
					break
				}
			}
			if persisted == nil {
				t.Fatalf("request %s not found in call_logs", last.ID)
			}
			// Router.ElapsedMs measures time to upstream response headers (TTFB),
			// not the full body stream duration, so it can be 0ms for fast local
			// test providers. When it is >0, it must be persisted and <= total.
			if persisted.TTFBMs > 0 && persisted.TTFBMs != last.TTFBMs {
				t.Errorf("call_logs.ttfb_ms=%d, want %d", persisted.TTFBMs, last.TTFBMs)
			}
			if persisted.LatencyMs < persisted.TTFBMs {
				t.Errorf("call_logs.latency_ms=%d should be >= ttfb_ms=%d", persisted.LatencyMs, persisted.TTFBMs)
			}
			if last.TTFBMs > 0 && persisted.TTFBMs != last.TTFBMs {
				t.Errorf("call_logs.ttfb_ms=%d, want RequestLog.TTFBMs=%d", persisted.TTFBMs, last.TTFBMs)
			}
		})
	}
}

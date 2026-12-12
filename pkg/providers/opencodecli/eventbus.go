package opencodecli

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Shared subscriber for the local service's server-sent event stream
// (GET /api/event on the same base URL the session API uses; `/event`
// is the v1 server's path and returns dashboard HTML here).
//
// One connection is shared by every in-flight turn of this provider
// instance: the service publishes all sessions' events on the single
// stream, frames are fanned out by session id to per-turn subscriber
// channels, and the connection loop exits as soon as the last
// subscriber leaves (no idle goroutine or socket is kept between
// turns). A caller subscribes BEFORE posting its prompt and waits for
// ready (the `server.connected` frame, or any first line such as a
// `: heartbeat` comment), because the service does not replay events:
// a prompt posted before the stream is live would lose its early
// frames. If the stream dies mid-turn the loop reconnects with
// bounded backoff and keeps delivering; the caller's generation
// budget remains the hard bound on the whole turn.
//
// A 404 from /api/event means the service predates the endpoint: the
// bus marks itself unavailable (one log line per endpoint) so the
// caller falls back to the legacy message poll for that turn. Any
// other failure is transient and retried until the caller's deadline.
type eventBus struct {
	p *Provider

	mu        sync.Mutex
	subs      map[string]map[*eventSubscriber]struct{}
	runCancel context.CancelFunc
	runGen    int

	// connected/unavailable describe the current connection attempt
	// generation. stateCh is closed and replaced on every transition
	// so waitReady can re-check under the lock.
	connected   bool
	unavailable bool
	unavailEP   string
	stateCh     chan struct{}

	// One fallback log line per endpoint the bus has ever seen fail.
	loggedUnavail   bool
	loggedUnavailEP string
}

type eventSubscriber struct {
	ch   chan eventFrame
	done chan struct{} // closed on unsubscribe, unblocks a dispatch send
}

// eventFrame is one parsed SSE data frame. Payload is the frame's
// `data` (v2 service) or `properties` (v1 server) object, or the
// top-level object when neither is present.
type eventFrame struct {
	Type      string
	Payload   map[string]any
	SessionID string
}

// Test seams (shrunk by tests, like pollInterval). Atomic because
// the bus loop goroutine reads them without a happens-before edge to
// a later test's restore write.
var (
	eventReadyTimeoutNs   atomic.Int64
	eventBackoffFn        atomic.Value // func(int) time.Duration
	eventSubscriberBuffer = 512
)

func eventReadyTimeout() time.Duration {
	return time.Duration(eventReadyTimeoutNs.Load())
}

func setEventReadyTimeout(d time.Duration) {
	eventReadyTimeoutNs.Store(int64(d))
}

func init() {
	setEventReadyTimeout(5 * time.Second)
	eventBackoffFn.Store(defaultEventBackoff)
}

func eventBackoff(attempt int) time.Duration {
	if f, ok := eventBackoffFn.Load().(func(int) time.Duration); ok && f != nil {
		return f(attempt)
	}
	return defaultEventBackoff(attempt)
}

func defaultEventBackoff(attempt int) time.Duration {
	d := 250 * time.Millisecond * time.Duration(attempt)
	if d > 5*time.Second {
		d = 5 * time.Second
	}
	if d < 250*time.Millisecond {
		d = 250 * time.Millisecond
	}
	return d
}

func newEventBus(p *Provider) *eventBus {
	return &eventBus{
		p:       p,
		subs:    make(map[string]map[*eventSubscriber]struct{}),
		stateCh: make(chan struct{}),
	}
}

// events returns the provider's shared event bus, lazily created for
// zero-value providers (mirrors sessions()).
func (p *Provider) events() *eventBus {
	p.busMu.Lock()
	defer p.busMu.Unlock()
	if p.bus == nil {
		p.bus = newEventBus(p)
	}
	return p.bus
}

// subscribe registers a new fan-out channel for sessionID, starting
// the shared connection loop if needed. The returned unsubscribe
// func is idempotent and must be called on every exit path.
func (b *eventBus) subscribe(sessionID string) (*eventSubscriber, func()) {
	sub := &eventSubscriber{
		ch:   make(chan eventFrame, eventSubscriberBuffer),
		done: make(chan struct{}),
	}
	b.mu.Lock()
	set := b.subs[sessionID]
	if set == nil {
		set = make(map[*eventSubscriber]struct{})
		b.subs[sessionID] = set
	}
	set[sub] = struct{}{}
	if b.runCancel == nil {
		b.startLoopLocked()
	}
	b.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			if set := b.subs[sessionID]; set != nil {
				delete(set, sub)
				if len(set) == 0 {
					delete(b.subs, sessionID)
				}
			}
			close(sub.done)
			if len(b.subs) == 0 {
				b.stopLoopLocked()
			}
			b.mu.Unlock()
		})
	}
	return sub, unsubscribe
}

type readyOutcome int

const (
	readyConnected readyOutcome = iota
	readyUnavailable
	readyTimeout
	readyCtxDone
)

// waitReady blocks until the shared stream is live (connected),
// known-unavailable (404), the ready timeout fires, or ctx expires.
// It is the subscribe-before-prompt gate: callers must not post
// prompt_async until it reports readyConnected.
func (b *eventBus) waitReady(ctx context.Context) readyOutcome {
	timer := time.NewTimer(eventReadyTimeout())
	defer timer.Stop()
	for {
		b.mu.Lock()
		if b.connected {
			b.mu.Unlock()
			return readyConnected
		}
		if b.unavailable {
			b.mu.Unlock()
			return readyUnavailable
		}
		ch := b.stateCh
		b.mu.Unlock()
		select {
		case <-ch:
			continue
		case <-ctx.Done():
			return readyCtxDone
		case <-timer.C:
			return readyTimeout
		}
	}
}

// subscriberCount reports the total live subscriptions (tests).
func (b *eventBus) subscriberCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, set := range b.subs {
		n += len(set)
	}
	return n
}

// running reports whether the connection loop is active (tests).
func (b *eventBus) running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runCancel != nil
}

func (b *eventBus) broadcastLocked() {
	close(b.stateCh)
	b.stateCh = make(chan struct{})
}

func (b *eventBus) startLoopLocked() {
	b.runGen++
	gen := b.runGen
	ctx, cancel := context.WithCancel(context.Background())
	b.runCancel = cancel
	// Fresh probe on every (re)start so a service upgraded while we
	// were idle is picked up instead of being stuck on an old 404.
	b.connected = false
	b.unavailable = false
	b.unavailEP = ""
	b.broadcastLocked()
	go b.run(gen, ctx)
}

func (b *eventBus) stopLoopLocked() {
	if b.runCancel != nil {
		b.runCancel()
		b.runCancel = nil
	}
	b.connected = false
	b.broadcastLocked()
}

// currentGenLocked reports whether gen is the live loop generation.
func (b *eventBus) isCurrentLocked(gen int) bool {
	return gen == b.runGen && b.runCancel != nil
}

func (b *eventBus) setConnected(gen int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isCurrentLocked(gen) || b.connected {
		return
	}
	b.connected = true
	b.unavailable = false
	b.broadcastLocked()
}

func (b *eventBus) clearConnected(gen int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isCurrentLocked(gen) {
		return
	}
	if b.connected {
		b.connected = false
		b.broadcastLocked()
	}
}

func (b *eventBus) markUnavailable(gen int, endpoint string) {
	b.mu.Lock()
	logIt := !b.loggedUnavail || b.loggedUnavailEP != endpoint
	if logIt {
		b.loggedUnavail = true
		b.loggedUnavailEP = endpoint
	}
	changed := b.isCurrentLocked(gen) && (!b.unavailable || b.unavailEP != endpoint)
	if changed {
		b.unavailable = true
		b.unavailEP = endpoint
		b.connected = false
		b.broadcastLocked()
	}
	b.mu.Unlock()
	if logIt {
		log.Printf("[opencode-cli] /api/event unavailable at %s (404); falling back to message poll", endpoint)
	}
}

func (b *eventBus) run(gen int, ctx context.Context) {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		b.mu.Lock()
		hasSubs := len(b.subs) > 0
		current := b.isCurrentLocked(gen)
		b.mu.Unlock()
		if !hasSubs || !current {
			return
		}

		b.connectOnce(gen, ctx)
		b.clearConnected(gen)

		if ctx.Err() != nil {
			return
		}
		attempt++
		select {
		case <-ctx.Done():
			return
		case <-time.After(eventBackoff(attempt)):
		}
	}
}

// connectOnce performs one GET /api/event attempt and, on a 200,
// consumes the stream until it ends or ctx is cancelled.
func (b *eventBus) connectOnce(gen int, ctx context.Context) {
	endpointURL, password, err := b.p.endpoint(ctx)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL+"/api/event", nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	for k, v := range b.p.headers {
		req.Header.Set(k, v)
	}
	if h := basicAuthHeader(password); h != "" {
		req.Header.Set("Authorization", h)
	}
	client := eventHTTPClient(b.p)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		b.markUnavailable(gen, endpointURL)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return
	}
	b.consume(gen, ctx, resp.Body)
}

// eventHTTPClient returns a client with no overall timeout for the
// long-lived SSE body (the provider client caps a whole request at
// 10m). Cancellation comes from ctx. A custom Transport configured
// on the provider client is preserved.
func eventHTTPClient(p *Provider) *http.Client {
	if p.client != nil && p.client.Transport != nil {
		return &http.Client{Transport: p.client.Transport}
	}
	return &http.Client{}
}

func (b *eventBus) consume(gen int, ctx context.Context, body io.Reader) {
	r := bufio.NewReaderSize(body, 32*1024)
	var dataLines []string
	sawReadyLine := false
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			trimmed := strings.TrimRight(line, "\r\n")
			if !sawReadyLine && (strings.HasPrefix(trimmed, "data:") || strings.HasPrefix(trimmed, ":")) {
				// The service sends server.connected (a data
				// frame) or a `: heartbeat` comment
				// immediately: the first such line means the
				// stream is live. Non-SSE bytes (e.g. an HTML
				// error page served with 200) never mark ready.
				sawReadyLine = true
				b.setConnected(gen)
			}
			switch {
			case trimmed == "":
				if len(dataLines) > 0 {
					b.handleFrame(gen, ctx, dataLines)
					dataLines = nil
				}
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimSpace(trimmed[len("data:"):]))
			default:
				// Comments (`: heartbeat`) and SSE fields we
				// do not use (event:, id:, retry:).
			}
		}
		if err != nil {
			return
		}
	}
}

func (b *eventBus) handleFrame(gen int, ctx context.Context, dataLines []string) {
	raw := strings.Join(dataLines, "\n")
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return
	}
	frame := parseEventFrame(m)
	if frame.Type == "server.connected" {
		b.setConnected(gen)
		return
	}
	b.dispatch(gen, ctx, frame)
}

// dispatch delivers a frame to every subscriber of its session. A
// terminal frame without a session id is delivered only when exactly
// one session has subscribers, so concurrent turns can never be
// terminated by each other's idle/error frames.
func (b *eventBus) dispatch(gen int, ctx context.Context, frame eventFrame) {
	b.mu.Lock()
	targets := b.subs[frame.SessionID]
	if frame.SessionID == "" && (frame.Type == "session.idle" || frame.Type == "session.error") && len(b.subs) == 1 {
		for _, set := range b.subs {
			targets = set
			break
		}
	}
	if len(targets) == 0 {
		b.mu.Unlock()
		return
	}
	subs := make([]*eventSubscriber, 0, len(targets))
	for s := range targets {
		subs = append(subs, s)
	}
	b.mu.Unlock()

	for _, sub := range subs {
		select {
		case sub.ch <- frame:
		case <-sub.done:
		case <-ctx.Done():
			return
		}
	}
}

// parseEventFrame normalizes one decoded SSE payload. The v2 service
// wraps fields as {"id","type","data":{...}}; the v1 server uses
// {"type","properties":{...}}. Both are unwrapped to the inner map.
func parseEventFrame(m map[string]any) eventFrame {
	typ, _ := m["type"].(string)
	payload := m
	if d, ok := m["data"].(map[string]any); ok {
		payload = d
	} else if pr, ok := m["properties"].(map[string]any); ok {
		payload = pr
	}
	return eventFrame{Type: typ, Payload: payload, SessionID: eventSessionID(payload)}
}

// eventSessionID extracts the owning service session id from a
// payload, looking at the top level and the nested part/info/message
// objects (their placement varies by frame type and server version).
func eventSessionID(payload map[string]any) string {
	candidates := []map[string]any{payload}
	for _, key := range []string{"part", "info", "message", "data", "properties"} {
		if sub, ok := payload[key].(map[string]any); ok {
			candidates = append(candidates, sub)
		}
	}
	for _, c := range candidates {
		for _, key := range []string{"sessionID", "sessionId", "session_id"} {
			if v, ok := c[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

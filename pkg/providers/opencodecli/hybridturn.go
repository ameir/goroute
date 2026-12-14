package opencodecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Blocking-/prompt + event-assembly turns ("hybrid" path).
//
// Services that serve /api/event but have no prompt_async route
// (verified live against service 2.4.6) cannot use finishEventTurn,
// yet the message poll flattens assistant rows into one text blob,
// corrupting tool calls (arguments re-emitted per row read). The
// hybrid path keeps the event stream as the assembly source: it
// subscribes (before prompting, as the service does not replay),
// runs the blocking POST /prompt in a goroutine tied to the
// generation-budget context, and folds every pushed frame into the
// same turnCollector the prompt_async path uses.
//
// Terminal detection (exact rule):
//   - session.idle or session.execution.succeeded ends the turn
//     successfully (the v2 service emits execution.succeeded and no
//     idle frame; prompt_async services emit idle);
//   - session.error or session.execution.failed, or a recorded
//     assistant/session error, fails it (session interrupted);
//   - the budget/parent context expiring fails it (interrupted,
//     unified generationCtxError shape);
//   - a non-2xx prompt result fails it with the prompt-failed shape
//     (surfaced even if frames also arrived);
//   - otherwise, once the prompt POST has returned 2xx, an
//     inactivity watchdog arms: every received frame re-arms it,
//     and if no frame arrives for blockingPromptTrailingTimeout the
//     turn checkpoints to ONE safety-net message-list read. An
//     error row there completes the turn, and so does a COMPLETE reply
//     row (one carrying a finish value or time.completed; an
//     empty-but-complete row is a legitimate empty reply). A row
//     with neither marker is still streaming -- the real service
//     materialises assistant rows mid-turn before content exists
//     (measured: 3 of the 3,000 newest DB rows lacked both markers
//     and all 3 had empty content) -- so the turn must NOT resolve
//     on it: the watchdog re-arms and consumption resumes within
//     the same budget (the generation may simply be slow between
//     frames — seen live: multi-second gaps between steps). With
//     no assistant row at all, an already-collected reply resolves
//     at the checkpoint as before.
//
// The prompt goroutine's context is a child of the budget context
// and every exit path cancels and drains it (buffered result
// channel), so it can never outlive the turn. On the verified
// 2.4.6 service /prompt returns immediately with the user-message
// ack and the agent loop runs afterwards; on truly blocking
// services it returns after the loop, with only trailing frames
// left to collect. The watchdog rule above covers both shapes.
var blockingPromptTrailingTimeoutNs atomic.Int64

func init() {
	blockingPromptTrailingTimeoutNs.Store(int64(2 * time.Second))
}

func blockingPromptTrailingTimeout() time.Duration {
	return time.Duration(blockingPromptTrailingTimeoutNs.Load())
}

func setBlockingPromptTrailingTimeout(d time.Duration) {
	blockingPromptTrailingTimeoutNs.Store(int64(d))
}

type promptResult struct {
	code int
	err  error
}

// runEventAssemblyTurn is step 4 of ChatCompletion: subscribe, wait
// ready, and dispatch to the prompt_async event turn, the hybrid
// turn (settled), or — on a prompt_async-absent discovery — a fresh
// hybrid subscription. handled=false means the caller continues
// into the pure poll below with nothing accepted.
func (p *Provider) runEventAssemblyTurn(args eventTurnParams) (body io.ReadCloser, stream bool, handled bool, status int, err error) {
	bus := p.events()
	sub, unsubscribe := bus.subscribe(args.sessionID)
	args.sub, args.unsubscribe = sub, unsubscribe
	switch outcome := bus.waitReady(args.ctx); outcome {
	case readyConnected:
		if p.hybridPath() {
			b, s, _, st, e := p.finishHybridTurn(args)
			return b, s, true, st, e
		}
		b, s, fallback, st, e := p.finishEventTurn(args)
		if !fallback {
			return b, s, true, st, e
		}
		// prompt_async proved absent (hybrid settled inside
		// finishEventTurn, which released this subscription
		// without accepting anything): re-run this turn hybrid
		// on a fresh subscription.
		return p.runHybridSubscribed(args)
	case readyUnavailable:
		unsubscribe()
		// The bus already settled the pure poll (one log line).
		return nil, false, false, 0, nil
	case readyTimeout:
		unsubscribe()
		if p.hybridPath() {
			// Settled hybrid whose stream stopped readying:
			// degrade this and later turns to the pure poll
			// (one log line) instead of failing the turn.
			p.degradeToPoll(fmt.Sprintf("/api/event stream readiness (timed out after %s)", eventReadyTimeout()))
			return nil, false, false, 0, nil
		}
		p.abortSession(args.sessionID)
		return nil, false, true, http.StatusGatewayTimeout, fmt.Errorf("opencode: event stream not ready within %s: %w", eventReadyTimeout(), context.DeadlineExceeded)
	default: // readyCtxDone
		unsubscribe()
		p.abortSession(args.sessionID)
		if st, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
			return nil, false, true, st, exp
		}
		return nil, false, true, http.StatusGatewayTimeout, generationTimeoutError(args.budget)
	}
}

// runHybridSubscribed subscribes afresh for a hybrid turn (the
// discovery-turn retry after finishEventTurn settled the hybrid
// capability). handled=false falls through to the pure poll.
func (p *Provider) runHybridSubscribed(args eventTurnParams) (io.ReadCloser, bool, bool, int, error) {
	bus := p.events()
	sub, unsubscribe := bus.subscribe(args.sessionID)
	args.sub, args.unsubscribe = sub, unsubscribe
	switch outcome := bus.waitReady(args.ctx); outcome {
	case readyConnected:
		b, s, _, st, e := p.finishHybridTurn(args)
		return b, s, true, st, e
	case readyUnavailable:
		unsubscribe()
		return nil, false, false, 0, nil
	case readyTimeout:
		unsubscribe()
		p.degradeToPoll(fmt.Sprintf("/api/event stream readiness (timed out after %s)", eventReadyTimeout()))
		return nil, false, false, 0, nil
	default: // readyCtxDone
		unsubscribe()
		p.abortSession(args.sessionID)
		if st, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
			return nil, false, true, st, exp
		}
		return nil, false, true, http.StatusGatewayTimeout, generationTimeoutError(args.budget)
	}
}

// safetyNetReply performs the one message-list read used when the
// hybrid turn ends without a terminal event (or ends terminally
// but the collector is empty): newest-first paging, baselines
// applied, error rows surfaced like the poll path. It also reports
// the completeness of the relevant assistant rows: complete when
// the newest relevant row carries a finish value or
// time.completed, incomplete when such a row exists but carries
// neither (still streaming -- see the file comment).
func (p *Provider) safetyNetReply(ctx context.Context, sessionID string, after int64, before int) (text string, status int, msg string, complete, incomplete bool) {
	var msgRaw json.RawMessage
	_, _ = p.do(ctx, http.MethodGet, messageListPath(sessionID), nil, &msgRaw)
	msgRaw = reverseDescMessageList(msgRaw)
	skip := effectivePollSkip(msgRaw, after, before)
	if st, emsg := extractErrorAfter(msgRaw, after, skip); st != 0 {
		return "", st, emsg, false, false
	}
	hasRow, rowComplete := safetyAssistantCompleteness(msgRaw, after, skip)
	return extractReplyFrom(msgRaw, after, skip), 0, "", rowComplete, hasRow && !rowComplete
}

// safetyAssistantCompleteness reports whether the reply window
// (the same assistant rows extractReplyFrom would read: position
// >= skip, created at/after `after`) holds an assistant row, and
// whether the NEWEST such row is complete. A row is complete only
// when it has a finish value or a time.completed marker; a row
// with neither is a mid-turn partial (the real service writes the
// row before its content). Judging by the newest row keeps an
// earlier finished step row from resolving a turn whose current
// row is still streaming.
func safetyAssistantCompleteness(raw json.RawMessage, after int64, skip int) (hasRow, complete bool) {
	raw = unwrap(raw)
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return false, false
	}
	arr, _ := m["data"].([]interface{})
	if arr == nil {
		if json.Unmarshal(raw, &arr) != nil {
			return false, false
		}
	}
	for idx, e := range arr {
		if idx < skip {
			continue
		}
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := em["type"].(string); t != "assistant" {
			continue
		}
		if tm, ok := em["time"].(map[string]interface{}); ok {
			if f, ok := tm["created"].(float64); ok && int64(f) < after {
				continue
			}
		}
		rowComplete := false
		if fv, ok := em["finish"]; ok && fv != nil {
			if s, isStr := fv.(string); !isStr || s != "" {
				rowComplete = true
			}
		}
		if tm, ok := em["time"].(map[string]interface{}); ok {
			if cv, ok := tm["completed"]; ok && cv != nil {
				if f, isNum := cv.(float64); !isNum || f != 0 {
					rowComplete = true
				}
			}
		}
		hasRow = true
		complete = rowComplete
	}
	return hasRow, complete
}

type blockingConsumeOutcome struct {
	status     int
	err        error
	terminal   bool // idle/execution.succeeded (or safety-resolved by caller loop)
	noTerminal bool // prompt returned, trailing watchdog fired
}

// consumeBlockingTurn consumes subscribed frames into c while the
// blocking prompt runs in its goroutine. It returns exactly one of:
// terminal success, a terminal failure (prompt non-2xx, session
// error, sink failure, budget/parent expiry), or noTerminal (the
// prompt returned 2xx and no frame arrived within the trailing
// window). promptAcceptedInitially resumes consumption after a
// safety-net checkpoint with the prompt already known accepted.
// Every return path leaves the prompt goroutine drained (cancelled
// and received) except the noTerminal path, where it has already
// returned. onAccepted records prompt acceptance exactly once
// (prompt 2xx, or a terminal success proving acceptance).
func (p *Provider) consumeBlockingTurn(args eventTurnParams, c *turnCollector, promptDone <-chan promptResult, promptCancel func(), promptReceived bool, onAccepted func()) blockingConsumeOutcome {
	promptAccepted := promptReceived
	var trailingTimer *time.Timer
	var trailingC <-chan time.Time
	armTrailing := func() {
		if trailingTimer == nil {
			trailingTimer = time.NewTimer(blockingPromptTrailingTimeout())
		} else {
			if !trailingTimer.Stop() {
				select {
				case <-trailingTimer.C:
				default:
				}
			}
			trailingTimer.Reset(blockingPromptTrailingTimeout())
		}
		trailingC = trailingTimer.C
	}
	if promptAccepted {
		armTrailing()
	}
	defer func() {
		if trailingTimer != nil {
			trailingTimer.Stop()
		}
	}()
	drainPrompt := func() {
		promptCancel()
		if !promptReceived {
			<-promptDone
			promptReceived = true
		}
	}
	for {
		select {
		case <-args.ctx.Done():
			drainPrompt()
			p.abortSession(args.sessionID)
			if status, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
				return blockingConsumeOutcome{status: status, err: exp}
			}
			return blockingConsumeOutcome{status: http.StatusGatewayTimeout, err: generationTimeoutError(args.budget)}
		case res := <-promptDone:
			promptReceived = true
			if status, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
				p.abortSession(args.sessionID)
				return blockingConsumeOutcome{status: status, err: exp}
			}
			if res.err != nil || res.code >= 300 {
				return blockingConsumeOutcome{
					status: codeOr(res.code, http.StatusBadGateway),
					err:    fmt.Errorf("opencode: prompt failed: %v", res.err),
				}
			}
			promptAccepted = true
			onAccepted()
			armTrailing()
		case ev := <-args.sub.ch:
			if promptAccepted {
				armTrailing()
			}
			c.handle(ev)
			if c.forwardErr != nil {
				drainPrompt()
				p.abortSession(args.sessionID)
				return blockingConsumeOutcome{status: http.StatusBadGateway, err: fmt.Errorf("opencode: stream sink failed: %v", c.forwardErr)}
			}
			if ev.Type == "session.error" || ev.Type == "session.execution.failed" {
				drainPrompt()
				p.abortSession(args.sessionID)
				st, msg := http.StatusBadGateway, "session error"
				if c.hasSessErr {
					st, msg = c.sessErrStatus, c.sessErrMsg
				}
				return blockingConsumeOutcome{status: st, err: fmt.Errorf("opencode: %s", msg)}
			}
			if ev.Type == "session.idle" || ev.Type == "session.execution.succeeded" {
				if c.hasSessErr || c.hasInfoErr {
					drainPrompt()
					p.abortSession(args.sessionID)
					if c.hasSessErr {
						return blockingConsumeOutcome{status: c.sessErrStatus, err: fmt.Errorf("opencode: %s", c.sessErrMsg)}
					}
					return blockingConsumeOutcome{status: c.infoErrStatus, err: fmt.Errorf("opencode: %s", c.infoErrMsg)}
				}
				// A terminal success proves the prompt was
				// accepted even if its HTTP result has not
				// been collected yet; record acceptance, then
				// cancel+drain the goroutine so it cannot
				// outlive the turn.
				onAccepted()
				drainPrompt()
				return blockingConsumeOutcome{terminal: true}
			}
		case <-trailingC:
			return blockingConsumeOutcome{noTerminal: true}
		}
	}
}

// runBlockingConsume drives consumeBlockingTurn through its
// safety-net checkpoints: on a no-terminal outcome it performs one
// message-list read; an error or a COMPLETE reply row there
// resolves the turn, otherwise consumption resumes (watchdog
// re-armed) within the same budget. A partial assistant row (no
// finish, no time.completed) never resolves the turn -- the
// generation is still in flight. Returns (outcome, safetyText);
// outcome.terminal means the collected/safety reply is ready to
// build.
func (p *Provider) runBlockingConsume(args eventTurnParams, c *turnCollector, promptDone <-chan promptResult, promptCancel func(), onAccepted func()) (blockingConsumeOutcome, string) {
	received := false
	for {
		out := p.consumeBlockingTurn(args, c, promptDone, promptCancel, received, onAccepted)
		if !out.noTerminal {
			return out, ""
		}
		received = true // prompt returned 2xx (watchdog only arms then)
		if status, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
			p.abortSession(args.sessionID)
			return blockingConsumeOutcome{status: status, err: exp}, ""
		}
		text, st, msg, complete, incomplete := p.safetyNetReply(args.ctx, args.sessionID, args.after, args.before)
		if st != 0 {
			p.abortSession(args.sessionID)
			return blockingConsumeOutcome{status: st, err: fmt.Errorf("opencode: %s", msg)}, ""
		}
		collected, _, _ := c.result()
		switch {
		case incomplete:
			// A partial assistant row exists (no finish, no
			// time.completed): the service is still generating.
			// Resolving here would truncate the reply and
			// release the conversation lock into a busy
			// session, so fall through to resumed consumption.
		case complete:
			// The stored reply is finished (possibly empty --
			// a legitimate empty reply). The collector wins
			// when it has text (frames already streamed cannot
			// be retracted); otherwise the safety text is the
			// reply.
			if collected == "" {
				return blockingConsumeOutcome{terminal: true}, text
			}
			return blockingConsumeOutcome{terminal: true}, ""
		case collected != "" || len(c.toolCallsResult()) > 0:
			// No assistant row at all, but frames already
			// assembled a reply: resolve on the collector.
			return blockingConsumeOutcome{terminal: true}, ""
		}
		// Nothing resolvable yet: the generation may be slow
		// between frames. Resume consuming events (the budget,
		// when on, remains the hard bound); the next watchdog
		// firing checkpoints again.
	}
}

// finishHybridTurn runs one blocking-prompt turn on an
// already-subscribed, already-ready session, assembling the reply
// from /api/event. Mirrors finishEventTurn's shapes: non-streaming
// callers block until the turn ends; streaming callers get a pipe
// whose goroutine owns the turn, subscription, conversation lock
// and budget cancel. The promptSent pointer is only written by the
// caller goroutine (non-streaming: on acceptance; streaming:
// preset before the goroutine starts, with the goroutine recording
// store acceptance and deleting an abandoned fresh session itself
// on prompt failure).
func (p *Provider) finishHybridTurn(args eventTurnParams) (body io.ReadCloser, stream bool, fallback bool, status int, err error) {
	ownedByGoroutine := false
	defer func() {
		if !ownedByGoroutine {
			args.unsubscribe()
		}
	}()

	created0 := int64(time.Now().Unix())
	chatID := fmt.Sprintf("chatcmpl-%d", created0)

	promptCtx, promptCancel := context.WithCancel(args.ctx)
	// promptCancel is NOT deferred here: on the streaming path this
	// function returns the pipe while the prompt is still in
	// flight, so cancellation ownership moves to the turn
	// goroutines below (each defers it after consumeBlockingTurn
	// has drained the prompt goroutine).
	promptDone := make(chan promptResult, 1)

	var acceptedOnce sync.Once
	var acceptedFlag atomic.Bool
	recordAccepted := func() {
		acceptedOnce.Do(func() {
			acceptedFlag.Store(true)
			if !args.stream {
				*args.promptSent = true
			}
			p.sessions().Set(args.convKey, cliSessionEntry{
				sessionID: args.sessionID,
				modelSpec: args.modelSpec,
				sentHash:  promptHash(args.fullPrompt),
				sentLen:   len(args.fullPrompt),
			})
		})
	}
	spawnPrompt := func() {
		go func() {
			code, err := p.do(promptCtx, http.MethodPost, "/api/session/"+url.PathEscape(args.sessionID)+"/prompt", map[string]interface{}{"text": args.promptToSend}, nil)
			promptDone <- promptResult{code: code, err: err}
		}()
	}

	if !args.stream {
		defer promptCancel()
		c := newTurnCollector(nil, nil)
		spawnPrompt()
		out, safetyText := p.runBlockingConsume(args, c, promptDone, promptCancel, recordAccepted)
		if out.err != nil {
			return nil, false, false, out.status, out.err
		}
		text, reasoning, finish := c.result()
		if text == "" && safetyText != "" {
			text = safetyText
		}
		message := map[string]interface{}{"role": "assistant", "content": text}
		if reasoning != "" {
			message["reasoning_content"] = reasoning
		}
		if tcs := c.toolCallsResult(); len(tcs) > 0 {
			message["tool_calls"] = tcs
		}
		resp := map[string]interface{}{
			"id": chatID, "object": "chat.completion", "created": created0, "model": args.respModel,
			"choices": []map[string]interface{}{{"index": 0, "message": message, "finish_reason": finish}},
		}
		eb, _ := json.Marshal(resp)
		return io.NopCloser(strings.NewReader(string(eb))), false, false, http.StatusOK, nil
	}

	// Streaming: promptSent is marked here, by the caller goroutine,
	// before the turn goroutine starts (see finishEventTurn), so
	// the abandoned-miss cleanup stands down; the goroutine records
	// acceptance itself and deletes an abandoned fresh session if
	// the prompt POST fails.
	*args.promptSent = true
	// Deferred 200 (see streamGate in eventturn.go): chunks are
	// enqueued into the gate, a pump forwards them to the pipe,
	// and the classification below (committed vs pre-content
	// failure) happens in awaitCommit before this caller returns.
	pr, pw := io.Pipe()
	gate := newStreamGate(args.ctx, pw)
	var c *turnCollector
	firstChunk := true
	writeDelta := func(delta map[string]interface{}) {
		if c.forwardErr != nil {
			return
		}
		if err := gate.enqueue(streamChunkBytes(chatID, created0, args.respModel, delta, nil), true, false); err != nil {
			c.forwardErr = err
		}
	}
	writeContent := func(delta string) {
		if delta == "" {
			return
		}
		d := map[string]interface{}{"content": delta}
		if firstChunk {
			d["role"] = "assistant"
			firstChunk = false
		}
		writeDelta(d)
	}
	c = newTurnCollector(
		writeContent,
		func(delta string) {
			if delta == "" {
				return
			}
			d := map[string]interface{}{"reasoning_content": delta}
			if firstChunk {
				d["role"] = "assistant"
				firstChunk = false
			}
			writeDelta(d)
		},
	)
	c.onTool = func(tcDelta map[string]interface{}) {
		d := map[string]interface{}{"tool_calls": []map[string]interface{}{tcDelta}}
		if firstChunk {
			d["role"] = "assistant"
			firstChunk = false
		}
		writeDelta(d)
	}
	spawnPrompt()
	// Deferred execution is registration-reversed: unsubscribe,
	// then releaseAll, then promptCancel, then turnDone. The pump
	// (not this goroutine) closes pw once the queue has drained,
	// and the goroutine waits for the pump before its defers run
	// so releaseAll's context cancel can never truncate chunks
	// still being forwarded.
	turnDone := make(chan struct{})
	go gate.pump()
	go func() {
		defer close(turnDone)
		defer promptCancel()
		defer args.releaseAll()
		defer args.unsubscribe()
		out, safetyText := p.runBlockingConsume(args, c, promptDone, promptCancel, recordAccepted)
		if out.err != nil {
			if args.fresh && !acceptedFlag.Load() {
				p.deleteSession(args.sessionID)
			}
			if c.forwardErr == nil && gate.hasContent() {
				// Already committed: exactly one in-band
				// error frame, then [DONE].
				_ = gate.enqueue(streamErrorFrameBytes(out.status, out.err), false, true)
				_ = gate.enqueue([]byte("data: [DONE]\n\n"), false, true)
			}
			// Before any content nothing is enqueued: the
			// waiter returns the real status instead.
			gate.finish(streamOutcome{status: out.status, err: out.err})
			<-gate.pumpDone
			return
		}
		text, _, finish := c.result()
		c.flushToolEmission()
		if text == "" && safetyText != "" {
			writeContent(safetyText)
		}
		finalDelta := map[string]interface{}{}
		if firstChunk {
			finalDelta["role"] = "assistant"
			finalDelta["content"] = ""
		}
		_ = gate.enqueue(streamChunkBytes(chatID, created0, args.respModel, finalDelta, &finish), false, true)
		_ = gate.enqueue([]byte("data: [DONE]\n\n"), false, true)
		gate.finish(streamOutcome{status: http.StatusOK})
		<-gate.pumpDone
	}()
	committed, outcome := gate.awaitCommit()
	if !committed {
		// Terminal failure before any content (session error,
		// prompt non-2xx, budget expiry): real status, JSON
		// error body, isStream=false — drain the turn
		// goroutine first so its cleanup (fresh-session
		// deletion, unsubscribe, lock release) has happened
		// before this caller returns the error.
		_ = pr.Close()
		<-turnDone
		st := outcome.status
		if st == 0 {
			st = http.StatusBadGateway
		}
		err := outcome.err
		if err == nil {
			err = fmt.Errorf("opencode: stream failed with status %d", st)
		}
		return io.NopCloser(bytes.NewReader(streamErrorBody(st, err))), false, false, st, nil
	}
	args.markTransferred()
	ownedByGoroutine = true
	return pr, true, false, http.StatusOK, nil
}

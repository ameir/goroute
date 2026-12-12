package opencodecli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// One prompt_async turn collected from the /api/event stream.
//
// The collector folds a session's frames into the assistant reply
// (modelled on OmniRoute's OpencodeTurnCollector): `message.updated`
// announces which message ids are the assistant's (only their parts
// count, so the echoed user prompt never leaks into the reply),
// `message.part.delta` streams text/reasoning increments, and
// `message.part.updated` carries growing part snapshots that are
// diffed against what was already forwarded so delta-only and
// snapshot-only servers both produce exactly-once text. The final
// text joins the latest snapshot per part, falling back to the raw
// delta transcript when no snapshot ever arrived. `session.idle`
// ends the turn; `session.error` (or an error recorded on the
// assistant message) fails it.
type turnCollector struct {
	onText      func(string)
	onReasoning func(string)
	// forwardErr is set by the sink closures when writing a chunk to
	// the caller fails (e.g. the caller closed the stream). The
	// consume loop checks it after every frame and aborts the turn.
	forwardErr error

	assistantIDs map[string]bool
	userIDs      map[string]bool

	// pending holds part/delta frames attributed to a message id
	// that no message.updated has classified yet (no assistant
	// announced so far). They are held, not forwarded, until the
	// first assistant announcement: frames for that message are
	// then applied in arrival order, frames for any other message
	// are discarded. This seals the post-idle window: a frame the
	// service emitted after the previous turn's session.idle but
	// which reaches this turn's collector before its own assistant
	// is announced references the PREVIOUS turn's message id, so it
	// is discarded instead of contaminating this turn — while a
	// genuine early delta (beating its own message.updated) still
	// counts, because its id is the one announced next. If no
	// assistant is ever announced, result() flushes the backlog
	// unfiltered (legacy servers that never announce).
	pending []pendingFrame

	partOwner        map[string]string
	partType         map[string]string
	seenPart         map[string]bool
	partOrder        []string
	textParts        map[string]string
	reasoningParts   map[string]string
	emittedText      map[string]string
	emittedReasoning map[string]string
	deltaText        []string
	deltaReasoning   []string

	finish  string
	sawTool bool

	hasInfoErr    bool
	infoErrStatus int
	infoErrMsg    string
	hasSessErr    bool
	sessErrStatus int
	sessErrMsg    string
}

// pendingFrame is one held part/delta frame (see turnCollector.pending).
type pendingFrame struct {
	typ     string
	payload map[string]any
}

func newTurnCollector(onText, onReasoning func(string)) *turnCollector {
	return &turnCollector{
		onText:           onText,
		onReasoning:      onReasoning,
		assistantIDs:     make(map[string]bool),
		userIDs:          make(map[string]bool),
		partOwner:        make(map[string]string),
		partType:         make(map[string]string),
		seenPart:         make(map[string]bool),
		textParts:        make(map[string]string),
		reasoningParts:   make(map[string]string),
		emittedText:      make(map[string]string),
		emittedReasoning: make(map[string]string),
	}
}

func isReasoningPartType(t string) bool {
	return t == "reasoning" || t == "thinking"
}

func isToolPartType(t string) bool {
	return strings.HasPrefix(t, "tool") || strings.HasPrefix(t, "function")
}

func evString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			return v
		}
	}
	return ""
}

func evMap(m map[string]any, key string) map[string]any {
	if sub, ok := m[key].(map[string]any); ok {
		return sub
	}
	return nil
}

// accepted reports whether a part/delta attributed to messageID may
// contribute to the reply. Known user messages never do. Assistant
// messages always do. Anything else is accepted only until the first
// assistant message is known (an early delta can beat its
// message.updated on some servers); result() re-filters snapshots
// against the final classification. Frames carrying an unclassified
// message id never reach accepted() directly: they are held in
// pending (see mustStash) until classification, so the
// accept-anything window above only covers already-classified or
// legacy paths.
func (c *turnCollector) accepted(messageID string) bool {
	if messageID != "" && c.userIDs[messageID] {
		return false
	}
	if len(c.assistantIDs) == 0 {
		return true
	}
	if messageID == "" {
		return true
	}
	return c.assistantIDs[messageID]
}

// mustStash reports whether a frame attributed to messageID must be
// held in pending: it names a message, no assistant has been
// announced yet, and it is not a known user message. Held frames are
// classified by the first assistant announcement (matching id:
// applied; any other id: discarded as foreign to this turn).
func (c *turnCollector) mustStash(messageID string) bool {
	return messageID != "" && len(c.assistantIDs) == 0 && !c.userIDs[messageID]
}

// pendingMessageID extracts the owning message id of a held frame.
func pendingMessageID(typ string, payload map[string]any) string {
	if typ == "message.part.updated" {
		part := evMap(payload, "part")
		if part == nil {
			part = payload
		}
		return evString(part, "messageID", "messageId", "message_id")
	}
	return evString(payload, "messageID", "messageId", "message_id")
}

// flushPending applies held frames in arrival order. With all=false
// (first assistant announcement, id=onlyID) only frames for onlyID
// are applied and the rest are discarded as foreign to this turn;
// with all=true (result(), no assistant ever announced) every held
// frame is applied unfiltered.
func (c *turnCollector) flushPending(onlyID string, all bool) {
	if len(c.pending) == 0 {
		return
	}
	items := c.pending
	c.pending = nil
	for _, it := range items {
		if !all {
			if mid := pendingMessageID(it.typ, it.payload); mid != "" && mid != onlyID {
				continue
			}
		}
		switch it.typ {
		case "message.part.delta":
			c.applyPartDelta(it.payload)
		case "message.part.updated":
			c.applyPartUpdated(it.payload)
		}
	}
}

func appendTo(map_ map[string]string, key, delta string) {
	map_[key] += delta
}

// partTextEmission mirrors OmniRoute: what a growing part snapshot
// adds on top of what was already forwarded for that part.
//
// A non-prefix rewrite (the server replaced already-emitted text
// wholesale) re-emits the FULL snapshot to streaming callers
// (countsAsDelta=false keeps it out of the delta transcript, so
// result() still yields exactly the latest snapshot). That is
// intentional and pinned by test: an SSE delta stream is
// append-only and cannot retract bytes already sent, so a rewrite
// necessarily appears downstream as old-text + full-new-text, while
// the non-streaming result stays correct. Servers that grow parts
// by prefix extension (the observed shape) never trigger this.
func partTextEmission(seen string, seenOK bool, text string) (chunk string, emit bool, countsAsDelta bool) {
	if !seenOK {
		if text == "" {
			return "", false, true
		}
		return text, true, true
	}
	if strings.HasPrefix(text, seen) && len(text) > len(seen) {
		return text[len(seen):], true, true
	}
	if text != seen {
		return text, true, false
	}
	return "", false, true
}

func (c *turnCollector) handle(ev eventFrame) {
	payload := ev.Payload
	switch ev.Type {
	case "message.updated":
		c.onMessageUpdated(payload)
	case "message.part.delta":
		c.onPartDelta(payload)
	case "message.part.updated":
		c.onPartUpdated(payload)
	case "session.error":
		errVal := payload["error"]
		if errVal == nil {
			errVal = payload
		}
		if st, msg, ok := parseTurnErrorValue(errVal); ok {
			c.hasSessErr = true
			c.sessErrStatus = st
			c.sessErrMsg = msg
		}
	}
}

func (c *turnCollector) onMessageUpdated(payload map[string]any) {
	info := evMap(payload, "info")
	if info == nil {
		info = payload
	}
	id := evString(info, "id")
	role := evString(info, "role")
	switch role {
	case "assistant":
		if id != "" {
			firstAssistant := len(c.assistantIDs) == 0
			c.assistantIDs[id] = true
			if firstAssistant {
				// Classify held frames: this turn's early
				// frames (matching id) are applied now;
				// foreign ones (e.g. a late frame from the
				// previous turn on this session) are dropped.
				c.flushPending(id, false)
			}
		}
	case "user":
		if id != "" {
			c.userIDs[id] = true
		}
	}
	if f := evString(info, "finish"); f != "" {
		c.finish = f
	}
	if errVal, present := info["error"]; present && errVal != nil {
		if st, msg, ok := parseTurnErrorValue(errVal); ok {
			c.hasInfoErr = true
			c.infoErrStatus = st
			c.infoErrMsg = msg
		}
	}
}

func (c *turnCollector) onPartDelta(payload map[string]any) {
	messageID := evString(payload, "messageID", "messageId", "message_id")
	if c.mustStash(messageID) {
		c.pending = append(c.pending, pendingFrame{typ: "message.part.delta", payload: payload})
		return
	}
	if !c.accepted(messageID) {
		return
	}
	c.applyPartDelta(payload)
}

// applyPartDelta folds one delta whose ownership is settled (known
// assistant, empty id, or flushed from pending).
func (c *turnCollector) applyPartDelta(payload map[string]any) {
	delta, _ := payload["delta"].(string)
	if delta == "" {
		return
	}
	field := evString(payload, "field")
	if field == "" {
		if part := evMap(payload, "part"); part != nil {
			field = evString(part, "type")
		}
	}
	partID := evString(payload, "partID", "partId", "part_id", "id")
	if partID == "" {
		partID = "__stream__"
	}
	if field == "" && isReasoningPartType(c.partType[partID]) {
		field = c.partType[partID]
	}
	switch {
	case isToolPartType(field):
		c.sawTool = true
	case isReasoningPartType(field):
		appendTo(c.emittedReasoning, partID, delta)
		c.deltaReasoning = append(c.deltaReasoning, delta)
		if c.onReasoning != nil {
			c.onReasoning(delta)
		}
	default: // "text", empty, or unknown field treated as text
		appendTo(c.emittedText, partID, delta)
		c.deltaText = append(c.deltaText, delta)
		if c.onText != nil {
			c.onText(delta)
		}
	}
}

func (c *turnCollector) onPartUpdated(payload map[string]any) {
	part := evMap(payload, "part")
	if part == nil {
		part = payload
	}
	messageID := evString(part, "messageID", "messageId", "message_id")
	if c.mustStash(messageID) {
		c.pending = append(c.pending, pendingFrame{typ: "message.part.updated", payload: payload})
		return
	}
	if !c.accepted(messageID) {
		return
	}
	c.applyPartUpdated(payload)
}

// applyPartUpdated folds one snapshot whose ownership is settled
// (known assistant, empty id, or flushed from pending).
func (c *turnCollector) applyPartUpdated(payload map[string]any) {
	part := evMap(payload, "part")
	if part == nil {
		part = payload
	}
	text, ok := part["text"].(string)
	if !ok {
		return
	}
	messageID := evString(part, "messageID", "messageId", "message_id")
	if !c.accepted(messageID) {
		return
	}
	typ := evString(part, "type")
	if isToolPartType(typ) {
		c.sawTool = true
		return
	}
	key := evString(part, "id")
	if key == "" {
		if messageID != "" {
			key = messageID
		} else {
			key = "__stream__"
		}
	}
	if !c.seenPart[key] {
		c.seenPart[key] = true
		c.partOrder = append(c.partOrder, key)
	}
	c.partOwner[key] = messageID
	c.partType[key] = typ

	if isReasoningPartType(typ) {
		c.reasoningParts[key] = text
		seen, seenOK := c.emittedReasoning[key]
		chunk, emit, counts := partTextEmission(seen, seenOK, text)
		c.emittedReasoning[key] = text
		if !emit {
			return
		}
		if counts {
			c.deltaReasoning = append(c.deltaReasoning, chunk)
		}
		if c.onReasoning != nil {
			c.onReasoning(chunk)
		}
		return
	}
	c.textParts[key] = text
	seen, seenOK := c.emittedText[key]
	chunk, emit, counts := partTextEmission(seen, seenOK, text)
	c.emittedText[key] = text
	if !emit {
		return
	}
	if counts {
		c.deltaText = append(c.deltaText, chunk)
	}
	if c.onText != nil {
		c.onText(chunk)
	}
}

func (c *turnCollector) joinParts(parts map[string]string) string {
	var b strings.Builder
	for _, key := range c.partOrder {
		v := parts[key]
		if v == "" {
			continue
		}
		owner := c.partOwner[key]
		if owner != "" && c.userIDs[owner] {
			continue
		}
		if owner != "" && len(c.assistantIDs) > 0 && !c.assistantIDs[owner] {
			continue
		}
		b.WriteString(v)
	}
	return b.String()
}

func (c *turnCollector) result() (text, reasoning, finishReason string) {
	// No assistant was ever announced: held frames cannot be
	// classified, so apply them unfiltered (legacy behaviour for
	// servers that stream parts without message.updated). On the
	// streaming path this forwards them just before the final
	// chunk; on the non-streaming path they join the transcript.
	c.flushPending("", true)
	text = c.joinParts(c.textParts)
	if text == "" {
		text = strings.Join(c.deltaText, "")
	}
	reasoning = c.joinParts(c.reasoningParts)
	if reasoning == "" {
		reasoning = strings.Join(c.deltaReasoning, "")
	}
	return text, reasoning, derivedFinishReason(c.finish, c.sawTool)
}

func derivedFinishReason(infoFinish string, sawTool bool) string {
	f := strings.ToLower(strings.TrimSpace(infoFinish))
	if sawTool || f == "tool_calls" || f == "tool_call" || f == "tools" {
		return "tool_calls"
	}
	switch f {
	case "length", "max_tokens", "max_output_tokens", "max-output-tokens":
		return "length"
	}
	return "stop"
}

// parseTurnErrorValue extracts (status, message) from an
// assistant-message or session.error error value. Both shapes seen
// in the wild are handled: {message, status} (the shape
// extractErrorAfter parses from message rows) and
// {name, data:{message, statusCode}} (the event-stream shape).
func parseTurnErrorValue(v any) (int, string, bool) {
	switch e := v.(type) {
	case string:
		if e != "" {
			return http.StatusBadGateway, e, true
		}
	case map[string]any:
		msg := evString(e, "message")
		name := evString(e, "name", "type")
		if data := evMap(e, "data"); data != nil && msg == "" {
			msg = evString(data, "message")
		}
		if msg == "" {
			msg = name
		}
		status := http.StatusBadGateway
		if f, ok := e["status"].(float64); ok && int(f) >= 400 {
			status = int(f)
		} else if data := evMap(e, "data"); data != nil {
			if f, ok := data["statusCode"].(float64); ok && f >= 400 && f <= 599 {
				status = int(f)
			}
		}
		if status == http.StatusBadGateway {
			lower := strings.ToLower(name + " " + msg)
			switch {
			case strings.Contains(lower, "free-limit") || strings.Contains(lower, "free usage limit") || strings.Contains(lower, "freeusagelimit"):
				status = http.StatusTooManyRequests
			case strings.Contains(lower, "no-route") || strings.Contains(lower, "model unavailable"):
				status = http.StatusNotFound
			case strings.Contains(lower, "rate limit") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "quota"):
				status = http.StatusTooManyRequests
			}
		}
		if msg == "" {
			msg = "assistant turn failed"
		}
		return status, msg, true
	}
	return 0, "", false
}

// consumeEventTurn consumes one subscribed session's frames into the
// collector until session.idle (success), session.error / a recorded
// turn error (failure, session interrupted), a sink failure, or the
// generation-budget context expires (session interrupted, unified
// 504/502 timeout shape via generationCtxError). Every failure path
// interrupts the session exactly once; unsubscribe is the caller's.
func (p *Provider) consumeEventTurn(ctx, parentCtx context.Context, budget time.Duration, deadline time.Time, sessionID string, ch <-chan eventFrame, c *turnCollector) (int, error) {
	for {
		select {
		case <-ctx.Done():
			p.abortSession(sessionID)
			if status, exp, ok := generationCtxError(parentCtx, ctx, budget, deadline); ok {
				return status, exp
			}
			return http.StatusGatewayTimeout, generationTimeoutError(budget)
		case ev := <-ch:
			c.handle(ev)
			if c.forwardErr != nil {
				p.abortSession(sessionID)
				return http.StatusBadGateway, fmt.Errorf("opencode: stream sink failed: %v", c.forwardErr)
			}
			if ev.Type == "session.error" {
				p.abortSession(sessionID)
				st, msg := http.StatusBadGateway, "session error"
				if c.hasSessErr {
					st, msg = c.sessErrStatus, c.sessErrMsg
				}
				return st, fmt.Errorf("opencode: %s", msg)
			}
			if ev.Type == "session.idle" {
				if c.hasSessErr {
					p.abortSession(sessionID)
					return c.sessErrStatus, fmt.Errorf("opencode: %s", c.sessErrMsg)
				}
				if c.hasInfoErr {
					// Mirror the poll path: an assistant-turn
					// error outranks any partial text.
					p.abortSession(sessionID)
					return c.infoErrStatus, fmt.Errorf("opencode: %s", c.infoErrMsg)
				}
				return 0, nil
			}
		}
	}
}

// eventTurnParams carries one event-path turn from ChatCompletion
// into finishEventTurn.
type eventTurnParams struct {
	ctx, parentCtx context.Context
	budget         time.Duration
	deadline       time.Time
	sessionID      string
	promptToSend   string
	fullPrompt     string
	modelSpec      string
	respModel      string
	stream         bool
	convKey        string
	sub            *eventSubscriber
	unsubscribe    func()
	promptSent     *bool
	// markTransferred/releaseAll move ownership of the conversation
	// lock and the budget cancel to the streaming goroutine (see
	// ChatCompletion). Unused on the non-streaming path.
	markTransferred func()
	releaseAll      func()
}

// writeStreamChunk writes one SSE chunk to the caller pipe without
// letting a non-reading caller wedge the turn goroutine. io.Pipe is
// synchronous: a plain pw.Write blocks until the caller reads, so a
// caller that never reads (and never closes) would hold the turn
// goroutine — and with it the conversation lock and the event
// subscription — past budget expiry, because consumeEventTurn only
// observes ctx between frames. Racing the write against ctx.Done()
// (the generation-budget context, which also fires on parent
// cancellation) guarantees expiry unblocks the turn regardless of
// caller behaviour; the abandoned write itself is released when the
// turn goroutine's deferred pw.Close runs (a blocked io.Pipe write
// fails with ErrClosedPipe on close) and its result goes to the
// buffered done channel, so the helper exits instead of leaking.
func writeStreamChunk(ctx context.Context, pw *io.PipeWriter, b []byte) error {
	done := make(chan error, 1)
	go func() {
		_, err := pw.Write(b)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func streamChunkBytes(id string, created int64, model string, delta map[string]interface{}, finish *string) []byte {
	chunk := map[string]interface{}{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]interface{}{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	eb, _ := json.Marshal(chunk)
	out := make([]byte, 0, len(eb)+16)
	out = append(out, "data: "...)
	out = append(out, eb...)
	out = append(out, "\n\n"...)
	return out
}

// finishEventTurn posts prompt_async on an already-subscribed,
// already-ready session and collects the turn from the event stream.
// On prompt acceptance it records the sent-prefix session state
// exactly like the poll path. Non-streaming callers block until the
// turn ends and get one chat.completion JSON; streaming callers get
// a pipe whose goroutine forwards each delta as a chunk as it
// arrives (ownership of the conversation lock and budget cancel
// transfers to that goroutine).
//
// The fallback return is true exactly when prompt_async proved
// absent on this service (404/405): the provider settles on the
// poll path (one log line, cached) and the caller runs this same
// turn through the legacy /prompt poll instead. That happens before
// acceptance — no prompt was accepted, no session state recorded,
// the subscription is released by the deferred unsubscribe — so the
// poll re-posts the identical prompt on the identical session.
// Every other prompt failure is a real turn error, unchanged.
func (p *Provider) finishEventTurn(args eventTurnParams) (body io.ReadCloser, stream bool, fallback bool, status int, err error) {
	// The subscription is released on every exit owned by this
	// goroutine; the streaming branch flips ownedByGoroutine off
	// and transfers it (with the lock/budget release) to its
	// goroutine instead.
	ownedByGoroutine := false
	defer func() {
		if !ownedByGoroutine {
			args.unsubscribe()
		}
	}()
	// promptSent must be marked by the CALLER goroutine before any
	// streaming goroutine starts, so the abandoned-miss cleanup in
	// ChatCompletion observes it correctly at return time.
	setAccepted := func() {
		*args.promptSent = true
		p.sessions().Set(args.convKey, cliSessionEntry{
			sessionID: args.sessionID,
			modelSpec: args.modelSpec,
			sentHash:  promptHash(args.fullPrompt),
			sentLen:   len(args.fullPrompt),
		})
	}

	if code, err := p.do(args.ctx, http.MethodPost, "/api/session/"+url.PathEscape(args.sessionID)+"/prompt_async", map[string]interface{}{"text": args.promptToSend}, nil); err != nil || code >= 300 {
		if status, exp, ok := generationCtxError(args.parentCtx, args.ctx, args.budget, args.deadline); ok {
			p.abortSession(args.sessionID)
			return nil, false, false, status, exp
		}
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			// Route absent on this service version (e.g. the
			// 2.4.6-era local service: /api/event streams fine
			// but prompt_async does not exist). Settle the poll
			// capability once (one log line, no re-probe on
			// later turns; /prompt is blocking, so the poll —
			// not /prompt + events — is the coherent fallback)
			// and let the caller run this turn through it. The
			// prompt was not accepted and no session state was
			// recorded, so nothing is lost or duplicated.
			p.degradeToPoll(fmt.Sprintf("POST prompt_async (status %d)", code))
			return nil, false, true, 0, nil
		}
		return nil, false, false, codeOr(code, http.StatusBadGateway), fmt.Errorf("opencode: prompt failed: %v", err)
	}
	setAccepted()

	created0 := int64(time.Now().Unix())
	chatID := fmt.Sprintf("chatcmpl-%d", created0)

	if !args.stream {
		c := newTurnCollector(nil, nil)
		if status, err := p.consumeEventTurn(args.ctx, args.parentCtx, args.budget, args.deadline, args.sessionID, args.sub.ch, c); err != nil {
			return nil, false, false, status, err
		}
		text, reasoning, finish := c.result()
		message := map[string]interface{}{"role": "assistant", "content": text}
		if reasoning != "" {
			message["reasoning_content"] = reasoning
		}
		resp := map[string]interface{}{
			"id": chatID, "object": "chat.completion", "created": created0, "model": args.respModel,
			"choices": []map[string]interface{}{{"index": 0, "message": message, "finish_reason": finish}},
		}
		eb, _ := json.Marshal(resp)
		return io.NopCloser(strings.NewReader(string(eb))), false, false, http.StatusOK, nil
	}

	// Streaming: hand the pipe to the caller now; the goroutine
	// below owns the turn, the subscription, the conversation lock
	// and the budget cancel until the turn terminates.
	pr, pw := io.Pipe()
	var c *turnCollector
	firstChunk := true
	writeDelta := func(delta map[string]interface{}) {
		if c.forwardErr != nil {
			return
		}
		if err := writeStreamChunk(args.ctx, pw, streamChunkBytes(chatID, created0, args.respModel, delta, nil)); err != nil {
			c.forwardErr = err
		}
	}
	c = newTurnCollector(
		func(delta string) {
			if delta == "" {
				return
			}
			d := map[string]interface{}{"content": delta}
			if firstChunk {
				d["role"] = "assistant"
				firstChunk = false
			}
			writeDelta(d)
		},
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
	args.markTransferred()
	ownedByGoroutine = true
	// Deferred execution is registration-reversed: pw.Close (EOF
	// for the caller), then unsubscribe, then releaseAll. The
	// unsubscribe-before-lock-release order matters: the next turn
	// of this conversation may subscribe and prompt the moment the
	// lock frees, and it must never be able to receive a frame
	// broadcast for this turn. (The collector's pending-frame
	// gating covers the residual window where the shared reader
	// dispatches a late post-idle frame only after the next turn
	// has already subscribed.)
	go func() {
		defer args.releaseAll()
		defer args.unsubscribe()
		defer pw.Close()
		status, err := p.consumeEventTurn(args.ctx, args.parentCtx, args.budget, args.deadline, args.sessionID, args.sub.ch, c)
		if err != nil {
			if c.forwardErr == nil {
				// The caller is still reading: surface the
				// failure in-band as one SSE error frame
				// (the 200 was already returned, so failover
				// is no longer possible; the session has
				// already been interrupted where required).
				errObj := map[string]interface{}{
					"error": map[string]interface{}{"message": err.Error(), "type": "upstream_error", "code": status},
				}
				if eb, mErr := json.Marshal(errObj); mErr == nil {
					_ = writeStreamChunk(args.ctx, pw, append(append([]byte("data: "), eb...), "\n\n"...))
				}
			}
			return
		}
		_, _, finish := c.result()
		finalDelta := map[string]interface{}{}
		if firstChunk {
			finalDelta["role"] = "assistant"
			finalDelta["content"] = ""
		}
		_ = writeStreamChunk(args.ctx, pw, streamChunkBytes(chatID, created0, args.respModel, finalDelta, &finish))
		_ = writeStreamChunk(args.ctx, pw, []byte("data: [DONE]\n\n"))
	}()
	return pr, true, false, http.StatusOK, nil
}

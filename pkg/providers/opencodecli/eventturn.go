package opencodecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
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
// toolCallState is one in-flight tool call keyed by its part/call id.
// Arguments arrive either as snapshot values (the latest snapshot
// wins, mirroring text parts) or as delta fragments (concatenated);
// the effective arguments are the snapshot when one was ever seen,
// otherwise the concatenated deltas.
type toolCallState struct {
	partID  string
	callID  string
	name    string
	owner   string
	index   int
	delta   strings.Builder
	snap    string
	hasSnap bool

	headerEmitted bool
	emittedArgs   string
	// wireID is the id actually sent in the header chunk, pinned at
	// emission time: a callID arriving later on another path must
	// not change the assembled id away from what was streamed.
	wireID string
	// dropLogged makes the undeliverable/duplicate drop log lines
	// fire once per call even when drop points run repeatedly.
	dropLogged bool
}

func (tc *toolCallState) currentArgs() string {
	if tc.hasSnap {
		return tc.snap
	}
	return tc.delta.String()
}

func (tc *toolCallState) id() string {
	if tc.callID != "" {
		return tc.callID
	}
	return tc.partID
}

// deliverable reports whether this call may be put on the wire: a
// strict OpenAI client requires id AND function name when creating a
// tool call for an index, so a call missing either is dropped
// entirely rather than emitted as an invalid header.
func (tc *toolCallState) deliverable() bool {
	return tc.name != "" && tc.id() != ""
}

// assembledID is the id reported in assembled (non-streamed) form:
// the pinned wire id when a header was emitted, else the current
// id() fallback. This keeps streamed and assembled ids in agreement
// when a callID fills in after a partID-based header went out.
func (tc *toolCallState) assembledID() string {
	if tc.wireID != "" {
		return tc.wireID
	}
	return tc.id()
}

// logToolDrop records (once per call) that this call is being
// dropped rather than emitted, with its id/name state and the
// reason — the only signal if the service keeps omitting names.
func (c *turnCollector) logToolDrop(tc *toolCallState, reason string) {
	if tc.dropLogged {
		return
	}
	tc.dropLogged = true
	log.Printf("[opencode-cli] dropping tool call index=%d id=%q name=%q partID=%q callID=%q wireID=%q reason=%s", tc.index, tc.id(), tc.name, tc.partID, tc.callID, tc.wireID, reason)
}

type turnCollector struct {
	onText      func(string)
	onReasoning func(string)
	// onTool, when set, receives OpenAI-shaped tool_call deltas as
	// tool parts arrive (streaming callers only).
	onTool func(map[string]interface{})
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
	tools            map[string]*toolCallState
	toolOrder        []*toolCallState

	finish string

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
		tools:            make(map[string]*toolCallState),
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
	// The v2 session.* frames name the owning assistant message in
	// assistantMessageID.
	if v := evString(payload, "assistantMessageID"); v != "" {
		return v
	}
	return evString(payload, "messageID", "messageId", "message_id")
}

// evOrdinal reads an ordinal carried as float64 (JSON numbers) or string.
func evOrdinal(m map[string]any) string {
	switch v := m["ordinal"].(type) {
	case float64:
		return formatOrdinal(v)
	case string:
		return v
	}
	return "0"
}

func formatOrdinal(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return "0"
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
		case "session.text.delta":
			c.applySessionPart(it.payload, false, true)
		case "session.text.ended", "session.text.started":
			c.applySessionPart(it.payload, false, false)
		case "session.reasoning.delta":
			c.applySessionPart(it.payload, true, true)
		case "session.reasoning.ended", "session.reasoning.started":
			c.applySessionPart(it.payload, true, false)
		default:
			if strings.HasPrefix(it.typ, "session.tool.") {
				c.applySessionTool(it.payload, it.typ)
			}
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

// registerPart records a text/reasoning part's first sighting so
// result() joins snapshots in arrival order.
func (c *turnCollector) registerPart(key, owner, typ string) {
	if key == "" {
		return
	}
	if !c.seenPart[key] {
		c.seenPart[key] = true
		c.partOrder = append(c.partOrder, key)
	}
	c.partOwner[key] = owner
	c.partType[key] = typ
}

// applyTextLikeDelta folds one text or reasoning delta for a settled
// part (known assistant, empty id, or flushed from pending).
func (c *turnCollector) applyTextLikeDelta(key, owner, typ, delta string) {
	if delta == "" {
		return
	}
	c.registerPart(key, owner, typ)
	if isReasoningPartType(typ) {
		appendTo(c.emittedReasoning, key, delta)
		c.deltaReasoning = append(c.deltaReasoning, delta)
		if c.onReasoning != nil {
			c.onReasoning(delta)
		}
		return
	}
	appendTo(c.emittedText, key, delta)
	c.deltaText = append(c.deltaText, delta)
	if c.onText != nil {
		c.onText(delta)
	}
}

// applyTextLikeSnapshot folds one growing text/reasoning snapshot,
// forwarding only the unseen tail.
func (c *turnCollector) applyTextLikeSnapshot(key, owner, typ, text string) {
	c.registerPart(key, owner, typ)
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

// ensureTool returns the state for one tool call, creating it (in
// arrival order) on first sight. callID and name are filled in from
// any later frame that carries them; the first non-empty values win
// so the emitted id/name stay stable across a call's frames.
//
// Identity rule (stable across the observed event paths): a call is
// identified by EITHER its partID or its callID. Different paths key
// the same logical call differently (the session.* path carries a
// call id, the legacy part path keys on the part id), so the state
// is registered under BOTH ids and a lookup by either one resolves
// to the single state — never two states (two indexes, one of them
// opening with an empty name and the same id). Frames carrying
// neither id share the "__tool__" bucket key only; the sentinel is
// a map key, never stored as partID, so tc.id() stays "" for such a
// call and it is not deliverable until a real id arrives on a frame
// that resolves to it.
func (c *turnCollector) ensureTool(partID, callID, name, owner string) *toolCallState {
	if c.tools == nil {
		c.tools = make(map[string]*toolCallState)
	}
	var tc *toolCallState
	if partID != "" {
		tc = c.tools[partID]
	}
	if tc == nil && callID != "" {
		tc = c.tools[callID]
	}
	if tc == nil && partID == "" && callID == "" {
		// Id-less frames share one bucket (map key only, see the
		// identity rule above) so their arguments accumulate on a
		// single held state instead of splitting per frame.
		tc = c.tools["__tool__"]
	}
	if tc == nil {
		tc = &toolCallState{partID: partID, callID: callID, name: name, owner: owner, index: len(c.toolOrder)}
		c.toolOrder = append(c.toolOrder, tc)
	}
	if tc.partID == "" {
		tc.partID = partID
	}
	if tc.callID == "" {
		tc.callID = callID
	}
	if tc.name == "" {
		tc.name = name
	}
	if tc.owner == "" {
		tc.owner = owner
	}
	// Register every known identity for this call so a later frame
	// keyed by the other id (or by tc.id(), which is callID||partID)
	// finds this same state.
	if tc.partID != "" {
		c.tools[tc.partID] = tc
	}
	if tc.callID != "" {
		c.tools[tc.callID] = tc
	}
	if partID != "" {
		c.tools[partID] = tc
	}
	if callID != "" {
		c.tools[callID] = tc
	}
	key := tc.partID
	if key == "" {
		key = tc.callID
	}
	if key == "" {
		key = "__tool__"
		c.tools[key] = tc
	}
	c.registerPart(key, owner, "tool")
	return tc
}

// maybeEmitTool forwards a tool call's header (once, when its name
// AND id are known) and any not-yet-forwarded argument tail to the
// streaming sink. A strict client requires id+name when creating a
// call for an index and rejects a bare tail for an index that has no
// header, so: no valid header is ever emitted with an empty id or
// name, headerEmitted is never set without a valid header, and no
// tail is emitted until the header has gone out. Arguments that
// arrive before the header is knowable are held in the state
// (delta/snapshot) and forwarded once the header can be sent; a
// call that reaches turn end still undeliverable is dropped
// entirely (flushToolEmission) rather than emitted invalidly. There
// is deliberately no force escape hatch.
func (c *turnCollector) maybeEmitTool(tc *toolCallState) {
	if c.onTool == nil {
		return
	}
	if !tc.headerEmitted {
		if !tc.deliverable() {
			return
		}
		// One id must never appear on two indexes: if another
		// state already emitted this id, suppress this header
		// (and its tail) entirely.
		for _, other := range c.toolOrder {
			if other != tc && other.headerEmitted && other.assembledID() == tc.id() {
				c.logToolDrop(tc, "duplicate id already emitted on another index")
				return
			}
		}
		// Pin the wire id now: a callID filling in later must not
		// diverge the assembled id from the streamed one.
		tc.wireID = tc.id()
		c.onTool(map[string]interface{}{
			"index": tc.index,
			"id":    tc.wireID,
			"type":  "function",
			"function": map[string]interface{}{
				"name":      tc.name,
				"arguments": "",
			},
		})
		tc.headerEmitted = true
		tc.emittedArgs = ""
	}
	args := tc.currentArgs()
	if args == tc.emittedArgs || sameJSONArgs(args, tc.emittedArgs) {
		// Same arguments in a different textual representation:
		// never re-emit (that is the "{...}{...}" corruption).
		tc.emittedArgs = args
		return
	}
	chunk, emit, _ := partTextEmission(tc.emittedArgs, true, args)
	if !emit {
		return
	}
	c.onTool(map[string]interface{}{
		"index": tc.index,
		"function": map[string]interface{}{
			"arguments": chunk,
		},
	})
	tc.emittedArgs = args
}

// flushToolEmission emits any held tool headers/argument tails at
// turn end (streaming callers). Calls still not deliverable (no
// usable name/id) emit nothing here — they are dropped, never
// emitted as an invalid header.
func (c *turnCollector) flushToolEmission() {
	for _, tc := range c.toolOrder {
		if !tc.deliverable() {
			c.logToolDrop(tc, "undeliverable at turn-end flush: empty id and/or name")
			continue
		}
		c.maybeEmitTool(tc)
	}
}

// toolAccepted reports whether a tool state's owner passes the
// same classification filter toolCallsResult applies.
func (c *turnCollector) toolAccepted(tc *toolCallState) bool {
	if tc.owner != "" && c.userIDs[tc.owner] {
		return false
	}
	if tc.owner != "" && len(c.assistantIDs) > 0 && !c.assistantIDs[tc.owner] {
		return false
	}
	return true
}

// hasDeliverableTool reports whether any accepted tool call is
// deliverable (usable id+name). It backs the finish_reason
// derivation: a turn whose only tool calls are undeliverable (and
// therefore dropped) must not claim tool_calls.
func (c *turnCollector) hasDeliverableTool() bool {
	for _, tc := range c.toolOrder {
		if c.toolAccepted(tc) && tc.deliverable() {
			return true
		}
	}
	return false
}

// toolCallsResult assembles the final OpenAI tool_calls list: one
// entry per tool call, in arrival order, with the stable service
// call id (falling back to the part id), the function name, and the
// complete arguments exactly once. Undeliverable calls (empty id or
// name) are dropped entirely, and a single id is never emitted
// twice.
func (c *turnCollector) toolCallsResult() []map[string]interface{} {
	if len(c.toolOrder) == 0 {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(c.toolOrder))
	seenIDs := make(map[string]bool)
	for _, tc := range c.toolOrder {
		if !c.toolAccepted(tc) {
			continue
		}
		if !tc.deliverable() {
			c.logToolDrop(tc, "undeliverable in assembled result: empty id and/or name")
			continue
		}
		if seenIDs[tc.assembledID()] {
			c.logToolDrop(tc, "duplicate id in assembled result")
			continue
		}
		seenIDs[tc.assembledID()] = true
		args := tc.currentArgs()
		if args == "" {
			args = "{}"
		}
		out = append(out, map[string]interface{}{
			"id":   tc.assembledID(),
			"type": "function",
			"function": map[string]interface{}{
				"name":      tc.name,
				"arguments": args,
			},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sameJSONArgs reports whether two argument strings decode to the
// same JSON value. A service may deliver one call's arguments first
// as a text snapshot (`{"command": "echo hi"}`) and then as a
// structured input object (marshalled `{"command":"echo hi"}`):
// semantically identical, textually different. Treating the second
// as a rewrite would re-emit the full arguments downstream,
// corrupting the stream into "{...}{...}".
func sameJSONArgs(a, b string) bool {
	if a == b {
		return true
	}
	var va, vb any
	if json.Unmarshal([]byte(a), &va) != nil || json.Unmarshal([]byte(b), &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// setToolSnapshot records a tool arguments snapshot. The first
// representation wins among semantically identical snapshots (see
// sameJSONArgs); a genuinely different snapshot replaces it
// (non-streaming results always use the latest).
func (tc *toolCallState) setSnapshot(args string) {
	if tc.hasSnap {
		if args == tc.snap || sameJSONArgs(args, tc.snap) {
			return
		}
	}
	tc.snap, tc.hasSnap = args, true
}

// argsString renders a snapshot arguments value: strings pass
// through, structured values are JSON-marshalled.
func argsString(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return "", false
		}
		return string(b), true
	}
}

// toolSnapshotFromPart extracts (name, callID, arguments, hasArgs)
// from a legacy message.part.updated tool part. Observed shapes:
// {tool|name, callID, state:{input}} and {function:{name,arguments}}.
func toolSnapshotFromPart(part map[string]any) (name, callID, args string, hasArgs bool) {
	name = evString(part, "tool", "name")
	if fn := evMap(part, "function"); fn != nil && name == "" {
		name = evString(fn, "name")
	}
	state := evMap(part, "state")
	if state != nil && name == "" {
		name = evString(state, "tool", "name")
	}
	callID = evString(part, "callID", "callId", "call_id", "toolCallId", "tool_call_id")
	candidates := []any{}
	if state != nil {
		candidates = append(candidates, state["input"], state["args"], state["arguments"])
	}
	candidates = append(candidates, part["input"], part["args"], part["arguments"])
	if fn := evMap(part, "function"); fn != nil {
		candidates = append(candidates, fn["arguments"], fn["input"])
	}
	for _, cand := range candidates {
		if s, ok := argsString(cand); ok {
			return name, callID, s, true
		}
	}
	return name, callID, "", false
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
	case "session.error", "session.execution.failed":
		errVal := payload["error"]
		if errVal == nil {
			errVal = payload
		}
		if st, msg, ok := parseTurnErrorValue(errVal); ok {
			c.hasSessErr = true
			c.sessErrStatus = st
			c.sessErrMsg = msg
		}
	default:
		// The v2 service (2.4.6) streams the turn as session.*
		// frames (step/text/reasoning/tool/execution) instead of
		// message.* part frames; both shapes feed the same
		// collector state.
		if strings.HasPrefix(ev.Type, "session.") {
			c.handleSessionFrame(ev.Type, payload)
		}
	}
}

// sessionPartKey builds the stable part key for one v2 text/reasoning
// segment: the owning assistant message plus the segment ordinal.
func sessionPartKey(payload map[string]any, prefix string) (key, owner string) {
	owner = evString(payload, "assistantMessageID", "messageID", "messageId", "message_id")
	if owner == "" {
		owner = "__stream__"
	}
	return owner + "/" + prefix + evOrdinal(payload), owner
}

// handleSessionFrame folds one session.* frame into the collector.
// Frames for an as-yet-unannounced assistant message are held in
// pending exactly like legacy part frames; step.started announces.
func (c *turnCollector) handleSessionFrame(typ string, payload map[string]any) {
	owner := evString(payload, "assistantMessageID", "messageID", "messageId", "message_id")
	switch typ {
	case "session.step.started":
		if owner != "" {
			c.onMessageUpdated(map[string]any{"info": map[string]any{"id": owner, "role": "assistant"}})
		}
		return
	case "session.step.ended":
		f := evString(payload, "rawFinish")
		if f == "" {
			f = evString(payload, "finish")
		}
		if f != "" {
			c.finish = f
		}
		return
	}
	isText := typ == "session.text.started" || typ == "session.text.delta" || typ == "session.text.ended"
	isReasoning := typ == "session.reasoning.started" || typ == "session.reasoning.delta" || typ == "session.reasoning.ended"
	isTool := strings.HasPrefix(typ, "session.tool.")
	if !isText && !isReasoning && !isTool {
		return // execution/model/inbox/usage frames carry no reply content
	}
	if c.mustStash(owner) {
		c.pending = append(c.pending, pendingFrame{typ: typ, payload: payload})
		return
	}
	if !c.accepted(owner) {
		return
	}
	switch {
	case isText:
		c.applySessionPart(payload, false, typ == "session.text.delta")
	case isReasoning:
		c.applySessionPart(payload, true, typ == "session.reasoning.delta")
	case isTool:
		c.applySessionTool(payload, typ)
	}
}

// applySessionPart folds one v2 text/reasoning frame: delta frames
// append, started/ended frames are snapshots (ended carries the
// segment's full text; started registers the segment).
func (c *turnCollector) applySessionPart(payload map[string]any, reasoning, isDelta bool) {
	prefix := "t"
	typ := "text"
	if reasoning {
		prefix = "r"
		typ = "reasoning"
	}
	key, owner := sessionPartKey(payload, prefix)
	if !c.accepted(owner) {
		return
	}
	if isDelta {
		c.applyTextLikeDelta(key, owner, typ, evString(payload, "delta", "text"))
		return
	}
	c.applyTextLikeSnapshot(key, owner, typ, evString(payload, "text"))
}

// applySessionTool folds one v2 tool frame. Observed sequence per
// call: session.tool.input.started {id, name} ->
// session.tool.input.ended {id, text: <JSON arguments>} ->
// session.tool.called {id, input:{...}} -> progress/success. The
// call id is stable across all of them; the latest argument
// snapshot wins so arguments are emitted exactly once.
func (c *turnCollector) applySessionTool(payload map[string]any, typ string) {
	owner := evString(payload, "assistantMessageID", "messageID", "messageId", "message_id")
	if !c.accepted(owner) {
		return
	}
	callID := evString(payload, "id", "callID", "callId", "call_id")
	partID := evString(payload, "partID", "partId")
	if partID == "__tool__" {
		partID = "" // sentinel bucket key, never a wire identity
	}
	name := evString(payload, "name", "tool")
	// Pass the true part/call identities separately: ensureTool
	// registers both so this path and the part path converge on one
	// state for the same logical call.
	tc := c.ensureTool(partID, callID, name, owner)
	switch typ {
	case "session.tool.input.delta":
		tc.delta.WriteString(evString(payload, "delta", "text"))
	case "session.tool.input.ended":
		if s, ok := payload["text"].(string); ok {
			tc.setSnapshot(s)
		}
	case "session.tool.called":
		if s, ok := argsString(payload["input"]); ok {
			tc.setSnapshot(s)
		}
	}
	c.maybeEmitTool(tc)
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
	owner := evString(payload, "messageID", "messageId", "message_id")
	switch {
	case isToolPartType(field):
		name, callID := evString(payload, "tool", "name"), evString(payload, "callID", "callId", "call_id")
		if part := evMap(payload, "part"); part != nil {
			n, cid, _, _ := toolSnapshotFromPart(part)
			if name == "" {
				name = n
			}
			if callID == "" {
				callID = cid
			}
		}
		toolPartID := partID
		if toolPartID == "__stream__" || toolPartID == "__tool__" {
			toolPartID = "" // sentinel grouping keys, never wire identities
		}
		tc := c.ensureTool(toolPartID, callID, name, owner)
		tc.delta.WriteString(delta)
		c.maybeEmitTool(tc)
	case isReasoningPartType(field):
		c.applyTextLikeDelta(partID, owner, "reasoning", delta)
	default: // "text", empty, or unknown field treated as text
		c.applyTextLikeDelta(partID, owner, "text", delta)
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
	messageID := evString(part, "messageID", "messageId", "message_id")
	if !c.accepted(messageID) {
		return
	}
	typ := evString(part, "type")
	if isToolPartType(typ) {
		name, callID, args, hasArgs := toolSnapshotFromPart(part)
		// True part identity (part.id) separate from callID:
		// ensureTool registers both, collapsing this path with
		// the session.* path onto one state per logical call.
		partID := evString(part, "id")
		if partID == "__tool__" {
			partID = "" // sentinel bucket key, never a wire identity
		}
		tc := c.ensureTool(partID, callID, name, messageID)
		if hasArgs {
			tc.setSnapshot(args)
		}
		c.maybeEmitTool(tc)
		return
	}
	text, ok := part["text"].(string)
	if !ok {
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
	if isReasoningPartType(typ) {
		c.applyTextLikeSnapshot(key, messageID, "reasoning", text)
		return
	}
	c.applyTextLikeSnapshot(key, messageID, "text", text)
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
	return text, reasoning, derivedFinishReason(c.finish, c.hasDeliverableTool())
}

// derivedFinishReason maps the upstream finish string to the
// downstream finish_reason. hasDeliverableTool (an accepted call
// with usable id+name actually exists) is the ONLY path to
// "tool_calls": a tool-family upstream string alone must not claim
// tool_calls when every call was dropped as undeliverable, and a
// deliverable call still beats "length" (pre-existing precedence).
func derivedFinishReason(infoFinish string, hasDeliverableTool bool) string {
	f := strings.ToLower(strings.TrimSpace(infoFinish))
	if hasDeliverableTool {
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
			if ev.Type == "session.error" || ev.Type == "session.execution.failed" {
				p.abortSession(sessionID)
				st, msg := http.StatusBadGateway, "session error"
				if c.hasSessErr {
					st, msg = c.sessErrStatus, c.sessErrMsg
				}
				return st, fmt.Errorf("opencode: %s", msg)
			}
			// session.idle ends prompt_async turns; the v2 service
			// instead emits session.execution.succeeded when the
			// agent loop finishes (no idle frame follows).
			if ev.Type == "session.idle" || ev.Type == "session.execution.succeeded" {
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
	// after/before are the poll baselines (see session.go), used only
	// by the blocking-prompt hybrid path's safety-net message read;
	// fresh marks a miss-created session (abandoned-cleanup in the
	// streaming goroutine). Zero on the prompt_async path.
	after  int64
	before int
	fresh  bool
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

// streamErrorBody renders the JSON error object used both as the
// pre-content HTTP error body and inside the post-commit SSE error
// frame: {"error":{"code":N,"message":...,"type":"upstream_error"}}.
func streamErrorBody(status int, err error) []byte {
	if status == 0 {
		status = http.StatusBadGateway
	}
	msg := "upstream error"
	if err != nil {
		msg = err.Error()
	}
	b, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"message": msg, "type": "upstream_error", "code": status},
	})
	return b
}

func streamErrorFrameBytes(status int, err error) []byte {
	return append(append([]byte("data: "), streamErrorBody(status, err)...), "\n\n"...)
}

// streamOutcome is a streaming turn's terminal result, handed to
// the gate's waiter (the ChatCompletion caller) exactly once.
type streamOutcome struct {
	status int
	err    error
	// committed records whether any meaningful content (a text or
	// reasoning delta, or a tool-call chunk) had been enqueued
	// before the terminal outcome. Computed by finish under the
	// gate lock, so it is authoritative even when the waiter wakes
	// on the outcome channel rather than the first-content signal.
	committed bool
}

// streamGate defers the HTTP status decision of a streaming turn
// until the turn is known to produce content.
//
// The turn goroutine enqueues SSE chunks into the gate (never
// blocking: the caller has not returned the pipe yet, so nobody
// could read it) and a pump goroutine forwards queued chunks to the
// pipe in order. The ChatCompletion caller waits in awaitCommit for
// the first meaningful chunk (first content/reasoning delta or
// tool-call chunk) OR the terminal outcome:
//
//   - content first (or a successful terminal): the 200 is
//     committed and the caller returns the stream; a later failure
//     is signalled in-band (one error frame, then [DONE]).
//   - terminal failure before any content: nothing was ever
//     written to the pipe, so the caller returns the real non-2xx
//     status with a JSON error body (isStream=false) and the
//     router/proxy fail over exactly as for a non-streaming
//     upstream error.
//
// The queue is unbounded but lives only for the turn (bounded by
// the generation budget); the pump applies the budget context to
// ordinary pipe writes (via writeStreamChunk), so a caller that
// never reads still unwinds at expiry exactly as the direct-write
// version did, and a pump write failure is reported back through
// enqueue so the collector aborts the turn on the next frame
// (forwardErr). Terminal chunks (the finish chunk, the error
// frame, [DONE]) are the exception: they are written without the
// budget context, because a budget expiry is often the very reason
// the turn ended — racing those writes against the already-expired
// budget context would drop the error frame/[DONE] the client is
// waiting on. A terminal write therefore blocks only until the
// reader consumes it or closes the pipe (both finite, normal
// stream-teardown events).
type streamGate struct {
	ctx context.Context
	pw  *io.PipeWriter

	mu       sync.Mutex
	queue    []gateChunk
	closed   bool
	content  bool
	sinkErr  error
	notify   chan struct{}
	first    chan struct{}
	result   chan streamOutcome
	pumpDone chan struct{}
}

type gateChunk struct {
	b        []byte
	terminal bool
}

func newStreamGate(ctx context.Context, pw *io.PipeWriter) *streamGate {
	return &streamGate{
		ctx:      ctx,
		pw:       pw,
		notify:   make(chan struct{}, 1),
		first:    make(chan struct{}),
		result:   make(chan streamOutcome, 1),
		pumpDone: make(chan struct{}),
	}
}

// enqueue appends one SSE chunk. content marks the first meaningful
// frames (text/reasoning deltas, tool-call chunks) that commit the
// 200; terminal marks the turn's final chunks (finish chunk, error
// frame, [DONE]), which the pump delivers without racing the budget
// context. It returns the pump's first write error once the pipe
// sink has failed, mirroring the old direct-write forwardErr signal.
func (g *streamGate) enqueue(b []byte, content, terminal bool) error {
	g.mu.Lock()
	if g.sinkErr != nil {
		err := g.sinkErr
		g.mu.Unlock()
		return err
	}
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.queue = append(g.queue, gateChunk{b: b, terminal: terminal})
	if content && !g.content {
		g.content = true
		close(g.first)
	}
	g.mu.Unlock()
	select {
	case g.notify <- struct{}{}:
	default:
	}
	return nil
}

func (g *streamGate) hasContent() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.content
}

// finish closes the queue to new chunks and delivers the terminal
// outcome to the waiter. Called by the turn goroutine after every
// chunk (including any terminal error/finish frames) is enqueued.
func (g *streamGate) finish(outcome streamOutcome) {
	g.mu.Lock()
	outcome.committed = g.content
	g.closed = true
	g.mu.Unlock()
	select {
	case g.notify <- struct{}{}:
	default:
	}
	g.result <- outcome
}

// awaitCommit blocks the ChatCompletion caller until the first
// meaningful chunk or the terminal outcome, reporting whether the
// 200 may be committed. A successful terminal outcome always
// commits (an empty but successful stream still ends with the
// finish chunk and [DONE]); a failure commits only when content
// preceded it.
func (g *streamGate) awaitCommit() (bool, streamOutcome) {
	select {
	case <-g.first:
		return true, streamOutcome{}
	case out := <-g.result:
		return out.committed || out.err == nil, out
	}
}

// pump forwards queued chunks to the pipe in order and closes the
// writer when the queue is closed and drained (or on the first
// write failure, recording sinkErr for the turn goroutine).
func (g *streamGate) pump() {
	defer close(g.pumpDone)
	defer g.pw.Close()
	for {
		g.mu.Lock()
		for len(g.queue) == 0 && !g.closed {
			g.mu.Unlock()
			<-g.notify
			g.mu.Lock()
		}
		if len(g.queue) == 0 {
			g.mu.Unlock()
			return
		}
		chunk := g.queue[0]
		g.queue[0] = gateChunk{}
		g.queue = g.queue[1:]
		if len(g.queue) == 0 {
			g.queue = g.queue[:0]
		}
		g.mu.Unlock()
		// Ordinary chunks race the budget context (a stalled
		// reader unwinds at expiry); terminal chunks must be
		// delivered even when the budget is what ended the turn,
		// so they block only on the reader / pipe close.
		writeCtx := g.ctx
		if chunk.terminal {
			writeCtx = context.Background()
		}
		if err := writeStreamChunk(writeCtx, g.pw, chunk.b); err != nil {
			g.mu.Lock()
			if g.sinkErr == nil {
				g.sinkErr = err
			}
			g.mu.Unlock()
			return
		}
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
// hybrid capability (one log line, cached; see hybridturn.go) and
// the caller re-runs this same turn as a blocking-/prompt +
// event-assembly turn on a fresh subscription. That happens before
// acceptance — no prompt was accepted, no session state recorded,
// the subscription is released by the deferred unsubscribe — so the
// hybrid re-posts the identical prompt on the identical session.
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
			if args.stream {
				// No content can have been emitted yet: surface
				// the real status with a JSON body (no stream
				// was ever committed), like every other
				// pre-content streaming failure.
				return io.NopCloser(bytes.NewReader(streamErrorBody(status, exp))), false, false, status, nil
			}
			return nil, false, false, status, exp
		}
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			// Route absent on this service version (e.g. the
			// 2.4.6-era local service: /api/event streams fine
			// but prompt_async does not exist). Settle the
			// hybrid capability once (one log line, no
			// re-probe on later turns) and let the caller run
			// this turn through the blocking-/prompt +
			// event assembly (hybridturn.go) on a fresh
			// subscription. The prompt was not accepted and
			// no session state was recorded, so nothing is
			// lost or duplicated.
			p.settleHybridPrompt(fmt.Sprintf("POST prompt_async (status %d)", code))
			return nil, false, true, 0, nil
		}
		promptErr := fmt.Errorf("opencode: prompt failed: %v", err)
		if args.stream {
			// Pre-content failure (see the budget branch
			// above): real status, JSON body, no stream.
			st := codeOr(code, http.StatusBadGateway)
			return io.NopCloser(bytes.NewReader(streamErrorBody(st, promptErr))), false, false, st, nil
		}
		return nil, false, false, codeOr(code, http.StatusBadGateway), promptErr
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

	// Streaming: the 200 is deferred (see streamGate). The turn
	// goroutine below enqueues chunks into the gate and a pump
	// forwards them to the pipe; this caller blocks in awaitCommit
	// until the first meaningful chunk or the terminal outcome.
	// Only then is ownership of the turn, the subscription, the
	// conversation lock and the budget cancel transferred to the
	// goroutine (committed stream), or — for a failure before any
	// content — reclaimed here with the turn goroutine fully
	// drained (turnDone) so the real non-2xx status can be
	// returned with a JSON error body and failover can happen.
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
	c.onTool = func(tcDelta map[string]interface{}) {
		d := map[string]interface{}{"tool_calls": []map[string]interface{}{tcDelta}}
		if firstChunk {
			d["role"] = "assistant"
			firstChunk = false
		}
		writeDelta(d)
	}
	// Deferred execution is registration-reversed: unsubscribe,
	// then releaseAll, then turnDone. The
	// unsubscribe-before-lock-release order matters: the next turn
	// of this conversation may subscribe and prompt the moment the
	// lock frees, and it must never be able to receive a frame
	// broadcast for this turn. (The collector's pending-frame
	// gating covers the residual window where the shared reader
	// dispatches a late post-idle frame only after the next turn
	// has already subscribed.) The pump (not this goroutine) closes
	// pw once the queue has drained, and the goroutine waits for
	// the pump before its defers run so releaseAll's context
	// cancel can never truncate chunks still being forwarded.
	turnDone := make(chan struct{})
	go gate.pump()
	go func() {
		defer close(turnDone)
		defer args.releaseAll()
		defer args.unsubscribe()
		status, err := p.consumeEventTurn(args.ctx, args.parentCtx, args.budget, args.deadline, args.sessionID, args.sub.ch, c)
		if err != nil {
			if c.forwardErr == nil && gate.hasContent() {
				// Content already began, so the 200 is
				// committed and failover is no longer
				// possible: surface the failure in-band
				// as exactly one SSE error frame followed
				// by [DONE] so clients terminate cleanly
				// (the session has already been interrupted
				// where required).
				_ = gate.enqueue(streamErrorFrameBytes(status, err), false, true)
				_ = gate.enqueue([]byte("data: [DONE]\n\n"), false, true)
			}
			// Before any content nothing is enqueued: the
			// waiter returns the real status instead.
			gate.finish(streamOutcome{status: status, err: err})
			<-gate.pumpDone
			return
		}
		_, _, finish := c.result()
		c.flushToolEmission()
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
		// Terminal failure before any content reached the
		// pipe: return the real status with a JSON error
		// body (isStream=false), exactly like a non-streaming
		// upstream error, so the router fails over. The turn
		// goroutine has already signalled; wait for it to
		// finish releasing the subscription and lock (its
		// defers are idempotent with this caller's, so the
		// deferred unsubscribe/release below are no-ops).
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

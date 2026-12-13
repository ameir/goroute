package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// apiKind is the wire protocol a model exposes on opencode.ai.
type apiKind string

const (
	apiResponses       apiKind = "responses"
	apiChatCompletions apiKind = "chat-completions"
	apiMessages        apiKind = "messages"
	apiEmbeddings      apiKind = "embeddings"
)

// modelAPIs caches the per-model API list from the hosted /models endpoint, so
// dispatch uses the real metadata instead of guessing from model names.
type modelAPIs struct {
	byModel map[string][]apiKind
	fetched time.Time
}

const modelAPIsTTL = 10 * time.Minute

// fetchModelAPIs loads and caches the model→APIs mapping. On failure it
// returns nil and callers fall back to heuristics.
func (p *Provider) fetchModelAPIs() map[string][]apiKind {
	p.mu.RLock()
	c := p.apiCache
	p.mu.RUnlock()
	if c != nil && time.Since(c.fetched) < modelAPIsTTL {
		return c.byModel
	}

	httpReq, err := http.NewRequest(http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil
	}
	key, orgID := p.authForRequest()
	p.applyHeaders(httpReq, key, newSessionID(), orgID, p.resolveProject(""))
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var data struct {
		Data []struct {
			ID  string                     `json:"id"`
			API map[string]json.RawMessage `json:"api"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}
	out := make(map[string][]apiKind, len(data.Data))
	for _, m := range data.Data {
		for name := range m.API {
			out[m.ID] = append(out[m.ID], apiKind(name))
		}
	}
	p.mu.Lock()
	p.apiCache = &modelAPIs{byModel: out, fetched: time.Now()}
	p.mu.Unlock()
	return out
}

// kindsFor returns the APIs a model exposes, falling back to name heuristics
// when the catalog is unavailable.
func (p *Provider) kindsFor(model string) []apiKind {
	if byModel := p.fetchModelAPIs(); byModel != nil {
		if kinds, ok := byModel[model]; ok && len(kinds) > 0 {
			return kinds
		}
	}
	return heuristicAPIs(model)
}

func heuristicAPIs(model string) []apiKind {
	id := strings.ToLower(model)
	switch {
	case strings.Contains(id, "claude"):
		return []apiKind{apiMessages}
	case strings.Contains(id, "embedding"):
		return []apiKind{apiEmbeddings}
	case strings.HasPrefix(id, "big-pickle"), strings.Contains(id, "mimo"), strings.Contains(id, "deepseek-v4.1-flash"):
		return []apiKind{apiChatCompletions}
	default:
		return []apiKind{apiResponses}
	}
}

func hasKind(kinds []apiKind, want apiKind) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}

// doResponses sends the Responses API payload and translates the SSE stream
// back into chat-completions chunks (or a single JSON completion when the
// caller did not ask to stream).
func (p *Provider) doResponses(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	harness := p.harnessConfig()
	freeLane := isFreeLaneModel(req.Model)
	project := p.resolveProject(req.ProjectID)
	firstRole, firstText := "", ""
	if len(req.Messages) > 0 {
		firstRole = req.Messages[0].Role
		firstText = contentText(req.Messages[0].Content)
	}
	sessionID, convKey := p.upstreamSessionID(project, req.SessionID, firstRole, firstText)
	// Always request an upstream stream: the Responses surface streams, and we
	// can still collapse to a single JSON completion for non-streaming callers.
	payload, err := buildResponsesRequest(req, sessionID, true, harness, freeLane)
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal responses request: %w", err)
	}
	body, _ := json.Marshal(payload)

	key, orgID := p.authForRequest()
	if key == "" {
		key = PublicKey
	}
	anonymous := isAnonymousKey(key)
	gzipped := false
	if anonymous {
		gz, isGzipped, gerr := gzipPayload(body)
		if gerr != nil {
			return nil, false, 0, fmt.Errorf("gzip responses request: %w", gerr)
		}
		body = gz
		gzipped = isGzipped
	}
	base := p.baseURL
	if freeLane {
		base = p.freeLaneBaseURL()
	}
	build := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if gzipped {
			httpReq.Header.Set("Content-Encoding", "gzip")
		}
		// Responses lane only: text/event-stream is preset here and
		// wins over applyHeaders' anonymous */* default. No genuine
		// CLI /responses capture exists in
		// /tmp/opencode/authcap/captures/ (chat/completions only, all
		// "*/*"), so this behaviour is retained unchanged pending
		// one -- do not "align" it without capture evidence.
		httpReq.Header.Set("Accept", "text/event-stream")
		p.applyHeaders(httpReq, key, sessionID, orgID, project)
		return httpReq, nil
	}

	resp, err := p.sendInference(ctx, freeLane, anonymous, convKey, build)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Body, false, resp.StatusCode, nil
	}

	if req.Stream {
		return translateResponsesStream(resp.Body, req.Model), true, http.StatusOK, nil
	}
	defer resp.Body.Close()
	text, finishReason, toolCalls, err := responsesTextFromSSE(resp.Body)
	if err != nil {
		// A failed Responses stream must surface as an error, not a fake
		// stop completion: pass through its status/body when carried, else
		// 502 with the upstream detail (Responses errors usually carry only
		// string codes, no HTTP status).
		if body, status, ok := sseErrorResponse(err); ok {
			return io.NopCloser(bytes.NewReader(body)), false, status, nil
		}
		return nil, false, http.StatusBadGateway, err
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	created := int(time.Now().Unix())
	message := map[string]interface{}{"role": "assistant", "content": text}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	out, _ := json.Marshal(map[string]interface{}{
		"id":      fmt.Sprintf("chatcmpl-%d", created),
		"object":  "chat.completion",
		"created": created,
		"model":   req.Model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
	})
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

// responsesToolCallState tracks one function call while a Responses stream
// is translated (streaming) or collapsed (non-streaming).
//
// The real service delivers one call's arguments in overlapping forms: a
// response.function_call_arguments.delta (fragments that concatenate to the
// full arguments), then the same full arguments again as a snapshot on
// response.function_call_arguments.done / response.output_item.done.
// Forwarding both forms verbatim corrupts a streaming client into
// "{...}{...}" (invalid JSON). The state therefore records what has already
// been emitted downstream (streaming) / the concatenated fragments and the
// latest snapshot (non-streaming), and snapshot handling applies the same
// semantic-equality dedup as the cli provider (see sameJSONArgs /
// setSnapshot in pkg/providers/opencodecli/eventturn.go): a snapshot that
// decodes to the same JSON value as what was already sent is never
// re-emitted, a snapshot extending what was sent forwards only the new
// tail, and only a genuinely different snapshot forwards (again) in full.
type responsesToolCallState struct {
	index         int
	itemID        string
	callID        string
	name          string
	emitted       string // streaming: argument text already forwarded
	delta         strings.Builder
	snap          string
	hasSnap       bool
	headerEmitted bool
	// dropLogged makes the undeliverable/duplicate drop log lines
	// fire once per call even when drop points run repeatedly
	// (assembled()/hasTools() are consulted more than once).
	dropLogged bool
}

func (tc *responsesToolCallState) id() string {
	if tc.callID != "" {
		return tc.callID
	}
	return tc.itemID
}

// deliverable reports whether this call may be put on the wire: a
// strict OpenAI client requires id AND function name when creating
// a tool call for an index, so a call missing either is dropped
// entirely rather than emitted as an invalid header.
func (tc *responsesToolCallState) deliverable() bool {
	return tc.name != "" && tc.id() != ""
}

// logDropOnce records (once per call) that this call is being
// dropped rather than emitted, with its id/name state and the
// reason — the only signal if the service keeps omitting names.
func (tc *responsesToolCallState) logDropOnce(reason string) {
	if tc.dropLogged {
		return
	}
	tc.dropLogged = true
	log.Printf("[opencode] dropping tool call index=%d id=%q name=%q itemID=%q callID=%q reason=%s", tc.index, tc.id(), tc.name, tc.itemID, tc.callID, reason)
}

// setSnapshot records a full-arguments snapshot. Among semantically
// identical snapshots the first representation wins (see sameJSONArgs); a
// genuinely different snapshot replaces it, so the non-streaming assembly
// always uses the latest distinct arguments.
func (tc *responsesToolCallState) setSnapshot(args string) {
	if tc.hasSnap && sameJSONArgs(args, tc.snap) {
		return
	}
	tc.snap, tc.hasSnap = args, true
}

func (tc *responsesToolCallState) currentArgs() string {
	if tc.hasSnap {
		return tc.snap
	}
	return tc.delta.String()
}

// assembled renders the OpenAI message.tool_calls entry for this call.
func (tc *responsesToolCallState) assembled() map[string]interface{} {
	args := tc.currentArgs()
	if args == "" {
		args = "{}"
	}
	return map[string]interface{}{
		"id":   tc.id(),
		"type": "function",
		"function": map[string]interface{}{
			"name":      tc.name,
			"arguments": args,
		},
	}
}

// sameJSONArgs reports whether two argument strings decode to the same JSON
// value. Identical text short-circuits; otherwise both sides must parse and
// be DeepEqual (so `{"command":"x"}` and `{"command": "x"}` are the same
// arguments even though their bytes differ).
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

// responsesSnapshotTail computes what part of a full-arguments snapshot
// still needs forwarding given the argument text already emitted
// downstream: nothing for a textual or semantic repeat of what was sent,
// the unseen tail for a prefix extension, and the full snapshot for a
// genuine rewrite (a stream cannot retract bytes already sent, mirroring
// the cli provider's partTextEmission semantics).
func responsesSnapshotTail(emitted, snap string) (string, bool) {
	if snap == "" || snap == emitted || sameJSONArgs(snap, emitted) {
		return "", false
	}
	if emitted == "" {
		return snap, true
	}
	if strings.HasPrefix(snap, emitted) {
		tail := snap[len(emitted):]
		return tail, tail != ""
	}
	return snap, true
}

// responsesToolCollector owns the per-call states of one Responses stream,
// keyed by item id, call id, and output index, in first-sight order. The
// first non-empty id/name wins per call, so ids and names stay stable
// across a call's frames; indexes are dense (0, 1, ...) in arrival order.
type responsesToolCollector struct {
	byKey    map[string]*responsesToolCallState
	byOutput map[int]*responsesToolCallState
	order    []*responsesToolCallState
}

func newResponsesToolCollector() *responsesToolCollector {
	return &responsesToolCollector{
		byKey:    make(map[string]*responsesToolCallState),
		byOutput: make(map[int]*responsesToolCallState),
	}
}

func (c *responsesToolCollector) ensure(itemID, callID, name string, outputIndex int, hasOutputIndex bool) *responsesToolCallState {
	var tc *responsesToolCallState
	if itemID != "" {
		tc = c.byKey[itemID]
	}
	if tc == nil && callID != "" {
		tc = c.byKey[callID]
	}
	if tc == nil && hasOutputIndex {
		tc = c.byOutput[outputIndex]
	}
	if tc == nil {
		tc = &responsesToolCallState{index: len(c.order), itemID: itemID, callID: callID, name: name}
		c.order = append(c.order, tc)
	}
	if tc.itemID == "" {
		tc.itemID = itemID
	}
	if tc.callID == "" {
		tc.callID = callID
	}
	if tc.name == "" {
		tc.name = name
	}
	if tc.itemID != "" {
		c.byKey[tc.itemID] = tc
	}
	if tc.callID != "" {
		c.byKey[tc.callID] = tc
	}
	if itemID != "" {
		c.byKey[itemID] = tc
	}
	if callID != "" {
		c.byKey[callID] = tc
	}
	if hasOutputIndex {
		c.byOutput[outputIndex] = tc
	}
	return tc
}

func (c *responsesToolCollector) assembled() []map[string]interface{} {
	if len(c.order) == 0 {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(c.order))
	seenIDs := make(map[string]bool)
	for _, tc := range c.order {
		// Drop undeliverable calls (empty id/name) entirely and
		// never emit one id twice.
		if !tc.deliverable() {
			tc.logDropOnce("undeliverable in assembled result: empty id and/or name")
			continue
		}
		if seenIDs[tc.id()] {
			tc.logDropOnce("duplicate id in assembled result")
			continue
		}
		seenIDs[tc.id()] = true
		out = append(out, tc.assembled())
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c *responsesToolCollector) hasTools() bool {
	return len(c.assembled()) > 0
}

// translateResponsesStream rewrites Responses SSE events into chat-completions
// chunks as they arrive, so a client sees a normal OpenAI stream.
func translateResponsesStream(r io.ReadCloser, model string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer r.Close()
		defer pw.Close()
		created := int(time.Now().Unix())
		chunk := func(delta map[string]interface{}, finish interface{}) {
			ev := map[string]interface{}{
				"id": fmt.Sprintf("chatcmpl-%d", created), "object": "chat.completion.chunk",
				"created": created, "model": model,
				"choices": []map[string]interface{}{{"index": 0, "delta": delta, "finish_reason": finish}},
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(pw, "data: %s\n\n", b)
		}
		tools := newResponsesToolCollector()
		finishReason := "stop"

		// outputIndexOf reads an event's output_index, when present.
		outputIndexOf := func(ev map[string]interface{}) (int, bool) {
			if oi, ok := ev["output_index"].(float64); ok {
				return int(oi), true
			}
			return 0, false
		}
		// emitBareArgs forwards one argument tail chunk for an index
		// whose header has already gone out. Callers must never use
		// it before emitToolHeader succeeds (a strict client
		// rejects a tail for an index with no header).
		emitBareArgs := func(tc *responsesToolCallState, args string) {
			chunk(map[string]interface{}{
				"tool_calls": []map[string]interface{}{{
					"index": tc.index,
					"function": map[string]interface{}{
						"arguments": args,
					},
				}},
			}, nil)
		}
		// flushHeldArgs forwards arguments held while no valid
		// header could be sent yet (delta fragments buffered in
		// tc.delta, or a snapshot recorded via setSnapshot). A
		// snapshot supersedes buffered fragments (it is the full
		// arguments); the snapshot dedup (responsesSnapshotTail /
		// sameJSONArgs) keeps anything already streamed from
		// being re-emitted. Idempotent once flushed.
		flushHeldArgs := func(tc *responsesToolCallState) {
			if !tc.headerEmitted {
				return
			}
			if tc.hasSnap {
				snap := tc.snap
				tc.delta.Reset()
				if tail, emit := responsesSnapshotTail(tc.emitted, snap); emit {
					emitBareArgs(tc, tail)
					tc.emitted = snap
				}
				return
			}
			if tc.delta.Len() == 0 {
				return
			}
			d := tc.delta.String()
			tc.delta.Reset()
			if tc.emitted != "" && sameJSONArgs(d, tc.emitted) {
				return
			}
			emitBareArgs(tc, d)
			tc.emitted += d
		}
		// emitToolHeader forwards a call's header chunk exactly
		// once, and only when usable id+name are known: it never
		// sets headerEmitted without a valid header, and never
		// puts one id on two indexes. On success it immediately
		// flushes any held arguments after the header. Returns
		// false when the header cannot (yet) be sent.
		emitToolHeader := func(tc *responsesToolCallState) bool {
			if tc.headerEmitted {
				return true
			}
			if !tc.deliverable() {
				return false
			}
			for _, other := range tools.order {
				if other != tc && other.headerEmitted && other.id() == tc.id() {
					tc.logDropOnce("duplicate id already emitted on another index")
					return false
				}
			}
			chunk(map[string]interface{}{
				"tool_calls": []map[string]interface{}{{
					"index": tc.index,
					"id":    tc.id(),
					"type":  "function",
					"function": map[string]interface{}{
						"name":      tc.name,
						"arguments": "",
					},
				}},
			}, nil)
			tc.headerEmitted = true
			flushHeldArgs(tc)
			return true
		}
		// anyHeaderEmitted reports whether any call actually got a
		// valid header on the wire (backs the tool_calls finish
		// reason, so a dropped undeliverable call cannot claim it).
		anyHeaderEmitted := func() bool {
			for _, tc := range tools.order {
				if tc.headerEmitted {
					return true
				}
			}
			return false
		}
		// logHeldDrops records every still-undeliverable held call
		// at a terminal event: those calls are dropped whole (no
		// header ever went out for them), and the log line is the
		// only signal that the service omitted the id/name.
		logHeldDrops := func(where string) {
			for _, tc := range tools.order {
				if !tc.headerEmitted && !tc.deliverable() {
					tc.logDropOnce("held undeliverable at " + where + ": empty id and/or name")
				}
			}
		}
		// emitToolSnapshot forwards only the part of a full-arguments
		// snapshot that was not already streamed for this call (see
		// responsesSnapshotTail). The snapshot is first recorded
		// on the state: if no valid header can be sent yet it is
		// held there (and flushed after the header when id+name
		// arrive); otherwise the header goes first, then the
		// unseen tail as a bare fragment. A repeat of
		// already-streamed arguments emits nothing beyond a
		// still-pending valid header.
		emitToolSnapshot := func(tc *responsesToolCallState, snap string) {
			tc.setSnapshot(snap)
			if !tc.headerEmitted && !emitToolHeader(tc) {
				return // held in the snapshot until id+name are known
			}
			flushHeldArgs(tc)
		}

		chunk(map[string]interface{}{"role": "assistant"}, nil)

		reader := bufio.NewReaderSize(r, 64*1024)
		for {
			line, err := reader.ReadString('\n')
			if len(line) == 0 && err != nil {
				break
			}
			line = strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(line, "data:") {
				if err != nil {
					break
				}
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				if err != nil {
					break
				}
				continue
			}
			var ev map[string]interface{}
			if json.Unmarshal([]byte(data), &ev) != nil {
				if err != nil {
					break
				}
				continue
			}
			switch ev["type"] {
			case "response.output_text.delta":
				if d, ok := ev["delta"].(string); ok && d != "" {
					chunk(map[string]interface{}{"content": d}, nil)
				}
			case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
				if d, ok := ev["delta"].(string); ok && d != "" {
					chunk(map[string]interface{}{"reasoning_content": d}, nil)
				}
			case "response.output_item.added":
				item, _ := ev["item"].(map[string]interface{})
				if item == nil {
					if err != nil {
						break
					}
					continue
				}
				if item["type"] == "function_call" {
					id, _ := item["id"].(string)
					callID, _ := item["call_id"].(string)
					name, _ := item["name"].(string)
					oi, hasOI := outputIndexOf(ev)
					tc := tools.ensure(id, callID, name, oi, hasOI)
					emitToolHeader(tc)
					// A backend may carry arguments on the added item
					// already; forward them through the snapshot dedup.
					if args, _ := item["arguments"].(string); args != "" {
						emitToolSnapshot(tc, args)
					}
					finishReason = "tool_calls"
				}
			case "response.function_call_arguments.delta":
				d, _ := ev["delta"].(string)
				if d == "" {
					if err != nil {
						break
					}
					continue
				}
				itemID, _ := ev["item_id"].(string)
				callID, _ := ev["call_id"].(string)
				name, _ := ev["name"].(string)
				oi, hasOI := outputIndexOf(ev)
				tc := tools.ensure(itemID, callID, name, oi, hasOI)
				// A delta that repeats, in full, arguments already
				// streamed (or buffered while held for a header)
				// for this call — textually identical or the same
				// JSON value in a different textual form — is a
				// re-emission, not a new fragment: suppress it so
				// the concatenated arguments stay one JSON object.
				accumulated := tc.emitted + tc.delta.String()
				if accumulated != "" && sameJSONArgs(d, accumulated) {
					finishReason = "tool_calls"
					break
				}
				if !tc.headerEmitted {
					// Never emit a bare tail before a valid
					// header: emit the header first when
					// id+name are known (flushing anything
					// held before this fragment), otherwise
					// hold this fragment until a later frame
					// makes the header sendable.
					if !emitToolHeader(tc) {
						tc.delta.WriteString(d)
						finishReason = "tool_calls"
						break
					}
					if tc.emitted != "" && sameJSONArgs(d, tc.emitted) {
						finishReason = "tool_calls"
						break
					}
				}
				emitBareArgs(tc, d)
				tc.emitted += d
				finishReason = "tool_calls"
			case "response.function_call_arguments.done":
				// Full-arguments snapshot for one call. It repeats what
				// the deltas already streamed on the observed service,
				// so it goes through the same dedup as output_item.done
				// below instead of being forwarded verbatim.
				args, _ := ev["arguments"].(string)
				if args != "" {
					itemID, _ := ev["item_id"].(string)
					callID, _ := ev["call_id"].(string)
					name, _ := ev["name"].(string)
					oi, hasOI := outputIndexOf(ev)
					tc := tools.ensure(itemID, callID, name, oi, hasOI)
					emitToolSnapshot(tc, args)
					finishReason = "tool_calls"
				}
			case "response.output_item.done":
				item, _ := ev["item"].(map[string]interface{})
				if item != nil && item["type"] == "function_call" {
					finishReason = "tool_calls"
					// Some backends only include full arguments at done;
					// the observed service repeats the delta-streamed
					// arguments here, which the snapshot dedup absorbs.
					args, _ := item["arguments"].(string)
					id, _ := item["id"].(string)
					callID, _ := item["call_id"].(string)
					name, _ := item["name"].(string)
					oi, hasOI := outputIndexOf(ev)
					tc := tools.ensure(id, callID, name, oi, hasOI)
					if args != "" {
						emitToolSnapshot(tc, args)
					} else {
						// This frame may be the first to
						// complete id+name for arguments
						// held from an earlier delta:
						// emit the header (flushing the
						// held arguments after it) now.
						emitToolHeader(tc)
					}
				}
			case "response.completed":
				// A completed response is a normal stop unless tool calls were emitted.
				// Only a call that actually got a valid header counts:
				// an undeliverable call held/dropped above must not
				// claim tool_calls.
				if finishReason != "tool_calls" || !anyHeaderEmitted() {
					finishReason = "stop"
				}
				logHeldDrops("response.completed")
				chunk(map[string]interface{}{}, finishReason)
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			case "response.incomplete":
				// Incomplete usually means max_output_tokens / content filter. Map
				// token-limit truncation to OpenAI's "length" so clients can tell a
				// short model answer apart from a hard cutoff.
				reason := responsesIncompleteReason(ev)
				mapped := "stop"
				if finishReason == "tool_calls" && anyHeaderEmitted() {
					mapped = finishReason
				} else if reason == "max_output_tokens" || reason == "max_tokens" {
					mapped = "length"
				}
				log.Printf("[opencode] model=%s response.incomplete reason=%q finish_reason=%s", model, reason, mapped)
				logHeldDrops("response.incomplete")
				chunk(map[string]interface{}{}, mapped)
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			case "response.failed":
				log.Printf("[opencode] model=%s response.failed: %s", model, responsesEventError(ev))
				chunk(map[string]interface{}{}, "error")
				fmt.Fprint(pw, "data: [DONE]\n\n")
				return
			}
			if err != nil {
				break
			}
		}
		// Upstream ended without a terminal event; close the stream cleanly.
		if finishReason == "tool_calls" && !anyHeaderEmitted() {
			finishReason = "stop"
		}
		logHeldDrops("stream end without terminal event")
		chunk(map[string]interface{}{}, finishReason)
		fmt.Fprint(pw, "data: [DONE]\n\n")
	}()
	return pr
}

// responsesTextFromSSE collects assistant text from a Responses SSE stream.
// We always request stream=true upstream (the free-tier gate requires it) and
// collapse to text for non-streaming callers. It also assembles the tool
// calls the stream carried (delta fragments concatenated, full-arguments
// snapshots deduplicated via setSnapshot) in arrival order, so a caller
// receiving finish_reason="tool_calls" gets the matching message.tool_calls
// instead of an empty stop-shaped message. The returned finish reason
// mirrors the streaming translator (translateResponsesStream): "stop" for a
// completed response, "length" for a max_output_tokens/max_tokens
// truncation, and "tool_calls" when function calls were emitted. Failed /
// generic error events return no text or tool calls and surface as errors,
// exactly as before.
func responsesTextFromSSE(r io.Reader) (string, string, []map[string]interface{}, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var b strings.Builder
	tools := newResponsesToolCollector()
	finishNow := func() string {
		if tools.hasTools() {
			return "tool_calls"
		}
		return "stop"
	}
	outputIndexOf := func(ev map[string]interface{}) (int, bool) {
		if oi, ok := ev["output_index"].(float64); ok {
			return int(oi), true
		}
		return 0, false
	}
	for {
		line, err := reader.ReadString('\n')
		if len(line) == 0 && err != nil {
			if err == io.EOF {
				return b.String(), finishNow(), tools.assembled(), nil
			}
			return b.String(), finishNow(), tools.assembled(), err
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "data:") {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), tools.assembled(), nil
				}
				return b.String(), finishNow(), tools.assembled(), err
			}
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), tools.assembled(), nil
				}
				return b.String(), finishNow(), tools.assembled(), err
			}
			continue
		}
		var ev map[string]interface{}
		if json.Unmarshal([]byte(data), &ev) != nil {
			if err != nil {
				if err == io.EOF {
					return b.String(), finishNow(), tools.assembled(), nil
				}
				return b.String(), finishNow(), tools.assembled(), err
			}
			continue
		}
		// Generic error events ({"type":"error",...} or a top-level "error")
		// are upstream failures, not completions.
		if serr := sseErrorFromEvent(ev, data); serr != nil {
			return "", "", nil, serr
		}
		switch ev["type"] {
		case "response.output_text.delta":
			if d, ok := ev["delta"].(string); ok {
				b.WriteString(d)
			}
		case "response.failed":
			// Same fake-stop flaw as the chat collapse path: propagate the
			// upstream failure instead of returning partial text as success.
			status := 0
			if resp, ok := ev["response"].(map[string]interface{}); ok {
				status = sseStatusFromMap(resp)
			}
			return "", "", nil, &sseUpstreamError{
				Status: status,
				Body:   []byte(data),
				Msg:    responsesEventError(ev),
			}
		case "response.output_item.added", "response.output_item.done":
			if item, _ := ev["item"].(map[string]interface{}); item != nil && item["type"] == "function_call" {
				id, _ := item["id"].(string)
				callID, _ := item["call_id"].(string)
				name, _ := item["name"].(string)
				oi, hasOI := outputIndexOf(ev)
				tc := tools.ensure(id, callID, name, oi, hasOI)
				if args, _ := item["arguments"].(string); args != "" {
					tc.setSnapshot(args)
				}
			}
		case "response.function_call_arguments.delta":
			d, _ := ev["delta"].(string)
			itemID, _ := ev["item_id"].(string)
			callID, _ := ev["call_id"].(string)
			name, _ := ev["name"].(string)
			oi, hasOI := outputIndexOf(ev)
			tc := tools.ensure(itemID, callID, name, oi, hasOI)
			// Suppress a full-form repeat of the already-accumulated
			// arguments (same JSON value, possibly spaced differently),
			// mirroring the streaming translator's delta guard.
			if acc := tc.delta.String(); acc == "" || !sameJSONArgs(d, acc) {
				tc.delta.WriteString(d)
			}
		case "response.function_call_arguments.done":
			if args, _ := ev["arguments"].(string); args != "" {
				itemID, _ := ev["item_id"].(string)
				callID, _ := ev["call_id"].(string)
				name, _ := ev["name"].(string)
				oi, hasOI := outputIndexOf(ev)
				tc := tools.ensure(itemID, callID, name, oi, hasOI)
				tc.setSnapshot(args)
			}
		case "response.completed":
			// A completed response is a normal stop unless tool calls were emitted.
			return b.String(), finishNow(), tools.assembled(), nil
		case "response.incomplete":
			// Incomplete is a truncation with usable partial text (the
			// streaming translator likewise ends it with length/stop, not
			// error), so it is not an upstream failure. Align the finish
			// reason with the streaming translator instead of always
			// reporting stop.
			mapped := finishNow()
			if reason := responsesIncompleteReason(ev); !tools.hasTools() && (reason == "max_output_tokens" || reason == "max_tokens") {
				mapped = "length"
			}
			return b.String(), mapped, tools.assembled(), nil
		}
		if err != nil {
			if err == io.EOF {
				return b.String(), finishNow(), tools.assembled(), nil
			}
			return b.String(), finishNow(), tools.assembled(), err
		}
	}
}

// responsesEventError extracts an error message from a failed Responses event.
func responsesEventError(ev map[string]interface{}) string {
	if e, ok := ev["error"].(map[string]interface{}); ok {
		if m, _ := e["message"].(string); m != "" {
			return m
		}
	}
	if r, ok := ev["response"].(map[string]interface{}); ok {
		if e, ok := r["error"].(map[string]interface{}); ok {
			if m, _ := e["message"].(string); m != "" {
				return m
			}
		}
	}
	return "unknown error"
}

// responsesIncompleteReason extracts the truncation reason from a
// response.incomplete SSE event. The Responses API puts it at
// response.incomplete_details.reason (e.g. "max_output_tokens").
func responsesIncompleteReason(ev map[string]interface{}) string {
	resp, _ := ev["response"].(map[string]interface{})
	if resp == nil {
		return ""
	}
	if d, ok := resp["incomplete_details"].(map[string]interface{}); ok {
		if r, _ := d["reason"].(string); r != "" {
			return r
		}
	}
	if r, _ := resp["status"].(string); r == "incomplete" {
		// Some variants omit details; treat as length only if output was capped.
		if n, ok := resp["max_output_tokens"].(float64); ok && n > 0 {
			return "max_output_tokens"
		}
	}
	return ""
}

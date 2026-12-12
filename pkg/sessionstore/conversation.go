package sessionstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
)

// HashKey hashes parts into one hex key: sha256 over each part encoded
// as a uvarint byte length followed by the part's raw bytes. The
// length prefix makes the encoding unambiguous — no value containing
// any byte (including NUL, the separator a naive join would use) can
// make two different part lists hash from the same byte stream — and
// it is a pure, deterministic function of the parts in order: no
// time, salt, counter, map order, or process state, so the same parts
// always produce the same key in any process, across restarts.
//
// The result is intentionally NOT cached anywhere: it is one sha256
// over a handful of strings (project + first message), cheap next to
// the network call it precedes, and a cache could only ever reproduce
// this same value — machinery and a second source of truth for no
// measurable win.
func HashKey(parts ...string) string {
	h := sha256.New()
	var lenBuf [binary.MaxVarintLen64]byte
	for _, part := range parts {
		n := binary.PutUvarint(lenBuf[:], uint64(len(part)))
		h.Write(lenBuf[:n])
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ConversationKey is the one conversation-key formula both OpenCode
// providers use. It is a pure function of the conversation identity
// ONLY — no model, no time, no randomness — so the same conversation
// always derives the same key (and therefore keeps the same session)
// across turns, model switches, restarts, and processes:
//
//   - Inbound wins: a non-empty inbound session identity (the
//     downstream caller's x-opencode-session / x-session-id /
//     x-conversation-id header value, carried on
//     ChatRequest.SessionID via CaptureInboundHeaders) keys the
//     conversation directly as HashKey("inbound", id), whatever its
//     shape. Model, project, and messages are then irrelevant.
//   - Otherwise: HashKey("conv", project, firstRole, firstText). Only
//     the first message is turn-invariant (later turns append after
//     it; hashing deeper history would mint a new session per turn),
//     and the model is deliberately excluded — switching models
//     reuses the same session (direct: nothing binds its session id
//     to a model upstream; cli: the model is applied to the reused
//     service session via its model-selection call).
//
// Exact inputs and normalization (identical for every caller, pinned
// by tests):
//
//   - inboundSession: strings.TrimSpace is applied first; if the
//     trimmed value is empty the fallback branch is used, otherwise
//     the trimmed value is hashed verbatim (case-sensitive, no other
//     normalization — internal whitespace and bytes are preserved).
//   - project: used verbatim as resolved by the caller. Both
//     providers resolve it as inbound header (trimmed) > configured
//     header (trimmed) > "global", so in practice it is trimmed and
//     non-empty; this helper itself does not trim or case-fold it.
//   - firstRole / firstText: the first message's role and flattened
//     text exactly as extracted by the caller (string content, or
//     text parts joined). No trimming and no case-folding: messages
//     differing in any byte — including whitespace or case — are
//     different conversations. An empty first message (or no
//     messages at all) hashes as the empty strings, deterministically:
//     project+role+"" still keys distinctly per project/role, and
//     same-project empty-first-message requests are by definition the
//     same fallback conversation.
//
// Note the length-prefixed HashKey encoding differs from the earlier
// NUL-separated one, so fallback/inbound keys differ from those of the
// previous scheme; the store holding them is in-memory only, so the
// effect is a one-time re-mint on first use after deploy, after which
// keys are stable forever (until capacity/explicit eviction).
//
// Native-shaped inbound ids: the direct provider checks for the
// genuine CLI's native session shape BEFORE calling this helper and
// uses such an id verbatim as its upstream session id, bypassing the
// store (it is the real CLI's own canonical session). The cli
// provider cannot do that — its service assigns session ids — so for
// cli a native inbound id is just another inbound identity here.
func ConversationKey(project, inboundSession, firstRole, firstText string) string {
	if v := strings.TrimSpace(inboundSession); v != "" {
		return HashKey("inbound", v)
	}
	return HashKey("conv", project, firstRole, firstText)
}

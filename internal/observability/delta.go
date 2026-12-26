package observability

import (
	"crypto/sha256"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// maxDeltaSessions bounds how many sessions the delta tracker remembers. An
// evicted session simply stores its full history again on its next turn.
const maxDeltaSessions = 4096

type sessionDeltaState struct {
	lastSystemHash [sha256.Size]byte
	lastMsgCount   int
	lastSeen       time.Time
}

// sessionDeltaTracker remembers which sessions already have their full history
// stored, so later turns only need to store what is new.
type sessionDeltaTracker struct {
	mu         sync.Mutex
	maxEntries int
	sessions   map[string]sessionDeltaState
}

func newSessionDeltaTracker(maxEntries int) *sessionDeltaTracker {
	return &sessionDeltaTracker{
		maxEntries: maxEntries,
		sessions:   make(map[string]sessionDeltaState),
	}
}

// observe registers one turn of a session. It reports whether the session was
// already known, whether its system prompt equals the last stored one, and the
// message count seen on the previous turn.
func (t *sessionDeltaTracker) observe(sessionID, systemPrompt string, msgCount int, now time.Time) (seen, sameSystem bool, prevMsgCount int) {
	var hash [sha256.Size]byte
	if systemPrompt != "" {
		hash = sha256.Sum256([]byte(systemPrompt))
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	state, seen := t.sessions[sessionID]
	if !seen && len(t.sessions) >= t.maxEntries {
		t.evictOldestLocked()
	}
	prevMsgCount = state.lastMsgCount
	if systemPrompt != "" {
		sameSystem = seen && state.lastSystemHash == hash
		state.lastSystemHash = hash
	}
	if msgCount > 0 {
		state.lastMsgCount = msgCount
	}
	state.lastSeen = now
	t.sessions[sessionID] = state
	return seen, sameSystem, prevMsgCount
}

// forget makes the next turn of a session store its full history again.
func (t *sessionDeltaTracker) forget(sessionID string) {
	t.mu.Lock()
	delete(t.sessions, sessionID)
	t.mu.Unlock()
}

func (t *sessionDeltaTracker) evictOldestLocked() {
	var oldestID string
	var oldest time.Time
	found := false
	for id, state := range t.sessions {
		if !found || state.lastSeen.Before(oldest) {
			oldestID, oldest, found = id, state.lastSeen, true
		}
	}
	if found {
		delete(t.sessions, oldestID)
	}
}

// trim reduces a record of an already stored session to its new messages and
// drops a system prompt that has not changed.
func (t *sessionDeltaTracker) trim(rec *RequestRecord, now time.Time) {
	parsed := gjson.Parse(rec.MessagesJSON)
	var arr []gjson.Result
	if parsed.IsArray() {
		arr = parsed.Array()
	}
	seen, sameSystem, prevMsgCount := t.observe(rec.SessionID, rec.SystemPrompt, len(arr), now)
	if !seen {
		return
	}
	if sameSystem {
		rec.SystemPrompt = ""
	}
	if len(arr) == 0 {
		return
	}
	start := findTurnDeltaStart(rec.Protocol, arr)
	// Preserve any newly arrived non-assistant items (such as interleaved tool outputs
	// in OpenAI Responses) that appeared after the previous turn's history length.
	if prevMsgCount > 0 && prevMsgCount < len(arr) && prevMsgCount < start {
		for i := prevMsgCount; i < start; i++ {
			if !isAssistantItem(rec.Protocol, arr[i]) {
				start = i
				break
			}
		}
	}
	if start <= 0 {
		return
	}
	rec.MessagesJSON = marshalRawArraySlice(arr[start:])
	// These fields may be substrings of the full history. Copy them so a queued
	// record does not keep it in memory beyond what the queue byte limit counts.
	rec.SystemPrompt = strings.Clone(rec.SystemPrompt)
	rec.UserPreview = strings.Clone(rec.UserPreview)
	rec.Project = strings.Clone(rec.Project)
}

// ExtractTurnDeltaMessages returns the messages a turn added to the conversation:
// everything after the last assistant item that precedes a non-assistant item.
// Trailing assistant prefills are kept together with their preceding new user
// message, and histories without an earlier assistant item are returned unchanged.
func ExtractTurnDeltaMessages(protocol, messagesJSON string) string {
	parsed := gjson.Parse(messagesJSON)
	if !parsed.IsArray() {
		return messagesJSON
	}
	arr := parsed.Array()
	start := findTurnDeltaStart(protocol, arr)
	if start <= 0 {
		return messagesJSON
	}
	return marshalRawArraySlice(arr[start:])
}

func findTurnDeltaStart(protocol string, arr []gjson.Result) int {
	// Skip trailing assistant items (assistant prefill) so the preceding new user
	// message is not dropped.
	endNonAssistant := len(arr) - 1
	for endNonAssistant >= 0 && isAssistantItem(protocol, arr[endNonAssistant]) {
		endNonAssistant--
	}
	if endNonAssistant < 0 {
		return 0
	}
	for i := endNonAssistant - 1; i >= 0; i-- {
		if isAssistantItem(protocol, arr[i]) {
			return i + 1
		}
	}
	return 0
}

func marshalRawArraySlice(items []gjson.Result) string {
	size := 2
	for _, item := range items {
		size += len(item.Raw) + 1
	}
	var b strings.Builder
	b.Grow(size)
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(item.Raw)
	}
	b.WriteByte(']')
	return b.String()
}

func isAssistantItem(protocol string, item gjson.Result) bool {
	role := item.Get("role").String()
	switch protocol {
	case ProtocolGemini:
		return strings.EqualFold(role, "model")
	case ProtocolOpenAIResponses:
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call", "reasoning":
			return true
		}
	}
	return strings.EqualFold(role, "assistant")
}

package executor

import (
	"net/http"
	"testing"
)

// Some Codex WebSocket error events carry their HTTP status and headers only
// in nested fields; they must still parse as status errors with headers.
func TestParseCodexWebsocketErrorReadsNestedStatusAndHeaders(t *testing.T) {
	payload := []byte(`{"type":"error","body":{"status":429,"headers":{"retry-after":"30","x-codex-primary-used-percent":"100"},"error":{"type":"usage_limit_reached","message":"limit","resets_in_seconds":30}}}`)
	err, ok := parseCodexWebsocketError(payload)
	if !ok || err == nil {
		t.Fatal("nested-status error was not parsed")
	}
	type statusCoder interface{ StatusCode() int }
	if sc, okStatus := err.(statusCoder); !okStatus || sc.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v, want 429", err)
	}
	type headerer interface{ Headers() http.Header }
	h, okHeaders := err.(headerer)
	if !okHeaders || h.Headers().Get("Retry-After") != "30" || h.Headers().Get("X-Codex-Primary-Used-Percent") != "100" {
		t.Fatalf("headers not preserved: %#v", err)
	}

	outer := []byte(`{"type":"error","status":503,"headers":{"retry-after":""},"body":{"headers":{"retry-after":"99"}}}`)
	errOuter, okOuter := parseCodexWebsocketError(outer)
	if !okOuter {
		t.Fatal("outer-status error was not parsed")
	}
	if got := errOuter.(headerer).Headers().Get("Retry-After"); got != "" {
		t.Fatalf("outer blank Retry-After must shadow the nested value, got %q", got)
	}

	if _, okNone := parseCodexWebsocketError([]byte(`{"type":"error","body":{"status":200}}`)); okNone {
		t.Fatal("a nested non-error status must not make the event a status error")
	}
}

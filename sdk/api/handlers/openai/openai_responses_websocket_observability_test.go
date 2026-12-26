package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
)

type spyObsRecorder struct {
	mu       sync.Mutex
	requests []observability.RequestRecord
}

func (s *spyObsRecorder) Enabled() bool                                     { return true }
func (s *spyObsRecorder) RecordAttempt(observability.AttemptRecord)         {}
func (s *spyObsRecorder) RecordQuotaSample(observability.QuotaSampleRecord) {}
func (s *spyObsRecorder) RecordRouteEvent(observability.RouteEventRecord)   {}
func (s *spyObsRecorder) Subscribe() (<-chan observability.StreamEvent, func()) {
	return observability.NoopRecorder{}.Subscribe()
}
func (s *spyObsRecorder) Health() observability.HealthStatus {
	return observability.HealthStatus{Enabled: true}
}
func (s *spyObsRecorder) Close(context.Context) error { return nil }
func (s *spyObsRecorder) RecordRequest(r observability.RequestRecord) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()
}

func TestRecordResponsesWebsocketTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/backend-api/codex/responses", nil)
	c.Request.Header.Set("Authorization", "Bearer sk-ws-secret-123")
	c.Request.RemoteAddr = "127.0.0.1:5000"

	spy := &spyObsRecorder{}
	obsCap := observability.NewRequestCapture("turn-1")
	obsCap.SetIdentity("sess-ws", "parent-ws", "caller-hash", "127.0.0.1")
	obsCap.SetRouting("codex", "auth-codex-1", "Codex Primary", "gpt-5-codex", "gpt-5-codex-v2", "sticky")

	collector := observability.NewResponsesEventCollector(64*1024, true)
	collector.ObserveEvent([]byte(`{"type":"response.created","response":{"model":"gpt-5-codex-v2"}}`))
	collector.ObserveEvent([]byte(`{"type":"response.reasoning_summary_text.delta","delta":"Plan WS."}`))
	collector.ObserveEvent([]byte(`{"type":"response.output_text.delta","delta":"WS reply complete."}`))
	collector.ObserveEvent([]byte(`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_ws","call_id":"call_ws","type":"function_call","name":"exec_command"}}`))
	collector.ObserveEvent([]byte(`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"cmd\":\"pwd\"}"}`))
	collector.ObserveEvent([]byte(`{"type":"response.completed","response":{"model":"gpt-5-codex-v2","usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":240},"output_tokens":45,"output_tokens_details":{"reasoning_tokens":10}}}}`))

	reqJSON := []byte(`{"type":"response.create","model":"gpt-5-codex","instructions":"WS system prompt","input":[{"role":"user","content":[{"type":"input_text","text":"<environment_context><cwd>/home/dev/repos/ws-app</cwd></environment_context>"}]},{"role":"user","content":[{"type":"input_text","text":"Run pwd"}]}]}`)
	turnStart := time.Now().UTC().Add(-200 * time.Millisecond)
	firstEventAt := turnStart.Add(50 * time.Millisecond)

	recordResponsesWebsocketTurn(spy, c, reqJSON, obsCap, collector, turnStart, firstEventAt, "gpt-5-codex", "sess-ws", "auth-codex-1", "Codex Primary", "codex", nil, nil)

	if len(spy.requests) != 1 {
		t.Fatalf("got %d recorded turns, want 1", len(spy.requests))
	}
	r := spy.requests[0]
	if r.Source != observability.SourceLive || r.Protocol != observability.ProtocolOpenAIResponses || r.Stream != 1 {
		t.Fatalf("unexpected metadata: %+v", r)
	}
	if r.SessionID != "sess-ws" || r.ParentSessionID != "parent-ws" || r.AuthID != "auth-codex-1" {
		t.Fatalf("unexpected routing: %+v", r)
	}
	if r.Project != "ws-app" {
		t.Fatalf("project = %q", r.Project)
	}
	if r.SystemPrompt != "WS system prompt" || r.UserPreview != "Run pwd" || r.ResponseText != "WS reply complete." || r.ResponseThinking != "Plan WS." {
		t.Fatalf("unexpected content: %+v", r)
	}
	if !strings.Contains(r.ResponseToolCallsJSON, `"call_id":"call_ws"`) {
		t.Fatalf("missing tool call: %s", r.ResponseToolCallsJSON)
	}
	if r.InputTokens != 300 || r.CacheReadTokens != 240 || r.OutputTokens != 45 || r.ReasoningTokens != 10 {
		t.Fatalf("unexpected usage: %+v", r)
	}
	if r.TTFTMS < 40 || r.LatencyMS < 150 {
		t.Fatalf("unexpected timing ttft=%d latency=%d", r.TTFTMS, r.LatencyMS)
	}
	if r.RequestBodyJSON != "" || r.ResponseBodyJSON != "" || r.BodyTruncated != 0 {
		t.Fatal("healthy turn stored raw bodies in the default errors mode")
	}

	// The secret check needs stored bodies, so repeat the turn in "all" mode.
	all := &configuredObsRecorder{cfg: observability.DefaultConfig()}
	all.cfg.ClickHouse.CaptureBodiesMode = observability.CaptureBodiesAll
	recordResponsesWebsocketTurn(all, c, reqJSON, obsCap, collector, turnStart, firstEventAt, "gpt-5-codex", "sess-ws", "auth-codex-1", "Codex Primary", "codex", nil, nil)
	r = all.requests[0]
	if r.RequestBodyJSON != string(reqJSON) || !strings.Contains(r.ResponseBodyJSON, "response.completed") {
		t.Fatalf("all mode did not store raw bodies: %+v", r)
	}
	if strings.Contains(r.RequestBodyJSON, "sk-ws-secret-123") || strings.Contains(r.ResponseBodyJSON, "sk-ws-secret-123") {
		t.Fatal("WS auth secret leaked into captured body")
	}
}

type configuredObsRecorder struct {
	spyObsRecorder
	cfg observability.Config
}

func (r *configuredObsRecorder) RuntimeConfig() observability.Config { return r.cfg }

func TestRecordResponsesWebsocketTurnCaptureBodiesMode(t *testing.T) {
	image := strings.Repeat("QUJD", 1024)
	reqJSON := []byte(`{"model":"gpt-5-codex","input":[{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,` + image + `"}]}]}`)

	for _, tc := range []struct {
		mode   string
		status int
		stored bool
	}{
		{"", http.StatusOK, false},
		{"", http.StatusTooManyRequests, true},
		{"", http.StatusInternalServerError, true},
		{observability.CaptureBodiesAll, http.StatusOK, true},
		{observability.CaptureBodiesNone, http.StatusInternalServerError, false},
	} {
		rec := &configuredObsRecorder{cfg: observability.DefaultConfig()}
		rec.cfg.ClickHouse.CaptureBodiesMode = tc.mode
		var errMsg *interfaces.ErrorMessage
		if tc.status != http.StatusOK {
			errMsg = &interfaces.ErrorMessage{StatusCode: tc.status, Error: errors.New("upstream failed")}
		}
		collector := observability.NewResponsesEventCollector(64*1024, true)
		collector.ObserveEvent([]byte(`{"type":"response.output_text.delta","delta":"partial"}`))
		recordResponsesWebsocketTurn(rec, nil, reqJSON, observability.NewRequestCapture("turn"), collector, time.Now(), time.Time{}, "gpt-5-codex", "s", "", "", "", errMsg, nil)

		r := rec.requests[0]
		if int(r.StatusCode) != tc.status || r.UserPreview != "look" || r.ResponseText != "partial" || r.MessagesJSON == "" {
			t.Fatalf("mode %q status %d: unexpected record: %+v", tc.mode, tc.status, r)
		}
		if !tc.stored {
			if r.RequestBodyJSON != "" || r.ResponseBodyJSON != "" || r.BodyTruncated != 0 {
				t.Fatalf("mode %q status %d: raw bodies were stored", tc.mode, tc.status)
			}
			continue
		}
		if !strings.Contains(r.RequestBodyJSON, "[omitted: image/png, 3 KB base64]") || strings.Contains(r.RequestBodyJSON, image) {
			t.Fatalf("mode %q status %d: request body = %s", tc.mode, tc.status, r.RequestBodyJSON)
		}
		if !strings.Contains(r.ResponseBodyJSON, "partial") {
			t.Fatalf("mode %q status %d: response body = %s", tc.mode, tc.status, r.ResponseBodyJSON)
		}
	}
}

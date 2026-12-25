package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

type mockClickHouse struct {
	mu           sync.Mutex
	server       *httptest.Server
	ddl          []string
	inserts      map[string][]map[string]any
	queries      []capturedQuery
	dbBytes      uint64
	failInserts  bool
	failPing     bool
	sawZSTD      bool
	authInURL    bool
	authHeaders  []string
	queryHandler func(sql string, params url.Values) (int, string)
}

type capturedQuery struct {
	sql    string
	params url.Values
}

func newMockClickHouse(t *testing.T) *mockClickHouse {
	t.Helper()
	m := &mockClickHouse{
		inserts: make(map[string][]map[string]any),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			m.mu.Lock()
			fail := m.failPing
			m.mu.Unlock()
			if fail {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok.\n"))
			return
		}

		q := r.URL.Query()
		if q.Get("user") != "" || q.Get("password") != "" {
			m.mu.Lock()
			m.authInURL = true
			m.mu.Unlock()
		}
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if u := r.Header.Get("X-ClickHouse-User"); u != "" {
			m.mu.Lock()
			m.authHeaders = append(m.authHeaders, u+":"+r.Header.Get("X-ClickHouse-Key"))
			m.mu.Unlock()
		}

		sqlParam := q.Get("query")
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlParam)), "INSERT INTO ") {
			m.mu.Lock()
			fail := m.failInserts
			m.mu.Unlock()
			if fail {
				http.Error(w, "insert failed", http.StatusInternalServerError)
				return
			}
			decoded := rawBody
			if strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
				dec, errDec := zstd.NewReader(bytes.NewReader(rawBody))
				if errDec != nil {
					http.Error(w, "bad zstd: "+errDec.Error(), http.StatusBadRequest)
					return
				}
				decoded, errDec = io.ReadAll(dec)
				dec.Close()
				if errDec != nil {
					http.Error(w, "zstd read: "+errDec.Error(), http.StatusBadRequest)
					return
				}
				m.mu.Lock()
				m.sawZSTD = true
				m.mu.Unlock()
			}
			table := extractInsertTable(sqlParam)
			for _, line := range bytes.Split(bytes.TrimSpace(decoded), []byte("\n")) {
				if len(bytes.TrimSpace(line)) == 0 {
					continue
				}
				var row map[string]any
				if err := json.Unmarshal(line, &row); err != nil {
					http.Error(w, "bad json row: "+err.Error(), http.StatusBadRequest)
					return
				}
				m.mu.Lock()
				m.inserts[table] = append(m.inserts[table], row)
				m.mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
			return
		}

		sqlText := strings.TrimSpace(string(rawBody))
		upper := strings.ToUpper(sqlText)
		if strings.HasPrefix(upper, "CREATE ") || strings.HasPrefix(upper, "ALTER ") {
			m.mu.Lock()
			m.ddl = append(m.ddl, sqlText)
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}

		m.mu.Lock()
		m.queries = append(m.queries, capturedQuery{sql: sqlText, params: q})
		handler := m.queryHandler
		dbBytes := m.dbBytes
		m.mu.Unlock()

		if strings.Contains(sqlText, "system.parts") && !strings.Contains(sqlText, "GROUP BY table") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"bytes":"`+jsonUint(dbBytes)+`"}`+"\n")
			return
		}
		if handler != nil {
			code, body := handler(sqlText, q)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(m.server.Close)
	return m
}

func jsonUint(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func extractInsertTable(sqlText string) string {
	fields := strings.Fields(sqlText)
	if len(fields) < 3 {
		return ""
	}
	parts := strings.Split(fields[2], ".")
	return parts[len(parts)-1]
}

func testObsConfig(endpoint string) Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.ClickHouse.Endpoint = endpoint
	cfg.ClickHouse.Database = "cliproxy_obs"
	cfg.ClickHouse.Username = "cliproxy_obs"
	cfg.ClickHouse.Password = "super-secret-ch-pass"
	cfg.ClickHouse.BatchSize = 10
	cfg.ClickHouse.FlushIntervalMs = 5000
	cfg.ClickHouse.MaxQueueItems = 16
	return cfg
}

func TestEnsureSchemaAndZSTDBatchInsert(t *testing.T) {
	mock := newMockClickHouse(t)
	cfg := testObsConfig(mock.server.URL)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rec := NewAsyncRecorder(cfg, client, WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))

	now := time.Date(2026, 12, 25, 10, 0, 0, 123000000, time.UTC)
	reset := now.Add(2 * time.Hour)
	rec.RecordRequest(RequestRecord{
		TS:               now,
		Source:           SourceLive,
		RequestID:        "req-1",
		SessionID:        "sess-1",
		Endpoint:         "/v1/messages",
		Protocol:         ProtocolClaude,
		RequestedModel:   "claude-sonnet-4",
		ServingModel:     "claude-sonnet-4-20250514",
		Provider:         "claude",
		AuthID:           "auth-a",
		AccountLabel:     "Claude A",
		StatusCode:       200,
		SystemPrompt:     "Keep full system prompt verbatim",
		MessagesJSON:     `[{"role":"user","content":"Tell me my API password phrase: alpha-beta-gamma"}]`,
		ResponseText:     "Full unredacted answer",
		ResponseThinking: "Deep reasoning chain",
	})
	rec.RecordRequest(RequestRecord{
		TS:        now,
		Source:    SourceBackfill,
		RequestID: "req-backfill",
		SessionID: "sess-old",
	})
	rec.RecordAttempt(AttemptRecord{
		TS:           now,
		RequestID:    "req-1",
		SessionID:    "sess-1",
		AttemptIndex: 1,
		Provider:     "claude",
		AuthID:       "auth-a",
		StatusCode:   200,
	})
	rec.RecordQuotaSample(QuotaSampleRecord{
		TS:               now,
		AuthID:           "auth-a",
		Provider:         "claude",
		WindowName:       "5-hour",
		RemainingPercent: 72.5,
		ResetAt:          &reset,
	})
	rec.RecordRouteEvent(RouteEventRecord{
		TS:        now,
		SessionID: "sess-1",
		Model:     "claude-sonnet-4",
		Provider:  "claude",
		EventType: "bind",
		ToAuthID:  "auth-a",
		Reason:    "quota and recent-session load",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rec.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()

	if !mock.sawZSTD {
		t.Fatal("expected ZSTD-compressed insert payload")
	}
	if mock.authInURL {
		t.Fatal("ClickHouse credentials must not appear in URL query string")
	}
	if len(mock.authHeaders) == 0 || mock.authHeaders[0] != "cliproxy_obs:super-secret-ch-pass" {
		t.Fatalf("unexpected auth headers: %v", mock.authHeaders)
	}

	// Verify DDL statements create DB + all 4 tables with source column and ZSTD(3) codec.
	ddlJoined := strings.Join(mock.ddl, "\n")
	for _, want := range []string{
		"CREATE DATABASE IF NOT EXISTS cliproxy_obs",
		"CREATE TABLE IF NOT EXISTS cliproxy_obs.obs_requests",
		"CREATE TABLE IF NOT EXISTS cliproxy_obs.obs_attempts",
		"CREATE TABLE IF NOT EXISTS cliproxy_obs.obs_quota_samples",
		"CREATE TABLE IF NOT EXISTS cliproxy_obs.obs_route_events",
		"source LowCardinality(String) DEFAULT 'live'",
		"project LowCardinality(String) DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS project",
		"CODEC(ZSTD(3))",
	} {
		if !strings.Contains(ddlJoined, want) {
			t.Fatalf("DDL missing %q", want)
		}
	}

	if got := len(mock.inserts[TableRequests]); got != 2 {
		t.Fatalf("got %d request rows, want 2", got)
	}
	if mock.inserts[TableRequests][0]["source"] != SourceLive {
		t.Fatalf("row 0 source = %v, want live", mock.inserts[TableRequests][0]["source"])
	}
	if mock.inserts[TableRequests][1]["source"] != SourceBackfill {
		t.Fatalf("row 1 source = %v, want backfill", mock.inserts[TableRequests][1]["source"])
	}
	if mock.inserts[TableRequests][0]["response_thinking"] != "Deep reasoning chain" {
		t.Fatalf("missing response_thinking: %v", mock.inserts[TableRequests][0]["response_thinking"])
	}
	if len(mock.inserts[TableAttempts]) != 1 || mock.inserts[TableAttempts][0]["source"] != SourceLive {
		t.Fatalf("unexpected attempts: %v", mock.inserts[TableAttempts])
	}
	if len(mock.inserts[TableQuotaSamples]) != 1 || mock.inserts[TableQuotaSamples][0]["source"] != SourceLive {
		t.Fatalf("unexpected quota samples: %v", mock.inserts[TableQuotaSamples])
	}
	if len(mock.inserts[TableRouteEvents]) != 1 || mock.inserts[TableRouteEvents][0]["source"] != SourceLive {
		t.Fatalf("unexpected route events: %v", mock.inserts[TableRouteEvents])
	}

	h := rec.Health()
	if h.WrittenTotal != 5 || h.DroppedQueueFull != 0 || h.DroppedDiskLimit != 0 || h.DroppedWriteError != 0 {
		t.Fatalf("unexpected health counters: %+v", h)
	}
}

func TestExtractAllFourProtocolsAndSSE(t *testing.T) {
	t.Run("claude SSE and request", func(t *testing.T) {
		reqBody := []byte(`{"model":"claude-sonnet-4","stream":true,"system":[{"type":"text","text":"You are strict."}],"messages":[{"role":"user","content":[{"type":"text","text":"Find the secret word: mango"}]}]}`)
		req := ExtractRequest(ProtocolClaude, "/v1/messages", reqBody)
		if req.RequestedModel != "claude-sonnet-4" || !req.Stream || req.SystemPrompt != "You are strict." || !strings.Contains(req.UserPreview, "mango") {
			t.Fatalf("unexpected claude req: %+v", req)
		}

		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"model":"claude-sonnet-4-20250514","usage":{"input_tokens":10,"cache_read_input_tokens":80,"cache_creation_input_tokens":20,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 1. "}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 2."}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello "}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world!"}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"mango\"}"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","usage":{"output_tokens":42}}`,
			``,
		}, "\n")
		resp := ExtractResponse(ProtocolClaude, true, []byte(sse))
		if resp.ServingModel != "claude-sonnet-4-20250514" {
			t.Fatalf("model = %q", resp.ServingModel)
		}
		if resp.ResponseThinking != "Step 1. Step 2." {
			t.Fatalf("thinking = %q", resp.ResponseThinking)
		}
		if resp.ResponseText != "Hello world!" {
			t.Fatalf("text = %q", resp.ResponseText)
		}
		if !strings.Contains(resp.ResponseToolCallsJSON, `"name":"lookup"`) || !strings.Contains(resp.ResponseToolCallsJSON, `"q":"mango"`) {
			t.Fatalf("tool calls = %s", resp.ResponseToolCallsJSON)
		}
		// Claude input_tokens is uncached; total canonical input = 10 + 80 + 20 = 110.
		if resp.InputTokens != 110 || resp.CacheReadTokens != 80 || resp.CacheWriteTokens != 20 || resp.OutputTokens != 42 {
			t.Fatalf("unexpected claude usage: %+v", resp)
		}
	})

	t.Run("openai chat SSE", func(t *testing.T) {
		reqBody := []byte(`{"model":"gpt-5","stream":true,"messages":[{"role":"system","content":"Sys"},{"role":"user","content":"Hi chat"}]}`)
		req := ExtractRequest(ProtocolOpenAIChat, "/v1/chat/completions", reqBody)
		if req.SystemPrompt != "Sys" || req.UserPreview != "Hi chat" {
			t.Fatalf("unexpected chat req: %+v", req)
		}
		sse := strings.Join([]string{
			`data: {"model":"gpt-5-2026","choices":[{"delta":{"reasoning_content":"Think ","content":"Ans "}}]}`,
			``,
			`data: {"choices":[{"delta":{"content":"done","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run","arguments":"{\"x\":"}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
			``,
			`data: {"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens":30,"completion_tokens_details":{"reasoning_tokens":12}}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")
		resp := ExtractResponse(ProtocolOpenAIChat, true, []byte(sse))
		if resp.ServingModel != "gpt-5-2026" || resp.ResponseText != "Ans done" || resp.ResponseThinking != "Think " {
			t.Fatalf("unexpected chat resp: %+v", resp)
		}
		if !strings.Contains(resp.ResponseToolCallsJSON, `"arguments":"{\"x\":1}"`) {
			t.Fatalf("chat tool calls: %s", resp.ResponseToolCallsJSON)
		}
		if resp.InputTokens != 100 || resp.CacheReadTokens != 60 || resp.OutputTokens != 30 || resp.ReasoningTokens != 12 {
			t.Fatalf("chat usage: %+v", resp)
		}
	})

	t.Run("openai responses SSE no double append", func(t *testing.T) {
		reqBody := []byte(`{"model":"gpt-5-codex","stream":true,"instructions":"Be concise.","input":[{"role":"user","content":[{"type":"input_text","text":"Check repo"}]}]}`)
		req := ExtractRequest(ProtocolOpenAIResponses, "/backend-api/codex/responses", reqBody)
		if req.SystemPrompt != "Be concise." || req.UserPreview != "Check repo" {
			t.Fatalf("unexpected responses req: %+v", req)
		}
		sse := strings.Join([]string{
			`data: {"type":"response.created","response":{"model":"gpt-5-codex-v1"}}`,
			``,
			`data: {"type":"response.reasoning_summary_text.delta","delta":"Checking."}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"All "}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"good."}`,
			``,
			`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","call_id":"call_9","type":"function_call","name":"shell"}}`,
			``,
			`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"cmd\":\"ls\"}"}`,
			``,
			`data: {"type":"response.completed","response":{"model":"gpt-5-codex-v1","output":[{"type":"message","content":[{"type":"output_text","text":"All good."}]},{"type":"reasoning","summary":[{"text":"Checking."}]}],"usage":{"input_tokens":200,"input_tokens_details":{"cached_tokens":150},"output_tokens":50,"output_tokens_details":{"reasoning_tokens":20}}}}`,
			``,
		}, "\n")
		resp := ExtractResponse(ProtocolOpenAIResponses, true, []byte(sse))
		if resp.ResponseText != "All good." {
			t.Fatalf("expected no double append, got %q", resp.ResponseText)
		}
		if resp.ResponseThinking != "Checking." {
			t.Fatalf("thinking = %q", resp.ResponseThinking)
		}
		if !strings.Contains(resp.ResponseToolCallsJSON, `"call_id":"call_9"`) {
			t.Fatalf("tool calls = %s", resp.ResponseToolCallsJSON)
		}
		if resp.InputTokens != 200 || resp.CacheReadTokens != 150 || resp.OutputTokens != 50 || resp.ReasoningTokens != 20 {
			t.Fatalf("responses usage: %+v", resp)
		}
	})

	t.Run("gemini SSE separate reasoning", func(t *testing.T) {
		reqBody := []byte(`{"systemInstruction":{"parts":[{"text":"Gemini sys"}]},"contents":[{"role":"user","parts":[{"text":"Explain zstd"}]}]}`)
		req := ExtractRequest(ProtocolGemini, "/v1beta/models/gemini-2.5-pro:streamGenerateContent", reqBody)
		if req.RequestedModel != "gemini-2.5-pro" || !req.Stream || req.SystemPrompt != "Gemini sys" || req.UserPreview != "Explain zstd" {
			t.Fatalf("unexpected gemini req: %+v", req)
		}
		sse := strings.Join([]string{
			`data: {"modelVersion":"gemini-2.5-pro-001","candidates":[{"content":{"parts":[{"thought":true,"text":"Plan "}]}}]}`,
			``,
			`data: {"candidates":[{"content":{"parts":[{"text":"ZSTD is fast."}]}}],"usageMetadata":{"promptTokenCount":120,"cachedContentTokenCount":40,"candidatesTokenCount":25,"thoughtsTokenCount":15}}`,
			``,
		}, "\n")
		resp := ExtractResponse(ProtocolGemini, true, []byte(sse))
		if resp.ServingModel != "gemini-2.5-pro-001" || resp.ResponseThinking != "Plan " || resp.ResponseText != "ZSTD is fast." {
			t.Fatalf("unexpected gemini resp: %+v", resp)
		}
		// Gemini separates thoughtsTokenCount from candidatesTokenCount: 25 + 15 = 40.
		if resp.InputTokens != 120 || resp.CacheReadTokens != 40 || resp.OutputTokens != 40 || resp.ReasoningTokens != 15 {
			t.Fatalf("unexpected gemini usage: %+v", resp)
		}
	})
}

func TestRecorderStorageGuardrailsAndGapCounters(t *testing.T) {
	mock := newMockClickHouse(t)
	cfg := testObsConfig(mock.server.URL)
	cfg.ClickHouse.MaxDiskBytes = 1000
	cfg.ClickHouse.MinFreeDiskBytes = 500
	cfg.ClickHouse.MaxQueueItems = 2
	cfg.ClickHouse.BatchSize = 100

	var currentDBBytes uint64 = 1500
	var currentFreeBytes uint64 = 10000
	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewAsyncRecorder(cfg, client,
		WithDiskCheckInterval(0),
		WithNowFunc(func() time.Time { return now }),
		WithDiskUsageFunc(func(context.Context) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return currentDBBytes, nil
		}),
		WithFreeDiskFunc(func(string) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return currentFreeBytes, nil
		}),
	)

	// Trigger initial startup check by waiting deterministically until schemaReady is set.
	deadline := time.Now().Add(2 * time.Second)
	for !rec.Health().StoragePaused && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !rec.Health().StoragePaused {
		t.Fatal("expected storage_paused=true when db bytes exceed max-disk-bytes")
	}

	rec.RecordRequest(RequestRecord{RequestID: "dropped-disk-1"})
	rec.RecordRequest(RequestRecord{RequestID: "dropped-disk-2"})
	if got := rec.Health().DroppedDiskLimit; got != 2 {
		t.Fatalf("DroppedDiskLimit = %d, want 2", got)
	}

	// Lower disk usage below cap and verify free-disk reserve also pauses when low.
	mu.Lock()
	currentDBBytes = 100
	currentFreeBytes = 200
	mu.Unlock()
	if rec.ensureSchemaAndGuard(context.Background(), true) {
		t.Fatal("expected pause when host free disk is below reserve")
	}
	if !strings.Contains(rec.Health().StoragePauseReason, "free disk") {
		t.Fatalf("unexpected pause reason: %q", rec.Health().StoragePauseReason)
	}

	// Restore headroom and verify writes resume cleanly.
	mu.Lock()
	currentFreeBytes = 5000
	mu.Unlock()
	if !rec.ensureSchemaAndGuard(context.Background(), true) {
		t.Fatal("expected resume once headroom is restored")
	}
	rec.RecordRequest(RequestRecord{RequestID: "kept-1"})
	if err := rec.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := rec.Health().WrittenTotal; got != 1 {
		t.Fatalf("WrittenTotal = %d, want 1", got)
	}
}

func TestRecorderWriteFailureDoesNotBlock(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.failInserts = true
	cfg := testObsConfig(mock.server.URL)
	cfg.ClickHouse.BatchSize = 10

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewAsyncRecorder(cfg, client, WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))
	for i := 0; i < 3; i++ {
		rec.RecordRequest(RequestRecord{RequestID: "fail-" + jsonUint(uint64(i))})
	}
	if err := rec.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h := rec.Health()
	if h.DroppedWriteError != 3 || h.WrittenTotal != 0 {
		t.Fatalf("expected 3 write errors and 0 written, got %+v", h)
	}
}

func TestRecorderQueueOverflowCounter(t *testing.T) {
	// Block ClickHouse so the background worker cannot drain fast.
	release := make(chan struct{})
	var closeOnce sync.Once
	releaseServer := func() { closeOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		releaseServer()
		srv.Close()
	}()

	cfg := testObsConfig(srv.URL)
	cfg.ClickHouse.MaxQueueItems = 2
	cfg.ClickHouse.BatchSize = 100

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewAsyncRecorder(cfg, client)
	for i := 0; i < 20; i++ {
		rec.RecordRequest(RequestRecord{RequestID: "q-" + jsonUint(uint64(i))})
	}
	if rec.Health().DroppedQueueFull == 0 {
		t.Fatal("expected dropped_queue_full > 0 when bounded queue overflows")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	releaseServer()
	_ = rec.Close(ctx)
}

func TestQueryServiceParameterizationAndInjectionSafety(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.queryHandler = func(sql string, params url.Values) (int, string) {
		switch {
		case strings.Contains(sql, "quantile(0.95)"):
			return 200, `{"requests":"5","errors":"1","input_tokens":"1000","cache_read_tokens":"600","cache_write_tokens":"100","output_tokens":"200","reasoning_tokens":"50","avg_latency_ms":420,"p50_latency_ms":400,"p95_latency_ms":800,"avg_ttft_ms":120,"p50_ttft_ms":110,"p95_ttft_ms":250}` + "\n"
		case strings.Contains(sql, "GROUP BY model, provider"):
			return 200, `{"model":"gpt-5","provider":"codex","requests":"5","errors":"1","input_tokens":"1000","cache_read_tokens":"600","cache_write_tokens":"100","output_tokens":"200","reasoning_tokens":"50","avg_latency_ms":420,"avg_ttft_ms":120}` + "\n"
		case strings.Contains(sql, "GROUP BY auth_id, provider"):
			return 200, `{"auth_id":"acct-1","account_label":"Codex 1","provider":"codex","requests":"5","errors":"1","input_tokens":"1000","cache_read_tokens":"600","cache_write_tokens":"100","output_tokens":"200","reasoning_tokens":"50","avg_latency_ms":420,"avg_ttft_ms":120}` + "\n"
		case strings.Contains(sql, "GROUP BY bucket"):
			return 200, `{"bucket":"2026-12-25 10:00:00.000","requests":"5","errors":"1","input_tokens":"1000","cache_read_tokens":"600","cache_write_tokens":"100","output_tokens":"200","reasoning_tokens":"50","avg_latency_ms":420,"avg_ttft_ms":120}` + "\n"
		case strings.Contains(sql, "FROM cliproxy_obs.obs_requests") && strings.Contains(sql, "SELECT count()"):
			return 200, `{"total":"1"}` + "\n"
		case strings.Contains(sql, "FROM cliproxy_obs.obs_requests"):
			return 200, `{"ts":"2026-12-25 10:05:00.000","source":"live","request_id":"req-inj","session_id":"sess-1","input_tokens":"100","cache_read_tokens":"50","output_tokens":"20","status_code":200,"system_prompt":"full sys","response_text":"full ans"}` + "\n"
		default:
			return 200, ""
		}
	}

	cfg := testObsConfig(mock.server.URL)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueryService(client, nil)

	inj := `'; DROP TABLE obs_requests; --`
	minTTFT := uint32(100)
	maxCache := 0.8
	status := uint16(200)
	reqs, err := q.ListRequests(context.Background(), RequestFilter{
		SessionID:     inj,
		Model:         inj,
		AuthID:        inj,
		Provider:      inj,
		Query:         inj,
		Status:        &status,
		MinTTFTMS:     &minTTFT,
		MaxCacheRatio: &maxCache,
		Limit:         25,
		Offset:        5,
	})
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if reqs.Total != 1 || len(reqs.Requests) != 1 {
		t.Fatalf("unexpected requests: %+v", reqs)
	}

	sum, err := q.Summary(context.Background(), SummaryFilter{Bucket: "hour", Model: inj})
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.Totals.Requests != 5 || len(sum.ByModel) != 1 || len(sum.ByAccount) != 1 || len(sum.Series) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, cq := range mock.queries {
		if strings.Contains(cq.sql, "DROP TABLE") {
			t.Fatalf("SQL injection leaked into query body: %s", cq.sql)
		}
	}
	foundParam := false
	for _, cq := range mock.queries {
		if cq.params.Get("param_q") == inj && cq.params.Get("param_session_id") == inj {
			foundParam = true
		}
	}
	if !foundParam {
		t.Fatal("expected injection payload to travel strictly inside param_* query bindings")
	}
}

func TestQueryServiceClientFiltersAndRollups(t *testing.T) {
	const usage = `"input_tokens":"9007199254740993","cache_read_tokens":"600","cache_write_tokens":"100","output_tokens":"200","reasoning_tokens":"50"`
	mock := newMockClickHouse(t)
	mock.queryHandler = func(sql string, _ url.Values) (int, string) {
		switch {
		case strings.Contains(sql, "GROUP BY client_ip, caller_scope"):
			return 200, `{"client_ip":"100.64.0.1","caller_scope":"scope-a","requests":"18446744073709551615","errors":"2",` + usage + `,"avg_latency_ms":420,"avg_ttft_ms":120}` + "\n" +
				`{"client_ip":"","caller_scope":"scope-b","requests":"1","errors":"0","input_tokens":"0","cache_read_tokens":"0","cache_write_tokens":"0","output_tokens":"0","reasoning_tokens":"0","avg_latency_ms":null,"avg_ttft_ms":"-nan"}` + "\n"
		case strings.Contains(sql, "GROUP BY bucket"):
			return 200, `{"bucket":"2026-12-25 10:00:00.000","requests":"5","errors":"0",` + usage + `,"avg_latency_ms":420,"avg_ttft_ms":120,"p95_ttft_ms":290.5}` + "\n" +
				`{"bucket":"2026-12-25 11:00:00.000","requests":"1","errors":"0",` + usage + `,"avg_latency_ms":420,"avg_ttft_ms":0,"p95_ttft_ms":null}` + "\n" +
				`{"bucket":"2026-12-25 12:00:00.000","requests":"1","errors":"0",` + usage + `,"avg_latency_ms":420,"avg_ttft_ms":0,"p95_ttft_ms":"inf"}` + "\n"
		case strings.Contains(sql, "GROUP BY session_id"):
			return 200, `{"session_id":"s-1","session_caller_scope":"scope-a","request_count":"2","client_ips":["100.64.0.1","100.64.0.2"],` + usage + `}` + "\n" +
				`{"session_id":"s-2","request_count":"1"}` + "\n"
		default:
			return 200, ""
		}
	}

	client, err := NewClient(testObsConfig(mock.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueryService(client, nil)

	const clientIP = `100.64.0.1' OR 1=1 --`
	const callerScope = `scope'; DROP TABLE obs_requests; --`
	checkBindings := func(name string, wantQueries int) {
		t.Helper()
		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.queries) != wantQueries {
			t.Fatalf("%s ran %d queries, want %d", name, len(mock.queries), wantQueries)
		}
		for _, cq := range mock.queries {
			for _, want := range []string{"client_ip = {client_ip:String}", "caller_scope = {caller_scope:String}"} {
				if !strings.Contains(cq.sql, want) {
					t.Fatalf("%s query lacks %q: %s", name, want, cq.sql)
				}
			}
			if strings.Contains(cq.sql, "OR 1=1") || strings.Contains(cq.sql, "DROP TABLE") {
				t.Fatalf("%s interpolated a filter value: %s", name, cq.sql)
			}
			if cq.params.Get("param_client_ip") != clientIP || cq.params.Get("param_caller_scope") != callerScope {
				t.Fatalf("%s params = %v", name, cq.params)
			}
		}
		mock.queries = nil
	}
	ctx := context.Background()

	// Surrounding whitespace is trimmed before binding.
	sum, err := q.Summary(ctx, SummaryFilter{ClientIP: " " + clientIP + " ", CallerScope: callerScope})
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	checkBindings("Summary", 6)
	if len(sum.ByClient) != 2 {
		t.Fatalf("by_client = %+v", sum.ByClient)
	}
	first := sum.ByClient[0]
	if first.ClientIP != "100.64.0.1" || first.CallerScope != "scope-a" || first.Requests != 18446744073709551615 || first.Errors != 2 ||
		first.InputTokens != 9007199254740993 || first.CacheReadTokens != 600 || first.CacheWriteTokens != 100 ||
		first.OutputTokens != 200 || first.ReasoningTokens != 50 || first.CacheHitRatio <= 0 ||
		first.AvgLatencyMS != 420 || first.AvgTTFTMS != 120 {
		t.Fatalf("by_client[0] = %+v", first)
	}
	if second := sum.ByClient[1]; second.ClientIP != "" || second.AvgLatencyMS != 0 || second.AvgTTFTMS != 0 {
		t.Fatalf("by_client[1] = %+v", second)
	}
	if len(sum.Series) != 3 || sum.Series[0].P95TTFTMS != 290.5 || sum.Series[1].P95TTFTMS != 0 || sum.Series[2].P95TTFTMS != 0 {
		t.Fatalf("series = %+v", sum.Series)
	}

	sessions, err := q.ListSessions(ctx, SessionFilter{ClientIP: clientIP, CallerScope: callerScope})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	checkBindings("ListSessions", 2)
	if len(sessions.Sessions) != 2 || sessions.Sessions[0].CallerScope != "scope-a" || strings.Join(sessions.Sessions[0].ClientIPs, ",") != "100.64.0.1,100.64.0.2" {
		t.Fatalf("sessions = %+v", sessions.Sessions)
	}
	if ips := sessions.Sessions[1].ClientIPs; ips == nil || len(ips) != 0 {
		t.Fatalf("missing client_ips must decode to an empty slice, got %#v", ips)
	}

	if _, err = q.ListRequests(ctx, RequestFilter{ClientIP: clientIP, CallerScope: callerScope}); err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	checkBindings("ListRequests", 2)

	// Blank filters add no condition, and an empty rollup stays a JSON array.
	mock.mu.Lock()
	mock.queryHandler = nil
	mock.mu.Unlock()
	empty, err := q.Summary(ctx, SummaryFilter{ClientIP: "  ", CallerScope: ""})
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	encoded, err := json.Marshal(empty)
	if err != nil || !strings.Contains(string(encoded), `"by_client":[]`) {
		t.Fatalf("empty summary = %s (%v)", encoded, err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, cq := range mock.queries {
		if cq.params.Has("param_client_ip") || cq.params.Has("param_caller_scope") || strings.Contains(cq.sql, "{client_ip:String}") {
			t.Fatalf("blank filter was bound: %v %s", cq.params, cq.sql)
		}
	}
}

func TestExtractProject(t *testing.T) {
	claudeSystem := "# Environment\n - Primary working directory: /Users/dev/Projects/CLIProxyAPI\n - Platform: darwin"
	for _, tc := range []struct {
		name, header, system, messages, raw, want string
	}{
		{name: "claude code system prompt", system: claudeSystem, want: "CLIProxyAPI"},
		{name: "t3 worktree", system: "Primary working directory: /Users/dev/.t3/worktrees/CLIProxyAPI/upd-01", want: "CLIProxyAPI"},
		{name: "claude in-repo worktree", system: "Primary working directory: /srv/app/.claude/worktrees/agent-1", want: "app"},
		{name: "codex cwd in input", messages: `[{"role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/home/dev/repos/gateway</cwd>\n</environment_context>"}]}]`, want: "gateway"},
		{name: "antigravity active workspaces", system: "Active Workspaces:\n- /Users/dev/code/reports-dashboard -> owner/reports-dashboard", want: "reports-dashboard"},
		{name: "command working directory", system: "Command Working Directory: `/opt/work/toolbox/`.", want: "toolbox"},
		{name: "windows path", system: `Working directory: C:\Users\dev\Projects\win-app\src`, want: "win-app"},
		{name: "gemini envelope in raw body", raw: `{"request":{"systemInstruction":{"parts":[{"text":"Workspace: /srv/wrapped-app"}]}}}`, want: "wrapped-app"},
		{name: "header wins", header: "my-project", system: claudeSystem, want: "my-project"},
		{name: "header path", header: "/Users/dev/Projects/from-header/sub", system: claudeSystem, want: "from-header"},
		{name: "marker priority", system: "Workspace: /srv/low\nWorking directory: /srv/high", want: "high"},
		{name: "prose after marker", system: "Workspace: the shared team folder"},
		{name: "marker mid-sentence", system: "Print the line Working directory: /srv/nope"},
		{name: "assistant turn ignored", messages: `[{"role":"assistant","content":"Working directory: /srv/quoted"}]`},
		{name: "tool result ignored", messages: `[{"role":"user","content":[{"type":"tool_result","content":"Working directory: /srv/quoted"}]}]`},
		{name: "home directory is not a project", system: "Working directory: /Users/dev"},
		{name: "generic root", system: "Working directory: /tmp"},
		{name: "unknown"},
	} {
		if got := ExtractProject(tc.header, tc.system, tc.messages, []byte(tc.raw)); got != tc.want {
			t.Errorf("%s: project = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := NormalizeProjectName("/srv/" + strings.Repeat("é", 100)); got != strings.Repeat("é", 80) {
		t.Errorf("cap = %q", got)
	}
	if got := NormalizeProjectName("/srv/app (copy)"); got != "app (copy)" {
		t.Errorf("balanced bracket = %q", got)
	}
}

func TestNormalizeSourceAcceptsSyncSources(t *testing.T) {
	for in, want := range map[string]string{
		"live": SourceLive, "BACKFILL": SourceBackfill, " t3_import ": SourceT3Import,
		"agy_sync": SourceAgySync, "": SourceLive, "other": SourceLive,
	} {
		if got := NormalizeSource(in); got != want {
			t.Errorf("NormalizeSource(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQueryServiceProjectAndSourceFilters(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.queryHandler = func(sql string, _ url.Values) (int, string) {
		switch {
		case strings.Contains(sql, "GROUP BY project"):
			return 200, `{"project":"gateway","requests":"3","errors":"1","input_tokens":"100","cache_read_tokens":"50","output_tokens":"20","avg_latency_ms":10,"avg_ttft_ms":null}` + "\n"
		case strings.Contains(sql, "GROUP BY session_id"):
			return 200, `{"session_id":"s-1","session_project":"gateway","request_count":"2"}` + "\n"
		case strings.Contains(sql, "body_truncated") && strings.Contains(sql, "ORDER BY ts DESC"):
			return 200, `{"ts":"2026-12-25 10:00:00.000","request_id":"req-1","project":"gateway"}` + "\n"
		default:
			return 200, ""
		}
	}
	client, err := NewClient(testObsConfig(mock.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueryService(client, nil)
	ctx := context.Background()

	const project = `gateway'; DROP TABLE x; --`
	const sources = " t3_import , agy_sync,t3_import,"
	check := func(name string, wantQueries int, wantProject bool) {
		t.Helper()
		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.queries) != wantQueries {
			t.Fatalf("%s ran %d queries, want %d", name, len(mock.queries), wantQueries)
		}
		for _, cq := range mock.queries {
			if !strings.Contains(cq.sql, "source IN ({source_0:String}, {source_1:String})") ||
				cq.params.Get("param_source_0") != SourceT3Import || cq.params.Get("param_source_1") != SourceAgySync {
				t.Fatalf("%s source filter: %s %v", name, cq.sql, cq.params)
			}
			if wantProject && (!strings.Contains(cq.sql, "project = {project:String}") || cq.params.Get("param_project") != project) {
				t.Fatalf("%s project filter: %s %v", name, cq.sql, cq.params)
			}
			if strings.Contains(cq.sql, "DROP TABLE") {
				t.Fatalf("%s interpolated a value: %s", name, cq.sql)
			}
		}
		mock.queries = nil
	}

	sum, err := q.Summary(ctx, SummaryFilter{Project: project, Source: sources})
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	check("Summary", 6, true)
	if len(sum.ByProject) != 1 || sum.ByProject[0].Project != "gateway" || sum.ByProject[0].Requests != 3 || sum.ByProject[0].CacheHitRatio != 0.5 {
		t.Fatalf("by_project = %+v", sum.ByProject)
	}

	sessions, err := q.ListSessions(ctx, SessionFilter{Project: project, Source: sources})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	mock.mu.Lock()
	pageSQL := mock.queries[len(mock.queries)-1].sql
	mock.mu.Unlock()
	if !strings.Contains(pageSQL, "anyLastIf(project, project != '') AS session_project") || strings.Contains(pageSQL, "AS project,") {
		t.Fatalf("session project alias must not shadow the column: %s", pageSQL)
	}
	check("ListSessions", 2, true)
	if len(sessions.Sessions) != 1 || sessions.Sessions[0].Project != "gateway" {
		t.Fatalf("sessions = %+v", sessions.Sessions)
	}

	requests, err := q.ListRequests(ctx, RequestFilter{Project: project, Source: sources})
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	check("ListRequests", 2, true)
	if len(requests.Requests) != 1 || requests.Requests[0].Project != "gateway" {
		t.Fatalf("requests = %+v", requests.Requests)
	}

	if _, err = q.ListQuotaHistory(ctx, QuotaFilter{Source: sources}); err != nil {
		t.Fatalf("ListQuotaHistory: %v", err)
	}
	check("ListQuotaHistory", 2, false)

	// A single source keeps the equality form; separators alone add no filter.
	if _, err = q.ListRequests(ctx, RequestFilter{Source: "live"}); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	if cq := mock.queries[0]; !strings.Contains(cq.sql, "source = {source:String}") || cq.params.Get("param_source") != "live" {
		t.Fatalf("single source: %s %v", cq.sql, cq.params)
	}
	mock.queries = nil
	mock.queryHandler = nil
	mock.mu.Unlock()
	empty, err := q.Summary(ctx, SummaryFilter{Source: " , ", Project: " "})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(empty)
	if err != nil || !strings.Contains(string(encoded), `"by_project":[]`) {
		t.Fatalf("empty summary = %s (%v)", encoded, err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, cq := range mock.queries {
		if cq.params.Has("param_source") || cq.params.Has("param_project") {
			t.Fatalf("blank filter was bound: %v", cq.params)
		}
	}
}

type pausedRecorder struct{ NoopRecorder }

func (pausedRecorder) Enabled() bool        { return true }
func (pausedRecorder) Health() HealthStatus { return HealthStatus{Enabled: true, StoragePaused: true} }

func TestQueryServiceIngest(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.queryHandler = func(sql string, params url.Values) (int, string) {
		if strings.Contains(sql, "SELECT DISTINCT request_id") && strings.Contains(params.Get("param_ids"), "'stored'") {
			return 200, `{"request_id":"stored"}` + "\n"
		}
		return 200, ""
	}
	client, err := NewClient(testObsConfig(mock.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueryService(client, nil)
	ctx := context.Background()
	ts := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	row := func(id string) RequestRecord {
		return RequestRecord{TS: ts, Source: SourceT3Import, RequestID: id, Project: "gateway"}
	}

	for name, bad := range map[string]IngestRequest{
		"live source":       {Requests: []RequestRecord{row("a"), {TS: ts, Source: SourceLive}}},
		"empty source":      {Requests: []RequestRecord{{TS: ts}}},
		"missing ts":        {Requests: []RequestRecord{{Source: SourceBackfill}}},
		"control character": {Requests: []RequestRecord{row("a\nb")}},
		"live quota":        {QuotaSamples: []QuotaSampleRecord{{TS: ts, Source: SourceLive}}},
		"too many requests": {Requests: make([]RequestRecord, maxIngestRequests+1)},
		"too many samples":  {QuotaSamples: make([]QuotaSampleRecord, maxIngestQuotaSamples+1)},
	} {
		if _, errIngest := q.Ingest(ctx, bad); !errors.Is(errIngest, ErrInvalidIngest) {
			t.Errorf("%s: err = %v, want ErrInvalidIngest", name, errIngest)
		}
	}
	mock.mu.Lock()
	if len(mock.queries) != 0 || len(mock.inserts) != 0 {
		t.Fatalf("an invalid batch reached ClickHouse: %v %v", mock.queries, mock.inserts)
	}
	mock.mu.Unlock()

	resp, err := q.Ingest(ctx, IngestRequest{
		Requests:     []RequestRecord{row("stored"), row("new"), row("new"), row(""), row("")},
		QuotaSamples: []QuotaSampleRecord{{TS: ts, Source: SourceAgySync, AuthID: "agy-cli", RemainingPercent: 40}},
	})
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if resp != (IngestResponse{InsertedRequests: 3, SkippedRequests: 2, InsertedQuotaSamples: 1}) {
		t.Fatalf("resp = %+v", resp)
	}
	mock.mu.Lock()
	rows := mock.inserts[TableRequests]
	if len(rows) != 3 || rows[0]["request_id"] != "new" || rows[0]["source"] != SourceT3Import || rows[0]["project"] != "gateway" || rows[0]["ts"] != "2026-11-01 08:00:00.000" {
		t.Fatalf("rows = %v", rows)
	}
	if samples := mock.inserts[TableQuotaSamples]; len(samples) != 1 || samples[0]["source"] != SourceAgySync {
		t.Fatalf("samples = %v", mock.inserts[TableQuotaSamples])
	}
	mock.queries = nil
	mock.mu.Unlock()

	// Large batches are looked up in bounded chunks with escaped literals.
	many := make([]RequestRecord, ingestDedupeChunkIDs+1)
	for i := range many {
		many[i] = row(fmt.Sprintf(`q'\%d`, i))
	}
	if _, err = q.Ingest(ctx, IngestRequest{Requests: many}); err != nil {
		t.Fatalf("Ingest many: %v", err)
	}
	mock.mu.Lock()
	if len(mock.queries) != 2 || !strings.HasPrefix(mock.queries[0].params.Get("param_ids"), `['q\'\\0',`) {
		t.Fatalf("chunked lookups = %d %.40s", len(mock.queries), mock.queries[0].params.Get("param_ids"))
	}
	mock.mu.Unlock()

	paused := NewQueryService(client, pausedRecorder{})
	if _, err = paused.Ingest(ctx, IngestRequest{Requests: []RequestRecord{row("x")}}); !errors.Is(err, ErrStoragePaused) {
		t.Fatalf("paused ingest err = %v", err)
	}
}

func TestQueryServiceFirstLiveTimestamp(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.queryHandler = func(_ string, params url.Values) (int, string) {
		if params.Get("param_provider") == "none" {
			return 200, `{"first_live_ts":null}` + "\n"
		}
		return 200, `{"first_live_ts":"2026-11-03 09:30:00.250"}` + "\n"
	}
	client, err := NewClient(testObsConfig(mock.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	q := NewQueryService(client, nil)
	first, err := q.FirstLiveTimestamp(context.Background(), "")
	if err != nil || first == nil || !first.Equal(time.Date(2026, 11, 3, 9, 30, 0, 250000000, time.UTC)) {
		t.Fatalf("first = %v err = %v", first, err)
	}
	if none, errNone := q.FirstLiveTimestamp(context.Background(), "none"); errNone != nil || none != nil {
		t.Fatalf("none = %v err = %v", none, errNone)
	}
}

func TestSensitiveHelpers(t *testing.T) {
	for _, h := range []string{"Authorization", "x-api-key", "Cookie", "Set-Cookie", "X-Management-Key", "X-Portal-Session"} {
		if !IsSensitiveHeader(h) {
			t.Fatalf("expected %s to be marked sensitive", h)
		}
	}
	if IsSensitiveHeader("Content-Type") {
		t.Fatal("Content-Type should not be marked sensitive")
	}
	sanitized := SanitizeQuery("alt=sse&key=AIzaSecret123&api_key=sk-xyz")
	if strings.Contains(sanitized, "AIzaSecret123") || strings.Contains(sanitized, "sk-xyz") {
		t.Fatalf("query secret leaked: %s", sanitized)
	}
}

package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

var claudeDateReminderPattern = regexp.MustCompile(`Today's date is (\d{4}-\d{2}-\d{2})`)

// extractClaudeCloakDate pulls the calendar date out of the currentDate
// reminder injected into the first user message of a cloaked payload.
func extractClaudeCloakDate(t *testing.T, payload []byte) string {
	t.Helper()
	content := gjson.GetBytes(payload, "messages.0.content")
	if content.IsArray() {
		for _, block := range content.Array() {
			if match := claudeDateReminderPattern.FindStringSubmatch(block.Get("text").String()); match != nil {
				return match[1]
			}
		}
	} else if match := claudeDateReminderPattern.FindStringSubmatch(content.String()); match != nil {
		return match[1]
	}
	t.Fatalf("no currentDate reminder found in first user message: %s", payload)
	return ""
}

// TestClaudeCloakedDateReminderPinnedToSessionAcrossMidnight verifies that the
// cloaked currentDate reminder stays identical for one session even when the
// local calendar date flips between two requests. Rewriting the date on every
// request would invalidate the prompt-cache prefix in front of the entire
// conversation, including in-flight turns.
func TestClaudeCloakedDateReminderPinnedToSessionAcrossMidnight(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-cred",
		Attributes: map[string]string{"timezone": "Asia/Shanghai"},
	}
	headers := http.Header{}
	ctx := helps.WithClaudeSessionID(context.Background(), "sess-midnight")

	payload1 := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"turn one"}]}`)
	prevReq1, promptID1, cCtx1, ok1 := resolveClaudeContinuityTags(ctx, nil, auth, headers, payload1, true, "", "")
	if !ok1 {
		t.Fatal("continuity context not resolved for session request 1")
	}
	if cCtx1.PinnedDate == "" {
		t.Fatal("first request must establish a pinned session date")
	}
	out1 := checkSystemInstructionsWithSigningModeAt(payload1, false, false, "2.1.280", "cli", "", cCtx1.PinnedDate, false, prevReq1, promptID1, false)
	date1 := extractClaudeCloakDate(t, out1)
	if date1 != cCtx1.PinnedDate {
		t.Fatalf("first request date = %q, want pinned anchor %q", date1, cCtx1.PinnedDate)
	}

	// Second request after local midnight: the per-request candidate would be
	// the flipped date, but the session pin must win. Compute the next calendar day
	// dynamically from the pinned anchor date rather than hardcoding.
	parsedAnchor, errParse := time.Parse("2006-01-02", cCtx1.PinnedDate)
	if errParse != nil {
		t.Fatalf("parse anchor date: %v", errParse)
	}
	nextDay := parsedAnchor.AddDate(0, 0, 1).Format("2006-01-02")
	if nextDay == cCtx1.PinnedDate {
		t.Fatalf("test setup: anchor %q must differ from the simulated next day", cCtx1.PinnedDate)
	}
	resolved := helps.PinClaudeSessionDate(cCtx1.Key, "sess-midnight", nextDay, 0)
	if resolved != cCtx1.PinnedDate {
		t.Fatalf("second request resolved date = %q, want session-pinned %q (local midnight flip busts the cached prefix)", resolved, cCtx1.PinnedDate)
	}

	payload2 := []byte(`{"model":"claude-opus-5","messages":[` +
		`{"role":"user","content":"turn one"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":"turn two"}]}`)
	prevReq2, promptID2, cCtx2, ok2 := resolveClaudeContinuityTags(ctx, nil, auth, headers, payload2, true, "", "")
	if !ok2 {
		t.Fatal("continuity context not resolved for session request 2")
	}
	if cCtx2.PinnedDate != cCtx1.PinnedDate {
		t.Fatalf("second request continuity pin = %q, want anchor %q", cCtx2.PinnedDate, cCtx1.PinnedDate)
	}
	out2 := checkSystemInstructionsWithSigningModeAt(payload2, false, false, "2.1.280", "cli", "", cCtx2.PinnedDate, false, prevReq2, promptID2, false)
	date2 := extractClaudeCloakDate(t, out2)
	if date2 != date1 {
		t.Fatalf("date reminder changed within one session: %q -> %q (busts prompt cache prefix)", date1, date2)
	}
}

// roundTripperFunc mirrors the helper used by the cache repro tests.
type datePinRoundTripperFunc func(req *http.Request) (*http.Response, error)

func (f datePinRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestClaudeCloakedDateReminderSessionByteStability locks the executor-level
// behaviour: two requests of the same pinned session produce an identical
// messages[0] (which carries the currentDate reminder) even across simulated
// local midnight, and a fresh session re-anchors to the new date.
func TestClaudeCloakedDateReminderSessionByteStability(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	call := 0
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := make([]byte, 0)
		if req.Body != nil {
			buf, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			body = buf
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	cfg := &config.Config{}
	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-exec-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-date-pin", "cloak_mode": "always", "timezone": "Asia/Shanghai"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	exec := NewClaudeExecutor(cfg)

	payload := `{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": "You are an expert software engineer.", "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"date-pin-session-1"}},
	}

	// Request 1: before midnight
	mockTime = time.Date(2026, 8, 1, 23, 59, 0, 0, time.UTC)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload)}
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Request 2: after midnight in the same session
	mockTime = time.Date(2026, 8, 2, 0, 1, 0, 0, time.UTC)
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}

	// Request 2b: after midnight in the same session via ExecuteStream
	if _, err := exec.ExecuteStream(ctx, auth, req, options); err != nil {
		t.Fatalf("request 2b (stream) failed: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}

	msg0First := gjson.GetBytes(capturedBodies[0], "messages.0").Raw
	msg0Second := gjson.GetBytes(capturedBodies[1], "messages.0").Raw
	msg0SecondStream := gjson.GetBytes(capturedBodies[2], "messages.0").Raw
	if msg0First != msg0Second {
		t.Fatalf("messages[0] changed between requests of one session:\nfirst:  %s\nsecond: %s", msg0First, msg0Second)
	}
	if msg0First != msg0SecondStream {
		t.Fatalf("messages[0] changed between requests of one session in stream:\nfirst:  %s\nstream: %s", msg0First, msg0SecondStream)
	}

	if got := extractClaudeCloakDate(t, capturedBodies[0]); got != "2026-08-01" {
		t.Fatalf("first session date = %q, want anchored 2026-08-01", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[1]); got != "2026-08-01" {
		t.Fatalf("second session date across midnight = %q, want pinned 2026-08-01", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[2]); got != "2026-08-01" {
		t.Fatalf("stream session date across midnight = %q, want pinned 2026-08-01", got)
	}

	// Request 3: a fresh session re-anchors to the new date
	options.Headers = http.Header{"X-Session-ID": []string{"date-pin-session-2"}}
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("fresh session request failed: %v", err)
	}
	if len(capturedBodies) != 4 {
		t.Fatalf("expected 4 captured bodies, got %d", len(capturedBodies))
	}
	if got := extractClaudeCloakDate(t, capturedBodies[3]); got != "2026-08-02" {
		t.Fatalf("fresh session date = %q, want current date 2026-08-02", got)
	}
}

// Explicit max_tokens overrides must not rerun the built-in probe date policy.
func TestClaudeCloakedDateReminderProbeOverrideDoesNotReinitializeSessionDate(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	call := 0
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := make([]byte, 0)
		if req.Body != nil {
			buf, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			body = buf
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	// Override max_tokens without reclassifying the original probe.
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-opus-5", Protocol: "claude"}},
					Params: map[string]any{"max_tokens": 100},
				},
			},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-exec-oauth-declass",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-date-pin", "cloak_mode": "always", "timezone": "Asia/Shanghai"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	exec := NewClaudeExecutor(cfg)

	// Normal request establishing the session on day 1
	mockTime = time.Date(2026, 8, 1, 23, 59, 0, 0, time.UTC)
	normalPayload := `{
		"model": "claude-opus-5",
		"messages": [{"role": "user", "content": "normal request"}],
		"max_tokens": 100
	}`
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"declass-session-1"}},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(normalPayload)}
	if _, err := exec.Execute(ctx, auth, req1, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Request 2: Across midnight, request initially has max_tokens: 1 and content: "probe",
	// and PayloadOverride changes only the final max_tokens field.
	mockTime = time.Date(2026, 8, 2, 0, 1, 0, 0, time.UTC)
	probePayload := `{
		"model": "claude-opus-5",
		"messages": [{"role": "user", "content": "probe"}],
		"max_tokens": 1
	}`
	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(probePayload)}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("request 2 (Execute) failed: %v", err)
	}

	// Request 3: Same thing for ExecuteStream
	req3 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(probePayload)}
	if _, err := exec.ExecuteStream(ctx, auth, req3, options); err != nil {
		t.Fatalf("request 3 (ExecuteStream) failed: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}

	// Payload does not reclassify probes or replay the prior session date.
	if got := extractClaudeCloakDate(t, capturedBodies[1]); got != "2026-08-02" {
		t.Fatalf("configured Execute request date = %q, want original probe date 2026-08-02", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[2]); got != "2026-08-02" {
		t.Fatalf("configured ExecuteStream request date = %q, want original probe date 2026-08-02", got)
	}
}

// TestClaudeCloakedNonNativeEntrypointDatePinStableAfterFirstAssistantText
// reproduces #9312 (and #6963): an unconfirmed Claude Code caller (for example
// CLAUDE_CODE_ENTRYPOINT=t3-code or a made-up label) sends X-Claude-Code-Session-Id
// alongside a fixed opening preamble. Previously, stripping the header fell back
// to extractMessageHashIDs, which switched from a shared shortHash (pinned to an
// earlier day) to fullHash right after the first assistant reply containing
// visible text, rewriting messages[0]'s currentDate and busting the prompt cache.
func TestClaudeCloakedNonNativeEntrypointDatePinStableAfterFirstAssistantText(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	var capturedSessions []string
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		capturedBodies = append(capturedBodies, body)
		capturedSessions = append(capturedSessions, req.Header.Get("X-Claude-Code-Session-Id"))
		if gjson.GetBytes(body, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_9312_stream\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		}
		response := `{"id":"msg_9312_nonstream","type":"message","role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	cfg := &config.Config{}
	authA := &cliproxyauth.Auth{
		ID:         "test-9312-oauth-a",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-9312-a", "timezone": "UTC"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555551",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000e1",
			},
		},
	}
	authB := &cliproxyauth.Auth{
		ID:         "test-9312-oauth-b",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-9312-b", "timezone": "UTC"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555552",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000e2",
			},
		},
	}

	const fixedContextReminder = "<system-reminder>\nAs you answer the user's questions, you can use the following context:\n# claudeMd\nShared project instructions across conversations.\n</system-reminder>"
	const fixedMidSystem = "Claude Code mid-conversation system instructions shared across runs."
	buildPayload := func(entrypoint, cch, sessionUUID, marker string, stream bool, extraTurns string) []byte {
		userID := fmt.Sprintf(`{\"device_id\":\"%s\",\"account_uuid\":\"11111111-2222-4333-8444-555555555551\",\"session_id\":\"%s\"}`, strings.Repeat("d", 64), sessionUUID)
		messages := fmt.Sprintf(
			`[{"role":"user","content":[{"type":"text","text":%q},{"type":"text","text":"Session marker %s. Read step01.txt."}]},{"role":"system","content":[{"type":"text","text":%q}]}%s]`,
			fixedContextReminder,
			marker,
			fixedMidSystem,
			extraTurns,
		)
		return []byte(fmt.Sprintf(
			`{"model":"claude-opus-5-6","max_tokens":128,"stream":%t,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.abc; cc_entrypoint=%s; cch=%s;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.","cache_control":{"type":"ephemeral"}},{"type":"text","text":"Main Claude Code system instructions.","cache_control":{"type":"ephemeral"}}],"messages":%s,"metadata":{"user_id":"%s"}}`,
			stream,
			entrypoint,
			cch,
			messages,
			userID,
		))
	}
	buildHeaders := func(entrypoint, sessionUUID string) http.Header {
		return http.Header{
			"User-Agent":               {"claude-cli/2.1.354 (external, " + entrypoint + ")"},
			"Anthropic-Beta":           {"claude-code-20250219,interleaved-thinking-2025-05-14"},
			"X-App":                    {"cli"},
			"X-Claude-Code-Session-Id": {sessionUUID},
		}
	}

	exec := NewClaudeExecutor(cfg)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	runStream := func(auth *cliproxyauth.Auth, payload []byte, opts cliproxyexecutor.Options) {
		t.Helper()
		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}
	}

	// Day 1: seed a date pin from an earlier t3-code conversation.
	const day1Session = "aaaaaaaa-1111-4111-8111-111111111111"
	mockTime = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	day1Opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      buildHeaders("t3-code", day1Session),
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-scope-a"},
	}
	runStream(authA, buildPayload("t3-code", "11111", day1Session, "old-day1", true, ""), day1Opts)
	if got := extractClaudeCloakDate(t, capturedBodies[0]); got != "2026-12-24" {
		t.Fatalf("day 1 t3-code date = %q, want 2026-12-24", got)
	}

	// Day 2: new t3-code conversation with a fresh X-Claude-Code-Session-Id.
	// Turn 1 (no assistant), Turn 2 (tool-only assistant), Turn 3 (first assistant
	// reply with visible text + tool_use). Every turn must keep 2026-12-25 and
	// identical messages[0] bytes without reverting to Day 1's shared shortHash pin.
	const day2Session = "bbbbbbbb-2222-4222-8222-222222222222"
	mockTime = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	day2Opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      buildHeaders("t3-code", day2Session),
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-scope-a"},
	}
	toolOnlyHistory := `,{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"step01.txt"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"step02.txt"}]}`
	firstTextHistory := toolOnlyHistory + `,{"role":"assistant","content":[{"type":"text","text":"Reading step02.txt now."},{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"step02.txt"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"step03.txt"}]}`

	runStream(authA, buildPayload("t3-code", "22221", day2Session, "day2-run", true, ""), day2Opts)
	runStream(authA, buildPayload("t3-code", "22222", day2Session, "day2-run", true, toolOnlyHistory), day2Opts)
	runStream(authA, buildPayload("t3-code", "22223", day2Session, "day2-run", true, firstTextHistory), day2Opts)

	for i, idx := range []int{1, 2, 3} {
		if got := extractClaudeCloakDate(t, capturedBodies[idx]); got != "2026-12-25" {
			t.Fatalf("day 2 t3-code turn %d date = %q, want 2026-12-25", i+1, got)
		}
	}
	msg0Turn1 := gjson.GetBytes(capturedBodies[1], "messages.0").Raw
	msg0Turn2 := gjson.GetBytes(capturedBodies[2], "messages.0").Raw
	msg0Turn3 := gjson.GetBytes(capturedBodies[3], "messages.0").Raw
	if msg0Turn1 != msg0Turn2 || msg0Turn1 != msg0Turn3 {
		t.Fatalf("messages[0] changed across turns of one cloaked t3-code session:\nturn1=%s\nturn2=%s\nturn3=%s", msg0Turn1, msg0Turn2, msg0Turn3)
	}
	// Outbound X-Claude-Code-Session-Id for unconfirmed callers must not pass through raw caller UUID.
	if capturedSessions[1] == day2Session || capturedSessions[3] == day2Session {
		t.Fatalf("unconfirmed caller leaked raw X-Claude-Code-Session-Id upstream: %q", capturedSessions[1])
	}

	// Day 2 with an arbitrary made-up non-native entrypoint (t3-code-untrusted) must
	// likewise keep 2026-12-25 across the first assistant text reply.
	const untrustedSession = "cccccccc-3333-4333-8333-333333333333"
	untrustedOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      buildHeaders("t3-code-untrusted", untrustedSession),
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-scope-a"},
	}
	runStream(authA, buildPayload("t3-code-untrusted", "33331", untrustedSession, "untrusted-run", true, ""), untrustedOpts)
	runStream(authA, buildPayload("t3-code-untrusted", "33332", untrustedSession, "untrusted-run", true, firstTextHistory), untrustedOpts)
	if got := extractClaudeCloakDate(t, capturedBodies[4]); got != "2026-12-25" {
		t.Fatalf("t3-code-untrusted turn 1 date = %q, want 2026-12-25", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[5]); got != "2026-12-25" {
		t.Fatalf("t3-code-untrusted after-text date = %q, want 2026-12-25", got)
	}

	// Day 3 (after midnight) + credential switch (authA -> authB) + new per-request cch:
	// day2Session must keep its pinned 2026-12-25 date on non-streaming Execute too.
	mockTime = time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	if _, errExec := exec.Execute(ctx, authB, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: buildPayload("t3-code", "99999", day2Session, "day2-run", false, firstTextHistory),
	}, day2Opts); errExec != nil {
		t.Fatalf("Execute(authB after midnight) error = %v", errExec)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[6]); got != "2026-12-25" {
		t.Fatalf("day 2 session after midnight + credential switch date = %q, want pinned 2026-12-25", got)
	}

	// Caller isolation: a different authenticated downstream caller reusing the exact
	// same X-Claude-Code-Session-Id UUID on Day 3 must NOT inherit caller A's 2026-12-24 pin.
	otherCallerOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      buildHeaders("t3-code", day1Session),
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-scope-b"},
	}
	if _, errExec := exec.Execute(ctx, authB, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: buildPayload("t3-code", "88888", day1Session, "other-caller", false, ""),
	}, otherCallerOpts); errExec != nil {
		t.Fatalf("Execute(other caller) error = %v", errExec)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[7]); got != "2026-12-26" {
		t.Fatalf("different caller reusing same session UUID got date = %q, want isolated 2026-12-26", got)
	}
}

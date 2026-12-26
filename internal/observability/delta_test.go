package observability

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractTurnDeltaMessages(t *testing.T) {
	for _, tc := range []struct{ name, protocol, in, want string }{
		{"claude user turn", ProtocolClaude,
			`[{"role":"user","content":"one"},{"role":"assistant","content":"two"}, {"role":"user", "content":"three \u00e9"}]`,
			`[{"role":"user", "content":"three \u00e9"}]`},
		{"claude tool result", ProtocolClaude,
			`[{"role":"user","content":"run"},{"role":"assistant","content":[{"type":"tool_use","id":"t1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]`,
			`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]`},
		{"openai chat parallel tools", ProtocolOpenAIChat,
			`[{"role":"system","content":"s"},{"role":"user","content":"u"},{"role":"assistant","tool_calls":[]},{"role":"tool","content":"a"},{"role":"tool","content":"b"}]`,
			`[{"role":"tool","content":"a"},{"role":"tool","content":"b"}]`},
		{"responses function call", ProtocolOpenAIResponses,
			`[{"role":"user","content":"u"},{"type":"reasoning","summary":[]},{"type":"function_call","call_id":"c1"},{"type":"function_call_output","call_id":"c1","output":"ok"}]`,
			`[{"type":"function_call_output","call_id":"c1","output":"ok"}]`},
		{"responses custom tool call", ProtocolOpenAIResponses,
			`[{"role":"user","content":"u"},{"type":"custom_tool_call","call_id":"c1"},{"type":"custom_tool_call_output","call_id":"c1","output":"ok"}]`,
			`[{"type":"custom_tool_call_output","call_id":"c1","output":"ok"}]`},
		{"responses assistant message", ProtocolOpenAIResponses,
			`[{"role":"user","content":"u"},{"type":"message","role":"assistant","content":"a"},{"role":"user","content":"v"}]`,
			`[{"role":"user","content":"v"}]`},
		{"gemini", ProtocolGemini,
			`[{"role":"user","parts":[{"text":"u"}]},{"role":"model","parts":[{"text":"m"}]},{"role":"user","parts":[{"text":"v"}]}]`,
			`[{"role":"user","parts":[{"text":"v"}]}]`},
		{"trailing assistant prefill single turn keeps user and prefill", ProtocolClaude,
			`[{"role":"user","content":"u"},{"role":"assistant","content":"prefill"}]`,
			`[{"role":"user","content":"u"},{"role":"assistant","content":"prefill"}]`},
		{"trailing assistant prefill multi turn keeps new user and prefill", ProtocolClaude,
			`[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"},{"role":"assistant","content":"prefill"}]`,
			`[{"role":"user","content":"u2"},{"role":"assistant","content":"prefill"}]`},
		{"no assistant", ProtocolClaude, `[ {"role":"user","content":"u"} ]`, `[ {"role":"user","content":"u"} ]`},
		{"only assistant", ProtocolClaude, `[ {"role":"assistant","content":"a"} ]`, `[ {"role":"assistant","content":"a"} ]`},
		{"empty array", ProtocolClaude, `[]`, `[]`},
		{"empty string", ProtocolClaude, ``, ``},
		{"not an array", ProtocolGemini, `{"role":"model"}`, `{"role":"model"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractTurnDeltaMessages(tc.protocol, tc.in); got != tc.want {
				t.Fatalf("got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestSessionDeltaTrackerSystemPromptAndIsolation(t *testing.T) {
	tracker := newSessionDeltaTracker(8)
	now := time.Unix(1_800_000_000, 0)
	const full = `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]`
	const delta = `[{"role":"user","content":"c"}]`

	for i, step := range []struct{ session, system, wantSystem, wantMessages string }{
		{"s1", "sys A", "sys A", full},
		{"s1", "sys A", "", delta},
		{"s2", "sys A", "sys A", full}, // another session stores everything itself
		{"s1", "sys B", "sys B", delta},
		{"s1", "", "", delta}, // a turn without a prompt does not reset the hash
		{"s1", "sys B", "", delta},
		{"s2", "sys A", "", delta},
	} {
		rec := RequestRecord{Protocol: ProtocolClaude, SessionID: step.session, SystemPrompt: step.system, MessagesJSON: full, UserPreview: "c", Project: "p"}
		tracker.trim(&rec, now.Add(time.Duration(i)*time.Second))
		if rec.SystemPrompt != step.wantSystem || rec.MessagesJSON != step.wantMessages {
			t.Fatalf("step %d: system %q messages %s", i, rec.SystemPrompt, rec.MessagesJSON)
		}
		if rec.UserPreview != "c" || rec.Project != "p" {
			t.Fatalf("step %d: preview %q project %q", i, rec.UserPreview, rec.Project)
		}
	}
}

func TestSessionDeltaTrackerBoundedEviction(t *testing.T) {
	tracker := newSessionDeltaTracker(2)
	now := time.Unix(1_800_000_000, 0)
	tracker.observe("old", "", 1, now)
	tracker.observe("kept", "", 1, now.Add(time.Second))
	tracker.observe("old", "", 1, now.Add(2*time.Second)) // refreshed, so "kept" is now oldest
	tracker.observe("new", "", 1, now.Add(3*time.Second))
	if len(tracker.sessions) != 2 {
		t.Fatalf("tracked sessions = %d, want 2", len(tracker.sessions))
	}
	if _, ok := tracker.sessions["kept"]; ok {
		t.Fatal("least recently seen session was not evicted")
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tracker.observe(fmt.Sprintf("c%d", i), "sys", 1, now)
			tracker.forget("new")
		}()
	}
	wg.Wait()
	if len(tracker.sessions) > 2 {
		t.Fatalf("tracked sessions = %d, want at most 2", len(tracker.sessions))
	}
}

func TestSessionDeltaTrackerInterleavedParallelToolCalls(t *testing.T) {
	tracker := newSessionDeltaTracker(8)
	now := time.Unix(1_800_000_000, 0)

	turn1 := RequestRecord{
		Protocol:     ProtocolOpenAIResponses,
		SessionID:    "ws-1",
		SystemPrompt: "sys",
		MessagesJSON: `[{"role":"user","content":"do two things"}]`,
	}
	tracker.trim(&turn1, now)
	if turn1.MessagesJSON != `[{"role":"user","content":"do two things"}]` {
		t.Fatalf("turn1 messages = %s", turn1.MessagesJSON)
	}

	turn2 := RequestRecord{
		Protocol:     ProtocolOpenAIResponses,
		SessionID:    "ws-1",
		SystemPrompt: "sys",
		MessagesJSON: `[{"role":"user","content":"do two things"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"out-a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","call_id":"b","output":"out-b"}]`,
	}
	tracker.trim(&turn2, now.Add(time.Second))
	wantTurn2 := `[{"type":"function_call_output","call_id":"a","output":"out-a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","call_id":"b","output":"out-b"}]`
	if turn2.SystemPrompt != "" || turn2.MessagesJSON != wantTurn2 {
		t.Fatalf("turn2 system=%q messages=%s\nwant %s", turn2.SystemPrompt, turn2.MessagesJSON, wantTurn2)
	}

	turn3 := RequestRecord{
		Protocol:     ProtocolOpenAIResponses,
		SessionID:    "ws-1",
		SystemPrompt: "sys",
		MessagesJSON: `[{"role":"user","content":"do two things"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"out-a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","call_id":"b","output":"out-b"},{"type":"message","role":"assistant","content":"done"},{"role":"user","content":"thanks"}]`,
	}
	tracker.trim(&turn3, now.Add(2*time.Second))
	wantTurn3 := `[{"role":"user","content":"thanks"}]`
	if turn3.MessagesJSON != wantTurn3 {
		t.Fatalf("turn3 messages=%s\nwant %s", turn3.MessagesJSON, wantTurn3)
	}
}

func newDeltaTestRecorder(t *testing.T, mock *mockClickHouse, mutate func(*Config)) *AsyncRecorder {
	t.Helper()
	cfg := testObsConfig(mock.server.URL)
	if mutate != nil {
		mutate(&cfg)
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return NewAsyncRecorder(cfg, client, WithFreeDiskFunc(func(string) (uint64, error) { return 100 << 30, nil }))
}

func TestRecorderStoresDeltasForLiveSessionsOnly(t *testing.T) {
	image := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("QUJD", 1024) + `"}}`
	stripped := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"[omitted: image/png, 3 KB base64]"}}`
	history := func(img string) string {
		return `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":[` + img + `]}]`
	}
	delta := `[{"role":"user","content":[` + stripped + `]}]`

	run := func(t *testing.T, mutate func(*Config), source, session string) []map[string]any {
		mock := newMockClickHouse(t)
		rec := newDeltaTestRecorder(t, mock, mutate)
		for range 2 {
			rec.RecordRequest(RequestRecord{Source: source, SessionID: session, Protocol: ProtocolClaude, SystemPrompt: "sys", MessagesJSON: history(image)})
		}
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		mock.mu.Lock()
		defer mock.mu.Unlock()
		if len(mock.inserts[TableRequests]) != 2 {
			t.Fatalf("rows = %d, want 2", len(mock.inserts[TableRequests]))
		}
		return mock.inserts[TableRequests]
	}
	check := func(t *testing.T, row map[string]any, system, messages string) {
		t.Helper()
		if row["system_prompt"] != system || row["messages_json"] != messages {
			t.Fatalf("system %v\nmessages %v\nwant %s", row["system_prompt"], row["messages_json"], messages)
		}
	}

	rows := run(t, nil, SourceLive, "s")
	check(t, rows[0], "sys", history(stripped))
	check(t, rows[1], "", delta)

	for _, source := range []string{SourceT3Import, SourceBackfill} {
		check(t, run(t, nil, source, "s")[1], "sys", history(stripped))
	}
	check(t, run(t, nil, SourceLive, "")[1], "sys", history(stripped))
	check(t, run(t, func(c *Config) { c.ClickHouse.DeltaMessages = false }, SourceLive, "s")[1], "sys", history(stripped))
	check(t, run(t, func(c *Config) { c.ClickHouse.StripBase64Media = false }, SourceLive, "s")[0], "sys", history(image))
}

func TestRecorderStoresFullHistoryAgainAfterLostRow(t *testing.T) {
	const history = `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]`
	turn := RequestRecord{SessionID: "s", Protocol: ProtocolClaude, SystemPrompt: "sys", MessagesJSON: history}
	known := func(rec *AsyncRecorder) bool {
		rec.deltas.mu.Lock()
		defer rec.deltas.mu.Unlock()
		_, ok := rec.deltas.sessions["s"]
		return ok
	}

	t.Run("queue limit", func(t *testing.T) {
		rec := newDeltaTestRecorder(t, newMockClickHouse(t), func(c *Config) { c.ClickHouse.MaxQueueBytes = 1 })
		defer func() { _ = rec.Close(context.Background()) }()
		rec.RecordRequest(turn)
		if rec.Health().DroppedQueueFull != 1 || known(rec) {
			t.Fatal("session of a dropped row is still treated as stored")
		}
	})
	t.Run("insert failure", func(t *testing.T) {
		mock := newMockClickHouse(t)
		mock.failInserts = true
		rec := newDeltaTestRecorder(t, mock, nil)
		rec.RecordRequest(turn)
		if !known(rec) {
			t.Fatal("accepted session is not tracked")
		}
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if known(rec) {
			t.Fatal("session of a failed insert is still treated as stored")
		}
	})
	t.Run("storage paused at flush", func(t *testing.T) {
		mock := newMockClickHouse(t)
		mock.dbBytes = 100
		rec := newDeltaTestRecorder(t, mock, func(c *Config) { c.ClickHouse.MaxDiskBytes = 1 })
		rec.RecordRequest(turn)
		if err := rec.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if rec.Health().DroppedDiskLimit != 1 || known(rec) {
			t.Fatal("session of a paused write is still treated as stored")
		}
	})
}

func TestCaptureBodiesMode(t *testing.T) {
	for _, tc := range []struct {
		capture bool
		mode    string
		want    string
	}{
		{true, "", CaptureBodiesErrors},
		{false, "", CaptureBodiesNone},
		{false, "all", CaptureBodiesAll},
		{true, " None ", CaptureBodiesNone},
	} {
		cfg := DefaultConfig()
		cfg.ClickHouse.CaptureBodies = tc.capture
		cfg.ClickHouse.CaptureBodiesMode = tc.mode
		if got := cfg.WithDefaults().ClickHouse.CaptureBodiesMode; got != tc.want {
			t.Fatalf("capture %v mode %q = %q, want %q", tc.capture, tc.mode, got, tc.want)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("mode %q rejected: %v", tc.mode, err)
		}
	}

	cfg := DefaultConfig()
	cfg.ClickHouse.CaptureBodiesMode = "sometimes"
	if err := cfg.Validate(); err == nil {
		t.Fatal("invalid capture-bodies-mode accepted")
	}

	for _, tc := range []struct {
		mode   string
		status int
		want   bool
	}{
		{CaptureBodiesErrors, 200, false}, {CaptureBodiesErrors, 399, false}, {CaptureBodiesErrors, 400, true},
		{CaptureBodiesErrors, 429, true}, {CaptureBodiesErrors, 500, true},
		{CaptureBodiesAll, 200, true}, {CaptureBodiesNone, 500, false},
	} {
		if got := ShouldStoreRawBodies(tc.mode, tc.status); got != tc.want {
			t.Fatalf("ShouldStoreRawBodies(%q, %d) = %v", tc.mode, tc.status, got)
		}
	}
}

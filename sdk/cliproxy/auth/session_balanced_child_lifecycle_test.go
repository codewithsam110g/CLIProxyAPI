package auth

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type childTraceExecutor struct {
	mu       sync.Mutex
	attempts []string
}

func (*childTraceExecutor) Identifier() string { return "claude" }
func (e *childTraceExecutor) Execute(_ context.Context, a *Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.attempts = append(e.attempts, a.ID)
	return executor.Response{Payload: []byte(a.ID)}, nil
}
func (e *childTraceExecutor) ExecuteStream(context.Context, *Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	panic("not used")
}
func (*childTraceExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) { return a, nil }
func (e *childTraceExecutor) CountTokens(c context.Context, a *Auth, r executor.Request, o executor.Options) (executor.Response, error) {
	return e.Execute(c, a, r, o)
}
func (*childTraceExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	panic("not used")
}

func TestQF02ClaudeChildrenResumeConcurrentAndMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	e := &childTraceExecutor{}
	pool := []*Auth{{ID: "qf-child-a", Provider: "claude"}, {ID: "qf-child-b", Provider: "claude"}}
	const model = "qf-claude-child-model"
	for _, a := range pool {
		registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: model}})
		id := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	newManager := func() (*SessionBalancedSelector, *Manager) {
		s := NewSessionBalancedSelector(path, time.Hour)
		m := NewManager(nil, s, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(e)
		for _, a := range pool {
			if _, err := m.Register(context.Background(), a.Clone()); err != nil {
				t.Fatal(err)
			}
		}
		return s, m
	}
	s, m := newManager()
	run := func(m *Manager, scope, agent string) (string, error) {
		h := http.Header{"X-Claude-Code-Session-Id": {"parent"}}
		if agent != "" {
			h.Set("X-Claude-Code-Agent-Id", agent)
		}
		response, err := m.Execute(context.Background(), []string{"claude"}, executor.Request{Model: model}, executor.Options{Headers: h, Metadata: map[string]any{executor.CallerScopeMetadataKey: scope}})
		return string(response.Payload), err
	}
	if got, err := run(m, "caller", ""); err != nil || got != "qf-child-a" {
		t.Fatalf("parent=%q err=%v", got, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got, err := run(m, "caller", fmt.Sprintf("agent-%d", i))
			if err != nil || got != "qf-child-a" {
				errs <- fmt.Errorf("child=%q err=%v", got, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i := range 8 {
		if got, err := run(m, "caller", fmt.Sprintf("agent-%d", i)); err != nil || got != "qf-child-a" {
			t.Fatalf("repeat=%q %v", got, err)
		}
	}
	if len(s.Snapshot().Sessions) != 9 {
		t.Fatalf("binding count=%d", len(s.Snapshot().Sessions))
	}
	s.Stop()
	s, m = newManager()
	defer s.Stop()
	if got, err := run(m, "caller", "agent-0"); err != nil || got != "qf-child-a" {
		t.Fatalf("resume=%q %v", got, err)
	}
	// A credential refresh preserves the bound child. The same child identity
	// can also arrive through Claude metadata instead of the agent header.
	base, ok := m.GetByID("qf-child-a")
	if !ok {
		t.Fatal("missing refresh account")
	}
	if _, err := m.UpdateRefreshedAuth(context.Background(), base, base.Clone()); err != nil {
		t.Fatal(err)
	}
	metadataOpts := executor.Options{OriginalRequest: []byte(`{"metadata":{"user_id":"{\"session_id\":\"parent\",\"agent_id\":\"agent-0\"}"}}`), Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller"}}
	metadataResponse, metadataErr := m.Execute(context.Background(), []string{"claude"}, executor.Request{Model: model}, metadataOpts)
	if metadataErr != nil || string(metadataResponse.Payload) != "qf-child-a" {
		t.Fatalf("metadata resume=%q err=%v", metadataResponse.Payload, metadataErr)
	}
	nestedOpts := executor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"parent"}, "X-Claude-Code-Agent-Id": {"nested"}, "X-Claude-Code-Parent-Agent-Id": {"agent-0"}}, Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller"}}
	for range 2 {
		response, err := m.Execute(context.Background(), []string{"claude"}, executor.Request{Model: model}, nestedOpts)
		if err != nil || string(response.Payload) != "qf-child-a" {
			t.Fatalf("nested=%q err=%v", response.Payload, err)
		}
	}
	// A different caller has an independent binding and placement.
	if got, err := run(m, "other", ""); err != nil || got != "qf-child-b" {
		t.Fatalf("other caller=%q %v", got, err)
	}
	// Exhaustion permits a full-history request to move the child and stick.
	a := pool[0].Clone()
	a.Quota = reserveObservation(time.Now(), "claude", "1", "1")
	if _, err := m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got, err := run(m, "caller", "agent-0"); err != nil || got != "qf-child-b" {
			t.Fatalf("migration=%q %v", got, err)
		}
	}
	for _, b := range s.Snapshot().Sessions {
		if b.SessionID == "claude:parent:agent:agent-0" && (b.Generation != 2 || b.AuthID != "qf-child-b" || len(b.Migrations) != 1) {
			t.Fatalf("child binding=%+v", b)
		}
	}
}

func TestQF02CodexForkAndModelNamespace(t *testing.T) {
	s, m, pool, e := newReserveTestManager(t)
	const otherModel = "qf-child-other-model"
	for _, a := range pool {
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "reserve-model"}, {ID: otherModel}})
	}
	run := func(model string, h http.Header) string {
		t.Helper()
		r, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: model}, executor.Options{Headers: h, Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller"}})
		if err != nil {
			t.Fatal(err)
		}
		return string(r.Payload)
	}
	parent := http.Header{"Session-Id": {"parent"}}
	if got := run("reserve-model", parent); got != "a" {
		t.Fatalf("parent=%q", got)
	}
	fork := http.Header{"Session-Id": {"fork"}, "X-Codex-Turn-Metadata": {`{"session_id":"fork","forked_from_thread_id":"parent"}`}}
	if got := run("reserve-model", fork); got != "a" {
		t.Fatalf("fork=%q", got)
	}
	if got := run("reserve-model", fork); got != "a" {
		t.Fatalf("fork resumed=%q", got)
	}
	if got := run("reserve-model(high)", fork); got != "a" {
		t.Fatalf("model suffix=%q", got)
	}
	child := http.Header{"Session-Id": {"parent"}, "Thread-Id": {"child"}}
	if got := run(otherModel, child); got != "b" {
		t.Fatalf("different-model placement=%q", got)
	}
	if got := run(otherModel, child); got != "b" {
		t.Fatalf("different-model repeat=%q", got)
	}
	if len(e.attempts) != 6 {
		t.Fatalf("attempts=%v", e.attempts)
	}
	count := 0
	for _, b := range s.Snapshot().Sessions {
		if b.Model == otherModel && b.SessionID == "codex:child" {
			count++
			if b.AuthID != "b" || b.Generation != 1 {
				t.Fatalf("binding=%+v", b)
			}
		}
	}
	if count != 1 {
		t.Fatalf("other model bindings=%d", count)
	}
}

func TestQF02ChildTransientAttemptAndRecovery(t *testing.T) {
	s, m, _, e := newReserveTestManager(t)
	parent := http.Header{"Session-Id": {"parent"}}
	child := http.Header{"Session-Id": {"parent"}, "Thread-Id": {"child"}}
	run := func(h http.Header) (string, error) {
		r, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, executor.Options{Headers: h, Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller"}})
		return string(r.Payload), err
	}
	if got, err := run(parent); err != nil || got != "a" {
		t.Fatalf("parent=%q err=%v", got, err)
	}
	if got, err := run(child); err != nil || got != "a" {
		t.Fatalf("child=%q err=%v", got, err)
	}
	e.failure = &Error{HTTPStatus: 503, Message: "synthetic transient"}
	if _, err := run(child); err == nil {
		t.Fatal("expected transient failure")
	}
	if len(e.attempts) != 3 || e.attempts[2] != "a" {
		t.Fatalf("unexpected alternate attempt: %v", e.attempts)
	}
	e.failure = nil
	m.MarkResult(context.Background(), Result{AuthID: "a", Provider: "codex", Model: "reserve-model", RouteModel: "reserve-model", Success: true})
	if got, err := run(child); err != nil || got != "a" {
		t.Fatalf("recovered=%q err=%v attempts=%v", got, err, e.attempts)
	}
	for _, b := range s.Snapshot().Sessions {
		if b.SessionID == "codex:child" && (b.AuthID != "a" || b.Generation != 1 || len(b.Migrations) != 0) {
			t.Fatalf("binding=%+v", b)
		}
	}
}

func TestQF02IndependentDelegatedExecutionHasOwnStableBinding(t *testing.T) {
	s, m, _, e := newReserveTestManager(t)
	req := executor.Request{Model: "reserve-model"}
	parent := executor.Options{Headers: http.Header{"Session-Id": {"parent"}}, Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller"}}
	if response, err := m.Execute(context.Background(), []string{"codex"}, req, parent); err != nil || string(response.Payload) != "a" {
		t.Fatalf("parent=%q err=%v", response.Payload, err)
	}
	for range 2 {
		child := executor.Options{Metadata: map[string]any{executor.CallerScopeMetadataKey: "caller", executor.ExecutionSessionMetadataKey: "independent-child"}}
		response, err := m.Execute(context.Background(), []string{"codex"}, req, child)
		if err != nil || string(response.Payload) != "b" {
			t.Fatalf("independent=%q err=%v", response.Payload, err)
		}
	}
	if len(e.attempts) != 3 || len(s.Snapshot().Sessions) != 2 {
		t.Fatalf("attempts=%v bindings=%d", e.attempts, len(s.Snapshot().Sessions))
	}
}

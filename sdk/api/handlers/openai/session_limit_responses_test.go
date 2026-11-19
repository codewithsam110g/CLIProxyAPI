package openai

// Every limit or capacity refusal tells the client when to retry: the soonest
// known reset or recovery, as Retry-After and in the body.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type limitTestQuotaErr struct {
	retry time.Duration
	body  string
}

func (e limitTestQuotaErr) Error() string              { return e.body }
func (e limitTestQuotaErr) StatusCode() int            { return http.StatusTooManyRequests }
func (e limitTestQuotaErr) RetryAfter() *time.Duration { d := e.retry; return &d }
func (e limitTestQuotaErr) IsCredentialScoped() bool   { return true }
func (e limitTestQuotaErr) Headers() http.Header {
	return http.Header{"Retry-After": {strconv.Itoa(int(e.retry.Seconds()))}}
}

type limitTestExecutor struct {
	initialFailureStreamExecutor
	mu    sync.Mutex
	fails map[string]error
	calls []string
}

func (*limitTestExecutor) Identifier() string { return "codex" }
func (p *limitTestExecutor) Execute(_ context.Context, a *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	p.mu.Lock()
	p.calls = append(p.calls, a.ID)
	err := p.fails[a.ID]
	p.mu.Unlock()
	if err != nil {
		return coreexecutor.Response{}, err
	}
	return coreexecutor.Response{Payload: []byte(`{"id":"resp_1","object":"response","status":"completed","output":[]}`)}, nil
}

func TestSessionLimitResponsesCarryRecoveryTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	resetSoon := now.Add(40 * time.Minute).Unix()
	resetLate := now.Add(3 * time.Hour).Unix()
	exhausted := func(observed time.Time, reset int64) coreauth.QuotaState {
		return coreauth.QuotaState{ObservedAt: observed, Signals: map[string]string{
			"x-codex-primary-used-percent": "100", "x-codex-primary-reset-at": strconv.FormatInt(reset, 10),
			"x-codex-secondary-used-percent": "10"}}
	}
	healthy := coreauth.QuotaState{ObservedAt: now, Signals: map[string]string{"x-codex-primary-used-percent": "10", "x-codex-secondary-used-percent": "10"}}
	usage := limitTestQuotaErr{retry: 50 * time.Minute, body: `{"error":{"type":"usage_limit_reached","message":"limit","resets_in_seconds":3000}}`}

	type acct struct {
		id    string
		quota coreauth.QuotaState
		cool  time.Time
	}
	scenarios := []struct {
		name  string
		accts []acct
		fails map[string]error
		warm  bool
		want  int
		code  string
		retry int // seconds; 0 means no Retry-After
	}{
		{name: "all exhausted, fresh poll", accts: []acct{{"a", exhausted(now, resetSoon), time.Time{}}, {"b", exhausted(now, resetLate), time.Time{}}}, want: 429, code: "usage_limit_reached", retry: 2400},
		{name: "all exhausted, poll 20m old", accts: []acct{{"a", exhausted(now.Add(-20*time.Minute), resetSoon), time.Time{}}, {"b", exhausted(now.Add(-20*time.Minute), resetLate), time.Time{}}}, want: 429, code: "usage_limit_reached", retry: 2400},
		{name: "one exhausted, other in transient cooldown", accts: []acct{{"a", exhausted(now, resetLate), time.Time{}}, {"b", healthy, now.Add(90 * time.Second)}}, want: 503, code: "session_capacity_unavailable", retry: 90},
		{name: "upstream 429 on a, b exhausted", accts: []acct{{"a", healthy, time.Time{}}, {"b", exhausted(now, resetLate), time.Time{}}}, fails: map[string]error{"a": usage}, want: 429, code: "usage_limit_reached", retry: 3000},
		{name: "upstream 429 on a, b healthy", accts: []acct{{"a", healthy, time.Time{}}, {"b", healthy, time.Time{}}}, fails: map[string]error{"a": usage}, want: 200},
		{name: "pinned account in transient cooldown", accts: []acct{{"a", healthy, time.Time{}}, {"b", exhausted(now, resetLate), time.Time{}}}, warm: true, want: 503, code: "session_account_unavailable", retry: 90},
		{name: "pinned account disabled, other healthy", accts: []acct{{"a", healthy, time.Time{}}, {"b", healthy, time.Time{}}}, warm: true, want: 200},
		{name: "pinned account disabled, other exhausted", accts: []acct{{"a", healthy, time.Time{}}, {"b", exhausted(now, resetLate), time.Time{}}}, warm: true, want: 429, code: "usage_limit_reached", retry: 10800},
		{name: "pinned account removed, other exhausted", accts: []acct{{"a", healthy, time.Time{}}, {"b", exhausted(now, resetLate), time.Time{}}}, warm: true, want: 429, code: "usage_limit_reached", retry: 10800},
	}
	for i, sc := range scenarios {
		selector := coreauth.NewSessionBalancedSelector("", time.Hour)
		manager := coreauth.NewManager(nil, selector, nil)
		manager.SetRetryConfig(1, 0, 0)
		exec := &limitTestExecutor{fails: sc.fails}
		manager.RegisterExecutor(exec)
		model := fmt.Sprintf("probe-model-%d", i)
		for _, a := range sc.accts {
			id := fmt.Sprintf("p%d-%s", i, a.id)
			auth := &coreauth.Auth{ID: id, Provider: "codex", Quota: a.quota}
			if !a.cool.IsZero() && !sc.warm {
				auth.Unavailable = true
				auth.NextRetryAfter = a.cool
				auth.ModelStates = map[string]*coreauth.ModelState{model: {Unavailable: true, NextRetryAfter: a.cool, Status: coreauth.StatusError}}
			}
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			if sc.fails != nil {
				if e, ok := sc.fails[a.id]; ok {
					exec.fails[id] = e
				}
			}
			registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			defer registry.GetGlobalRegistry().UnregisterClient(id)
		}
		router := gin.New()
		handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
		router.POST("/v1/responses", handler.Responses)
		send := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","input":"x"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Session-Id", fmt.Sprintf("probe-session-%d", i))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}
		if sc.warm {
			first := send()
			if first.Code != http.StatusOK {
				t.Fatalf("%s: warm-up status = %d", sc.name, first.Code)
			}
			// Put the pinned account into a transient cooldown.
			for _, a := range manager.List() {
				if strings.HasSuffix(a.ID, "-a") && strings.HasPrefix(a.ID, fmt.Sprintf("p%d-", i)) {
					switch {
					case strings.Contains(sc.name, "disabled"):
						a.Disabled = true
						a.Status = coreauth.StatusDisabled
						_, _ = manager.Update(context.Background(), a)
					case strings.Contains(sc.name, "removed"):
						manager.Remove(context.Background(), a.ID)
					default:
						a.Unavailable = true
						a.NextRetryAfter = now.Add(90 * time.Second)
						a.ModelStates = map[string]*coreauth.ModelState{model: {Unavailable: true, NextRetryAfter: now.Add(90 * time.Second), Status: coreauth.StatusError}}
						_, _ = manager.Update(context.Background(), a)
					}
				}
			}
		}
		rec := send()
		selector.Stop()
		t.Run(sc.name, func(t *testing.T) {
			if rec.Code != sc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, sc.want, rec.Body.String())
			}
			if sc.want == http.StatusOK {
				return
			}
			if got := gjson.GetBytes(rec.Body.Bytes(), "error.code").String(); got != sc.code {
				t.Fatalf("error.code = %q, want %q: %s", got, sc.code, rec.Body.String())
			}
			got, _ := strconv.Atoi(rec.Header().Get("Retry-After"))
			// Allow a second of drift between scenario setup and the request.
			if got < sc.retry-1 || got > sc.retry+1 {
				t.Fatalf("Retry-After = %q, want about %d", rec.Header().Get("Retry-After"), sc.retry)
			}
			message := gjson.GetBytes(rec.Body.Bytes(), "error.message").String()
			if !strings.Contains(message, "(in about ") {
				t.Fatalf("message has no recovery time: %q", message)
			}
			if sc.code == "usage_limit_reached" {
				resetsAt := gjson.GetBytes(rec.Body.Bytes(), "error.resets_at").Int()
				resetsIn := gjson.GetBytes(rec.Body.Bytes(), "error.resets_in_seconds").Int()
				if resetsIn < int64(sc.retry-1) || resetsIn > int64(sc.retry+1) || resetsAt < now.Unix()+int64(sc.retry-2) || resetsAt > now.Unix()+int64(sc.retry+2) {
					t.Fatalf("resets_at=%d resets_in_seconds=%d, want about now+%d", resetsAt, resetsIn, sc.retry)
				}
			}
		})
	}
}

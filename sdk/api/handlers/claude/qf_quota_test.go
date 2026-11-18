package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type qfClaudeExecutor struct{}

func (*qfClaudeExecutor) Identifier() string { return "claude" }
func (*qfClaudeExecutor) Execute(context.Context, *coreauth.Auth, exec.Request, exec.Options) (exec.Response, error) {
	panic("exhausted account dispatched")
}
func (*qfClaudeExecutor) ExecuteStream(context.Context, *coreauth.Auth, exec.Request, exec.Options) (*exec.StreamResult, error) {
	panic("exhausted account dispatched")
}
func (*qfClaudeExecutor) CountTokens(context.Context, *coreauth.Auth, exec.Request, exec.Options) (exec.Response, error) {
	panic("exhausted account dispatched")
}
func (*qfClaudeExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}
func (*qfClaudeExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	panic("not used")
}

func TestQF01ClaudeMessagesCountAndSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := coreauth.NewSessionBalancedSelector("", time.Hour)
	defer s.Stop()
	m := coreauth.NewManager(nil, s, nil)
	m.SetRetryConfig(0, 0, 0)
	m.RegisterExecutor(&qfClaudeExecutor{})
	const model = "qf-claude-quota-model"
	now := time.Now()
	reset := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	a := &coreauth.Auth{ID: "qf-claude-quota", Provider: "claude", Quota: coreauth.QuotaState{ObservedAt: now, Signals: map[string]string{"anthropic-ratelimit-unified-5h-utilization": "1", "anthropic-ratelimit-unified-5h-reset": reset}}}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
	h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
	r := gin.New()
	r.POST("/v1/messages", h.ClaudeMessages)
	r.POST("/v1/messages/count_tokens", h.ClaudeCountTokens)
	for _, tc := range []struct{ path, stream string }{{"/v1/messages", "false"}, {"/v1/messages", "true"}, {"/v1/messages/count_tokens", "false"}} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"`+model+`","stream":`+tc.stream+`,"messages":[{"role":"user","content":"synthetic"}]}`))
		req.Header.Set("X-Claude-Code-Session-Id", "qf-claude-session")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != 429 || gjson.GetBytes(rec.Body.Bytes(), "error.type").String() != "rate_limit_error" || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("path=%s stream=%s status=%d body=%s", tc.path, tc.stream, rec.Code, rec.Body.String())
		}
	}
	_, err := s.Pick(context.Background(), "claude", model, exec.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"another"}}}, []*coreauth.Auth{a})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	_, _ = c.Writer.Write([]byte("event: message_start\ndata: {}\n\n"))
	c.Writer.Flush()
	errs := make(chan *interfaces.ErrorMessage, 1)
	errs <- &interfaces.ErrorMessage{StatusCode: 429, Error: err}
	close(errs)
	h.forwardClaudeStream(c, c.Writer, func(error) {}, nil, errs)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"type":"rate_limit_error"`) {
		t.Fatalf("committed status=%d body=%s", rec.Code, rec.Body.String())
	}
}

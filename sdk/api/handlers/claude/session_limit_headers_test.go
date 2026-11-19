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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

// When every Claude account is exhausted, Claude clients get the soonest
// reset as Retry-After, Anthropic's unified rate-limit headers and a readable
// message, even when the quota observations are older than a few minutes.
func TestSessionQuotaDenialGivesClaudeTheSoonestReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := coreauth.NewSessionBalancedSelector("", time.Hour)
	defer s.Stop()
	m := coreauth.NewManager(nil, s, nil)
	m.SetRetryConfig(0, 0, 0)
	m.RegisterExecutor(&qfClaudeExecutor{})
	const model = "session-limit-claude-model"
	now := time.Now()
	observed := now.Add(-20 * time.Minute)
	soon := now.Add(time.Hour)
	late := now.Add(3 * time.Hour)
	accounts := []*coreauth.Auth{
		{ID: "limit-claude-short", Provider: "claude", Quota: coreauth.QuotaState{ObservedAt: observed, Signals: map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "1", "anthropic-ratelimit-unified-5h-reset": strconv.FormatInt(soon.Unix(), 10),
			"anthropic-ratelimit-unified-7d-utilization": "0.5", "anthropic-ratelimit-unified-7d-reset": strconv.FormatInt(late.Add(time.Hour).Unix(), 10)}}},
		{ID: "limit-claude-weekly", Provider: "claude", Quota: coreauth.QuotaState{ObservedAt: observed, Signals: map[string]string{
			"anthropic-ratelimit-unified-5h-utilization": "0.2", "anthropic-ratelimit-unified-5h-reset": strconv.FormatInt(soon.Unix(), 10),
			"anthropic-ratelimit-unified-7d-utilization": "1", "anthropic-ratelimit-unified-7d-reset": strconv.FormatInt(late.Unix(), 10)}}},
	}
	for _, a := range accounts {
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: model}})
		defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
	}
	h := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m))
	r := gin.New()
	r.POST("/v1/messages", h.ClaudeMessages)
	for _, stream := range []string{"false", "true"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","stream":`+stream+`,"messages":[{"role":"user","content":"synthetic"}]}`))
		req.Header.Set("X-Claude-Code-Session-Id", "limit-claude-session-"+stream)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || gjson.GetBytes(rec.Body.Bytes(), "error.type").String() != "rate_limit_error" {
			t.Fatalf("stream=%s status=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		retry, _ := strconv.Atoi(rec.Header().Get("Retry-After"))
		if retry < 3598 || retry > 3601 {
			t.Fatalf("stream=%s Retry-After=%q, want about 3600 (the soonest reset)", stream, rec.Header().Get("Retry-After"))
		}
		if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
			t.Fatalf("unified status = %q", got)
		}
		if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Reset"); got != strconv.FormatInt(soon.Unix(), 10) {
			t.Fatalf("unified reset = %q, want %d", got, soon.Unix())
		}
		if got := rec.Header().Get("Anthropic-Ratelimit-Unified-Representative-Claim"); got != "five_hour" {
			t.Fatalf("representative claim = %q, want five_hour", got)
		}
		message := gjson.GetBytes(rec.Body.Bytes(), "error.message").String()
		if !strings.Contains(message, "earliest reset is at") || !strings.Contains(message, "(in about 1h 0m)") || strings.Contains(message, "usage_limit_reached:") {
			t.Fatalf("message = %q", message)
		}
	}
}

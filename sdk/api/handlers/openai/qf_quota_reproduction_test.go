package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type qfCodexExecutor struct{ initialFailureStreamExecutor }

func (*qfCodexExecutor) Identifier() string { return "codex" }
func (*qfCodexExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	panic("exhausted account dispatched")
}
func (*qfCodexExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	panic("exhausted account dispatched")
}

func TestQF01ResponsesExhaustionReproduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	selector := coreauth.NewSessionBalancedSelector("", time.Hour)
	t.Cleanup(selector.Stop)
	manager := coreauth.NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(&qfCodexExecutor{})
	const model = "qf01-synthetic-model"
	for _, id := range []string{"qf01-synthetic-a", "qf01-synthetic-b"} {
		a := &coreauth.Auth{ID: id, Provider: "codex", Quota: coreauth.QuotaState{ObservedAt: time.Now(), Signals: map[string]string{"x-codex-primary-used-percent": "100", "x-codex-secondary-used-percent": "100"}}}
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	router := gin.New()
	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router.POST("/v1/responses", handler.Responses)
	router.GET("/v1/responses/ws", handler.ResponsesWebsocket)
	for _, stream := range []string{"false", "true"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","stream":`+stream+`,"input":"synthetic"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Session-Id", "qf01-session")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || gjson.GetBytes(rec.Body.Bytes(), "error.code").String() != "usage_limit_reached" {
			t.Errorf("stream=%s status=%d body=%s, want 429", stream, rec.Code, rec.Body.String())
		}
	}
	server := httptest.NewServer(router)
	defer server.Close()
	header := http.Header{"Session-Id": {"qf01-websocket"}}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses/ws", header)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(payload, "status").Int() != 429 || gjson.GetBytes(payload, "error.type").String() != "usage_limit_reached" || gjson.GetBytes(payload, "error.code").String() != "usage_limit_reached" {
		t.Fatalf("websocket frame=%s", payload)
	}

}

func qfQuotaError(t *testing.T) error {
	t.Helper()
	selector := coreauth.NewSessionBalancedSelector("", time.Hour)
	t.Cleanup(selector.Stop)
	now := time.Now()
	reset := now.Add(time.Hour).Unix()
	a := &coreauth.Auth{ID: "qf-adapter", Provider: "codex", Quota: coreauth.QuotaState{ObservedAt: now, Signals: map[string]string{"x-codex-primary-used-percent": "100", "x-codex-primary-reset-at": strconv.FormatInt(reset, 10)}}}
	_, err := selector.Pick(context.Background(), "codex", "model", coreexecutor.Options{Headers: http.Header{"Session-Id": {"qf"}}}, []*coreauth.Auth{a})
	if !coreauth.IsSessionQuotaExhausted(err) {
		t.Fatalf("expected typed quota: %v", err)
	}
	return err
}

func TestQF01CommittedResponsesAndWebsocketError(t *testing.T) {
	errQuota := qfQuotaError(t)
	wrapped := fmt.Errorf("wrapped: %w", errQuota)
	msg := &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: wrapped}
	t.Run("committed SSE", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		_, _ = c.Writer.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
		c.Writer.Flush()
		data := make(chan []byte)
		close(data)
		errs := make(chan *interfaces.ErrorMessage, 1)
		errs <- msg
		close(errs)
		NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)).forwardResponsesStream(c, c.Writer, func(error) {}, data, errs, &responsesSSEFramer{})
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, `"code":"usage_limit_reached"`) || !strings.Contains(body, `"type":"usage_limit_reached"`) {
			t.Fatalf("status=%d body=%s", rec.Code, body)
		}
	})
	t.Run("websocket frame", func(t *testing.T) {
		payload, err := buildResponsesWebsocketErrorPayload(msg)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(payload, "status").Int() != 429 || gjson.GetBytes(payload, "error.code").String() != "usage_limit_reached" || gjson.GetBytes(payload, "headers.Retry-After").String() == "" {
			t.Fatalf("frame=%s", payload)
		}
	})
}

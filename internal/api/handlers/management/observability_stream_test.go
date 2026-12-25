package management

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
)

func readSSEFrame(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var frame strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read stream: %v (got %q)", err, frame.String())
		}
		if line == "\n" {
			return frame.String()
		}
		frame.WriteString(line)
	}
}

func TestStreamObservabilityHistory(t *testing.T) {
	previous := observabilityStreamKeepAlive
	observabilityStreamKeepAlive = 50 * time.Millisecond
	defer func() { observabilityStreamKeepAlive = previous }()

	ch := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ch.Close()
	obsCfg := observability.DefaultConfig()
	obsCfg.Enabled = true
	obsCfg.ClickHouse.Endpoint = ch.URL
	client, err := observability.NewClient(obsCfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := observability.NewAsyncRecorder(obsCfg, client)
	defer func() { _ = rec.Close(context.Background()) }()

	h := NewHandlerWithoutConfigFilePath(&config.Config{}, nil)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/stream", h.StreamObservabilityHistory)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	get := func(ctx context.Context) *http.Response {
		t.Helper()
		req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/stream", nil)
		if errReq != nil {
			t.Fatal(errReq)
		}
		resp, errDo := http.DefaultClient.Do(req)
		if errDo != nil {
			t.Fatal(errDo)
		}
		return resp
	}

	disabled := get(context.Background())
	_ = disabled.Body.Close()
	if disabled.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled stream status = %d, want 503", disabled.StatusCode)
	}

	h.SetObservability(rec, observability.NewQueryService(client, rec))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp := get(ctx)
	defer func() { _ = resp.Body.Close() }()
	for name, want := range map[string]string{"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "X-Accel-Buffering": "no"} {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	reader := bufio.NewReader(resp.Body)
	if got := readSSEFrame(t, reader); got != "event: ready\ndata: {\"enabled\":true}\n" {
		t.Fatalf("first frame = %q", got)
	}
	if got := readSSEFrame(t, reader); got != ": keepalive\n" {
		t.Fatalf("idle frame = %q", got)
	}
	rec.RecordRequest(observability.RequestRecord{RequestID: "r1", ServingModel: "m", RequestBodyJSON: "raw-body"})
	frame := ": keepalive\n"
	for frame == ": keepalive\n" {
		frame = readSSEFrame(t, reader)
	}
	if !strings.HasPrefix(frame, "event: request\ndata: {\"type\":\"request\",") || !strings.Contains(frame, `"request_id":"r1"`) || strings.Contains(frame, "raw-body") {
		t.Fatalf("event frame = %q", frame)
	}

	// Closing the recorder (shutdown or config reload) ends the stream.
	if err = rec.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(io.Discard, reader); err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	refused := get(ctx)
	_ = refused.Body.Close()
	if refused.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("closed recorder stream status = %d, want 503", refused.StatusCode)
	}
}

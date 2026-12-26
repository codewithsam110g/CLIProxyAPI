package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestObservabilityHistoryOwnerVsPortalIsolation(t *testing.T) {
	var mu sync.Mutex
	var lastParams url.Values
	var lastSQL string
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok.\n"))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		sqlText := string(raw)
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlText)), "CREATE ") ||
			strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlText)), "ALTER ") {
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		lastSQL = sqlText
		lastParams = r.URL.Query()
		mu.Unlock()
		switch {
		case strings.Contains(sqlText, "system.parts") && strings.Contains(sqlText, "GROUP BY table"):
			_, _ = w.Write([]byte(`{"table_name":"obs_requests","total_rows":"3","disk_bytes":"1024","compressed_bytes":"900","uncompressed_bytes":"8000","part_count":"2"}` + "\n"))
		case strings.Contains(sqlText, "system.parts"):
			_, _ = w.Write([]byte(`{"bytes":"1024"}` + "\n"))
		case strings.Contains(sqlText, "quantile(0.95)"):
			_, _ = w.Write([]byte(`{"requests":"2","errors":"0","input_tokens":"100","cache_read_tokens":"80","cache_write_tokens":"0","output_tokens":"20","reasoning_tokens":"5","avg_latency_ms":100,"p50_latency_ms":90,"p95_latency_ms":120,"avg_ttft_ms":30,"p50_ttft_ms":25,"p95_ttft_ms":40}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY bucket"):
			_, _ = w.Write([]byte(`{"bucket":"2026-12-25 12:00:00.000","requests":"2","errors":"0","input_tokens":"100","cache_read_tokens":"80","cache_write_tokens":"0","output_tokens":"20","reasoning_tokens":"5","avg_latency_ms":100,"avg_ttft_ms":30}` + "\n"))
		case strings.Contains(sqlText, "uniqExact(session_id)"):
			_, _ = w.Write([]byte(`{"total":"1"}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY session_id"):
			_, _ = w.Write([]byte(`{"session_id":"s-1","first_ts":"2026-12-25 12:00:00.000","last_ts":"2026-12-25 12:01:00.000","request_count":"2","error_count":"0","models":["claude-sonnet-4"],"providers":["claude"],"auth_ids":["a-1"],"input_tokens":"100","cache_read_tokens":"80","output_tokens":"20"}` + "\n"))
		case strings.Contains(sqlText, "SELECT count()"):
			_, _ = w.Write([]byte(`{"total":"1"}` + "\n"))
		case strings.Contains(sqlText, "WHERE request_id = {request_id:String}") && strings.Contains(sqlText, "obs_requests"):
			if r.URL.Query().Get("param_request_id") == "missing-id" {
				return
			}
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","source":"live","request_id":"req-1","session_id":"s-1","status_code":200,"system_prompt":"full sys","messages_json":"[{\"role\":\"user\",\"content\":\"hello\"}]","response_text":"world"}` + "\n"))
		case strings.Contains(sqlText, "obs_requests"):
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","source":"live","request_id":"req-1","session_id":"s-1","status_code":200}` + "\n"))
		case strings.Contains(sqlText, "obs_attempts"):
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","source":"live","request_id":"req-1","session_id":"s-1","attempt_index":1,"status_code":200}` + "\n"))
		case strings.Contains(sqlText, "obs_quota_samples"):
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","source":"live","auth_id":"a-1","provider":"claude","window_name":"5-hour","remaining_percent":85}` + "\n"))
		case strings.Contains(sqlText, "obs_route_events"):
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","source":"live","session_id":"s-1","event_type":"bind","to_auth_id":"a-1"}` + "\n"))
		}
	}))
	defer ch.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: owner-secret}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = filepath.Join(dir, "auths")
	if err := os.Mkdir(cfg.AuthDir, 0700); err != nil {
		t.Fatal(err)
	}
	obsCfg := observability.DefaultConfig()
	obsCfg.Enabled = true
	obsCfg.ClickHouse.Endpoint = ch.URL
	obsCfg.ClickHouse.Database = "cliproxy_obs"
	client, err := observability.NewClient(obsCfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := observability.NewAsyncRecorder(obsCfg, client, observability.WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))
	defer func() { _ = rec.Close(context.Background()) }()
	qs := observability.NewQueryService(client, rec)

	manager := coreauth.NewManager(nil, coreauth.NewSessionBalancedSelector("", time.Hour), nil)
	s := NewServer(cfg, manager, nil, path, WithLocalManagementPassword("owner-secret"), WithObservabilityRecorder(rec, qs))
	defer func() { _ = s.Stop(context.Background()) }()

	doReq := func(method, reqPath, body, owner, viewer string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, reqPath, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		if owner != "" {
			r.Header.Set("Authorization", "Bearer "+owner)
		}
		if viewer != "" {
			r.Header.Set("X-Portal-Session", viewer)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d (body=%s)", method, reqPath, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}

	// Create portal viewer and log in.
	doReq("POST", "/v8/management/portal/users", `{"username":"viewer1","password":"viewer-password"}`, "owner-secret", "", 201)
	loginBody := doReq("POST", "/v8/management/portal/login", `{"username":"viewer1","password":"viewer-password"}`, "", "", 200)
	var login struct {
		Token string `json:"session_token"`
	}
	if err := json.Unmarshal([]byte(loginBody), &login); err != nil || login.Token == "" {
		t.Fatal("failed to parse portal login")
	}

	endpoints := []string{
		"/v8/management/observability/history/health",
		"/v8/management/observability/history/summary?bucket=hour",
		"/v8/management/observability/history/sessions",
		"/v8/management/observability/history/requests?limit=10&offset=0&min_ttft_ms=10&max_cache_ratio=0.9",
		"/v8/management/observability/history/requests/req-1",
		"/v8/management/observability/history/quota",
		"/v8/management/observability/history/storage",
	}

	for _, ep := range endpoints {
		// Unauthenticated -> 401
		doReq("GET", ep, "", "", "", 401)
		// Portal viewer -> 403
		doReq("GET", ep, "", "", login.Token, 403)
		// Combined owner + portal header -> 403
		doReq("GET", ep, "", "owner-secret", login.Token, 403)
		// Owner -> 200
		body := doReq("GET", ep, "", "owner-secret", "", 200)
		if !strings.Contains(body, `"enabled":true`) {
			t.Fatalf("%s missing enabled:true: %s", ep, body)
		}
	}

	// SQL injection attempt must travel via param_* only.
	inj := url.QueryEscape(`' OR 1=1; DROP TABLE obs_requests; --`)
	doReq("GET", "/v8/management/observability/history/requests?q="+inj, "", "owner-secret", "", 200)
	mu.Lock()
	if strings.Contains(lastSQL, "DROP TABLE") {
		t.Fatalf("SQL injection appeared in SQL text: %s", lastSQL)
	}
	if !strings.Contains(lastParams.Get("param_q"), "DROP TABLE") {
		t.Fatalf("expected param_q binding, got %v", lastParams)
	}
	mu.Unlock()

	// Validation & 404.
	doReq("GET", "/v8/management/observability/history/summary?bucket=decade", "", "owner-secret", "", 400)
	doReq("GET", "/v8/management/observability/history/requests?max_cache_ratio=1.5", "", "owner-secret", "", 400)
	doReq("GET", "/v8/management/observability/history/requests/missing-id", "", "owner-secret", "", 404)
}

func TestObservabilityHistoryClientFilters(t *testing.T) {
	const usage = `"input_tokens":"100","cache_read_tokens":"80","cache_write_tokens":"0","output_tokens":"20","reasoning_tokens":"5"`
	var mu sync.Mutex
	var queries []url.Values
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sqlText := string(raw)
		// Only history queries bind the filter; schema and disk probes do not.
		if r.URL.Query().Has("param_client_ip") {
			mu.Lock()
			queries = append(queries, r.URL.Query())
			mu.Unlock()
		}
		switch {
		case strings.Contains(sqlText, "system.parts"):
			_, _ = w.Write([]byte(`{"bytes":"0"}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY client_ip, caller_scope"):
			_, _ = w.Write([]byte(`{"client_ip":"100.64.0.1","caller_scope":"scope-a","requests":"2","errors":"0",` + usage + `,"avg_latency_ms":100,"avg_ttft_ms":30}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY bucket"):
			_, _ = w.Write([]byte(`{"bucket":"2026-12-25 12:00:00.000","requests":"2","errors":"0",` + usage + `,"avg_latency_ms":100,"avg_ttft_ms":30,"p95_ttft_ms":40}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY session_id"):
			_, _ = w.Write([]byte(`{"session_id":"s-1","session_caller_scope":"scope-a","request_count":"2","client_ips":["100.64.0.1"]}` + "\n"))
		case strings.Contains(sqlText, "ORDER BY ts DESC"):
			_, _ = w.Write([]byte(`{"ts":"2026-12-25 12:00:00.000","request_id":"req-1","client_ip":"100.64.0.1","caller_scope":"scope-a"}` + "\n"))
		}
	}))
	defer ch.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: owner-secret}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = filepath.Join(dir, "auths")
	if err = os.Mkdir(cfg.AuthDir, 0700); err != nil {
		t.Fatal(err)
	}
	obsCfg := observability.DefaultConfig()
	obsCfg.Enabled = true
	obsCfg.ClickHouse.Endpoint = ch.URL
	client, err := observability.NewClient(obsCfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := observability.NewAsyncRecorder(obsCfg, client, observability.WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))
	defer func() { _ = rec.Close(context.Background()) }()
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, path, WithLocalManagementPassword("owner-secret"),
		WithObservabilityRecorder(rec, observability.NewQueryService(client, rec)))
	defer func() { _ = s.Stop(context.Background()) }()

	doReq := func(method, reqPath, body, owner, viewer string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, reqPath, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		if owner != "" {
			r.Header.Set("Authorization", "Bearer "+owner)
		}
		if viewer != "" {
			r.Header.Set("X-Portal-Session", viewer)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d (body=%s)", method, reqPath, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}

	doReq("POST", "/v8/management/portal/users", `{"username":"viewer1","password":"viewer-password"}`, "owner-secret", "", 201)
	var login struct {
		Token string `json:"session_token"`
	}
	loginBody := doReq("POST", "/v8/management/portal/login", `{"username":"viewer1","password":"viewer-password"}`, "", "", 200)
	if err = json.Unmarshal([]byte(loginBody), &login); err != nil || login.Token == "" {
		t.Fatal("failed to parse portal login")
	}

	for _, tc := range []struct {
		name    string
		queries int
		want    []string
	}{
		{name: "summary", queries: 6, want: []string{`"by_client":[{"client_ip":"100.64.0.1","caller_scope":"scope-a","requests":2,`, `"p95_ttft_ms":40`}},
		{name: "sessions", queries: 2, want: []string{`"client_ips":["100.64.0.1"]`, `"caller_scope":"scope-a"`}},
		{name: "requests", queries: 2, want: []string{`"client_ip":"100.64.0.1"`, `"caller_scope":"scope-a"`}},
	} {
		ep := "/v8/management/observability/history/" + tc.name + "?client_ip=100.64.0.1&caller_scope=scope-a"
		mu.Lock()
		queries = nil
		mu.Unlock()

		doReq("GET", ep, "", "", login.Token, 403)
		doReq("GET", ep, "", "owner-secret", login.Token, 403)
		doReq("GET", "/v8/management/portal/observability/history/"+tc.name, "", "", login.Token, 403)
		mu.Lock()
		if len(queries) != 0 {
			t.Fatalf("%s: a rejected viewer reached ClickHouse", tc.name)
		}
		mu.Unlock()

		body := doReq("GET", ep, "", "owner-secret", "", 200)
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Fatalf("%s response lacks %s: %s", tc.name, want, body)
			}
		}
		mu.Lock()
		if len(queries) != tc.queries {
			t.Fatalf("%s bound the filters on %d queries, want %d", tc.name, len(queries), tc.queries)
		}
		for _, params := range queries {
			if params.Get("param_client_ip") != "100.64.0.1" || params.Get("param_caller_scope") != "scope-a" {
				t.Fatalf("%s params = %v", tc.name, params)
			}
		}
		mu.Unlock()
	}
}

func TestObservabilityDisabledReturns503AndHealthFalse(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: owner-secret}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, path, WithLocalManagementPassword("owner-secret"))
	defer func() { _ = s.Stop(context.Background()) }()

	r := httptest.NewRequest("GET", "/v8/management/observability/history/health", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Authorization", "Bearer owner-secret")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("health got %d %s", w.Code, w.Body.String())
	}

	r2 := httptest.NewRequest("GET", "/v8/management/observability/history/requests", nil)
	r2.RemoteAddr = "127.0.0.1:1234"
	r2.Header.Set("Authorization", "Bearer owner-secret")
	w2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w2, r2)
	if w2.Code != 503 || !strings.Contains(w2.Body.String(), `"enabled":false`) {
		t.Fatalf("requests got %d %s", w2.Code, w2.Body.String())
	}
}

func TestObservabilityMiddlewareNoAuthSecretLeakageFullContentPreserved(t *testing.T) {
	var mu sync.Mutex
	var stored []map[string]any
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("query"))), "INSERT INTO ") {
			dec, _ := zstd.NewReader(bytes.NewReader(raw))
			decoded, _ := io.ReadAll(dec)
			dec.Close()
			for _, line := range bytes.Split(bytes.TrimSpace(decoded), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var row map[string]any
				_ = json.Unmarshal(line, &row)
				mu.Lock()
				stored = append(stored, row)
				mu.Unlock()
			}
		} else if strings.Contains(string(raw), "system.parts") {
			_, _ = w.Write([]byte(`{"bytes":"0"}` + "\n"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ch.Close()

	cfg := observability.DefaultConfig()
	cfg.Enabled = true
	cfg.ClickHouse.Endpoint = ch.URL
	cfg.ClickHouse.BatchSize = 1
	client, err := observability.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := observability.NewAsyncRecorder(cfg, client, observability.WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(middleware.ObservabilityMiddleware(func() (observability.Recorder, observability.Config) {
		return rec, cfg
	}))
	engine.POST("/v1beta/models/gemini-2.5-pro:streamGenerateContent", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = c.Writer.Write([]byte("data: {\"modelVersion\":\"gemini-2.5-pro-001\",\"candidates\":[{\"content\":{\"parts\":[{\"thought\":true,\"text\":\"Secret thought\"},{\"text\":\"Unredacted answer\"}]}}],\"usageMetadata\":{\"promptTokenCount\":50,\"cachedContentTokenCount\":10,\"candidatesTokenCount\":12,\"thoughtsTokenCount\":8}}\n\n"))
		c.Writer.Flush()
	})

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse&key=AIzaSuperSecretQueryKey",
		strings.NewReader(`{"systemInstruction":{"parts":[{"text":"Full system instruction"}]},"contents":[{"role":"user","parts":[{"text":"User prompt with literal text"}]}]}`),
	)
	req.Header.Set("Authorization", "Bearer sk-bearer-secret-999")
	req.Header.Set("x-api-key", "sk-ant-secret-888")
	req.Header.Set("Cookie", "session=cookie-secret-777")
	req.Header.Set("X-Management-Key", "mgmt-secret-666")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	if err := rec.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(stored) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(stored))
	}
	serialized, _ := json.Marshal(stored[0])
	blob := string(serialized)
	for _, secret := range []string{"sk-bearer-secret-999", "sk-ant-secret-888", "cookie-secret-777", "mgmt-secret-666", "AIzaSuperSecretQueryKey"} {
		if strings.Contains(blob, secret) {
			t.Fatalf("HTTP auth secret %q leaked into ClickHouse record: %s", secret, blob)
		}
	}
	for _, want := range []string{"Full system instruction", "User prompt with literal text", "Secret thought", "Unredacted answer"} {
		if !strings.Contains(blob, want) {
			t.Fatalf("expected unredacted content %q in record: %s", want, blob)
		}
	}
	if stored[0]["endpoint"] != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
		t.Fatalf("endpoint = %v (must omit query string)", stored[0]["endpoint"])
	}
}

func TestObservabilityIngestAndProjectFilter(t *testing.T) {
	var mu sync.Mutex
	stored := map[string]bool{}
	var inserted []map[string]any
	var projects []string
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sqlText := string(raw)
		mu.Lock()
		defer mu.Unlock()
		if query := r.URL.Query().Get("query"); strings.HasPrefix(query, "INSERT INTO ") {
			dec, errDec := zstd.NewReader(bytes.NewReader(raw))
			if errDec != nil {
				return
			}
			defer dec.Close()
			decoded, _ := io.ReadAll(dec)
			for _, line := range bytes.Split(bytes.TrimSpace(decoded), []byte("\n")) {
				var row map[string]any
				if json.Unmarshal(line, &row) != nil {
					continue
				}
				inserted = append(inserted, row)
				if id, ok := row["request_id"].(string); ok {
					stored[id] = true
				}
			}
			return
		}
		if v := r.URL.Query().Get("param_project"); v != "" {
			projects = append(projects, v)
		}
		switch {
		case strings.Contains(sqlText, "system.parts"):
			_, _ = w.Write([]byte(`{"bytes":"0"}` + "\n"))
		case strings.Contains(sqlText, "SELECT DISTINCT request_id"):
			for id := range stored {
				if strings.Contains(r.URL.Query().Get("param_ids"), "'"+id+"'") {
					_, _ = w.Write([]byte(`{"request_id":"` + id + `"}` + "\n"))
				}
			}
		case strings.Contains(sqlText, "minOrNull(ts)"):
			_, _ = w.Write([]byte(`{"first_live_ts":"2026-11-03 09:30:00.000"}` + "\n"))
		case strings.Contains(sqlText, "GROUP BY project"):
			_, _ = w.Write([]byte(`{"project":"gateway","requests":"1"}` + "\n"))
		}
	}))
	defer ch.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: owner-secret}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = filepath.Join(dir, "auths")
	if err = os.Mkdir(cfg.AuthDir, 0700); err != nil {
		t.Fatal(err)
	}
	obsCfg := observability.DefaultConfig()
	obsCfg.Enabled = true
	obsCfg.ClickHouse.Endpoint = ch.URL
	client, err := observability.NewClient(obsCfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := observability.NewAsyncRecorder(obsCfg, client, observability.WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))
	defer func() { _ = rec.Close(context.Background()) }()
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, path, WithLocalManagementPassword("owner-secret"),
		WithObservabilityRecorder(rec, observability.NewQueryService(client, rec)))
	defer func() { _ = s.Stop(context.Background()) }()

	doReq := func(method, reqPath, body, owner, viewer string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, reqPath, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		if owner != "" {
			r.Header.Set("Authorization", "Bearer "+owner)
		}
		if viewer != "" {
			r.Header.Set("X-Portal-Session", viewer)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d (body=%s)", method, reqPath, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}

	doReq("POST", "/v8/management/portal/users", `{"username":"viewer1","password":"viewer-password"}`, "owner-secret", "", 201)
	var login struct {
		Token string `json:"session_token"`
	}
	loginBody := doReq("POST", "/v8/management/portal/login", `{"username":"viewer1","password":"viewer-password"}`, "", "", 200)
	if err = json.Unmarshal([]byte(loginBody), &login); err != nil || login.Token == "" {
		t.Fatal("failed to parse portal login")
	}

	const ingest = "/v8/management/observability/history/ingest"
	batch := `{"requests":[{"ts":"2026-11-01T08:00:00.000Z","source":"t3_import","request_id":"t3:claude:abc","project":"gateway","input_tokens":10}],` +
		`"quota_samples":[{"ts":"2026-11-01T08:00:00Z","source":"agy_sync","auth_id":"agy-cli","remaining_percent":55,"reset_at":null}]}`

	doReq("POST", ingest, batch, "", "", 401)
	doReq("POST", ingest, batch, "", login.Token, 403)
	doReq("POST", ingest, batch, "owner-secret", login.Token, 403)
	doReq("POST", "/v8/management/portal/observability/history/ingest", batch, "", login.Token, 403)
	mu.Lock()
	if len(inserted) != 0 {
		t.Fatalf("a rejected caller wrote rows: %v", inserted)
	}
	mu.Unlock()

	if body := doReq("POST", ingest, batch, "owner-secret", "", 200); body != `{"inserted_requests":1,"skipped_requests":0,"inserted_quota_samples":1,"skipped_quota_samples":0}` {
		t.Fatalf("first ingest = %s", body)
	}
	if body := doReq("POST", ingest, batch, "owner-secret", "", 200); !strings.Contains(body, `"inserted_requests":0,"skipped_requests":1`) {
		t.Fatalf("repeat ingest = %s", body)
	}
	doReq("POST", ingest, `{"requests":[{"ts":"2026-11-01T08:00:00Z","source":"live"}]}`, "owner-secret", "", 400)
	doReq("POST", ingest, `{"requests":`, "owner-secret", "", 400)
	doReq("POST", ingest, strings.Repeat(" ", 32<<20+1), "owner-secret", "", 413)

	for _, name := range []string{"summary", "sessions", "requests"} {
		mu.Lock()
		projects = nil
		mu.Unlock()
		body := doReq("GET", "/v8/management/observability/history/"+name+"?project=gateway", "", "owner-secret", "", 200)
		if name == "summary" && !strings.Contains(body, `"by_project":[{"project":"gateway","requests":1,`) {
			t.Fatalf("summary = %s", body)
		}
		mu.Lock()
		if len(projects) == 0 || projects[0] != "gateway" {
			t.Fatalf("%s did not forward project: %v", name, projects)
		}
		mu.Unlock()
	}

	if body := doReq("GET", "/v8/management/observability/history/health", "", "owner-secret", "", 200); !strings.Contains(body, `"first_live_ts":"2026-11-03T09:30:00Z"`) {
		t.Fatalf("health = %s", body)
	}
}

func TestObservabilityMiddlewareExtractsBeyondStoredBodyLimit(t *testing.T) {
	mock := &spyRecorder{}
	cfg := observability.DefaultConfig()
	cfg.Enabled = true
	cfg.ClickHouse.MaxBodyBytes = 4096
	cfg.ClickHouse.CaptureBodiesMode = observability.CaptureBodiesAll

	system := "Primary working directory: /Users/dev/Projects/gateway"
	payload, err := json.Marshal(map[string]any{
		"model":    "claude-sonnet-4",
		"messages": []map[string]string{{"role": "user", "content": strings.Repeat("x", 100<<10) + " tail-marker"}},
		"system":   system,
	})
	if err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	enc, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = enc.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err = enc.Close(); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	var upstream []byte
	engine := gin.New()
	engine.Use(middleware.ObservabilityMiddleware(func() (observability.Recorder, observability.Config) {
		return mock, cfg
	}))
	engine.POST("/v1/messages", func(c *gin.Context) {
		upstream, _ = io.ReadAll(c.Request.Body)
		c.Status(http.StatusOK)
	})

	for _, tc := range []struct {
		name, encoding, header, project string
		body                            []byte
	}{
		{name: "plain", project: "gateway", body: payload},
		{name: "zstd with workspace header", encoding: "zstd", header: "from-header", project: "from-header", body: compressed.Bytes()},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(tc.body))
		if tc.encoding != "" {
			req.Header.Set("Content-Encoding", tc.encoding)
		}
		if tc.header != "" {
			req.Header.Set("X-Workspace", tc.header)
		}
		engine.ServeHTTP(httptest.NewRecorder(), req)
		if !bytes.Equal(upstream, tc.body) {
			t.Fatalf("%s: upstream body changed: %d bytes, want %d", tc.name, len(upstream), len(tc.body))
		}
		got := mock.last
		if got.Project != tc.project || got.RequestedModel != "claude-sonnet-4" || got.SystemPrompt != system {
			t.Fatalf("%s: record = project %q model %q system %q", tc.name, got.Project, got.RequestedModel, got.SystemPrompt)
		}
		if !strings.Contains(got.MessagesJSON, "tail-marker") {
			t.Fatalf("%s: messages were truncated to %d bytes", tc.name, len(got.MessagesJSON))
		}
		if len(got.RequestBodyJSON) != 4096 || got.BodyTruncated != 1 {
			t.Fatalf("%s: stored body = %d bytes, truncated = %d", tc.name, len(got.RequestBodyJSON), got.BodyTruncated)
		}
	}
}

func TestObservabilityMiddlewareCaptureBodiesMode(t *testing.T) {
	image := strings.Repeat("QUJD", 1024)
	reqBody := `{"model":"claude-sonnet-4","system":"sys","messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + image + `"}}]}]}`
	respBody := `{"model":"claude-sonnet-4","content":[{"type":"text","text":"answer"}],"echo":"data:image/png;base64,` + image + `"}`

	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		mode   string
		status int
		stored bool
	}{
		{"", http.StatusOK, false}, // default resolves to "errors"
		{"", http.StatusTooManyRequests, true},
		{"", http.StatusInternalServerError, true},
		{observability.CaptureBodiesAll, http.StatusOK, true},
		{observability.CaptureBodiesNone, http.StatusInternalServerError, false},
	} {
		mock := &spyRecorder{}
		cfg := observability.DefaultConfig()
		cfg.Enabled = true
		cfg.ClickHouse.CaptureBodiesMode = tc.mode
		// Small enough that only a stripped body fits without truncation.
		cfg.ClickHouse.MaxBodyBytes = 5000
		engine := gin.New()
		engine.Use(middleware.ObservabilityMiddleware(func() (observability.Recorder, observability.Config) {
			return mock, cfg
		}))
		engine.POST("/v1/messages", func(c *gin.Context) {
			c.Data(tc.status, "application/json", []byte(respBody))
		})
		engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody)))

		got := mock.last
		if got.SystemPrompt != "sys" || got.UserPreview != "hello" || got.ResponseText != "answer" || got.MessagesJSON == "" {
			t.Fatalf("mode %q status %d: extracted content missing: %+v", tc.mode, tc.status, got)
		}
		if got.BodyTruncated != 0 {
			t.Fatalf("mode %q status %d: body_truncated = %d", tc.mode, tc.status, got.BodyTruncated)
		}
		if !tc.stored {
			if got.RequestBodyJSON != "" || got.ResponseBodyJSON != "" {
				t.Fatalf("mode %q status %d: raw bodies were stored", tc.mode, tc.status)
			}
			continue
		}
		for _, body := range []string{got.RequestBodyJSON, got.ResponseBodyJSON} {
			if !strings.Contains(body, "[omitted: image/png, 3 KB base64]") || strings.Contains(body, image) || !json.Valid([]byte(body)) {
				t.Fatalf("mode %q status %d: stored body = %s", tc.mode, tc.status, body)
			}
		}
	}
}

type spyRecorder struct {
	observability.NoopRecorder
	last observability.RequestRecord
}

func (s *spyRecorder) Enabled() bool                               { return true }
func (s *spyRecorder) RecordRequest(r observability.RequestRecord) { s.last = r }

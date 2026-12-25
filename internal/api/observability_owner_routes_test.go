package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// TestOwnerOnlyObservabilityAndLabelRoutes checks that portal viewers can never
// reach the live stream, the storage breakdown or the client labels.
func TestOwnerOnlyObservabilityAndLabelRoutes(t *testing.T) {
	ch := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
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
	rec := observability.NewAsyncRecorder(obsCfg, client)
	defer func() { _ = rec.Close(context.Background()) }()
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, path, WithLocalManagementPassword("owner-secret"),
		WithObservabilityRecorder(rec, observability.NewQueryService(client, rec)))
	defer func() { _ = s.Stop(context.Background()) }()

	do := func(ctx context.Context, method, reqPath, body, owner, viewer string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, reqPath, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		if owner != "" {
			r.Header.Set("Authorization", "Bearer "+owner)
		}
		if viewer != "" {
			r.Header.Set("X-Portal-Session", viewer)
		}
		w := httptest.NewRecorder()
		s.server.Handler.ServeHTTP(w, r)
		return w
	}
	ctx := context.Background()
	if w := do(ctx, "POST", "/v8/management/portal/users", `{"username":"viewer1","password":"viewer-password"}`, "owner-secret", ""); w.Code != 201 {
		t.Fatalf("create viewer = %d %s", w.Code, w.Body)
	}
	var login struct {
		Token string `json:"session_token"`
	}
	w := do(ctx, "POST", "/v8/management/portal/login", `{"username":"viewer1","password":"viewer-password"}`, "", "")
	if err = json.Unmarshal(w.Body.Bytes(), &login); err != nil || login.Token == "" {
		t.Fatalf("viewer login = %d %s", w.Code, w.Body)
	}

	// The owner's stream request is already cancelled, so it returns after the
	// ready frame instead of staying open.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	const labelPath = "/v8/management/client-labels/fd7a:115c:a1e0::1"
	for _, tc := range []struct {
		method, path, body, want string
		ownerCtx                 context.Context
	}{
		{"GET", "/v8/management/observability/history/stream", "", "event: ready\n", cancelled},
		{"GET", "/v8/management/observability/history/storage", "", `"tables":[]`, ctx},
		{"PUT", labelPath, `{"label":"laptop"}`, `{"key":"fd7a:115c:a1e0::1","label":"laptop"}`, ctx},
		{"GET", "/v8/management/client-labels", "", `{"labels":{"fd7a:115c:a1e0::1":"laptop"}}`, ctx},
		{"DELETE", labelPath, "", `{"status":"ok"}`, ctx},
	} {
		if w = do(ctx, tc.method, tc.path, tc.body, "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without credentials = %d, want 401", tc.method, tc.path, w.Code)
		}
		for name, owner := range map[string]string{"viewer": "", "viewer with owner key": "owner-secret"} {
			if w = do(ctx, tc.method, tc.path, tc.body, owner, login.Token); w.Code != http.StatusForbidden {
				t.Errorf("%s %s as %s = %d, want 403", tc.method, tc.path, name, w.Code)
			}
		}
		portalPath := strings.Replace(tc.path, "/v8/management/", "/v8/management/portal/", 1)
		if w = do(ctx, tc.method, portalPath, tc.body, "", login.Token); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as viewer = %d, want 403", tc.method, portalPath, w.Code)
		}
		if w = do(tc.ownerCtx, tc.method, tc.path, tc.body, "owner-secret", ""); w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s %s as owner = %d %s, want 200 with %s", tc.method, tc.path, w.Code, w.Body, tc.want)
		}
	}
}

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestPortalHTTPFlow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if e := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: synthetic-owner}\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg, e := config.LoadConfig(path)
	if e != nil {
		t.Fatal(e)
	}
	cfg.AuthDir = filepath.Join(dir, "auths")
	if e = os.Mkdir(cfg.AuthDir, 0700); e != nil {
		t.Fatal(e)
	}
	manager := coreauth.NewManager(nil, coreauth.NewSessionBalancedSelector("", time.Hour), nil)
	_, e = manager.Register(context.Background(), &coreauth.Auth{ID: "private-file-id", Label: "private@example.test", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "secret-fixture-token", "path": "/secret/path", "id_token": "secret-claim"}, StatusMessage: "raw-provider-secret"})
	if e != nil {
		t.Fatal(e)
	}
	makeServer := func() *Server {
		return NewServer(cfg, manager, nil, path, WithLocalManagementPassword("synthetic-owner"))
	}
	s := makeServer()
	defer func() { _ = s.Stop(context.Background()) }()
	call := func(method, path, body, owner, viewer string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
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
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return w.Body.String()
	}
	var created struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	body := call("POST", "/v8/management/portal/users", `{"username":" Alice ","password":"synthetic-password"}`, "synthetic-owner", "", 201)
	if e = json.Unmarshal([]byte(body), &created); e != nil || created.User.ID == "" {
		t.Fatal("create response")
	}
	login := func() string {
		t.Helper()
		body := call("POST", "/v8/management/portal/login", `{"username":"alice","password":"synthetic-password"}`, "", "", 200)
		var v struct {
			Token string `json:"session_token"`
		}
		if json.Unmarshal([]byte(body), &v) != nil || v.Token == "" {
			t.Fatal("login response")
		}
		return v.Token
	}
	token := login()
	statePath := filepath.Join(dir, ".portal-access-state.json")
	beforeState, e := os.ReadFile(statePath)
	if e != nil {
		t.Fatal(e)
	}
	status := call("GET", "/v8/management/portal/status", "", "", token, 200)
	afterState, e := os.ReadFile(statePath)
	if e != nil || string(beforeState) != string(afterState) {
		t.Fatal("status persisted state")
	}
	for _, secret := range []string{"private-file-id", "private@example.test", "secret-fixture-token", "secret-claim", "/secret/path", "raw-provider-secret"} {
		if strings.Contains(status, secret) {
			t.Fatal("status leaked fixture")
		}
	}
	if !strings.Contains(status, `"label":"Codex account 1"`) {
		t.Fatal("missing safe account")
	}
	var labelList struct {
		Accounts []struct {
			ID     string `json:"id"`
			AuthID string `json:"auth_id"`
		} `json:"accounts"`
	}
	labelsBody := call("GET", "/v8/management/portal/account-labels", "", "synthetic-owner", "", 200)
	if json.Unmarshal([]byte(labelsBody), &labelList) != nil || len(labelList.Accounts) != 1 || labelList.Accounts[0].AuthID != "private-file-id" {
		t.Fatal("owner label list")
	}
	ref := labelList.Accounts[0].ID
	call("PUT", "/v8/management/portal/account-labels/"+ref, `{"label":"Shared account"}`, "synthetic-owner", "", 204)
	status = call("GET", "/v8/management/portal/status", "", "", token, 200)
	if !strings.Contains(status, `"label":"Shared account"`) {
		t.Fatal("alias not visible")
	}
	for _, route := range []struct{ method, path string }{{"GET", "/v8/management/config"}, {"GET", "/v8/management/credentials/download"}, {"POST", "/v8/management/routing/accounts/drain"}, {"GET", "/v0/management/config"}, {"GET", "/v0/resource/plugins/test"}, {"GET", "/v1/models"}, {"POST", "/v1/chat/completions"}, {"GET", "/v8/management/portal/users"}, {"GET", "/v8/management/portal/status/"}, {"GET", "/v8/management/portal/%73tatus"}, {"POST", "/v8/management/portal/status"}} {
		call(route.method, route.path, "", "", token, 403)
	}
	call("GET", "/v8/management/portal/status", "", "synthetic-owner", token, 403)
	call("POST", "/v8/management/portal/login", `{}`, "synthetic-owner", "", 403)
	call("PUT", "/v8/management/portal/users/"+created.User.ID+"/password", `{"password":"new-synthetic-password"}`, "synthetic-owner", "", 204)
	call("GET", "/v8/management/portal/status", "", "", token, 401)
	call("POST", "/v8/management/portal/login", `{"username":"alice","password":"synthetic-password"}`, "", "", 401)
	newLogin := func() string {
		t.Helper()
		body := call("POST", "/v8/management/portal/login", `{"username":"alice","password":"new-synthetic-password"}`, "", "", 200)
		var v struct {
			Token string `json:"session_token"`
		}
		_ = json.Unmarshal([]byte(body), &v)
		return v.Token
	}
	token = newLogin()
	call("POST", "/v8/management/portal/logout", "", "", token, 204)
	call("GET", "/v8/management/portal/session", "", "", token, 401)
	token = newLogin()
	call("PATCH", "/v8/management/portal/users/"+created.User.ID, `{"enabled":false}`, "synthetic-owner", "", 200)
	call("GET", "/v8/management/portal/session", "", "", token, 401)
	call("PATCH", "/v8/management/portal/users/"+created.User.ID, `{"enabled":true}`, "synthetic-owner", "", 200)
	call("GET", "/v8/management/portal/session", "", "", token, 401)
	token = newLogin()
	if e = s.Stop(context.Background()); e != nil {
		t.Fatal(e)
	}
	s = makeServer()
	call("GET", "/v8/management/portal/session", "", "", token, 200)
	call("DELETE", "/v8/management/portal/users/"+created.User.ID, "", "synthetic-owner", "", 204)
	call("GET", "/v8/management/portal/session", "", "", token, 401)
	if e = s.Stop(context.Background()); e != nil {
		t.Fatal(e)
	}
	s = makeServer()
	call("GET", "/v8/management/portal/session", "", "", token, 401)
}

func TestPortalGuardHeaderForms(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		values       []string
		mixed        bool
		deny         bool
	}{{"GET", "/v8/management/portal/status", []string{"x"}, false, false}, {"GET", "/v8/management/portal/status", []string{""}, false, true}, {"GET", "/v8/management/portal/status", []string{"x", "y"}, false, true}, {"GET", "/v8/management/portal/status", []string{"x"}, true, true}, {"OPTIONS", "/v1/models", []string{"x"}, false, false}} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header["X-Portal-Session"] = tc.values
		if tc.mixed {
			r.Header.Set("Authorization", "")
		}
		if got := portalRequestDenied(r); got != tc.deny {
			t.Errorf("%s %s deny=%v", tc.method, tc.path, got)
		}
	}
}

func TestPortalThrottleIndependentOfOwner(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.AuthDir = filepath.Join(dir, "auth")
	if e := os.Mkdir(cfg.AuthDir, 0700); e != nil {
		t.Fatal(e)
	}
	cfg.RemoteManagement.SecretKey = "synthetic-owner"
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, filepath.Join(dir, "config.yaml"), WithLocalManagementPassword("synthetic-owner"))
	defer s.Stop(context.Background())
	request := func(method, path, body, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for i := 0; i < 5; i++ {
		w := request("POST", "/v8/management/portal/login", `{"username":"unknown","password":"synthetic-password"}`, "")
		if w.Code != 401 {
			t.Fatalf("attempt %d status %d", i, w.Code)
		}
	}
	w := request("POST", "/v8/management/portal/login", `{"username":"unknown","password":"synthetic-password"}`, "")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal("throttle not applied")
	}
	w = request("GET", "/v8/management/portal/session", "", "synthetic-owner")
	if w.Code != 200 {
		t.Fatalf("owner affected by viewer failures: %d", w.Code)
	}
}

func TestPortalStoreFailureDoesNotBreakOwnerManagement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if e := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: synthetic-owner}\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, ".portal-access-state.json"), []byte("invalid"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := &config.Config{}
	cfg.AuthDir = filepath.Join(dir, "auth")
	if e := os.Mkdir(cfg.AuthDir, 0700); e != nil {
		t.Fatal(e)
	}
	cfg.RemoteManagement.SecretKey = "synthetic-owner"
	s := NewServer(cfg, coreauth.NewManager(nil, nil, nil), nil, path, WithLocalManagementPassword("synthetic-owner"))
	defer s.Stop(context.Background())
	call := func(path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Authorization", "Bearer synthetic-owner")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if got := call("/v8/management/portal/users"); got != 503 {
		t.Fatalf("portal status %d", got)
	}
	if got := call("/v8/management/config"); got != 200 {
		t.Fatalf("owner management status %d", got)
	}
}

func TestPortalStatusTruncatesAccounts(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.AuthDir = filepath.Join(dir, "auth")
	if e := os.Mkdir(cfg.AuthDir, 0700); e != nil {
		t.Fatal(e)
	}
	cfg.RemoteManagement.SecretKey = "synthetic-owner"
	manager := coreauth.NewManager(nil, nil, nil)
	for i := 0; i < 257; i++ {
		_, e := manager.Register(context.Background(), &coreauth.Auth{ID: fmt.Sprintf("synthetic-%03d", i), Provider: "codex", Status: coreauth.StatusActive})
		if e != nil {
			t.Fatal(e)
		}
	}
	s := NewServer(cfg, manager, nil, filepath.Join(dir, "config.yaml"), WithLocalManagementPassword("synthetic-owner"))
	defer s.Stop(context.Background())
	call := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Authorization", "Bearer synthetic-owner")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if call("/v8/management/portal/users").Code != 200 {
		t.Fatal("state initialization")
	}
	w := call("/v8/management/portal/status")
	var v struct {
		Truncated bool              `json:"truncated"`
		Accounts  []json.RawMessage `json:"accounts"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || !v.Truncated || len(v.Accounts) != 256 {
		t.Fatal("incorrect account bound")
	}
}

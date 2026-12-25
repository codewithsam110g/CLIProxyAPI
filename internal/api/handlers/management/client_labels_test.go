package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func clientLabelsRouter(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/client-labels", h.ListClientLabels)
	r.PUT("/client-labels/:key", h.PutClientLabel)
	r.DELETE("/client-labels/:key", h.DeleteClientLabel)
	return r
}

func doClientLabels(r http.Handler, method, key, body string) (int, string) {
	target := "/client-labels"
	if key != "" {
		target += "/" + url.PathEscape(key)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

func TestClientLabelsCRUDAndPersistence(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{AuthDir: filepath.Join(dir, "auths")}
	r := clientLabelsRouter(NewHandler(cfg, configPath, nil))

	if code, body := doClientLabels(r, "GET", "", ""); code != 200 || body != `{"labels":{}}` {
		t.Fatalf("empty list = %d %s", code, body)
	}
	keys := []string{"100.121.223.88", "ssrk-mac", "fd7a:115c:a1e0::1", "scope:" + strings.Repeat("a", 64), "50%25"}
	for i, key := range keys {
		label := fmt.Sprintf("device %d", i)
		code, body := doClientLabels(r, "PUT", key, `{"label":"  `+label+`  "}`)
		var got struct{ Key, Label string }
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 || got.Key != key || got.Label != label {
			t.Fatalf("PUT %q = %d %s", key, code, body)
		}
	}

	path := filepath.Join(dir, "client-labels.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, want 0600", info.Mode().Perm())
	}

	// A new handler reads what the first one stored.
	r = clientLabelsRouter(NewHandler(cfg, configPath, nil))
	_, body := doClientLabels(r, "GET", "", "")
	var list clientLabelsFile
	if err = json.Unmarshal([]byte(body), &list); err != nil || len(list.Labels) != len(keys) || list.Labels["ssrk-mac"] != "device 1" {
		t.Fatalf("reloaded list = %s", body)
	}

	if code, got := doClientLabels(r, "PUT", "ssrk-mac", `{"label":"   "}`); code != 200 || got != `{"key":"ssrk-mac","label":""}` {
		t.Fatalf("blank label = %d %s", code, got)
	}
	for range 2 { // deleting is idempotent
		if code, got := doClientLabels(r, "DELETE", "100.121.223.88", ""); code != 200 || got != `{"status":"ok"}` {
			t.Fatalf("DELETE = %d %s", code, got)
		}
	}
	var stored clientLabelsFile
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &stored); err != nil || len(stored.Labels) != len(keys)-2 {
		t.Fatalf("stored = %s", raw)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".client-labels-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestClientLabelsValidation(t *testing.T) {
	dir := t.TempDir()
	r := clientLabelsRouter(NewHandler(&config.Config{}, filepath.Join(dir, "config.yaml"), nil))
	for name, tc := range map[string]struct{ key, body string }{
		"blank key":         {" ", `{"label":"x"}`},
		"empty scope":       {"scope:", `{"label":"x"}`},
		"long key":          {strings.Repeat("k", 129), `{"label":"x"}`},
		"control key":       {"a\nb", `{"label":"x"}`},
		"traversal key":     {"..", `{"label":"x"}`},
		"backslash key":     {`a\b`, `{"label":"x"}`},
		"long label":        {"host", `{"label":"` + strings.Repeat("é", 65) + `"}`},
		"control label":     {"host", `{"label":"a\u0007b"}`},
		"missing label":     {"host", `{}`},
		"non-string label":  {"host", `{"label":5}`},
		"malformed body":    {"host", `{"label":`},
		"oversized payload": {"host", `{"label":"` + strings.Repeat("x", 5000) + `"}`},
	} {
		if code, body := doClientLabels(r, "PUT", tc.key, tc.body); code != 400 {
			t.Errorf("%s: %d %s, want 400", name, code, body)
		}
	}
	if code, _ := doClientLabels(r, "PUT", "a/b", `{"label":"x"}`); code != 404 {
		t.Errorf("an encoded slash must not reach the handler: %d", code)
	}
	if code, _ := doClientLabels(r, "PUT", "host", `{"label":"`+strings.Repeat("é", 64)+`"}`); code != 200 {
		t.Errorf("a 64 character label must be accepted: %d", code)
	}
}

func TestClientLabelStoreLimitsAndFailures(t *testing.T) {
	store := newClientLabelStore("", t.TempDir())
	labels := make(map[string]string, maxClientLabels)
	for i := range maxClientLabels {
		labels[fmt.Sprintf("host-%d", i)] = "x"
	}
	if err := store.writeLocked(labels); err != nil {
		t.Fatal(err)
	}
	if err := store.Set("one-more", "x"); err == nil {
		t.Fatal("entry over the limit was accepted")
	}
	if err := store.Set("host-0", "renamed"); err != nil {
		t.Fatalf("renaming at the limit: %v", err)
	}

	// A damaged file is reported and never overwritten.
	broken := newClientLabelStore("", t.TempDir())
	if err := os.WriteFile(broken.path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := broken.Set("host", "x"); err == nil {
		t.Fatal("wrote over an unreadable file")
	}
	if raw, _ := os.ReadFile(broken.path); string(raw) != "{broken" {
		t.Fatalf("damaged file was replaced: %s", raw)
	}
	if err := newClientLabelStore("", "").Set("host", "x"); err == nil {
		t.Fatal("a store without a directory must fail")
	}
}

func TestClientLabelStoreConcurrentWrites(t *testing.T) {
	store := newClientLabelStore("", t.TempDir())
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if err := store.Set(fmt.Sprintf("host-%d", i), "x"); err != nil {
				t.Error(err)
			}
			if _, err := store.List(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	reloaded, err := (&clientLabelStore{path: store.path}).List()
	if err != nil || len(reloaded) != 16 {
		t.Fatalf("persisted %d labels, err %v", len(reloaded), err)
	}
}

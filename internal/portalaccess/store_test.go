//go:build darwin || linux

package portalaccess

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixture(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	auth := filepath.Join(dir, "auth")
	if e := os.Mkdir(auth, 0700); e != nil {
		t.Fatal(e)
	}
	s := New(filepath.Join(dir, "config.yaml"), auth)
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}
func TestStoreRevocationExpiryAndRestart(t *testing.T) {
	s, dir := fixture(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	u, e := s.Create(" Alice ", "synthetic-password")
	if e != nil {
		t.Fatal(e)
	}
	token, _, _, e := s.Login("alice", "synthetic-password")
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dir, ".portal-access-state.json"))
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(string(b), token) || strings.Contains(string(b), "synthetic-password") {
		t.Fatal("credential stored in plaintext")
	}
	other := New(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "auth"))
	if _, e = other.List(); !errors.Is(e, ErrUnavailable) {
		t.Fatal("second owner acquired lock")
	}
	_ = other.Close()
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s = New(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "auth"))
	defer s.Close()
	s.now = func() time.Time { return now }
	if _, _, e = s.Session(token); e != nil {
		t.Fatal(e)
	}
	now = now.Add(8 * time.Hour)
	if _, _, e = s.Session(token); !errors.Is(e, ErrAuthentication) {
		t.Fatal("expiry not enforced")
	}
	token, _, _, e = s.Login("alice", "synthetic-password")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Enable(u.ID, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Enable(u.ID, true); e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.Session(token); !errors.Is(e, ErrAuthentication) {
		t.Fatal("disabled session resurrected")
	}
}
func TestResetRacingLoginCannotIssueSession(t *testing.T) {
	s, _ := fixture(t)
	u, e := s.Create("alice", "synthetic-password")
	if e != nil {
		t.Fatal(e)
	}
	ready := make(chan struct{})
	resume := make(chan struct{})
	s.afterVerify = func() { close(ready); <-resume }
	done := make(chan error, 1)
	go func() { _, _, _, e := s.Login("alice", "synthetic-password"); done <- e }()
	<-ready
	if e = s.Reset(u.ID, "replacement-password"); e != nil {
		t.Fatal(e)
	}
	close(resume)
	if e = <-done; !errors.Is(e, ErrAuthentication) {
		t.Fatalf("racing login: %v", e)
	}
}
func TestConcurrentSessionLimit(t *testing.T) {
	s, _ := fixture(t)
	if _, e := s.Create("alice", "synthetic-password"); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _, e := s.Login("alice", "synthetic-password"); results <- e }()
	}
	wg.Wait()
	close(results)
	ok := 0
	for e := range results {
		if e == nil {
			ok++
		} else if !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
	}
	if ok != 16 {
		t.Fatalf("issued %d sessions", ok)
	}
}
func TestStoreFailsClosedOnWritesAndUnsafeFiles(t *testing.T) {
	t.Run("ambiguous write", func(t *testing.T) {
		s, dir := fixture(t)
		u, e := s.Create("alice", "synthetic-password")
		if e != nil {
			t.Fatal(e)
		}
		token, _, _, e := s.Login("alice", "synthetic-password")
		if e != nil {
			t.Fatal(e)
		}
		s.write = func(path string, b []byte) error {
			if e := writeProtected(path, b); e != nil {
				return e
			}
			return errors.New("synthetic sync failure")
		}
		if e = s.Reset(u.ID, "replacement-password"); !errors.Is(e, ErrUnavailable) {
			t.Fatal("write fault accepted")
		}
		if _, _, e = s.Session(token); !errors.Is(e, ErrUnavailable) {
			t.Fatal("store did not fail closed")
		}
		_ = s.Close()
		s2 := New(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "auth"))
		defer s2.Close()
		if _, _, e = s2.Session(token); !errors.Is(e, ErrAuthentication) {
			t.Fatal("old token resurrected")
		}
	})
	t.Run("pending marker", func(t *testing.T) {
		s, dir := fixture(t)
		if _, e := s.List(); e != nil {
			t.Fatal(e)
		}
		_ = s.Close()
		if e := os.WriteFile(filepath.Join(dir, ".portal-access-state.json.pending"), nil, 0600); e != nil {
			t.Fatal(e)
		}
		s2 := New(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "auth"))
		defer s2.Close()
		if _, e := s2.List(); !errors.Is(e, ErrUnavailable) {
			t.Fatal("pending mutation accepted")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		s, dir := fixture(t)
		if e := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, ".portal-access-state.json")); e != nil {
			t.Fatal(e)
		}
		if _, e := s.List(); !errors.Is(e, ErrUnavailable) {
			t.Fatal("symlink accepted")
		}
	})
	t.Run("auth directory", func(t *testing.T) {
		dir := t.TempDir()
		s := New(filepath.Join(dir, "config"), dir)
		defer s.Close()
		if _, e := s.List(); !errors.Is(e, ErrUnavailable) {
			t.Fatal("store placed in auth directory")
		}
	})
}
func TestAuthDirReloadFailsClosed(t *testing.T) {
	s, _ := fixture(t)
	if _, e := s.List(); e != nil {
		t.Fatal(e)
	}
	s.UpdateAuthDir("another-directory")
	if _, e := s.List(); !errors.Is(e, ErrUnavailable) {
		t.Fatal("reload remained available")
	}
}

func TestCorruptAndOversizedStore(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{{"corrupt", []byte(`{"version":1}`)}, {"oversized", make([]byte, maxBytes+1)}} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := fixture(t)
			if e := os.WriteFile(filepath.Join(dir, ".portal-access-state.json"), tc.data, 0600); e != nil {
				t.Fatal(e)
			}
			if _, e := s.List(); !errors.Is(e, ErrUnavailable) {
				t.Fatal("bad state accepted")
			}
		})
	}
}
func TestStatusReferencesDoNotCreateState(t *testing.T) {
	s, dir := fixture(t)
	if _, _, e := s.References([]string{"synthetic"}); !errors.Is(e, ErrUnavailable) {
		t.Fatal("missing state accepted")
	}
	if _, e := os.Stat(filepath.Join(dir, ".portal-access-state.json")); !os.IsNotExist(e) {
		t.Fatal("status created state")
	}
}

func TestUnknownAuthDirectoryFailsClosed(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "config.yaml"), "")
	defer s.Close()
	if _, err := s.List(); !errors.Is(err, ErrUnavailable) {
		t.Fatal("unknown auth directory accepted")
	}
}

func TestRunningStoreDetectsExternalReplacement(t *testing.T) {
	for _, target := range []string{".portal-access-state.json", ".portal-access-state.json.lock"} {
		t.Run(target, func(t *testing.T) {
			s, dir := fixture(t)
			if _, e := s.Create("alice", "synthetic-password"); e != nil {
				t.Fatal(e)
			}
			if e := os.Remove(filepath.Join(dir, target)); e != nil {
				t.Fatal(e)
			}
			if e := os.WriteFile(filepath.Join(dir, target), []byte("replacement"), 0600); e != nil {
				t.Fatal(e)
			}
			if _, e := s.List(); !errors.Is(e, ErrUnavailable) {
				t.Fatal("replacement not detected")
			}
		})
	}
}

package auth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestPortalAccountsDoesNotReconcileQuota(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "routing.json")
	sel := NewSessionBalancedSelector(path, time.Hour)
	defer sel.Stop()
	m := NewManager(nil, sel, nil)
	a := &Auth{ID: "synthetic-id", Provider: "codex", Status: StatusActive, Quota: remainingObservation(now, "codex", 1, 50)}
	if _, e := m.Register(context.Background(), a); e != nil {
		t.Fatal(e)
	}
	sel.mu.Lock()
	before, _ := json.Marshal(sel.state)
	sel.mu.Unlock()
	_, statBefore := os.Stat(path)
	rows, ok := m.PortalAccounts(now)
	if !ok || len(rows) != 1 || len(rows[0].Windows) != 2 || rows[0].Windows[0].Freshness != "fresh" || rows[0].Windows[0].RemainingPercent == nil {
		t.Fatal("unexpected fresh snapshot")
	}
	sel.mu.Lock()
	after, _ := json.Marshal(sel.state)
	sel.mu.Unlock()
	_, statAfter := os.Stat(path)
	if !reflect.DeepEqual(before, after) || (os.IsNotExist(statBefore) != os.IsNotExist(statAfter)) {
		t.Fatal("portal read changed routing state")
	}
	rows, ok = m.PortalAccounts(now.Add(6 * time.Minute))
	if !ok || rows[0].Windows[0].Freshness != "stale" || rows[0].Windows[0].RemainingPercent != nil {
		t.Fatal("stale snapshot misrepresented")
	}
}
func TestPortalAccountsRoundRobinObservations(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	_, e := m.Register(context.Background(), &Auth{ID: "id", Provider: "codex", Status: StatusActive, Quota: remainingObservation(now, "codex", 25, 50)})
	if e != nil {
		t.Fatal(e)
	}
	rows, ok := m.PortalAccounts(now)
	if !ok || len(rows) != 1 || len(rows[0].Windows) != 2 {
		t.Fatal("missing passive quota windows")
	}
}

func TestPortalUnknownWindowDoesNotInheritUnrelatedObservation(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	_, err := m.Register(context.Background(), &Auth{ID: "id", Provider: "codex", Status: StatusActive, Quota: QuotaState{ObservedAt: now, Signals: map[string]string{"unrelated": "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := m.PortalAccounts(now)
	if !ok || len(rows) != 1 || len(rows[0].Windows) == 0 {
		t.Fatal("missing unknown windows")
	}
	for _, w := range rows[0].Windows {
		if w.Freshness != "unknown" || w.ObservedAt != nil || w.RemainingPercent != nil {
			t.Fatal("unrelated observation reported for window")
		}
	}
}

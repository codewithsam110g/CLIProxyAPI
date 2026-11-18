package auth

import (
	"sort"
	"strings"
	"time"
)

// PortalAccount is an internal projection; ID and AdminLabel must never be sent to viewers.
type PortalAccount struct {
	ID, AdminLabel, Provider, Availability string
	Windows                                []PortalWindow
}
type PortalWindow struct {
	Kind             string     `json:"kind"`
	RemainingPercent *float64   `json:"remaining_percent"`
	ResetsAt         *time.Time `json:"resets_at"`
	ObservedAt       *time.Time `json:"observed_at"`
	Freshness        string     `json:"freshness"`
}

// PortalAccounts observes owned account state without reconciliation, I/O, or mutation.
func (m *Manager) PortalAccounts(now time.Time) ([]PortalAccount, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	accounts := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		if a != nil {
			accounts = append(accounts, a.Clone())
		}
	}
	selector := m.selector
	m.mu.RUnlock()
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ID < accounts[j].ID })
	s, _ := selector.(*SessionBalancedSelector)
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopped || s.loadErr != nil || s.storeErr != nil {
			return nil, false
		}
	}
	windowSelector := s
	if windowSelector == nil {
		windowSelector = &SessionBalancedSelector{state: balancedState{QuotaStops: map[string]map[string]sessionQuotaStop{}}, reserves: DefaultSessionQuotaReserves()}
	}
	out := make([]PortalAccount, 0, len(accounts))
	for _, a := range accounts {
		p := strings.ToLower(strings.TrimSpace(a.Provider))
		if p != "claude" && p != "codex" && p != "gemini" {
			p = "other"
		}
		availability := "unknown"
		switch {
		case a.Disabled || a.Status == StatusDisabled:
			availability = "disabled"
		case s != nil && s.state.Draining[a.ID]:
			availability = "draining"
		case s != nil && s.quotaExhausted(a.ID):
			availability = "quota_exhausted"
		case a.Quota.Exceeded:
			availability = "quota_exhausted"
		case a.Unavailable && !a.NextRetryAfter.IsZero() && now.Before(a.NextRetryAfter):
			availability = "cooling"
		case a.Unavailable:
			availability = "unavailable"
		case a.Status == StatusActive:
			availability = "ready"
		}
		row := PortalAccount{ID: a.ID, AdminLabel: a.Label, Provider: p, Availability: availability, Windows: []PortalWindow{}}
		{
			observations := quotaWindowObservations(a)
			for _, w := range windowSelector.accountWindows(a, now) {
				if w.Label == "monthly" {
					continue
				}
				kind := "session"
				if w.Kind == "long" {
					kind = "weekly"
				}
				freshness := "unknown"
				var observed *time.Time
				observedWindow := false
				for _, spec := range quotaWindowSpecs {
					observation, exists := observations[spec.key]
					if spec.provider == p && exists && observation.Long == (w.Kind == "long") && observation.Window == w.Label {
						observedWindow = true
						break
					}
				}
				if observedWindow && !a.Quota.ObservedAt.IsZero() {
					t := a.Quota.ObservedAt.UTC()
					observed = &t
					freshness = "stale"
					if !t.After(now.Add(time.Minute)) && now.Sub(t) <= 5*time.Minute {
						freshness = "fresh"
					}
				}
				var reset *time.Time
				if t, e := time.Parse(time.RFC3339, w.ResetAt); e == nil {
					reset = &t
				}
				row.Windows = append(row.Windows, PortalWindow{Kind: kind, RemainingPercent: w.RemainingPercent, ResetsAt: reset, ObservedAt: observed, Freshness: freshness})
			}
		}
		out = append(out, row)
	}
	return out, true
}

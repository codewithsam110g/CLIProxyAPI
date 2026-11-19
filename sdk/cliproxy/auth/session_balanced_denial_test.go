package auth

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestQF01QuotaWindowsAndExclusions(t *testing.T) {
	now := time.Unix(1900000000, 0)
	for _, provider := range []string{"claude", "codex"} {
		for _, tc := range []struct {
			name           string
			resetA, resetB [2]int
			stale          bool
			blocked        bool
			want           int
			hint           string
		}{
			// The hint is the soonest known reset: an account recovers when its
			// latest exhausted window resets, and accounts without a known reset
			// do not hide the others' known resets.
			{name: "all windows and alternatives", resetA: [2]int{10, 30}, resetB: [2]int{20, 25}, want: 429, hint: "25"},
			{name: "unknown window", resetA: [2]int{10, 0}, resetB: [2]int{20, 25}, want: 429, hint: "25"},
			// A future reset stays valid after its observation ages.
			{name: "stale observation", resetA: [2]int{10, 30}, resetB: [2]int{20, 25}, stale: true, want: 429, hint: "25"},
			// Still a capacity failure, not quota exhaustion; the block without a
			// known end is skipped and the other account's reset is the hint.
			{name: "unrelated availability block", resetA: [2]int{10, 30}, resetB: [2]int{20, 25}, blocked: true, want: 503, hint: "30"},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				s := NewSessionBalancedSelector("", time.Hour)
				defer s.Stop()
				s.now = func() time.Time { return now }
				pool := balancedPool()
				for i, a := range pool {
					a.Provider = provider
					observed := now
					if tc.stale {
						observed = now.Add(-6 * time.Minute)
					}
					used := "100"
					if provider == "claude" {
						used = "1"
					}
					a.Quota = reserveObservation(observed, provider, used, used)
					specs := []quotaWindowSpec{}
					for _, spec := range quotaWindowSpecs {
						if spec.provider == provider {
							specs = append(specs, spec)
						}
					}
					offsets := tc.resetA
					if i == 1 {
						offsets = tc.resetB
					}
					for j, seconds := range offsets {
						if seconds > 0 {
							a.Quota.Signals[specs[j].reset] = strconv.FormatInt(now.Add(time.Duration(seconds)*time.Second).Unix(), 10)
						}
					}
				}
				s.accounts = func() []*Auth { return pool }
				evidence := []balancedCandidateEvidence{{id: pool[0].ID, provider: provider, positiveWeight: true}, {id: pool[1].ID, provider: provider, positiveWeight: true, blocked: tc.blocked}}
				ctx := context.WithValue(context.Background(), balancedEvidenceKey{}, evidence)
				_, err := s.Pick(ctx, provider, "model", balancedOptions("scope", "session"), pool)
				if statusCodeFromError(err) != tc.want {
					t.Fatalf("status=%d err=%v", statusCodeFromError(err), err)
				}
				if got := SafeResponseHeaders(fmt.Errorf("wrapped: %w", err)).Get("Retry-After"); got != tc.hint {
					t.Fatalf("Retry-After=%q want %q", got, tc.hint)
				}
			})
		}
	}
}

func TestQF01FilteredCredentialQuotaAndTransientCooldown(t *testing.T) {
	for _, quota := range []bool{true, false} {
		t.Run(strconv.FormatBool(quota), func(t *testing.T) {
			_, m, pool, e := newReserveTestManager(t)
			for _, a := range pool {
				if quota {
					a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: time.Now().Add(time.Hour)}
				} else {
					a.Unavailable = true
					a.NextRetryAfter = time.Now().Add(time.Hour)
				}
				if _, err := m.Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "filtered"))
			want := http.StatusServiceUnavailable
			if quota {
				want = http.StatusTooManyRequests
			}
			if statusCodeFromError(err) != want {
				t.Fatalf("status=%d err=%v", statusCodeFromError(err), err)
			}
			if len(e.attempts) != 0 {
				t.Fatalf("unexpected attempts %v", e.attempts)
			}
		})
	}
}

func TestQF01FilteredCredentialQuotaUnknownReset(t *testing.T) {
	_, m, pool, _ := newReserveTestManager(t)
	for _, a := range pool {
		a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota"}
		if _, err := m.Update(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "unknown"))
	if !IsSessionQuotaExhausted(err) || SafeResponseHeaders(err).Get("Retry-After") != "" {
		t.Fatalf("unknown reset: %v", err)
	}
}

func TestQF01SelectionBoundaries(t *testing.T) {
	t.Run("single provider filtered and reconnect", func(t *testing.T) {
		s, m, pool, _ := newReserveTestManager(t)
		seedReserveSession(t, s, pool, "codex", "legacy")
		for _, a := range pool {
			a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: time.Now().Add(time.Hour)}
			if _, err := m.Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
		}
		o := balancedOptions("caller", "legacy")
		_, _, err := m.pickNextLegacy(context.Background(), "codex", "reserve-model", o, nil)
		if !IsSessionQuotaExhausted(err) {
			t.Fatalf("single selection: %v", err)
		}
		o.OriginalRequest = []byte(`{"previous_response_id":"prior"}`)
		_, _, err = m.pickNextLegacy(context.Background(), "codex", "reserve-model", o, nil)
		if !IsSessionReconnectRequired(err) {
			t.Fatalf("continuation: %v", err)
		}
	})
	t.Run("no candidates", func(t *testing.T) {
		s := NewSessionBalancedSelector("", time.Hour)
		defer s.Stop()
		_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "empty"), nil)
		if IsSessionQuotaExhausted(err) || statusCodeFromError(err) != 503 {
			t.Fatalf("no candidates: %v", err)
		}
	})
	t.Run("binding table full", func(t *testing.T) {
		s := NewSessionBalancedSelector("", time.Hour)
		defer s.Stop()
		now := time.Now()
		s.now = func() time.Time { return now }
		for i := 0; i < 4096; i++ {
			id := fmt.Sprint(i)
			s.state.Sessions[id] = &SessionBinding{ID: id, ExpiresAt: now.Add(time.Hour)}
		}
		_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "full"), balancedPool())
		if IsSessionQuotaExhausted(err) || statusCodeFromError(err) != 503 {
			t.Fatalf("full: %v", err)
		}
	})
}

func TestQF01MixedUnavailabilityAndEligibleReplacement(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		t.Run(strconv.FormatBool(blocked), func(t *testing.T) {
			_, m, pool, e := newReserveTestManager(t)
			pool[0].Quota = reserveObservation(time.Now(), "codex", "100", "100")
			if blocked {
				pool[1].Unavailable = true
				pool[1].NextRetryAfter = time.Now().Add(time.Hour)
				pool[1].LastError = &Error{HTTPStatus: 503, Message: "synthetic outage"}
			}
			for _, a := range pool {
				if _, err := m.Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "mixed"))
			if blocked {
				if statusCodeFromError(err) != 503 || IsSessionQuotaExhausted(err) {
					t.Fatalf("mixed: %v", err)
				}
				if len(e.attempts) != 0 {
					t.Fatalf("attempts: %v", e.attempts)
				}
			} else if err != nil || len(e.attempts) != 1 || e.attempts[0] != "b" {
				t.Fatalf("replacement err=%v attempts=%v", err, e.attempts)
			}
		})
	}
}

func TestQF01RetryAfterDoesNotWaitForSoftReserve(t *testing.T) {
	now := time.Unix(1900000000, 0)
	s := NewSessionBalancedSelector("", time.Hour)
	defer s.Stop()
	s.now = func() time.Time { return now }
	pool := balancedPool()
	for _, a := range pool {
		a.Quota = reserveObservation(now, "codex", "100", "99")
		a.Quota.Signals["x-codex-primary-reset-at"] = strconv.FormatInt(now.Add(20*time.Second).Unix(), 10)
	}
	_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "soft"), pool)
	if !IsSessionQuotaExhausted(err) || SafeResponseHeaders(err).Get("Retry-After") != "20" {
		t.Fatalf("error=%v hint=%q", err, SafeResponseHeaders(err).Get("Retry-After"))
	}
}

func TestQF01ConfirmedQuotaResetProvenance(t *testing.T) {
	now := time.Unix(1900000000, 0)
	for _, trusted := range []bool{true, false} {
		t.Run(strconv.FormatBool(trusted), func(t *testing.T) {
			s := NewSessionBalancedSelector("", time.Hour)
			defer s.Stop()
			s.now = func() time.Time { return now }
			pool := balancedPool()[:1]
			if trusted {
				d := 30 * time.Second
				s.recordConfirmedQuotaStop(Result{AuthID: pool[0].ID, RetryAfter: &d, CredentialScope: true})
			} else {
				pool[0].Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(30 * time.Second)}
			}
			_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "confirmed"), pool)
			want := ""
			if trusted {
				want = "30"
			}
			if !IsSessionQuotaExhausted(err) || SafeResponseHeaders(err).Get("Retry-After") != want {
				t.Fatalf("error=%v hint=%q want=%q", err, SafeResponseHeaders(err).Get("Retry-After"), want)
			}
		})
	}
}

func TestQF01LegacyTextOnlyStopDoesNotProveQuota(t *testing.T) {
	now := time.Unix(1900000000, 0)
	s := NewSessionBalancedSelector("", time.Hour)
	defer s.Stop()
	s.now = func() time.Time { return now }
	pool := balancedPool()[:1]
	s.recordConfirmedQuotaStop(Result{AuthID: pool[0].ID, Error: &Error{HTTPStatus: 429, Message: "usage_limit_reached"}})
	_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "legacy-stop"), pool)
	if IsSessionQuotaExhausted(err) || statusCodeFromError(err) != 503 {
		t.Fatalf("legacy untyped stop: %v", err)
	}
}

func TestQF01EvidenceFollowsCredentialPolicyAndTriedAttempts(t *testing.T) {
	t.Run("credential kind", func(t *testing.T) {
		_, m, pool, _ := newReserveTestManager(t)
		pool[0].Attributes = map[string]string{AttributeAuthKind: AuthKindOAuth}
		pool[0].Quota = reserveObservation(time.Now(), "codex", "100", "100")
		pool[1].Attributes = map[string]string{AttributeAuthKind: AuthKindAPIKey}
		for _, a := range pool {
			if _, err := m.Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
		}
		for _, mixed := range []bool{false, true} {
			ctx := withRequiredAuthKind(context.Background(), AuthKindOAuth)
			opts := balancedOptions("caller", fmt.Sprintf("policy-%v", mixed))
			var err error
			if mixed {
				_, _, _, err = m.pickNextMixedLegacy(ctx, []string{"codex"}, "reserve-model", opts, nil)
			} else {
				_, _, err = m.pickNextLegacy(ctx, "codex", "reserve-model", opts, nil)
			}
			if !IsSessionQuotaExhausted(err) {
				t.Fatalf("mixed=%v err=%v", mixed, err)
			}
			ctx = withRequiredAuthKind(context.Background(), AuthKindAPIKey)
			opts = balancedOptions("caller", fmt.Sprintf("api-%v", mixed))
			var selected *Auth
			if mixed {
				selected, _, _, err = m.pickNextMixedLegacy(ctx, []string{"codex"}, "reserve-model", opts, nil)
			} else {
				selected, _, err = m.pickNextLegacy(ctx, "codex", "reserve-model", opts, nil)
			}
			if err != nil || selected.ID != "b" {
				t.Fatalf("mixed=%v selected=%v err=%v", mixed, selected, err)
			}
		}
	})
	t.Run("attempt error remains authoritative", func(t *testing.T) {
		_, m, pool, e := newReserveTestManager(t)
		e.failure = &Error{HTTPStatus: 503, Message: "synthetic transport failure"}
		pool[1].Quota = reserveObservation(time.Now(), "codex", "100", "100")
		if _, err := m.Update(context.Background(), pool[1]); err != nil {
			t.Fatal(err)
		}
		_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "attempt"))
		if statusCodeFromError(err) != 503 || IsSessionQuotaExhausted(err) || len(e.attempts) != 1 || e.attempts[0] != "a" {
			t.Fatalf("err=%v attempts=%v", err, e.attempts)
		}
	})
}

func TestQF01RetryAfterRoundingAndOverflow(t *testing.T) {
	now := time.Unix(1900000000, 0)
	for _, tc := range []struct {
		name  string
		reset time.Time
		want  string
	}{{"round up", now.Add(1500 * time.Millisecond), "2"}, {"overflow", now.AddDate(500, 0, 0), ""}} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSessionBalancedSelector("", time.Hour)
			defer s.Stop()
			s.now = func() time.Time { return now }
			pool := balancedPool()[:1]
			s.state.QuotaStops = make(map[string]map[string]sessionQuotaStop)
			s.state.QuotaStops[pool[0].ID] = map[string]sessionQuotaStop{"x-codex-primary-used-percent": {RemainingPercent: 0, ObservedAt: now, ResetAt: tc.reset, Reason: "synthetic"}}
			_, err := s.Pick(context.Background(), "codex", "model", balancedOptions("caller", "rounding"), pool)
			if !IsSessionQuotaExhausted(err) || SafeResponseHeaders(err).Get("Retry-After") != tc.want {
				t.Fatalf("err=%v hint=%q want=%q", err, SafeResponseHeaders(err).Get("Retry-After"), tc.want)
			}
		})
	}
}

func TestQF01CredentialQuotaPropagationThroughManager(t *testing.T) {
	_, m, pool, e := newReserveTestManager(t)
	retry := time.Hour
	for _, a := range pool {
		m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "codex", Model: "reserve-model", RouteModel: "reserve-model", Error: &Error{HTTPStatus: 429, Message: "synthetic quota"}, CredentialScope: true, RetryAfter: &retry})
	}
	_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "propagated"))
	if !IsSessionQuotaExhausted(err) || len(e.attempts) != 0 {
		t.Fatalf("err=%v attempts=%v", err, e.attempts)
	}
}

func TestQF01CredentialQuotaWithIndependentModelFailure(t *testing.T) {
	_, m, pool, e := newReserveTestManager(t)
	retry := time.Hour
	for _, a := range pool {
		m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "codex", Model: "reserve-model", RouteModel: "reserve-model", Error: &Error{HTTPStatus: 503, Message: "synthetic unrelated outage"}, RetryAfter: &retry})
		m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "codex", Model: "reserve-model", RouteModel: "reserve-model", Error: &Error{HTTPStatus: 429, Message: "synthetic quota"}, CredentialScope: true, RetryAfter: &retry})
	}
	_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "independent"))
	if IsSessionQuotaExhausted(err) || statusCodeFromError(err) != 503 || len(e.attempts) != 0 {
		t.Fatalf("err=%v attempts=%v", err, e.attempts)
	}
}

func TestQF01CredentialQuotaDoesNotHideDisabledModel(t *testing.T) {
	_, m, pool, _ := newReserveTestManager(t)
	retry := time.Hour
	for _, a := range pool {
		m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "codex", Model: "reserve-model", RouteModel: "reserve-model", Error: &Error{HTTPStatus: 429, Message: "synthetic quota"}, CredentialScope: true, RetryAfter: &retry})
		_, found, err := m.Modify(context.Background(), a.ID, 0, func(current *Auth) error { current.ModelStates["reserve-model"].Status = StatusDisabled; return nil })
		if err != nil || !found {
			t.Fatalf("modify found=%v err=%v", found, err)
		}
	}
	_, err := m.Execute(context.Background(), []string{"codex"}, executor.Request{Model: "reserve-model"}, balancedOptions("caller", "disabled-model"))
	if IsSessionQuotaExhausted(err) || statusCodeFromError(err) != 503 {
		t.Fatalf("disabled model: %v", err)
	}
}

// A Claude 429 that the executor classified as model-scoped (for example a
// Fable-only weekly rejection without 5h headers) must neither stop the account
// nor migrate its sessions, even when the message mentions a weekly limit.
// A credential-scoped Claude 429 still confirms account quota exhaustion.
func TestSessionBalancedClaudeModelScoped429KeepsAccount(t *testing.T) {
	pool := []*Auth{{ID: "a", Provider: "claude"}, {ID: "b", Provider: "claude"}}
	pick := func(t *testing.T, s *SessionBalancedSelector, o executor.Options) *Auth {
		t.Helper()
		a, err := s.Pick(context.Background(), "claude", "claude-opus-5-5", o, pool)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	modelScoped := &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"type":"error","error":{"type":"rate_limit_error","message":"You have reached your weekly limit for Claude Fable 5.2."}}`}

	t.Run("model scoped", func(t *testing.T) {
		s := NewSessionBalancedSelector("", time.Hour)
		defer s.Stop()
		s.accounts = func() []*Auth { return pool }
		o := balancedOptions("caller", "s")
		first := pick(t, s, o)
		s.OnResult(Result{AuthID: first.ID, Provider: "claude", Model: "claude-fable-5-2", Error: modelScoped, Options: o})
		if stops := s.state.QuotaStops[first.ID]; len(stops) != 0 {
			t.Fatalf("model-scoped 429 recorded account stops: %+v", stops)
		}
		if s.confirmedQuotaExhausted(first.ID, "claude") {
			t.Fatal("model-scoped 429 confirmed account exhaustion")
		}
		if got := pick(t, s, balancedOptions("caller", "s")); got.ID != first.ID {
			t.Fatalf("model-scoped 429 moved the session from %s to %s", first.ID, got.ID)
		}
	})

	t.Run("credential scoped", func(t *testing.T) {
		s := NewSessionBalancedSelector("", time.Hour)
		defer s.Stop()
		s.accounts = func() []*Auth { return pool }
		o := balancedOptions("caller", "s")
		first := pick(t, s, o)
		s.OnResult(Result{AuthID: first.ID, Provider: "claude", Model: "claude-opus-5-5", Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}, CredentialScope: true, Options: o})
		if !s.confirmedQuotaExhausted(first.ID, "claude") {
			t.Fatal("credential-scoped Claude 429 did not confirm account exhaustion")
		}
		if got := pick(t, s, balancedOptions("caller", "s")); got.ID == first.ID {
			t.Fatal("credential-scoped Claude 429 did not migrate the session")
		}
	})
}

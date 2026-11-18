package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// sessionQuotaDenial retains the public Error layout and exposes only a safe,
// locally derived recovery hint. It has no upstream body or account identity.
type sessionQuotaDenial struct {
	base       *Error
	retryAfter time.Duration
}

func (e *sessionQuotaDenial) Error() string        { return e.base.Error() }
func (e *sessionQuotaDenial) Unwrap() error        { return e.base }
func (e *sessionQuotaDenial) StatusCode() int      { return e.base.StatusCode() }
func (e *sessionQuotaDenial) Headers() http.Header { return safeRetryAfterHeader(e.retryAfter) }

// IsSessionQuotaExhausted recognizes the local, confirmed usage-window denial.
func IsSessionQuotaExhausted(err error) bool {
	var quota *sessionQuotaDenial
	return errors.As(err, &quota) && quota != nil
}

// confirmedQuotaExhausted uses numeric windows or credential-scoped evidence.
// Legacy stops created from text continue to govern routing but cannot alone
// establish a client-facing quota classification.
func (s *SessionBalancedSelector) confirmedQuotaExhausted(id, provider string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	for name, stop := range s.state.QuotaStops[id] {
		if name == "confirmed" && stop.QuotaConfirmed && (provider == "claude" || provider == "codex") {
			return true
		}
		if spec, ok := quotaWindowSpecFor(name); ok && spec.provider == provider && stop.RemainingPercent <= 0 {
			return true
		}
	}
	return false
}

// Caller holds the selector lock. Evidence never changes the dispatch candidates.
func (s *SessionBalancedSelector) exhaustedSelectionError(ctx context.Context, dispatch []*Auth, binding *SessionBinding, now time.Time) error {
	evidence, ok := ctx.Value(balancedEvidenceKey{}).([]balancedCandidateEvidence)
	if !ok {
		evidence = make([]balancedCandidateEvidence, 0, len(dispatch))
		for _, a := range dispatch {
			if a != nil {
				evidence = append(evidence, balancedCandidateEvidence{id: a.ID, provider: a.Provider, positiveWeight: authWeight(a) > 0})
			}
		}
	}
	count := 0
	var earliest time.Time
	unknown := false
	for _, item := range evidence {
		if s.state.Draining[item.id] || !item.positiveWeight || (binding != nil && item.provider != binding.Provider) {
			continue
		}
		count++
		if !s.confirmedQuotaExhausted(item.id, item.provider) || (item.blocked && !item.quotaOnly) {
			return nil
		}
		var latest time.Time
		for name, stop := range s.state.QuotaStops[item.id] {
			// Reserve-only stops do not block all accounts when no alternative
			// outside reserve exists. Exhausted windows must all clear.
			if name != "confirmed" && stop.RemainingPercent > 0 {
				continue
			}
			// Old or unknown observations do not justify a recovery hint.
			if (name == "confirmed" && !stop.ResetTrusted) || stop.ResetAt.IsZero() || !stop.ResetAt.After(now) || stop.ObservedAt.After(now) || now.Sub(stop.ObservedAt) > 5*time.Minute {
				unknown = true
				continue
			}
			if stop.ResetAt.After(latest) {
				latest = stop.ResetAt
			}
		}
		if latest.IsZero() {
			unknown = true
		} else if earliest.IsZero() || latest.Before(earliest) {
			earliest = latest
		}
	}
	if count == 0 {
		return nil
	}
	result := &sessionQuotaDenial{base: &Error{Code: "usage_limit_reached", Message: "Available accounts have exhausted their usage limits.", HTTPStatus: http.StatusTooManyRequests}}
	if !unknown && earliest.After(now) {
		d := earliest.Sub(now)
		if d > 0 && now.Add(d).Equal(earliest) {
			result.retryAfter = d
		}
	}
	return result
}

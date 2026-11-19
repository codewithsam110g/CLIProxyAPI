package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const sessionQuotaDeniedMessage = "Available accounts have exhausted their usage limits."

// sessionQuotaDenial retains the public Error layout and exposes only a safe,
// locally derived recovery hint: the soonest known reset among the accounts
// that could serve the request. It has no upstream body or account identity.
type sessionQuotaDenial struct {
	base       *Error
	retryAfter time.Duration
	resetAt    time.Time
	provider   string
	claim      string // Anthropic representative claim of the soonest reset, if known
}

func (e *sessionQuotaDenial) Error() string   { return e.base.Error() }
func (e *sessionQuotaDenial) Unwrap() error   { return e.base }
func (e *sessionQuotaDenial) StatusCode() int { return e.base.StatusCode() }

// Headers returns Retry-After and, for Claude, the Anthropic unified rate-limit
// headers Claude Code reads to report when the limit resets.
func (e *sessionQuotaDenial) Headers() http.Header {
	headers := safeRetryAfterHeader(e.retryAfter)
	if e.provider != "claude" || e.resetAt.IsZero() || headers == nil {
		return headers
	}
	headers.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	headers.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(e.resetAt.Unix(), 10))
	if e.claim != "" {
		headers.Set("Anthropic-Ratelimit-Unified-Representative-Claim", e.claim)
	}
	return headers
}

// SessionQuotaDenialReset returns the soonest known reset carried by a local
// session quota denial.
func SessionQuotaDenialReset(err error) (time.Time, bool) {
	var quota *sessionQuotaDenial
	if !errors.As(err, &quota) || quota == nil || quota.resetAt.IsZero() {
		return time.Time{}, false
	}
	return quota.resetAt, true
}

// SessionQuotaDenialMessage returns the client-facing message of a local
// session quota denial, including its reset time when known.
func SessionQuotaDenialMessage(err error) string {
	var quota *sessionQuotaDenial
	if !errors.As(err, &quota) || quota == nil || quota.base == nil {
		return sessionQuotaDeniedMessage
	}
	return quota.base.Message
}

// describeReset renders a reset for client messages, in UTC and relative to now.
func describeReset(resetAt, now time.Time) string {
	wait := resetAt.Sub(now).Round(time.Minute)
	if wait < time.Minute {
		wait = time.Minute
	}
	hours := int(wait / time.Hour)
	minutes := int((wait % time.Hour) / time.Minute)
	relative := fmt.Sprintf("%dm", minutes)
	if hours > 0 {
		relative = fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return resetAt.UTC().Format(time.RFC3339) + " (in about " + relative + ")"
}

// sessionRetryAfterError is a temporary routing failure with a known recovery
// time: a pinned account or every replacement is in a bounded cooldown.
type sessionRetryAfterError struct {
	base       *Error
	retryAfter time.Duration
}

func (e *sessionRetryAfterError) Error() string        { return e.base.Error() }
func (e *sessionRetryAfterError) Unwrap() error        { return e.base }
func (e *sessionRetryAfterError) StatusCode() int      { return e.base.StatusCode() }
func (e *sessionRetryAfterError) Headers() http.Header { return safeRetryAfterHeader(e.retryAfter) }
func (e *sessionRetryAfterError) RetryAfter() *time.Duration {
	d := e.retryAfter
	return &d
}

// timedRoutingError is routingError with the recovery time appended to the
// message and exposed as Retry-After, when recovery is known and in the future.
func timedRoutingError(code, message string, status int, recoverAt, now time.Time) error {
	if recoverAt.IsZero() || !recoverAt.After(now) {
		return routingError(code, message, status)
	}
	base := &Error{Code: code, Message: message + " Expected to recover at " + describeReset(recoverAt, now) + ".", HTTPStatus: status, Retryable: false}
	return &sessionRetryAfterError{base: base, retryAfter: recoverAt.Sub(now)}
}

// windowClaim names an Anthropic representative claim for a quota stop window.
func windowClaim(name string) string {
	spec, ok := quotaWindowSpecFor(name)
	if !ok || spec.provider != "claude" {
		return ""
	}
	if spec.long {
		return "seven_day"
	}
	return "five_hour"
}

// accountRecovery returns when a candidate that cannot serve now becomes usable
// again: the latest reset of its exhausted windows and the end of any other
// bounded block. known is false when some constraint has no reliable end (for
// example an untrusted confirmed stop or a disabled account). waiting is false
// for a candidate that is neither quota-exhausted nor blocked.
//
// An exhausted window's reset stays valid after its observation ages: the
// window cannot refill before it, and routing keeps the account stopped until
// a newer observation releases it, so the hint matches routing.
func (s *SessionBalancedSelector) accountRecovery(item balancedCandidateEvidence, now time.Time) (at time.Time, claim string, known, waiting bool) {
	known = true
	for name, stop := range s.state.QuotaStops[item.id] {
		if name != "confirmed" && stop.RemainingPercent > 0 {
			continue // reserve-only stop: the account can still serve
		}
		waiting = true
		if stop.ResetAt.IsZero() || !stop.ResetAt.After(now) || stop.ObservedAt.After(now) || (name == "confirmed" && !stop.ResetTrusted) {
			known = false
			continue
		}
		if stop.ResetAt.After(at) {
			at = stop.ResetAt
			claim = windowClaim(name)
		}
	}
	if item.blocked {
		waiting = true
		switch {
		case item.recoverAt.IsZero() || !item.recoverAt.After(now):
			known = false
		case item.recoverAt.After(at):
			at = item.recoverAt
			claim = ""
		}
	}
	return at, claim, known && !at.IsZero(), waiting
}

// soonestRecovery is the earliest known recovery among the waiting candidates
// that could serve this binding's provider, and its claim.
func (s *SessionBalancedSelector) soonestRecovery(evidence []balancedCandidateEvidence, binding *SessionBinding, now time.Time) (time.Time, string) {
	var soonest time.Time
	claim := ""
	for _, item := range evidence {
		if s.state.Draining[item.id] || !item.positiveWeight || (binding != nil && item.provider != binding.Provider) {
			continue
		}
		at, itemClaim, known, waiting := s.accountRecovery(item, now)
		if !waiting || !known {
			continue
		}
		if soonest.IsZero() || at.Before(soonest) {
			soonest = at
			claim = itemClaim
		}
	}
	return soonest, claim
}

// evidenceFor returns the captured candidate evidence of one account.
func evidenceFor(ctx context.Context, id string) (balancedCandidateEvidence, bool) {
	evidence, _ := ctx.Value(balancedEvidenceKey{}).([]balancedCandidateEvidence)
	for _, item := range evidence {
		if item.id == id {
			return item, true
		}
	}
	return balancedCandidateEvidence{}, false
}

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
func (s *SessionBalancedSelector) dispatchEvidence(ctx context.Context, dispatch []*Auth) []balancedCandidateEvidence {
	evidence, ok := ctx.Value(balancedEvidenceKey{}).([]balancedCandidateEvidence)
	if ok {
		return evidence
	}
	evidence = make([]balancedCandidateEvidence, 0, len(dispatch))
	for _, a := range dispatch {
		if a != nil {
			evidence = append(evidence, balancedCandidateEvidence{id: a.ID, provider: a.Provider, positiveWeight: authWeight(a) > 0})
		}
	}
	return evidence
}

// exhaustedSelectionError returns the typed quota denial when every candidate
// is confirmed quota-exhausted. Its hint is the soonest known reset.
// Caller holds the selector lock.
func (s *SessionBalancedSelector) exhaustedSelectionError(ctx context.Context, dispatch []*Auth, binding *SessionBinding, now time.Time) error {
	evidence := s.dispatchEvidence(ctx, dispatch)
	count := 0
	provider := ""
	for _, item := range evidence {
		if s.state.Draining[item.id] || !item.positiveWeight || (binding != nil && item.provider != binding.Provider) {
			continue
		}
		count++
		if !s.confirmedQuotaExhausted(item.id, item.provider) || (item.blocked && !item.quotaOnly) {
			return nil
		}
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(item.provider))
		} else if provider != strings.ToLower(strings.TrimSpace(item.provider)) {
			provider = "mixed"
		}
	}
	if count == 0 {
		return nil
	}
	result := &sessionQuotaDenial{base: &Error{Code: "usage_limit_reached", Message: sessionQuotaDeniedMessage, HTTPStatus: http.StatusTooManyRequests}, provider: provider}
	if earliest, claim := s.soonestRecovery(evidence, binding, now); earliest.After(now) {
		d := earliest.Sub(now)
		if d > 0 && now.Add(d).Equal(earliest) {
			result.retryAfter = d
			result.resetAt = earliest
			result.claim = claim
			result.base.Message = sessionQuotaDeniedMessage + " The earliest reset is at " + describeReset(earliest, now) + "."
		}
	}
	return result
}

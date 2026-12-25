package auth

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type obsRecorderBox struct {
	r observability.Recorder
}

// SetObservabilityRecorder installs the optional fail-open observability recorder
// on the auth manager and propagates it to the active selector when supported.
func (m *Manager) SetObservabilityRecorder(r observability.Recorder) {
	if m == nil {
		return
	}
	if r == nil {
		m.obsRecorder.Store(nil)
	} else {
		m.obsRecorder.Store(&obsRecorderBox{r: r})
	}
	if sel, ok := m.Selector().(interface {
		SetObservabilityRecorder(observability.Recorder)
	}); ok && sel != nil {
		sel.SetObservabilityRecorder(r)
	}
}

// ObservabilityRecorder returns the active observability recorder, or nil when unset.
func (m *Manager) ObservabilityRecorder() observability.Recorder {
	if m == nil {
		return nil
	}
	box := m.obsRecorder.Load()
	if box == nil {
		return nil
	}
	return box.r
}

func (s *SessionBalancedSelector) SetObservabilityRecorder(r observability.Recorder) {
	if s == nil {
		return
	}
	if r == nil {
		s.obsRecorder.Store(nil)
		return
	}
	s.obsRecorder.Store(&obsRecorderBox{r: r})
}

func (s *SessionBalancedSelector) observabilityRecorder() observability.Recorder {
	if s == nil {
		return nil
	}
	box := s.obsRecorder.Load()
	if box == nil {
		return nil
	}
	return box.r
}

func activeObsRecorder(r observability.Recorder) observability.Recorder {
	if r == nil || !r.Enabled() {
		return nil
	}
	return r
}

func authDisplayLabel(a *Auth) string {
	if a == nil {
		return ""
	}
	if label := strings.TrimSpace(a.Label); label != "" {
		return label
	}
	return strings.TrimSpace(a.ID)
}

func recordAuthAttempt(
	ctx context.Context,
	rec observability.Recorder,
	a *Auth,
	provider string,
	upstreamModel string,
	servingModel string,
	opts cliproxyexecutor.Options,
	latency time.Duration,
	errExec error,
	retryReason string,
) {
	rec = activeObsRecorder(rec)
	cap := observability.RequestCaptureFromContext(ctx)
	if rec == nil && cap == nil {
		return
	}

	sessionID := sessionMetadataString(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
	parentSessionID := sessionMetadataString(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
	callerScope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	authID := ""
	accountLabel := ""
	if a != nil {
		authID = a.ID
		accountLabel = authDisplayLabel(a)
		if provider == "" {
			provider = a.Provider
		}
	}

	var attemptIdx uint16 = 1
	requestID := ""
	if cap != nil {
		attemptIdx = cap.NextAttemptIndex()
		requestID = cap.RequestID()
		cap.SetIdentity(sessionID, parentSessionID, callerScope, "")
		cap.SetRouting(provider, authID, accountLabel, "", servingModel, "")
	}
	if rec == nil {
		return
	}

	statusCode := uint16(200)
	errMsg := ""
	if errExec != nil {
		statusCode = uint16(statusCodeFromError(errExec))
		if statusCode == 0 {
			statusCode = 500
		}
		errMsg = errExec.Error()
		if len(errMsg) > 1024 {
			errMsg = errMsg[:1024]
		}
	}

	latencyMS := uint32(0)
	if latency > 0 {
		latencyMS = uint32(latency / time.Millisecond)
	}

	rec.RecordAttempt(observability.AttemptRecord{
		TS:            time.Now().UTC(),
		Source:        observability.SourceLive,
		RequestID:     requestID,
		SessionID:     sessionID,
		AttemptIndex:  attemptIdx,
		Provider:      provider,
		AuthID:        authID,
		AccountLabel:  accountLabel,
		UpstreamModel: upstreamModel,
		ServingModel:  servingModel,
		StatusCode:    statusCode,
		LatencyMS:     latencyMS,
		RetryReason:   retryReason,
		ErrorMessage:  errMsg,
	})
}

func emitQuotaSamples(rec observability.Recorder, a *Auth, now time.Time) {
	rec = activeObsRecorder(rec)
	if rec == nil || a == nil {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	observations := quotaWindowObservations(a)
	label := authDisplayLabel(a)
	for _, spec := range quotaWindowSpecs {
		obs, ok := observations[spec.key]
		if !ok {
			continue
		}
		var resetAt *time.Time
		if !obs.ResetAt.IsZero() {
			t := obs.ResetAt.UTC()
			resetAt = &t
		}
		windowName := obs.Window
		if windowName == "" {
			windowName = spec.key
		}
		var stopped, exhausted uint8
		stopReason := ""
		if obs.RemainingPercent <= 0 {
			stopped = 1
			exhausted = 1
			stopReason = "exhausted"
		} else if a.Quota.Exceeded && a.Quota.Reason == "credential_quota" {
			stopped = 1
			exhausted = 1
			stopReason = a.Quota.Reason
		}
		rec.RecordQuotaSample(observability.QuotaSampleRecord{
			TS:               now,
			Source:           observability.SourceLive,
			AuthID:           a.ID,
			AccountLabel:     label,
			Provider:         a.Provider,
			WindowName:       windowName,
			RemainingPercent: obs.RemainingPercent,
			ResetAt:          resetAt,
			QuotaStopped:     stopped,
			QuotaExhausted:   exhausted,
			StopReason:       stopReason,
		})
	}
}

// unused import guard when atomic is referenced through Manager/SessionBalancedSelector.
var _ atomic.Pointer[obsRecorderBox]

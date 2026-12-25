package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type mockOAuthErrorExecutor struct {
	id           string
	refreshCalls atomic.Int32
	errToReturn  error
}

func (e *mockOAuthErrorExecutor) Identifier() string { return e.id }

func (e *mockOAuthErrorExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *mockOAuthErrorExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *mockOAuthErrorExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	if e.errToReturn != nil {
		return nil, e.errToReturn
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = "new-valid-token"
	return auth, nil
}

func (e *mockOAuthErrorExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *mockOAuthErrorExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type oauthStatusError struct {
	code int
	msg  string
}

func (e oauthStatusError) Error() string   { return fmt.Sprintf("status %d: %s", e.code, e.msg) }
func (e oauthStatusError) StatusCode() int { return e.code }

func TestRefreshAuthForRequest_NormalDisabledAuth_RefreshesTokenSuccessfully(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &mockOAuthErrorExecutor{id: "test-provider"}
	manager.RegisterExecutor(executor)

	// Normal disabled auth without invalid_grant should refresh tokens normally (expected behavior)
	auth := &Auth{
		ID:       "normal-disabled-auth",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	refreshed, errRefresh := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errRefresh != nil {
		t.Fatalf("expected successful refresh for normal disabled auth, got error: %v", errRefresh)
	}
	if executor.refreshCalls.Load() != 1 {
		t.Fatalf("executor.Refresh called %d times, want 1 for normal disabled auth", executor.refreshCalls.Load())
	}
	if refreshed.Metadata["access_token"] != "new-valid-token" {
		t.Fatalf("refreshed token = %v, want new-valid-token", refreshed.Metadata["access_token"])
	}
}

func TestRefreshAuthForRequest_DisabledAuth_InvalidGrant_NeverRetries(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	invalidGrantErr := oauthStatusError{
		code: http.StatusBadRequest,
		msg:  `{"error": "invalid_grant", "error_description": "Bad Request"}`,
	}
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: invalidGrantErr,
	}
	manager.RegisterExecutor(executor)

	auth := &Auth{
		ID:       "disabled-invalid-grant",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	// 1st call encounters invalid_grant
	_, errRefresh := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errRefresh == nil {
		t.Fatalf("expected refresh error, got nil")
	}

	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()

	if current == nil {
		t.Fatalf("auth not found in manager")
	}
	// Disabled + invalid_grant must never schedule retry
	if current.Status != StatusDisabled {
		t.Fatalf("auth status = %v, want StatusDisabled", current.Status)
	}
	if !current.NextRefreshAfter.IsZero() {
		t.Fatalf("NextRefreshAfter = %v, want zero time (never refresh)", current.NextRefreshAfter)
	}

	// 2nd call should be blocked immediately without calling executor
	callsBefore := executor.refreshCalls.Load()
	_, errSecond := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errSecond == nil {
		t.Fatalf("expected second call to fail, got nil")
	}
	if executor.refreshCalls.Load() != callsBefore {
		t.Fatalf("executor was called again for disabled+invalid_grant, calls=%d", executor.refreshCalls.Load())
	}
}

func TestRefreshAuthForRequest_EnabledAuth_InvalidGrant_ExponentialBackoff(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	invalidGrantErr := oauthStatusError{
		code: http.StatusBadRequest,
		msg:  `{"error": "invalid_grant", "error_description": "Bad Request"}`,
	}
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: invalidGrantErr,
	}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "enabled-auth-invalid-grant-exp",
		Provider: "test-provider",
		Disabled: false,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	// 1st failure: backoff 1m
	t1 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.Status != StatusError {
		t.Fatalf("attempt 1: status = %v, want StatusError", current.Status)
	}
	if current.RefreshFailures != 1 {
		t.Fatalf("attempt 1: RefreshFailures = %d, want 1", current.RefreshFailures)
	}
	diff1 := current.NextRefreshAfter.Sub(t1)
	if diff1 < 50*time.Second || diff1 > 70*time.Second {
		t.Fatalf("attempt 1: backoff diff = %v, want ~1m", diff1)
	}

	// 2nd failure: backoff 2m
	t2 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current = manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.RefreshFailures != 2 {
		t.Fatalf("attempt 2: RefreshFailures = %d, want 2", current.RefreshFailures)
	}
	diff2 := current.NextRefreshAfter.Sub(t2)
	if diff2 < 110*time.Second || diff2 > 130*time.Second {
		t.Fatalf("attempt 2: backoff diff = %v, want ~2m", diff2)
	}

	// 3rd failure: backoff 4m
	t3 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current = manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.RefreshFailures != 3 {
		t.Fatalf("attempt 3: RefreshFailures = %d, want 3", current.RefreshFailures)
	}
	diff3 := current.NextRefreshAfter.Sub(t3)
	if diff3 < 230*time.Second || diff3 > 250*time.Second {
		t.Fatalf("attempt 3: backoff diff = %v, want ~4m", diff3)
	}
}

func TestManager_AutoRefreshLoop_DisabledAuthWithInvalidGrantNeverRefreshes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &mockOAuthErrorExecutor{id: "test-provider"}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "disabled-invalid-grant-loop",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		LastError: &Error{
			HTTPStatus: 400,
			Message:    `{"error": "invalid_grant", "error_description": "Bad Request"}`,
		},
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	manager.StartAutoRefresh(ctx, 10*time.Millisecond)
	defer manager.StopAutoRefresh()

	// Wait 100ms to allow refresh loop cycles
	time.Sleep(100 * time.Millisecond)

	if calls := executor.refreshCalls.Load(); calls != 0 {
		t.Fatalf("executor.Refresh called %d times for disabled+invalid_grant auth, want 0", calls)
	}
}

func TestRefreshAuthForRequest_RawFmtError_RecognizesInvalidGrant(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	// Error created via fmt.Errorf without implementing StatusCode()
	rawErr := fmt.Errorf("oauth token refresh failed: invalid_grant: account checkpoint required")
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: rawErr,
	}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "raw-fmt-invalid-grant",
		Provider: "test-provider",
		Disabled: false,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()

	if current.RefreshFailures != 1 {
		t.Fatalf("RefreshFailures = %d, want 1 (should recognize raw fmt.Errorf invalid_grant)", current.RefreshFailures)
	}
	diff := current.NextRefreshAfter.Sub(now)
	if diff < 50*time.Second || diff > 70*time.Second {
		t.Fatalf("backoff diff = %v, want ~1m", diff)
	}
}

func TestRefreshAuthForRequest_ClaudeAccountOnHold_DisablesAndStopsRetries(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	tests := []struct {
		name       string
		expiredAt  time.Time
		errMessage string
	}{
		{
			name:       "expired_access_token_account_on_hold",
			expiredAt:  now.Add(-time.Hour),
			errMessage: `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-12345"}`,
		},
		{
			name:       "unexpired_access_token_account_on_hold",
			expiredAt:  now.Add(2 * time.Hour),
			errMessage: `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-67890"}`,
		},
		{
			name:       "restricted_uri_only",
			expiredAt:  now.Add(-time.Hour),
			errMessage: `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "restricted", "error_uri": "https://claude.ai/restricted?ref=TS-99999"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			executor := &mockOAuthErrorExecutor{
				id:          "claude",
				errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(tc.errMessage)),
			}
			manager.RegisterExecutor(executor)

			auth := &Auth{
				ID:       "claude-" + tc.name,
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"type":          "claude",
					"access_token":  "claude-access-token",
					"refresh_token": "claude-refresh-token",
					"expired":       tc.expiredAt.Format(time.RFC3339),
				},
			}
			if _, errReg := manager.Register(ctx, auth); errReg != nil {
				t.Fatalf("Register error: %v", errReg)
			}

			_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
			manager.mu.RLock()
			current := manager.auths[auth.ID].Clone()
			shouldRef := manager.shouldRefresh(current, now)
			_, okNext := nextRefreshCheckAt(now, current, refreshCheckInterval)
			manager.mu.RUnlock()

			if !current.Disabled || current.Status != StatusDisabled || !current.Unavailable {
				t.Fatalf("auth state = (disabled=%v status=%q unavailable=%v), want (true, %q, true)", current.Disabled, current.Status, current.Unavailable, StatusDisabled)
			}
			if current.StatusMessage != "account_on_hold" {
				t.Fatalf("StatusMessage = %q, want %q", current.StatusMessage, "account_on_hold")
			}
			if !HasClaudeAccountOnHoldDisabled(current) {
				t.Fatal("HasClaudeAccountOnHoldDisabled() = false, want true")
			}
			if current.LastError == nil || current.LastError.Code != "account_on_hold" || current.LastError.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("LastError = %+v, want 400 account_on_hold", current.LastError)
			}
			if strings.Contains(current.LastError.Message, "https://claude.ai/restricted") || !strings.Contains(current.LastError.Message, "[redacted-url]") {
				t.Fatalf("LastError.Message = %q, want error_uri redacted", current.LastError.Message)
			}
			if !current.NextRefreshAfter.IsZero() || !current.NextRetryAfter.IsZero() || current.RefreshFailures != 0 {
				t.Fatalf("schedule = (nextRefresh=%v nextRetry=%v failures=%d), want zero/zero/0", current.NextRefreshAfter, current.NextRetryAfter, current.RefreshFailures)
			}
			if gotReason := authMetadataString(current, "disabled_reason"); gotReason != "account_on_hold" {
				t.Fatalf("Metadata[disabled_reason] = %q, want %q", gotReason, "account_on_hold")
			}
			if shouldRef || okNext {
				t.Fatalf("shouldRefresh=%v nextRefreshCheckAt=%v, want false/false", shouldRef, okNext)
			}

			// Subsequent non-forced refresh must not contact upstream again.
			_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
			if calls := executor.refreshCalls.Load(); calls != 1 {
				t.Fatalf("executor.Refresh called %d times, want 1", calls)
			}
		})
	}

	t.Run("was_terminal_unauthorized_force_refresh_transitions_to_account_on_hold", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "claude",
			errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(
				`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-401"}`,
			)),
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:               "claude-unauth-then-hold",
			Provider:         "claude",
			Status:           StatusError,
			Unavailable:      true,
			NextRefreshAfter: time.Time{},
			NextRetryAfter:   time.Time{},
			LastError:        &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized},
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "expired-token",
				"refresh_token": "refresh-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, auth); errReg != nil {
			t.Fatalf("Register error: %v", errReg)
		}

		_, _ = manager.ForceRefreshAuth(ctx, auth.ID)
		current, _ := manager.GetByID(auth.ID)
		if !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "account_on_hold" {
			t.Fatalf("after ForceRefreshAuth: disabled=%v status=%q msg=%q, want true/disabled/account_on_hold", current.Disabled, current.Status, current.StatusMessage)
		}
		if current.LastError == nil || current.LastError.Code != "account_on_hold" {
			t.Fatalf("LastError = %+v, want account_on_hold", current.LastError)
		}
		if gotReason := authMetadataString(current, "disabled_reason"); gotReason != "account_on_hold" {
			t.Fatalf("Metadata[disabled_reason] = %q, want account_on_hold", gotReason)
		}
	})

	t.Run("http_500_mentioning_account_on_hold_does_not_disable", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "claude",
			errToReturn: &Error{
				HTTPStatus: http.StatusInternalServerError,
				Message:    `{"error": "invalid_grant", "error_description": "account_on_hold"}`,
			},
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "claude-500-account-on-hold",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "expired-token",
				"refresh_token": "refresh-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, auth); errReg != nil {
			t.Fatalf("Register error: %v", errReg)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		current, _ := manager.GetByID(auth.ID)
		if current.Disabled || current.Status == StatusDisabled {
			t.Fatalf("HTTP 500 unexpectedly disabled auth: disabled=%v status=%q", current.Disabled, current.Status)
		}
		if authMetadataString(current, "disabled_reason") != "" {
			t.Fatalf("HTTP 500 unexpectedly persisted disabled_reason=%q", authMetadataString(current, "disabled_reason"))
		}
	})

	t.Run("non_claude_provider_not_auto_disabled", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "other-provider",
			errToReturn: fmt.Errorf("token refresh failed: %w", errors.New(
				`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold"}`,
			)),
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "other-account-on-hold",
			Provider: "other-provider",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "other-provider",
				"access_token":  "expired-token",
				"refresh_token": "refresh-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, auth); errReg != nil {
			t.Fatalf("Register error: %v", errReg)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		current, _ := manager.GetByID(auth.ID)
		if current.Disabled || current.Status == StatusDisabled {
			t.Fatalf("non-Claude provider unexpectedly disabled: disabled=%v status=%q", current.Disabled, current.Status)
		}
		if current.StatusMessage == "account_on_hold" {
			t.Fatalf("non-Claude StatusMessage = %q, must not be account_on_hold", current.StatusMessage)
		}
	})

	t.Run("unstructured_plaintext_with_negated_account_on_hold_does_not_disable", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "claude",
			errToReturn: &Error{
				HTTPStatus: http.StatusBadRequest,
				Message:    "token refresh failed with status 400: invalid_grant: token expired; not account_on_hold",
			},
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "claude-plaintext-negation",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "expired-token",
				"refresh_token": "refresh-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, auth); errReg != nil {
			t.Fatalf("Register error: %v", errReg)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		current, _ := manager.GetByID(auth.ID)
		if current.Disabled || current.Status == StatusDisabled {
			t.Fatalf("unstructured plain-text error unexpectedly disabled auth: disabled=%v status=%q", current.Disabled, current.Status)
		}
		if current.StatusMessage != "invalid grant (retrying)" {
			t.Fatalf("StatusMessage = %q, want %q", current.StatusMessage, "invalid grant (retrying)")
		}
		if authMetadataString(current, "disabled_reason") != "" {
			t.Fatalf("unexpected disabled_reason=%q for plain-text error", authMetadataString(current, "disabled_reason"))
		}
	})

	t.Run("claude_auth_error_with_generic_invalid_grant_code_preserves_account_on_hold", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "claude",
			errToReturn: &Error{
				Code:       "invalid_grant",
				HTTPStatus: http.StatusBadRequest,
				Message:    `{"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-typed"}`,
			},
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "claude-typed-generic-invalid-grant",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "expired-token",
				"refresh_token": "refresh-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, auth); errReg != nil {
			t.Fatalf("Register error: %v", errReg)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		current, _ := manager.GetByID(auth.ID)
		if !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != "account_on_hold" {
			t.Fatalf("auth state = (disabled=%v status=%q msg=%q), want true/disabled/account_on_hold", current.Disabled, current.Status, current.StatusMessage)
		}
		if current.LastError == nil || current.LastError.Code != "account_on_hold" {
			t.Fatalf("LastError = %+v, want code account_on_hold", current.LastError)
		}
	})

	t.Run("stale_disabled_projection_does_not_suspend_reregistered_auth", func(t *testing.T) {
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		reg := registry.GetGlobalRegistry()
		const (
			authID  = "claude-reregister-projection-issue8797"
			modelID = "claude-sonnet-issue8797-proj"
		)
		defer reg.UnregisterClient(authID)

		oldAuth := &Auth{
			ID:         authID,
			Provider:   "claude",
			Status:     StatusActive,
			Generation: 5,
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "old-token",
				"refresh_token": "old-refresh",
			},
		}
		registeredOld, errRegOld := manager.Register(ctx, oldAuth)
		if errRegOld != nil {
			t.Fatalf("Register(old) error: %v", errRegOld)
		}
		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: modelID}})

		staleDisabledSnapshot := registeredOld.Clone()
		staleDisabledSnapshot.Disabled = true
		staleDisabledSnapshot.Status = StatusDisabled
		staleDisabledSnapshot.Unavailable = true
		staleDisabledSnapshot.StatusMessage = "account_on_hold"
		staleDisabledSnapshot.Generation = registeredOld.Generation + 10
		persistClaudeAccountOnHoldMetadata(staleDisabledSnapshot)

		// Remove the old credential and register a fresh healthy credential under the same ID.
		manager.Remove(ctx, authID)
		reg.UnregisterClient(authID)

		newAuth := &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "new-healthy-token",
				"refresh_token": "new-healthy-refresh",
			},
		}
		if _, errRegNew := manager.Register(ctx, newAuth); errRegNew != nil {
			t.Fatalf("Register(new) error: %v", errRegNew)
		}
		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: modelID}})

		// Delayed projection from the old registration epoch must be ignored.
		manager.applyDisabledModelProjections(staleDisabledSnapshot, now)
		if reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatal("stale disabled projection unexpectedly suspended re-registered healthy credential")
		}

		// Current disabled registration must project suspension cleanly.
		manager.mu.Lock()
		cur := manager.auths[authID]
		cur.Disabled = true
		cur.Status = StatusDisabled
		cur.Unavailable = true
		cur.StatusMessage = "account_on_hold"
		cur.Generation++
		persistClaudeAccountOnHoldMetadata(cur)
		currentDisabledSnapshot := cur.Clone()
		manager.mu.Unlock()

		manager.applyDisabledModelProjections(currentDisabledSnapshot, now)
		if !reg.IsModelSuspendedForClient(authID, modelID) {
			t.Fatal("current disabled projection did not suspend registered model")
		}
	})
}

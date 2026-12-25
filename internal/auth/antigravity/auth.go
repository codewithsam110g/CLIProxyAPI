// Package antigravity provides OAuth2 authentication functionality for the Antigravity provider.
package antigravity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// TokenResponse represents OAuth token response from Google
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	OAuthClient  string `json:"oauth_client,omitempty"`
}

// PKCECodes holds a PKCE S256 verifier and challenge pair.
type PKCECodes struct {
	CodeVerifier  string
	CodeChallenge string
}

// GeneratePKCECodes generates a cryptographically random PKCE S256 pair.
func GeneratePKCECodes() (*PKCECodes, error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return nil, fmt.Errorf("antigravity pkce: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return &PKCECodes{
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
	}, nil
}

// userInfo represents Google user profile
type userInfo struct {
	Email string `json:"email"`
}

// HTTPStatusError represents an HTTP error response with status code.
type HTTPStatusError struct {
	StatusCodeValue int
	Message         string
	Body            []byte
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *HTTPStatusError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCodeValue
}

// AntigravityAuth handles Antigravity OAuth authentication
type AntigravityAuth struct {
	httpClient   *http.Client
	mu           sync.RWMutex
	accountTrack string
}

// SetAccountTrack records the X-Aicode-Account-Track header value applied to
// outbound Cloud Code v1internal calls.
func (o *AntigravityAuth) SetAccountTrack(track string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.accountTrack = strings.TrimSpace(track)
	o.mu.Unlock()
}

// AccountTrack returns the configured X-Aicode-Account-Track value, if any.
func (o *AntigravityAuth) AccountTrack() string {
	if o == nil {
		return ""
	}
	o.mu.RLock()
	track := o.accountTrack
	o.mu.RUnlock()
	return track
}

// NewAntigravityAuth creates a new Antigravity auth service.
func NewAntigravityAuth(cfg *config.Config, httpClient *http.Client) *AntigravityAuth {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if httpClient != nil {
		return &AntigravityAuth{httpClient: httpClient}
	}
	return &AntigravityAuth{
		httpClient: util.SetProxy(&cfg.SDKConfig, &http.Client{}),
	}
}

func (o *AntigravityAuth) shortUserAgent() string {
	return misc.AntigravityRequestUserAgent("")
}

func (o *AntigravityAuth) nodeUserAgent() string {
	return misc.AntigravityOnboardUserUserAgent("")
}

func antigravityLoadCodeAssistMetadata() map[string]string {
	return map[string]string{
		"ideType": "ANTIGRAVITY",
	}
}

func antigravityControlPlaneMetadata(userAgent string) map[string]string {
	return map[string]string{
		"ide_type":    "ANTIGRAVITY",
		"ide_version": misc.AntigravityVersionFromUserAgent(userAgent),
		"ide_name":    "antigravity",
	}
}

func extractCloudaicompanionProject(data map[string]any) string {
	if data == nil {
		return ""
	}
	for _, key := range []string{"cloudaicompanionProject", "projectId", "project"} {
		switch value := data[key].(type) {
		case string:
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		case map[string]any:
			if id, ok := value["id"].(string); ok {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func defaultAntigravityTierID(loadResp map[string]any) string {
	if tiers, okTiers := loadResp["allowedTiers"].([]any); okTiers {
		for _, rawTier := range tiers {
			tier, okTier := rawTier.(map[string]any)
			if !okTier {
				continue
			}
			if isDefault, okDefault := tier["isDefault"].(bool); !okDefault || !isDefault {
				continue
			}
			if id, okID := tier["id"].(string); okID {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if currentTier, okTier := loadResp["currentTier"].(map[string]any); okTier {
		if id, okID := currentTier["id"].(string); okID {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	return "free-tier"
}

// BuildAuthURL generates the OAuth authorization URL.
func (o *AntigravityAuth) BuildAuthURL(state, redirectURI string) string {
	return o.BuildAuthURLWithPKCE(state, redirectURI, "")
}

// BuildAuthURLWithPKCE generates the legacy Consumer OAuth authorization URL with optional PKCE S256.
func (o *AntigravityAuth) BuildAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	return buildAntigravityAuthURL(ClientID, strings.Join(Scopes, " "), state, redirectURI, codeChallenge)
}

// BuildUnifiedAuthURLWithPKCE generates the Unified OAuth authorization URL using
// UnifiedClientID, FlexibleAPIScope, PKCE S256, and the default loopback callback URI
// when redirectURI is empty.
func (o *AntigravityAuth) BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	return buildAntigravityAuthURL(UnifiedClientID, FlexibleAPIScope, state, redirectURI, codeChallenge)
}

func buildAntigravityAuthURL(clientID, scope, state, redirectURI, codeChallenge string) string {
	params := url.Values{}
	params.Set("access_type", "offline")
	params.Set("client_id", clientID)
	params.Set("prompt", "consent")
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", scope)
	params.Set("state", state)
	if trimmedChallenge := strings.TrimSpace(codeChallenge); trimmedChallenge != "" {
		params.Set("code_challenge", trimmedChallenge)
		params.Set("code_challenge_method", "S256")
	}
	return AuthEndpoint + "?" + params.Encode()
}

// ExchangeCodeForTokens exchanges authorization code for access and refresh tokens
func (o *AntigravityAuth) ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*TokenResponse, error) {
	return o.ExchangeCodeForTokensWithPKCE(ctx, code, redirectURI, "")
}

// ExchangeCodeForTokensWithPKCE exchanges an authorization code using the legacy Consumer OAuth client.
func (o *AntigravityAuth) ExchangeCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	token, err := o.exchangeCodeForTokensWithClient(ctx, ClientID, ClientSecret, code, redirectURI, codeVerifier)
	if err != nil {
		return nil, err
	}
	o.SetAccountTrack("")
	return token, nil
}

// ExchangeUnifiedCodeForTokensWithPKCE exchanges an authorization code using UnifiedClientID
// and UnifiedClientSecret. If the initial token response omits or only carries narrow scopes,
// it performs a broad refresh so the returned access token carries the required scopes.
func (o *AntigravityAuth) ExchangeUnifiedCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", CallbackPort)
	}
	token, errExchange := o.exchangeCodeForTokensWithClient(ctx, UnifiedClientID, UnifiedClientSecret, code, redirectURI, codeVerifier)
	if errExchange != nil {
		return nil, errExchange
	}
	if token == nil {
		return nil, nil
	}
	token.OAuthClient = OAuthClientUnified
	if refreshToken := strings.TrimSpace(token.RefreshToken); refreshToken != "" && !HasRequiredAntigravityScopes(token.Scope) {
		requestedScope := strings.Join(Scopes, " ")
		refreshed, errRefresh := o.refreshUnifiedTokenWithScope(ctx, refreshToken, requestedScope)
		if errRefresh != nil {
			var httpErr *HTTPStatusError
			if errors.As(errRefresh, &httpErr) && IsUnifiedOAuthScopeRefusal(httpErr.StatusCodeValue, httpErr.Body) {
				log.Warnf("antigravity unified token refresh: consumer scopes refused (status=%d), retrying with business scopes without auth/aicode", httpErr.StatusCodeValue)
				requestedScope = strings.Join(UnifiedBusinessScopes, " ")
				refreshed, errRefresh = o.refreshUnifiedTokenWithScope(ctx, refreshToken, requestedScope)
			}
			if errRefresh != nil {
				return nil, errRefresh
			}
		}
		if refreshed == nil || strings.TrimSpace(refreshed.AccessToken) == "" {
			return nil, fmt.Errorf("antigravity unified token refresh: returned empty access token")
		}
		token.AccessToken = refreshed.AccessToken
		if strings.TrimSpace(refreshed.RefreshToken) != "" {
			token.RefreshToken = refreshed.RefreshToken
		}
		if refreshed.ExpiresIn > 0 {
			token.ExpiresIn = refreshed.ExpiresIn
		}
		if strings.TrimSpace(refreshed.TokenType) != "" {
			token.TokenType = refreshed.TokenType
		}
		if grantedScope := strings.TrimSpace(refreshed.Scope); grantedScope != "" {
			token.Scope = grantedScope
		} else {
			token.Scope = requestedScope
		}
		if !HasRequiredAntigravityScopes(token.Scope) {
			log.Warnf("antigravity unified token refresh: response did not return full required scopes (scope=%q)", token.Scope)
		}
	}
	o.SetAccountTrack(AccountTrackConsumer)
	return token, nil
}

func (o *AntigravityAuth) exchangeCodeForTokensWithClient(ctx context.Context, clientID, clientSecret, code, redirectURI, codeVerifier string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("code", code)
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)
	data.Set("redirect_uri", redirectURI)
	data.Set("grant_type", "authorization_code")
	if trimmedVerifier := strings.TrimSpace(codeVerifier); trimmedVerifier != "" {
		data.Set("code_verifier", trimmedVerifier)
	}
	return o.postOAuthTokenForm(ctx, data, "antigravity token exchange")
}

func (o *AntigravityAuth) refreshUnifiedTokenWithScope(ctx context.Context, refreshToken, scope string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("client_id", UnifiedClientID)
	data.Set("client_secret", UnifiedClientSecret)
	if trimmedScope := strings.TrimSpace(scope); trimmedScope != "" {
		data.Set("scope", trimmedScope)
	}
	return o.postOAuthTokenForm(ctx, data, "antigravity unified token refresh")
}

func (o *AntigravityAuth) postOAuthTokenForm(ctx context.Context, data url.Values, opName string) (*TokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s: create request: %w", opName, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("%s: execute request: %w", opName, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("%s: close body error: %v", opName, errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		if errRead != nil {
			return nil, fmt.Errorf("%s: read response: %w", opName, errRead)
		}
		body := strings.TrimSpace(string(bodyBytes))
		msg := fmt.Sprintf("%s: request failed: status %d", opName, resp.StatusCode)
		if body != "" {
			msg = fmt.Sprintf("%s: request failed: status %d: %s", opName, resp.StatusCode, body)
		}
		return nil, &HTTPStatusError{StatusCodeValue: resp.StatusCode, Message: msg, Body: append([]byte(nil), bodyBytes...)}
	}

	var token TokenResponse
	if errDecode := json.NewDecoder(resp.Body).Decode(&token); errDecode != nil {
		return nil, fmt.Errorf("%s: decode response: %w", opName, errDecode)
	}
	return &token, nil
}

// FetchUserInfo retrieves user email from Google
func (o *AntigravityAuth) FetchUserInfo(ctx context.Context, accessToken string) (string, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return "", fmt.Errorf("antigravity userinfo: missing access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UserInfoEndpoint, nil)
	if err != nil {
		return "", fmt.Errorf("antigravity userinfo: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", o.shortUserAgent())

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return "", fmt.Errorf("antigravity userinfo: execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity userinfo: close body error: %v", errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		if errRead != nil {
			return "", fmt.Errorf("antigravity userinfo: read response: %w", errRead)
		}
		body := strings.TrimSpace(string(bodyBytes))
		msg := fmt.Sprintf("antigravity userinfo: request failed: status %d", resp.StatusCode)
		if body != "" {
			msg = fmt.Sprintf("antigravity userinfo: request failed: status %d: %s", resp.StatusCode, body)
		}
		return "", &HTTPStatusError{StatusCodeValue: resp.StatusCode, Message: msg}
	}
	var info userInfo
	if errDecode := json.NewDecoder(resp.Body).Decode(&info); errDecode != nil {
		return "", fmt.Errorf("antigravity userinfo: decode response: %w", errDecode)
	}
	email := strings.TrimSpace(info.Email)
	if email == "" {
		return "", fmt.Errorf("antigravity userinfo: response missing email")
	}
	return email, nil
}

// FetchProjectID retrieves the project ID for the authenticated user via loadCodeAssist
func (o *AntigravityAuth) FetchProjectID(ctx context.Context, accessToken string) (string, error) {
	userAgent := o.shortUserAgent()
	loadReqBody := map[string]any{
		"metadata": antigravityLoadCodeAssistMetadata(),
	}

	rawBody, errMarshal := json.Marshal(loadReqBody)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal request body: %w", errMarshal)
	}

	endpointURL := fmt.Sprintf("%s/%s:loadCodeAssist", DailyAPIEndpoint, APIVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, strings.NewReader(string(rawBody)))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	ApplyAccountTrackHeader(req.Header, o.AccountTrack())

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return "", fmt.Errorf("execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity loadCodeAssist: close body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return "", fmt.Errorf("read response: %w", errRead)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("request failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes))),
		}
	}

	var loadResp map[string]any
	if errDecode := json.Unmarshal(bodyBytes, &loadResp); errDecode != nil {
		return "", fmt.Errorf("decode response: %w", errDecode)
	}

	projectID := extractCloudaicompanionProject(loadResp)

	if projectID == "" {
		projectID, err = o.OnboardUser(ctx, accessToken, defaultAntigravityTierID(loadResp))
		if err != nil {
			return "", err
		}
		if projectID == "" {
			return "", fmt.Errorf("project id not found in loadCodeAssist or onboardUser response")
		}
		return projectID, nil
	}

	return projectID, nil
}

// OnboardUser attempts to fetch the project ID via onboardUser by polling for completion
func (o *AntigravityAuth) OnboardUser(ctx context.Context, accessToken, tierID string) (string, error) {
	log.Infof("Antigravity: onboarding user with tier: %s", tierID)
	userAgent := o.nodeUserAgent()
	requestBody := map[string]any{
		"tier_id":  tierID,
		"metadata": antigravityControlPlaneMetadata(userAgent),
	}

	rawBody, errMarshal := json.Marshal(requestBody)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal request body: %w", errMarshal)
	}

	maxAttempts := 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		log.Debugf("Polling attempt %d/%d", attempt, maxAttempts)

		reqCtx := ctx
		var cancel context.CancelFunc
		if reqCtx == nil {
			reqCtx = context.Background()
		}
		reqCtx, cancel = context.WithTimeout(reqCtx, 30*time.Second)

		endpointURL := fmt.Sprintf("%s/%s:onboardUser", DailyAPIEndpoint, APIVersion)
		req, errRequest := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, strings.NewReader(string(rawBody)))
		if errRequest != nil {
			cancel()
			return "", fmt.Errorf("create request: %w", errRequest)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("X-Goog-Api-Client", misc.AntigravityGoogAPIClientUA)
		ApplyAccountTrackHeader(req.Header, o.AccountTrack())

		resp, errDo := o.httpClient.Do(req)
		if errDo != nil {
			cancel()
			return "", fmt.Errorf("execute request: %w", errDo)
		}

		bodyBytes, errRead := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("close body error: %v", errClose)
		}
		cancel()

		if errRead != nil {
			return "", fmt.Errorf("read response: %w", errRead)
		}

		if resp.StatusCode == http.StatusOK {
			var data map[string]any
			if errDecode := json.Unmarshal(bodyBytes, &data); errDecode != nil {
				return "", fmt.Errorf("decode response: %w", errDecode)
			}

			if done, okDone := data["done"].(bool); okDone && done {
				projectID := ""
				if responseData, okResp := data["response"].(map[string]any); okResp {
					projectID = extractCloudaicompanionProject(responseData)
				}

				if projectID != "" {
					log.Infof("Successfully fetched project_id: %s", util.HideAPIKey(projectID))
					return projectID, nil
				}

				return "", fmt.Errorf("no project_id in response")
			}

			time.Sleep(2 * time.Second)
			continue
		}

		responsePreview := strings.TrimSpace(string(bodyBytes))
		if len(responsePreview) > 500 {
			responsePreview = responsePreview[:500]
		}

		responseErr := responsePreview
		if len(responseErr) > 200 {
			responseErr = responseErr[:200]
		}
		return "", &HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("http %d: %s", resp.StatusCode, responseErr),
		}
	}

	return "", fmt.Errorf("onboard user did not complete after %d attempts", maxAttempts)
}

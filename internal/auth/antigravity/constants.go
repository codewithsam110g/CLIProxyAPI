// Package antigravity provides OAuth2 authentication functionality for the Antigravity provider.
package antigravity

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// OAuth client credentials and configuration
const (
	ClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	ClientSecret = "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"
	CallbackPort = 51121

	// Unified OAuth client credentials used by Antigravity CLI 1.6.1+ (Unified / Enterprise / Workspace).
	UnifiedClientID     = "884354919052-36trc1jjb3tguiac32ov6cod268c5blh.apps.googleusercontent.com"
	UnifiedClientSecret = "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"
	FlexibleAPIScope    = "https://www.googleapis.com/auth/flexible-api"
	AICodeScope         = "https://www.googleapis.com/auth/aicode"

	OAuthClientMetadataKey = "oauth_client"
	OAuthClientConsumer    = "consumer"
	OAuthClientUnified     = "unified"

	// AccountTrackHeader selects the Cloud Code account track (required on v1internal
	// requests minted by UnifiedClientID to access consumer/workspace accounts).
	AccountTrackHeader   = "X-Aicode-Account-Track"
	AccountTrackConsumer = "consumer"
	AccountTrackBusiness = "business"
)

// IsUnifiedOAuthMetadata reports whether credential metadata belongs to a
// Unified OAuth token issued by UnifiedClientID.
func IsUnifiedOAuthMetadata(metadata map[string]any) bool {
	if len(metadata) == 0 {
		return false
	}
	if raw, ok := metadata[OAuthClientMetadataKey].(string); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case OAuthClientUnified, "enterprise", "gcp":
			return true
		case OAuthClientConsumer, "legacy":
			return false
		}
	}
	if unified, ok := metadata["unified"].(bool); ok && unified {
		return true
	}
	if cid, ok := metadata["client_id"].(string); ok && strings.TrimSpace(cid) == UnifiedClientID {
		return true
	}
	return false
}

// OAuthClientCredentials returns the OAuth client_id and client_secret matching metadata.
func OAuthClientCredentials(metadata map[string]any) (clientID, clientSecret string) {
	if IsUnifiedOAuthMetadata(metadata) {
		return UnifiedClientID, UnifiedClientSecret
	}
	return ClientID, ClientSecret
}

// AccountTrackForMetadata returns the X-Aicode-Account-Track header value required
// on Cloud Code v1internal requests for Unified OAuth credentials, or empty string
// for legacy Consumer credentials.
func AccountTrackForMetadata(metadata map[string]any) string {
	if !IsUnifiedOAuthMetadata(metadata) {
		return ""
	}
	if raw, ok := metadata["account_track"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case AccountTrackConsumer:
			return AccountTrackConsumer
		case AccountTrackBusiness:
			return AccountTrackBusiness
		}
	}
	return AccountTrackConsumer
}

// UnifiedRefreshScopeForMetadata returns the explicit space-delimited OAuth scope
// parameter to pass on Unified OAuth refresh_token grants, or empty string for
// legacy Consumer credentials.
func UnifiedRefreshScopeForMetadata(metadata map[string]any) string {
	if !IsUnifiedOAuthMetadata(metadata) {
		return ""
	}
	if granted, explicit := metadata["aicode_scope_granted"].(bool); explicit && !granted {
		return strings.Join(UnifiedBusinessScopes, " ")
	}
	if AccountTrackForMetadata(metadata) == AccountTrackBusiness {
		return strings.Join(UnifiedBusinessScopes, " ")
	}
	return strings.Join(Scopes, " ")
}

// ApplyAccountTrackHeader sets X-Aicode-Account-Track on headers when track is
// non-empty and not already present.
func ApplyAccountTrackHeader(headers http.Header, track string) {
	if headers == nil {
		return
	}
	if trimmed := strings.TrimSpace(track); trimmed != "" && headers.Get(AccountTrackHeader) == "" {
		headers.Set(AccountTrackHeader, trimmed)
	}
}

// IsCloudCodeV1InternalHost reports whether host is a trusted Google Cloud Code
// v1internal endpoint host (such as daily-cloudcode-pa.googleapis.com or cloudcode-pa.googleapis.com).
func IsCloudCodeV1InternalHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if h == "cloudcode-pa.googleapis.com" {
		return true
	}
	return strings.HasSuffix(h, "-cloudcode-pa.googleapis.com") ||
		strings.HasSuffix(h, ".cloudcode-pa.googleapis.com") ||
		strings.HasSuffix(h, "-cloudcode-pa.sandbox.googleapis.com") ||
		strings.HasSuffix(h, ".cloudcode-pa.sandbox.googleapis.com")
}

// HasAICodeScope reports whether scope contains the auth/aicode scope token.
func HasAICodeScope(scope string) bool {
	for _, token := range strings.Fields(scope) {
		if token == AICodeScope {
			return true
		}
	}
	return false
}

// HasRequiredAntigravityScopes reports whether scope includes both cloud-platform
// and userinfo.email scopes needed for login discovery and inference.
func HasRequiredAntigravityScopes(scope string) bool {
	var hasCloudPlatform, hasEmail bool
	for _, token := range strings.Fields(scope) {
		switch token {
		case "https://www.googleapis.com/auth/cloud-platform":
			hasCloudPlatform = true
		case "https://www.googleapis.com/auth/userinfo.email":
			hasEmail = true
		}
	}
	return hasCloudPlatform && hasEmail
}

// IsUnifiedOAuthScopeRefusal reports whether a Google OAuth /token response
// indicates a scope or policy refusal where retrying with UnifiedBusinessScopes
// may succeed.
func IsUnifiedOAuthScopeRefusal(status int, body []byte) bool {
	if (status != http.StatusBadRequest && status != http.StatusForbidden) || !gjson.ValidBytes(body) {
		return false
	}
	top := gjson.ParseBytes(body)
	code := top.Get("error")
	if !top.IsObject() || code.Type != gjson.String {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(code.Str)) {
	case "org_internal",
		"access_denied",
		"invalid_scope",
		"policy_enforced",
		"restricted_client",
		"access_not_configured",
		"admin_policy_enforced",
		"insufficient_scope_authorize":
		return true
	default:
		return false
	}
}

// IsTOSViolationReason reports whether a google.rpc.ErrorInfo reason (or
// persisted disabled_reason marker) represents a terminal Antigravity
// Terms-of-Service violation.
func IsTOSViolationReason(raw string) bool {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "TOS_VIOLATION",
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
		return true
	default:
		return false
	}
}

// UnifiedBusinessScopes defines the 5 core Antigravity OAuth scopes without
// auth/aicode, used when an org policy refuses auth/aicode.
var UnifiedBusinessScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

// Scopes defines the OAuth scopes required for Antigravity authentication
var Scopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
	AICodeScope,
}

// OAuth2 endpoints for Google authentication
const (
	TokenEndpoint    = "https://oauth2.googleapis.com/token"
	AuthEndpoint     = "https://accounts.google.com/o/oauth2/v2/auth"
	UserInfoEndpoint = "https://www.googleapis.com/oauth2/v2/userinfo?alt=json"
)

// Antigravity API configuration
const (
	APIEndpoint      = "https://cloudcode-pa.googleapis.com"
	DailyAPIEndpoint = "https://daily-cloudcode-pa.googleapis.com"
	APIVersion       = "v1internal"
)

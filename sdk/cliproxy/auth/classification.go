package auth

import (
	"strings"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

const (
	AuthKindAPIKey = "apikey"
	AuthKindOAuth  = "oauth"

	AuthSourceConfig      = "config"
	AuthSourceFile        = "file"
	AuthSourceGit         = "git"
	AuthSourceMemory      = "memory"
	AuthSourceObjectStore = "objectstore"
	AuthSourcePostgres    = "postgres"

	AttributeAPIKey               = "api_key"
	AttributeAuthKind             = "auth_kind"
	AttributeCodexAlphaSearch     = "codex_alpha_search"
	AttributeCodexDisableCloaking = "codex_disable_cloaking"
	AttributeConfigIndex          = "config_index"
	AttributePath                 = "path"
	AttributeRuntimeOnly          = "runtime_only"
	AttributeSource               = "source"
	AttributeSourceBackend        = "source_backend"
	AttributeWeight               = "weight"
)

// AuthKind returns the credential kind using explicit metadata first and legacy
// field-shape fallbacks second.
func (a *Auth) AuthKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a.authKindLocked()
}

func (a *Auth) authKindLocked() string {
	if a == nil {
		return ""
	}
	if isCodexUseSIWCLocked(a) {
		return AuthKindOAuth
	}
	if kind := explicitAuthKindLocked(a); kind != "" {
		return kind
	}
	if authAttributeLocked(a, AttributeAPIKey) != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadataLocked(a) {
		return AuthKindOAuth
	}
	return ""
}

func explicitAuthKindLocked(a *Auth) string {
	if a == nil {
		return ""
	}
	if kind := normalizeAuthKind(authAttributeLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if kind := normalizeAuthKind(authMetadataStringLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	return ""
}

// AuthSourceKind returns where the Auth entry came from at runtime.
func (a *Auth) AuthSourceKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()

	if a == nil {
		return ""
	}
	if strings.EqualFold(authAttributeLocked(a, AttributeRuntimeOnly), "true") {
		return AuthSourceMemory
	}
	if source := normalizeAuthSourceKind(authAttributeLocked(a, AttributeSourceBackend)); source != "" {
		return source
	}
	source := authAttributeLocked(a, AttributeSource)
	if source != "" {
		sourceLower := strings.ToLower(source)
		if strings.HasPrefix(sourceLower, AuthSourceConfig+":") {
			return AuthSourceConfig
		}
		if normalized := normalizeAuthSourceKind(source); normalized != "" {
			return normalized
		}
		return AuthSourceFile
	}
	if authAttributeLocked(a, AttributePath) != "" {
		return AuthSourceFile
	}
	if strings.TrimSpace(a.FileName) != "" {
		return AuthSourceFile
	}
	return ""
}

func normalizeAuthKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AuthKindAPIKey, "api_key", "api-key":
		return AuthKindAPIKey
	case AuthKindOAuth, "oauth2":
		return AuthKindOAuth
	default:
		return ""
	}
}

func normalizeAuthSourceKind(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case AuthSourceConfig:
		return AuthSourceConfig
	case AuthSourceFile, "filesystem":
		return AuthSourceFile
	case AuthSourceGit:
		return AuthSourceGit
	case AuthSourceMemory, "runtime", "runtime_only":
		return AuthSourceMemory
	case AuthSourceObjectStore, "object-store":
		return AuthSourceObjectStore
	case AuthSourcePostgres, "postgresql", "database", "db":
		return AuthSourcePostgres
	default:
		return ""
	}
}

func authHasOAuthMetadataLocked(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataStringLocked(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	if siwc, ok := auth.Metadata["siwc"].(map[string]any); ok && len(siwc) > 0 {
		return true
	}
	if sa, ok := auth.Metadata["service_account"].(map[string]any); ok && len(sa) > 0 {
		return true
	}
	return false
}

func authAttribute(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authAttributeLocked(auth, key)
}

func authAttributeLocked(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataString(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authMetadataStringLocked(auth, key)
}

func authMetadataStringLocked(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	switch value := auth.Metadata[key].(type) {
	case string:
		return strings.TrimSpace(value)
	default:
		return ""
	}
}

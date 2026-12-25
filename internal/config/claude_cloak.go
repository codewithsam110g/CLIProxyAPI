package config

import (
	"fmt"
	"strings"
)

const (
	// ClaudeCloakCacheTTL5m keeps cloaked default cache_control markers on the 5-minute pool (omitting ttl and extended-cache-ttl beta).
	ClaudeCloakCacheTTL5m = "5m"
	// ClaudeCloakCacheTTL1h upgrades cloaked default cache_control markers to the 1-hour pool (pairing with extended-cache-ttl beta).
	ClaudeCloakCacheTTL1h = "1h"
)

// NormalizeClaudeCloakCacheTTL maps a raw configured cloak cache TTL to its
// canonical form. An empty value returns ("", true) to indicate unset/default.
// An unrecognized value returns ("", false).
func NormalizeClaudeCloakCacheTTL(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case ClaudeCloakCacheTTL5m:
		return ClaudeCloakCacheTTL5m, true
	case ClaudeCloakCacheTTL1h:
		return ClaudeCloakCacheTTL1h, true
	default:
		return "", false
	}
}

// ValidateClaudeCloakCacheTTL reports an error for unsupported cloak cache TTL values.
func ValidateClaudeCloakCacheTTL(raw string) error {
	if _, ok := NormalizeClaudeCloakCacheTTL(raw); !ok {
		return fmt.Errorf(
			"unsupported cloak cache-ttl %q (supported: %q, %q, or empty)",
			strings.TrimSpace(raw),
			ClaudeCloakCacheTTL5m,
			ClaudeCloakCacheTTL1h,
		)
	}
	return nil
}

package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

func portalGuardHeaders(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", corsExposedResponseHeadersJoined)
	h.Set("Cache-Control", "no-store")
	h.Set("X-CPA-VERSION", buildinfo.Version)
	h.Set("X-CPA-COMMIT", buildinfo.Commit)
	h.Set("X-CPA-BUILD-DATE", buildinfo.BuildDate)
	h.Set("X-CPA-SUPPORT-PLUGIN", pluginhost.SupportPluginHeaderValue())
}

func portalHeaderPresent(h http.Header, key string) bool {
	for k := range h {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
func portalRequestDenied(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return false
	}
	if !portalHeaderPresent(r.Header, "X-Portal-Session") {
		return false
	}
	if portalHeaderPresent(r.Header, "Authorization") || portalHeaderPresent(r.Header, "X-Management-Key") {
		return true
	}
	values := r.Header.Values("X-Portal-Session")
	if len(values) != 1 || values[0] == "" {
		return true
	}
	path := r.URL.EscapedPath()
	return !((r.Method == http.MethodGet && (path == "/v8/management/portal/session" || path == "/v8/management/portal/status")) || (r.Method == http.MethodPost && path == "/v8/management/portal/logout"))
}
func portalGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if portalRequestDenied(c.Request) {
			portalGuardHeaders(c.Writer.Header())
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{"code": "portal_forbidden", "message": "Access denied."}})
			return
		}
		c.Next()
	}
}

func (s *Server) portalAvailabilityMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg := s.getConfig()
		if cfg == nil || cfg.Home.Enabled || !s.managementRoutesEnabled.Load() {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "portal_unavailable", "message": "Portal is unavailable."}})
			return
		}
		c.Next()
	}
}
func portalGuardHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if portalRequestDenied(r) {
			portalGuardHeaders(w.Header())
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"portal_forbidden","message":"Access denied."}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

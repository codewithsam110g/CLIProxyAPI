package management

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/portalaccess"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const portalHeader = "X-Portal-Session"

type portalBucket struct {
	count int
	until time.Time
}
type portalThrottle struct {
	mu      sync.Mutex
	buckets map[string]portalBucket
}

func (t *portalThrottle) reserve(ip, name string, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buckets == nil {
		t.buckets = map[string]portalBucket{}
	}
	for k, v := range t.buckets {
		if !now.Before(v.until) {
			delete(t.buckets, k)
		}
	}
	keys := []string{"i:" + ip, "u:" + ip + "\x00" + strings.ToLower(strings.TrimSpace(name))}
	limits := []int{30, 5}
	for i, k := range keys {
		if b, ok := t.buckets[k]; ok && b.count >= limits[i] {
			return b.until.Sub(now)
		}
	}
	needed := 0
	for _, k := range keys {
		if _, ok := t.buckets[k]; !ok {
			needed++
		}
	}
	if len(t.buckets)+needed > 1024 {
		wait := 5 * time.Minute
		for _, b := range t.buckets {
			if remaining := b.until.Sub(now); remaining < wait {
				wait = remaining
			}
		}
		return wait
	}
	for _, k := range keys {
		b := t.buckets[k]
		if b.until.IsZero() {
			b.until = now.Add(5 * time.Minute)
		}
		b.count++
		t.buckets[k] = b
	}
	return 0
}
func (t *portalThrottle) success(ip, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range []string{"i:" + ip, "u:" + ip + "\x00" + strings.ToLower(strings.TrimSpace(name))} {
		if bucket, ok := t.buckets[key]; ok {
			bucket.count--
			if bucket.count <= 0 {
				delete(t.buckets, key)
			} else {
				t.buckets[key] = bucket
			}
		}
	}
}

type portalPrincipal struct {
	ID           string   `json:"id"`
	Username     string   `json:"username"`
	Role         string   `json:"role"`
	Capabilities []string `json:"capabilities"`
}

func viewerPrincipal(u portalaccess.User) portalPrincipal {
	return portalPrincipal{u.ID, u.Username, "viewer", []string{"status:read"}}
}

var ownerPrincipal = portalPrincipal{"owner", "Owner", "admin", []string{"status:read", "viewers:manage"}}

func portalError(c *gin.Context, status int, code, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": msg}})
}
func portalFailure(c *gin.Context, e error) {
	switch {
	case errors.Is(e, portalaccess.ErrInvalid):
		portalError(c, 400, "portal_invalid_request", "Invalid request.")
	case errors.Is(e, portalaccess.ErrExists):
		portalError(c, 409, "portal_user_exists", "User already exists.")
	case errors.Is(e, portalaccess.ErrNotFound):
		portalError(c, 404, "portal_not_found", "Resource not found.")
	case errors.Is(e, portalaccess.ErrAuthentication):
		portalError(c, 401, "portal_session_invalid", "Session is invalid.")
	default:
		portalError(c, 503, "portal_unavailable", "Portal is unavailable.")
	}
}
func portalBody(c *gin.Context, v any) bool {
	r := http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if e := dec.Decode(v); e != nil {
		portalFailure(c, portalaccess.ErrInvalid)
		return false
	}
	var extra any
	if e := dec.Decode(&extra); e != io.EOF {
		portalFailure(c, portalaccess.ErrInvalid)
		return false
	}
	return true
}
func (h *Handler) portalRemoteAllowed(c *gin.Context) bool {
	ip := c.ClientIP()
	if ip == "127.0.0.1" || ip == "::1" {
		return true
	}
	h.mu.Lock()
	allowed := h.cfg != nil && h.cfg.RemoteManagement.AllowRemote
	h.mu.Unlock()
	return allowed || h.allowRemoteOverride
}
func (h *Handler) PortalBase() gin.HandlerFunc {
	return func(c *gin.Context) {
		h.mu.Lock()
		if h.cfg != nil && h.portal != nil {
			h.portal.UpdateAuthDir(h.cfg.AuthDir)
		}
		h.mu.Unlock()
		c.Header("X-CPA-VERSION", buildinfo.Version)
		c.Header("X-CPA-COMMIT", buildinfo.Commit)
		c.Header("X-CPA-BUILD-DATE", buildinfo.BuildDate)
		c.Header("X-CPA-SUPPORT-PLUGIN", pluginhost.SupportPluginHeaderValue())
		c.Header("Cache-Control", "no-store")
		if !h.portalRemoteAllowed(c) {
			portalError(c, 403, "portal_forbidden", "Access denied.")
			return
		}
		c.Next()
	}
}
func headerPresent(h http.Header, key string) bool {
	for k := range h {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
func (h *Handler) PortalAuth(ownerOnly bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		values := c.Request.Header.Values(portalHeader)
		present := headerPresent(c.Request.Header, portalHeader)
		if present {
			if ownerOnly || len(values) != 1 || values[0] == "" || headerPresent(c.Request.Header, "Authorization") || headerPresent(c.Request.Header, "X-Management-Key") {
				portalError(c, 403, "portal_forbidden", "Access denied.")
				return
			}
			u, exp, e := h.portal.Session(values[0])
			if e != nil {
				portalFailure(c, e)
				return
			}
			c.Set("portalPrincipal", viewerPrincipal(u))
			c.Set("portalExpiry", exp)
			c.Set("portalToken", values[0])
			c.Next()
			return
		}
		provided := c.GetHeader("Authorization")
		if provided != "" {
			parts := strings.SplitN(provided, " ", 2)
			if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
				provided = parts[1]
			}
		}
		if provided == "" {
			provided = c.GetHeader("X-Management-Key")
		}
		ip := c.ClientIP()
		ok, status, _ := h.AuthenticateManagementKey(ip, ip == "127.0.0.1" || ip == "::1", provided)
		if !ok {
			portalError(c, status, "portal_forbidden", "Access denied.")
			return
		}
		c.Set("portalPrincipal", ownerPrincipal)
		c.Next()
	}
}
func (h *Handler) PortalLogin(c *gin.Context) {
	if headerPresent(c.Request.Header, portalHeader) || headerPresent(c.Request.Header, "Authorization") || headerPresent(c.Request.Header, "X-Management-Key") {
		portalError(c, 403, "portal_forbidden", "Access denied.")
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !portalBody(c, &in) {
		return
	}
	if len(in.Username) > 256 || len(in.Password) > 1024 {
		portalFailure(c, portalaccess.ErrInvalid)
		return
	}
	if wait := h.portalThrottle.reserve(c.ClientIP(), in.Username, time.Now()); wait > 0 {
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		portalError(c, 429, "portal_login_throttled", "Try again later.")
		return
	}
	token, u, expiry, e := h.portal.Login(in.Username, in.Password)
	if errors.Is(e, portalaccess.ErrAuthentication) {
		portalError(c, 401, "portal_authentication_failed", "Authentication failed.")
		return
	}
	if e != nil {
		portalFailure(c, e)
		return
	}
	h.portalThrottle.success(c.ClientIP(), in.Username)
	c.JSON(200, gin.H{"session_token": token, "expires_at": expiry, "principal": viewerPrincipal(u)})
}
func (h *Handler) PortalSession(c *gin.Context) {
	p, _ := c.Get("portalPrincipal")
	expiry, _ := c.Get("portalExpiry")
	c.JSON(200, gin.H{"principal": p, "expires_at": expiry})
}
func (h *Handler) PortalLogout(c *gin.Context) {
	v, ok := c.Get("portalToken")
	if !ok {
		portalError(c, 403, "portal_forbidden", "Access denied.")
		return
	}
	if e := h.portal.Logout(v.(string)); e != nil {
		portalFailure(c, e)
		return
	}
	c.Status(204)
}
func (h *Handler) PortalUsers(c *gin.Context) {
	if c.Request.Method == "GET" {
		users, e := h.portal.List()
		if e != nil {
			portalFailure(c, e)
			return
		}
		c.JSON(200, gin.H{"users": users})
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !portalBody(c, &in) {
		return
	}
	u, e := h.portal.Create(in.Username, in.Password)
	if e != nil {
		portalFailure(c, e)
		return
	}
	c.JSON(201, gin.H{"user": u})
}
func (h *Handler) PortalUser(c *gin.Context) {
	id := c.Param("id")
	if c.Request.Method == "DELETE" {
		if e := h.portal.Delete(id); e != nil {
			portalFailure(c, e)
			return
		}
		c.Status(204)
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if !portalBody(c, &in) {
		return
	}
	if in.Enabled == nil {
		portalFailure(c, portalaccess.ErrInvalid)
		return
	}
	u, e := h.portal.Enable(id, *in.Enabled)
	if e != nil {
		portalFailure(c, e)
		return
	}
	c.JSON(200, gin.H{"user": u})
}
func (h *Handler) PortalPassword(c *gin.Context) {
	var in struct {
		Password string `json:"password"`
	}
	if !portalBody(c, &in) {
		return
	}
	if e := h.portal.Reset(c.Param("id"), in.Password); e != nil {
		portalFailure(c, e)
		return
	}
	c.Status(204)
}

type portalStatusAccount struct {
	ID           string                  `json:"id"`
	Label        string                  `json:"label"`
	Provider     string                  `json:"provider"`
	Availability string                  `json:"availability"`
	ModelCount   *int                    `json:"model_count"`
	Windows      []coreauth.PortalWindow `json:"windows"`
}
type portalLabelAccount struct {
	ID         string `json:"id"`
	AuthID     string `json:"auth_id"`
	AdminLabel string `json:"admin_label"`
	Provider   string `json:"provider"`
	Label      string `json:"label"`
}

func (h *Handler) portalAccounts() (rows []coreauth.PortalAccount, refs, labels map[string]string, truncated bool, err error) {
	rows, available := h.authManager.PortalAccounts(time.Now())
	if !available {
		return nil, nil, nil, false, portalaccess.ErrUnavailable
	}
	if len(rows) > 256 {
		rows = rows[:256]
		truncated = true
	}
	ids := make([]string, 0, len(rows))
	for _, a := range rows {
		ids = append(ids, a.ID)
	}
	refs, labels, err = h.portal.References(ids)
	return
}
func (h *Handler) PortalStatus(c *gin.Context) {
	rows, refs, labels, truncated, e := h.portalAccounts()
	if e != nil {
		portalFailure(c, e)
		return
	}
	out := make([]portalStatusAccount, 0, len(rows))
	counts := map[string]int{}
	for _, a := range rows {
		counts[a.Provider]++
		label := labels[refs[a.ID]]
		if label == "" {
			label = strings.ToUpper(a.Provider[:1]) + a.Provider[1:] + " account " + strconv.Itoa(counts[a.Provider])
		}
		out = append(out, portalStatusAccount{ID: refs[a.ID], Label: label, Provider: a.Provider, Availability: a.Availability, Windows: a.Windows})
	}
	c.JSON(200, gin.H{"server_time": time.Now().UTC(), "available": true, "truncated": truncated, "accounts": out})
}
func (h *Handler) PortalLabels(c *gin.Context) {
	rows, refs, labels, _, e := h.portalAccounts()
	if e != nil {
		portalFailure(c, e)
		return
	}
	if c.Request.Method == "GET" {
		out := make([]portalLabelAccount, 0, len(rows))
		for _, a := range rows {
			out = append(out, portalLabelAccount{refs[a.ID], a.ID, a.AdminLabel, a.Provider, labels[refs[a.ID]]})
		}
		c.JSON(200, gin.H{"accounts": out})
		return
	}
	var in struct {
		Label *string `json:"label"`
	}
	if !portalBody(c, &in) {
		return
	}
	if in.Label == nil || !utf8.ValidString(*in.Label) || utf8.RuneCountInString(*in.Label) > 64 {
		portalFailure(c, portalaccess.ErrInvalid)
		return
	}
	for _, ch := range *in.Label {
		if !unicode.IsPrint(ch) {
			portalFailure(c, portalaccess.ErrInvalid)
			return
		}
	}
	id := c.Param("id")
	found := false
	for _, ref := range refs {
		if ref == id {
			found = true
			break
		}
	}
	if !found {
		portalFailure(c, portalaccess.ErrNotFound)
		return
	}
	if e = h.portal.SetLabel(id, *in.Label); e != nil {
		portalFailure(c, e)
		return
	}
	c.Status(204)
}
func (h *Handler) ClosePortal() error {
	if h == nil || h.portal == nil {
		return nil
	}
	return h.portal.Close()
}

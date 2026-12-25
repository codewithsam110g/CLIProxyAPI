package observability

import (
	"context"
	"strings"
	"sync"
)

type requestCaptureContextKey struct{}

// RequestCapture accumulates routing, attempt, and canonical token usage
// metadata across the lifetime of a single model request without import cycles.
type RequestCapture struct {
	mu                sync.Mutex
	requestID         string
	sessionID         string
	parentSessionID   string
	callerScope       string
	clientIP          string
	requestedModel    string
	servingModel      string
	provider          string
	authID            string
	accountLabel      string
	routeReason       string
	attemptCount      uint16
	inputTokens       int64
	cacheReadTokens   int64
	cacheWriteTokens  int64
	outputTokens      int64
	reasoningTokens   int64
	usageQuality      string
	hasCanonicalUsage bool
}

// CaptureSnapshot is an immutable snapshot of a RequestCapture.
type CaptureSnapshot struct {
	RequestID         string
	SessionID         string
	ParentSessionID   string
	CallerScope       string
	ClientIP          string
	RequestedModel    string
	ServingModel      string
	Provider          string
	AuthID            string
	AccountLabel      string
	RouteReason       string
	AttemptCount      uint16
	InputTokens       int64
	CacheReadTokens   int64
	CacheWriteTokens  int64
	OutputTokens      int64
	ReasoningTokens   int64
	UsageQuality      string
	HasCanonicalUsage bool
}

// NewRequestCapture creates a per-request capture carrier.
func NewRequestCapture(requestID string) *RequestCapture {
	return &RequestCapture{requestID: strings.TrimSpace(requestID)}
}

// WithRequestCapture attaches cap to ctx.
func WithRequestCapture(ctx context.Context, cap *RequestCapture) context.Context {
	if cap == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestCaptureContextKey{}, cap)
}

// RequestCaptureFromContext retrieves the active RequestCapture from ctx, if any.
func RequestCaptureFromContext(ctx context.Context) *RequestCapture {
	if ctx == nil {
		return nil
	}
	cap, _ := ctx.Value(requestCaptureContextKey{}).(*RequestCapture)
	return cap
}

// RequestID returns the captured request ID.
func (c *RequestCapture) RequestID() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requestID
}

// SetIdentity records non-empty session and caller scope values.
func (c *RequestCapture) SetIdentity(sessionID, parentSessionID, callerScope, clientIP string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v := strings.TrimSpace(sessionID); v != "" {
		c.sessionID = v
	}
	if v := strings.TrimSpace(parentSessionID); v != "" {
		c.parentSessionID = v
	}
	if v := strings.TrimSpace(callerScope); v != "" {
		c.callerScope = v
	}
	if v := strings.TrimSpace(clientIP); v != "" {
		c.clientIP = v
	}
}

// SetRouting records non-empty routing and selected-account metadata.
func (c *RequestCapture) SetRouting(provider, authID, accountLabel, requestedModel, servingModel, routeReason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v := strings.TrimSpace(provider); v != "" {
		c.provider = v
	}
	if v := strings.TrimSpace(authID); v != "" {
		c.authID = v
	}
	if v := strings.TrimSpace(accountLabel); v != "" {
		c.accountLabel = v
	}
	if v := strings.TrimSpace(requestedModel); v != "" {
		c.requestedModel = v
	}
	if v := strings.TrimSpace(servingModel); v != "" {
		c.servingModel = v
	}
	if v := strings.TrimSpace(routeReason); v != "" {
		c.routeReason = v
	}
}

// NextAttemptIndex increments and returns the 1-based attempt index.
func (c *RequestCapture) NextAttemptIndex() uint16 {
	if c == nil {
		return 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attemptCount++
	return c.attemptCount
}

// SetUsage records canonical token usage from the usage accounting pipeline.
func (c *RequestCapture) SetUsage(input, cacheRead, cacheWrite, output, reasoning int64, quality string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inputTokens = input
	c.cacheReadTokens = cacheRead
	c.cacheWriteTokens = cacheWrite
	c.outputTokens = output
	c.reasoningTokens = reasoning
	c.usageQuality = strings.TrimSpace(quality)
	c.hasCanonicalUsage = true
}

// Snapshot returns a copy of the captured fields.
func (c *RequestCapture) Snapshot() CaptureSnapshot {
	if c == nil {
		return CaptureSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return CaptureSnapshot{
		RequestID:         c.requestID,
		SessionID:         c.sessionID,
		ParentSessionID:   c.parentSessionID,
		CallerScope:       c.callerScope,
		ClientIP:          c.clientIP,
		RequestedModel:    c.requestedModel,
		ServingModel:      c.servingModel,
		Provider:          c.provider,
		AuthID:            c.authID,
		AccountLabel:      c.accountLabel,
		RouteReason:       c.routeReason,
		AttemptCount:      c.attemptCount,
		InputTokens:       c.inputTokens,
		CacheReadTokens:   c.cacheReadTokens,
		CacheWriteTokens:  c.cacheWriteTokens,
		OutputTokens:      c.outputTokens,
		ReasoningTokens:   c.reasoningTokens,
		UsageQuality:      c.usageQuality,
		HasCanonicalUsage: c.hasCanonicalUsage,
	}
}

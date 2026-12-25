package management

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	log "github.com/sirupsen/logrus"
)

// maxObservabilityIngestBytes bounds one manual ingest request body.
const maxObservabilityIngestBytes = 32 << 20

// observabilityStreamKeepAlive is how often an idle live stream sends a comment so
// that intermediaries keep the connection open. Tests shorten it.
var observabilityStreamKeepAlive = 25 * time.Second

// SetObservability configures the durable ClickHouse observability recorder and query service.
func (h *Handler) SetObservability(recorder observability.Recorder, query *observability.QueryService) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.obsRecorder = recorder
	h.obsQuery = query
	h.mu.Unlock()
}

func (h *Handler) observabilityQuery() (observability.Recorder, *observability.QueryService) {
	if h == nil {
		return nil, nil
	}
	h.mu.Lock()
	rec := h.obsRecorder
	q := h.obsQuery
	h.mu.Unlock()
	return rec, q
}

func parseOptionalTimeParam(raw string) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.000",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		if ms > 1e12 {
			u := time.UnixMilli(ms).UTC()
			return &u, nil
		}
		u := time.Unix(ms, 0).UTC()
		return &u, nil
	}
	return nil, errors.New("invalid timestamp format")
}

func parseIntParam(raw string, fallback int) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func handleObsQueryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, observability.ErrDisabled):
		c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": false, "error": err.Error()})
	case errors.Is(err, observability.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "request not found"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": true, "error": "observability query failed", "detail": err.Error()})
	}
}

func (h *Handler) requireObsQuery(c *gin.Context) *observability.QueryService {
	rec, q := h.observabilityQuery()
	if q == nil || !q.Enabled() || (rec != nil && !rec.Enabled()) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": false, "error": observability.ErrDisabled.Error()})
		return nil
	}
	return q
}

// GetObservabilityHealth handles GET /v8/management/observability/history/health.
func (h *Handler) GetObservabilityHealth(c *gin.Context) {
	rec, q := h.observabilityQuery()
	if q != nil {
		c.JSON(http.StatusOK, q.Health(c.Request.Context()))
		return
	}
	if rec != nil {
		c.JSON(http.StatusOK, rec.Health())
		return
	}
	c.JSON(http.StatusOK, observability.HealthStatus{Enabled: false, Reachable: false})
}

// GetObservabilitySummary handles GET /v8/management/observability/history/summary.
func (h *Handler) GetObservabilitySummary(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	fromTS, err := parseOptionalTimeParam(c.Query("from"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from parameter"})
		return
	}
	toTS, err := parseOptionalTimeParam(c.Query("to"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to parameter"})
		return
	}
	bucket := strings.ToLower(strings.TrimSpace(c.Query("bucket")))
	if bucket != "" && bucket != "minute" && bucket != "hour" && bucket != "day" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bucket must be minute, hour, or day"})
		return
	}
	resp, err := q.Summary(c.Request.Context(), observability.SummaryFilter{
		From:        fromTS,
		To:          toTS,
		Provider:    c.Query("provider"),
		Model:       c.Query("model"),
		AuthID:      c.Query("auth_id"),
		Source:      c.Query("source"),
		Bucket:      bucket,
		ClientIP:    c.Query("client_ip"),
		CallerScope: c.Query("caller_scope"),
		Project:     c.Query("project"),
	})
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// ListObservabilitySessions handles GET /v8/management/observability/history/sessions.
func (h *Handler) ListObservabilitySessions(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	fromTS, err := parseOptionalTimeParam(c.Query("from"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from parameter"})
		return
	}
	toTS, err := parseOptionalTimeParam(c.Query("to"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to parameter"})
		return
	}
	limit, err := parseIntParam(c.Query("limit"), 50)
	if err != nil || limit < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit parameter"})
		return
	}
	offset, err := parseIntParam(c.Query("offset"), 0)
	if err != nil || offset < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset parameter"})
		return
	}
	resp, err := q.ListSessions(c.Request.Context(), observability.SessionFilter{
		From:        fromTS,
		To:          toTS,
		Provider:    c.Query("provider"),
		Model:       c.Query("model"),
		AuthID:      c.Query("auth_id"),
		Source:      c.Query("source"),
		Query:       c.Query("q"),
		Limit:       limit,
		Offset:      offset,
		ClientIP:    c.Query("client_ip"),
		CallerScope: c.Query("caller_scope"),
		Project:     c.Query("project"),
	})
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// ListObservabilityRequests handles GET /v8/management/observability/history/requests.
func (h *Handler) ListObservabilityRequests(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	fromTS, err := parseOptionalTimeParam(c.Query("from"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from parameter"})
		return
	}
	toTS, err := parseOptionalTimeParam(c.Query("to"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to parameter"})
		return
	}
	var statusFilter *uint16
	if raw := strings.TrimSpace(c.Query("status")); raw != "" {
		v, errParse := strconv.ParseUint(raw, 10, 16)
		if errParse != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status parameter"})
			return
		}
		sc := uint16(v)
		statusFilter = &sc
	}
	var minTTFT *uint32
	if raw := strings.TrimSpace(c.Query("min_ttft_ms")); raw != "" {
		v, errParse := strconv.ParseUint(raw, 10, 32)
		if errParse != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid min_ttft_ms parameter"})
			return
		}
		m := uint32(v)
		minTTFT = &m
	}
	var maxCacheRatio *float64
	if raw := strings.TrimSpace(c.Query("max_cache_ratio")); raw != "" {
		v, errParse := strconv.ParseFloat(raw, 64)
		if errParse != nil || v < 0 || v > 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid max_cache_ratio parameter (must be 0..1)"})
			return
		}
		maxCacheRatio = &v
	}
	limit, err := parseIntParam(c.Query("limit"), 50)
	if err != nil || limit < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit parameter"})
		return
	}
	offset, err := parseIntParam(c.Query("offset"), 0)
	if err != nil || offset < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset parameter"})
		return
	}

	resp, err := q.ListRequests(c.Request.Context(), observability.RequestFilter{
		SessionID:     c.Query("session_id"),
		Model:         c.Query("model"),
		AuthID:        c.Query("auth_id"),
		Provider:      c.Query("provider"),
		Status:        statusFilter,
		Query:         c.Query("q"),
		From:          fromTS,
		To:            toTS,
		MinTTFTMS:     minTTFT,
		MaxCacheRatio: maxCacheRatio,
		Source:        c.Query("source"),
		ClientIP:      c.Query("client_ip"),
		CallerScope:   c.Query("caller_scope"),
		Project:       c.Query("project"),
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// IngestObservabilityHistory handles POST /v8/management/observability/history/ingest.
func (h *Handler) IngestObservabilityHistory(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	raw, errRead := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxObservabilityIngestBytes))
	if errRead != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(errRead, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "ingest body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read ingest body"})
		return
	}
	var req observability.IngestRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ingest JSON", "detail": err.Error()})
		return
	}
	resp, err := q.Ingest(c.Request.Context(), req)
	switch {
	case errors.Is(err, observability.ErrInvalidIngest):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, observability.ErrStoragePaused):
		c.JSON(http.StatusInsufficientStorage, gin.H{"error": err.Error()})
	case err != nil:
		handleObsQueryError(c, err)
	default:
		c.JSON(http.StatusOK, resp)
	}
}

// GetObservabilityStorage handles GET /v8/management/observability/history/storage.
func (h *Handler) GetObservabilityStorage(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	resp, err := q.Storage(c.Request.Context())
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// StreamObservabilityHistory handles GET /v8/management/observability/history/stream.
// It ends when the client disconnects or the recorder is closed or replaced.
func (h *Handler) StreamObservabilityHistory(c *gin.Context) {
	rec, _ := h.observabilityQuery()
	if rec == nil || !rec.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": false, "error": observability.ErrDisabled.Error()})
		return
	}
	events, cancel := rec.Subscribe()
	defer cancel()

	// A channel that is closed before anything was sent means the subscription was
	// refused, which can still be reported as a normal HTTP error.
	var first *observability.StreamEvent
	select {
	case ev, ok := <-events:
		if !ok {
			c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": true, "error": "observability stream is unavailable or has too many subscribers"})
			return
		}
		first = &ev
	default:
	}

	header := c.Writer.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	send := func(frame string) bool {
		if _, err := io.WriteString(c.Writer, frame); err != nil {
			return false
		}
		c.Writer.Flush()
		return true
	}
	sendEvent := func(ev observability.StreamEvent) bool {
		data, err := json.Marshal(ev)
		if err != nil {
			log.WithError(err).Debug("observability: encode stream event failed")
			return true
		}
		return send("event: " + ev.Type + "\ndata: " + string(data) + "\n\n")
	}

	if !send("event: ready\ndata: {\"enabled\":true}\n\n") {
		return
	}
	if first != nil && !sendEvent(*first) {
		return
	}
	ticker := time.NewTicker(observabilityStreamKeepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case ev, ok := <-events:
			if !ok || !sendEvent(ev) {
				return
			}
		case <-ticker.C:
			if !send(": keepalive\n\n") {
				return
			}
		}
	}
}

// GetObservabilityRequestDetail handles GET /v8/management/observability/history/requests/:id.
func (h *Handler) GetObservabilityRequestDetail(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	requestID := strings.TrimSpace(c.Param("id"))
	if requestID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request id is required"})
		return
	}
	resp, err := q.GetRequestDetail(c.Request.Context(), requestID)
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// ListObservabilityQuota handles GET /v8/management/observability/history/quota.
func (h *Handler) ListObservabilityQuota(c *gin.Context) {
	q := h.requireObsQuery(c)
	if q == nil {
		return
	}
	fromTS, err := parseOptionalTimeParam(c.Query("from"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from parameter"})
		return
	}
	toTS, err := parseOptionalTimeParam(c.Query("to"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to parameter"})
		return
	}
	limit, err := parseIntParam(c.Query("limit"), 50)
	if err != nil || limit < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit parameter"})
		return
	}
	offset, err := parseIntParam(c.Query("offset"), 0)
	if err != nil || offset < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset parameter"})
		return
	}
	resp, err := q.ListQuotaHistory(c.Request.Context(), observability.QuotaFilter{
		AuthID:     c.Query("auth_id"),
		Provider:   c.Query("provider"),
		WindowName: c.Query("window_name"),
		SessionID:  c.Query("session_id"),
		Model:      c.Query("model"),
		EventType:  c.Query("event_type"),
		Source:     c.Query("source"),
		From:       fromTS,
		To:         toTS,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		handleObsQueryError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

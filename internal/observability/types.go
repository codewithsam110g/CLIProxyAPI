// Package observability provides an optional, fail-open ClickHouse durable
// observability subsystem for model requests, upstream attempts, routing
// events, and quota samples.
package observability

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultClickHouseEndpoint is the default local ClickHouse HTTP endpoint.
	DefaultClickHouseEndpoint = "http://127.0.0.1:8123"
	// DefaultClickHouseDatabase is the default ClickHouse database name.
	DefaultClickHouseDatabase = "cliproxy_obs"
	// DefaultClickHouseUsername is the default ClickHouse username.
	DefaultClickHouseUsername = "default"
	// DefaultBatchSize is the default insert batch size.
	DefaultBatchSize = 100
	// DefaultFlushIntervalMs is the default background flush interval in milliseconds.
	DefaultFlushIntervalMs = 2000
	// DefaultMaxQueueItems is the default bounded async queue capacity.
	DefaultMaxQueueItems = 2048
	// DefaultMaxQueueBytes is the default 128 MiB bound on queued record memory.
	DefaultMaxQueueBytes int64 = 128 * 1024 * 1024
	// DefaultMaxDiskBytes is the default 16 GiB ClickHouse table storage cap.
	DefaultMaxDiskBytes int64 = 17179869184
	// DefaultMinFreeDiskBytes is the default 10 GiB host free-space reserve.
	DefaultMinFreeDiskBytes int64 = 10737418240
	// DefaultMaxBodyBytes is the default 16 MiB stored raw body limit.
	DefaultMaxBodyBytes = 16 * 1024 * 1024
	// DefaultMaxExtractBytes is how much of a request body is read for semantic
	// extraction before the stored raw body is cut down to the configured limit.
	DefaultMaxExtractBytes = 32 * 1024 * 1024
	// DefaultDiskCheckPath is the default filesystem path probed for free disk headroom.
	DefaultDiskCheckPath = "/"

	// SourceLive marks rows captured live by the running proxy.
	SourceLive = "live"
	// SourceBackfill marks rows imported offline by a backfill job.
	SourceBackfill = "backfill"
	// SourceT3Import marks rows imported from local T3 Code usage history.
	SourceT3Import = "t3_import"
	// SourceAgySync marks rows pushed by the Antigravity CLI sync agent.
	SourceAgySync = "agy_sync"

	// CaptureBodiesErrors stores raw wire bodies only for failed requests.
	CaptureBodiesErrors = "errors"
	// CaptureBodiesAll stores raw wire bodies for every request.
	CaptureBodiesAll = "all"
	// CaptureBodiesNone never stores raw wire bodies.
	CaptureBodiesNone = "none"

	// Protocol identifiers stored in obs_requests.protocol.
	ProtocolClaude          = "claude"
	ProtocolOpenAIChat      = "openai-chat"
	ProtocolOpenAIResponses = "openai-responses"
	ProtocolGemini          = "gemini"

	// ClickHouse table names.
	TableRequests     = "obs_requests"
	TableAttempts     = "obs_attempts"
	TableQuotaSamples = "obs_quota_samples"
	TableRouteEvents  = "obs_route_events"
)

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("observability record not found")
	// ErrDisabled is returned when observability history is queried while disabled.
	ErrDisabled = errors.New("observability history is disabled")
	// ErrInvalidIngest is returned when a manual ingest batch fails validation.
	ErrInvalidIngest = errors.New("invalid ingest request")
	// ErrStoragePaused is returned when the storage guardrail blocks manual ingest.
	ErrStoragePaused = errors.New("observability storage is paused")

	databaseNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)
)

// ClickHouseConfig configures the HTTP ClickHouse backend.
type ClickHouseConfig struct {
	Endpoint         string
	Database         string
	Username         string
	Password         string
	BatchSize        int
	FlushIntervalMs  int
	MaxQueueItems    int
	MaxQueueBytes    int64
	MaxDiskBytes     int64
	MinFreeDiskBytes int64
	CaptureBodies    bool
	// CaptureBodiesMode is "errors", "all", or "none". When empty it follows CaptureBodies.
	CaptureBodiesMode string
	// StripBase64Media replaces inline base64 media with a short placeholder.
	StripBase64Media bool
	// DeltaMessages stores only new messages after the first turn of a session.
	DeltaMessages bool
	MaxBodyBytes  int
	DiskCheckPath string
}

// EffectiveCaptureBodiesMode resolves the raw body capture mode. An explicit mode
// wins over CaptureBodies; unknown values are returned as is for Validate to reject.
func (c ClickHouseConfig) EffectiveCaptureBodiesMode() string {
	if mode := strings.ToLower(strings.TrimSpace(c.CaptureBodiesMode)); mode != "" {
		return mode
	}
	if c.CaptureBodies {
		return CaptureBodiesErrors
	}
	return CaptureBodiesNone
}

// ShouldStoreRawBodies reports whether raw wire bodies are stored for a request
// that finished with statusCode.
func ShouldStoreRawBodies(mode string, statusCode int) bool {
	switch mode {
	case CaptureBodiesAll:
		return true
	case CaptureBodiesErrors:
		return statusCode >= http.StatusBadRequest
	default:
		return false
	}
}

// Config configures the observability subsystem.
type Config struct {
	Enabled    bool
	ClickHouse ClickHouseConfig
}

// DefaultConfig returns the default disabled observability configuration.
func DefaultConfig() Config {
	return Config{
		Enabled: false,
		ClickHouse: ClickHouseConfig{
			Endpoint:          DefaultClickHouseEndpoint,
			Database:          DefaultClickHouseDatabase,
			Username:          DefaultClickHouseUsername,
			BatchSize:         DefaultBatchSize,
			FlushIntervalMs:   DefaultFlushIntervalMs,
			MaxQueueItems:     DefaultMaxQueueItems,
			MaxQueueBytes:     DefaultMaxQueueBytes,
			MaxDiskBytes:      DefaultMaxDiskBytes,
			MinFreeDiskBytes:  DefaultMinFreeDiskBytes,
			CaptureBodies:     true,
			CaptureBodiesMode: CaptureBodiesErrors,
			StripBase64Media:  true,
			DeltaMessages:     true,
			MaxBodyBytes:      DefaultMaxBodyBytes,
			DiskCheckPath:     DefaultDiskCheckPath,
		},
	}
}

// WithDefaults fills unset fields with defaults.
func (c Config) WithDefaults() Config {
	def := DefaultConfig()
	ch := c.ClickHouse
	ch.Endpoint = strings.TrimRight(strings.TrimSpace(ch.Endpoint), "/")
	if ch.Endpoint == "" {
		ch.Endpoint = def.ClickHouse.Endpoint
	}
	ch.Database = strings.TrimSpace(ch.Database)
	if ch.Database == "" {
		ch.Database = def.ClickHouse.Database
	}
	ch.Username = strings.TrimSpace(ch.Username)
	if ch.Username == "" {
		ch.Username = def.ClickHouse.Username
	}
	if ch.BatchSize <= 0 {
		ch.BatchSize = def.ClickHouse.BatchSize
	}
	if ch.FlushIntervalMs <= 0 {
		ch.FlushIntervalMs = def.ClickHouse.FlushIntervalMs
	}
	if ch.MaxQueueItems <= 0 {
		ch.MaxQueueItems = def.ClickHouse.MaxQueueItems
	}
	if ch.MaxQueueBytes <= 0 {
		ch.MaxQueueBytes = def.ClickHouse.MaxQueueBytes
	}
	if ch.MaxDiskBytes <= 0 {
		ch.MaxDiskBytes = def.ClickHouse.MaxDiskBytes
	}
	if ch.MinFreeDiskBytes <= 0 {
		ch.MinFreeDiskBytes = def.ClickHouse.MinFreeDiskBytes
	}
	ch.CaptureBodiesMode = ch.EffectiveCaptureBodiesMode()
	if ch.MaxBodyBytes <= 0 {
		ch.MaxBodyBytes = def.ClickHouse.MaxBodyBytes
	}
	ch.DiskCheckPath = strings.TrimSpace(ch.DiskCheckPath)
	if ch.DiskCheckPath == "" {
		ch.DiskCheckPath = def.ClickHouse.DiskCheckPath
	}
	c.ClickHouse = ch
	return c
}

// Validate checks that the ClickHouse endpoint and database identifier are safe and valid.
func (c Config) Validate() error {
	ch := c.WithDefaults().ClickHouse
	if !databaseNamePattern.MatchString(ch.Database) {
		return fmt.Errorf("invalid clickhouse database name %q: must match %s", ch.Database, databaseNamePattern.String())
	}
	parsed, err := url.Parse(ch.Endpoint)
	if err != nil {
		return fmt.Errorf("invalid clickhouse endpoint %q: %w", ch.Endpoint, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("invalid clickhouse endpoint scheme %q: must be http or https", parsed.Scheme)
	}
	if parsed.Host == "" {
		return fmt.Errorf("invalid clickhouse endpoint %q: host is required", ch.Endpoint)
	}
	switch ch.CaptureBodiesMode {
	case CaptureBodiesErrors, CaptureBodiesAll, CaptureBodiesNone:
	default:
		return fmt.Errorf("invalid clickhouse capture-bodies-mode %q: must be errors, all, or none", ch.CaptureBodiesMode)
	}
	return nil
}

// NormalizeSource returns a known source identifier, defaulting to SourceLive.
func NormalizeSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case SourceBackfill:
		return SourceBackfill
	case SourceT3Import:
		return SourceT3Import
	case SourceAgySync:
		return SourceAgySync
	default:
		return SourceLive
	}
}

// Recorder is the fail-open observability recording interface.
type Recorder interface {
	Enabled() bool
	RecordRequest(rec RequestRecord)
	RecordAttempt(rec AttemptRecord)
	RecordQuotaSample(rec QuotaSampleRecord)
	RecordRouteEvent(rec RouteEventRecord)
	// Subscribe returns a live feed of compact events and a function that ends it.
	// The channel is already closed when no subscription is available, and is closed
	// when the recorder closes. Slow subscribers miss events.
	Subscribe() (<-chan StreamEvent, func())
	Health() HealthStatus
	Close(ctx context.Context) error
}

// NoopRecorder is a zero-cost recorder used when observability is disabled.
type NoopRecorder struct{}

func (NoopRecorder) Enabled() bool                       { return false }
func (NoopRecorder) RecordRequest(RequestRecord)         {}
func (NoopRecorder) RecordAttempt(AttemptRecord)         {}
func (NoopRecorder) RecordQuotaSample(QuotaSampleRecord) {}
func (NoopRecorder) RecordRouteEvent(RouteEventRecord)   {}
func (NoopRecorder) Close(context.Context) error         { return nil }
func (NoopRecorder) Subscribe() (<-chan StreamEvent, func()) {
	return closedStream()
}
func (NoopRecorder) Health() HealthStatus {
	return HealthStatus{
		Enabled:   false,
		Reachable: false,
	}
}

// RequestRecord represents a single row in obs_requests.
type RequestRecord struct {
	TS                    time.Time `json:"ts"`
	Source                string    `json:"source"`
	RequestID             string    `json:"request_id"`
	SessionID             string    `json:"session_id"`
	ParentSessionID       string    `json:"parent_session_id"`
	CallerScope           string    `json:"caller_scope"`
	ClientIP              string    `json:"client_ip"`
	Project               string    `json:"project"`
	Endpoint              string    `json:"endpoint"`
	Protocol              string    `json:"protocol"`
	Stream                uint8     `json:"stream"`
	RequestedModel        string    `json:"requested_model"`
	ServingModel          string    `json:"serving_model"`
	Provider              string    `json:"provider"`
	AuthID                string    `json:"auth_id"`
	AccountLabel          string    `json:"account_label"`
	RouteReason           string    `json:"route_reason"`
	StatusCode            uint16    `json:"status_code"`
	ErrorClass            string    `json:"error_class"`
	ErrorMessage          string    `json:"error_message"`
	LatencyMS             uint32    `json:"latency_ms"`
	TTFTMS                uint32    `json:"ttft_ms"`
	AttemptCount          uint16    `json:"attempt_count"`
	InputTokens           int64     `json:"input_tokens"`
	CacheReadTokens       int64     `json:"cache_read_tokens"`
	CacheWriteTokens      int64     `json:"cache_write_tokens"`
	OutputTokens          int64     `json:"output_tokens"`
	ReasoningTokens       int64     `json:"reasoning_tokens"`
	UsageQuality          string    `json:"usage_quality"`
	SystemPrompt          string    `json:"system_prompt"`
	UserPreview           string    `json:"user_preview"`
	AssistantPreview      string    `json:"assistant_preview"`
	MessagesJSON          string    `json:"messages_json"`
	ResponseText          string    `json:"response_text"`
	ResponseThinking      string    `json:"response_thinking"`
	ResponseToolCallsJSON string    `json:"response_tool_calls_json"`
	RequestBodyJSON       string    `json:"request_body_json"`
	ResponseBodyJSON      string    `json:"response_body_json"`
	BodyTruncated         uint8     `json:"body_truncated"`
}

// AttemptRecord represents a single row in obs_attempts.
type AttemptRecord struct {
	TS               time.Time `json:"ts"`
	Source           string    `json:"source"`
	RequestID        string    `json:"request_id"`
	SessionID        string    `json:"session_id"`
	AttemptIndex     uint16    `json:"attempt_index"`
	Provider         string    `json:"provider"`
	AuthID           string    `json:"auth_id"`
	AccountLabel     string    `json:"account_label"`
	UpstreamModel    string    `json:"upstream_model"`
	ServingModel     string    `json:"serving_model"`
	StatusCode       uint16    `json:"status_code"`
	LatencyMS        uint32    `json:"latency_ms"`
	TTFTMS           uint32    `json:"ttft_ms"`
	RetryReason      string    `json:"retry_reason"`
	ErrorMessage     string    `json:"error_message"`
	InputTokens      int64     `json:"input_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	ReasoningTokens  int64     `json:"reasoning_tokens"`
}

// QuotaSampleRecord represents a single row in obs_quota_samples.
type QuotaSampleRecord struct {
	TS               time.Time  `json:"ts"`
	Source           string     `json:"source"`
	AuthID           string     `json:"auth_id"`
	AccountLabel     string     `json:"account_label"`
	Provider         string     `json:"provider"`
	WindowName       string     `json:"window_name"`
	RemainingPercent float64    `json:"remaining_percent"`
	ResetAt          *time.Time `json:"reset_at"`
	QuotaStopped     uint8      `json:"quota_stopped"`
	QuotaExhausted   uint8      `json:"quota_exhausted"`
	StopReason       string     `json:"stop_reason"`
}

// RouteEventRecord represents a single row in obs_route_events.
type RouteEventRecord struct {
	TS              time.Time `json:"ts"`
	Source          string    `json:"source"`
	SessionID       string    `json:"session_id"`
	ParentSessionID string    `json:"parent_session_id"`
	Model           string    `json:"model"`
	Provider        string    `json:"provider"`
	EventType       string    `json:"event_type"`
	FromAuthID      string    `json:"from_auth_id"`
	ToAuthID        string    `json:"to_auth_id"`
	Reason          string    `json:"reason"`
}

// HealthStatus describes observability subsystem health, storage usage, and gap counters.
type HealthStatus struct {
	Enabled            bool      `json:"enabled"`
	Reachable          bool      `json:"reachable"`
	SchemaReady        bool      `json:"schema_ready"`
	StoragePaused      bool      `json:"storage_paused"`
	StoragePauseReason string    `json:"storage_pause_reason,omitempty"`
	Endpoint           string    `json:"endpoint,omitempty"`
	Database           string    `json:"database,omitempty"`
	DBBytesUsed        uint64    `json:"db_bytes_used"`
	MaxDiskBytes       int64     `json:"max_disk_bytes"`
	FreeDiskBytes      uint64    `json:"free_disk_bytes"`
	MinFreeDiskBytes   int64     `json:"min_free_disk_bytes"`
	QueueDepth         int       `json:"queue_depth"`
	QueueCapacity      int       `json:"queue_capacity"`
	QueueBytes         int64     `json:"queue_bytes"`
	QueueMaxBytes      int64     `json:"queue_max_bytes"`
	EnqueuedTotal      uint64    `json:"enqueued_total"`
	WrittenTotal       uint64    `json:"written_total"`
	DroppedQueueFull   uint64    `json:"dropped_queue_full"`
	DroppedDiskLimit   uint64    `json:"dropped_disk_limit"`
	DroppedWriteError  uint64    `json:"dropped_write_error"`
	LastFlushAt        time.Time `json:"last_flush_at,omitempty"`
	LastError          string    `json:"last_error,omitempty"`
	// FirstLiveTS is the oldest live request row, used as the backfill cutoff.
	FirstLiveTS *time.Time `json:"first_live_ts,omitempty"`
}

// SummaryFilter scopes aggregate summary queries.
type SummaryFilter struct {
	From        *time.Time
	To          *time.Time
	Provider    string
	Model       string
	AuthID      string
	Source      string
	ClientIP    string
	CallerScope string
	Project     string
	Bucket      string // "minute", "hour", "day" (default "hour")
}

// SummaryTotals holds aggregate counts, tokens, cache hit ratio, and latencies.
type SummaryTotals struct {
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
	P50LatencyMS     float64 `json:"p50_latency_ms"`
	P95LatencyMS     float64 `json:"p95_latency_ms"`
	AvgTTFTMS        float64 `json:"avg_ttft_ms"`
	P50TTFTMS        float64 `json:"p50_ttft_ms"`
	P95TTFTMS        float64 `json:"p95_ttft_ms"`
}

// ModelSummaryItem summarizes usage for one serving/requested model.
type ModelSummaryItem struct {
	Model            string  `json:"model"`
	Provider         string  `json:"provider"`
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
	AvgTTFTMS        float64 `json:"avg_ttft_ms"`
}

// AccountSummaryItem summarizes usage for one upstream account.
type AccountSummaryItem struct {
	AuthID           string  `json:"auth_id"`
	AccountLabel     string  `json:"account_label"`
	Provider         string  `json:"provider"`
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
	AvgTTFTMS        float64 `json:"avg_ttft_ms"`
}

// ProjectSummaryItem summarizes usage for one workspace/project.
type ProjectSummaryItem struct {
	Project          string  `json:"project"`
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
	AvgTTFTMS        float64 `json:"avg_ttft_ms"`
}

// SeriesPoint holds one time-bucketed histogram point.
type SeriesPoint struct {
	Bucket           time.Time `json:"bucket"`
	Requests         uint64    `json:"requests"`
	Errors           uint64    `json:"errors"`
	InputTokens      int64     `json:"input_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	ReasoningTokens  int64     `json:"reasoning_tokens"`
	CacheHitRatio    float64   `json:"cache_hit_ratio"`
	AvgLatencyMS     float64   `json:"avg_latency_ms"`
	AvgTTFTMS        float64   `json:"avg_ttft_ms"`
	P95TTFTMS        float64   `json:"p95_ttft_ms"`
}

// ClientSummaryItem summarizes usage for one client IP / caller scope pair.
type ClientSummaryItem struct {
	ClientIP         string  `json:"client_ip"`
	CallerScope      string  `json:"caller_scope"`
	Requests         uint64  `json:"requests"`
	Errors           uint64  `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CacheHitRatio    float64 `json:"cache_hit_ratio"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
	AvgTTFTMS        float64 `json:"avg_ttft_ms"`
}

// SummaryResponse is returned by GET /v8/management/observability/history/summary.
type SummaryResponse struct {
	Enabled   bool                 `json:"enabled"`
	Bucket    string               `json:"bucket"`
	Totals    SummaryTotals        `json:"totals"`
	ByModel   []ModelSummaryItem   `json:"by_model"`
	ByAccount []AccountSummaryItem `json:"by_account"`
	ByClient  []ClientSummaryItem  `json:"by_client"`
	ByProject []ProjectSummaryItem `json:"by_project"`
	Series    []SeriesPoint        `json:"series"`
}

// SessionFilter scopes session history queries.
type SessionFilter struct {
	From        *time.Time
	To          *time.Time
	Provider    string
	Model       string
	AuthID      string
	Source      string
	ClientIP    string
	CallerScope string
	Project     string
	Query       string
	Limit       int
	Offset      int
}

// SessionSummary summarizes a conversation session across requests.
type SessionSummary struct {
	SessionID            string    `json:"session_id"`
	ParentSessionID      string    `json:"parent_session_id"`
	CallerScope          string    `json:"caller_scope"`
	Project              string    `json:"project"`
	FirstTS              time.Time `json:"first_ts"`
	LastTS               time.Time `json:"last_ts"`
	RequestCount         uint64    `json:"request_count"`
	ErrorCount           uint64    `json:"error_count"`
	Models               []string  `json:"models"`
	Providers            []string  `json:"providers"`
	AuthIDs              []string  `json:"auth_ids"`
	ClientIPs            []string  `json:"client_ips"`
	InputTokens          int64     `json:"input_tokens"`
	CacheReadTokens      int64     `json:"cache_read_tokens"`
	CacheWriteTokens     int64     `json:"cache_write_tokens"`
	OutputTokens         int64     `json:"output_tokens"`
	ReasoningTokens      int64     `json:"reasoning_tokens"`
	CacheHitRatio        float64   `json:"cache_hit_ratio"`
	LastUserPreview      string    `json:"last_user_preview"`
	LastAssistantPreview string    `json:"last_assistant_preview"`
}

// SessionsResponse is returned by GET /v8/management/observability/history/sessions.
type SessionsResponse struct {
	Enabled  bool             `json:"enabled"`
	Sessions []SessionSummary `json:"sessions"`
	Total    uint64           `json:"total"`
	Limit    int              `json:"limit"`
	Offset   int              `json:"offset"`
}

// RequestFilter scopes request history queries.
type RequestFilter struct {
	SessionID     string
	Model         string
	AuthID        string
	Provider      string
	Status        *uint16
	Query         string
	From          *time.Time
	To            *time.Time
	MinTTFTMS     *uint32
	MaxCacheRatio *float64
	Source        string
	ClientIP      string
	CallerScope   string
	Project       string
	Limit         int
	Offset        int
}

// RequestSummaryItem is a compact row for list pagination.
type RequestSummaryItem struct {
	TS               time.Time `json:"ts"`
	Source           string    `json:"source"`
	RequestID        string    `json:"request_id"`
	SessionID        string    `json:"session_id"`
	ParentSessionID  string    `json:"parent_session_id"`
	CallerScope      string    `json:"caller_scope"`
	ClientIP         string    `json:"client_ip"`
	Project          string    `json:"project"`
	Endpoint         string    `json:"endpoint"`
	Protocol         string    `json:"protocol"`
	Stream           uint8     `json:"stream"`
	RequestedModel   string    `json:"requested_model"`
	ServingModel     string    `json:"serving_model"`
	Provider         string    `json:"provider"`
	AuthID           string    `json:"auth_id"`
	AccountLabel     string    `json:"account_label"`
	RouteReason      string    `json:"route_reason"`
	StatusCode       uint16    `json:"status_code"`
	ErrorClass       string    `json:"error_class"`
	ErrorMessage     string    `json:"error_message"`
	LatencyMS        uint32    `json:"latency_ms"`
	TTFTMS           uint32    `json:"ttft_ms"`
	AttemptCount     uint16    `json:"attempt_count"`
	InputTokens      int64     `json:"input_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	ReasoningTokens  int64     `json:"reasoning_tokens"`
	CacheHitRatio    float64   `json:"cache_hit_ratio"`
	UsageQuality     string    `json:"usage_quality"`
	UserPreview      string    `json:"user_preview"`
	AssistantPreview string    `json:"assistant_preview"`
	BodyTruncated    uint8     `json:"body_truncated"`
}

// RequestsResponse is returned by GET /v8/management/observability/history/requests.
type RequestsResponse struct {
	Enabled  bool                 `json:"enabled"`
	Requests []RequestSummaryItem `json:"requests"`
	Total    uint64               `json:"total"`
	Limit    int                  `json:"limit"`
	Offset   int                  `json:"offset"`
}

// RequestDetailResponse is returned by GET /v8/management/observability/history/requests/:id.
type RequestDetailResponse struct {
	Enabled     bool               `json:"enabled"`
	Request     RequestRecord      `json:"request"`
	Attempts    []AttemptRecord    `json:"attempts"`
	RouteEvents []RouteEventRecord `json:"route_events"`
}

// QuotaFilter scopes quota sample and route event timeline queries.
type QuotaFilter struct {
	AuthID     string
	Provider   string
	WindowName string
	SessionID  string
	Model      string
	EventType  string
	Source     string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

// QuotaResponse is returned by GET /v8/management/observability/history/quota.
type QuotaResponse struct {
	Enabled     bool                `json:"enabled"`
	Samples     []QuotaSampleRecord `json:"samples"`
	RouteEvents []RouteEventRecord  `json:"route_events"`
	Limit       int                 `json:"limit"`
	Offset      int                 `json:"offset"`
}

// IngestRequest is the body of POST /v8/management/observability/history/ingest.
type IngestRequest struct {
	Requests     []RequestRecord     `json:"requests"`
	QuotaSamples []QuotaSampleRecord `json:"quota_samples"`
}

// IngestResponse reports what a manual ingest call wrote and skipped.
type IngestResponse struct {
	InsertedRequests     int `json:"inserted_requests"`
	SkippedRequests      int `json:"skipped_requests"`
	InsertedQuotaSamples int `json:"inserted_quota_samples"`
	SkippedQuotaSamples  int `json:"skipped_quota_samples"`
}

// TableStorage describes the active on-disk parts of one ClickHouse table.
type TableStorage struct {
	Table                 string `json:"table"`
	Rows                  uint64 `json:"rows"`
	BytesOnDisk           uint64 `json:"bytes_on_disk"`
	DataCompressedBytes   uint64 `json:"data_compressed_bytes"`
	DataUncompressedBytes uint64 `json:"data_uncompressed_bytes"`
	Parts                 uint64 `json:"parts"`
}

// StorageResponse is returned by GET /v8/management/observability/history/storage.
type StorageResponse struct {
	Enabled    bool           `json:"enabled"`
	Database   string         `json:"database"`
	TotalBytes uint64         `json:"total_bytes"`
	Tables     []TableStorage `json:"tables"`
}

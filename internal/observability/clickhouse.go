package observability

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	chTimeLayout     = "2006-01-02 15:04:05.000"
	chRequestTimeout = 10 * time.Second
	// chMaxResponseBytes is the safety ceiling for query responses. One request
	// detail row carries messages, system prompt and both raw bodies, each
	// JSON-escaped, so it must be several times DefaultMaxExtractBytes.
	chMaxResponseBytes = 256 << 20
)

var allowedTables = map[string]struct{}{
	TableRequests:     {},
	TableAttempts:     {},
	TableQuotaSamples: {},
	TableRouteEvents:  {},
}

// Client is a pure-Go HTTP client for ClickHouse using JSONEachRow and ZSTD.
type Client struct {
	cfg        ClickHouseConfig
	httpClient *http.Client
	encPool    sync.Pool
}

// NewClient validates cfg and creates a ClickHouse HTTP client.
func NewClient(cfg Config) (*Client, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := &Client{
		cfg:        cfg.ClickHouse,
		httpClient: &http.Client{},
	}
	c.encPool = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if err != nil {
				return nil
			}
			return enc
		},
	}
	return c, nil
}

// Database returns the validated database name.
func (c *Client) Database() string {
	if c == nil {
		return ""
	}
	return c.cfg.Database
}

// Endpoint returns the configured ClickHouse HTTP endpoint.
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.cfg.Endpoint
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, chRequestTimeout)
}

func (c *Client) setAuthHeaders(req *http.Request) {
	if c.cfg.Username != "" {
		req.Header.Set("X-ClickHouse-User", c.cfg.Username)
	}
	if c.cfg.Password != "" {
		req.Header.Set("X-ClickHouse-Key", c.cfg.Password)
	}
}

func (c *Client) compressZSTD(src []byte) ([]byte, error) {
	var buf bytes.Buffer
	enc, _ := c.encPool.Get().(*zstd.Encoder)
	if enc == nil {
		var errNew error
		enc, errNew = zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if errNew != nil {
			return nil, fmt.Errorf("create zstd encoder: %w", errNew)
		}
	} else {
		enc.Reset(&buf)
	}
	if _, errWrite := enc.Write(src); errWrite != nil {
		_ = enc.Close()
		c.encPool.Put(enc)
		return nil, fmt.Errorf("zstd write: %w", errWrite)
	}
	if errClose := enc.Close(); errClose != nil {
		c.encPool.Put(enc)
		return nil, fmt.Errorf("zstd close: %w", errClose)
	}
	c.encPool.Put(enc)
	return buf.Bytes(), nil
}

// Ping checks whether the ClickHouse HTTP endpoint responds to /ping.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil {
		return errors.New("clickhouse client is nil")
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.Endpoint+"/ping", nil)
	if err != nil {
		return fmt.Errorf("build ping request: %w", err)
	}
	c.setAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse ping: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("clickhouse ping status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Exec executes a DDL or non-row-returning SQL statement against ClickHouse.
func (c *Client) Exec(ctx context.Context, query string, useDatabase bool) error {
	if c == nil {
		return errors.New("clickhouse client is nil")
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	u := c.cfg.Endpoint + "/"
	if useDatabase {
		q := url.Values{}
		q.Set("database", c.cfg.Database)
		u += "?" + q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(query))
	if err != nil {
		return fmt.Errorf("build exec request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	c.setAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse exec: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("clickhouse exec status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// EnsureSchema idempotently creates the database and all 4 observability tables.
func (c *Client) EnsureSchema(ctx context.Context) error {
	if c == nil {
		return errors.New("clickhouse client is nil")
	}
	db := c.cfg.Database
	if !databaseNamePattern.MatchString(db) {
		return fmt.Errorf("invalid database name %q", db)
	}
	statements := []struct {
		useDB bool
		sql   string
	}{
		{
			useDB: false,
			sql:   fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", db),
		},
		{
			useDB: true,
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
	ts DateTime64(3, 'UTC'),
	source LowCardinality(String) DEFAULT 'live',
	request_id String,
	session_id String,
	parent_session_id String,
	caller_scope String,
	client_ip String,
	project LowCardinality(String) DEFAULT '',
	endpoint LowCardinality(String),
	protocol LowCardinality(String),
	stream UInt8,
	requested_model LowCardinality(String),
	serving_model LowCardinality(String),
	provider LowCardinality(String),
	auth_id String,
	account_label String,
	route_reason LowCardinality(String),
	status_code UInt16,
	error_class LowCardinality(String),
	error_message String,
	latency_ms UInt32,
	ttft_ms UInt32,
	attempt_count UInt16,
	input_tokens Int64,
	cache_read_tokens Int64,
	cache_write_tokens Int64,
	output_tokens Int64,
	reasoning_tokens Int64,
	usage_quality LowCardinality(String),
	system_prompt String CODEC(ZSTD(3)),
	user_preview String CODEC(ZSTD(3)),
	assistant_preview String CODEC(ZSTD(3)),
	messages_json String CODEC(ZSTD(3)),
	response_text String CODEC(ZSTD(3)),
	response_thinking String CODEC(ZSTD(3)),
	response_tool_calls_json String CODEC(ZSTD(3)),
	request_body_json String CODEC(ZSTD(3)),
	response_body_json String CODEC(ZSTD(3)),
	body_truncated UInt8
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(ts)
ORDER BY (toDate(ts), session_id, ts, request_id)`, db, TableRequests),
		},
		{
			useDB: true,
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
	ts DateTime64(3, 'UTC'),
	source LowCardinality(String) DEFAULT 'live',
	request_id String,
	session_id String,
	attempt_index UInt16,
	provider LowCardinality(String),
	auth_id String,
	account_label String,
	upstream_model LowCardinality(String),
	serving_model LowCardinality(String),
	status_code UInt16,
	latency_ms UInt32,
	ttft_ms UInt32,
	retry_reason LowCardinality(String),
	error_message String,
	input_tokens Int64,
	cache_read_tokens Int64,
	cache_write_tokens Int64,
	output_tokens Int64,
	reasoning_tokens Int64
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(ts)
ORDER BY (toDate(ts), request_id, attempt_index)`, db, TableAttempts),
		},
		{
			useDB: true,
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
	ts DateTime64(3, 'UTC'),
	source LowCardinality(String) DEFAULT 'live',
	auth_id String,
	account_label String,
	provider LowCardinality(String),
	window_name LowCardinality(String),
	remaining_percent Float64,
	reset_at Nullable(DateTime64(3, 'UTC')),
	quota_stopped UInt8,
	quota_exhausted UInt8,
	stop_reason String
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(ts)
ORDER BY (toDate(ts), auth_id, ts)`, db, TableQuotaSamples),
		},
		{
			useDB: true,
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
	ts DateTime64(3, 'UTC'),
	source LowCardinality(String) DEFAULT 'live',
	session_id String,
	parent_session_id String,
	model LowCardinality(String),
	provider LowCardinality(String),
	event_type LowCardinality(String),
	from_auth_id String,
	to_auth_id String,
	reason String
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(ts)
ORDER BY (toDate(ts), session_id, ts)`, db, TableRouteEvents),
		},
		{
			useDB: true,
			sql:   fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS source LowCardinality(String) DEFAULT 'live'", db, TableRequests),
		},
		{
			useDB: true,
			sql:   fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS source LowCardinality(String) DEFAULT 'live'", db, TableAttempts),
		},
		{
			useDB: true,
			sql:   fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS source LowCardinality(String) DEFAULT 'live'", db, TableQuotaSamples),
		},
		{
			useDB: true,
			sql:   fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS source LowCardinality(String) DEFAULT 'live'", db, TableRouteEvents),
		},
		{
			useDB: true,
			sql:   fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS project LowCardinality(String) DEFAULT ''", db, TableRequests),
		},
	}

	for _, stmt := range statements {
		if err := c.Exec(ctx, stmt.sql, stmt.useDB); err != nil {
			// Best-effort for backward-compat ALTER migrations when connected
			// as a least-privilege recorder user without ALTER grants.
			if strings.HasPrefix(stmt.sql, "ALTER TABLE ") &&
				(strings.Contains(err.Error(), "ACCESS_DENIED") || strings.Contains(err.Error(), "Not enough privileges") || strings.Contains(err.Error(), "status 403")) {
				continue
			}
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// InsertBatch compresses rows as ZSTD-encoded JSONEachRow and inserts them into table.
func (c *Client) InsertBatch(ctx context.Context, table string, rows []any) error {
	if c == nil {
		return errors.New("clickhouse client is nil")
	}
	if len(rows) == 0 {
		return nil
	}
	if _, ok := allowedTables[table]; !ok {
		return fmt.Errorf("disallowed clickhouse table %q", table)
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	var rawBuf bytes.Buffer
	enc := json.NewEncoder(&rawBuf)
	enc.SetEscapeHTML(false)
	for _, row := range rows {
		if err := enc.Encode(toWireRow(row)); err != nil {
			return fmt.Errorf("encode %s row: %w", table, err)
		}
	}

	compressed, err := c.compressZSTD(rawBuf.Bytes())
	if err != nil {
		return fmt.Errorf("compress %s batch: %w", table, err)
	}

	q := url.Values{}
	q.Set("database", c.cfg.Database)
	q.Set("query", fmt.Sprintf("INSERT INTO %s.%s FORMAT JSONEachRow", c.cfg.Database, table))
	u := c.cfg.Endpoint + "/?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("build insert request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Content-Encoding", "zstd")
	c.setAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse insert %s: %w", table, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("clickhouse insert %s status %d: %s", table, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// QueryJSONEachRow executes a parameterized SQL query using ClickHouse HTTP param_* bindings.
// Every dynamic value MUST be passed through params and referenced as {name:Type} in query.
func (c *Client) QueryJSONEachRow(ctx context.Context, query string, params map[string]string, fn func(line []byte) error) error {
	if c == nil {
		return errors.New("clickhouse client is nil")
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	q := url.Values{}
	q.Set("database", c.cfg.Database)
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	u := c.cfg.Endpoint + "/?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(query))
	if err != nil {
		return fmt.Errorf("build query request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	c.setAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse query: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("clickhouse query status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// ReadBytes stays linear for very large rows; bufio.Scanner rescans its whole
	// buffer after every read, which takes seconds on a full request detail row.
	reader := bufio.NewReaderSize(io.LimitReader(resp.Body, chMaxResponseBytes), 64*1024)
	for {
		raw, errRead := reader.ReadBytes('\n')
		if errRead != nil && !errors.Is(errRead, io.EOF) {
			return fmt.Errorf("read clickhouse response: %w", errRead)
		}
		if line := bytes.TrimSpace(raw); len(line) > 0 {
			if err := fn(line); err != nil {
				return err
			}
		}
		if errRead != nil {
			return nil
		}
	}
}

// QueryDatabaseBytes returns the active on-disk bytes for the configured database.
func (c *Client) QueryDatabaseBytes(ctx context.Context) (uint64, error) {
	var total flexUint64
	sql := "SELECT coalesce(sum(bytes_on_disk), 0) AS bytes FROM system.parts WHERE database = {db:String} AND active = 1 FORMAT JSONEachRow"
	err := c.QueryJSONEachRow(ctx, sql, map[string]string{"db": c.cfg.Database}, func(line []byte) error {
		var row struct {
			Bytes flexUint64 `json:"bytes"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode db bytes: %w", err)
		}
		total = row.Bytes
		return nil
	})
	if err != nil {
		return 0, err
	}
	return uint64(total), nil
}

func formatCHTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(chTimeLayout)
}

func formatOptionalCHTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(chTimeLayout)
	return &s
}

func parseCHTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return time.Time{}
	}
	for _, layout := range []string{
		chTimeLayout,
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseOptionalCHTime(raw *string) *time.Time {
	if raw == nil {
		return nil
	}
	t := parseCHTime(*raw)
	if t.IsZero() {
		return nil
	}
	return &t
}

type wireRequestRecord struct {
	TS                    string `json:"ts"`
	Source                string `json:"source"`
	RequestID             string `json:"request_id"`
	SessionID             string `json:"session_id"`
	ParentSessionID       string `json:"parent_session_id"`
	CallerScope           string `json:"caller_scope"`
	ClientIP              string `json:"client_ip"`
	Project               string `json:"project"`
	Endpoint              string `json:"endpoint"`
	Protocol              string `json:"protocol"`
	Stream                uint8  `json:"stream"`
	RequestedModel        string `json:"requested_model"`
	ServingModel          string `json:"serving_model"`
	Provider              string `json:"provider"`
	AuthID                string `json:"auth_id"`
	AccountLabel          string `json:"account_label"`
	RouteReason           string `json:"route_reason"`
	StatusCode            uint16 `json:"status_code"`
	ErrorClass            string `json:"error_class"`
	ErrorMessage          string `json:"error_message"`
	LatencyMS             uint32 `json:"latency_ms"`
	TTFTMS                uint32 `json:"ttft_ms"`
	AttemptCount          uint16 `json:"attempt_count"`
	InputTokens           int64  `json:"input_tokens"`
	CacheReadTokens       int64  `json:"cache_read_tokens"`
	CacheWriteTokens      int64  `json:"cache_write_tokens"`
	OutputTokens          int64  `json:"output_tokens"`
	ReasoningTokens       int64  `json:"reasoning_tokens"`
	UsageQuality          string `json:"usage_quality"`
	SystemPrompt          string `json:"system_prompt"`
	UserPreview           string `json:"user_preview"`
	AssistantPreview      string `json:"assistant_preview"`
	MessagesJSON          string `json:"messages_json"`
	ResponseText          string `json:"response_text"`
	ResponseThinking      string `json:"response_thinking"`
	ResponseToolCallsJSON string `json:"response_tool_calls_json"`
	RequestBodyJSON       string `json:"request_body_json"`
	ResponseBodyJSON      string `json:"response_body_json"`
	BodyTruncated         uint8  `json:"body_truncated"`
}

type wireAttemptRecord struct {
	TS               string `json:"ts"`
	Source           string `json:"source"`
	RequestID        string `json:"request_id"`
	SessionID        string `json:"session_id"`
	AttemptIndex     uint16 `json:"attempt_index"`
	Provider         string `json:"provider"`
	AuthID           string `json:"auth_id"`
	AccountLabel     string `json:"account_label"`
	UpstreamModel    string `json:"upstream_model"`
	ServingModel     string `json:"serving_model"`
	StatusCode       uint16 `json:"status_code"`
	LatencyMS        uint32 `json:"latency_ms"`
	TTFTMS           uint32 `json:"ttft_ms"`
	RetryReason      string `json:"retry_reason"`
	ErrorMessage     string `json:"error_message"`
	InputTokens      int64  `json:"input_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
}

type wireQuotaSampleRecord struct {
	TS               string  `json:"ts"`
	Source           string  `json:"source"`
	AuthID           string  `json:"auth_id"`
	AccountLabel     string  `json:"account_label"`
	Provider         string  `json:"provider"`
	WindowName       string  `json:"window_name"`
	RemainingPercent float64 `json:"remaining_percent"`
	ResetAt          *string `json:"reset_at"`
	QuotaStopped     uint8   `json:"quota_stopped"`
	QuotaExhausted   uint8   `json:"quota_exhausted"`
	StopReason       string  `json:"stop_reason"`
}

type wireRouteEventRecord struct {
	TS              string `json:"ts"`
	Source          string `json:"source"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	Model           string `json:"model"`
	Provider        string `json:"provider"`
	EventType       string `json:"event_type"`
	FromAuthID      string `json:"from_auth_id"`
	ToAuthID        string `json:"to_auth_id"`
	Reason          string `json:"reason"`
}

func toWireRow(row any) any {
	switch r := row.(type) {
	case RequestRecord:
		return wireRequestRecord{
			TS:                    formatCHTime(r.TS),
			Source:                NormalizeSource(r.Source),
			RequestID:             r.RequestID,
			SessionID:             r.SessionID,
			ParentSessionID:       r.ParentSessionID,
			CallerScope:           r.CallerScope,
			ClientIP:              r.ClientIP,
			Project:               r.Project,
			Endpoint:              r.Endpoint,
			Protocol:              r.Protocol,
			Stream:                r.Stream,
			RequestedModel:        r.RequestedModel,
			ServingModel:          r.ServingModel,
			Provider:              r.Provider,
			AuthID:                r.AuthID,
			AccountLabel:          r.AccountLabel,
			RouteReason:           r.RouteReason,
			StatusCode:            r.StatusCode,
			ErrorClass:            r.ErrorClass,
			ErrorMessage:          r.ErrorMessage,
			LatencyMS:             r.LatencyMS,
			TTFTMS:                r.TTFTMS,
			AttemptCount:          r.AttemptCount,
			InputTokens:           r.InputTokens,
			CacheReadTokens:       r.CacheReadTokens,
			CacheWriteTokens:      r.CacheWriteTokens,
			OutputTokens:          r.OutputTokens,
			ReasoningTokens:       r.ReasoningTokens,
			UsageQuality:          r.UsageQuality,
			SystemPrompt:          r.SystemPrompt,
			UserPreview:           r.UserPreview,
			AssistantPreview:      r.AssistantPreview,
			MessagesJSON:          r.MessagesJSON,
			ResponseText:          r.ResponseText,
			ResponseThinking:      r.ResponseThinking,
			ResponseToolCallsJSON: r.ResponseToolCallsJSON,
			RequestBodyJSON:       r.RequestBodyJSON,
			ResponseBodyJSON:      r.ResponseBodyJSON,
			BodyTruncated:         r.BodyTruncated,
		}
	case AttemptRecord:
		return wireAttemptRecord{
			TS:               formatCHTime(r.TS),
			Source:           NormalizeSource(r.Source),
			RequestID:        r.RequestID,
			SessionID:        r.SessionID,
			AttemptIndex:     r.AttemptIndex,
			Provider:         r.Provider,
			AuthID:           r.AuthID,
			AccountLabel:     r.AccountLabel,
			UpstreamModel:    r.UpstreamModel,
			ServingModel:     r.ServingModel,
			StatusCode:       r.StatusCode,
			LatencyMS:        r.LatencyMS,
			TTFTMS:           r.TTFTMS,
			RetryReason:      r.RetryReason,
			ErrorMessage:     r.ErrorMessage,
			InputTokens:      r.InputTokens,
			CacheReadTokens:  r.CacheReadTokens,
			CacheWriteTokens: r.CacheWriteTokens,
			OutputTokens:     r.OutputTokens,
			ReasoningTokens:  r.ReasoningTokens,
		}
	case QuotaSampleRecord:
		return wireQuotaSampleRecord{
			TS:               formatCHTime(r.TS),
			Source:           NormalizeSource(r.Source),
			AuthID:           r.AuthID,
			AccountLabel:     r.AccountLabel,
			Provider:         r.Provider,
			WindowName:       r.WindowName,
			RemainingPercent: r.RemainingPercent,
			ResetAt:          formatOptionalCHTime(r.ResetAt),
			QuotaStopped:     r.QuotaStopped,
			QuotaExhausted:   r.QuotaExhausted,
			StopReason:       r.StopReason,
		}
	case RouteEventRecord:
		return wireRouteEventRecord{
			TS:              formatCHTime(r.TS),
			Source:          NormalizeSource(r.Source),
			SessionID:       r.SessionID,
			ParentSessionID: r.ParentSessionID,
			Model:           r.Model,
			Provider:        r.Provider,
			EventType:       r.EventType,
			FromAuthID:      r.FromAuthID,
			ToAuthID:        r.ToAuthID,
			Reason:          r.Reason,
		}
	default:
		return row
	}
}

type flexUint64 uint64

func (v *flexUint64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*v = flexUint64(n)
	return nil
}

type flexInt64 int64

func (v *flexInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*v = flexInt64(n)
	return nil
}

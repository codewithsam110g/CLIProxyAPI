package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	log "github.com/sirupsen/logrus"
)

const (
	defaultQueryLimit = 50
	maxQueryLimit     = 500
	maxClientRollups  = 100
	maxProjectRollups = 100
	maxSourceFilters  = 8

	maxIngestRequests       = 5000
	maxIngestQuotaSamples   = 5000
	maxIngestRequestIDBytes = 512
	maxIngestAuthIDBytes    = 512
	// Dedupe lookups travel in the URL as param_ids, which ClickHouse caps in size.
	ingestDedupeChunkIDs   = 500
	ingestDedupeChunkBytes = 32 << 10
)

// finiteFloat64 decodes a ClickHouse float aggregate, mapping NaN and Inf to zero
// because JSON responses cannot carry them. ClickHouse writes them as null, or as
// strings when output_format_json_quote_denormals is enabled.
type finiteFloat64 float64

func (v *finiteFloat64) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if strings.EqualFold(strings.TrimLeft(s, "+-"), "nan") {
		*v = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		f = 0
	}
	*v = finiteFloat64(f)
	return nil
}

// QueryService executes strictly parameterized analytics and history queries against ClickHouse.
type QueryService struct {
	client   *Client
	recorder Recorder
	// ingestMu serializes manual ingest so the dedupe check and insert are atomic
	// with respect to other ingest calls on this service.
	ingestMu sync.Mutex
}

// NewQueryService creates a QueryService backed by client and recorder.
func NewQueryService(client *Client, recorder Recorder) *QueryService {
	return &QueryService{
		client:   client,
		recorder: recorder,
	}
}

// Enabled reports whether history querying is available.
func (q *QueryService) Enabled() bool {
	return q != nil && q.client != nil && (q.recorder == nil || q.recorder.Enabled())
}

// Health returns current recorder/storage health and gap counters.
func (q *QueryService) Health(ctx context.Context) HealthStatus {
	if q == nil || q.recorder == nil {
		return HealthStatus{Enabled: false}
	}
	status := q.recorder.Health()
	if q.client != nil && status.Enabled {
		if err := q.client.Ping(ctx); err != nil {
			status.Reachable = false
			if status.LastError == "" {
				status.LastError = err.Error()
			}
		} else {
			status.Reachable = true
			firstLive, errFirst := q.FirstLiveTimestamp(ctx, "")
			if errFirst != nil {
				log.WithError(errFirst).Debug("observability: first live timestamp query failed")
			}
			status.FirstLiveTS = firstLive
		}
	}
	return status
}

// FirstLiveTimestamp returns the oldest live request timestamp, optionally for one
// provider. It returns nil when no live row exists.
func (q *QueryService) FirstLiveTimestamp(ctx context.Context, provider string) (*time.Time, error) {
	if !q.Enabled() {
		return nil, ErrDisabled
	}
	where := "source = {source:String}"
	params := map[string]string{"source": SourceLive}
	if v := strings.TrimSpace(provider); v != "" {
		where += " AND provider = {provider:String}"
		params["provider"] = v
	}
	sql := fmt.Sprintf(`SELECT minOrNull(ts) AS first_live_ts FROM %s.%s WHERE %s FORMAT JSONEachRow`, q.client.Database(), TableRequests, where)
	var first *time.Time
	if err := q.client.QueryJSONEachRow(ctx, sql, params, func(line []byte) error {
		var row struct {
			FirstLiveTS *string `json:"first_live_ts"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode first live timestamp: %w", err)
		}
		first = parseOptionalCHTime(row.FirstLiveTS)
		return nil
	}); err != nil {
		return nil, err
	}
	return first, nil
}

func clampLimitOffset(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func bucketExpr(bucket string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(bucket)) {
	case "minute":
		return "minute", "toStartOfMinute(ts)"
	case "day":
		return "day", "toStartOfDay(ts)"
	default:
		return "hour", "toStartOfHour(ts)"
	}
}

func cacheHitRatio(cacheRead, input int64) float64 {
	if input <= 0 || cacheRead <= 0 {
		return 0
	}
	return float64(cacheRead) / float64(input)
}

// appendSourceFilter adds a source condition. raw may be one source or a
// comma-separated list; every value is bound as a query parameter.
func appendSourceFilter(clauses []string, params map[string]string, raw string) []string {
	values := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if _, ok := seen[v]; ok || v == "" || len(values) == maxSourceFilters {
			continue
		}
		seen[v] = struct{}{}
		values = append(values, v)
	}
	switch len(values) {
	case 0:
		return clauses
	case 1:
		params["source"] = values[0]
		return append(clauses, "source = {source:String}")
	}
	placeholders := make([]string, len(values))
	for i, v := range values {
		name := "source_" + strconv.Itoa(i)
		params[name] = v
		placeholders[i] = "{" + name + ":String}"
	}
	return append(clauses, "source IN ("+strings.Join(placeholders, ", ")+")")
}

func buildRequestWhere(filter RequestFilter) (string, map[string]string) {
	clauses := make([]string, 0, 12)
	params := make(map[string]string)

	if v := strings.TrimSpace(filter.SessionID); v != "" {
		clauses = append(clauses, "session_id = {session_id:String}")
		params["session_id"] = v
	}
	if v := strings.TrimSpace(filter.Model); v != "" {
		clauses = append(clauses, "(requested_model = {model:String} OR serving_model = {model:String})")
		params["model"] = v
	}
	if v := strings.TrimSpace(filter.AuthID); v != "" {
		clauses = append(clauses, "auth_id = {auth_id:String}")
		params["auth_id"] = v
	}
	if v := strings.TrimSpace(filter.Provider); v != "" {
		clauses = append(clauses, "provider = {provider:String}")
		params["provider"] = v
	}
	if v := strings.TrimSpace(filter.ClientIP); v != "" {
		clauses = append(clauses, "client_ip = {client_ip:String}")
		params["client_ip"] = v
	}
	if v := strings.TrimSpace(filter.CallerScope); v != "" {
		clauses = append(clauses, "caller_scope = {caller_scope:String}")
		params["caller_scope"] = v
	}
	if filter.Status != nil {
		clauses = append(clauses, "status_code = {status:UInt16}")
		params["status"] = strconv.FormatUint(uint64(*filter.Status), 10)
	}
	clauses = appendSourceFilter(clauses, params, filter.Source)
	if v := strings.TrimSpace(filter.Project); v != "" {
		clauses = append(clauses, "project = {project:String}")
		params["project"] = v
	}
	if filter.From != nil && !filter.From.IsZero() {
		clauses = append(clauses, "ts >= {from_ts:DateTime64(3, 'UTC')}")
		params["from_ts"] = formatCHTime(*filter.From)
	}
	if filter.To != nil && !filter.To.IsZero() {
		clauses = append(clauses, "ts <= {to_ts:DateTime64(3, 'UTC')}")
		params["to_ts"] = formatCHTime(*filter.To)
	}
	if filter.MinTTFTMS != nil {
		clauses = append(clauses, "ttft_ms >= {min_ttft_ms:UInt32}")
		params["min_ttft_ms"] = strconv.FormatUint(uint64(*filter.MinTTFTMS), 10)
	}
	if filter.MaxCacheRatio != nil {
		clauses = append(clauses, "input_tokens > 0 AND (toFloat64(cache_read_tokens) / toFloat64(input_tokens)) <= {max_cache_ratio:Float64}")
		params["max_cache_ratio"] = strconv.FormatFloat(*filter.MaxCacheRatio, 'f', 6, 64)
	}
	if v := strings.TrimSpace(filter.Query); v != "" {
		clauses = append(clauses, `(positionCaseInsensitiveUTF8(system_prompt, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(messages_json, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(response_text, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(response_thinking, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(user_preview, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(assistant_preview, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(requested_model, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(serving_model, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(session_id, {q:String}) > 0
			OR positionCaseInsensitiveUTF8(request_id, {q:String}) > 0)`)
		params["q"] = v
	}

	if len(clauses) == 0 {
		return "1 = 1", params
	}
	return strings.Join(clauses, " AND "), params
}

// Summary computes aggregate totals, per-model and per-account breakdowns, and a bucketed histogram series.
func (q *QueryService) Summary(ctx context.Context, filter SummaryFilter) (SummaryResponse, error) {
	if !q.Enabled() {
		return SummaryResponse{Enabled: false}, ErrDisabled
	}
	bucketName, bucketSQL := bucketExpr(filter.Bucket)
	whereSQL, params := buildRequestWhere(RequestFilter{
		From:        filter.From,
		To:          filter.To,
		Provider:    filter.Provider,
		Model:       filter.Model,
		AuthID:      filter.AuthID,
		Source:      filter.Source,
		ClientIP:    filter.ClientIP,
		CallerScope: filter.CallerScope,
		Project:     filter.Project,
	})
	resp := SummaryResponse{
		Enabled:   true,
		Bucket:    bucketName,
		ByModel:   []ModelSummaryItem{},
		ByAccount: []AccountSummaryItem{},
		ByClient:  []ClientSummaryItem{},
		ByProject: []ProjectSummaryItem{},
		Series:    []SeriesPoint{},
	}

	totalsSQL := fmt.Sprintf(`SELECT
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(quantile(0.5)(latency_ms), 0) AS p50_latency_ms,
	coalesce(quantile(0.95)(latency_ms), 0) AS p95_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms,
	coalesce(quantileIf(0.5)(ttft_ms, ttft_ms > 0), 0) AS p50_ttft_ms,
	coalesce(quantileIf(0.95)(ttft_ms, ttft_ms > 0), 0) AS p95_ttft_ms
FROM %s.%s
WHERE %s
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, totalsSQL, params, func(line []byte) error {
		var row struct {
			Requests         flexUint64 `json:"requests"`
			Errors           flexUint64 `json:"errors"`
			InputTokens      flexInt64  `json:"input_tokens"`
			CacheReadTokens  flexInt64  `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64  `json:"cache_write_tokens"`
			OutputTokens     flexInt64  `json:"output_tokens"`
			ReasoningTokens  flexInt64  `json:"reasoning_tokens"`
			AvgLatencyMS     float64    `json:"avg_latency_ms"`
			P50LatencyMS     float64    `json:"p50_latency_ms"`
			P95LatencyMS     float64    `json:"p95_latency_ms"`
			AvgTTFTMS        float64    `json:"avg_ttft_ms"`
			P50TTFTMS        float64    `json:"p50_ttft_ms"`
			P95TTFTMS        float64    `json:"p95_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary totals: %w", err)
		}
		resp.Totals = SummaryTotals{
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     row.AvgLatencyMS,
			P50LatencyMS:     row.P50LatencyMS,
			P95LatencyMS:     row.P95LatencyMS,
			AvgTTFTMS:        row.AvgTTFTMS,
			P50TTFTMS:        row.P50TTFTMS,
			P95TTFTMS:        row.P95TTFTMS,
		}
		return nil
	}); err != nil {
		return resp, err
	}

	byModelSQL := fmt.Sprintf(`SELECT
	if(serving_model != '', serving_model, requested_model) AS model,
	provider,
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms
FROM %s.%s
WHERE %s
GROUP BY model, provider
ORDER BY requests DESC
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, byModelSQL, params, func(line []byte) error {
		var row struct {
			Model            string     `json:"model"`
			Provider         string     `json:"provider"`
			Requests         flexUint64 `json:"requests"`
			Errors           flexUint64 `json:"errors"`
			InputTokens      flexInt64  `json:"input_tokens"`
			CacheReadTokens  flexInt64  `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64  `json:"cache_write_tokens"`
			OutputTokens     flexInt64  `json:"output_tokens"`
			ReasoningTokens  flexInt64  `json:"reasoning_tokens"`
			AvgLatencyMS     float64    `json:"avg_latency_ms"`
			AvgTTFTMS        float64    `json:"avg_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary by_model: %w", err)
		}
		resp.ByModel = append(resp.ByModel, ModelSummaryItem{
			Model:            row.Model,
			Provider:         row.Provider,
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     row.AvgLatencyMS,
			AvgTTFTMS:        row.AvgTTFTMS,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	byAccountSQL := fmt.Sprintf(`SELECT
	auth_id,
	anyLast(account_label) AS account_label,
	provider,
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms
FROM %s.%s
WHERE %s
GROUP BY auth_id, provider
ORDER BY requests DESC
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, byAccountSQL, params, func(line []byte) error {
		var row struct {
			AuthID           string     `json:"auth_id"`
			AccountLabel     string     `json:"account_label"`
			Provider         string     `json:"provider"`
			Requests         flexUint64 `json:"requests"`
			Errors           flexUint64 `json:"errors"`
			InputTokens      flexInt64  `json:"input_tokens"`
			CacheReadTokens  flexInt64  `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64  `json:"cache_write_tokens"`
			OutputTokens     flexInt64  `json:"output_tokens"`
			ReasoningTokens  flexInt64  `json:"reasoning_tokens"`
			AvgLatencyMS     float64    `json:"avg_latency_ms"`
			AvgTTFTMS        float64    `json:"avg_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary by_account: %w", err)
		}
		resp.ByAccount = append(resp.ByAccount, AccountSummaryItem{
			AuthID:           row.AuthID,
			AccountLabel:     row.AccountLabel,
			Provider:         row.Provider,
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     row.AvgLatencyMS,
			AvgTTFTMS:        row.AvgTTFTMS,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	byClientSQL := fmt.Sprintf(`SELECT
	client_ip,
	caller_scope,
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms
FROM %s.%s
WHERE %s
GROUP BY client_ip, caller_scope
ORDER BY requests DESC, (input_tokens + cache_read_tokens + output_tokens) DESC
LIMIT %d
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL, maxClientRollups)

	if err := q.client.QueryJSONEachRow(ctx, byClientSQL, params, func(line []byte) error {
		var row struct {
			ClientIP         string        `json:"client_ip"`
			CallerScope      string        `json:"caller_scope"`
			Requests         flexUint64    `json:"requests"`
			Errors           flexUint64    `json:"errors"`
			InputTokens      flexInt64     `json:"input_tokens"`
			CacheReadTokens  flexInt64     `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64     `json:"cache_write_tokens"`
			OutputTokens     flexInt64     `json:"output_tokens"`
			ReasoningTokens  flexInt64     `json:"reasoning_tokens"`
			AvgLatencyMS     finiteFloat64 `json:"avg_latency_ms"`
			AvgTTFTMS        finiteFloat64 `json:"avg_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary by_client: %w", err)
		}
		resp.ByClient = append(resp.ByClient, ClientSummaryItem{
			ClientIP:         row.ClientIP,
			CallerScope:      row.CallerScope,
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     float64(row.AvgLatencyMS),
			AvgTTFTMS:        float64(row.AvgTTFTMS),
		})
		return nil
	}); err != nil {
		return resp, err
	}

	byProjectSQL := fmt.Sprintf(`SELECT
	project,
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms
FROM %s.%s
WHERE %s AND project != ''
GROUP BY project
ORDER BY requests DESC, input_tokens + output_tokens DESC
LIMIT %d
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL, maxProjectRollups)

	if err := q.client.QueryJSONEachRow(ctx, byProjectSQL, params, func(line []byte) error {
		var row struct {
			Project          string        `json:"project"`
			Requests         flexUint64    `json:"requests"`
			Errors           flexUint64    `json:"errors"`
			InputTokens      flexInt64     `json:"input_tokens"`
			CacheReadTokens  flexInt64     `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64     `json:"cache_write_tokens"`
			OutputTokens     flexInt64     `json:"output_tokens"`
			ReasoningTokens  flexInt64     `json:"reasoning_tokens"`
			AvgLatencyMS     finiteFloat64 `json:"avg_latency_ms"`
			AvgTTFTMS        finiteFloat64 `json:"avg_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary by_project: %w", err)
		}
		resp.ByProject = append(resp.ByProject, ProjectSummaryItem{
			Project:          row.Project,
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     float64(row.AvgLatencyMS),
			AvgTTFTMS:        float64(row.AvgTTFTMS),
		})
		return nil
	}); err != nil {
		return resp, err
	}

	seriesSQL := fmt.Sprintf(`SELECT
	%s AS bucket,
	count() AS requests,
	countIf(status_code >= 400) AS errors,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	coalesce(avg(latency_ms), 0) AS avg_latency_ms,
	coalesce(avgIf(ttft_ms, ttft_ms > 0), 0) AS avg_ttft_ms,
	coalesce(quantileIf(0.95)(ttft_ms, ttft_ms > 0), 0) AS p95_ttft_ms
FROM %s.%s
WHERE %s
GROUP BY bucket
ORDER BY bucket ASC
FORMAT JSONEachRow`, bucketSQL, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, seriesSQL, params, func(line []byte) error {
		var row struct {
			Bucket           string        `json:"bucket"`
			Requests         flexUint64    `json:"requests"`
			Errors           flexUint64    `json:"errors"`
			InputTokens      flexInt64     `json:"input_tokens"`
			CacheReadTokens  flexInt64     `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64     `json:"cache_write_tokens"`
			OutputTokens     flexInt64     `json:"output_tokens"`
			ReasoningTokens  flexInt64     `json:"reasoning_tokens"`
			AvgLatencyMS     float64       `json:"avg_latency_ms"`
			AvgTTFTMS        float64       `json:"avg_ttft_ms"`
			P95TTFTMS        finiteFloat64 `json:"p95_ttft_ms"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode summary series: %w", err)
		}
		resp.Series = append(resp.Series, SeriesPoint{
			Bucket:           parseCHTime(row.Bucket),
			Requests:         uint64(row.Requests),
			Errors:           uint64(row.Errors),
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			AvgLatencyMS:     row.AvgLatencyMS,
			AvgTTFTMS:        row.AvgTTFTMS,
			P95TTFTMS:        float64(row.P95TTFTMS),
		})
		return nil
	}); err != nil {
		return resp, err
	}

	return resp, nil
}

// ListSessions returns paginated session rollups from obs_requests.
func (q *QueryService) ListSessions(ctx context.Context, filter SessionFilter) (SessionsResponse, error) {
	if !q.Enabled() {
		return SessionsResponse{Enabled: false}, ErrDisabled
	}
	limit, offset := clampLimitOffset(filter.Limit, filter.Offset)
	whereSQL, params := buildRequestWhere(RequestFilter{
		From:        filter.From,
		To:          filter.To,
		Provider:    filter.Provider,
		Model:       filter.Model,
		AuthID:      filter.AuthID,
		Source:      filter.Source,
		Query:       filter.Query,
		ClientIP:    filter.ClientIP,
		CallerScope: filter.CallerScope,
		Project:     filter.Project,
	})
	resp := SessionsResponse{
		Enabled:  true,
		Sessions: []SessionSummary{},
		Limit:    limit,
		Offset:   offset,
	}

	countSQL := fmt.Sprintf(`SELECT uniqExact(session_id) AS total FROM %s.%s WHERE %s FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)
	if err := q.client.QueryJSONEachRow(ctx, countSQL, params, func(line []byte) error {
		var row struct {
			Total flexUint64 `json:"total"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode session count: %w", err)
		}
		resp.Total = uint64(row.Total)
		return nil
	}); err != nil {
		return resp, err
	}

	pageParams := make(map[string]string, len(params)+2)
	for k, v := range params {
		pageParams[k] = v
	}
	pageParams["limit"] = strconv.Itoa(limit)
	pageParams["offset"] = strconv.Itoa(offset)

	sql := fmt.Sprintf(`SELECT
	session_id,
	anyLast(parent_session_id) AS parent_session_id,
	anyLast(caller_scope) AS session_caller_scope,
	anyLastIf(project, project != '') AS session_project,
	min(ts) AS first_ts,
	max(ts) AS last_ts,
	count() AS request_count,
	countIf(status_code >= 400) AS error_count,
	groupUniqArray(if(serving_model != '', serving_model, requested_model)) AS models,
	groupUniqArray(provider) AS providers,
	groupUniqArray(auth_id) AS auth_ids,
	groupUniqArrayIf(client_ip, client_ip != '') AS client_ips,
	sum(input_tokens) AS input_tokens,
	sum(cache_read_tokens) AS cache_read_tokens,
	sum(cache_write_tokens) AS cache_write_tokens,
	sum(output_tokens) AS output_tokens,
	sum(reasoning_tokens) AS reasoning_tokens,
	argMax(user_preview, ts) AS last_user_preview,
	argMax(assistant_preview, ts) AS last_assistant_preview
FROM %s.%s
WHERE %s
GROUP BY session_id
ORDER BY last_ts DESC
LIMIT {limit:UInt64} OFFSET {offset:UInt64}
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, sql, pageParams, func(line []byte) error {
		var row struct {
			SessionID            string     `json:"session_id"`
			ParentSessionID      string     `json:"parent_session_id"`
			CallerScope          string     `json:"session_caller_scope"` // not the column name: WHERE would resolve it to the aggregate
			Project              string     `json:"session_project"`      // same reason as session_caller_scope
			FirstTS              string     `json:"first_ts"`
			LastTS               string     `json:"last_ts"`
			RequestCount         flexUint64 `json:"request_count"`
			ErrorCount           flexUint64 `json:"error_count"`
			Models               []string   `json:"models"`
			Providers            []string   `json:"providers"`
			AuthIDs              []string   `json:"auth_ids"`
			ClientIPs            []string   `json:"client_ips"`
			InputTokens          flexInt64  `json:"input_tokens"`
			CacheReadTokens      flexInt64  `json:"cache_read_tokens"`
			CacheWriteTokens     flexInt64  `json:"cache_write_tokens"`
			OutputTokens         flexInt64  `json:"output_tokens"`
			ReasoningTokens      flexInt64  `json:"reasoning_tokens"`
			LastUserPreview      string     `json:"last_user_preview"`
			LastAssistantPreview string     `json:"last_assistant_preview"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode session row: %w", err)
		}
		if row.Models == nil {
			row.Models = []string{}
		}
		if row.Providers == nil {
			row.Providers = []string{}
		}
		if row.AuthIDs == nil {
			row.AuthIDs = []string{}
		}
		if row.ClientIPs == nil {
			row.ClientIPs = []string{}
		}
		resp.Sessions = append(resp.Sessions, SessionSummary{
			SessionID:            row.SessionID,
			ParentSessionID:      row.ParentSessionID,
			CallerScope:          row.CallerScope,
			Project:              row.Project,
			FirstTS:              parseCHTime(row.FirstTS),
			LastTS:               parseCHTime(row.LastTS),
			RequestCount:         uint64(row.RequestCount),
			ErrorCount:           uint64(row.ErrorCount),
			Models:               row.Models,
			Providers:            row.Providers,
			AuthIDs:              row.AuthIDs,
			ClientIPs:            row.ClientIPs,
			InputTokens:          int64(row.InputTokens),
			CacheReadTokens:      int64(row.CacheReadTokens),
			CacheWriteTokens:     int64(row.CacheWriteTokens),
			OutputTokens:         int64(row.OutputTokens),
			ReasoningTokens:      int64(row.ReasoningTokens),
			CacheHitRatio:        cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			LastUserPreview:      row.LastUserPreview,
			LastAssistantPreview: row.LastAssistantPreview,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	return resp, nil
}

// ListRequests returns filtered, paginated request summaries.
func (q *QueryService) ListRequests(ctx context.Context, filter RequestFilter) (RequestsResponse, error) {
	if !q.Enabled() {
		return RequestsResponse{Enabled: false}, ErrDisabled
	}
	limit, offset := clampLimitOffset(filter.Limit, filter.Offset)
	whereSQL, params := buildRequestWhere(filter)
	resp := RequestsResponse{
		Enabled:  true,
		Requests: []RequestSummaryItem{},
		Limit:    limit,
		Offset:   offset,
	}

	countSQL := fmt.Sprintf(`SELECT count() AS total FROM %s.%s WHERE %s FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)
	if err := q.client.QueryJSONEachRow(ctx, countSQL, params, func(line []byte) error {
		var row struct {
			Total flexUint64 `json:"total"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode request count: %w", err)
		}
		resp.Total = uint64(row.Total)
		return nil
	}); err != nil {
		return resp, err
	}

	pageParams := make(map[string]string, len(params)+2)
	for k, v := range params {
		pageParams[k] = v
	}
	pageParams["limit"] = strconv.Itoa(limit)
	pageParams["offset"] = strconv.Itoa(offset)

	sql := fmt.Sprintf(`SELECT
	ts, source, request_id, session_id, parent_session_id, caller_scope, client_ip, project,
	endpoint, protocol, stream, requested_model, serving_model, provider, auth_id,
	account_label, route_reason, status_code, error_class, error_message,
	latency_ms, ttft_ms, attempt_count, input_tokens, cache_read_tokens,
	cache_write_tokens, output_tokens, reasoning_tokens, usage_quality,
	user_preview, assistant_preview, body_truncated
FROM %s.%s
WHERE %s
ORDER BY ts DESC
LIMIT {limit:UInt64} OFFSET {offset:UInt64}
FORMAT JSONEachRow`, q.client.Database(), TableRequests, whereSQL)

	if err := q.client.QueryJSONEachRow(ctx, sql, pageParams, func(line []byte) error {
		var row struct {
			TS               string    `json:"ts"`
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
			InputTokens      flexInt64 `json:"input_tokens"`
			CacheReadTokens  flexInt64 `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64 `json:"cache_write_tokens"`
			OutputTokens     flexInt64 `json:"output_tokens"`
			ReasoningTokens  flexInt64 `json:"reasoning_tokens"`
			UsageQuality     string    `json:"usage_quality"`
			UserPreview      string    `json:"user_preview"`
			AssistantPreview string    `json:"assistant_preview"`
			BodyTruncated    uint8     `json:"body_truncated"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode request summary: %w", err)
		}
		resp.Requests = append(resp.Requests, RequestSummaryItem{
			TS:               parseCHTime(row.TS),
			Source:           row.Source,
			RequestID:        row.RequestID,
			SessionID:        row.SessionID,
			ParentSessionID:  row.ParentSessionID,
			CallerScope:      row.CallerScope,
			ClientIP:         row.ClientIP,
			Project:          row.Project,
			Endpoint:         row.Endpoint,
			Protocol:         row.Protocol,
			Stream:           row.Stream,
			RequestedModel:   row.RequestedModel,
			ServingModel:     row.ServingModel,
			Provider:         row.Provider,
			AuthID:           row.AuthID,
			AccountLabel:     row.AccountLabel,
			RouteReason:      row.RouteReason,
			StatusCode:       row.StatusCode,
			ErrorClass:       row.ErrorClass,
			ErrorMessage:     row.ErrorMessage,
			LatencyMS:        row.LatencyMS,
			TTFTMS:           row.TTFTMS,
			AttemptCount:     row.AttemptCount,
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
			CacheHitRatio:    cacheHitRatio(int64(row.CacheReadTokens), int64(row.InputTokens)),
			UsageQuality:     row.UsageQuality,
			UserPreview:      row.UserPreview,
			AssistantPreview: row.AssistantPreview,
			BodyTruncated:    row.BodyTruncated,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	return resp, nil
}

// GetRequestDetail returns the full unredacted request record, its upstream attempts,
// and nearby route events for the same session.
func (q *QueryService) GetRequestDetail(ctx context.Context, requestID string) (RequestDetailResponse, error) {
	if !q.Enabled() {
		return RequestDetailResponse{Enabled: false}, ErrDisabled
	}
	resp := RequestDetailResponse{
		Enabled:     true,
		Attempts:    []AttemptRecord{},
		RouteEvents: []RouteEventRecord{},
	}

	reqSQL := fmt.Sprintf(`SELECT
	ts, source, request_id, session_id, parent_session_id, caller_scope, client_ip, project,
	endpoint, protocol, stream, requested_model, serving_model, provider, auth_id,
	account_label, route_reason, status_code, error_class, error_message,
	latency_ms, ttft_ms, attempt_count, input_tokens, cache_read_tokens,
	cache_write_tokens, output_tokens, reasoning_tokens, usage_quality,
	system_prompt, user_preview, assistant_preview, messages_json, response_text,
	response_thinking, response_tool_calls_json, request_body_json, response_body_json,
	body_truncated
FROM %s.%s
WHERE request_id = {request_id:String}
ORDER BY ts DESC
LIMIT 1
FORMAT JSONEachRow`, q.client.Database(), TableRequests)

	found := false
	if err := q.client.QueryJSONEachRow(ctx, reqSQL, map[string]string{"request_id": requestID}, func(line []byte) error {
		var row struct {
			TS                    string    `json:"ts"`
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
			InputTokens           flexInt64 `json:"input_tokens"`
			CacheReadTokens       flexInt64 `json:"cache_read_tokens"`
			CacheWriteTokens      flexInt64 `json:"cache_write_tokens"`
			OutputTokens          flexInt64 `json:"output_tokens"`
			ReasoningTokens       flexInt64 `json:"reasoning_tokens"`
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
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode request detail: %w", err)
		}
		resp.Request = RequestRecord{
			TS:                    parseCHTime(row.TS),
			Source:                row.Source,
			RequestID:             row.RequestID,
			SessionID:             row.SessionID,
			ParentSessionID:       row.ParentSessionID,
			CallerScope:           row.CallerScope,
			ClientIP:              row.ClientIP,
			Project:               row.Project,
			Endpoint:              row.Endpoint,
			Protocol:              row.Protocol,
			Stream:                row.Stream,
			RequestedModel:        row.RequestedModel,
			ServingModel:          row.ServingModel,
			Provider:              row.Provider,
			AuthID:                row.AuthID,
			AccountLabel:          row.AccountLabel,
			RouteReason:           row.RouteReason,
			StatusCode:            row.StatusCode,
			ErrorClass:            row.ErrorClass,
			ErrorMessage:          row.ErrorMessage,
			LatencyMS:             row.LatencyMS,
			TTFTMS:                row.TTFTMS,
			AttemptCount:          row.AttemptCount,
			InputTokens:           int64(row.InputTokens),
			CacheReadTokens:       int64(row.CacheReadTokens),
			CacheWriteTokens:      int64(row.CacheWriteTokens),
			OutputTokens:          int64(row.OutputTokens),
			ReasoningTokens:       int64(row.ReasoningTokens),
			UsageQuality:          row.UsageQuality,
			SystemPrompt:          row.SystemPrompt,
			UserPreview:           row.UserPreview,
			AssistantPreview:      row.AssistantPreview,
			MessagesJSON:          row.MessagesJSON,
			ResponseText:          row.ResponseText,
			ResponseThinking:      row.ResponseThinking,
			ResponseToolCallsJSON: row.ResponseToolCallsJSON,
			RequestBodyJSON:       row.RequestBodyJSON,
			ResponseBodyJSON:      row.ResponseBodyJSON,
			BodyTruncated:         row.BodyTruncated,
		}
		found = true
		return nil
	}); err != nil {
		return resp, err
	}
	if !found {
		return resp, ErrNotFound
	}

	attemptSQL := fmt.Sprintf(`SELECT
	ts, source, request_id, session_id, attempt_index, provider, auth_id,
	account_label, upstream_model, serving_model, status_code, latency_ms,
	ttft_ms, retry_reason, error_message, input_tokens, cache_read_tokens,
	cache_write_tokens, output_tokens, reasoning_tokens
FROM %s.%s
WHERE request_id = {request_id:String}
ORDER BY attempt_index ASC, ts ASC
FORMAT JSONEachRow`, q.client.Database(), TableAttempts)

	if err := q.client.QueryJSONEachRow(ctx, attemptSQL, map[string]string{"request_id": requestID}, func(line []byte) error {
		var row struct {
			TS               string    `json:"ts"`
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
			InputTokens      flexInt64 `json:"input_tokens"`
			CacheReadTokens  flexInt64 `json:"cache_read_tokens"`
			CacheWriteTokens flexInt64 `json:"cache_write_tokens"`
			OutputTokens     flexInt64 `json:"output_tokens"`
			ReasoningTokens  flexInt64 `json:"reasoning_tokens"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode attempt row: %w", err)
		}
		resp.Attempts = append(resp.Attempts, AttemptRecord{
			TS:               parseCHTime(row.TS),
			Source:           row.Source,
			RequestID:        row.RequestID,
			SessionID:        row.SessionID,
			AttemptIndex:     row.AttemptIndex,
			Provider:         row.Provider,
			AuthID:           row.AuthID,
			AccountLabel:     row.AccountLabel,
			UpstreamModel:    row.UpstreamModel,
			ServingModel:     row.ServingModel,
			StatusCode:       row.StatusCode,
			LatencyMS:        row.LatencyMS,
			TTFTMS:           row.TTFTMS,
			RetryReason:      row.RetryReason,
			ErrorMessage:     row.ErrorMessage,
			InputTokens:      int64(row.InputTokens),
			CacheReadTokens:  int64(row.CacheReadTokens),
			CacheWriteTokens: int64(row.CacheWriteTokens),
			OutputTokens:     int64(row.OutputTokens),
			ReasoningTokens:  int64(row.ReasoningTokens),
		})
		return nil
	}); err != nil {
		return resp, err
	}

	if resp.Request.SessionID != "" {
		fromTS := resp.Request.TS.Add(-10 * time.Minute)
		toTS := resp.Request.TS.Add(10 * time.Minute)
		routeSQL := fmt.Sprintf(`SELECT
	ts, source, session_id, parent_session_id, model, provider, event_type,
	from_auth_id, to_auth_id, reason
FROM %s.%s
WHERE session_id = {session_id:String}
  AND ts >= {from_ts:DateTime64(3, 'UTC')}
  AND ts <= {to_ts:DateTime64(3, 'UTC')}
ORDER BY ts ASC
LIMIT 100
FORMAT JSONEachRow`, q.client.Database(), TableRouteEvents)

		routeParams := map[string]string{
			"session_id": resp.Request.SessionID,
			"from_ts":    formatCHTime(fromTS),
			"to_ts":      formatCHTime(toTS),
		}
		if err := q.client.QueryJSONEachRow(ctx, routeSQL, routeParams, func(line []byte) error {
			var row wireRouteEventRecord
			if err := json.Unmarshal(line, &row); err != nil {
				return fmt.Errorf("decode route event row: %w", err)
			}
			resp.RouteEvents = append(resp.RouteEvents, RouteEventRecord{
				TS:              parseCHTime(row.TS),
				Source:          row.Source,
				SessionID:       row.SessionID,
				ParentSessionID: row.ParentSessionID,
				Model:           row.Model,
				Provider:        row.Provider,
				EventType:       row.EventType,
				FromAuthID:      row.FromAuthID,
				ToAuthID:        row.ToAuthID,
				Reason:          row.Reason,
			})
			return nil
		}); err != nil {
			return resp, err
		}
	}

	return resp, nil
}

// ListQuotaHistory returns quota sample and route event timelines.
func (q *QueryService) ListQuotaHistory(ctx context.Context, filter QuotaFilter) (QuotaResponse, error) {
	if !q.Enabled() {
		return QuotaResponse{Enabled: false}, ErrDisabled
	}
	limit, offset := clampLimitOffset(filter.Limit, filter.Offset)
	resp := QuotaResponse{
		Enabled:     true,
		Samples:     []QuotaSampleRecord{},
		RouteEvents: []RouteEventRecord{},
		Limit:       limit,
		Offset:      offset,
	}

	sampleClauses := []string{}
	sampleParams := map[string]string{
		"limit":  strconv.Itoa(limit),
		"offset": strconv.Itoa(offset),
	}
	if v := strings.TrimSpace(filter.AuthID); v != "" {
		sampleClauses = append(sampleClauses, "auth_id = {auth_id:String}")
		sampleParams["auth_id"] = v
	}
	if v := strings.TrimSpace(filter.Provider); v != "" {
		sampleClauses = append(sampleClauses, "provider = {provider:String}")
		sampleParams["provider"] = v
	}
	if v := strings.TrimSpace(filter.WindowName); v != "" {
		sampleClauses = append(sampleClauses, "window_name = {window_name:String}")
		sampleParams["window_name"] = v
	}
	sampleClauses = appendSourceFilter(sampleClauses, sampleParams, filter.Source)
	if filter.From != nil && !filter.From.IsZero() {
		sampleClauses = append(sampleClauses, "ts >= {from_ts:DateTime64(3, 'UTC')}")
		sampleParams["from_ts"] = formatCHTime(*filter.From)
	}
	if filter.To != nil && !filter.To.IsZero() {
		sampleClauses = append(sampleClauses, "ts <= {to_ts:DateTime64(3, 'UTC')}")
		sampleParams["to_ts"] = formatCHTime(*filter.To)
	}
	sampleWhere := "1 = 1"
	if len(sampleClauses) > 0 {
		sampleWhere = strings.Join(sampleClauses, " AND ")
	}
	sampleSQL := fmt.Sprintf(`SELECT
	ts, source, auth_id, account_label, provider, window_name, remaining_percent,
	reset_at, quota_stopped, quota_exhausted, stop_reason
FROM %s.%s
WHERE %s
ORDER BY ts DESC
LIMIT {limit:UInt64} OFFSET {offset:UInt64}
FORMAT JSONEachRow`, q.client.Database(), TableQuotaSamples, sampleWhere)

	if err := q.client.QueryJSONEachRow(ctx, sampleSQL, sampleParams, func(line []byte) error {
		var row wireQuotaSampleRecord
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode quota sample: %w", err)
		}
		resp.Samples = append(resp.Samples, QuotaSampleRecord{
			TS:               parseCHTime(row.TS),
			Source:           row.Source,
			AuthID:           row.AuthID,
			AccountLabel:     row.AccountLabel,
			Provider:         row.Provider,
			WindowName:       row.WindowName,
			RemainingPercent: row.RemainingPercent,
			ResetAt:          parseOptionalCHTime(row.ResetAt),
			QuotaStopped:     row.QuotaStopped,
			QuotaExhausted:   row.QuotaExhausted,
			StopReason:       row.StopReason,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	routeClauses := []string{}
	routeParams := map[string]string{
		"limit":  strconv.Itoa(limit),
		"offset": strconv.Itoa(offset),
	}
	if v := strings.TrimSpace(filter.AuthID); v != "" {
		routeClauses = append(routeClauses, "(from_auth_id = {auth_id:String} OR to_auth_id = {auth_id:String})")
		routeParams["auth_id"] = v
	}
	if v := strings.TrimSpace(filter.SessionID); v != "" {
		routeClauses = append(routeClauses, "session_id = {session_id:String}")
		routeParams["session_id"] = v
	}
	if v := strings.TrimSpace(filter.Provider); v != "" {
		routeClauses = append(routeClauses, "provider = {provider:String}")
		routeParams["provider"] = v
	}
	if v := strings.TrimSpace(filter.Model); v != "" {
		routeClauses = append(routeClauses, "model = {model:String}")
		routeParams["model"] = v
	}
	if v := strings.TrimSpace(filter.EventType); v != "" {
		routeClauses = append(routeClauses, "event_type = {event_type:String}")
		routeParams["event_type"] = v
	}
	routeClauses = appendSourceFilter(routeClauses, routeParams, filter.Source)
	if filter.From != nil && !filter.From.IsZero() {
		routeClauses = append(routeClauses, "ts >= {from_ts:DateTime64(3, 'UTC')}")
		routeParams["from_ts"] = formatCHTime(*filter.From)
	}
	if filter.To != nil && !filter.To.IsZero() {
		routeClauses = append(routeClauses, "ts <= {to_ts:DateTime64(3, 'UTC')}")
		routeParams["to_ts"] = formatCHTime(*filter.To)
	}
	routeWhere := "1 = 1"
	if len(routeClauses) > 0 {
		routeWhere = strings.Join(routeClauses, " AND ")
	}
	routeSQL := fmt.Sprintf(`SELECT
	ts, source, session_id, parent_session_id, model, provider, event_type,
	from_auth_id, to_auth_id, reason
FROM %s.%s
WHERE %s
ORDER BY ts DESC
LIMIT {limit:UInt64} OFFSET {offset:UInt64}
FORMAT JSONEachRow`, q.client.Database(), TableRouteEvents, routeWhere)

	if err := q.client.QueryJSONEachRow(ctx, routeSQL, routeParams, func(line []byte) error {
		var row wireRouteEventRecord
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode route event: %w", err)
		}
		resp.RouteEvents = append(resp.RouteEvents, RouteEventRecord{
			TS:              parseCHTime(row.TS),
			Source:          row.Source,
			SessionID:       row.SessionID,
			ParentSessionID: row.ParentSessionID,
			Model:           row.Model,
			Provider:        row.Provider,
			EventType:       row.EventType,
			FromAuthID:      row.FromAuthID,
			ToAuthID:        row.ToAuthID,
			Reason:          row.Reason,
		})
		return nil
	}); err != nil {
		return resp, err
	}

	return resp, nil
}

// normalizeIngestSource accepts only the offline sources; live rows may only come
// from the running proxy.
func normalizeIngestSource(raw string) (string, bool) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case SourceBackfill, SourceT3Import, SourceAgySync:
		return v, true
	default:
		return "", false
	}
}

// validateIngest checks the whole batch and returns normalized copies, so a bad
// row rejects the call before anything is written.
func validateIngest(req IngestRequest) ([]RequestRecord, []QuotaSampleRecord, error) {
	if len(req.Requests) > maxIngestRequests {
		return nil, nil, fmt.Errorf("%w: at most %d requests per call", ErrInvalidIngest, maxIngestRequests)
	}
	if len(req.QuotaSamples) > maxIngestQuotaSamples {
		return nil, nil, fmt.Errorf("%w: at most %d quota_samples per call", ErrInvalidIngest, maxIngestQuotaSamples)
	}
	requests := make([]RequestRecord, 0, len(req.Requests))
	for i, rec := range req.Requests {
		source, ok := normalizeIngestSource(rec.Source)
		if !ok {
			return nil, nil, fmt.Errorf("%w: requests[%d].source must be backfill, t3_import or agy_sync", ErrInvalidIngest, i)
		}
		if rec.TS.IsZero() {
			return nil, nil, fmt.Errorf("%w: requests[%d].ts is required", ErrInvalidIngest, i)
		}
		rec.Source = source
		rec.RequestID = strings.TrimSpace(rec.RequestID)
		if len(rec.RequestID) > maxIngestRequestIDBytes || strings.IndexFunc(rec.RequestID, unicode.IsControl) >= 0 {
			return nil, nil, fmt.Errorf("%w: requests[%d].request_id is too long or has control characters", ErrInvalidIngest, i)
		}
		requests = append(requests, rec)
	}
	samples := make([]QuotaSampleRecord, 0, len(req.QuotaSamples))
	for i, sample := range req.QuotaSamples {
		source, ok := normalizeIngestSource(sample.Source)
		if !ok {
			return nil, nil, fmt.Errorf("%w: quota_samples[%d].source must be backfill, t3_import or agy_sync", ErrInvalidIngest, i)
		}
		if sample.TS.IsZero() {
			return nil, nil, fmt.Errorf("%w: quota_samples[%d].ts is required", ErrInvalidIngest, i)
		}
		// The dedupe lookup sends auth_id as a query parameter.
		if len(sample.AuthID) > maxIngestAuthIDBytes || strings.IndexFunc(sample.AuthID, unicode.IsControl) >= 0 {
			return nil, nil, fmt.Errorf("%w: quota_samples[%d].auth_id is too long or has control characters", ErrInvalidIngest, i)
		}
		sample.Source = source
		samples = append(samples, sample)
	}
	return requests, samples, nil
}

// chStringArray renders values as a ClickHouse Array(String) parameter literal.
func chStringArray(values []string) string {
	escaper := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	var b strings.Builder
	b.WriteByte('[')
	for i, v := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('\'')
		b.WriteString(escaper.Replace(v))
		b.WriteByte('\'')
	}
	b.WriteByte(']')
	return b.String()
}

// existingRequestIDs returns which of ids are already stored in obs_requests.
func (q *QueryService) existingRequestIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	found := make(map[string]struct{})
	sql := fmt.Sprintf(`SELECT DISTINCT request_id FROM %s.%s WHERE request_id IN {ids:Array(String)} FORMAT JSONEachRow`, q.client.Database(), TableRequests)
	for start := 0; start < len(ids); {
		end, size := start, 0
		for end < len(ids) && end-start < ingestDedupeChunkIDs && (end == start || size+len(ids[end]) <= ingestDedupeChunkBytes) {
			size += len(ids[end])
			end++
		}
		params := map[string]string{"ids": chStringArray(ids[start:end])}
		if err := q.client.QueryJSONEachRow(ctx, sql, params, func(line []byte) error {
			var row struct {
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return fmt.Errorf("decode existing request id: %w", err)
			}
			found[row.RequestID] = struct{}{}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("check existing request ids: %w", err)
		}
		start = end
	}
	return found, nil
}

// quotaSampleKey identifies one quota sample at the millisecond precision stored in
// ClickHouse.
type quotaSampleKey struct {
	source     string
	authID     string
	windowName string
	tsMilli    int64
}

func newQuotaSampleKey(sample QuotaSampleRecord) quotaSampleKey {
	return quotaSampleKey{
		source:     sample.Source,
		authID:     sample.AuthID,
		windowName: sample.WindowName,
		tsMilli:    sample.TS.UnixMilli(),
	}
}

// existingQuotaSamples returns the stored keys that may match keys. The query
// narrows rows by account and timestamp, which follow the table's sort key; callers
// compare the full key.
func (q *QueryService) existingQuotaSamples(ctx context.Context, keys []quotaSampleKey) (map[quotaSampleKey]struct{}, error) {
	found := make(map[quotaSampleKey]struct{})
	sql := fmt.Sprintf(`SELECT DISTINCT source, auth_id, window_name, toUnixTimestamp64Milli(ts) AS ts_ms
FROM %s.%s
WHERE ts >= {from_ts:DateTime64(3, 'UTC')} AND ts <= {to_ts:DateTime64(3, 'UTC')}
	AND auth_id IN {auth_ids:Array(String)}
	AND toUnixTimestamp64Milli(ts) IN {ts_list:Array(Int64)}
FORMAT JSONEachRow`, q.client.Database(), TableQuotaSamples)
	for start := 0; start < len(keys); {
		var authIDs, timestamps []string
		seenAuth := make(map[string]struct{})
		seenTS := make(map[int64]struct{})
		minTS, maxTS := keys[start].tsMilli, keys[start].tsMilli
		end, size := start, 0
		for ; end < len(keys) && end-start < ingestDedupeChunkIDs && size <= ingestDedupeChunkBytes; end++ {
			key := keys[end]
			if _, ok := seenAuth[key.authID]; !ok {
				seenAuth[key.authID] = struct{}{}
				authIDs = append(authIDs, key.authID)
				size += len(key.authID)
			}
			if _, ok := seenTS[key.tsMilli]; !ok {
				seenTS[key.tsMilli] = struct{}{}
				timestamps = append(timestamps, strconv.FormatInt(key.tsMilli, 10))
			}
			minTS, maxTS = min(minTS, key.tsMilli), max(maxTS, key.tsMilli)
		}
		params := map[string]string{
			"from_ts":  formatCHTime(time.UnixMilli(minTS)),
			"to_ts":    formatCHTime(time.UnixMilli(maxTS)),
			"auth_ids": chStringArray(authIDs),
			"ts_list":  "[" + strings.Join(timestamps, ",") + "]",
		}
		if err := q.client.QueryJSONEachRow(ctx, sql, params, func(line []byte) error {
			var row struct {
				Source     string    `json:"source"`
				AuthID     string    `json:"auth_id"`
				WindowName string    `json:"window_name"`
				TSMilli    flexInt64 `json:"ts_ms"`
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return fmt.Errorf("decode existing quota sample: %w", err)
			}
			found[quotaSampleKey{source: row.Source, authID: row.AuthID, windowName: row.WindowName, tsMilli: int64(row.TSMilli)}] = struct{}{}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("check existing quota samples: %w", err)
		}
		start = end
	}
	return found, nil
}

// Storage returns the active on-disk size of every table in the observability
// database, largest first.
func (q *QueryService) Storage(ctx context.Context) (StorageResponse, error) {
	resp := StorageResponse{Tables: []TableStorage{}}
	if !q.Enabled() {
		return resp, ErrDisabled
	}
	resp.Enabled = true
	resp.Database = q.client.Database()
	// The aliases differ from the column names: ClickHouse may otherwise resolve a
	// column inside an aggregate to the aggregate's own alias.
	const sql = `SELECT
	table AS table_name,
	sum(rows) AS total_rows,
	sum(bytes_on_disk) AS disk_bytes,
	sum(data_compressed_bytes) AS compressed_bytes,
	sum(data_uncompressed_bytes) AS uncompressed_bytes,
	count() AS part_count
FROM system.parts
WHERE database = {db:String} AND active = 1
GROUP BY table
ORDER BY disk_bytes DESC, table_name
FORMAT JSONEachRow`
	err := q.client.QueryJSONEachRow(ctx, sql, map[string]string{"db": resp.Database}, func(line []byte) error {
		var row struct {
			Table             string     `json:"table_name"`
			Rows              flexUint64 `json:"total_rows"`
			DiskBytes         flexUint64 `json:"disk_bytes"`
			CompressedBytes   flexUint64 `json:"compressed_bytes"`
			UncompressedBytes flexUint64 `json:"uncompressed_bytes"`
			Parts             flexUint64 `json:"part_count"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("decode table storage: %w", err)
		}
		resp.TotalBytes += uint64(row.DiskBytes)
		resp.Tables = append(resp.Tables, TableStorage{
			Table:                 row.Table,
			Rows:                  uint64(row.Rows),
			BytesOnDisk:           uint64(row.DiskBytes),
			DataCompressedBytes:   uint64(row.CompressedBytes),
			DataUncompressedBytes: uint64(row.UncompressedBytes),
			Parts:                 uint64(row.Parts),
		})
		return nil
	})
	return resp, err
}

// Ingest writes offline request rows and quota samples. Requests with a non-empty
// request_id that is already stored, or repeated within the batch, are skipped, and
// so are quota samples for the same source, account, window and millisecond.
func (q *QueryService) Ingest(ctx context.Context, req IngestRequest) (IngestResponse, error) {
	var resp IngestResponse
	if !q.Enabled() {
		return resp, ErrDisabled
	}
	requests, samples, errValidate := validateIngest(req)
	if errValidate != nil {
		return resp, errValidate
	}
	if q.recorder != nil && q.recorder.Health().StoragePaused {
		return resp, ErrStoragePaused
	}

	q.ingestMu.Lock()
	defer q.ingestMu.Unlock()

	ids := make([]string, 0, len(requests))
	seen := make(map[string]struct{}, len(requests))
	for _, rec := range requests {
		if _, ok := seen[rec.RequestID]; ok || rec.RequestID == "" {
			continue
		}
		seen[rec.RequestID] = struct{}{}
		ids = append(ids, rec.RequestID)
	}
	taken, errExisting := q.existingRequestIDs(ctx, ids)
	if errExisting != nil {
		return resp, errExisting
	}

	// Both lookups run before the first insert, so a failed lookup writes nothing.
	keys := make([]quotaSampleKey, 0, len(samples))
	seenKeys := make(map[quotaSampleKey]struct{}, len(samples))
	for _, sample := range samples {
		key := newQuotaSampleKey(sample)
		if _, ok := seenKeys[key]; !ok {
			seenKeys[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	takenKeys, errExistingSamples := q.existingQuotaSamples(ctx, keys)
	if errExistingSamples != nil {
		return resp, errExistingSamples
	}

	rows := make([]any, 0, len(requests))
	for _, rec := range requests {
		if rec.RequestID != "" {
			if _, ok := taken[rec.RequestID]; ok {
				resp.SkippedRequests++
				continue
			}
			taken[rec.RequestID] = struct{}{}
		}
		rows = append(rows, rec)
	}
	if err := q.client.InsertBatch(ctx, TableRequests, rows); err != nil {
		return resp, fmt.Errorf("ingest requests: %w", err)
	}
	resp.InsertedRequests = len(rows)
	publisher, _ := q.recorder.(streamPublisher)
	if publisher != nil {
		for _, row := range rows {
			if rec, ok := row.(RequestRecord); ok {
				publisher.publishStreamEvent(requestStreamEvent(rec))
			}
		}
	}

	sampleRows := make([]any, 0, len(samples))
	for _, sample := range samples {
		key := newQuotaSampleKey(sample)
		if _, ok := takenKeys[key]; ok {
			resp.SkippedQuotaSamples++
			continue
		}
		takenKeys[key] = struct{}{}
		sampleRows = append(sampleRows, sample)
	}
	if err := q.client.InsertBatch(ctx, TableQuotaSamples, sampleRows); err != nil {
		return resp, fmt.Errorf("ingest quota samples: %w", err)
	}
	resp.InsertedQuotaSamples = len(sampleRows)
	if publisher != nil {
		for _, row := range sampleRows {
			if sample, ok := row.(QuotaSampleRecord); ok {
				publisher.publishStreamEvent(quotaStreamEvent(sample))
			}
		}
	}
	return resp, nil
}

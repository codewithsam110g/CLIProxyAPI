package observability

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	defaultSchemaRetryInterval = 10 * time.Second
	defaultDiskCheckInterval   = 5 * time.Second
)

type recordKind uint8

const (
	recordKindRequest recordKind = iota + 1
	recordKindAttempt
	recordKindQuota
	recordKindRoute
)

type queuedEvent struct {
	kind    recordKind
	payload any
	bytes   int64 // estimated memory footprint, reserved in queueBytes while queued
}

// queuedEventOverheadBytes covers the record struct itself plus its interface and
// slice slots; the record strings are counted separately.
const queuedEventOverheadBytes = 1024

func sumLen(values ...string) int64 {
	var n int64
	for _, v := range values {
		n += int64(len(v))
	}
	return n
}

// estimateEventBytes returns the approximate memory a queued record keeps alive.
func estimateEventBytes(payload any) int64 {
	n := int64(queuedEventOverheadBytes)
	switch r := payload.(type) {
	case RequestRecord:
		n += sumLen(r.Source, r.RequestID, r.SessionID, r.ParentSessionID, r.CallerScope, r.ClientIP, r.Project,
			r.Endpoint, r.Protocol, r.RequestedModel, r.ServingModel, r.Provider, r.AuthID, r.AccountLabel,
			r.RouteReason, r.ErrorClass, r.ErrorMessage, r.UsageQuality, r.SystemPrompt, r.UserPreview,
			r.AssistantPreview, r.MessagesJSON, r.ResponseText, r.ResponseThinking, r.ResponseToolCallsJSON,
			r.RequestBodyJSON, r.ResponseBodyJSON)
	case AttemptRecord:
		n += sumLen(r.Source, r.RequestID, r.SessionID, r.Provider, r.AuthID, r.AccountLabel, r.UpstreamModel,
			r.ServingModel, r.RetryReason, r.ErrorMessage)
	case QuotaSampleRecord:
		n += sumLen(r.Source, r.AuthID, r.AccountLabel, r.Provider, r.WindowName, r.StopReason)
	case RouteEventRecord:
		n += sumLen(r.Source, r.SessionID, r.ParentSessionID, r.Model, r.Provider, r.EventType, r.FromAuthID,
			r.ToAuthID, r.Reason)
	}
	return n
}

// RecorderOption customizes AsyncRecorder behavior (primarily for deterministic testing).
type RecorderOption func(*AsyncRecorder)

// WithDiskUsageFunc overrides the ClickHouse database byte check.
func WithDiskUsageFunc(fn func(context.Context) (uint64, error)) RecorderOption {
	return func(r *AsyncRecorder) {
		if fn != nil {
			r.dbBytesFunc = fn
		}
	}
}

// WithFreeDiskFunc overrides host free-space checking.
func WithFreeDiskFunc(fn func(string) (uint64, error)) RecorderOption {
	return func(r *AsyncRecorder) {
		if fn != nil {
			r.freeBytesFunc = fn
		}
	}
}

// WithNowFunc overrides the wall clock used for retry/check intervals.
func WithNowFunc(fn func() time.Time) RecorderOption {
	return func(r *AsyncRecorder) {
		if fn != nil {
			r.now = fn
		}
	}
}

// WithDiskCheckInterval overrides how frequently disk caps are re-queried.
func WithDiskCheckInterval(d time.Duration) RecorderOption {
	return func(r *AsyncRecorder) {
		if d >= 0 {
			r.diskCheckInterval = d
		}
	}
}

// AsyncRecorder queues observability events on a bounded channel and flushes
// them in ZSTD-compressed JSONEachRow batches from a single background goroutine.
type AsyncRecorder struct {
	cfg               Config
	client            *Client
	ch                chan queuedEvent
	now               func() time.Time
	dbBytesFunc       func(context.Context) (uint64, error)
	freeBytesFunc     func(string) (uint64, error)
	diskCheckInterval time.Duration

	enqueueMu sync.RWMutex
	closed    bool
	closeOnce sync.Once
	stopCh    chan struct{}
	done      chan struct{}
	// drainCtx holds the caller-supplied shutdown context for final flush.
	drainCtx atomic.Pointer[context.Context]

	reachable     atomic.Bool
	schemaReady   atomic.Bool
	storagePaused atomic.Bool

	dbBytesUsed       atomic.Uint64
	freeDiskBytes     atomic.Uint64
	enqueuedTotal     atomic.Uint64
	writtenTotal      atomic.Uint64
	droppedQueueFull  atomic.Uint64
	droppedDiskLimit  atomic.Uint64
	droppedWriteError atomic.Uint64
	queueBytes        atomic.Int64

	stream streamHub
	deltas *sessionDeltaTracker

	stateMu            sync.RWMutex
	storagePauseReason string
	lastFlushAt        time.Time
	lastError          string
	lastDiskCheck      time.Time
	lastSchemaAttempt  time.Time
}

// NewAsyncRecorder creates and starts a background ClickHouse recorder.
func NewAsyncRecorder(cfg Config, client *Client, opts ...RecorderOption) *AsyncRecorder {
	cfg = cfg.WithDefaults()
	r := &AsyncRecorder{
		cfg:               cfg,
		client:            client,
		ch:                make(chan queuedEvent, cfg.ClickHouse.MaxQueueItems),
		now:               time.Now,
		freeBytesFunc:     freeDiskBytes,
		diskCheckInterval: defaultDiskCheckInterval,
		stopCh:            make(chan struct{}),
		done:              make(chan struct{}),
		deltas:            newSessionDeltaTracker(maxDeltaSessions),
	}
	if client != nil {
		r.dbBytesFunc = client.QueryDatabaseBytes
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	go r.run()
	return r
}

// Enabled implements Recorder.
func (r *AsyncRecorder) Enabled() bool {
	return r != nil && r.cfg.Enabled && r.client != nil
}

// Client returns the underlying ClickHouse HTTP client.
func (r *AsyncRecorder) Client() *Client {
	if r == nil {
		return nil
	}
	return r.client
}

// RuntimeConfig returns the effective observability configuration.
func (r *AsyncRecorder) RuntimeConfig() Config {
	if r == nil {
		return DefaultConfig()
	}
	return r.cfg
}

// RecordRequest enqueues a request record without blocking.
func (r *AsyncRecorder) RecordRequest(rec RequestRecord) {
	if rec.TS.IsZero() {
		rec.TS = r.now().UTC()
	}
	rec.Source = NormalizeSource(rec.Source)
	r.publishStreamEvent(requestStreamEvent(rec))
	if !r.Enabled() {
		return
	}
	ch := r.cfg.ClickHouse
	delta := ch.DeltaMessages && rec.Source == SourceLive && rec.SessionID != ""
	if delta {
		r.deltas.trim(&rec, r.now())
	}
	if ch.StripBase64Media {
		rec.SystemPrompt = StripBase64MediaString(rec.SystemPrompt)
		rec.MessagesJSON = StripBase64MediaString(rec.MessagesJSON)
	}
	if !r.enqueue(queuedEvent{kind: recordKindRequest, payload: rec}) && delta {
		r.deltas.forget(rec.SessionID)
	}
}

// forgetLostSessions makes sessions with unwritten rows store their full history
// again, because later deltas would otherwise build on rows that do not exist.
func (r *AsyncRecorder) forgetLostSessions(requests []any) {
	for _, row := range requests {
		if rec, ok := row.(RequestRecord); ok && rec.Source == SourceLive {
			r.deltas.forget(rec.SessionID)
		}
	}
}

// RecordAttempt enqueues an upstream attempt record without blocking.
func (r *AsyncRecorder) RecordAttempt(rec AttemptRecord) {
	if rec.TS.IsZero() {
		rec.TS = r.now().UTC()
	}
	rec.Source = NormalizeSource(rec.Source)
	r.enqueue(queuedEvent{kind: recordKindAttempt, payload: rec})
}

// RecordQuotaSample enqueues a quota sample record without blocking.
func (r *AsyncRecorder) RecordQuotaSample(rec QuotaSampleRecord) {
	if rec.TS.IsZero() {
		rec.TS = r.now().UTC()
	}
	rec.Source = NormalizeSource(rec.Source)
	r.publishStreamEvent(quotaStreamEvent(rec))
	r.enqueue(queuedEvent{kind: recordKindQuota, payload: rec})
}

// RecordRouteEvent enqueues a routing event record without blocking.
func (r *AsyncRecorder) RecordRouteEvent(rec RouteEventRecord) {
	if rec.TS.IsZero() {
		rec.TS = r.now().UTC()
	}
	rec.Source = NormalizeSource(rec.Source)
	r.publishStreamEvent(routeStreamEvent(rec))
	r.enqueue(queuedEvent{kind: recordKindRoute, payload: rec})
}

// enqueue reports whether the event was accepted.
func (r *AsyncRecorder) enqueue(ev queuedEvent) bool {
	if r == nil || !r.Enabled() {
		return false
	}
	if r.storagePaused.Load() {
		r.droppedDiskLimit.Add(1)
		return false
	}
	r.enqueueMu.RLock()
	defer r.enqueueMu.RUnlock()
	if r.closed {
		return false
	}
	// Reserve before sending so the consumer never releases bytes that were not
	// added yet.
	ev.bytes = estimateEventBytes(ev.payload)
	if !r.reserveQueueBytes(ev.bytes) {
		r.droppedQueueFull.Add(1)
		return false
	}
	select {
	case r.ch <- ev:
		r.enqueuedTotal.Add(1)
		return true
	default:
		r.queueBytes.Add(-ev.bytes)
		r.droppedQueueFull.Add(1)
		return false
	}
}

// reserveQueueBytes accounts for n queued bytes, or reports false when they would
// exceed the configured bound.
func (r *AsyncRecorder) reserveQueueBytes(n int64) bool {
	limit := r.cfg.ClickHouse.MaxQueueBytes
	for {
		current := r.queueBytes.Load()
		if limit > 0 && current+n > limit {
			return false
		}
		if r.queueBytes.CompareAndSwap(current, current+n) {
			return true
		}
	}
}

// Subscribe implements Recorder.
func (r *AsyncRecorder) Subscribe() (<-chan StreamEvent, func()) {
	if !r.Enabled() {
		return closedStream()
	}
	return r.stream.subscribe()
}

// publishStreamEvent notifies live subscribers without blocking. It is independent
// of the storage queue, so the live view keeps working while writes are paused.
func (r *AsyncRecorder) publishStreamEvent(ev StreamEvent) {
	if !r.Enabled() {
		return
	}
	r.stream.publish(ev)
}

// Health returns a point-in-time snapshot of health, storage headroom, and gap counters.
func (r *AsyncRecorder) Health() HealthStatus {
	if r == nil {
		return HealthStatus{}
	}
	r.stateMu.RLock()
	pauseReason := r.storagePauseReason
	lastFlush := r.lastFlushAt
	lastErr := r.lastError
	r.stateMu.RUnlock()

	return HealthStatus{
		Enabled:            r.Enabled(),
		Reachable:          r.reachable.Load(),
		SchemaReady:        r.schemaReady.Load(),
		StoragePaused:      r.storagePaused.Load(),
		StoragePauseReason: pauseReason,
		Endpoint:           r.cfg.ClickHouse.Endpoint,
		Database:           r.cfg.ClickHouse.Database,
		DBBytesUsed:        r.dbBytesUsed.Load(),
		MaxDiskBytes:       r.cfg.ClickHouse.MaxDiskBytes,
		FreeDiskBytes:      r.freeDiskBytes.Load(),
		MinFreeDiskBytes:   r.cfg.ClickHouse.MinFreeDiskBytes,
		QueueDepth:         len(r.ch),
		QueueCapacity:      cap(r.ch),
		QueueBytes:         r.queueBytes.Load(),
		QueueMaxBytes:      r.cfg.ClickHouse.MaxQueueBytes,
		EnqueuedTotal:      r.enqueuedTotal.Load(),
		WrittenTotal:       r.writtenTotal.Load(),
		DroppedQueueFull:   r.droppedQueueFull.Load(),
		DroppedDiskLimit:   r.droppedDiskLimit.Load(),
		DroppedWriteError:  r.droppedWriteError.Load(),
		LastFlushAt:        lastFlush,
		LastError:          lastErr,
	}
}

// Close stops accepting new events, drains queued events, and flushes pending
// batches until completion or ctx expiration.
func (r *AsyncRecorder) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.closeOnce.Do(func() {
		ctxCopy := ctx
		r.drainCtx.Store(&ctxCopy)
		r.enqueueMu.Lock()
		r.closed = true
		close(r.ch)
		r.enqueueMu.Unlock()
		r.stream.close()
		close(r.stopCh)
	})
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type batchSet struct {
	requests []any
	attempts []any
	quotas   []any
	routes   []any
	bytes    int64
}

func (b *batchSet) add(ev queuedEvent) {
	b.bytes += ev.bytes
	switch ev.kind {
	case recordKindRequest:
		b.requests = append(b.requests, ev.payload)
	case recordKindAttempt:
		b.attempts = append(b.attempts, ev.payload)
	case recordKindQuota:
		b.quotas = append(b.quotas, ev.payload)
	case recordKindRoute:
		b.routes = append(b.routes, ev.payload)
	}
}

func (b *batchSet) total() int {
	return len(b.requests) + len(b.attempts) + len(b.quotas) + len(b.routes)
}

func (b *batchSet) clear() {
	// Zero the reused slots so flushed bodies can be collected.
	clear(b.requests)
	clear(b.attempts)
	clear(b.quotas)
	clear(b.routes)
	b.requests = b.requests[:0]
	b.attempts = b.attempts[:0]
	b.quotas = b.quotas[:0]
	b.routes = b.routes[:0]
	b.bytes = 0
}

func (r *AsyncRecorder) run() {
	defer close(r.done)

	batchSize := r.cfg.ClickHouse.BatchSize
	maxBatchBytes := r.cfg.ClickHouse.MaxQueueBytes
	interval := time.Duration(r.cfg.ClickHouse.FlushIntervalMs) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var batches batchSet
	r.ensureSchemaAndGuard(context.Background(), true)

	for {
		select {
		case ev, ok := <-r.ch:
			if !ok {
				ctx := context.Background()
				if stored := r.drainCtx.Load(); stored != nil && *stored != nil {
					ctx = *stored
				}
				r.flush(ctx, &batches)
				return
			}
			r.queueBytes.Add(-ev.bytes)
			batches.add(ev)
			// Large bodies flush early, so the pending batch stays bounded in bytes
			// as well once its records have left the queue.
			if batches.total() >= batchSize || batches.bytes >= maxBatchBytes {
				r.flush(context.Background(), &batches)
			}
		case <-ticker.C:
			if batches.total() > 0 {
				r.flush(context.Background(), &batches)
			} else if !r.schemaReady.Load() || r.storagePaused.Load() {
				r.ensureSchemaAndGuard(context.Background(), false)
			}
		}
	}
}

func (r *AsyncRecorder) setLastError(err error) {
	r.stateMu.Lock()
	if err == nil {
		r.lastError = ""
	} else {
		r.lastError = err.Error()
	}
	r.stateMu.Unlock()
}

func (r *AsyncRecorder) ensureSchemaAndGuard(ctx context.Context, forceDiskCheck bool) bool {
	if r.client == nil {
		return false
	}
	now := r.now()

	if !r.schemaReady.Load() {
		r.stateMu.RLock()
		lastAttempt := r.lastSchemaAttempt
		r.stateMu.RUnlock()
		if !forceDiskCheck && !lastAttempt.IsZero() && now.Sub(lastAttempt) < defaultSchemaRetryInterval {
			return false
		}
		r.stateMu.Lock()
		r.lastSchemaAttempt = now
		r.stateMu.Unlock()

		if err := r.client.EnsureSchema(ctx); err != nil {
			r.reachable.Store(false)
			r.setLastError(err)
			log.WithError(err).Debug("observability: clickhouse schema bootstrap failed")
			return false
		}
		r.schemaReady.Store(true)
		r.reachable.Store(true)
		r.setLastError(nil)
	}

	r.stateMu.RLock()
	lastCheck := r.lastDiskCheck
	r.stateMu.RUnlock()
	if !forceDiskCheck && !lastCheck.IsZero() && now.Sub(lastCheck) < r.diskCheckInterval {
		return !r.storagePaused.Load()
	}
	r.stateMu.Lock()
	r.lastDiskCheck = now
	r.stateMu.Unlock()

	var paused bool
	var reason string

	if r.cfg.ClickHouse.MaxDiskBytes > 0 && r.dbBytesFunc != nil {
		dbBytes, err := r.dbBytesFunc(ctx)
		if err != nil {
			r.reachable.Store(false)
			r.setLastError(err)
			log.WithError(err).Debug("observability: clickhouse disk usage check failed")
			return false
		}
		r.reachable.Store(true)
		r.dbBytesUsed.Store(dbBytes)
		if dbBytes >= uint64(r.cfg.ClickHouse.MaxDiskBytes) {
			paused = true
			reason = "clickhouse table cap reached"
		}
	}

	if r.cfg.ClickHouse.MinFreeDiskBytes > 0 && r.freeBytesFunc != nil {
		freeBytes, err := r.freeBytesFunc(r.cfg.ClickHouse.DiskCheckPath)
		if err != nil {
			if !errors.Is(err, errDiskCheckUnsupported) {
				log.WithError(err).Debug("observability: free disk check failed")
			}
		} else {
			r.freeDiskBytes.Store(freeBytes)
			if !paused && freeBytes < uint64(r.cfg.ClickHouse.MinFreeDiskBytes) {
				paused = true
				reason = "host free disk below reserve"
			}
		}
	}

	wasPaused := r.storagePaused.Swap(paused)
	r.stateMu.Lock()
	r.storagePauseReason = reason
	r.stateMu.Unlock()
	if paused && !wasPaused {
		log.WithField("reason", reason).Warn("observability: storage guardrail reached; pausing writes without deleting history")
	} else if !paused && wasPaused {
		log.Info("observability: storage headroom restored; resuming writes")
	}
	return !paused
}

var errDiskCheckUnsupported = errors.New("free disk check unsupported on this platform")

func (r *AsyncRecorder) flush(ctx context.Context, batches *batchSet) {
	total := batches.total()
	if total == 0 {
		return
	}
	if !r.ensureSchemaAndGuard(ctx, false) {
		if r.storagePaused.Load() {
			r.droppedDiskLimit.Add(uint64(total))
		} else {
			r.droppedWriteError.Add(uint64(total))
		}
		r.forgetLostSessions(batches.requests)
		batches.clear()
		return
	}

	tables := []struct {
		name string
		rows []any
	}{
		{name: TableRequests, rows: batches.requests},
		{name: TableAttempts, rows: batches.attempts},
		{name: TableQuotaSamples, rows: batches.quotas},
		{name: TableRouteEvents, rows: batches.routes},
	}

	var wrote uint64
	var failed uint64
	var lastErr error
	for _, t := range tables {
		if len(t.rows) == 0 {
			continue
		}
		if err := r.client.InsertBatch(ctx, t.name, t.rows); err != nil {
			failed += uint64(len(t.rows))
			lastErr = err
			if t.name == TableRequests {
				r.forgetLostSessions(t.rows)
			}
			log.WithError(err).WithField("table", t.name).Debug("observability: clickhouse batch insert failed")
			continue
		}
		wrote += uint64(len(t.rows))
	}

	if wrote > 0 {
		r.writtenTotal.Add(wrote)
		r.reachable.Store(true)
		r.stateMu.Lock()
		r.lastFlushAt = r.now().UTC()
		if failed == 0 {
			r.lastError = ""
		}
		r.stateMu.Unlock()
	}
	if failed > 0 {
		r.droppedWriteError.Add(failed)
		if wrote == 0 {
			r.reachable.Store(false)
		}
		r.setLastError(lastErr)
	}
	batches.clear()
}

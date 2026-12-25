package observability

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestRecorder(t *testing.T, cfg Config, client *Client) *AsyncRecorder {
	t.Helper()
	rec := NewAsyncRecorder(cfg, client, WithFreeDiskFunc(func(string) (uint64, error) {
		return 100 << 30, nil
	}))
	t.Cleanup(func() { _ = rec.Close(context.Background()) })
	return rec
}

func TestRecorderQueueByteBound(t *testing.T) {
	// The worker blocks on its first ClickHouse call, so nothing leaves the queue.
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()

	cfg := testObsConfig(srv.URL)
	body := strings.Repeat("x", 10_000)
	item := estimateEventBytes(RequestRecord{Source: SourceLive, RequestBodyJSON: body})
	if item < int64(len(body)) || item > int64(len(body))+2048 {
		t.Fatalf("estimated bytes = %d for a %d byte body", item, len(body))
	}
	cfg.ClickHouse.MaxQueueBytes = 2*item + item/2
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewAsyncRecorder(cfg, client)
	for range 5 {
		rec.RecordRequest(RequestRecord{RequestBodyJSON: body})
	}
	h := rec.Health()
	if h.QueueBytes != 2*item || h.QueueMaxBytes != cfg.ClickHouse.MaxQueueBytes || h.QueueDepth != 2 || h.EnqueuedTotal != 2 || h.DroppedQueueFull != 3 {
		t.Fatalf("health = %+v, want 2 queued items of %d bytes and 3 drops", h, item)
	}
	// Small records still fit next to the large ones.
	rec.RecordRouteEvent(RouteEventRecord{EventType: "bind"})
	if h = rec.Health(); h.EnqueuedTotal != 3 {
		t.Fatalf("small record was not queued: %+v", h)
	}

	close(release)
	if err = rec.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h = rec.Health(); h.QueueBytes != 0 || h.QueueDepth != 0 {
		t.Fatalf("drained queue still accounts for bytes: %+v", h)
	}
}

func TestRecorderFullQueueReleasesReservedBytes(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	cfg := testObsConfig(srv.URL)
	cfg.ClickHouse.MaxQueueItems = 1
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := NewAsyncRecorder(cfg, client)
	defer func() { _ = rec.Close(context.Background()) }()
	defer close(release)
	for range 4 {
		rec.RecordRouteEvent(RouteEventRecord{EventType: "bind"})
	}
	want := estimateEventBytes(RouteEventRecord{Source: SourceLive, EventType: "bind"})
	if h := rec.Health(); h.QueueBytes != want || h.DroppedQueueFull != 3 {
		t.Fatalf("health = %+v, want %d queued bytes and 3 drops", h, want)
	}
}

func receiveEvent(t *testing.T, ch <-chan StreamEvent) StreamEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("stream closed unexpectedly")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no stream event")
	}
	return StreamEvent{}
}

func TestRecorderStreamPublishesCompactEvents(t *testing.T) {
	mock := newMockClickHouse(t)
	cfg := testObsConfig(mock.server.URL)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := newTestRecorder(t, cfg, client)
	events, cancel := rec.Subscribe()
	defer cancel()

	const secret = "body-content"
	rec.RecordRequest(RequestRecord{
		RequestID: "r1", SessionID: "s1", RequestedModel: "asked", ServingModel: "served", StatusCode: 200, AuthID: "a1",
		SystemPrompt: secret, UserPreview: secret, AssistantPreview: secret, MessagesJSON: secret, ResponseText: secret,
		ResponseThinking: secret, ResponseToolCallsJSON: secret, RequestBodyJSON: secret, ResponseBodyJSON: secret,
		ErrorMessage: secret, CallerScope: secret,
	})
	rec.RecordAttempt(AttemptRecord{RequestID: "not-streamed"})
	rec.RecordRouteEvent(RouteEventRecord{EventType: "move", FromAuthID: "a1", ToAuthID: "a2", Reason: secret})
	rec.RecordQuotaSample(QuotaSampleRecord{AuthID: "a1", WindowName: "5-hour", RemainingPercent: 0, StopReason: secret})
	rec.RecordQuotaSample(QuotaSampleRecord{AuthID: "a1", RemainingPercent: math.NaN()})

	req := receiveEvent(t, events)
	if req.Type != StreamEventRequest || req.Model != "served" || req.RequestID != "r1" || req.StatusCode != 200 || req.Source != SourceLive || req.TS.IsZero() {
		t.Fatalf("request event = %+v", req)
	}
	route := receiveEvent(t, events)
	if route.Type != StreamEventRoute || route.EventType != "move" || route.AuthID != "a2" {
		t.Fatalf("route event = %+v", route)
	}
	quota := receiveEvent(t, events)
	if quota.Type != StreamEventQuotaSample || quota.RemainingPct == nil || *quota.RemainingPct != 0 {
		t.Fatalf("an exhausted window must keep remaining_percent 0: %+v", quota)
	}
	nan := receiveEvent(t, events)
	for _, ev := range []StreamEvent{req, route, quota, nan} {
		raw, errMarshal := json.Marshal(ev)
		if errMarshal != nil {
			t.Fatalf("event is not encodable: %v", errMarshal)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("event leaked content: %s", raw)
		}
	}
}

func TestStreamHubLimitsAndLifecycle(t *testing.T) {
	var hub streamHub
	slow, cancelSlow := hub.subscribe()
	for range streamSubscriberBuffer + 10 {
		hub.publish(StreamEvent{Type: StreamEventRequest})
	}
	if len(slow) != streamSubscriberBuffer {
		t.Fatalf("slow subscriber buffered %d events, want %d", len(slow), streamSubscriberBuffer)
	}
	cancelSlow()
	cancelSlow() // cancelling twice is safe

	var last func()
	open := make([]<-chan StreamEvent, 0, maxStreamSubscribers)
	for range maxStreamSubscribers {
		ch, cancel := hub.subscribe()
		open = append(open, ch)
		last = cancel
	}
	extra, cancelExtra := hub.subscribe()
	if _, ok := <-extra; ok {
		t.Fatal("subscriber over the limit was accepted")
	}
	cancelExtra()
	last()
	replacement, cancelReplacement := hub.subscribe()
	select {
	case <-replacement:
		t.Fatal("a freed slot was not reusable")
	default:
	}

	hub.close()
	cancelReplacement()
	if _, ok := <-open[0]; ok {
		t.Fatal("closing the hub must end subscriptions")
	}
	hub.publish(StreamEvent{})
	if ch, _ := hub.subscribe(); ch != nil {
		if _, ok := <-ch; ok {
			t.Fatal("closed hub accepted a subscriber")
		}
	}
	if ch, cancel := (NoopRecorder{}).Subscribe(); ch != nil {
		cancel()
		if _, ok := <-ch; ok {
			t.Fatal("NoopRecorder must return a closed channel")
		}
	}
}

func TestIngestDedupesQuotaSamplesAndStreamsInsertedRows(t *testing.T) {
	ts := time.Date(2026, 11, 1, 8, 0, 0, 123_000_000, time.UTC)
	sample := func(auth, window string, at time.Time) QuotaSampleRecord {
		return QuotaSampleRecord{TS: at, Source: SourceAgySync, AuthID: auth, WindowName: window, RemainingPercent: 40}
	}
	mock := newMockClickHouse(t)
	var lookups []url.Values
	mock.queryHandler = func(sql string, params url.Values) (int, string) {
		if !strings.Contains(sql, TableQuotaSamples) {
			return 200, ""
		}
		lookups = append(lookups, params)
		// The second row shares the account and time but is another source, so it must
		// not hide the agy_sync sample for the weekly window.
		ms := jsonUint(uint64(ts.UnixMilli()))
		return 200, `{"source":"agy_sync","auth_id":"a1","window_name":"5-hour","ts_ms":"` + ms + `"}` + "\n" +
			`{"source":"backfill","auth_id":"a1","window_name":"weekly","ts_ms":"` + ms + `"}` + "\n"
	}
	cfg := testObsConfig(mock.server.URL)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := newTestRecorder(t, cfg, client)
	events, cancel := rec.Subscribe()
	defer cancel()
	q := NewQueryService(client, rec)

	resp, err := q.Ingest(context.Background(), IngestRequest{
		Requests: []RequestRecord{{TS: ts, Source: SourceBackfill, RequestID: "r1"}},
		QuotaSamples: []QuotaSampleRecord{
			sample("a1", "5-hour", ts),                           // stored
			sample("a1", "weekly", ts),                           // new
			sample("a1", "weekly", ts.Add(400*time.Microsecond)), // same stored millisecond
			sample("a1", "weekly", ts.Add(time.Millisecond)),     // new
			sample("a2", "5-hour", ts),                           // new
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp != (IngestResponse{InsertedRequests: 1, InsertedQuotaSamples: 3, SkippedQuotaSamples: 2}) {
		t.Fatalf("resp = %+v", resp)
	}
	mock.mu.Lock()
	if rows := mock.inserts[TableQuotaSamples]; len(rows) != 3 || rows[0]["window_name"] != "weekly" || rows[2]["auth_id"] != "a2" {
		t.Errorf("inserted samples = %v", rows)
	}
	if len(lookups) != 1 || lookups[0].Get("param_auth_ids") != "['a1','a2']" ||
		lookups[0].Get("param_from_ts") != "2026-11-01 08:00:00.123" || lookups[0].Get("param_to_ts") != "2026-11-01 08:00:00.124" {
		t.Errorf("lookups = %v", lookups)
	}
	mock.mu.Unlock()

	if ev := receiveEvent(t, events); ev.Type != StreamEventRequest || ev.RequestID != "r1" {
		t.Fatalf("first event = %+v", ev)
	}
	for range 3 {
		if ev := receiveEvent(t, events); ev.Type != StreamEventQuotaSample || ev.Source != SourceAgySync {
			t.Fatalf("quota event = %+v", ev)
		}
	}
	if len(events) != 0 {
		t.Fatalf("%d events for skipped rows", len(events))
	}

	// Large batches are looked up in bounded chunks.
	mock.mu.Lock()
	lookups = nil
	mock.mu.Unlock()
	many := make([]QuotaSampleRecord, ingestDedupeChunkIDs+1)
	for i := range many {
		many[i] = sample("a3", "5-hour", ts.Add(time.Duration(i)*time.Second))
	}
	if _, err = q.Ingest(context.Background(), IngestRequest{QuotaSamples: many}); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(lookups) != 2 {
		t.Fatalf("lookups = %d, want 2 chunks", len(lookups))
	}
}

func TestQueryServiceStorageDecodesStringIntegers(t *testing.T) {
	mock := newMockClickHouse(t)
	mock.queryHandler = func(sql string, params url.Values) (int, string) {
		if !strings.Contains(sql, "GROUP BY table") || params.Get("param_db") != "cliproxy_obs" {
			return 500, "unexpected query"
		}
		return 200, `{"table_name":"obs_requests","total_rows":"127500","disk_bytes":"18446744073709551000","compressed_bytes":"100000000","uncompressed_bytes":"820000000","part_count":"14"}` + "\n" +
			`{"table_name":"obs_attempts","total_rows":5,"disk_bytes":100,"compressed_bytes":90,"uncompressed_bytes":400,"part_count":1}` + "\n"
	}
	client, err := NewClient(testObsConfig(mock.server.URL))
	if err != nil {
		t.Fatal(err)
	}
	got, err := NewQueryService(client, nil).Storage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Database != "cliproxy_obs" || got.TotalBytes != 18446744073709551100 || len(got.Tables) != 2 {
		t.Fatalf("storage = %+v", got)
	}
	want := TableStorage{Table: "obs_requests", Rows: 127500, BytesOnDisk: 18446744073709551000, DataCompressedBytes: 100000000, DataUncompressedBytes: 820000000, Parts: 14}
	if got.Tables[0] != want || got.Tables[1].Rows != 5 {
		t.Fatalf("tables = %+v", got.Tables)
	}

	mock.queryHandler = func(string, url.Values) (int, string) { return 200, "" }
	empty, err := NewQueryService(client, nil).Storage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(empty); !strings.Contains(string(raw), `"tables":[]`) {
		t.Fatalf("empty storage = %s", raw)
	}
}

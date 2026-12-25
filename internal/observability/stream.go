package observability

import (
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxStreamSubscribers bounds concurrent live event stream subscribers.
	maxStreamSubscribers = 32
	// streamSubscriberBuffer is how many events one subscriber may lag behind
	// before further events are dropped for it.
	streamSubscriberBuffer = 64

	// Stream event types.
	StreamEventRequest     = "request"
	StreamEventRoute       = "route_event"
	StreamEventQuotaSample = "quota_sample"
)

// StreamEvent is a compact live notification about one recorded row. It carries
// metadata only: bodies, prompts, previews and error text are never included.
type StreamEvent struct {
	Type         string    `json:"type"` // "request" | "route_event" | "quota_sample"
	TS           time.Time `json:"ts"`
	Source       string    `json:"source"`
	RequestID    string    `json:"request_id,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	Project      string    `json:"project,omitempty"`
	ClientIP     string    `json:"client_ip,omitempty"`
	Provider     string    `json:"provider,omitempty"`
	Model        string    `json:"model,omitempty"`
	AuthID       string    `json:"auth_id,omitempty"`
	AccountLabel string    `json:"account_label,omitempty"`
	StatusCode   uint16    `json:"status_code,omitempty"`
	EventType    string    `json:"event_type,omitempty"`
	WindowName   string    `json:"window_name,omitempty"`
	RemainingPct *float64  `json:"remaining_percent,omitempty"`
}

// streamPublisher is implemented by recorders that fan events out to live
// subscribers. Manual ingest uses it because it writes past the recorder queue.
type streamPublisher interface {
	publishStreamEvent(StreamEvent)
}

// streamHub fans events out to a bounded set of subscribers. Publishing never
// blocks: a subscriber with a full buffer misses the event.
type streamHub struct {
	count  atomic.Int32 // lets publish skip the lock when nobody listens
	mu     sync.RWMutex
	subs   map[chan StreamEvent]struct{}
	closed bool
}

// closedStream returns an already closed channel and a no-op cancel function.
func closedStream() (<-chan StreamEvent, func()) {
	ch := make(chan StreamEvent)
	close(ch)
	return ch, func() {}
}

// subscribe registers a subscriber. It returns a closed channel when the hub is
// closed or already serves maxStreamSubscribers.
func (h *streamHub) subscribe() (<-chan StreamEvent, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.subs) >= maxStreamSubscribers {
		return closedStream()
	}
	if h.subs == nil {
		h.subs = make(map[chan StreamEvent]struct{})
	}
	ch := make(chan StreamEvent, streamSubscriberBuffer)
	h.subs[ch] = struct{}{}
	h.count.Store(int32(len(h.subs)))
	return ch, func() { h.unsubscribe(ch) }
}

func (h *streamHub) unsubscribe(ch chan StreamEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[ch]; !ok {
		return
	}
	delete(h.subs, ch)
	h.count.Store(int32(len(h.subs)))
	close(ch)
}

func (h *streamHub) publish(ev StreamEvent) {
	if h.count.Load() == 0 {
		return
	}
	// Channels are only closed under the write lock, so sending is safe here.
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// close ends every subscription and rejects new ones.
func (h *streamHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for ch := range h.subs {
		close(ch)
	}
	h.subs = nil
	h.count.Store(0)
}

func firstNonBlank(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func requestStreamEvent(rec RequestRecord) StreamEvent {
	return StreamEvent{
		Type:         StreamEventRequest,
		TS:           rec.TS,
		Source:       rec.Source,
		RequestID:    rec.RequestID,
		SessionID:    rec.SessionID,
		Project:      rec.Project,
		ClientIP:     rec.ClientIP,
		Provider:     rec.Provider,
		Model:        firstNonBlank(rec.ServingModel, rec.RequestedModel),
		AuthID:       rec.AuthID,
		AccountLabel: rec.AccountLabel,
		StatusCode:   rec.StatusCode,
	}
}

func routeStreamEvent(rec RouteEventRecord) StreamEvent {
	return StreamEvent{
		Type:      StreamEventRoute,
		TS:        rec.TS,
		Source:    rec.Source,
		SessionID: rec.SessionID,
		Provider:  rec.Provider,
		Model:     rec.Model,
		AuthID:    firstNonBlank(rec.ToAuthID, rec.FromAuthID),
		EventType: rec.EventType,
	}
}

func quotaStreamEvent(rec QuotaSampleRecord) StreamEvent {
	ev := StreamEvent{
		Type:         StreamEventQuotaSample,
		TS:           rec.TS,
		Source:       rec.Source,
		Provider:     rec.Provider,
		AuthID:       rec.AuthID,
		AccountLabel: rec.AccountLabel,
		WindowName:   rec.WindowName,
	}
	// JSON cannot carry NaN or Inf.
	if pct := rec.RemainingPercent; !math.IsNaN(pct) && !math.IsInf(pct, 0) {
		ev.RemainingPct = &pct
	}
	return ev
}

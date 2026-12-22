// Package hub fans telemetry events out to the WebSocket clients of this
// c2-server. A client that cannot keep up is dropped (its channel closed);
// the browser reconnects and starts again from a snapshot, which is better
// than showing positions that lag further and further behind.
package hub

import (
	"sync"

	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

type Hub struct {
	mu   sync.Mutex
	subs map[*Sub]struct{}
	buf  int
}

// Sub is one subscriber. C is closed when the hub drops it.
type Sub struct {
	C chan domain.Event
}

// New returns a hub whose subscribers buffer up to buf events.
func New(buf int) *Hub {
	if buf <= 0 {
		buf = 256
	}
	return &Hub{subs: map[*Sub]struct{}{}, buf: buf}
}

func (h *Hub) Subscribe() *Sub {
	s := &Sub{C: make(chan domain.Event, h.buf)}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// Unsubscribe removes s; safe to call after the hub dropped it.
func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.C)
	}
}

// Publish never blocks.
func (h *Hub) Publish(e domain.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.C <- e:
		default:
			delete(h.subs, s)
			close(s.C)
		}
	}
}

// Count returns the number of subscribers.
func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

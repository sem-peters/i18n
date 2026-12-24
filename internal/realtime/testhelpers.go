package realtime

import (
	"context"
	"sync"
)

// TestConn is a fake hub connection for conformance and unit tests. It
// captures outbound frames in a buffered channel without a real WebSocket,
// so tests can drive the hub's delivery logic deterministically.
type TestConn struct {
	ID           string
	Sub          Subscription
	Send         chan Frame
	Done         chan struct{}
	LastNotified int64
	closeOnce    sync.Once
}

// NewTestConn builds a fake connection with the given subscription and
// last-notified sequence.
func NewTestConn(id string, sub Subscription, lastNotified int64) *TestConn {
	return &TestConn{
		ID:           id,
		Sub:          sub,
		Send:         make(chan Frame, 256),
		Done:         make(chan struct{}),
		LastNotified: lastNotified,
	}
}

// TryReceive returns one pending frame, or false when none is queued.
func (c *TestConn) TryReceive() (Frame, bool) {
	select {
	case frame := <-c.Send:
		return frame, true
	default:
		return Frame{}, false
	}
}

// Close signals the connection is done.
func (c *TestConn) Close() {
	c.closeOnce.Do(func() { close(c.Done) })
}

// RegisterTestConn registers a fake connection with the hub, bypassing the
// WebSocket upgrade. It re-validates nothing: tests that need scope
// enforcement exercise ServeWS or deliverApp directly.
func (h *Hub) RegisterTestConn(tc *TestConn) {
	c := &conn{
		id:           tc.ID,
		ws:           nil,
		sub:          tc.Sub,
		send:         tc.Send,
		done:         tc.Done,
		lastNotified: tc.LastNotified,
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns[c.id] = c
	if h.byApp[c.sub.ApplicationSlug] == nil {
		h.byApp[c.sub.ApplicationSlug] = make(map[string]*conn)
	}
	h.byApp[c.sub.ApplicationSlug][c.id] = c
}

// DeliverAppForTest synchronously runs one delivery pass for an application,
// bypassing the background relay loop so tests are deterministic.
func (h *Hub) DeliverAppForTest(ctx context.Context, applicationSlug string) {
	h.deliverApp(ctx, applicationSlug)
}

// SetLastNotifiedForTest updates a registered connection's last-notified
// sequence, so tests can simulate a subscriber that has already seen events.
func (h *Hub) SetLastNotifiedForTest(connID string, sequence int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.conns[connID]; ok {
		c.lastNotified = sequence
	}
}

package smoke

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/runner"
)

// Hub is an in-memory authorized-scope smoke double. Publish synchronously
// hands each event to connected clients so smoke delivery evidence is
// deterministic; it implements no product protocol or durability.
type Hub struct {
	publishMu    sync.Mutex
	mu           sync.Mutex
	clients      map[int]*Client
	nextSequence uint64
}

// Client is one synthetic WebSocket subscription.
type Client struct {
	hub    *Hub
	id     int
	events chan runner.WebSocketEvent
	done   chan struct{}
	once   sync.Once
}

// NewHub constructs an empty synthetic hub.
func NewHub() *Hub { return &Hub{clients: make(map[int]*Client)} }

// Open implements runner.WebSocketFactory.
func (h *Hub) Open(_ context.Context, request runner.WebSocketRequest) (runner.WebSocketConnection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, exists := h.clients[request.ClientID]; exists {
		return runner.WebSocketConnection{}, fmt.Errorf("smoke: duplicate WebSocket client %d", request.ClientID)
	}
	client := &Client{hub: h, id: request.ClientID, events: make(chan runner.WebSocketEvent), done: make(chan struct{})}
	h.clients[request.ClientID] = client
	return runner.WebSocketConnection{
		Client: client, Authorized: true,
		ScopeEvidence: "synthetic in-memory authorization only; no product scope check",
	}, nil
}

// Publish delivers the next synthetic event to every currently connected
// client and returns the sequence and successful recipient count.
func (h *Hub) Publish(ctx context.Context) (uint64, int, error) {
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	h.mu.Lock()
	h.nextSequence++
	sequence := h.nextSequence
	clients := make([]*Client, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.mu.Unlock()
	recipients := 0
	for _, client := range clients {
		event := runner.WebSocketEvent{Sequence: sequence, ReceivedAt: time.Now(), Bytes: 64, EventType: "synthetic.value_write"}
		select {
		case client.events <- event:
			recipients++
		case <-client.done:
			continue
		case <-ctx.Done():
			return sequence, recipients, ctx.Err()
		}
	}
	return sequence, recipients, nil
}

// ClientCount returns the current number of connected smoke clients.
func (h *Hub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// Receive implements runner.WebSocketClient.
func (c *Client) Receive(ctx context.Context) (runner.WebSocketEvent, error) {
	select {
	case event := <-c.events:
		return event, nil
	case <-c.done:
		return runner.WebSocketEvent{}, io.EOF
	case <-ctx.Done():
		return runner.WebSocketEvent{}, ctx.Err()
	}
}

// Close implements runner.WebSocketClient.
func (c *Client) Close() error {
	c.once.Do(func() {
		close(c.done)
		c.hub.mu.Lock()
		delete(c.hub.clients, c.id)
		c.hub.mu.Unlock()
	})
	return nil
}

// ValidateHubEmpty is used by command tests to detect leaked subscriptions.
func (h *Hub) ValidateHubEmpty() error {
	if h.ClientCount() != 0 {
		return errors.New("smoke: WebSocket clients remain connected")
	}
	return nil
}

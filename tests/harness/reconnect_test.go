package harness

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

type scriptedWebSocketConn struct {
	mu       sync.Mutex
	messages []testutil.WebSocketMessage
	readErr  error
	writes   []testutil.WebSocketMessage
	closed   bool
}

func (c *scriptedWebSocketConn) ReadMessage(context.Context) (testutil.WebSocketMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return testutil.WebSocketMessage{}, c.readErr
	}
	if len(c.messages) == 0 {
		return testutil.WebSocketMessage{}, io.EOF
	}
	message := c.messages[0]
	c.messages = c.messages[1:]
	message.Payload = append([]byte(nil), message.Payload...)
	return message, nil
}

func (c *scriptedWebSocketConn) WriteMessage(_ context.Context, message testutil.WebSocketMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("connection closed")
	}
	message.Payload = append([]byte(nil), message.Payload...)
	c.writes = append(c.writes, message)
	return nil
}

func (c *scriptedWebSocketConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func TestDeterministicWebSocketReconnect_RT_002_RT_003(t *testing.T) {
	clock := testutil.NewManualClock(time.Unix(1000, 0))
	first := &scriptedWebSocketConn{readErr: io.EOF}
	second := &scriptedWebSocketConn{messages: []testutil.WebSocketMessage{{Type: testutil.WebSocketText, Payload: []byte(`{"sequence":2}`)}}}
	var mu sync.Mutex
	dials := 0
	dial := func(context.Context) (testutil.WebSocketConn, error) {
		mu.Lock()
		defer mu.Unlock()
		dials++
		switch dials {
		case 1:
			return first, nil
		case 2:
			return nil, errors.New("temporary dial failure")
		default:
			return second, nil
		}
	}
	policy := testutil.BackoffPolicy{MaxAttempts: 2, InitialBackoff: time.Second, MaxBackoff: time.Second, BackoffMultiplier: 1}
	client := testutil.NewReconnectingWebSocketClient(dial, clock, policy)
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("close reconnecting client: %v", err)
		}
	}()
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	reconnectAttempts := make(chan int, 1)
	client.SetOnReconnect(func(_ context.Context, _ testutil.WebSocketConn, attempt int) error {
		reconnectAttempts <- attempt
		return nil
	})
	type readResult struct {
		message testutil.WebSocketMessage
		err     error
	}
	result := make(chan readResult, 1)
	go func() {
		message, err := client.ReadMessage(context.Background())
		result <- readResult{message: message, err: err}
	}()
	waitSleepers(t, clock, 1)
	clock.Advance(time.Second)
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("read after reconnect: %v", got.err)
		}
		if string(got.message.Payload) != `{"sequence":2}` {
			t.Fatalf("message after reconnect = %s", got.message.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect read did not finish")
	}
	select {
	case attempt := <-reconnectAttempts:
		if attempt != 1 {
			t.Fatalf("reconnect callback attempt = %d, want 1", attempt)
		}
	default:
		t.Fatal("reconnect callback was not called")
	}
	mu.Lock()
	gotDials := dials
	mu.Unlock()
	if gotDials != 3 {
		t.Fatalf("dial attempts = %d, want 3", gotDials)
	}
	first.mu.Lock()
	firstClosed := first.closed
	first.mu.Unlock()
	if !firstClosed {
		t.Fatal("old WebSocket connection was not closed")
	}
}

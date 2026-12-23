package testutil

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrConnectAfterInitial    = errors.New("initial WebSocket connect already completed; use Reconnect")
	ErrInitialConnectRequired = errors.New("initial WebSocket connect is required before reconnect")
	ErrReconnectRequired      = errors.New("WebSocket transport reconnection is required")

	errReconnectingWebSocketClientClosed = errors.New("reconnecting WebSocket client is closed")
)

type WebSocketDialFunc func(context.Context) (WebSocketConn, error)

// WebSocketReconnectCallback resumes or replays directly on connection. The
// connection is deliberately not published on the reconnecting client until
// the callback returns nil.
type WebSocketReconnectCallback func(context.Context, WebSocketConn, int) error

// DialWithReconnect uses the explicitly low-level BackoffPolicy fixture. It is
// not the ADR-0012 provider retry policy.
func DialWithReconnect(ctx context.Context, clock Clock, policy BackoffPolicy, dial WebSocketDialFunc) (WebSocketConn, error) {
	if dial == nil {
		return nil, fmt.Errorf("WebSocket dial function is nil")
	}
	if policy.Classify == nil {
		policy.Classify = func(err error) RetryClassification {
			if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return RetryClassification{}
			}
			return RetryClassification{Retry: true}
		}
	}
	var connection WebSocketConn
	err := DoWithLowLevelRetry(ctx, clock, policy, func(ctx context.Context) error {
		var err error
		connection, err = dial(ctx)
		if err == nil && connection == nil {
			err = fmt.Errorf("WebSocket dial returned a nil connection")
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connection, nil
}

// ReconnectingWebSocketClient distinguishes initial connection from transport
// reconnection. Once an initial connection has succeeded, every nil-connection
// path must use reconnectWithCallback so resume/replay cannot be bypassed.
type ReconnectingWebSocketClient struct {
	dial          WebSocketDialFunc
	clock         Clock
	policy        BackoffPolicy
	maxReconnects int
	onReconnect   WebSocketReconnectCallback

	// operationMu serializes the complete dial/resume/publish operation. mu only
	// protects state snapshots; it is never held while calling a transport or a
	// callback. Close can therefore cancel and close an in-flight operation.
	operationMu  sync.Mutex
	mu           sync.Mutex
	conn         WebSocketConn
	pending      *closeOnceWebSocketConn
	cancel       context.CancelFunc
	generation   uint64
	hasConnected bool
	closed       bool
}

// closeOnceWebSocketConn gives Close and an in-flight reconnect shared,
// idempotent ownership of a transport during their handoff.
type closeOnceWebSocketConn struct {
	conn WebSocketConn
	once sync.Once
	err  error
}

func (c *closeOnceWebSocketConn) Close() error {
	c.once.Do(func() {
		c.err = c.conn.Close()
	})
	return c.err
}

func NewReconnectingWebSocketClient(dial WebSocketDialFunc, clock Clock, policy BackoffPolicy) *ReconnectingWebSocketClient {
	if clock == nil {
		clock = RealClock{}
	}
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = 3 // low-level fixture default
	}
	return &ReconnectingWebSocketClient{dial: dial, clock: clock, policy: policy, maxReconnects: 3}
}

func (c *ReconnectingWebSocketClient) SetMaxReconnects(count int) {
	if count < 0 {
		count = 0
	}
	c.mu.Lock()
	c.maxReconnects = count
	c.mu.Unlock()
}

func (c *ReconnectingWebSocketClient) SetOnReconnect(callback WebSocketReconnectCallback) {
	c.mu.Lock()
	c.onReconnect = callback
	c.mu.Unlock()
}

// Connect performs only the initial connection. After any successful initial
// connection it fails rather than silently bypassing transport replay hooks.
func (c *ReconnectingWebSocketClient) Connect(ctx context.Context) error {
	return c.connect(ctx, false)
}

// connect also serves concurrent internal callers that observed no initial
// connection. Those callers wait for the in-flight initial connect and then
// use its published connection instead of incorrectly dialing a second one.
func (c *ReconnectingWebSocketClient) connect(ctx context.Context, allowExisting bool) (returnErr error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	operationCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errReconnectingWebSocketClientClosed
	}
	if c.hasConnected {
		c.mu.Unlock()
		if allowExisting {
			return nil
		}
		return ErrConnectAfterInitial
	}
	c.cancel = cancel
	c.mu.Unlock()

	var pending *closeOnceWebSocketConn
	defer func() {
		c.mu.Lock()
		c.cancel = nil
		c.mu.Unlock()
		if returnErr != nil && pending != nil {
			_ = pending.Close()
		}
	}()

	connection, err := DialWithReconnect(operationCtx, c.clock, c.policy, c.dial)
	if err != nil {
		return c.operationError(err)
	}
	pending = &closeOnceWebSocketConn{conn: connection}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errReconnectingWebSocketClientClosed
	}
	if c.hasConnected {
		c.mu.Unlock()
		_ = pending.Close()
		pending = nil
		if allowExisting {
			return nil
		}
		return ErrConnectAfterInitial
	}
	c.conn = connection
	c.hasConnected = true
	c.generation++
	c.mu.Unlock()
	pending = nil // Ownership passed to the published client.
	return nil
}

// Reconnect replaces a transport connection and invokes OnReconnect before the
// new connection can be read or written through the published client.
func (c *ReconnectingWebSocketClient) Reconnect(ctx context.Context) error {
	return c.reconnectWithCallback(ctx, 1, 0)
}

// reconnectWithCallback serializes close-old, dial, resume/replay, and publish.
// A nonzero expectedGeneration lets I/O callers coalesce with a reconnect that
// completed while they waited instead of replacing that newer connection.
func (c *ReconnectingWebSocketClient) reconnectWithCallback(ctx context.Context, attempt int, expectedGeneration uint64) (returnErr error) {
	c.operationMu.Lock()
	defer c.operationMu.Unlock()

	operationCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errReconnectingWebSocketClientClosed
	}
	if !c.hasConnected {
		c.mu.Unlock()
		return ErrInitialConnectRequired
	}
	if expectedGeneration != 0 && c.generation != expectedGeneration {
		c.mu.Unlock()
		return nil
	}
	old := c.conn
	c.conn = nil
	callback := c.onReconnect
	c.cancel = cancel
	var pending *closeOnceWebSocketConn
	if old != nil {
		pending = &closeOnceWebSocketConn{conn: old}
		c.pending = pending
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.cancel = nil
		if pending != nil && c.pending == pending {
			c.pending = nil
		}
		c.mu.Unlock()
		if returnErr != nil && pending != nil {
			_ = pending.Close()
		}
	}()

	if pending != nil {
		_ = pending.Close()
	}
	connection, err := DialWithReconnect(operationCtx, c.clock, c.policy, c.dial)
	if err != nil {
		return c.operationError(err)
	}

	next := &closeOnceWebSocketConn{conn: connection}
	pending = next
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errReconnectingWebSocketClientClosed
	}
	c.pending = next
	c.mu.Unlock()

	if callback != nil {
		if err := callback(operationCtx, connection, attempt); err != nil {
			return err
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errReconnectingWebSocketClientClosed
	}
	c.conn = connection
	c.pending = nil
	c.generation++
	c.mu.Unlock()
	pending = nil // Ownership passed to the published client.
	return nil
}

func (c *ReconnectingWebSocketClient) operationError(err error) error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errReconnectingWebSocketClientClosed
	}
	return err
}

// ReadMessage reconnects after transport errors. If a previous dial failed,
// the next call continues through reconnectWithCallback, never initial Connect.
func (c *ReconnectingWebSocketClient) ReadMessage(ctx context.Context) (WebSocketMessage, error) {
	for reconnects := 0; ; {
		c.mu.Lock()
		connection := c.conn
		generation := c.generation
		closed := c.closed
		hasConnected := c.hasConnected
		maxReconnects := c.maxReconnects
		c.mu.Unlock()
		if closed {
			return WebSocketMessage{}, errReconnectingWebSocketClientClosed
		}
		if connection == nil {
			if !hasConnected {
				if err := c.connect(ctx, true); err != nil {
					return WebSocketMessage{}, err
				}
				continue
			}
			if reconnects >= maxReconnects {
				return WebSocketMessage{}, ErrReconnectRequired
			}
			reconnects++
			if err := c.reconnectWithCallback(ctx, reconnects, generation); err != nil {
				return WebSocketMessage{}, err
			}
			continue
		}
		message, err := connection.ReadMessage(ctx)
		if err == nil {
			return message, nil
		}
		if ctx.Err() != nil {
			return WebSocketMessage{}, ctx.Err()
		}
		if reconnects >= maxReconnects {
			return WebSocketMessage{}, err
		}
		reconnects++
		if reconnectErr := c.reconnectWithCallback(ctx, reconnects, generation); reconnectErr != nil {
			return WebSocketMessage{}, errors.Join(err, reconnectErr)
		}
	}
}

func (c *ReconnectingWebSocketClient) WriteMessage(ctx context.Context, message WebSocketMessage) error {
	c.mu.Lock()
	connection := c.conn
	generation := c.generation
	closed := c.closed
	hasConnected := c.hasConnected
	c.mu.Unlock()
	if closed {
		return errReconnectingWebSocketClientClosed
	}
	if connection == nil {
		var err error
		if hasConnected {
			err = c.reconnectWithCallback(ctx, 1, generation)
		} else {
			err = c.connect(ctx, true)
		}
		if err != nil {
			return err
		}
		c.mu.Lock()
		connection = c.conn
		closed = c.closed
		c.mu.Unlock()
		if closed {
			return errReconnectingWebSocketClientClosed
		}
		if connection == nil {
			return ErrReconnectRequired
		}
	}
	return connection.WriteMessage(ctx, message)
}

func (c *ReconnectingWebSocketClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	connection := c.conn
	pending := c.pending
	cancel := c.cancel
	c.conn = nil
	c.pending = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var closeErrors []error
	if pending != nil {
		if err := pending.Close(); err != nil {
			closeErrors = append(closeErrors, err)
		}
	}
	if connection != nil {
		if err := connection.Close(); err != nil {
			closeErrors = append(closeErrors, err)
		}
	}
	return errors.Join(closeErrors...)
}

// WebSocketBackoff is a low-level reconnect fixture, not a provider policy.
func WebSocketBackoff(initial, maximum time.Duration, attempts int) BackoffPolicy {
	return BackoffPolicy{MaxAttempts: attempts, InitialBackoff: initial, MaxBackoff: maximum, BackoffMultiplier: 2}
}

package testutil

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// WebSocketMessageType uses the RFC 6455 opcode values.
type WebSocketMessageType byte

const (
	WebSocketContinuation WebSocketMessageType = 0x0
	WebSocketText         WebSocketMessageType = 0x1
	WebSocketBinary       WebSocketMessageType = 0x2
	WebSocketClose        WebSocketMessageType = 0x8
	WebSocketPing         WebSocketMessageType = 0x9
	WebSocketPong         WebSocketMessageType = 0xa
)

// WebSocketMessage is an owned message payload. Text and binary messages are
// returned after all continuation frames have been assembled.
type WebSocketMessage struct {
	Type    WebSocketMessageType
	Payload []byte
}

// WebSocketConn is the small interface used by reconnect tests. It is
// implemented by WebSocketClient and can be scripted without a network.
type WebSocketConn interface {
	ReadMessage(context.Context) (WebSocketMessage, error)
	WriteMessage(context.Context, WebSocketMessage) error
	Close() error
}

// WebSocketClient is a minimal RFC 6455 client for tests. It intentionally
// implements only the client features needed by the harness: masked writes,
// fragmented reads, ping/pong, close, and optional TLS. It is not a production
// WebSocket implementation.
type WebSocketClient struct {
	conn   net.Conn
	reader *bufio.Reader

	readMu          sync.Mutex
	writeMu         sync.Mutex
	closeOnce       sync.Once
	closeErr        error
	closed          atomic.Bool
	maxMessageBytes int
}

const (
	defaultWebSocketMessageLimit = 1 << 20
	webSocketCloseWriteTimeout   = 100 * time.Millisecond
)

// DialWebSocket performs a ws:// or wss:// handshake and returns a connected
// test client. Header may carry authentication and subprotocol headers.
func DialWebSocket(ctx context.Context, rawURL string, header http.Header) (*WebSocketClient, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse WebSocket URL: %w", err)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return nil, fmt.Errorf("unsupported WebSocket scheme %q", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, fmt.Errorf("WebSocket URL has no host")
	}
	host := parsed.Host
	if parsed.Port() == "" {
		if parsed.Scheme == "wss" {
			host = net.JoinHostPort(parsed.Hostname(), "443")
		} else {
			host = net.JoinHostPort(parsed.Hostname(), "80")
		}
	}
	dialer := &net.Dialer{}
	connection, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("dial WebSocket: %w", webSocketContextError(ctx, err))
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = connection.Close()
		}
	}()

	// DialContext only covers establishing TCP. Keep both handshake directions
	// bounded by the same context, including cancellation without a deadline.
	clearHandshakeDeadlines, err := armNetConnContext(ctx, connection, true, true)
	if err != nil {
		return nil, fmt.Errorf("WebSocket handshake deadline: %w", err)
	}
	defer clearHandshakeDeadlines()

	if parsed.Scheme == "wss" {
		tlsConnection := tls.Client(connection, &tls.Config{ServerName: parsed.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConnection.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("WebSocket TLS handshake: %w", webSocketContextError(ctx, err))
		}
		connection = tlsConnection
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, fmt.Errorf("create WebSocket key: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	requestURI := parsed.RequestURI()
	if requestURI == "" {
		requestURI = "/"
	}
	if _, err := fmt.Fprintf(connection, "GET %s HTTP/1.1\r\nHost: %s\r\n", requestURI, parsed.Host); err != nil {
		return nil, fmt.Errorf("write WebSocket handshake: %w", webSocketContextError(ctx, err))
	}
	if _, err := fmt.Fprint(connection, "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: "+key+"\r\n"); err != nil {
		return nil, fmt.Errorf("write WebSocket handshake: %w", webSocketContextError(ctx, err))
	}
	for name, values := range header {
		for _, value := range values {
			if _, err := fmt.Fprintf(connection, "%s: %s\r\n", name, value); err != nil {
				return nil, fmt.Errorf("write WebSocket handshake: %w", webSocketContextError(ctx, err))
			}
		}
	}
	if _, err := fmt.Fprint(connection, "\r\n"); err != nil {
		return nil, fmt.Errorf("write WebSocket handshake: %w", webSocketContextError(ctx, err))
	}

	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("read WebSocket handshake: %w", webSocketContextError(ctx, err))
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		_ = response.Body.Close()
		return nil, fmt.Errorf("WebSocket handshake returned %s", response.Status)
	}
	if !headerHasToken(response.Header, "Upgrade", "websocket") || !headerHasToken(response.Header, "Connection", "upgrade") {
		return nil, fmt.Errorf("invalid WebSocket upgrade headers")
	}
	digest := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	expectedAccept := base64.StdEncoding.EncodeToString(digest[:])
	if response.Header.Get("Sec-WebSocket-Accept") != expectedAccept {
		return nil, fmt.Errorf("invalid Sec-WebSocket-Accept")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	closeOnError = false
	return &WebSocketClient{conn: connection, reader: reader, maxMessageBytes: defaultWebSocketMessageLimit}, nil
}

// NewWebSocketTestClient is an alias for DialWebSocket.
func NewWebSocketTestClient(ctx context.Context, rawURL string, header http.Header) (*WebSocketClient, error) {
	return DialWebSocket(ctx, rawURL, header)
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// armNetConnContext applies ctx's deadline and watches plain cancellation for
// the lifetime of one handshake/read/write. Cleanup waits for the watcher before
// clearing deadlines so an old operation cannot poison a subsequent operation.
func armNetConnContext(ctx context.Context, connection net.Conn, read, write bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Time{}
	if contextDeadline, ok := ctx.Deadline(); ok {
		deadline = contextDeadline
	}
	done := ctx.Done()
	if done == nil && deadline.IsZero() {
		return func() {}, nil
	}

	clearDeadlines := func() {
		if read {
			_ = connection.SetReadDeadline(time.Time{})
		}
		if write {
			_ = connection.SetWriteDeadline(time.Time{})
		}
	}
	if read {
		if err := connection.SetReadDeadline(deadline); err != nil {
			clearDeadlines()
			return nil, err
		}
	}
	if write {
		if err := connection.SetWriteDeadline(deadline); err != nil {
			clearDeadlines()
			return nil, err
		}
	}
	if done == nil {
		return clearDeadlines, nil
	}

	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-done:
			now := time.Now()
			if read {
				_ = connection.SetReadDeadline(now)
			}
			if write {
				_ = connection.SetWriteDeadline(now)
			}
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-watched
		clearDeadlines()
	}, nil
}

func webSocketContextError(ctx context.Context, err error) error {
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	return err
}

func (c *WebSocketClient) webSocketIOError(ctx context.Context, err error) error {
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if c.closed.Load() {
		return net.ErrClosed
	}
	return err
}

func (c *WebSocketClient) SetMaxMessageBytes(limit int) {
	c.readMu.Lock()
	c.maxMessageBytes = limit
	c.readMu.Unlock()
}

func (c *WebSocketClient) ReadMessage(ctx context.Context) (WebSocketMessage, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if err := ctx.Err(); err != nil {
		return WebSocketMessage{}, err
	}
	if c.closed.Load() {
		return WebSocketMessage{}, net.ErrClosed
	}
	clearReadDeadline, err := armNetConnContext(ctx, c.conn, true, false)
	if err != nil {
		return WebSocketMessage{}, c.webSocketIOError(ctx, err)
	}
	defer clearReadDeadline()
	if err := ctx.Err(); err != nil {
		return WebSocketMessage{}, err
	}
	if c.closed.Load() {
		return WebSocketMessage{}, net.ErrClosed
	}

	var assembled []byte
	var messageType WebSocketMessageType
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return WebSocketMessage{}, c.webSocketIOError(ctx, err)
		}
		if opcode >= WebSocketClose {
			if !fin || len(payload) > 125 {
				return WebSocketMessage{}, fmt.Errorf("invalid WebSocket control frame")
			}
			switch opcode {
			case WebSocketPing:
				if err := c.WriteMessage(ctx, WebSocketMessage{Type: WebSocketPong, Payload: payload}); err != nil {
					return WebSocketMessage{}, err
				}
				continue
			case WebSocketPong:
				continue
			case WebSocketClose:
				c.writeCloseFrame()
				return WebSocketMessage{}, io.EOF
			default:
				return WebSocketMessage{}, fmt.Errorf("unsupported WebSocket opcode %#x", opcode)
			}
		}
		switch opcode {
		case WebSocketText, WebSocketBinary:
			if messageType != WebSocketContinuation {
				return WebSocketMessage{}, fmt.Errorf("new WebSocket message during fragmented message")
			}
			messageType = opcode
		case WebSocketContinuation:
			if messageType == WebSocketContinuation {
				return WebSocketMessage{}, fmt.Errorf("unexpected WebSocket continuation frame")
			}
		default:
			return WebSocketMessage{}, fmt.Errorf("unsupported WebSocket opcode %#x", opcode)
		}
		assembled = append(assembled, payload...)
		if c.maxMessageBytes > 0 && len(assembled) > c.maxMessageBytes {
			return WebSocketMessage{}, fmt.Errorf("WebSocket message exceeds %d bytes", c.maxMessageBytes)
		}
		if fin {
			return WebSocketMessage{Type: messageType, Payload: assembled}, nil
		}
	}
}

func (c *WebSocketClient) readFrame() (bool, WebSocketMessageType, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(c.reader, header[:]); err != nil {
		return false, 0, nil, err
	}
	fin := header[0]&0x80 != 0
	if header[0]&0x70 != 0 {
		return false, 0, nil, fmt.Errorf("WebSocket RSV bits are not supported")
	}
	opcode := WebSocketMessageType(header[0] & 0x0f)
	masked := header[1]&0x80 != 0
	if masked {
		return false, 0, nil, fmt.Errorf("server WebSocket frames must not be masked")
	}
	length := uint64(header[1] & 0x7f)
	switch length {
	case 126:
		var extended [2]byte
		if _, err := io.ReadFull(c.reader, extended[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(extended[:]))
	case 127:
		var extended [8]byte
		if _, err := io.ReadFull(c.reader, extended[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(extended[:])
		if length>>63 != 0 {
			return false, 0, nil, fmt.Errorf("invalid WebSocket frame length")
		}
	}
	if c.maxMessageBytes > 0 && length > uint64(c.maxMessageBytes) {
		return false, 0, nil, fmt.Errorf("WebSocket frame exceeds %d bytes", c.maxMessageBytes)
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		return false, 0, nil, err
	}
	return fin, opcode, payload, nil
}

func (c *WebSocketClient) WriteMessage(ctx context.Context, message WebSocketMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() {
		return net.ErrClosed
	}
	clearWriteDeadline, err := armNetConnContext(ctx, c.conn, false, true)
	if err != nil {
		return c.webSocketIOError(ctx, err)
	}
	defer clearWriteDeadline()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() {
		return net.ErrClosed
	}
	if err := c.writeFrame(message); err != nil {
		return c.webSocketIOError(ctx, err)
	}
	return nil
}

// writeFrame writes one complete client frame. The caller supplies any required
// locking and deadline; close-frame writing uses this separately from the public
// context-aware method so Close never waits behind an earlier writer.
func (c *WebSocketClient) writeFrame(message WebSocketMessage) error {
	if message.Type >= WebSocketClose && len(message.Payload) > 125 {
		return fmt.Errorf("WebSocket control payload exceeds 125 bytes")
	}
	var header [14]byte
	header[0] = 0x80 | byte(message.Type)
	length := len(message.Payload)
	headerLength := 2
	switch {
	case length <= 125:
		header[1] = 0x80 | byte(length)
	case length <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(length))
		headerLength = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(length))
		headerLength = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[headerLength:], mask[:])
	headerLength += 4
	payload := append([]byte(nil), message.Payload...)
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	if err := writeAll(c.conn, header[:headerLength]); err != nil {
		return err
	}
	return writeAll(c.conn, payload)
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

// writeCloseFrame is bounded and never waits for an existing writer. If a
// writer owns writeMu, closing the transport is more useful than queueing a
// close frame behind it.
func (c *WebSocketClient) writeCloseFrame() {
	if !c.writeMu.TryLock() {
		return
	}
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(webSocketCloseWriteTimeout))
	_ = c.writeFrame(WebSocketMessage{Type: WebSocketClose})
	_ = c.conn.SetWriteDeadline(time.Time{})
}

func (c *WebSocketClient) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.writeCloseFrame()
		// Deadlines release blocked I/O even on transports whose Close needs
		// assistance; Close remains the final resource-release guarantee.
		_ = c.conn.SetDeadline(time.Now())
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}

// IsWebSocketClose reports a normal or abnormal transport closure in a form
// useful to reconnect tests.
func IsWebSocketClose(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

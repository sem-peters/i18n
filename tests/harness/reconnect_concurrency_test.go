package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

type concurrentReconnectLog struct {
	mu     sync.Mutex
	events []string
}

func (l *concurrentReconnectLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *concurrentReconnectLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

type concurrentReconnectConn struct {
	mu         sync.Mutex
	name       string
	log        *concurrentReconnectLog
	readErr    error
	messages   []testutil.WebSocketMessage
	reads      int
	writes     []string
	closeCalls int
	closed     bool
	calls      chan string
}

func (c *concurrentReconnectConn) ReadMessage(context.Context) (testutil.WebSocketMessage, error) {
	c.mu.Lock()
	c.reads++
	readErr := c.readErr
	closed := c.closed
	var message testutil.WebSocketMessage
	hasMessage := len(c.messages) > 0
	if hasMessage {
		message = c.messages[0]
		c.messages = c.messages[1:]
		message.Payload = append([]byte(nil), message.Payload...)
	}
	c.mu.Unlock()

	c.log.add("read:" + c.name)
	if c.calls != nil {
		c.calls <- "read:" + c.name
	}
	if closed {
		return testutil.WebSocketMessage{}, net.ErrClosed
	}
	if readErr != nil {
		return testutil.WebSocketMessage{}, readErr
	}
	if hasMessage {
		return message, nil
	}
	return testutil.WebSocketMessage{}, io.EOF
}

func (c *concurrentReconnectConn) WriteMessage(_ context.Context, message testutil.WebSocketMessage) error {
	payload := string(message.Payload)
	c.mu.Lock()
	c.writes = append(c.writes, payload)
	closed := c.closed
	c.mu.Unlock()

	c.log.add("write:" + c.name + ":" + payload)
	if c.calls != nil {
		c.calls <- "write:" + c.name + ":" + payload
	}
	if closed {
		return net.ErrClosed
	}
	return nil
}

func (c *concurrentReconnectConn) Close() error {
	c.mu.Lock()
	c.closeCalls++
	c.closed = true
	c.mu.Unlock()
	c.log.add("close:" + c.name)
	return nil
}

func (c *concurrentReconnectConn) counts() (reads, writes, closes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads, len(c.writes), c.closeCalls
}

func newConcurrentReconnectClient(dial testutil.WebSocketDialFunc) *testutil.ReconnectingWebSocketClient {
	return testutil.NewReconnectingWebSocketClient(
		dial,
		testutil.NewManualClock(time.Unix(1000, 0)),
		testutil.BackoffPolicy{MaxAttempts: 1, DisableBackoff: true},
	)
}

func waitReconnectSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func waitReconnectCall(t *testing.T, calls <-chan string, description string) string {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		return ""
	}
}

func assertReconnectEventOrder(t *testing.T, events []string, want ...string) {
	t.Helper()
	position := 0
	for _, expected := range want {
		for position < len(events) && events[position] != expected {
			position++
		}
		if position == len(events) {
			t.Fatalf("event order = %v, missing subsequence element %q in %v", events, expected, want)
		}
		position++
	}
}

func TestReconnectResumeBlocksPublishedIO_RT_002_RT_003(t *testing.T) {
	log := &concurrentReconnectLog{}
	initial := &concurrentReconnectConn{name: "initial", log: log}
	replacement := &concurrentReconnectConn{
		name:     "replacement",
		log:      log,
		messages: []testutil.WebSocketMessage{{Type: testutil.WebSocketText, Payload: []byte("after-resume")}},
		calls:    make(chan string, 8),
	}
	var dials atomic.Int32
	client := newConcurrentReconnectClient(func(context.Context) (testutil.WebSocketConn, error) {
		if dials.Add(1) == 1 {
			return initial, nil
		}
		return replacement, nil
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}

	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCallback) }) }
	defer release()
	client.SetOnReconnect(func(ctx context.Context, connection testutil.WebSocketConn, _ int) error {
		if connection != replacement {
			return fmt.Errorf("callback connection = %p, want replacement %p", connection, replacement)
		}
		if err := connection.WriteMessage(ctx, testutil.WebSocketMessage{Type: testutil.WebSocketText, Payload: []byte("resume")}); err != nil {
			return err
		}
		close(callbackStarted)
		<-releaseCallback
		return nil
	})

	reconnectResult := make(chan error, 1)
	go func() { reconnectResult <- client.Reconnect(context.Background()) }()
	waitReconnectSignal(t, callbackStarted, "blocked reconnect callback")
	if call := waitReconnectCall(t, replacement.calls, "connection-scoped resume write"); call != "write:replacement:resume" {
		t.Fatalf("resume call = %q", call)
	}

	type readResult struct {
		message testutil.WebSocketMessage
		err     error
	}
	readDone := make(chan readResult, 1)
	writeDone := make(chan error, 1)
	readStarted := make(chan struct{})
	writeStarted := make(chan struct{})
	go func() {
		close(readStarted)
		message, err := client.ReadMessage(context.Background())
		readDone <- readResult{message: message, err: err}
	}()
	go func() {
		close(writeStarted)
		writeDone <- client.WriteMessage(context.Background(), testutil.WebSocketMessage{Type: testutil.WebSocketText, Payload: []byte("early")})
	}()
	waitReconnectSignal(t, readStarted, "concurrent reader start")
	waitReconnectSignal(t, writeStarted, "concurrent writer start")

	select {
	case call := <-replacement.calls:
		t.Fatalf("published I/O reached unpublished transport during resume: %q", call)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case result := <-readDone:
		t.Fatalf("read completed during blocked resume: %+v", result)
	default:
	}
	select {
	case err := <-writeDone:
		t.Fatalf("write completed during blocked resume: %v", err)
	default:
	}

	release()
	select {
	case err := <-reconnectResult:
		if err != nil {
			t.Fatalf("reconnect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not finish after callback release")
	}
	select {
	case result := <-readDone:
		if result.err != nil || string(result.message.Payload) != "after-resume" {
			t.Fatalf("read after resume = %+v, %v", result.message, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not finish after resume")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write after resume: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("write did not finish after resume")
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want initial plus one shared reconnect", got)
	}
	assertReconnectEventOrder(t, log.snapshot(),
		"write:replacement:resume",
		"read:replacement",
	)
	assertReconnectEventOrder(t, log.snapshot(),
		"write:replacement:resume",
		"write:replacement:early",
	)
}

func TestConcurrentReconnectsAreSerializedAndCloseSupersededConnections_RT_002_RT_003(t *testing.T) {
	log := &concurrentReconnectLog{}
	initial := &concurrentReconnectConn{name: "initial", log: log}
	second := &concurrentReconnectConn{name: "second", log: log}
	third := &concurrentReconnectConn{name: "third", log: log}
	connections := []testutil.WebSocketConn{initial, second, third}
	var dials atomic.Int32
	client := newConcurrentReconnectClient(func(context.Context) (testutil.WebSocketConn, error) {
		index := int(dials.Add(1)) - 1
		if index >= len(connections) {
			return nil, fmt.Errorf("unexpected extra dial %d", index+1)
		}
		return connections[index], nil
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}

	callbackStarted := make(chan string, 2)
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	defer release()
	client.SetOnReconnect(func(_ context.Context, connection testutil.WebSocketConn, _ int) error {
		name := connection.(*concurrentReconnectConn).name
		log.add("callback-start:" + name)
		callbackStarted <- name
		if name == "second" {
			<-releaseFirst
		}
		log.add("callback-end:" + name)
		return nil
	})

	firstResult := make(chan error, 1)
	go func() { firstResult <- client.Reconnect(context.Background()) }()
	if name := waitReconnectCall(t, callbackStarted, "first callback"); name != "second" {
		t.Fatalf("first callback connection = %q", name)
	}
	secondStarted := make(chan struct{})
	secondResult := make(chan error, 1)
	go func() {
		close(secondStarted)
		secondResult <- client.Reconnect(context.Background())
	}()
	waitReconnectSignal(t, secondStarted, "second reconnect start")
	select {
	case name := <-callbackStarted:
		t.Fatalf("callback %q overlapped the blocked first reconnect", name)
	case <-time.After(100 * time.Millisecond):
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials during blocked first reconnect = %d, want 2", got)
	}

	release()
	for name, result := range map[string]<-chan error{"first": firstResult, "second": secondResult} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("%s reconnect: %v", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s reconnect did not finish", name)
		}
	}
	if name := waitReconnectCall(t, callbackStarted, "second serialized callback"); name != "third" {
		t.Fatalf("second callback connection = %q", name)
	}
	if err := client.WriteMessage(context.Background(), testutil.WebSocketMessage{Type: testutil.WebSocketText, Payload: []byte("final")}); err != nil {
		t.Fatalf("write on final connection: %v", err)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("dial count = %d, want 3", got)
	}
	if _, _, closes := initial.counts(); closes != 1 {
		t.Fatalf("initial close count = %d, want 1", closes)
	}
	if _, _, closes := second.counts(); closes != 1 {
		t.Fatalf("superseded second close count = %d, want 1", closes)
	}
	if _, _, closes := third.counts(); closes != 0 {
		t.Fatalf("published third close count = %d, want 0", closes)
	}
	assertReconnectEventOrder(t, log.snapshot(),
		"callback-start:second",
		"callback-end:second",
		"close:second",
		"callback-start:third",
		"callback-end:third",
		"write:third:final",
	)
	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	if _, _, closes := third.counts(); closes != 1 {
		t.Fatalf("final third close count = %d, want 1", closes)
	}
}

func TestReconnectCallbackFailureClosesUnpublishedConnection_RT_002_RT_003(t *testing.T) {
	log := &concurrentReconnectLog{}
	initial := &concurrentReconnectConn{name: "initial", log: log}
	replacement := &concurrentReconnectConn{name: "replacement", log: log}
	var dials atomic.Int32
	client := newConcurrentReconnectClient(func(context.Context) (testutil.WebSocketConn, error) {
		if dials.Add(1) == 1 {
			return initial, nil
		}
		return replacement, nil
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	resumeErr := errors.New("resume failed")
	client.SetOnReconnect(func(context.Context, testutil.WebSocketConn, int) error { return resumeErr })
	if err := client.Reconnect(context.Background()); !errors.Is(err, resumeErr) {
		t.Fatalf("reconnect error = %v, want resume error", err)
	}
	if _, _, closes := replacement.counts(); closes != 1 {
		t.Fatalf("failed replacement close count = %d, want 1", closes)
	}
	client.SetMaxReconnects(0)
	if _, err := client.ReadMessage(context.Background()); !errors.Is(err, testutil.ErrReconnectRequired) {
		t.Fatalf("read after failed resume = %v, want ErrReconnectRequired", err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want no implicit extra reconnect", got)
	}
}

func TestCloseDuringBlockedReconnectClosesPendingConnection_RT_002_RT_003(t *testing.T) {
	log := &concurrentReconnectLog{}
	initial := &concurrentReconnectConn{name: "initial", log: log}
	replacement := &concurrentReconnectConn{name: "replacement", log: log}
	var dials atomic.Int32
	client := newConcurrentReconnectClient(func(context.Context) (testutil.WebSocketConn, error) {
		if dials.Add(1) == 1 {
			return initial, nil
		}
		return replacement, nil
	})
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}

	callbackStarted := make(chan struct{})
	releaseCallback := make(chan struct{})
	callbackContextError := make(chan error, 1)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCallback) }) }
	defer release()
	client.SetOnReconnect(func(ctx context.Context, _ testutil.WebSocketConn, _ int) error {
		close(callbackStarted)
		<-releaseCallback
		callbackContextError <- ctx.Err()
		return nil
	})
	reconnectResult := make(chan error, 1)
	go func() { reconnectResult <- client.Reconnect(context.Background()) }()
	waitReconnectSignal(t, callbackStarted, "blocked callback before Close")

	closeResult := make(chan error, 1)
	go func() { closeResult <- client.Close() }()
	select {
	case err := <-closeResult:
		if err != nil {
			t.Fatalf("close during reconnect: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close waited for the blocked reconnect callback")
	}
	if _, _, closes := initial.counts(); closes != 1 {
		t.Fatalf("initial close count = %d, want 1", closes)
	}
	if _, _, closes := replacement.counts(); closes != 1 {
		t.Fatalf("pending replacement close count = %d, want 1", closes)
	}
	select {
	case err := <-reconnectResult:
		t.Fatalf("reconnect returned before callback release: %v", err)
	default:
	}
	if err := client.WriteMessage(context.Background(), testutil.WebSocketMessage{Type: testutil.WebSocketText}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("write after Close = %v, want closed error", err)
	}
	if _, err := client.ReadMessage(context.Background()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("read after Close = %v, want closed error", err)
	}

	release()
	select {
	case err := <-reconnectResult:
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("reconnect after Close = %v, want closed error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not finish after callback release")
	}
	select {
	case err := <-callbackContextError:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("callback context error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not report its context")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, _, closes := replacement.counts(); closes != 1 {
		t.Fatalf("replacement close count after reconnect exit = %d, want exactly 1", closes)
	}
}

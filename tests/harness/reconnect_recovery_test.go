package harness

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

type reconnectEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *reconnectEventLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *reconnectEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

type reconnectProbeConn struct {
	log      *reconnectEventLog
	name     string
	readErr  error
	messages []testutil.WebSocketMessage
}

func (c *reconnectProbeConn) ReadMessage(context.Context) (testutil.WebSocketMessage, error) {
	c.log.add("read:" + c.name)
	if c.readErr != nil {
		return testutil.WebSocketMessage{}, c.readErr
	}
	if len(c.messages) == 0 {
		return testutil.WebSocketMessage{}, io.EOF
	}
	message := c.messages[0]
	c.messages = c.messages[1:]
	return message, nil
}

func (c *reconnectProbeConn) WriteMessage(_ context.Context, message testutil.WebSocketMessage) error {
	c.log.add("write:" + c.name + ":" + string(message.Payload))
	return nil
}

func (c *reconnectProbeConn) Close() error {
	c.log.add("close:" + c.name)
	return nil
}

func TestReconnectDialFailureThenSuccessAlwaysResumes_RT_002_RT_003(t *testing.T) {
	log := &reconnectEventLog{}
	first := &reconnectProbeConn{log: log, name: "first", readErr: io.EOF}
	second := &reconnectProbeConn{log: log, name: "second", messages: []testutil.WebSocketMessage{{Type: testutil.WebSocketText, Payload: []byte("seq-2")}}}
	dials := 0
	dial := func(context.Context) (testutil.WebSocketConn, error) {
		dials++
		log.add("dial:" + strconv.Itoa(dials))
		switch dials {
		case 1:
			return first, nil
		case 2:
			return nil, errors.New("dial unavailable")
		default:
			return second, nil
		}
	}
	policy := testutil.BackoffPolicy{MaxAttempts: 1, DisableBackoff: true}
	client := testutil.NewReconnectingWebSocketClient(dial, testutil.NewManualClock(time.Unix(1000, 0)), policy)
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	}()
	callbacks := 0
	client.SetOnReconnect(func(ctx context.Context, connection testutil.WebSocketConn, attempt int) error {
		callbacks++
		log.add("callback:" + strconv.Itoa(attempt))
		return connection.WriteMessage(ctx, testutil.WebSocketMessage{Type: testutil.WebSocketText, Payload: []byte("resume")})
	})
	if err := client.Connect(context.Background()); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	if _, err := client.ReadMessage(context.Background()); err == nil {
		t.Fatal("first transport read unexpectedly succeeded")
	}
	if callbacks != 0 || dials != 2 {
		t.Fatalf("failed reconnect invoked callback or extra dial: callbacks=%d dials=%d", callbacks, dials)
	}

	message, err := client.ReadMessage(context.Background())
	if err != nil || string(message.Payload) != "seq-2" {
		t.Fatalf("read after dial recovery = %+v, %v", message, err)
	}
	if callbacks != 1 || dials != 3 {
		t.Fatalf("recovery callbacks/dials = %d/%d", callbacks, dials)
	}
	want := []string{"dial:1", "read:first", "close:first", "dial:2", "dial:3", "callback:1", "write:second:resume", "read:second"}
	got := log.snapshot()
	if len(got) != len(want) {
		t.Fatalf("event order = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event order = %v, want %v", got, want)
		}
	}
	if err := client.Connect(context.Background()); !errors.Is(err, testutil.ErrConnectAfterInitial) {
		t.Fatalf("second initial Connect = %v, want ErrConnectAfterInitial", err)
	}
	if dials != 3 || callbacks != 1 {
		t.Fatalf("initial Connect bypassed reconnect state: dials=%d callbacks=%d", dials, callbacks)
	}
}

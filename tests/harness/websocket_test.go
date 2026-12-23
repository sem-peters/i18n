package harness

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestWebSocketClientHandshakeAndFragmentedFrames_RT_002(t *testing.T) {
	received := make(chan string, 1)
	serverErrors := make(chan error, 1)
	done := make(chan struct{})
	var doneOnce sync.Once
	finish := func() { doneOnce.Do(func() { close(done) }) }
	defer finish()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// Hijacking is kept in a helper so the frame fixtures below remain
		// independent of the client implementation.
		serveTestWebSocket(writer, request, received, serverErrors, done)
	}))
	defer server.Close()

	client, err := testutil.DialWebSocket(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial test WebSocket: %v", err)
	}
	if err := client.WriteMessage(context.Background(), testutil.WebSocketMessage{Type: testutil.WebSocketText, Payload: []byte("client")}); err != nil {
		t.Fatalf("write client frame: %v", err)
	}
	message, err := client.ReadMessage(context.Background())
	if err != nil {
		t.Fatalf("read fragmented frame: %v", err)
	}
	if message.Type != testutil.WebSocketText || string(message.Payload) != "hello" {
		t.Fatalf("fragmented message = %+v", message)
	}
	select {
	case got := <-received:
		if got != "client" {
			t.Fatalf("server received %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive client frame")
	}
	_ = client.Close()
	finish()
	select {
	case err := <-serverErrors:
		t.Fatalf("test WebSocket server: %v", err)
	default:
	}
}

func serveTestWebSocket(writer http.ResponseWriter, request *http.Request, received chan<- string, errorsOut chan<- error, done <-chan struct{}) {
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		errorsOut <- fmt.Errorf("response writer cannot hijack")
		return
	}
	connection, readWriter, err := hijacker.Hijack()
	if err != nil {
		errorsOut <- err
		return
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	digest := sha1.Sum([]byte(request.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(digest[:])
	if _, err := fmt.Fprintf(readWriter, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept); err != nil {
		errorsOut <- err
		return
	}
	if err := readWriter.Flush(); err != nil {
		errorsOut <- err
		return
	}
	payload, err := readTestClientFrame(readWriter.Reader)
	if err != nil {
		errorsOut <- err
		return
	}
	received <- string(payload)
	// A fragmented text message with an interleaved ping exercises control
	// frame handling and continuation assembly in the client.
	for _, frame := range []testServerFrame{
		{fin: false, opcode: byte(testutil.WebSocketText), payload: []byte("hel")},
		{fin: true, opcode: byte(testutil.WebSocketPing), payload: []byte("p")},
		{fin: true, opcode: byte(testutil.WebSocketContinuation), payload: []byte("lo")},
	} {
		if err := writeTestServerFrame(readWriter.Writer, frame); err != nil {
			errorsOut <- err
			return
		}
	}
	if err := readWriter.Flush(); err != nil {
		errorsOut <- err
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		errorsOut <- fmt.Errorf("timed out waiting for test client close")
	}
}

type testServerFrame struct {
	fin     bool
	opcode  byte
	payload []byte
}

func readTestClientFrame(reader *bufio.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := uint64(header[1] & 0x7f)
	switch length {
	case 126:
		var extended [2]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(extended[:]))
	case 127:
		var extended [8]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return nil, err
		}
		length = binary.BigEndian.Uint64(extended[:])
	}
	var mask [4]byte
	if header[1]&0x80 != 0 {
		if _, err := io.ReadFull(reader, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	if header[1]&0x80 != 0 {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, nil
}

func writeTestServerFrame(writer io.Writer, frame testServerFrame) error {
	first := frame.opcode
	if frame.fin {
		first |= 0x80
	}
	header := []byte{first}
	switch {
	case len(frame.payload) <= 125:
		header = append(header, byte(len(frame.payload)))
	case len(frame.payload) <= 65535:
		header = append(header, 126, 0, 0)
		binary.BigEndian.PutUint16(header[len(header)-2:], uint16(len(frame.payload)))
	default:
		header = append(header, 127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(header[len(header)-8:], uint64(len(frame.payload)))
	}
	if _, err := writer.Write(header); err != nil {
		return err
	}
	_, err := writer.Write(frame.payload)
	return err
}

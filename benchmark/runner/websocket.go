package runner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

func (r *sustainedRunner) startWebSockets(parent context.Context) func() {
	r.mu.Lock()
	r.ws.ConfiguredClients = r.cfg.WebSocketClients
	r.mu.Unlock()
	if r.cfg.WebSocketClients == 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	type openClient struct {
		id     int
		client WebSocketClient
	}
	var clients []openClient
	var wg sync.WaitGroup
	if r.websockets == nil {
		r.mu.Lock()
		r.ws.ConnectionErrors = int64(r.cfg.WebSocketClients)
		r.mu.Unlock()
		cancel()
		return func() {}
	}

	for clientID := 0; clientID < r.cfg.WebSocketClients; clientID++ {
		connection, err := r.websockets.Open(ctx, WebSocketRequest{ClientID: clientID, Authorized: true})
		if err != nil {
			r.recordWSError(clientID, fmt.Errorf("open WebSocket: %w", err), true)
			continue
		}
		if connection.Client == nil {
			r.recordWSError(clientID, fmt.Errorf("open WebSocket: factory returned a nil client"), true)
			continue
		}
		authorized := connection.Authorized && strings.TrimSpace(connection.ScopeEvidence) != ""
		r.mu.Lock()
		r.wsConnected[clientID] = true
		r.ws.ConnectedClients++
		if authorized {
			r.wsAuthorized[clientID] = true
			r.ws.AuthorizedClients++
		}
		r.mu.Unlock()
		if !authorized {
			if err := connection.Client.Close(); err != nil {
				r.setEvidenceError(fmt.Errorf("close unauthorized WebSocket client %d: %w", clientID, err))
			}
			r.markWSDisconnected(clientID)
			r.recordWSError(clientID, fmt.Errorf("open WebSocket: authorization or scope evidence is missing"), true)
			continue
		}
		clients = append(clients, openClient{id: clientID, client: connection.Client})
		wg.Add(1)
		go func(id int, client WebSocketClient) {
			defer wg.Done()
			r.receiveWebSocket(ctx, id, client)
		}(clientID, connection.Client)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			for _, client := range clients {
				if err := client.client.Close(); err != nil {
					r.setEvidenceError(fmt.Errorf("close WebSocket client %d: %w", client.id, err))
				}
			}
			wg.Wait()
		})
	}
}

func (r *sustainedRunner) markWSDisconnected(clientID int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wsConnected[clientID] {
		r.wsConnected[clientID] = false
		r.ws.ConnectedClients--
	}
	if r.wsAuthorized[clientID] {
		r.wsAuthorized[clientID] = false
		r.ws.AuthorizedClients--
	}
}

func (r *sustainedRunner) receiveWebSocket(ctx context.Context, clientID int, client WebSocketClient) {
	for {
		event, err := client.Receive(ctx)
		if err != nil {
			if ctx.Err() == nil {
				r.markWSDisconnected(clientID)
				r.recordWSError(clientID, err, false)
			}
			return
		}
		now := r.now()
		if event.ReceivedAt.IsZero() {
			event.ReceivedAt = now
		}
		r.mu.Lock()
		r.ws.ReceivedEvents++
		r.ws.BytesReceived += event.Bytes
		seen := r.wsSeenSequences[clientID]
		if seen == nil {
			seen = make(map[uint64]struct{})
			r.wsSeenSequences[clientID] = seen
		}
		last := r.wsLastSequence[clientID]
		if event.Sequence == 0 {
			r.ws.ReceiveErrors++
		} else if _, duplicate := seen[event.Sequence]; duplicate {
			// Any previously seen sequence is a duplicate, including an older
			// repeat that is not adjacent to the current high-water mark.
			r.ws.DuplicateEvents++
		} else {
			seen[event.Sequence] = struct{}{}
			if last != 0 && event.Sequence < last {
				r.ws.OutOfOrderEvents++
			}
			if event.Sequence > last {
				r.wsLastSequence[clientID] = event.Sequence
			}
		}
		r.mu.Unlock()
		if err := r.writeRawWS(RawWebSocketEvent{
			RecordType: "websocket_event", Mode: r.cfg.Mode, Backend: r.cfg.Backend,
			ClientID: clientID, Sequence: event.Sequence, ReceivedAt: event.ReceivedAt,
			Bytes: event.Bytes, EventType: event.EventType,
		}); err != nil {
			r.markWSDisconnected(clientID)
			r.recordWSError(clientID, fmt.Errorf("raw WebSocket evidence: %w", err), false)
			return
		}
	}
}

func (r *sustainedRunner) recordWSError(clientID int, err error, opening bool) {
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	r.mu.Lock()
	if opening {
		r.ws.ConnectionErrors++
	} else {
		r.ws.ReceiveErrors++
	}
	r.mu.Unlock()
	_ = r.writeRawWS(RawWebSocketEvent{
		RecordType: "websocket_error", Mode: r.cfg.Mode, Backend: r.cfg.Backend,
		ClientID: clientID, ReceivedAt: now, Error: err.Error(),
	})
}

// reconcileWebSocketGaps derives missing deliveries from the committed event
// set and each client's seen set. Arrival-adjacent gap guesses are deliberately
// not used, so a duplicate cannot conceal a missing event.
func (r *sustainedRunner) reconcileWebSocketGaps() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ws.SequenceGaps = 0
	for clientID := 0; clientID < r.cfg.WebSocketClients; clientID++ {
		seen := r.wsSeenSequences[clientID]
		for sequence := range r.expectedWSSeq {
			if _, present := seen[sequence]; !present {
				r.ws.SequenceGaps++
			}
		}
	}
}

func (r *sustainedRunner) websocketHighWaterMarksValid() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.expectedWSSeq) == 0 {
		return false
	}
	var maximum uint64
	for sequence := range r.expectedWSSeq {
		if sequence > maximum {
			maximum = sequence
		}
	}
	for clientID := 0; clientID < r.cfg.WebSocketClients; clientID++ {
		seen := r.wsSeenSequences[clientID]
		if r.wsLastSequence[clientID] != maximum || len(seen) != len(r.expectedWSSeq) {
			return false
		}
		for sequence := range r.expectedWSSeq {
			if _, present := seen[sequence]; !present {
				return false
			}
		}
	}
	return true
}

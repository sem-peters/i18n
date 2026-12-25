// Package realtime implements the authorized WebSocket subscription hub,
// post-commit wakeup with polling relay recovery, replay gap detection with
// snapshot resync, and ephemeral presence required by RT-001..RT-004
// (implementation plan P5-002, P5-003, P5-004, P5-006).
//
// # Architecture
//
//   - Hub (P5-003): the in-memory WebSocket connection registry. After a
//     content transaction commits, the caller invokes Hub.NotifyCommitted with
//     the application slug and the committed sequence; the hub wakes every
//     subscribed connection for that application. Because a wakeup can be
//     missed (process crash between commit and notify), a background polling
//     relay periodically compares each subscribed application's durable
//     high-water mark (changefeed.Feed.LatestSequence) against the hub's
//     last-notified sequence and delivers any missed events from the durable
//     feed — restart recovery reads the same durable feed, so no committed
//     event is ever lost and no uncommitted event is ever delivered (RT-003).
//   - Subscriptions (P5-002): every connection carries the caller's
//     authorized scopes, resolved at subscription time through the ScopeResolver
//     port. Delivery is filtered by current scopes; a PermissionRevoked
//     callback re-resolves scopes and immediately stops unauthorized delivery
//     (AUTH-009, RT-002).
//   - Replay (P5-004): a subscriber supplies its last-seen sequence; the hub
//     replays from the durable feed. When the requested position has been
//     compacted (changefeed.ErrCompacted), the hub sends a resync required
//     control frame so the client atomically resynchronizes from a snapshot
//     (RT-002, OPS-005).
//   - Presence (P5-006): ephemeral, scope-filtered join/leave/disconnect/expiry
//     tracking. Presence is never persisted and has no configurable retention;
//     it is removed on disconnect or expiry (RT-004).
//
// # Dependencies
//
// The package depends on nhooyr.io/websocket, internal/changefeed, and the
// driver-neutral storage contracts. It defines no domain policy: scope
// resolution is injected through the ScopeResolver port.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/changefeed"
	"nhooyr.io/websocket"
)

// Sentinel errors returned by the hub.
var (
	// ErrUnknownApplication reports a subscription to an application the
	// caller cannot access.
	ErrUnknownApplication = errors.New("realtime: unknown application")
	// ErrScopeDenied reports a subscription or delivery that exceeds the
	// caller's current scopes (AUTH-009 fail-closed).
	ErrScopeDenied = errors.New("realtime: scope denied")
	// ErrHubClosed reports an operation against a closed hub.
	ErrHubClosed = errors.New("realtime: hub closed")
)

// Control frame types sent to subscribers.
const (
	// ControlResyncRequired tells the subscriber its replay position was
	// compacted and it must atomically resynchronize from a snapshot (RT-002,
	// OPS-005, P5-004).
	ControlResyncRequired = "resync-required"
	// ControlEvent delivers one durable change-feed event.
	ControlEvent = "event"
	// ControlPresence delivers an ephemeral presence update (RT-004).
	ControlPresence = "presence"
)

// ScopeResolver resolves the caller's currently authorized application scopes.
// It is invoked at subscription time and again on every permission-revocation
// check, so a revocation immediately stops unauthorized delivery (RT-002,
// AUTH-009). Implementations must fail closed: an error or an empty scope set
// denies delivery.
type ScopeResolver interface {
	// CanReadApplication reports whether subject may read content in the
	// named application.
	CanReadApplication(ctx context.Context, subjectID, applicationSlug string) (bool, error)
	// CanReadEnvironment reports whether subject may read one environment.
	CanReadEnvironment(ctx context.Context, subjectID, applicationSlug, environmentSlug string) (bool, error)
}

// Subscription is one caller's subscription request.
type Subscription struct {
	// SubjectID is the authenticated caller identity (user or API-key id).
	SubjectID string
	// ApplicationSlug is the application whose change feed to follow.
	ApplicationSlug string
	// EnvironmentSlug optionally narrows the subscription to one environment;
	// empty subscribes to the whole application feed.
	EnvironmentSlug string
	// AfterSequence is the caller's last-seen per-application sequence for
	// replay (0 replays from the oldest retained event).
	AfterSequence int64
}

// Frame is one message delivered to a subscriber.
type Frame struct {
	Type      string          `json:"type"`
	Sequence  int64           `json:"sequence,omitempty"`
	EventType string          `json:"eventType,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// PresenceEntry is one ephemeral presence record (RT-004).
type PresenceEntry struct {
	SubjectID       string    `json:"subjectId"`
	ApplicationSlug string    `json:"applicationSlug"`
	EnvironmentSlug string    `json:"environmentSlug,omitempty"`
	NamespaceSlug   string    `json:"namespaceSlug,omitempty"`
	JoinedAt        time.Time `json:"joinedAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

// conn is one WebSocket connection registered with the hub.
type conn struct {
	id           string
	ws           *websocket.Conn
	sub          Subscription
	send         chan Frame
	done         chan struct{}
	closeOnce    sync.Once
	lastNotified int64
}

// Hub is the in-memory WebSocket connection registry with post-commit wakeup
// and polling relay recovery (P5-003). The zero value is not usable;
// construct one with NewHub.
type Hub struct {
	feed     *changefeed.Feed
	resolver ScopeResolver

	mu          sync.Mutex
	conns       map[string]*conn
	byApp       map[string]map[string]*conn
	presence    map[string][]PresenceEntry
	closed      bool
	notify      chan string // application slugs with a post-commit wakeup
	relayPeriod time.Duration
	presenceTTL time.Duration
	now         func() time.Time

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// HubOption customizes a Hub.
type HubOption func(*Hub)

// WithRelayPeriod sets the polling relay interval (P5-003). Default 2s.
func WithRelayPeriod(d time.Duration) HubOption {
	return func(h *Hub) { h.relayPeriod = d }
}

// WithPresenceTTL sets the ephemeral presence entry TTL (RT-004). Default 90s.
func WithPresenceTTL(d time.Duration) HubOption {
	return func(h *Hub) { h.presenceTTL = d }
}

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) HubOption {
	return func(h *Hub) { h.now = now }
}

// NewHub builds the realtime hub over the durable change feed.
func NewHub(feed *changefeed.Feed, resolver ScopeResolver, options ...HubOption) (*Hub, error) {
	if feed == nil {
		return nil, fmt.Errorf("realtime: hub requires a change feed")
	}
	if resolver == nil {
		return nil, fmt.Errorf("realtime: hub requires a scope resolver")
	}
	h := &Hub{
		feed:        feed,
		resolver:    resolver,
		conns:       make(map[string]*conn),
		byApp:       make(map[string]map[string]*conn),
		presence:    make(map[string][]PresenceEntry),
		notify:      make(chan string, 256),
		relayPeriod: 2 * time.Second,
		presenceTTL: 90 * time.Second,
		now:         func() time.Time { return time.Now().UTC() },
	}
	for _, option := range options {
		option(h)
	}
	return h, nil
}

// Run starts the hub's background relay and presence-expiry loops. It blocks
// until ctx is cancelled; callers typically run it in a goroutine.
func (h *Hub) Run(ctx context.Context) {
	ctx, h.cancel = context.WithCancel(ctx)
	h.wg.Add(2)
	go h.relayLoop(ctx)
	go h.presenceLoop(ctx)
	<-ctx.Done()
	h.wg.Wait()
}

// Close shuts the hub down, disconnecting every connection.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	for _, c := range conns {
		c.closeOnce.Do(func() { close(c.done) })
		if c.ws != nil {
			_ = c.ws.Close(websocket.StatusNormalClosure, "hub closed")
		}
	}
	h.wg.Wait()
	return nil
}

// NotifyCommitted is the post-commit wakeup (RT-003, P5-003): after a content
// transaction commits, the caller invokes NotifyCommitted with the application
// slug. The hub wakes subscribed connections, which replay from the durable
// feed. It is safe to call from any goroutine; notification is best-effort
// because the polling relay recovers any missed wakeup from the durable feed.
func (h *Hub) NotifyCommitted(applicationSlug string) {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return
	}
	select {
	case h.notify <- applicationSlug:
	default:
		// The notify buffer is full; the polling relay recovers the wakeup
		// from the durable high-water mark within one relay period.
	}
}

// relayLoop is the polling relay fallback (P5-003): it periodically compares
// each subscribed application's durable high-water mark against the hub's
// last-notified sequence and delivers missed events, recovering from missed
// wakeups and restarts without duplicate or uncommitted delivery (RT-003).
func (h *Hub) relayLoop(ctx context.Context) {
	defer h.wg.Done()
	ticker := time.NewTicker(h.relayPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case app := <-h.notify:
			h.deliverApp(ctx, app)
		case <-ticker.C:
			h.mu.Lock()
			apps := make([]string, 0, len(h.byApp))
			for app := range h.byApp {
				apps = append(apps, app)
			}
			h.mu.Unlock()
			for _, app := range apps {
				h.deliverApp(ctx, app)
			}
		}
	}
}

// deliverApp delivers any durable events for one application that subscribers
// have not yet been notified about, reading from the durable feed (never from
// in-memory state), so restart recovery and missed-wakeup recovery are the
// same code path (RT-003).
func (h *Hub) deliverApp(ctx context.Context, applicationSlug string) {
	h.mu.Lock()
	appConns := make([]*conn, 0, len(h.byApp[applicationSlug]))
	for _, c := range h.byApp[applicationSlug] {
		appConns = append(appConns, c)
	}
	h.mu.Unlock()
	if len(appConns) == 0 {
		return
	}

	latest, err := h.feed.LatestSequence(ctx, applicationSlug)
	if err != nil {
		slog.Warn("realtime: relay read high-water mark failed", "application", applicationSlug, "error", err)
		return
	}

	for _, c := range appConns {
		// Re-resolve scopes on every delivery so a permission revocation
		// immediately stops unauthorized delivery (RT-002, AUTH-009).
		ok, err := h.resolver.CanReadApplication(ctx, c.sub.SubjectID, applicationSlug)
		if err != nil || !ok {
			continue
		}
		if c.sub.EnvironmentSlug != "" {
			ok, err = h.resolver.CanReadEnvironment(ctx, c.sub.SubjectID, applicationSlug, c.sub.EnvironmentSlug)
			if err != nil || !ok {
				continue
			}
		}
		if latest <= c.lastNotified {
			continue
		}
		events, err := h.feed.ReadFrom(ctx, applicationSlug, c.lastNotified, changefeedMaxPage)
		if err != nil {
			if errors.Is(err, changefeed.ErrCompacted) {
				h.sendFrame(c, Frame{Type: ControlResyncRequired})
				// After a resync the client restarts from a snapshot and
				// resubscribes with a fresh position; fast-forward the
				// notified mark so we do not spin on the compacted range.
				h.mu.Lock()
				c.lastNotified = latest
				h.mu.Unlock()
				continue
			}
			slog.Warn("realtime: relay replay failed", "application", applicationSlug, "error", err)
			continue
		}
		for _, event := range events {
			if !h.eventMatchesSubscription(c.sub, event) {
				continue
			}
			h.sendFrame(c, Frame{
				Type:      ControlEvent,
				Sequence:  event.Sequence,
				EventType: event.Type,
				Payload:   json.RawMessage(event.Payload),
			})
		}
		if len(events) > 0 {
			h.mu.Lock()
			c.lastNotified = events[len(events)-1].Sequence
			h.mu.Unlock()
		}
	}
}

const changefeedMaxPage = 1000

// eventMatchesSubscription reports whether one durable event falls inside the
// subscription's scope. Environment-narrowed subscriptions only receive events
// whose payload names that environment; application-wide subscriptions receive
// every event.
func (h *Hub) eventMatchesSubscription(sub Subscription, event changefeed.Event) bool {
	if sub.EnvironmentSlug == "" {
		return true
	}
	var envelope struct {
		EnvironmentSlug   string `json:"environmentSlug"`
		TargetEnvironment string `json:"targetEnvironment"`
	}
	if err := json.Unmarshal([]byte(event.Payload), &envelope); err != nil {
		// An unparseable payload is delivered to application-wide
		// subscribers only; a narrowed subscription fails closed.
		return false
	}
	env := envelope.EnvironmentSlug
	if env == "" {
		env = envelope.TargetEnvironment
	}
	return env == sub.EnvironmentSlug
}

// sendFrame enqueues one frame for a connection, dropping the connection when
// its send buffer is full (a slow consumer must not block the hub).
func (h *Hub) sendFrame(c *conn, frame Frame) {
	select {
	case c.send <- frame:
	case <-c.done:
	default:
		c.closeOnce.Do(func() { close(c.done) })
		if c.ws != nil {
			_ = c.ws.Close(websocket.StatusPolicyViolation, "slow consumer")
		}
	}
}

// ServeWS upgrades one HTTP request to a WebSocket subscription (P5-002). The
// caller must have authenticated the request and resolved the subscription
// parameters; the hub re-validates scopes through the ScopeResolver before
// registering the connection, failing closed on any denial.
func (h *Hub) ServeWS(ctx context.Context, w http.ResponseWriter, r *http.Request, sub Subscription) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrHubClosed
	}
	h.mu.Unlock()

	ok, err := h.resolver.CanReadApplication(ctx, sub.SubjectID, sub.ApplicationSlug)
	if err != nil {
		return fmt.Errorf("realtime: resolve application scope: %w", err)
	}
	if !ok {
		return ErrScopeDenied
	}
	if sub.EnvironmentSlug != "" {
		ok, err = h.resolver.CanReadEnvironment(ctx, sub.SubjectID, sub.ApplicationSlug, sub.EnvironmentSlug)
		if err != nil {
			return fmt.Errorf("realtime: resolve environment scope: %w", err)
		}
		if !ok {
			return ErrScopeDenied
		}
	}

	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return fmt.Errorf("realtime: accept websocket: %w", err)
	}

	c := &conn{
		id:           fmt.Sprintf("%s/%d", sub.SubjectID, h.now().UnixNano()),
		ws:           ws,
		sub:          sub,
		send:         make(chan Frame, 64),
		done:         make(chan struct{}),
		lastNotified: sub.AfterSequence,
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = ws.Close(websocket.StatusNormalClosure, "hub closed")
		return ErrHubClosed
	}
	h.conns[c.id] = c
	if h.byApp[sub.ApplicationSlug] == nil {
		h.byApp[sub.ApplicationSlug] = make(map[string]*conn)
	}
	h.byApp[sub.ApplicationSlug][c.id] = c
	h.mu.Unlock()

	// Replay from the durable feed from the caller's position (P5-004). A
	// compacted position yields a resync-required control frame so the client
	// atomically resynchronizes from a snapshot (RT-002).
	if sub.AfterSequence >= 0 {
		events, err := h.feed.ReadFrom(ctx, sub.ApplicationSlug, sub.AfterSequence, changefeedMaxPage)
		if err != nil {
			if errors.Is(err, changefeed.ErrCompacted) {
				h.sendFrame(c, Frame{Type: ControlResyncRequired})
				h.mu.Lock()
				c.lastNotified, _ = h.feed.LatestSequence(ctx, sub.ApplicationSlug)
				h.mu.Unlock()
			} else {
				slog.Warn("realtime: initial replay failed", "application", sub.ApplicationSlug, "error", err)
			}
		} else {
			for _, event := range events {
				if !h.eventMatchesSubscription(c.sub, event) {
					continue
				}
				h.sendFrame(c, Frame{
					Type:      ControlEvent,
					Sequence:  event.Sequence,
					EventType: event.Type,
					Payload:   json.RawMessage(event.Payload),
				})
			}
			if len(events) > 0 {
				h.mu.Lock()
				c.lastNotified = events[len(events)-1].Sequence
				h.mu.Unlock()
			}
		}
	}

	// Pump outbound frames until the connection closes.
	go h.writeLoop(c)
	h.readLoop(c)
	return nil
}

// writeLoop pumps outbound frames for one connection until it closes.
func (h *Hub) writeLoop(c *conn) {
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.send:
			if c.ws == nil {
				continue
			}
			raw, err := json.Marshal(frame)
			if err != nil {
				continue
			}
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = c.ws.Write(wctx, websocket.MessageText, raw)
			cancel()
			if err != nil {
				c.closeOnce.Do(func() { close(c.done) })
				return
			}
		}
	}
}

// readLoop drains inbound frames (clients send no application frames in v1;
// inbound data only keeps the connection alive and carries close frames)
// until the connection closes, then unregisters it and removes its presence.
func (h *Hub) readLoop(c *conn) {
	defer func() {
		c.closeOnce.Do(func() { close(c.done) })
		h.mu.Lock()
		delete(h.conns, c.id)
		if app := h.byApp[c.sub.ApplicationSlug]; app != nil {
			delete(app, c.id)
			if len(app) == 0 {
				delete(h.byApp, c.sub.ApplicationSlug)
			}
		}
		h.removePresenceLocked(c.sub.SubjectID, c.sub.ApplicationSlug)
		h.mu.Unlock()
		if c.ws != nil {
			_ = c.ws.Close(websocket.StatusNormalClosure, "done")
		}
	}()
	for {
		if c.ws == nil {
			<-c.done
			return
		}
		_, _, err := c.ws.Read(context.Background())
		if err != nil {
			return
		}
	}
}

// presenceLoop expires ephemeral presence entries (RT-004): presence is
// removed on expiry and has no configurable retention.
func (h *Hub) presenceLoop(ctx context.Context) {
	defer h.wg.Done()
	ticker := time.NewTicker(h.presenceTTL / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.mu.Lock()
			now := h.now()
			for app, entries := range h.presence {
				kept := entries[:0]
				for _, entry := range entries {
					if now.Before(entry.ExpiresAt) {
						kept = append(kept, entry)
					}
				}
				if len(kept) == 0 {
					delete(h.presence, app)
				} else {
					h.presence[app] = kept
				}
			}
			h.mu.Unlock()
		}
	}
}

// JoinPresence records one ephemeral presence entry (RT-004, P5-006). Presence
// is scope-filtered: the caller must currently hold read scope on the
// application (and environment when named), failing closed otherwise.
func (h *Hub) JoinPresence(ctx context.Context, entry PresenceEntry) error {
	ok, err := h.resolver.CanReadApplication(ctx, entry.SubjectID, entry.ApplicationSlug)
	if err != nil {
		return fmt.Errorf("realtime: resolve presence scope: %w", err)
	}
	if !ok {
		return ErrScopeDenied
	}
	if entry.EnvironmentSlug != "" {
		ok, err = h.resolver.CanReadEnvironment(ctx, entry.SubjectID, entry.ApplicationSlug, entry.EnvironmentSlug)
		if err != nil {
			return fmt.Errorf("realtime: resolve presence environment scope: %w", err)
		}
		if !ok {
			return ErrScopeDenied
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHubClosed
	}
	now := h.now()
	if entry.JoinedAt.IsZero() {
		entry.JoinedAt = now
	}
	entry.ExpiresAt = now.Add(h.presenceTTL)
	entries := h.presence[entry.ApplicationSlug]
	// One entry per subject per environment scope: a re-join of the same
	// scope refreshes the expiry; joins on different environments coexist.
	kept := entries[:0]
	for _, existing := range entries {
		if existing.SubjectID != entry.SubjectID || existing.EnvironmentSlug != entry.EnvironmentSlug || existing.NamespaceSlug != entry.NamespaceSlug {
			kept = append(kept, existing)
		}
	}
	h.presence[entry.ApplicationSlug] = append(kept, entry)
	return nil
}

// LeavePresence removes one subject's ephemeral presence entries (RT-004).
func (h *Hub) LeavePresence(subjectID, applicationSlug string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removePresenceLocked(subjectID, applicationSlug)
}

// removePresenceLocked removes one subject's presence entries. Callers must
// hold h.mu.
func (h *Hub) removePresenceLocked(subjectID, applicationSlug string) {
	entries := h.presence[applicationSlug]
	kept := entries[:0]
	for _, entry := range entries {
		if entry.SubjectID != subjectID {
			kept = append(kept, entry)
		}
	}
	if len(kept) == 0 {
		delete(h.presence, applicationSlug)
	} else {
		h.presence[applicationSlug] = kept
	}
}

// Presence returns the current non-expired presence entries for one
// application, filtered to the caller's authorized scopes (RT-004): a caller
// only sees presence for environments it can read.
func (h *Hub) Presence(ctx context.Context, subjectID, applicationSlug string) ([]PresenceEntry, error) {
	ok, err := h.resolver.CanReadApplication(ctx, subjectID, applicationSlug)
	if err != nil {
		return nil, fmt.Errorf("realtime: resolve presence read scope: %w", err)
	}
	if !ok {
		return nil, ErrScopeDenied
	}
	h.mu.Lock()
	entries := make([]PresenceEntry, len(h.presence[applicationSlug]))
	copy(entries, h.presence[applicationSlug])
	h.mu.Unlock()
	now := h.now()
	out := entries[:0]
	for _, entry := range entries {
		if !now.Before(entry.ExpiresAt) {
			continue
		}
		if entry.EnvironmentSlug != "" {
			ok, err := h.resolver.CanReadEnvironment(ctx, subjectID, applicationSlug, entry.EnvironmentSlug)
			if err != nil || !ok {
				continue
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

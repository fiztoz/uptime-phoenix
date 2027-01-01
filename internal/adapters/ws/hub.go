// Package ws provides the WebSocket hub adapter.
package ws

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// jwtCtxKey is the typed context key carrying the JWT read from the scoped
// WebSocket session cookie. A typed key avoids collisions with other packages
// that might use a plain string key for the same value.
type jwtCtxKey struct{}

// WithJWT returns a context carrying the JWT extracted from the WS upgrade
// cookie, so HandleWebSocket can read it without a shared global.
func WithJWT(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, jwtCtxKey{}, token)
}

// JWTFromContext returns the JWT placed on the context by WithJWT, if any.
func JWTFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(jwtCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// StatusUnauthorized is the WebSocket close code the hub sends when the
// upgrade JWT is missing, expired, or otherwise invalid.
//
// The frontend treats 4001–4003 as "wipe the session and go to /login".
// RFC 6455 1008 (Policy Violation) is NOT in that range — using it made an
// expired session reconnect forever with the same dead token, and the
// dashboard sat on "pending" waiting for a monitor.list that never came.
const StatusUnauthorized websocket.StatusCode = 4001

// visibilityTTL is how long a client's resolved monitor set is cached before it
// is recomputed from the AccessService.
//
// The set is ALSO invalidated eagerly on every monitor.update / monitor.delete
// (see listen), because those are the events that can change which monitors a
// user can see — a monitor moved into or out of a granted group, or deleted
// outright. The TTL is the backstop for the one thing the hub cannot observe: an
// admin editing a user's grants over the REST API, which publishes nothing on the
// bus. Worst case, a revoked user keeps receiving events for at most this long.
// Shorten it if that window ever matters more than the extra queries.
const visibilityTTL = 30 * time.Second

// sessionRevalidationInterval bounds how long an established connection can
// survive a missed account invalidation. JWT expiry is enforced separately by
// an exact deadline timer; this interval covers deactivation, deletion, and
// principal-storage failures even when no access.invalidate event is observed.
const sessionRevalidationInterval = 30 * time.Second

// clientSendBufSize is the per-client outbound queue.
//
// Live events (heartbeats, status.change, stats.update) are drop-on-full so a
// slow browser tab cannot stall fan-out for everyone. monitor.list is not: that
// frame is the dashboard's snapshot, and dropping it leaves the UI on skeleton
// cards forever. See sendCritical.
const clientSendBufSize = 256

// statsDebounce is the trailing-edge window over which stats.update recomputes
// are coalesced.
//
// stats.update drives a badge counter. It does not need to fire once per event,
// and firing once per event is what made the hub quadratic: N monitors coming up
// for the first time publish N status.change events (heartbeat_service publishes
// on the FIRST check of every monitor, not only on later transitions), and each
// one used to trigger a full recompute over every active monitor. Collapsing a
// storm into one trailing recompute turns O(N) recomputes into O(1) per burst.
//
// The cost is that the badge can lag a change by up to this long. 250 ms is
// below the threshold at which a counter feels stale, and far below the seconds
// of delay the un-debounced version actually produced under load.
const statsDebounce = 250 * time.Millisecond

// dropMetrics counts frames the hub could not deliver.
//
// It is a narrow local interface rather than ports.MetricsExporter so tests and
// alternate wirings are not forced to implement the whole exporter surface; the
// Prometheus adapter satisfies it structurally. A nil metrics field is valid and
// simply records nothing.
type dropMetrics interface {
	IncWSFrameDropped()
}

// connCountMetrics publishes the live WebSocket client count. Optional: the
// Prometheus adapter satisfies it; drop-only test fakes do not have to.
type connCountMetrics interface {
	SetWSConnectionsActive(count float64)
}

// Hub manages WebSocket client connections and fans out events from the EventBus.
//
// RBAC: the hub does NOT broadcast indiscriminately. Every outbound frame is
// filtered against the receiving client's visible-monitor set (resolved from
// services.AccessService), and stats.update is computed PER CLIENT from that set
// rather than from a global ListActive. Before this, every connected client
// received every heartbeat, every status change and an install-wide monitor count
// — a cross-tenant leak that no amount of REST-layer scoping could contain.
type Hub struct {
	mu            sync.RWMutex
	clients       map[*Client]bool
	bus           ports.EventBus
	monitorRepo   ports.MonitorRepository
	heartbeatRepo ports.HeartbeatRepository
	// access resolves each client's visible monitors. When nil the hub fails
	// CLOSED: no client sees anything. That is deliberate — a hub wired without
	// access control must go quiet, not go public.
	access *services.AccessService
	// batch, when non-nil, resolves many monitors' latest heartbeats in one round
	// trip. Set from heartbeatRepo when it implements ports.HeartbeatBatchReader
	// (both real adapters do). When nil the hub falls back to per-monitor
	// GetLatest — correct, but the N+1 that R3.6 was about.
	batch ports.HeartbeatBatchReader

	// overall is the status of monitors checked from several regions. Their
	// latest check belongs to one region, so it is not the monitor's status.
	overall ports.OverallStatusReader
	// tags enriches the monitor payloads with their tags. Optional: when nil,
	// monitors go out with an empty tags array.
	tags        *services.TagService
	log         *slog.Logger
	metrics     dropMetrics
	connMetrics connCountMetrics
	// ready is closed once listen() has finished subscribing to the bus. NewHub
	// starts listen() in a goroutine and returns immediately, so a caller that
	// publishes straight away can otherwise race the subscription and have its
	// event silently dropped. Tests wait on it; production code never needs to.
	ready chan struct{}
	// statsTrigger is the coalescing channel between the fan-out goroutine and the
	// stats worker. Capacity 1: a pending request already covers any number of
	// further ones, so a non-blocking send is enough and the fan-out path never
	// waits on the recompute. This is the decoupling that keeps heartbeat delivery
	// off the database's critical path.
	statsTrigger chan struct{}

	// listenDone and statsDone are closed when listen and statsWorker return,
	// which happens once the bus closes its subscriber channels on shutdown.
	listenDone chan struct{}
	statsDone  chan struct{}

	// accessTrigger, accessPending and accessDone run access refreshes (an
	// access.changed frame plus a fresh monitor.list) on accessWorker instead
	// of the fan-out loop. accessPending holds the user ids whose grants
	// changed since the worker last ran, so a burst of invalidations for one
	// user costs one snapshot rebuild, not one per invalidation.
	accessTrigger chan struct{}
	accessMu      sync.Mutex
	accessPending map[int64]struct{}
	accessDone    chan struct{}
	// statsDebounce is settable so tests do not have to sleep out the production
	// window. Zero means "use statsDebounce".
	statsWindow time.Duration
}

// Client represents a connected WebSocket client.
//
// The visible-monitor set is cached on the client rather than resolved per event:
// a busy install emits many heartbeats a second, and re-deriving the grant
// expansion for each one, for each client, would hammer the DB. See visibilityTTL
// for how staleness is bounded.
type Client struct {
	ID     string
	UserID int64
	send   chan []byte
	// sessionChanged wakes the connection's session guard after an account or
	// access invalidation. It is buffered and coalesced so the EventBus fan-out
	// path never waits on a database-backed principal check.
	sessionChanged chan struct{}
	// closed is set when the socket is gone so fan-out can skip this client.
	// The send channel is intentionally NOT closed: closing it while listen()
	// is in send() is a data race (and used to panic the process). send()
	// still recover()s if a test closes the channel.
	closed atomic.Bool

	// snapshotAll records whether the last monitor.list sent to this client was
	// built from an all-monitors scope (admin or can_view_all_monitors). Such a
	// scope does not depend on grants, so a grant change that leaves the client
	// with an all-monitors scope does not need a new snapshot.
	snapshotAll atomic.Bool

	visMu      sync.Mutex
	visAll     bool           // true for admins / can_view_all_monitors: every monitor, no id set needed
	visIDs     map[int64]bool // the allowlist when visAll is false
	visResolve time.Time      // when the set was last resolved; zero = never/invalidated
}

// NewHub creates a new WebSocket hub that listens on the EventBus.
//
// access is required for the hub to emit anything at all (see Hub.access); tags
// may be nil.
func NewHub(
	bus ports.EventBus,
	monitorRepo ports.MonitorRepository,
	heartbeatRepo ports.HeartbeatRepository,
	access *services.AccessService,
	tags *services.TagService,
	log *slog.Logger,
) *Hub {
	h := &Hub{
		clients:       make(map[*Client]bool),
		bus:           bus,
		monitorRepo:   monitorRepo,
		heartbeatRepo: heartbeatRepo,
		access:        access,
		tags:          tags,
		log:           log,
		ready:         make(chan struct{}),
		statsTrigger:  make(chan struct{}, 1),
		listenDone:    make(chan struct{}),
		statsDone:     make(chan struct{}),
		accessTrigger: make(chan struct{}, 1),
		accessPending: make(map[int64]struct{}),
		accessDone:    make(chan struct{}),
	}
	// Prefer the batched lookup when the repository offers it. Both production
	// adapters do (they carry compile-time assertions); the fallback exists for
	// hand-written test fakes that implement only ports.HeartbeatRepository.
	if b, ok := heartbeatRepo.(ports.HeartbeatBatchReader); ok {
		h.batch = b
	}
	go h.listen()
	go h.statsWorker()
	go h.accessWorker()
	return h
}

// SetOverallStatus gives monitors checked from several regions the status their
// health rule says, not the one of whichever region checked last. Optional.
func (h *Hub) SetOverallStatus(r ports.OverallStatusReader) { h.overall = r }

// SetDropMetrics attaches a counter for frames dropped because a client's send
// buffer was full. Optional; nil-safe. Without it the drop is invisible, which
// is precisely the R3.6 complaint: a stalled hub lost UI events with no log line
// and no metric.
//
// If m also implements connCountMetrics (the Prometheus exporter does), the
// live client count is published as phoenix_ws_connections_active.
func (h *Hub) SetDropMetrics(m dropMetrics) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.metrics = m
	h.connMetrics = nil
	if cm, ok := any(m).(connCountMetrics); ok {
		h.connMetrics = cm
		h.publishConnCountLocked()
	}
}

func (h *Hub) publishConnCountLocked() {
	if h.connMetrics == nil {
		return
	}
	h.connMetrics.SetWSConnectionsActive(float64(len(h.clients)))
}

// waitReady blocks until the hub has subscribed to the bus, or the timeout
// elapses (reporting false). Used by tests that publish immediately after NewHub.
func (h *Hub) waitReady(timeout time.Duration) bool {
	select {
	case <-h.ready:
		return true
	case <-time.After(timeout):
		return false
	}
}

// listen subscribes to all relevant event types and fans out to connected clients.
//
// This loop is the LATENCY-CRITICAL path: every branch must stay O(clients) and
// must not touch the database more than a constant number of times. It used to
// call emitStatsUpdate inline, which was O(active monitors) DATABASE ROUND TRIPS
// per status.change — and heartbeat_service publishes status.change on the first
// check of every monitor, so a cold start of N monitors performed ~N² serialized
// queries here while heartbeats queued behind them and were dropped at the bus
// buffer. That is R3.6. Stats recomputes now go to statsWorker instead.
//
// The event types stay in ONE goroutine on purpose: heartbeat and
// status.change for the same monitor must not be reordered relative to each
// other, or the dashboard can render a stale status after a fresh heartbeat.
// Serializing fan-out is cheap; it was never the bottleneck.
func (h *Hub) listen() {
	heartbeatCh := h.bus.Subscribe(EventHeartbeat)
	statusCh := h.bus.Subscribe(EventStatusChange)
	monitorCh := h.bus.Subscribe(EventMonitorUpdate)
	monitorDelCh := h.bus.Subscribe(EventMonitorDelete)
	conditionCh := h.bus.Subscribe(EventConditionUpdate)
	conditionDeleteCh := h.bus.Subscribe(EventConditionDelete)
	accessCh := h.bus.Subscribe("access.invalidate")
	commandCh := h.bus.Subscribe(EventProbeCommandStatus)
	close(h.ready)

	// The bus closes every subscriber channel on shutdown. A closed channel is
	// always ready and yields zero-value events, so without the ok checks below
	// this loop spun at full speed after shutdown and warned about every
	// zero-value event it "received" (#165). Any closed channel means the bus is
	// gone: stop fan-out and let the stats worker exit too. listen is the only
	// sender on statsTrigger, so closing it here is safe.
	defer close(h.listenDone)
	defer close(h.statsTrigger)
	defer close(h.accessTrigger)

	for {
		var (
			ev ports.Event
			ok bool
		)
		select {
		case ev, ok = <-accessCh:
			if !ok {
				return
			}
			if fields, ok := ev.Payload.(map[string]any); ok && h.access != nil {
				userID := extractInt64(fields, "user_id")
				// Dropping the cached scope stays inline, so the very next
				// event is already filtered against the new grants. The
				// snapshot rebuild does not: it reads the whole visible
				// inventory, and running it here once per invalidation held
				// up every heartbeat behind it (see accessWorker).
				h.access.ClearCachedPermissions(userID)
				h.invalidateVisibility()
				if principalChanged, _ := fields["principal_changed"].(bool); principalChanged {
					h.requestSessionRevalidation(userID)
				}
				h.requestAccessRefresh(userID)
			}
		case ev, ok = <-commandCh:
			if !ok {
				return
			}
			h.BroadcastRegional(ev)
		case ev, ok = <-heartbeatCh:
			if !ok {
				return
			}
			h.broadcast(ev)
		case ev, ok = <-statusCh:
			if !ok {
				return
			}
			h.broadcast(ev)
			// Badge counters are eventually consistent by design — see statsDebounce.
			h.requestStatsUpdate()
		case ev, ok = <-monitorCh:
			if !ok {
				return
			}
			// A monitor's group can change here, which changes who can see it, so
			// every client's cached visibility is stale as of now.
			h.invalidateVisibility()
			// Resolve the actual status from the latest heartbeat so the
			// frontend doesn't get stuck on "pending" after creation.
			h.broadcastMonitorUpdate(ev)
			h.requestStatsUpdate()
		case ev, ok = <-monitorDelCh:
			if !ok {
				return
			}
			// The deleted monitor must drop out of every cached set, or a client
			// keeps counting a monitor that no longer exists.
			h.invalidateVisibility()
			h.broadcast(ev)
			h.requestStatsUpdate()
		case ev, ok = <-conditionCh:
			if !ok {
				return
			}
			h.broadcast(ev)
		case ev, ok = <-conditionDeleteCh:
			if !ok {
				return
			}
			h.broadcast(ev)
		}
	}
}

// requestStatsUpdate asks for a stats recompute without waiting for one.
//
// The trigger channel has capacity 1 and the send is non-blocking: if a request
// is already pending it subsumes this one, so a burst of a thousand status
// changes costs a thousand cheap channel probes rather than a thousand full
// recomputes. Critically, this NEVER blocks the fan-out loop.
func (h *Hub) requestStatsUpdate() {
	select {
	case h.statsTrigger <- struct{}{}:
	default:
	}
}

// statsWorker performs the expensive recompute off the fan-out path, collapsing
// bursts with a trailing-edge debounce.
//
// After a trigger it waits one debounce window and drains anything that arrived
// meanwhile, so a storm produces one recompute at the END of the storm — which
// is also the only recompute whose numbers are still correct by the time they
// reach the client.
func (h *Hub) statsWorker() {
	defer close(h.statsDone)
	for range h.statsTrigger {
		window := h.statsWindow
		if window <= 0 {
			window = statsDebounce
		}
		timer := time.NewTimer(window)
		<-timer.C
		timer.Stop()

		// Collapse everything that piled up during the window.
		select {
		case <-h.statsTrigger:
		default:
		}

		h.emitStatsUpdate()
	}
}

// requestAccessRefresh queues a snapshot refresh for userID's clients without
// waiting for it. Like requestStatsUpdate it never blocks the fan-out loop.
func (h *Hub) requestAccessRefresh(userID int64) {
	h.accessMu.Lock()
	h.accessPending[userID] = struct{}{}
	h.accessMu.Unlock()
	select {
	case h.accessTrigger <- struct{}{}:
	default:
	}
}

// requestSessionRevalidation wakes the session guards for one user's clients.
// The guards perform the repository-backed check outside the EventBus loop.
func (h *Hub) requestSessionRevalidation(userID int64) {
	if userID <= 0 {
		return
	}
	for _, client := range h.snapshotClients() {
		if client.UserID != userID {
			continue
		}
		select {
		case client.sessionChanged <- struct{}{}:
		default:
		}
	}
}

// accessWorker sends access.changed and a fresh monitor.list to the clients of
// every user whose grants changed, off the fan-out loop.
//
// Each monitor create writes a creator grant, and each grant publishes
// access.invalidate. The fan-out loop used to rebuild and send the full
// monitor.list inline for every one of them: during the M6 F2 run, 1,000
// creates queued 1,000 rebuilds of a 1,000-monitor snapshot, which kept the hub
// CPU near 100 % for about ten minutes after the creates finished and held
// WebSocket fan-out behind each rebuild. Now the loop only records the user id;
// this worker waits one debounce window, takes every pending user at once and
// refreshes each user's clients a single time.
func (h *Hub) accessWorker() {
	defer close(h.accessDone)
	for range h.accessTrigger {
		window := h.statsWindow
		if window <= 0 {
			window = statsDebounce
		}
		timer := time.NewTimer(window)
		<-timer.C
		timer.Stop()

		h.accessMu.Lock()
		pending := h.accessPending
		h.accessPending = make(map[int64]struct{})
		h.accessMu.Unlock()
		// A trigger that arrived during the window is covered by this pass.
		select {
		case <-h.accessTrigger:
		default:
		}

		for _, client := range h.snapshotClients() {
			if _, ok := pending[client.UserID]; ok {
				h.refreshAccess(client)
			}
		}
	}
}

// refreshAccess tells one client its access changed and resends its snapshot.
//
// A client whose last snapshot came from an all-monitors scope, and whose scope
// is still all-monitors, is skipped: grants do not change what such a user can
// see, so the refresh would only wipe the dashboard and resend the same list.
// That is the common case, because an admin's own creates publish the
// invalidations. Any other client, including one that lost or gained the
// all-monitors scope, gets the refresh.
func (h *Hub) refreshAccess(client *Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if all, _ := h.visibilityFor(ctx, client); all && client.snapshotAll.Load() {
		return
	}
	h.send(client, []byte(`{"type":"access.changed","payload":{}}`))
	h.sendMonitorList(ctx, client)
}

// broadcastMonitorUpdate resolves the real status for a monitor.update event
// before broadcasting, so the frontend always shows the correct status.
func (h *Hub) broadcastMonitorUpdate(ev ports.Event) {
	var monitorID int64
	var view MonitorView

	switch m := ev.Payload.(type) {
	case *domain.Monitor:
		monitorID = m.ID
		view = toMonitorView(m, "pending")
	case MonitorView:
		monitorID = m.ID
		view = m
	case map[string]any:
		// Redis deserialization produces a generic map, with "ID" for a domain
		// monitor. The view resolves both spellings.
		view = monitorMapToView(m, "pending")
		monitorID = view.ID
	default:
		h.broadcast(ev)
		return
	}

	// Resolve the actual status from the latest heartbeat (unless paused).
	if !view.Active {
		view.Status = "paused"
	} else if monitorID > 0 {
		statuses := h.latestStatuses(context.Background(), []*domain.Monitor{{ID: monitorID}})
		view.Status = statusToWire(statuses[monitorID])
	}
	view.Tags = h.tagsFor(context.Background(), monitorID)

	h.broadcast(ports.Event{Type: ev.Type, Payload: view})
}

// emitStatsUpdate computes the monitor counts PER CLIENT, from that client's own
// visible set, and sends each client its own stats.update.
//
// It used to count ListActive() across the entire install and broadcast one
// number to everyone, which told every user exactly how many monitors existed and
// how many were down — including the ones they had no access to.
func (h *Hub) emitStatsUpdate() {
	if h.monitorRepo == nil {
		return
	}
	ctx := context.Background()
	monitors, err := h.monitorRepo.ListActive(ctx)
	if err != nil {
		return
	}

	// Resolve each active monitor's status once, not once per client.
	statuses := h.latestStatuses(ctx, monitors)

	for _, client := range h.snapshotClients() {
		all, visible := h.visibilityFor(ctx, client)
		total, up, down, pending := 0, 0, 0, 0
		for _, m := range monitors {
			if !all && !visible[m.ID] {
				continue
			}
			total++
			switch statuses[m.ID] {
			case domain.StatusUp:
				up++
			case domain.StatusDown:
				down++
			default:
				pending++
			}
		}
		data, mErr := marshalWireEvent(ports.Event{
			Type: EventStatsUpdate,
			Payload: map[string]any{
				"total":   total,
				"up":      up,
				"down":    down,
				"pending": pending,
			},
		})
		if mErr != nil {
			h.log.Error("ws hub: failed to marshal stats.update", "error", mErr)
			return
		}
		h.send(client, data)
	}
}

// latestStatuses resolves the current status of every given monitor.
//
// It takes the batched path when the repository supports it: ONE query (per 500
// monitors) instead of one per monitor. The previous per-monitor loop was the
// N+1 half of R3.6 — at 1,000 monitors it issued 1,000 serialized round trips
// every time a monitor changed state, and status.change fires on every monitor's
// first check.
//
// Monitors with no heartbeat yet, and every monitor at all if the lookup fails,
// report PENDING — the same answer the per-monitor version gave when GetLatest
// returned an error or no row. Stats are a badge counter: degrading to PENDING
// is correct-ish and silent, whereas failing the whole fan-out would not be.
func (h *Hub) latestStatuses(ctx context.Context, monitors []*domain.Monitor) map[int64]domain.Status {
	statuses := h.latestCheckStatuses(ctx, monitors)
	if h.overall == nil || len(monitors) == 0 {
		return statuses
	}
	ids := make([]int64, 0, len(monitors))
	for _, m := range monitors {
		ids = append(ids, m.ID)
	}
	overall, err := h.overall.OverallStatuses(ctx, ids)
	if err != nil {
		h.log.Warn("ws hub: overall status lookup failed, using latest checks", "error", err)
		return statuses
	}
	maps.Copy(statuses, overall)
	return statuses
}

func (h *Hub) latestCheckStatuses(ctx context.Context, monitors []*domain.Monitor) map[int64]domain.Status {
	statuses := make(map[int64]domain.Status, len(monitors))
	for _, m := range monitors {
		statuses[m.ID] = domain.StatusPending
	}
	if h.heartbeatRepo == nil || len(monitors) == 0 {
		return statuses
	}

	if h.batch != nil {
		ids := make([]int64, 0, len(monitors))
		for _, m := range monitors {
			ids = append(ids, m.ID)
		}
		latest, err := h.batch.GetLatestForMonitors(ctx, ids)
		if err != nil {
			h.log.Warn("ws hub: batched heartbeat lookup failed, reporting pending", "error", err)
			return statuses
		}
		for id, hb := range latest {
			if hb != nil {
				statuses[id] = hb.Status
			}
		}
		return statuses
	}

	// Fallback for repositories that implement only ports.HeartbeatRepository.
	for _, m := range monitors {
		if hb, hbErr := h.heartbeatRepo.GetLatest(ctx, m.ID); hbErr == nil && hb != nil {
			statuses[m.ID] = hb.Status
		}
	}
	return statuses
}

// broadcast serializes an event and sends it ONLY to the clients allowed to see
// the monitor it concerns.
//
// An event whose monitor cannot be determined is DROPPED, not fanned out: the
// four event types the hub subscribes to all carry a monitor id, so an
// unresolvable one means the payload shape changed, and the safe reading of "I
// don't know who this belongs to" is "nobody".
func (h *Hub) broadcast(event ports.Event) {
	monitorID, ok := monitorIDForEvent(event)
	if !ok {
		h.log.Warn("ws hub: dropping event with no resolvable monitor id", "type", event.Type)
		return
	}

	data, err := marshalWireEvent(event)
	if err != nil {
		h.log.Error("ws hub: failed to marshal event", "error", err)
		return
	}

	ctx := context.Background()
	for _, client := range h.snapshotClients() {
		all, visible := h.visibilityFor(ctx, client)
		if !all && !visible[monitorID] {
			continue
		}
		h.send(client, data)
	}
}

// send delivers one frame to one client, dropping it if the client's buffer is
// full (a slow consumer must not stall the hub).
//
// The drop itself is unchanged and still correct — one slow browser tab must not
// stall fan-out for everyone. What changed is that it is now COUNTED. Before,
// a backlogged hub silently discarded UI events with no log line and no metric,
// so "delivered events/sec" in the load harness overstated what clients actually
// received and there was no way to tell a quiet system from a lossy one.
//
// Disconnect race: readPump sets closed when the socket ends, but broadcast
// may still hold a snapshot that includes that client until RemoveClient
// runs. closed makes that a skip; recover() is the last-line defense if a
// test (or older path) closed the channel.
func (h *Hub) send(client *Client, data []byte) {
	if client == nil || client.closed.Load() {
		return
	}
	defer func() {
		// Last-line defense if closed flipped between the check and the send.
		_ = recover()
	}()
	select {
	case client.send <- data:
	default:
		h.mu.RLock()
		m := h.metrics
		h.mu.RUnlock()
		if m != nil {
			m.IncWSFrameDropped()
		}
	}
}

// sendCritical delivers a load-bearing frame (monitor.list). Unlike send, it
// waits for a buffer slot so a burst of heartbeats cannot silently drop the
// snapshot the dashboard is blocked on.
//
// A disconnected client (closed send channel, or the request ctx canceled by
// readPump/writePump) unblocks this without panicking. It must NEVER use the
// drop-on-full default, or the dashboard would silently lose the snapshot it
// is blocked on.
func (h *Hub) sendCritical(ctx context.Context, client *Client, data []byte) {
	if client == nil || client.closed.Load() {
		return
	}
	defer func() {
		_ = recover()
	}()
	select {
	case client.send <- data:
	case <-ctx.Done():
		h.log.Warn("ws: aborted monitor.list", "client_id", client.ID, "error", ctx.Err())
	}
}

// snapshotClients copies the client set so fan-out can run without holding the
// hub lock (visibility resolution can hit the database).
func (h *Hub) snapshotClients() []*Client {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*Client, 0, len(h.clients))
	for client := range h.clients {
		out = append(out, client)
	}
	return out
}

// monitorIDForEvent extracts the monitor an event concerns. The second return is
// false when the payload carries no usable id — see broadcast for why that is a
// drop rather than a broadcast.
func monitorIDForEvent(event ports.Event) (int64, bool) {
	switch p := event.Payload.(type) {
	case domain.HeartbeatPublication:
		if p.Heartbeat != nil {
			return p.Heartbeat.MonitorID, p.Heartbeat.MonitorID > 0
		}
		return 0, false
	case *domain.HeartbeatPublication:
		if p != nil && p.Heartbeat != nil {
			return p.Heartbeat.MonitorID, p.Heartbeat.MonitorID > 0
		}
		return 0, false
	case *domain.Heartbeat:
		return p.MonitorID, p.MonitorID > 0
	case *domain.Monitor:
		return p.ID, p.ID > 0
	case *domain.MonitorCondition:
		return p.MonitorID, p.MonitorID > 0
	case domain.ConditionDelete:
		return p.MonitorID, p.MonitorID > 0
	case *domain.ConditionDelete:
		if p == nil {
			return 0, false
		}
		return p.MonitorID, p.MonitorID > 0
	case MonitorView:
		return p.ID, p.ID > 0
	case int64: // monitor.delete publishes the bare id
		return p, p > 0
	case int:
		return int64(p), p > 0
	case float64: // …and Redis JSON turns that id into a float
		return int64(p), p > 0
	case map[string]any:
		// heartbeat / status.change maps, and Redis-decoded monitors.
		for _, key := range []string{"monitor_id", "MonitorID", "id", "ID"} {
			if id := extractInt64(p, key); id > 0 {
				return id, true
			}
		}
		// A Redis-decoded HeartbeatPublication nests the heartbeat one level
		// down; transformPayload already unwraps it for the wire, so resolve
		// the id the same way instead of dropping the event.
		if inner, ok := p["Heartbeat"].(map[string]any); ok {
			if id := extractInt64(inner, "MonitorID"); id > 0 {
				return id, true
			}
		}
	}
	return 0, false
}

// visibilityFor returns the client's cached visible-monitor set, re-resolving it
// when it has expired or been invalidated.
//
// Fails CLOSED on every error path: no access service, an unauthenticated client
// (UserID 0), or a lookup failure all yield "sees nothing". An anonymous WS
// connection used to receive the entire install's heartbeat stream.
func (h *Hub) visibilityFor(ctx context.Context, client *Client) (bool, map[int64]bool) {
	client.visMu.Lock()
	defer client.visMu.Unlock()

	if !client.visResolve.IsZero() && time.Since(client.visResolve) < visibilityTTL {
		return client.visAll, client.visIDs
	}

	client.visAll = false
	client.visIDs = map[int64]bool{}
	client.visResolve = time.Now()

	if h.access == nil || client.UserID == 0 {
		return false, client.visIDs
	}

	all, ids, err := h.access.VisibleMonitorIDs(ctx, client.UserID)
	if err != nil {
		h.log.Warn("ws hub: failed to resolve visible monitors, denying all",
			"client_id", client.ID, "user_id", client.UserID, "error", err)
		return false, client.visIDs
	}
	client.visAll = all
	for _, id := range ids {
		client.visIDs[id] = true
	}
	return client.visAll, client.visIDs
}

// invalidateVisibility marks every client's cached set stale, so the next event
// re-resolves it. Called when a monitor is created, updated (its group may have
// changed) or deleted.
func (h *Hub) invalidateVisibility() {
	for _, client := range h.snapshotClients() {
		client.visMu.Lock()
		client.visResolve = time.Time{}
		client.visMu.Unlock()
	}
}

// tagsFor loads a monitor's tags for the wire payload. Returns an empty slice on
// any failure — tags are display metadata and must never fail an event.
func (h *Hub) tagsFor(ctx context.Context, monitorID int64) []MonitorTagView {
	if h.tags == nil || monitorID <= 0 {
		return []MonitorTagView{}
	}
	details, err := h.tags.TagsForMonitor(ctx, monitorID)
	if err != nil {
		return []MonitorTagView{}
	}
	return toWireTagViews(details)
}

// AddClient registers a new WebSocket client.
func (h *Hub) AddClient(client *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[client] = true
	h.publishConnCountLocked()
}

// RemoveClient unregisters a WebSocket client.
func (h *Hub) RemoveClient(client *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, client)
	h.publishConnCountLocked()
}

// ActiveConnections returns the current number of connected clients.
func (h *Hub) ActiveConnections() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// NewClient builds a client with an empty send buffer of the standard size. It
// exists so tests can construct a client the same way HandleWebSocket does.
func NewClient(id string, userID int64) *Client {
	return &Client{
		ID:             id,
		UserID:         userID,
		send:           make(chan []byte, clientSendBufSize),
		sessionChanged: make(chan struct{}, 1),
	}
}

// Outbound exposes the client's send channel for tests to drain.
func (c *Client) Outbound() <-chan []byte { return c.send }

// HandleWebSocket accepts a WebSocket connection, authenticates it via the
// session JWT on the context (read from the scoped HttpOnly cookie by the HTTP
// upgrade handler), creates a Client, and runs read/write pumps until the
// connection closes.
//
// A missing or invalid JWT closes the socket with StatusUnauthorized (4001)
// rather than RFC 6455 1008. The dashboard only treats 4001–4003 as logout;
// 1008 was retried and the UI never received monitor.list.
func (h *Hub) HandleWebSocket(ctx context.Context, conn *websocket.Conn, authSvc *services.AuthService) {
	// Extract the session JWT supplied by the HTTP upgrade handler.
	jwt := JWTFromContext(ctx)
	if jwt == "" {
		h.log.Warn("ws: missing JWT in connection")
		_ = conn.Close(StatusUnauthorized, "unauthorized")
		return
	}
	userID, expiresAt, err := authSvc.VerifySession(ctx, jwt)
	if err != nil {
		h.log.Warn("ws: invalid JWT in connection", "error", err)
		_ = conn.Close(StatusUnauthorized, "unauthorized")
		return
	}

	client := NewClient(fmt.Sprintf("ws-%d-%d", userID, time.Now().UnixNano()), userID)

	// Pumps MUST start before sendMonitorList. Building the snapshot hits the
	// database (List + tags + latestStatuses); if that ran first with the
	// client already in the hub, heartbeats would fill the send buffer while
	// nobody drained it and the snapshot could be dropped.
	//
	// Starting the pumps first means: pings keep idle proxies alive, a client
	// close is detected immediately, and heartbeats drain while the snapshot
	// is built. sendCritical then waits for a buffer slot instead of dropping
	// the frame.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer cancel()
		h.writePump(ctx, conn, client)
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		h.readPump(ctx, conn, client)
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		h.sessionPump(ctx, conn, client, authSvc, jwt, expiresAt)
	}()

	h.AddClient(client)
	h.log.Info("ws client connected", "client_id", client.ID, "user_id", userID)

	h.sendMonitorList(ctx, client)

	wg.Wait()

	h.RemoveClient(client)
	_ = conn.Close(websocket.StatusNormalClosure, "")
	h.log.Info("ws client disconnected", "client_id", client.ID, "user_id", userID)
}

// sessionPump binds an established connection to its JWT deadline and current
// principal state. Expiry closes at the signed deadline; account/access events
// trigger an immediate recheck, with periodic checks as a missed-event backstop.
func (h *Hub) sessionPump(
	ctx context.Context,
	conn *websocket.Conn,
	client *Client,
	authSvc *services.AuthService,
	token string,
	expiresAt time.Time,
) {
	expiry := time.NewTimer(time.Until(expiresAt))
	defer expiry.Stop()
	revalidate := time.NewTicker(sessionRevalidationInterval)
	defer revalidate.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			h.closeUnauthorized(conn, client, "session expired")
			return
		case <-revalidate.C:
		case <-client.sessionChanged:
		}

		if _, err := authSvc.VerifyToken(ctx, token); err != nil {
			h.log.Warn("ws: established session is no longer authorized", "client_id", client.ID, "user_id", client.UserID, "error", err)
			h.closeUnauthorized(conn, client, "unauthorized")
			return
		}
	}
}

func (h *Hub) closeUnauthorized(conn *websocket.Conn, client *Client, reason string) {
	client.closed.Store(true)
	_ = conn.Close(StatusUnauthorized, reason)
}

// writePump writes messages from the client's send channel to the WebSocket connection.
func (h *Hub) writePump(ctx context.Context, conn *websocket.Conn, client *Client) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-client.send:
			if !ok {
				// Channel closed.
				return
			}
			err := conn.Write(ctx, websocket.MessageText, msg)
			if err != nil {
				h.log.Error("ws: write error", "client_id", client.ID, "error", err)
				return
			}
		case <-ticker.C:
			// Send a ping to keep the connection alive.
			err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
			if err != nil {
				return
			}
		}
	}
}

// readPump reads messages from the WebSocket connection (e.g., client pong responses).
func (h *Hub) readPump(ctx context.Context, conn *websocket.Conn, client *Client) {
	defer client.closed.Store(true)

	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			// Connection closed or read error — exit.
			return
		}
		// We don't process inbound messages yet, but we consume them
		// to keep the connection alive.
	}
}

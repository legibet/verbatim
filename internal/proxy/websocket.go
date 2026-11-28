package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/legibet/verbatim/internal/config"
	"github.com/legibet/verbatim/internal/protocol"
	"github.com/legibet/verbatim/internal/route"
)

var (
	// errRetired closes a socket whose configuration was replaced or whose
	// gateway is shutting down, once it has no response in flight.
	errRetired = websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "gateway restarting or reconfigured"}
	// errShutdown cuts the sockets still open when the shutdown window ends.
	errShutdown = errors.New("gateway shut down")
)

// responsesSocket relays one downstream socket (docs/forwarding.md). Every
// response.create is routed like an HTTP request. The socket has one
// upstream socket at a time: it stays on it while that provider is among a
// create's candidates, and dials another only between responses. Each
// direction has its own writer, so a slow downstream read cannot block a
// client interrupt on its way upstream.
type responsesSocket struct {
	h       *Handler
	rt      *runtime
	r       *http.Request
	client  *websocket.Conn
	firstID string        // the upgrade's request id, given to the first log row
	wake    chan struct{} // notify the relay after delivering a terminal event

	// Owned by the relay goroutine.
	up       *websocket.Conn
	provider string        // the provider up is connected to
	upDone   chan struct{} // closed when up's reader exits
	upErr    error         // why it exited; read only after upDone closes

	// A stream_id is a FIFO lane. Different lanes' events may interleave.
	mu     sync.Mutex
	turns  map[string][]*socketTurn
	active int         // includes terminal messages still being written to the client
	timer  *time.Timer // upstream inactivity; runs while a response is in flight
}

// socketTurn is one forwarded create whose response has not ended.
type socketTurn struct {
	x     *exchange
	owned bool // the response's owner has been recorded
}

func newSocketClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true) // Connection: Upgrade needs HTTP/1.1.
	return &http.Client{
		Transport:     t,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (h *Handler) responsesSocket(w http.ResponseWriter, r *http.Request) {
	p := protocol.Lookup(protocol.Responses)
	if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, p, http.StatusNotFound, "unsupported_operation", r.Method+" "+r.URL.Path+" requires a WebSocket upgrade")
		return
	}
	rt := h.rt.Load()
	if !rt.authorized(r) {
		writeError(w, p, http.StatusUnauthorized, "unauthenticated", "missing or invalid API key")
		return
	}
	if h.draining.Load() {
		writeError(w, p, http.StatusServiceUnavailable, "gateway_draining", "gateway is shutting down")
		return
	}
	if rt.socketClient == nil {
		writeError(w, p, http.StatusUpgradeRequired, "unsupported_operation", "no Responses endpoint enables WebSocket")
		return
	}
	h.exchanges.Add(1)
	defer h.exchanges.Done()
	// Codex reads this header and does not upload a message above the limit.
	w.Header().Set("X-Codex-Websocket-Max-Message-Bytes", strconv.FormatInt(rt.cfg.Server.MaxBodyBytes, 10))
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover})
	if err != nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	client.SetReadLimit(rt.cfg.Server.MaxBodyBytes)
	ctx, cancel := context.WithCancelCause(h.socketContext)
	defer cancel(nil)
	s := responsesSocket{
		h: h, rt: rt, r: r.WithContext(ctx), client: client,
		firstID: w.Header().Get("X-Verbatim-Request-Id"),
		turns:   make(map[string][]*socketTurn),
		wake:    make(chan struct{}, 1),
		timer:   time.NewTimer(rt.cfg.Server.IdleTimeout.Std()),
	}
	s.timer.Stop()
	s.relay(ctx, cancel)
}

// Leave room for small control messages even when every request slot is taken.
const saturatedControlBytes = 8 << 10

type socketMessage struct {
	typ      websocket.MessageType
	data     []byte
	admitted bool // owns an inflight slot until handed to the relay
}

// A full read requires an inflight slot. At capacity, keep only enough text
// to recognize a control message or recover a stream ID for the error.
func (s *responsesSocket) readClient(ctx context.Context, disconnected context.CancelCauseFunc) <-chan socketMessage {
	out := make(chan socketMessage)
	go func() {
		for {
			typ, r, err := s.client.Reader(ctx)
			if err != nil {
				disconnected(err) // interrupt an upstream dial or write immediately
				return
			}
			m := socketMessage{typ: typ, admitted: s.h.acquireSlot(s.rt.cfg.Server.MaxInflight)}
			switch {
			case m.admitted:
				m.data, err = io.ReadAll(r)
			case typ == websocket.MessageText:
				m.data, err = io.ReadAll(io.LimitReader(r, saturatedControlBytes+1))
				if err == nil && len(m.data) > saturatedControlBytes {
					_, err = io.Copy(io.Discard, r)
				}
			default:
				_, err = io.Copy(io.Discard, r)
			}
			if err == nil {
				select {
				case out <- m:
					continue
				case <-ctx.Done():
				}
			}
			if m.admitted {
				s.h.inflight.Add(-1)
			}
			if err != nil {
				disconnected(err)
			}
			return
		}
	}()
	return out
}

func (s *responsesSocket) relay(ctx context.Context, cancel context.CancelCauseFunc) {
	client := s.readClient(ctx, cancel)
	defer s.timer.Stop()
	retired := s.rt.retired
	var err error
	for err == nil {
		if retired == nil {
			s.mu.Lock()
			drained := s.active == 0
			s.mu.Unlock()
			if drained {
				err = errRetired
				break
			}
		}
		select {
		case <-ctx.Done():
			err = context.Cause(ctx)
		case <-s.timer.C:
			err = errIdle
		case <-s.upDone:
			err = s.upErr
		case <-retired:
			retired = nil
		case <-s.wake:
		case m := <-client:
			err = s.fromClient(ctx, m)
		}
	}
	cause := context.Cause(ctx)
	clientGone := cause != nil && !errors.Is(cause, errShutdown)
	if cause != nil {
		err = cause
	}
	if s.up != nil {
		if clientGone {
			closePeer(s.up, err)
		} else {
			_ = s.up.CloseNow()
		}
	}
	if !clientGone {
		closePeer(s.client, err)
	}
	cancel(err)
	if s.upDone != nil {
		<-s.upDone // the upstream reader has finished its bookkeeping
	}
	for _, lane := range s.turns {
		for _, turn := range lane {
			s.rt.breakers.FinishProbe(turn.x.socketProbe, false)
			if !turn.x.committed {
				turn.x.releasePin()
			}
			if clientGone {
				turn.x.cancelled(err.Error())
			} else {
				turn.x.truncated(err.Error())
			}
			turn.x.record()
			s.h.inflight.Add(-1)
		}
	}
}

// closePeer passes a close frame on; any other end is an abrupt close.
func closePeer(peer *websocket.Conn, err error) {
	if ce, ok := errors.AsType[websocket.CloseError](err); ok {
		_ = peer.Close(ce.Code, ce.Reason)
	} else {
		_ = peer.CloseNow()
	}
}

func (s *responsesSocket) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.turns) == 0
}

func (s *responsesSocket) write(ctx context.Context, conn *websocket.Conn, typ websocket.MessageType, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, s.rt.cfg.Server.IdleTimeout.Std())
	defer cancel()
	return conn.Write(ctx, typ, data)
}

func (s *responsesSocket) replyError(ctx context.Context, status int, code, message, streamID string) error {
	return s.write(ctx, s.client, websocket.MessageText, protocol.ResponsesSocketError(status, code, message, streamID))
}

// newExchange starts the log row of one create.
func (s *responsesSocket) newExchange() *exchange {
	id := s.firstID
	if id == "" {
		id = newRequestID()
	}
	s.firstID = ""
	x := s.h.newExchange(s.rt, nil, s.r, id, protocol.Lookup(protocol.Responses), protocol.Create)
	x.row.Stream = true
	return x
}

func (s *responsesSocket) fromClient(ctx context.Context, m socketMessage) error {
	held := m.admitted // a forwarded create keeps its slot until its response ends
	defer func() {
		if held {
			s.h.inflight.Add(-1)
		}
	}()
	event := protocol.ReadResponsesEvent(m.data)
	create := m.typ == websocket.MessageText && event.Type == "response.create"
	if !m.admitted {
		if m.typ == websocket.MessageText && len(m.data) <= saturatedControlBytes && event.Type != "" && !create {
			s.mu.Lock()
			active := len(s.turns) > 0 && (event.StreamID == "" || len(s.turns[event.StreamID]) > 0)
			s.mu.Unlock()
			if active {
				return s.write(ctx, s.up, m.typ, m.data)
			}
		}
		x := s.newExchange()
		x.fail(http.StatusServiceUnavailable, "too_many_inflight", fmt.Sprintf("more than %d requests in flight", s.rt.cfg.Server.MaxInflight))
		x.record()
		return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, event.StreamID)
	}
	if !create {
		if s.up == nil {
			return s.replyError(ctx, http.StatusBadRequest, "invalid_request", "expected a response.create message", event.StreamID)
		}
		return s.write(ctx, s.up, m.typ, m.data)
	}

	x := s.newExchange()
	select {
	case <-s.rt.retired:
		x.fail(http.StatusServiceUnavailable, "gateway_draining", "open a new WebSocket for the next response")
		x.record()
		return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, event.StreamID)
	default:
	}
	body, ok := s.route(ctx, x, m.data)
	if !ok {
		x.record()
		if x.failure == nil {
			return nil // the client left during the dial; relay sees ctx next
		}
		return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, event.StreamID)
	}
	x.row.Status, x.forwarded = http.StatusOK, true
	s.mu.Lock()
	if len(s.turns) == 0 {
		s.timer.Reset(s.rt.cfg.Server.IdleTimeout.Std())
	}
	s.active++
	s.turns[event.StreamID] = append(s.turns[event.StreamID], &socketTurn{x: x})
	s.mu.Unlock()
	held = false
	return s.write(ctx, s.up, websocket.MessageText, body)
}

// route prepares a create for one target. Only handshakes fail over. The
// current connection stays alive until a replacement accepts the handshake.
func (s *responsesSocket) route(ctx context.Context, x *exchange, body []byte) ([]byte, bool) {
	connected := s.provider
	if connected != "" && !x.rt.breakers.WouldAdmit(config.EndpointName(connected, "responses")) {
		connected = ""
	}
	order := x.targets(body, true, connected)
	if len(order) == 0 {
		return nil, false
	}
	status, code, message := http.StatusBadGateway, "all_upstreams_open", "every candidate's circuit breaker is open"
	// Several model mappings can share an endpoint and thus the exact same
	// handshake. A failed dial rules out that endpoint for this create.
	dialed := make(map[string]bool)
	for _, c := range order {
		if dialed[c.Provider] {
			continue
		}
		endpoint := config.EndpointName(c.Provider, string(protocol.Responses))
		reuse := c.Provider == s.provider
		admitted, probe := x.rt.breakers.Admit(endpoint)
		if !admitted {
			x.routing.SkippedOpen = append(x.routing.SkippedOpen, c.Provider)
			continue
		}
		if !reuse && !s.idle() {
			x.verdict(endpoint, probe, false)
			status, code, message = http.StatusConflict, "socket_busy", "another upstream is required while responses are in flight"
			break
		}
		x.setTarget(c.TargetID)
		a := attemptJSON{Provider: c.Provider, UpstreamModel: c.Model}
		start := time.Now()
		edited, err := x.editBody(body, c.TargetID)
		if err != nil {
			// Deterministic for this target and not the provider's fault.
			a.Error = "build request: " + err.Error()
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, false)
			status, code, message = http.StatusBadGateway, "all_upstreams_failed", a.Error
			continue
		}
		if reuse {
			x.socketProbe = probe
			x.attempts = append(x.attempts, a)
			return edited, true
		}
		dialed[c.Provider] = true
		conn, resp, err := s.dial(ctx, x, c.TargetID)
		a.MS = time.Since(start).Milliseconds()
		if resp != nil {
			a.Status = resp.StatusCode
		}
		if err == nil {
			x.attempts = append(x.attempts, a)
			x.rt.breakers.Success(endpoint, probe)
			s.attach(ctx, conn, c.Provider)
			return edited, true
		}
		if cause := context.Cause(ctx); cause != nil {
			a.Error = cause.Error()
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, false)
			x.releasePin()
			if errors.Is(cause, errShutdown) {
				x.fail(http.StatusServiceUnavailable, "gateway_draining", cause.Error())
			} else {
				x.cancelled("client cancelled while connecting to " + c.Provider)
			}
			return nil, false
		}
		status, code, message = http.StatusBadGateway, "all_upstreams_failed", err.Error()
		a.Error = message
		if resp != nil && resp.Body != nil {
			b, _ := io.ReadAll(resp.Body) // Dial retains at most 1 KiB on failure.
			resp.Body.Close()
			a.Excerpt = excerpt(b, resp.Header, x.rt.cfg.Log.ErrorExcerptBytes)
			if resp.StatusCode >= 400 {
				status, code = resp.StatusCode, "upstream_handshake_failed"
				if len(b) > 0 {
					message = string(b)
				}
			}
		}
		x.attempts = append(x.attempts, a)
		x.verdict(endpoint, probe, resp == nil || counted(a.Status))
		// 426 means this endpoint has no WebSocket; another candidate may.
		if a.Status >= 400 && a.Status != http.StatusUpgradeRequired && !failover(a.Status, s.rt.cfg.Providers[c.Provider].FailoverOn) {
			break
		}
	}
	x.releasePin()
	x.fail(status, code, message)
	return nil, false
}

func (s *responsesSocket) dial(ctx context.Context, x *exchange, target route.TargetID) (*websocket.Conn, *http.Response, error) {
	req, err := x.upstreamRequest(nil, target)
	if err != nil {
		return nil, nil, err
	}
	for k := range req.Header {
		if strings.HasPrefix(k, "Sec-Websocket-") {
			delete(req.Header, k) // the two handshakes negotiate independently
		}
	}
	timeout := s.rt.cfg.Providers[target.Provider].Endpoints[string(protocol.Responses)].HeaderTimeout.Std()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return websocket.Dial(ctx, req.URL.String(), &websocket.DialOptions{
		HTTPClient: s.rt.socketClient, HTTPHeader: req.Header, CompressionMode: websocket.CompressionNoContextTakeover,
	})
}

// attach makes conn the socket's upstream, closing the one it replaces.
func (s *responsesSocket) attach(ctx context.Context, conn *websocket.Conn, provider string) {
	if s.up != nil {
		_ = s.up.CloseNow()
		<-s.upDone
	}
	conn.SetReadLimit(max(32<<20, s.rt.cfg.Server.MaxBodyBytes))
	done := make(chan struct{})
	s.up, s.provider, s.upDone = conn, provider, done
	go func() {
		defer close(done)
		s.upErr = s.forwardUpstream(ctx, conn)
	}()
}

func (s *responsesSocket) forwardUpstream(ctx context.Context, conn *websocket.Conn) error {
	for {
		// Not ctx: after the client disconnects, this reader must stay alive
		// for the upstream's reply to the close frame relay passes on. relay
		// closes the connection on every exit.
		typ, data, err := conn.Read(s.h.socketContext)
		if err != nil {
			return err
		}
		if err := s.fromUpstream(ctx, typ, data); err != nil {
			return err
		}
	}
}

// fromUpstream forwards one upstream message and accounts for it on the
// create at the head of its lane (docs/usage-and-pricing.md).
func (s *responsesSocket) fromUpstream(ctx context.Context, typ websocket.MessageType, data []byte) error {
	event := protocol.ReadResponsesEvent(data)
	s.mu.Lock()
	lane := s.turns[event.StreamID]
	if len(s.turns) > 0 {
		s.timer.Reset(s.rt.cfg.Server.IdleTimeout.Std())
	}
	s.mu.Unlock()
	if typ != websocket.MessageText || len(lane) == 0 || !event.BelongsToTurn() {
		return s.write(ctx, s.client, typ, data)
	}
	turn := lane[0]
	x := turn.x
	provider, model := *x.row.Provider, *x.row.UpstreamModel
	if !x.committed {
		x.committed = true
		x.row.TTFBMS = new(time.Since(x.start).Milliseconds())
		// A 101 only acknowledges the transport. The first response event
		// tells us whether the upstream accepted the create.
		if event.Failed {
			x.releasePin()
		} else {
			t := route.TargetID{Provider: provider, Model: model}
			if x.routing.Owner != nil && x.row.AffinityKey != nil {
				if x.h.pins.RefreshMatching(x.pin.key, t) {
					x.routing.Pin.State, x.routing.Pin.Target = pinHit, target(t)
				}
			} else {
				x.commitPin(t)
			}
		}
	}
	// The client may continue from the id the moment it reads it, so the
	// owner is recorded before the event is forwarded (docs/affinity.md).
	if !turn.owned && event.ResponseID != "" {
		if err := s.h.store.RecordOwner(event.ResponseID, provider, model); err != nil {
			slog.Warn("response ownership not recorded", "request_id", x.row.RequestID, "err", err)
		} else {
			turn.owned = true
		}
	}
	if event.Usage.Raw != nil {
		x.setUsage(event.Usage, model)
	}
	if !event.Terminal {
		return s.write(ctx, s.client, typ, data)
	}

	s.rt.breakers.FinishProbe(x.socketProbe, !event.Failed)
	x.row.Outcome = outcomeCompleted
	if event.Failed {
		x.row.Outcome = outcomeErrorEvent
		if event.Status >= 400 {
			x.row.Status = event.Status
		}
		if event.Error != "" {
			x.row.Error = new(event.Error[:min(len(event.Error), x.rt.cfg.Log.ErrorExcerptBytes)])
		}
	}
	s.mu.Lock()
	if lane = s.turns[event.StreamID]; len(lane) == 1 {
		delete(s.turns, event.StreamID)
	} else {
		s.turns[event.StreamID] = lane[1:]
	}
	if len(s.turns) == 0 {
		s.timer.Stop()
	}
	s.mu.Unlock()
	s.h.inflight.Add(-1)
	err := s.write(ctx, s.client, typ, data)
	if err != nil {
		if errors.Is(context.Cause(ctx), errShutdown) {
			x.truncated(errShutdown.Error())
		} else {
			x.cancelled(err.Error())
		}
	}
	x.record()
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return err
}

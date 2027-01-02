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
	mu       sync.Mutex
	awaiting *firstEventGate // non-nil while an idle reused create awaits its first turn event
	turns    map[string][]*socketTurn
	active   int         // includes terminal messages still being written to the client
	timer    *time.Timer // upstream inactivity; runs while a committed response is in flight
}

// socketTurn is one forwarded create whose response has not ended.
type socketTurn struct {
	x     *exchange
	owned bool // the response's owner has been recorded
}

// firstEventGate hands the first turn event of an idle reused create from
// forwardUpstream back to the relay goroutine before reading any further frame.
type firstEventGate struct {
	streamID string
	ch       chan socketEvent
	abandon  chan struct{}
}

type socketEvent struct {
	typ   websocket.MessageType
	data  []byte
	event protocol.ResponsesEvent
	ack   chan struct{} // closed by the relay once forwardUpstream may continue
}

// clientWriteError marks a write failure to s.client so an upstream reader
// exiting on a dead client is not mistaken for an upstream failure.
type clientWriteError struct{ err error }

func (e clientWriteError) Error() string { return e.err.Error() }
func (e clientWriteError) Unwrap() error { return e.err }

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
			err = s.handleUpstreamDone()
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
	_, clientWriteErr := errors.AsType[clientWriteError](err)
	for _, lane := range s.turns {
		for _, turn := range lane {
			if !turn.x.committed {
				if last := len(turn.x.attempts) - 1; last >= 0 {
					turn.x.attempts[last].MS = time.Since(turn.x.start).Milliseconds()
					turn.x.attempts[last].Error = err.Error()
				}
				endpoint := config.EndpointName(*turn.x.row.Provider, string(protocol.Responses))
				turn.x.verdict(endpoint, turn.x.socketProbe, !clientGone && !clientWriteErr && !errors.Is(err, errShutdown))
				turn.x.socketProbe = nil
				turn.x.releasePin()
			}
			if clientGone || clientWriteErr {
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
	select {
	case <-s.upDone:
		if err := s.handleUpstreamDone(); err != nil {
			return err
		}
	default:
	}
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

	connected := s.provider
	if connected != "" && !x.rt.breakers.WouldAdmit(config.EndpointName(connected, string(protocol.Responses))) {
		connected = ""
	}
	order := x.targets(m.data, true, connected)
	if len(order) == 0 {
		x.record()
		return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, event.StreamID)
	}

	var err error
	var keepSlot bool
	if s.idle() {
		err, keepSlot = s.createIdle(ctx, x, m.data, event.StreamID, order)
	} else {
		err, keepSlot = s.createBusy(ctx, x, m.data, event.StreamID, order)
	}
	if keepSlot {
		held = false
	}
	return err
}

// createIdle runs the full attempt loop (dial + send create + await first turn
// event) for a create on a socket with no other turn in flight (docs/routing.md).
// An existing upstream connection stays alive until a replacement commits.
func (s *responsesSocket) createIdle(ctx context.Context, x *exchange, body []byte, streamID string, order []route.Candidate) (error, bool) {
	status, code, message := http.StatusBadGateway, "all_upstreams_open", "every candidate's circuit breaker is open"
	var lastEvent *socketEvent
	// Several model mappings can share an endpoint and thus the exact same
	// handshake. A failed dial rules out that endpoint for this create.
	dialFailed := make(map[string]bool)
	var reusedFailed bool
	for _, c := range order {
		if dialFailed[c.Provider] {
			continue
		}
		endpoint := config.EndpointName(c.Provider, string(protocol.Responses))
		admitted, probe := x.rt.breakers.Admit(endpoint)
		if !admitted {
			x.routing.SkippedOpen = append(x.routing.SkippedOpen, c.Provider)
			continue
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
			lastEvent = nil
			status, code, message = http.StatusBadGateway, "all_upstreams_failed", a.Error
			continue
		}

		// If the attached upstream already exited (e.g. closed right after a
		// failover error event), detach it so a later candidate dials fresh,
		// while preserving any client write failure.
		select {
		case <-s.upDone:
			if err := s.handleUpstreamDone(); err != nil {
				if aborted, rerr := s.abortIdleAttempt(ctx, x, c.Provider, endpoint, probe, a, err); aborted {
					return rerr, false
				}
				return err, false
			}
		default:
		}
		// Never reuse an upstream socket twice in one create after it returned
		// a failover error: many servers close the socket right after the error.
		reuse := c.Provider == s.provider && !reusedFailed
		var trial *websocket.Conn
		if !reuse {
			conn, resp, err := s.dial(ctx, x, c.TargetID)
			if err != nil {
				a.MS = time.Since(start).Milliseconds()
				var respBody []byte
				if resp != nil {
					a.Status = resp.StatusCode
					if resp.Body != nil {
						respBody, _ = io.ReadAll(resp.Body) // Dial retains at most 1 KiB on failure.
						resp.Body.Close()
					}
				}
				if aborted, rerr := s.abortIdleAttempt(ctx, x, c.Provider, endpoint, probe, a, nil); aborted {
					return rerr, false
				}
				dialFailed[c.Provider] = true
				lastEvent = nil
				status, code, message = http.StatusBadGateway, "all_upstreams_failed", err.Error()
				if resp != nil {
					a.Excerpt = excerpt(respBody, resp.Header, x.rt.cfg.Log.ErrorExcerptBytes)
					if resp.StatusCode >= 400 {
						status, code = resp.StatusCode, "upstream_handshake_failed"
						if len(respBody) > 0 {
							message = string(respBody)
						}
					}
				}
				if a.Status < 400 {
					a.Error = message
				}
				x.attempts = append(x.attempts, a)
				x.verdict(endpoint, probe, resp == nil || counted(a.Status))
				warnSocketRefused(c.Provider, c.Model, a.Status, x.row.RequestID)
				// 426 means this endpoint has no WebSocket; another candidate may.
				if a.Status >= 400 && a.Status != http.StatusUpgradeRequired && !failover(a.Status, s.rt.cfg.Providers[c.Provider].FailoverOn) {
					break
				}
				continue
			}
			conn.SetReadLimit(max(32<<20, s.rt.cfg.Server.MaxBodyBytes))
			trial = conn
		}

		timeout := s.rt.cfg.Providers[c.Provider].Endpoints[string(protocol.Responses)].HeaderTimeout.Std()
		var fe socketEvent
		var waitErr error
		if reuse {
			fe, waitErr = s.awaitReusedFirstEvent(ctx, edited, streamID, timeout)
		} else {
			fe, waitErr = s.awaitTrialFirstEvent(ctx, trial, edited, streamID, timeout)
		}
		a.MS = time.Since(start).Milliseconds()

		if waitErr != nil {
			if trial != nil {
				_ = trial.CloseNow()
			}
			if aborted, rerr := s.abortIdleAttempt(ctx, x, c.Provider, endpoint, probe, a, waitErr); aborted {
				return rerr, false
			}
			lastEvent = nil
			a.Error = waitErr.Error()
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, true)
			status, code, message = http.StatusBadGateway, "all_upstreams_failed", a.Error
			continue
		}

		if fe.event.Failed && failover(fe.event.Status, s.rt.cfg.Providers[c.Provider].FailoverOn) {
			a.Status = fe.event.Status
			a.Excerpt = excerpt(fe.data, nil, x.rt.cfg.Log.ErrorExcerptBytes)
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, counted(fe.event.Status))
			warnSocketRefused(c.Provider, c.Model, fe.event.Status, x.row.RequestID)
			if trial != nil {
				_ = trial.CloseNow()
			} else if fe.ack != nil {
				reusedFailed = true
				close(fe.ack)
			}
			ev := fe
			ev.ack = nil
			lastEvent = &ev
			continue
		}

		a.Status = http.StatusOK
		if fe.event.Failed && fe.event.Status >= 400 {
			a.Status = fe.event.Status
		}
		x.attempts = append(x.attempts, a)
		return s.commitIdleFirstEvent(ctx, x, c, endpoint, probe, streamID, trial, fe)
	}

	x.releasePin()
	if lastEvent != nil {
		return s.returnLastEvent(ctx, x, *lastEvent), false
	}
	x.fail(status, code, message)
	x.record()
	return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, streamID), false
}

// createBusy forwards a create on an already-busy upstream socket without
// switching providers (docs/routing.md).
func (s *responsesSocket) createBusy(ctx context.Context, x *exchange, body []byte, streamID string, order []route.Candidate) (error, bool) {
	status, code, message := http.StatusBadGateway, "all_upstreams_open", "every candidate's circuit breaker is open"
	for _, c := range order {
		endpoint := config.EndpointName(c.Provider, string(protocol.Responses))
		admitted, probe := x.rt.breakers.Admit(endpoint)
		if !admitted {
			x.routing.SkippedOpen = append(x.routing.SkippedOpen, c.Provider)
			continue
		}
		if c.Provider != s.provider {
			x.verdict(endpoint, probe, false)
			status, code, message = http.StatusConflict, "socket_busy", "another upstream is required while responses are in flight"
			break
		}
		x.setTarget(c.TargetID)
		a := attemptJSON{Provider: c.Provider, UpstreamModel: c.Model}
		edited, err := x.editBody(body, c.TargetID)
		if err != nil {
			a.Error = "build request: " + err.Error()
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, false)
			status, code, message = http.StatusBadGateway, "all_upstreams_failed", a.Error
			continue
		}
		x.socketProbe = probe
		x.attempts = append(x.attempts, a)
		x.row.Status, x.forwarded = http.StatusOK, true
		s.mu.Lock()
		if len(s.turns) == 0 {
			s.timer.Reset(s.rt.cfg.Server.IdleTimeout.Std())
		}
		s.active++
		s.turns[streamID] = append(s.turns[streamID], &socketTurn{x: x})
		s.mu.Unlock()
		return s.write(ctx, s.up, websocket.MessageText, edited), true
	}
	x.releasePin()
	x.fail(status, code, message)
	x.record()
	return s.replyError(ctx, x.row.Status, x.failure.code, x.failure.message, streamID), false
}

func (s *responsesSocket) abortIdleAttempt(
	ctx context.Context, x *exchange, provider, endpoint string,
	probe *route.Probe, a attemptJSON, waitErr error,
) (bool, error) {
	if cause := context.Cause(ctx); cause != nil {
		a.Error = cause.Error()
		x.attempts = append(x.attempts, a)
		x.verdict(endpoint, probe, false)
		x.releasePin()
		if errors.Is(cause, errShutdown) {
			x.fail(http.StatusServiceUnavailable, "gateway_draining", cause.Error())
		} else {
			x.cancelled("client cancelled while waiting for " + provider)
		}
		x.record()
		return true, nil
	}
	if ce, ok := errors.AsType[clientWriteError](waitErr); ok {
		a.Error = ce.Error()
		x.attempts = append(x.attempts, a)
		x.verdict(endpoint, probe, false)
		x.releasePin()
		x.cancelled("client went away: " + ce.Error())
		x.record()
		return true, ce.err
	}
	return false, nil
}

func (s *responsesSocket) awaitTrialFirstEvent(
	ctx context.Context, conn *websocket.Conn, edited []byte, streamID string, timeout time.Duration,
) (socketEvent, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := conn.Write(waitCtx, websocket.MessageText, edited); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return socketEvent{}, cause
		}
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return socketEvent{}, errors.New("no event within header_timeout")
		}
		return socketEvent{}, fmt.Errorf("write create: %w", err)
	}
	for {
		typ, data, err := conn.Read(waitCtx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return socketEvent{}, cause
			}
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return socketEvent{}, errors.New("no event within header_timeout")
			}
			return socketEvent{}, fmt.Errorf("closed before first event: %w", err)
		}
		event := protocol.ReadResponsesEvent(data)
		if typ != websocket.MessageText || !matchesFirstEvent(event, streamID) {
			if werr := s.write(ctx, s.client, typ, data); werr != nil {
				return socketEvent{}, clientWriteError{werr}
			}
			continue
		}
		return socketEvent{typ: typ, data: data, event: event}, nil
	}
}

func (s *responsesSocket) awaitReusedFirstEvent(
	ctx context.Context, edited []byte, streamID string, timeout time.Duration,
) (socketEvent, error) {
	gate := &firstEventGate{
		streamID: streamID,
		ch:       make(chan socketEvent),
		abandon:  make(chan struct{}),
	}
	s.mu.Lock()
	s.awaiting = gate
	s.mu.Unlock()
	clearGate := func() {
		s.mu.Lock()
		if s.awaiting == gate {
			s.awaiting = nil
		}
		s.mu.Unlock()
		close(gate.abandon)
	}
	defer func() {
		s.mu.Lock()
		if s.awaiting == gate {
			s.awaiting = nil
		}
		s.mu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	wctx, wcancel := context.WithTimeout(ctx, timeout)
	werr := s.up.Write(wctx, websocket.MessageText, edited)
	wcancel()
	if werr != nil {
		clearGate()
		if cause := context.Cause(ctx); cause != nil {
			return socketEvent{}, cause
		}
		if upErr := s.detach(); upErr != nil {
			if _, ok := errors.AsType[clientWriteError](upErr); ok {
				return socketEvent{}, upErr
			}
		}
		if errors.Is(werr, context.DeadlineExceeded) {
			return socketEvent{}, errors.New("no event within header_timeout")
		}
		return socketEvent{}, fmt.Errorf("write create: %w", werr)
	}

	select {
	case fe := <-gate.ch:
		return fe, nil
	case <-s.upDone:
		clearGate()
		upErr := s.upErr
		s.up, s.provider, s.upDone, s.upErr = nil, "", nil, nil
		if _, ok := errors.AsType[clientWriteError](upErr); ok {
			return socketEvent{}, upErr
		}
		return socketEvent{}, fmt.Errorf("closed before first event: %w", upErr)
	case <-timer.C:
		clearGate()
		if upErr := s.detach(); upErr != nil {
			if _, ok := errors.AsType[clientWriteError](upErr); ok {
				return socketEvent{}, upErr
			}
		}
		return socketEvent{}, errors.New("no event within header_timeout")
	case <-ctx.Done():
		clearGate()
		return socketEvent{}, context.Cause(ctx)
	}
}

func (s *responsesSocket) commitIdleFirstEvent(
	ctx context.Context, x *exchange, c route.Candidate, endpoint string,
	probe *route.Probe, streamID string, trial *websocket.Conn, fe socketEvent,
) (error, bool) {
	if fe.ack != nil {
		defer close(fe.ack)
	}
	if trial != nil {
		// Stop the previous upstream before forwarding the replacement's first
		// event so final frames from the old connection cannot overtake it.
		_ = s.detach()
	}
	x.committed, x.forwarded = true, true
	x.row.Status = http.StatusOK
	x.row.TTFBMS = new(time.Since(x.start).Milliseconds())
	x.rt.breakers.Success(endpoint, probe)
	x.commitSocketPin(c.TargetID)
	owned := s.recordOwner(x, fe.event.ResponseID, c.Provider, c.Model)
	if fe.event.Usage.Raw != nil {
		x.setUsage(fe.event.Usage, c.Model)
	}
	if fe.event.Terminal {
		x.finishSocketEvent(fe.event)
	}
	if err := s.write(ctx, s.client, fe.typ, fe.data); err != nil {
		if trial != nil {
			_ = trial.CloseNow()
		}
		x.failSocketWrite(ctx, err)
		x.record()
		return err, false
	}
	if fe.event.Terminal {
		x.record()
		if trial != nil {
			s.attach(ctx, trial, c.Provider)
		}
		return nil, false
	}
	s.mu.Lock()
	s.timer.Reset(s.rt.cfg.Server.IdleTimeout.Std())
	s.active++
	s.turns[streamID] = append(s.turns[streamID], &socketTurn{x: x, owned: owned})
	s.mu.Unlock()
	if trial != nil {
		s.attach(ctx, trial, c.Provider)
	}
	return nil, true
}

func (s *responsesSocket) returnLastEvent(ctx context.Context, x *exchange, fe socketEvent) error {
	x.committed, x.forwarded = true, true
	x.row.Status = http.StatusOK
	x.row.TTFBMS = new(time.Since(x.start).Milliseconds())
	s.recordOwner(x, fe.event.ResponseID, *x.row.Provider, *x.row.UpstreamModel)
	if fe.event.Usage.Raw != nil {
		x.setUsage(fe.event.Usage, *x.row.UpstreamModel)
	}
	x.finishSocketEvent(fe.event)
	err := s.write(ctx, s.client, fe.typ, fe.data)
	if err != nil {
		x.failSocketWrite(ctx, err)
	}
	x.record()
	return err
}

// recordOwner persists response.id ownership before forwarding the event
// carrying it (docs/affinity.md). It reports whether ownership was recorded.
func (s *responsesSocket) recordOwner(x *exchange, responseID, provider, model string) bool {
	if responseID == "" {
		return false
	}
	if err := s.h.store.RecordOwner(responseID, provider, model); err != nil {
		slog.Warn("response ownership not recorded", "request_id", x.row.RequestID, "err", err)
		return false
	}
	return true
}

// failSocketWrite logs a failed write to the client: cut by shutdown, or the
// client went away.
func (x *exchange) failSocketWrite(ctx context.Context, err error) {
	if errors.Is(context.Cause(ctx), errShutdown) {
		x.truncated(errShutdown.Error())
	} else {
		x.cancelled(err.Error())
	}
}

func warnSocketRefused(provider, upstreamModel string, status int, requestID string) {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		slog.Warn("upstream refused the request; check the provider's key, base_url and model name",
			"provider", provider, "upstream_model", upstreamModel, "status", status, "request_id", requestID)
	}
}

func (x *exchange) commitSocketPin(t route.TargetID) {
	if x.routing.Owner != nil && x.row.AffinityKey != nil {
		if x.h.pins.RefreshMatching(x.pin.key, t) {
			x.routing.Pin.State, x.routing.Pin.Target = pinHit, target(t)
		}
		return
	}
	x.commitPin(t)
}

func (x *exchange) finishSocketEvent(event protocol.ResponsesEvent) {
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

// matchesFirstEvent reports whether an upstream event is the first turn event
// for an idle create on streamID. Non-error events require an exact stream_id
// match so a subsequent terminal event lands in the same lane; error events
// are always terminal and may omit stream_id.
func matchesFirstEvent(event protocol.ResponsesEvent, streamID string) bool {
	if !event.BelongsToTurn() {
		return false
	}
	return event.StreamID == streamID || (event.Type == "error" && event.StreamID == "")
}

// handleUpstreamDone inspects a closed s.upDone. When no turn is active and
// the upstream did not exit on a client write failure, it detaches the dead
// upstream and returns nil so the client socket stays open; otherwise it
// returns the exit error to tear down the relay.
func (s *responsesSocket) handleUpstreamDone() error {
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if _, clientWriteErr := errors.AsType[clientWriteError](s.upErr); active > 0 || clientWriteErr {
		return s.upErr
	}
	if s.up != nil {
		_ = s.up.CloseNow()
	}
	s.up, s.provider, s.upDone, s.upErr = nil, "", nil, nil
	return nil
}

// detach closes the current upstream connection, waits for its reader to exit,
// and returns the reader's exit error.
func (s *responsesSocket) detach() error {
	if s.up == nil {
		return nil
	}
	_ = s.up.CloseNow()
	<-s.upDone
	err := s.upErr
	s.up, s.provider, s.upDone, s.upErr = nil, "", nil, nil
	return err
}

// attach installs a detached connection (whose read limit is already set) as
// the socket's upstream and starts its reader.
func (s *responsesSocket) attach(ctx context.Context, conn *websocket.Conn, provider string) {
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
	streamID := event.StreamID
	s.mu.Lock()
	gate := s.awaiting
	if event.Type == "error" && streamID == "" && len(s.turns) == 1 {
		// An error event may omit stream_id; it then ends the only lane in flight.
		for streamID = range s.turns {
		}
	}
	lane := s.turns[streamID]
	if len(s.turns) > 0 {
		s.timer.Reset(s.rt.cfg.Server.IdleTimeout.Std())
	}
	s.mu.Unlock()
	if gate != nil && typ == websocket.MessageText && matchesFirstEvent(event, gate.streamID) {
		ack := make(chan struct{})
		fe := socketEvent{typ: typ, data: data, event: event, ack: ack}
		select {
		case gate.ch <- fe:
			<-ack
			return nil
		case <-gate.abandon:
			return nil
		}
	}
	if typ != websocket.MessageText || len(lane) == 0 || !event.BelongsToTurn() {
		if err := s.write(ctx, s.client, typ, data); err != nil {
			return clientWriteError{err}
		}
		return nil
	}
	turn := lane[0]
	x := turn.x
	provider, model := *x.row.Provider, *x.row.UpstreamModel
	failoverEvent := event.Failed && failover(event.Status, s.rt.cfg.Providers[provider].FailoverOn)
	if !x.committed {
		x.committed = true
		ttfb := time.Since(x.start).Milliseconds()
		x.row.TTFBMS = &ttfb
		endpoint := config.EndpointName(provider, string(protocol.Responses))
		if last := len(x.attempts) - 1; last >= 0 {
			x.attempts[last].MS = ttfb
			if event.Failed && event.Status >= 400 {
				x.attempts[last].Status = event.Status
			} else {
				x.attempts[last].Status = http.StatusOK
			}
			if event.Failed {
				x.attempts[last].Excerpt = excerpt(data, nil, x.rt.cfg.Log.ErrorExcerptBytes)
			}
		}
		if failoverEvent {
			x.verdict(endpoint, x.socketProbe, counted(event.Status))
			x.socketProbe = nil
			x.releasePin()
			warnSocketRefused(provider, model, event.Status, x.row.RequestID)
		} else {
			x.rt.breakers.Success(endpoint, x.socketProbe)
			x.socketProbe = nil
			x.commitSocketPin(route.TargetID{Provider: provider, Model: model})
		}
	}
	// The client may continue from the id the moment it reads it, so the
	// owner is recorded before the event is forwarded (docs/affinity.md).
	if !turn.owned {
		turn.owned = s.recordOwner(x, event.ResponseID, provider, model)
	}
	if event.Usage.Raw != nil {
		x.setUsage(event.Usage, model)
	}
	if !event.Terminal {
		if err := s.write(ctx, s.client, typ, data); err != nil {
			return clientWriteError{err}
		}
		return nil
	}

	x.finishSocketEvent(event)
	s.mu.Lock()
	if lane = s.turns[streamID]; len(lane) == 1 {
		delete(s.turns, streamID)
	} else {
		s.turns[streamID] = lane[1:]
	}
	if len(s.turns) == 0 {
		s.timer.Stop()
	}
	s.mu.Unlock()
	s.h.inflight.Add(-1)
	err := s.write(ctx, s.client, typ, data)
	if err != nil {
		x.failSocketWrite(ctx, err)
	}
	x.record()
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if err != nil {
		return clientWriteError{err}
	}
	return nil
}

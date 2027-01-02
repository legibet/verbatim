package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/sjson"

	"github.com/legibet/verbatim/internal/affinity"
	"github.com/legibet/verbatim/internal/config"
	"github.com/legibet/verbatim/internal/models"
	"github.com/legibet/verbatim/internal/pricing"
	"github.com/legibet/verbatim/internal/protocol"
	"github.com/legibet/verbatim/internal/route"
	"github.com/legibet/verbatim/internal/store"
)

const (
	// maxErrorBody bounds the body kept from a failed attempt (docs/routing.md).
	maxErrorBody = 1 << 20
	// bodyReadProbeBytes is read before pre-sizing a large known-length request
	// body so spoofed or aborted Content-Length headers cannot force a large allocation.
	bodyReadProbeBytes = 64 << 10
	// statusClientClosed is logged when the client went away before any
	// response was written to it (the nginx convention); nothing is sent.
	statusClientClosed = 499
)

// Log row outcomes (docs/usage-and-pricing.md).
const (
	outcomeCompleted       = "completed"
	outcomeErrorEvent      = "upstream_error_event"
	outcomeTruncated       = "truncated"
	outcomeClientCancelled = "client_cancelled"
	outcomeGatewayError    = "gateway_error"
)

// Pin states recorded in routing_json.
const (
	pinNone     = "none"
	pinHit      = "hit"
	pinReserved = "reserved"
	pinMoved    = "moved"
)

// exchange is one forwarded request: the attempt loop's state and the log
// row it fills in.
type exchange struct {
	h     *Handler
	rt    *runtime
	w     http.ResponseWriter
	r     *http.Request
	proto protocol.Protocol
	op    protocol.Operation
	start time.Time

	pin         pinRef
	socketProbe *route.Probe // completes a half-open attempt on a reused socket
	committed   bool         // status and headers have been written to the client
	forwarded   bool         // the last attempt's response is what the client got
	abort       bool         // abort the client connection once the row is recorded

	row      store.Request
	routing  routingJSON
	attempts []attemptJSON
	failure  *gatewayError // rendered as HTTP or a WebSocket error event
}

type gatewayError struct{ code, message string }

// pinRef is the pin this request looked up or reserved.
type pinRef struct {
	key      affinity.PinKey
	target   route.TargetID // the pinned target at selection time
	has      bool
	reserved bool // this request created the pin
}

type targetJSON struct {
	Provider      string `json:"provider"`
	UpstreamModel string `json:"upstream_model"`
}

type candidateJSON struct {
	Provider      string `json:"provider"`
	UpstreamModel string `json:"upstream_model"`
	Priority      int    `json:"priority"`
	Weight        int    `json:"weight"`
}

type ownerJSON struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	UpstreamModel string `json:"upstream_model"`
}

type pinJSON struct {
	State  string      `json:"state"`
	Source string      `json:"source,omitempty"` // what produced the affinity key
	Target *targetJSON `json:"target"`           // the pinned target at selection time
}

// routingJSON is the log's explanation of how the request was routed.
type routingJSON struct {
	Route       string          `json:"route"`
	Candidates  []candidateJSON `json:"candidates"`
	Order       []targetJSON    `json:"order"`
	Owner       *ownerJSON      `json:"owner"`
	Pin         pinJSON         `json:"pin"`
	SkippedOpen []string        `json:"skipped_open"`
}

// attemptJSON is one entry of attempt_log.
type attemptJSON struct {
	Provider      string `json:"provider"`
	UpstreamModel string `json:"upstream_model"`
	Status        int    `json:"status,omitempty"`
	Error         string `json:"error,omitempty"`
	MS            int64  `json:"ms"`
	Excerpt       string `json:"excerpt,omitempty"`
}

func target(t route.TargetID) *targetJSON {
	return &targetJSON{Provider: t.Provider, UpstreamModel: t.Model}
}

func newRequestID() string { return strings.ToLower(rand.Text()) }

// forward handles one protocol request end to end and records its log row.
// Requests that fail client authentication are answered but not logged, so
// that unauthenticated clients cannot write to the database.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, id string, p protocol.Protocol, op protocol.Operation) {
	rt := h.rt.Load()
	if !rt.authorized(r) {
		writeError(w, p, http.StatusUnauthorized, "unauthenticated", "missing or invalid API key")
		return
	}
	h.exchanges.Add(1)
	defer h.exchanges.Done()
	x := h.newExchange(rt, w, r, id, p, op)
	x.run()
	x.record()
	if x.abort {
		// Don't let an SDK mistake a truncated response for success.
		panic(http.ErrAbortHandler)
	}
}

func (h *Handler) newExchange(rt *runtime, w http.ResponseWriter, r *http.Request, id string, p protocol.Protocol, op protocol.Operation) *exchange {
	start := time.Now()
	return &exchange{
		h: h, rt: rt, w: w, r: r, proto: p, op: op, start: start,
		row: store.Request{TS: start, RequestID: id, Protocol: string(p.ID()), Operation: string(op)},
		routing: routingJSON{
			Candidates:  []candidateJSON{},
			Order:       []targetJSON{},
			Pin:         pinJSON{State: pinNone},
			SkippedOpen: []string{},
		},
		attempts: []attemptJSON{},
	}
}

func (x *exchange) run() {
	rt := x.rt
	if x.r.ContentLength > rt.cfg.Server.MaxBodyBytes {
		x.fail(http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body exceeds %d bytes", rt.cfg.Server.MaxBodyBytes))
		return
	}
	if limit := rt.cfg.Server.MaxInflight; !x.h.acquireSlot(limit) {
		x.fail(http.StatusServiceUnavailable, "too_many_inflight", fmt.Sprintf("more than %d requests in flight", limit))
		return
	}
	defer x.h.inflight.Add(-1)

	body, err := readRequestBody(x.w, x.r, rt.cfg.Server.MaxBodyBytes)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			x.fail(http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body exceeds %d bytes", rt.cfg.Server.MaxBodyBytes))
			return
		}
		x.cancelled(fmt.Sprintf("read request body: %v", err))
		return
	}
	x.row.Stream = x.proto.Stream(x.r.URL.Path, body, x.r.Header.Get("Content-Type"))
	if order := x.targets(body, false, ""); len(order) > 0 {
		x.attemptAll(body, order)
	}
}

// readRequestBody reads r.Body up to limit bytes through http.MaxBytesReader,
// pre-sizing the buffer when Content-Length is known. For declared lengths
// above bodyReadProbeBytes, it probes the first 64 KiB before allocating the
// full buffer so spoofed or aborted headers cannot force a large allocation.
func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, limit)
	if r.ContentLength <= 0 || r.ContentLength > limit {
		return io.ReadAll(limited)
	}

	var buf []byte
	if r.ContentLength <= bodyReadProbeBytes {
		buf = make([]byte, 0, r.ContentLength+1)
	} else {
		probe := make([]byte, 0, bodyReadProbeBytes)
		for len(probe) < bodyReadProbeBytes {
			n, err := limited.Read(probe[len(probe):cap(probe)])
			probe = probe[:len(probe)+n]
			if err != nil {
				if errors.Is(err, io.EOF) {
					return probe, nil
				}
				return probe, err
			}
		}
		buf = make([]byte, len(probe), r.ContentLength+1)
		copy(buf, probe)
	}

	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := limited.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf, err
		}
	}
}

func (x *exchange) targets(body []byte, websocket bool, connected string) []route.Candidate {
	routeName, cands := x.matchCandidates(body, websocket)
	if len(cands) == 0 {
		return nil
	}
	order := x.order(body, routeName, cands, websocket, connected)
	for _, c := range order {
		x.routing.Order = append(x.routing.Order, *target(c.TargetID))
	}
	return order
}

func (x *exchange) matchCandidates(body []byte, websocket bool) (string, []route.Candidate) {
	model, err := x.proto.Model(x.r.URL.Path, body, x.r.Header.Get("Content-Type"))
	if err != nil {
		x.fail(http.StatusBadRequest, "no_model", err.Error())
		return "", nil
	}
	x.row.ClientModel = model
	var routeName string
	var cands []route.Candidate
	var ok bool
	if websocket {
		routeName, cands, ok = x.rt.routes.MatchWebsocket(model)
	} else {
		routeName, cands, ok = x.rt.routes.Match(x.proto.ID(), model)
	}
	if !ok {
		x.fail(http.StatusNotFound, "no_route", fmt.Sprintf("no route serves model %q over the %s protocol", model, x.proto.ID()))
		return "", nil
	}
	x.row.Route = &routeName
	x.routing.Route = routeName
	for _, c := range cands {
		x.routing.Candidates = append(x.routing.Candidates, candidateJSON{c.Provider, c.Model, c.Priority, c.Weight})
	}

	return routeName, cands
}

// order resolves ownership and affinity before dispatch.
func (x *exchange) order(body []byte, routeName string, cands []route.Candidate, websocket bool, connected string) []route.Candidate {
	model := x.row.ClientModel
	key, source, hasKey := x.rt.rules.Key(x.proto, model, x.r.Header, body)
	if hasKey {
		x.pin.key = affinity.PinKey{Protocol: x.proto.ID(), Key: key, Model: model}
		x.row.AffinityKey = &key
		x.routing.Pin.Source = source
	}
	if id, ok := x.proto.ContinuationRef(body); ok {
		owner, found := x.ownerCandidate(id, cands, websocket)
		if !found {
			return nil
		}
		return []route.Candidate{owner}
	}

	// Prefer the already-connected provider before reserving a pin. Reuse
	// preserves the round-robin turn for the next request needing a dial.
	order := x.rt.routes.ConnectionOrder(routeName, x.proto.ID(), cands, connected)
	if !hasKey {
		return order
	}
	if x.op.Auxiliary() {
		// count_tokens and search follow a pin but never create one
		// (docs/affinity.md).
		x.pin.target, x.pin.has = x.h.pins.Get(x.pin.key)
	} else {
		// Reserving before the first attempt makes concurrent first requests
		// of a session agree on one target (docs/affinity.md). The reserved
		// target is the one about to be tried: the first its breaker would
		// admit, since the others are skipped at dispatch.
		i := slices.IndexFunc(order, func(c route.Candidate) bool {
			return x.rt.breakers.WouldAdmit(config.EndpointName(c.Provider, string(x.proto.ID())))
		})
		x.pin.target, x.pin.reserved = x.h.pins.Reserve(x.pin.key, order[max(i, 0)].TargetID)
		x.pin.has = true
	}
	if !x.pin.has {
		return order
	}
	x.routing.Pin.Target = target(x.pin.target)
	switch {
	case x.pin.reserved:
		x.routing.Pin.State = pinReserved
	case slices.ContainsFunc(order, func(c route.Candidate) bool { return c.TargetID == x.pin.target }):
		x.routing.Pin.State = pinHit
		// Only strict affinity can require replacing an eligible connection.
		reuse := connected != "" && order[0].Provider == connected
		if !reuse || x.pin.target.Provider == connected || x.rt.cfg.Affinity.Mode == "strict" {
			order = route.Front(order, x.pin.target)
		}
		if x.rt.cfg.Affinity.Mode == "strict" {
			// strict: the pinned target's failure is the request's result.
			order = order[:1]
		}
	}
	// A pin to a target the route no longer offers stays "none" here and is
	// moved to whichever target gets committed.
	return order
}

// An owner is eligible even after its route changes, while its provider
// still serves this protocol and transport.
func (x *exchange) ownerCandidate(id string, cands []route.Candidate, websocket bool) (route.Candidate, bool) {
	provider, model, found, err := x.h.store.Owner(id)
	if err != nil {
		x.fail(http.StatusInternalServerError, "internal_error", err.Error())
		return route.Candidate{}, false
	}
	if !found {
		x.fail(http.StatusNotFound, "unknown_response_id",
			fmt.Sprintf("response %q was not produced through this gateway, or its record has expired", id))
		return route.Candidate{}, false
	}
	x.routing.Owner = &ownerJSON{id, provider, model}
	if e, ok := x.rt.cfg.Providers[provider].Endpoints[string(x.proto.ID())]; !ok || (websocket && !e.Websocket) {
		x.fail(http.StatusNotFound, "unknown_response_id",
			fmt.Sprintf("response %q belongs to provider %q, which cannot serve this request", id, provider))
		return route.Candidate{}, false
	}
	t := route.TargetID{Provider: provider, Model: model}
	for _, c := range cands {
		if c.TargetID == t {
			return c, true
		}
	}
	return route.Candidate{TargetID: t, Priority: 1, Weight: 1}, true
}

// failedResponse is the buffered response of a failed attempt, kept in case
// it turns out to be the last one (docs/routing.md).
type failedResponse struct {
	status   int
	header   http.Header
	trailer  http.Header
	body     []byte
	complete bool // the whole body was read
}

// attemptAll runs the attempt loop (docs/architecture.md, docs/routing.md):
// each candidate once, the breaker checked at dispatch, failover decided on
// the status line, and the first other response committed.
func (x *exchange) attemptAll(body []byte, order []route.Candidate) {
	var last *failedResponse // response of the last attempt, nil if it had none
	var failures []string    // "provider: error" for the 502 message
	for _, c := range order {
		if err := x.r.Context().Err(); err != nil {
			x.releasePin()
			x.cancelled("client cancelled during failover")
			return
		}
		req, err := x.build(body, c)
		if err != nil {
			// Deterministic for this target and not the provider's fault.
			msg := "build request: " + err.Error()
			x.attempts = append(x.attempts, attemptJSON{Provider: c.Provider, UpstreamModel: c.Model, Error: msg})
			x.setTarget(c.TargetID)
			failures = append(failures, c.Provider+": "+msg)
			last = nil
			continue
		}
		endpoint := config.EndpointName(c.Provider, string(x.proto.ID()))
		admitted, probe := x.rt.breakers.Admit(endpoint)
		if !admitted {
			x.routing.SkippedOpen = append(x.routing.SkippedOpen, c.Provider)
			failures = append(failures, c.Provider+": breaker open")
			continue
		}
		x.setTarget(c.TargetID)
		sent := time.Now()
		a := attemptJSON{Provider: c.Provider, UpstreamModel: c.Model}
		resp, err := x.rt.transports[endpoint].RoundTrip(req)
		if err != nil {
			a.MS = time.Since(sent).Milliseconds()
			if x.r.Context().Err() != nil {
				// The client left; that says nothing about the provider.
				a.Error = "client cancelled"
				x.attempts = append(x.attempts, a)
				x.verdict(endpoint, probe, false)
				x.releasePin()
				x.cancelled("client cancelled while waiting for " + c.Provider)
				return
			}
			a.Error = err.Error()
			x.attempts = append(x.attempts, a)
			x.verdict(endpoint, probe, true)
			slog.Warn("upstream request failed", "provider", c.Provider, "url", req.URL.Redacted(),
				"err", err, "request_id", x.row.RequestID)
			failures = append(failures, c.Provider+": "+err.Error())
			last = nil
			continue
		}
		a.Status = resp.StatusCode
		if !failover(resp.StatusCode, x.rt.cfg.Providers[c.Provider].FailoverOn) {
			a.MS = time.Since(sent).Milliseconds()
			x.attempts = append(x.attempts, a)
			if x.op.Auxiliary() {
				x.verdict(endpoint, probe, false)
			} else {
				x.rt.breakers.Success(endpoint, probe)
			}
			x.commitPin(c.TargetID)
			x.commit(resp, c)
			return
		}

		last = x.drain(resp)
		a.MS = time.Since(sent).Milliseconds()
		a.Excerpt = excerpt(last.body, last.header, x.rt.cfg.Log.ErrorExcerptBytes)
		x.attempts = append(x.attempts, a)
		x.verdict(endpoint, probe, counted(resp.StatusCode))
		failures = append(failures, fmt.Sprintf("%s: HTTP %d", c.Provider, resp.StatusCode))
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			slog.Warn("upstream refused the request; check the provider's key, base_url and model name",
				"provider", c.Provider, "url", req.URL.Redacted(), "upstream_model", c.Model, "status", resp.StatusCode,
				"request_id", x.row.RequestID)
		}
		if x.r.Context().Err() != nil {
			// The client left while the failed body was read: nothing more is
			// attempted, and nothing is returned to it.
			x.releasePin()
			x.cancelled("client cancelled during failover")
			return
		}
	}

	// Exhaustion (docs/routing.md).
	x.releasePin()
	x.w.Header().Set("X-Verbatim-Attempts", strconv.Itoa(len(x.attempts)))
	switch {
	case last != nil:
		x.returnLast(last)
	case len(x.attempts) == 0:
		x.fail(http.StatusBadGateway, "all_upstreams_open", "every candidate's circuit breaker is open: "+strings.Join(failures, "; "))
	default:
		x.fail(http.StatusBadGateway, "all_upstreams_failed", "no upstream returned a response: "+strings.Join(failures, "; "))
	}
}

// failover reports whether a status ends the attempt and moves on
// (docs/routing.md): a built-in status, or one the provider lists in
// failover_on.
func failover(status int, extra []int) bool {
	switch status {
	case 401, 403, 404, 408, 409, 425, 429, 500, 502, 503, 504, 529:
		return true
	}
	return slices.Contains(extra, status)
}

// counted reports whether a failover status says the provider as a whole is
// unhealthy and so feeds the breaker (docs/routing.md). A status that fails
// over only through failover_on is never counted.
func counted(status int) bool {
	switch status {
	case 429, 500, 502, 503, 504, 529:
		return true
	}
	return false
}

// verdict reports a failed or verdict-less attempt to the breaker.
// Auxiliary operations never feed it: a healthy provider may well lack
// count_tokens or search. A probe that ends without a counted failure is
// abandoned so the next request can probe.
func (x *exchange) verdict(endpoint string, probe *route.Probe, failure bool) {
	if failure && !x.op.Auxiliary() {
		x.rt.breakers.Failure(endpoint, probe)
	} else {
		x.rt.breakers.FinishProbe(probe, false)
	}
}

// setTarget records the target of the latest attempt on the row.
func (x *exchange) setTarget(t route.TargetID) {
	x.row.Provider, x.row.UpstreamModel = &t.Provider, &t.Model
}

// commitPin records the committed target on the session's pin, moving the
// pin there if it pointed elsewhere; a pin that has served a committed
// response is never released (docs/affinity.md).
func (x *exchange) commitPin(t route.TargetID) {
	if x.op.Auxiliary() || !x.pin.has {
		return
	}
	x.h.pins.Commit(x.pin.key, t)
	if x.pin.target != t {
		x.routing.Pin.State = pinMoved
	}
}

// releasePin drops this request's own reservation when nothing was committed.
func (x *exchange) releasePin() {
	if x.pin.reserved {
		x.h.pins.Release(x.pin.key, x.pin.target)
	}
}

// build makes the attempt's upstream request from the original client
// request (docs/forwarding.md): model name, overrides, URL, and headers.
func (x *exchange) build(body []byte, c route.Candidate) (*http.Request, error) {
	body, err := x.editBody(body, c.TargetID)
	if err != nil {
		return nil, err
	}
	return x.upstreamRequest(body, c.TargetID)
}

func (x *exchange) editBody(body []byte, c route.TargetID) ([]byte, error) {
	p := x.rt.cfg.Providers[c.Provider]
	var err error
	if c.Model != x.row.ClientModel {
		if body, err = x.proto.SetModel(body, x.r.Header.Get("Content-Type"), c.Model); err != nil {
			return nil, err
		}
	}
	return applyOverrides(body, p.Overrides)
}

func (x *exchange) upstreamRequest(body []byte, c route.TargetID) (*http.Request, error) {
	p := x.rt.cfg.Providers[c.Provider]
	e := p.Endpoints[string(x.proto.ID())]
	u := e.BaseURL + x.proto.Suffix(x.op, x.r.URL.Path, c.Model)
	if q := forwardedQuery(x.r.URL.RawQuery); q != "" {
		u += "?" + q
	}
	req, err := http.NewRequestWithContext(x.r.Context(), x.r.Method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	copyEndToEnd(req.Header, x.r.Header, "Host", "Content-Length", "Authorization", "X-Api-Key", "X-Goog-Api-Key")
	x.proto.DefaultHeaders(req.Header)
	models.Authorize(req.Header, p, e)
	if len(req.Header.Values("User-Agent")) == 0 {
		// An empty value stops net/http from adding its own User-Agent.
		req.Header["User-Agent"] = []string{""}
	}
	return req, nil
}

// forwardedQuery is the client's query string without its key parameters:
// key is where the Gemini API takes a credential, and that API prefers it to
// the header carrying the provider's key. The rest stays byte for byte.
func forwardedQuery(raw string) string {
	var kept []string
	for param := range strings.SplitSeq(raw, "&") {
		name, _, _ := strings.Cut(param, "=")
		if decoded, err := url.QueryUnescape(name); err != nil || decoded != "key" {
			kept = append(kept, param)
		}
	}
	return strings.Join(kept, "&")
}

// applyOverrides runs a provider's static edits in order
// (docs/forwarding.md). sjson returns a new slice, so the caller's body is
// never modified.
func applyOverrides(body []byte, ops []config.Override) ([]byte, error) {
	for i, o := range ops {
		var err error
		if o.Set != nil {
			var v []byte
			if v, err = json.Marshal(o.Set.Value); err == nil {
				body, err = sjson.SetRawBytes(body, o.Set.Path, v)
			}
		} else {
			body, err = sjson.DeleteBytes(body, o.Delete)
		}
		if err != nil {
			return nil, fmt.Errorf("overrides[%d]: %w", i, err)
		}
	}
	return body, nil
}

// hopHeaders are the hop-by-hop headers of RFC 9110 section 7.6.1 plus the
// legacy ones net/http's reverse proxy also drops.
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// copyEndToEnd adds src's headers to dst except hop-by-hop headers, those
// named in src's Connection header, and the canonical names in drop.
func copyEndToEnd(dst, src http.Header, drop ...string) {
	skip := map[string]bool{}
	for _, k := range slices.Concat(hopHeaders, drop) {
		skip[k] = true
	}
	for _, v := range src["Connection"] {
		for f := range strings.SplitSeq(v, ",") {
			if f = textproto.TrimString(f); f != "" {
				skip[http.CanonicalHeaderKey(f)] = true
			}
		}
	}
	for k, vv := range src {
		if !skip[k] {
			dst[k] = append(dst[k], vv...)
		}
	}
}

// drain reads a failed attempt's body, bounded in size and by the idle
// timeout, and closes it.
func (x *exchange) drain(resp *http.Response) *failedResponse {
	defer resp.Body.Close()
	b := &idleBody{rc: resp.Body, d: x.rt.cfg.Server.IdleTimeout.Std()}
	defer b.stop()
	body, err := io.ReadAll(io.LimitReader(b, maxErrorBody+1))
	complete := err == nil && len(body) <= maxErrorBody
	body = body[:min(len(body), maxErrorBody)]
	return &failedResponse{status: resp.StatusCode, header: resp.Header, trailer: resp.Trailer, body: body, complete: complete}
}

// writeHead commits status and headers to the client: the point after which
// nothing is retried (docs/forwarding.md).
func (x *exchange) writeHead(status int, header, trailer http.Header) {
	h := x.w.Header()
	// x-verbatim-* headers describe this gateway's handling. An upstream that
	// is another verbatim sends its own, which must not stand in for them.
	var own []string
	for k := range header {
		if strings.HasPrefix(k, "X-Verbatim-") {
			own = append(own, k)
		}
	}
	copyEndToEnd(h, header, own...)
	if len(trailer) > 0 {
		h.Add("Trailer", strings.Join(slices.Sorted(maps.Keys(trailer)), ", "))
	}
	x.w.WriteHeader(status)
	x.committed, x.forwarded = true, true
	x.row.Status = status
	x.row.TTFBMS = new(time.Since(x.start).Milliseconds())
	x.row.UpstreamRequestID = upstreamRequestID(header)
}

// writeTrailers sends the upstream trailers once the body is complete.
func (x *exchange) writeTrailers(trailer http.Header) {
	for k, vv := range trailer {
		for _, v := range vv {
			x.w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}

func upstreamRequestID(h http.Header) *string {
	for _, k := range []string{"X-Request-Id", "Request-Id"} {
		if v := h.Get(k); v != "" {
			return &v
		}
	}
	return nil
}

// returnLast returns the last failed attempt's response unchanged, apart from
// x-verbatim-attempts (docs/routing.md).
func (x *exchange) returnLast(last *failedResponse) {
	x.writeHead(last.status, last.header, last.trailer)
	x.row.Error = new(excerpt(last.body, last.header, x.rt.cfg.Log.ErrorExcerptBytes))
	switch _, err := x.w.Write(last.body); {
	case err != nil:
		x.cancelled("client went away: " + err.Error())
	case !last.complete:
		// Only part of the body was read; the client must not take it for whole.
		x.truncated("upstream error body cut off after " + strconv.Itoa(len(last.body)) + " bytes")
	default:
		x.writeTrailers(last.trailer)
		x.row.Outcome = outcomeCompleted
	}
}

// commit forwards the committed response: status and headers, then the body
// with a flush after every write, observed by the usage tee
// (docs/forwarding.md, docs/usage-and-pricing.md).
func (x *exchange) commit(resp *http.Response, c route.Candidate) {
	defer resp.Body.Close()
	h := x.h
	x.writeHead(resp.StatusCode, resp.Header, resp.Trailer)
	ok2xx := resp.StatusCode/100 == 2
	tee := newUsageTee(x.proto.NewUsageParser(x.op, eventStream(resp.Header, x.row.Stream)), resp.Header)
	// A Responses client may send its next turn the moment it has read this
	// one, so the owner is recorded before the bytes revealing the id reach it.
	needOwner := ok2xx && x.proto.ID() == protocol.Responses && x.op == protocol.Create
	recordOwner := func() {
		if id := tee.responseID(); id != "" {
			needOwner = false
			if err := h.store.RecordOwner(id, c.Provider, c.Model); err != nil {
				slog.Warn("response ownership not recorded", "request_id", x.row.RequestID, "err", err)
			}
		}
	}
	// A committed error body is kept for the row's error column. A compressed
	// body is kept in larger measure so that its excerpt still decompresses
	// to the configured size.
	var errBody []byte
	errMax := 0
	if resp.StatusCode >= 400 {
		errMax = x.rt.cfg.Log.ErrorExcerptBytes
		if resp.Header.Get("Content-Encoding") != "" {
			errMax = min(maxErrorBody, 16*errMax)
		}
	}
	rc := http.NewResponseController(x.w)
	body := &idleBody{rc: resp.Body, d: x.rt.cfg.Server.IdleTimeout.Std()}
	defer body.stop()
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			tee.write(chunk)
			if needOwner {
				recordOwner()
			}
			if len(errBody) < errMax {
				errBody = append(errBody, chunk[:min(n, errMax-len(errBody))]...)
			}
			if _, werr := x.w.Write(chunk); werr != nil {
				x.cancelled("client went away: " + werr.Error())
				break
			}
			if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
				x.cancelled("client went away: " + ferr.Error())
				break
			}
		}
		if errors.Is(err, io.EOF) {
			x.writeTrailers(resp.Trailer)
			x.row.Outcome = outcomeCompleted
			break
		}
		if err != nil {
			switch {
			case x.r.Context().Err() != nil:
				x.cancelled("client went away")
			case body.expired.Load():
				x.truncated(fmt.Sprintf("upstream body idle for %s", x.rt.cfg.Server.IdleTimeout))
			default:
				x.truncated("read upstream body: " + err.Error())
			}
			break
		}
	}
	tee.close()
	if needOwner {
		// A decoder may hold the end of a body, and with it the id of a
		// non-streamed response, until its input has ended.
		recordOwner()
	}
	if x.row.Outcome == outcomeCompleted && ok2xx && tee.errorEvent() {
		x.row.Outcome = outcomeErrorEvent
	}
	if len(errBody) > 0 {
		x.row.Error = new(excerpt(errBody, resp.Header, x.rt.cfg.Log.ErrorExcerptBytes))
	}
	if u, ok := tee.usage(); ok {
		x.setUsage(u, c.Model)
	}
}

// setUsage fills the token columns and, unless the operation is auxiliary,
// the cost (docs/usage-and-pricing.md).
func (x *exchange) setUsage(u protocol.Usage, upstreamModel string) {
	x.row.InputTokens, x.row.CacheReadTokens, x.row.CacheWriteTokens = u.Input, u.CacheRead, u.CacheWrite
	x.row.CacheWrite1hTokens, x.row.OutputTokens, x.row.ReasoningTokens = u.CacheWrite1h, u.Output, u.Reasoning
	x.row.InputImageTokens, x.row.OutputImageTokens = u.InputImage, u.OutputImage
	if u.Raw != nil {
		x.row.UsageJSON = new(string(u.Raw))
	}
	t := x.h.pricing.Load()
	if x.op.Auxiliary() || t == nil {
		return
	}
	key, price, ok := t.Lookup(x.row.ClientModel, upstreamModel)
	if !ok {
		return
	}
	x.row.PriceKey = &key
	if !price.AppliesTo(x.proto.ID()) {
		return
	}
	if usd, priceJSON, ok := pricing.Cost(u, price); ok {
		x.row.CostUSD, x.row.PriceJSON = &usd, new(string(priceJSON))
	}
}

// fail answers with a verbatim-generated error (docs/forwarding.md).
func (x *exchange) fail(status int, code, msg string) {
	if x.w != nil {
		writeError(x.w, x.proto, status, code, msg)
	}
	x.failure = &gatewayError{code, msg}
	x.committed = true
	x.row.Status, x.row.Outcome = status, outcomeGatewayError
	x.row.Error = new(code + ": " + msg)
}

// cancelled records that the client went away. If nothing was written yet,
// the connection is aborted so that net/http does not send an implicit 200.
func (x *exchange) cancelled(msg string) {
	x.row.Outcome, x.row.Error = outcomeClientCancelled, &msg
	if !x.committed {
		x.row.Status, x.abort = statusClientClosed, true
	}
}

// truncated records a response cut after commit; the client connection is
// aborted.
func (x *exchange) truncated(msg string) {
	x.row.Outcome, x.row.Error, x.abort = outcomeTruncated, &msg, true
}

// record completes the log row and hands it to the store's writer.
func (x *exchange) record() {
	x.row.TotalMS = time.Since(x.start).Milliseconds()
	x.row.Attempts = len(x.attempts)
	for i, a := range x.attempts {
		if !(x.forwarded && i == len(x.attempts)-1) {
			x.row.AttemptsMS += a.MS
		}
	}
	routing, _ := json.Marshal(x.routing)
	attempts, _ := json.Marshal(x.attempts)
	x.row.RoutingJSON, x.row.AttemptLog = string(routing), string(attempts)
	x.h.store.Record(&x.row)
	slog.Debug("request", "request_id", x.row.RequestID, "protocol", x.row.Protocol, "model", x.row.ClientModel,
		"status", x.row.Status, "outcome", x.row.Outcome, "attempts", x.row.Attempts, "total_ms", x.row.TotalMS)
}

// errIdle is returned by idleBody once the idle timeout has fired.
var errIdle = errors.New("upstream body idle timeout")

// idleBody closes the upstream body when one Read waits longer than d
// (server.idle_timeout). The timer runs only while a Read is in progress,
// so a slow client is not mistaken for a stalled upstream.
type idleBody struct {
	rc      io.ReadCloser
	d       time.Duration
	timer   *time.Timer
	expired atomic.Bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	if b.timer == nil {
		b.timer = time.AfterFunc(b.d, func() {
			b.expired.Store(true)
			b.rc.Close()
		})
	} else {
		b.timer.Reset(b.d)
	}
	n, err := b.rc.Read(p)
	b.timer.Stop()
	if b.expired.Load() {
		return n, errIdle
	}
	return n, err
}

func (b *idleBody) stop() {
	if b.timer != nil {
		b.timer.Stop()
	}
}

// excerpt returns the first max bytes of an error body for the log. A
// compressed body is decompressed first, so the excerpt is readable; a
// truncated or corrupt one yields what could be decoded, and one in an
// encoding verbatim cannot read yields nothing.
func excerpt(body []byte, header http.Header, max int) string {
	var r io.Reader = bytes.NewReader(body)
	open, ok := decoder(header)
	if !ok {
		return ""
	}
	if open != nil {
		zr, err := open(r)
		if err != nil {
			return ""
		}
		defer zr.Close()
		r = zr
	}
	out, _ := io.ReadAll(io.LimitReader(r, int64(max)))
	return string(out)
}

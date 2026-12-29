package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/legibet/verbatim/internal/store"
)

const responsesWebSocketPath = "/v1/responses"

func websocketProvider(name, url string, extra ...string) string {
	s := fmt.Sprintf("  %s:\n    key: key-%s\n    endpoints:\n      responses: {base_url: %q, websocket: true}\n", name, name, url)
	for _, line := range extra {
		s += "    " + line + "\n"
	}
	return s
}

func TestResponsesWebSocketUpgrade(t *testing.T) {
	up := newUpstream(t, http.NotFound)
	g := newGateway(t, "server:\n  api_key: client-key\nproviders:\n"+prov("a", "responses", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	for _, tc := range []struct {
		name, key string
		status    int
	}{
		{"unauthenticated", "wrong-key", http.StatusUnauthorized},
		{"disabled", "client-key", http.StatusUpgradeRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, resp, err := websocket.Dial(ctx, g.URL+responsesWebSocketPath, &websocket.DialOptions{
				HTTPHeader: http.Header{"X-Api-Key": {tc.key}},
			})
			if resp != nil && resp.Body != nil {
				defer resp.Body.Close()
			}
			if conn != nil {
				conn.CloseNow()
			}
			if err == nil || resp == nil || resp.StatusCode != tc.status {
				t.Fatalf("handshake = %v, %v, want HTTP %d", resp, err, tc.status)
			}
		})
	}
	res := g.do(t, http.MethodGet, responsesWebSocketPath, "", "X-Api-Key", "client-key")
	if res.status != http.StatusNotFound || res.header.Get("X-Verbatim-Error") != "unsupported_operation" {
		t.Errorf("plain GET = %d %s", res.status, res.body)
	}
	if got := up.count(); got != 0 {
		t.Errorf("upstream received %d requests", got)
	}
}

func TestResponsesWebSocketWarmupAndContinuation(t *testing.T) {
	const (
		warmup        = `{ "type": "response.create", "model": "m", "generate": false, "temperature": 0.2, "x-provider": [ 1 ] }`
		mappedWarmup  = `{ "type": "response.create", "model": "upstream-m", "generate": false, "temperature": 1, "x-provider": [ 1 ] }`
		warmupDone    = `{ "type": "response.completed", "response": { "id": "resp_warmup" } }`
		turn          = `{ "type": "response.create", "model": "m", "previous_response_id": "resp_warmup", "input": "hello", "temperature": 0.3 }`
		mappedTurn    = `{ "type": "response.create", "model": "upstream-m", "previous_response_id": "resp_warmup", "input": "hello", "temperature": 1 }`
		created       = `{ "type": "response.created", "response": { "id": "resp_turn", "usage": { "input_tokens": 99 } } }`
		interrupt     = `{ "type": "response.interrupt" }`
		clientEvent   = `{ "type": "provider.client_event", "temperature": 0.4, "value": [ 2 ] }`
		upstreamEvent = `{ "type": "provider.notice", "value": [ 3 ] }`
		completed     = `{ "type": "response.completed", "response": { "id": "resp_turn", "usage": { "input_tokens": 9, "output_tokens": 4 } } }`
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if !expectWebSocketFrame(t, ctx, conn, mappedWarmup) || !writeWebSocketFrame(t, ctx, conn, warmupDone) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, mappedTurn) || !writeWebSocketFrame(t, ctx, conn, created) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, interrupt) || !expectWebSocketFrame(t, ctx, conn, clientEvent) {
			return
		}
		if !writeWebSocketFrame(t, ctx, conn, upstreamEvent) || !writeWebSocketFrame(t, ctx, conn, completed) {
			return
		}
		conn.Close(websocket.StatusNormalClosure, "")
	})
	g := newGateway(t, "server:\n  api_key: client-key\nproviders:\n"+
		websocketProvider("a", up.URL+"/v1", "headers:", "  x-title: gateway", "  openai-project: null",
			"overrides:", "  - set: {path: temperature, value: 1}")+`
routes:
  - model: m
    targets: [{provider: a, model: upstream-m}]
affinity:
  rules:
    - match: {protocol: responses}
      key: [{header: x-session-id}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "?beta=true&x=%20y", http.Header{
		"Authorization":  {"Bearer client-key"},
		"X-Api-Key":      {"client-key"},
		"X-Session-Id":   {"session-1"},
		"Openai-Beta":    {"responses_websockets=2026-02-06"},
		"Openai-Project": {"client-project"},
	})
	if !writeWebSocketFrame(t, ctx, conn, warmup) || !expectWebSocketFrame(t, ctx, conn, warmupDone) {
		t.FailNow()
	}
	assertWebSocketOwner(t, g, "resp_warmup", "upstream-m")

	if !writeWebSocketFrame(t, ctx, conn, turn) || !expectWebSocketFrame(t, ctx, conn, created) {
		t.FailNow()
	}
	assertWebSocketOwner(t, g, "resp_turn", "upstream-m")
	if !writeWebSocketFrame(t, ctx, conn, interrupt) || !writeWebSocketFrame(t, ctx, conn, clientEvent) ||
		!expectWebSocketFrame(t, ctx, conn, upstreamEvent) || !expectWebSocketFrame(t, ctx, conn, completed) {
		t.FailNow()
	}

	if got := up.count(); got != 1 {
		t.Fatalf("upstream got %d handshakes for two creates, want 1", got)
	}
	got := up.last()
	if got.path != responsesWebSocketPath || got.query != "beta=true&x=%20y" {
		t.Errorf("upstream URL = %s?%s", got.path, got.query)
	}
	for key, want := range map[string]string{
		"Authorization":  "Bearer key-a",
		"X-Api-Key":      "",
		"X-Session-Id":   "session-1",
		"Openai-Beta":    "responses_websockets=2026-02-06",
		"Openai-Project": "",
		"X-Title":        "gateway",
	} {
		if value := got.header.Get(key); value != want {
			t.Errorf("upstream %s = %q, want %q", key, value, want)
		}
	}

	rows := waitWebSocketRows(t, g, 2)
	var warmupLogged, turnLogged bool
	for _, row := range rows {
		if row.Protocol != "responses" || row.Operation != "create" || row.ClientModel != "m" ||
			deref(row.Provider) != "a" || deref(row.UpstreamModel) != "upstream-m" || !row.Stream || row.Outcome != "completed" ||
			row.AffinityKey == nil {
			t.Errorf("unexpected create log row: %+v", row)
		}
		switch {
		case row.InputTokens == nil && row.OutputTokens == nil:
			warmupLogged = true
		case deref(row.InputTokens) == int64(9) && deref(row.OutputTokens) == int64(4):
			turnLogged = true
		default:
			t.Errorf("unexpected usage: input=%v, output=%v", deref(row.InputTokens), deref(row.OutputTokens))
		}
	}
	if !warmupLogged || !turnLogged {
		t.Error("expected a row for the warmup and a row with terminal usage for the continuation")
	}
	// The warmup pinned the session; the HTTP requests of the same session follow.
	if n := g.h.Stats().PinsTotal; n != 1 {
		t.Errorf("pins = %d, want the session's one", n)
	}
}

func TestResponsesWebSocketInterleavedTurns(t *testing.T) {
	const (
		createA  = `{"type":"response.create","stream_id":"a","model":"m","input":"first"}`
		createdA = `{"type":"response.created","stream_id":"a","response":{"id":"resp_a"}}`
		createB  = `{"type":"response.create","stream_id":"b","model":"m","previous_response_id":"resp_a"}`
		createdB = `{"type":"response.created","stream_id":"b","response":{"id":"resp_b"}}`
		doneB    = `{"type":"response.completed","stream_id":"b","response":{"id":"resp_b","usage":{"input_tokens":8,"output_tokens":3}}}`
		doneA    = `{"type":"response.completed","stream_id":"a","response":{"id":"resp_a","usage":{"input_tokens":5,"output_tokens":2}}}`
		probe    = `{"type":"provider.ping"}`
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if expectWebSocketFrame(t, ctx, conn, createA) && writeWebSocketFrame(t, ctx, conn, createdA) &&
			expectWebSocketFrame(t, ctx, conn, createB) && writeWebSocketFrame(t, ctx, conn, createdB) &&
			expectWebSocketFrame(t, ctx, conn, probe) &&
			writeWebSocketFrame(t, ctx, conn, doneB) && writeWebSocketFrame(t, ctx, conn, doneA) {
			conn.Close(websocket.StatusNormalClosure, "")
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	conn, firstID := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, createA) || !expectWebSocketFrame(t, ctx, conn, createdA) {
		t.FailNow()
	}
	assertWebSocketOwner(t, g, "resp_a", "m")
	// Continue from the first ID while that turn is still active.
	if !writeWebSocketFrame(t, ctx, conn, createB) || !expectWebSocketFrame(t, ctx, conn, createdB) {
		t.FailNow()
	}
	assertWebSocketOwner(t, g, "resp_b", "m")

	if !writeWebSocketFrame(t, ctx, conn, `{"type":"response.create","stream_id":"d","model":"m","previous_response_id":"missing"}`) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, conn, http.StatusNotFound, "unknown_response_id", "d")
	// The probe releases both completions only if the rejected create did not reach the upstream.
	if !writeWebSocketFrame(t, ctx, conn, probe) || !expectWebSocketFrame(t, ctx, conn, doneB) ||
		!expectWebSocketFrame(t, ctx, conn, doneA) {
		t.FailNow()
	}
	if got := up.count(); got != 1 {
		t.Errorf("upstream got %d handshakes, want 1", got)
	}

	var completed int
	var firstLogged bool
	for _, row := range waitWebSocketRows(t, g, 3) {
		if row.Outcome != "completed" {
			continue
		}
		completed++
		input, output := int64(8), int64(3)
		if row.RequestID == firstID {
			input, output = 5, 2
			firstLogged = true
		}
		if deref(row.InputTokens) != input || deref(row.OutputTokens) != output {
			t.Errorf("usage for %s = %v/%v, want %d/%d", row.RequestID, deref(row.InputTokens), deref(row.OutputTokens), input, output)
		}
	}
	if firstID == "" || !firstLogged || completed != 2 {
		t.Errorf("first request ID = %q, first logged = %v, completed turns = %d, want an ID and two completed turns", firstID, firstLogged, completed)
	}
}

// A create for another model is routed again: the socket stays on its
// upstream while that provider serves the model, and dials the new route's
// targets otherwise (docs/routing.md).
func TestResponsesWebSocketModelSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newUpstream(t, echoSocket(t, ctx, "a"))
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	down := newUpstream(t, reply(http.StatusServiceUnavailable, `{"error":"down"}`))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+websocketProvider("down", down.URL)+`
routes:
  - model: m
    targets: [{provider: a, model: up-m}]
  - model: n
    targets: [{provider: a, model: up-n}]
  - model: slow
    targets: [{provider: a, model: hold}]
  - model: o
    targets: [{provider: b}]
  - model: p
    targets: [{provider: down}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	completed := func(model, id string, dialsA, dialsB int) {
		t.Helper()
		if !writeWebSocketFrame(t, ctx, conn, createFrame(model, "")) ||
			!expectWebSocketFrame(t, ctx, conn, fmt.Sprintf(`{"type":"response.completed","response":{"id":%q}}`, id)) {
			t.FailNow()
		}
		if gotA, gotB := a.count(), b.count(); gotA != dialsA || gotB != dialsB {
			t.Fatalf("after %s: upstream handshakes = %d, %d, want %d, %d", model, gotA, gotB, dialsA, dialsB)
		}
	}
	completed("m", "a:up-m", 1, 0)
	completed("n", "a:up-n", 1, 0) // same provider: same socket, the new model mapping
	completed("o", "b:o", 1, 1)    // another provider: dialed between responses

	// A failed dial leaves the socket on the upstream it had.
	if !writeWebSocketFrame(t, ctx, conn, createFrame("p", "")) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, conn, http.StatusServiceUnavailable, "upstream_handshake_failed", "")
	completed("o", "b:o", 1, 1)
	completed("m", "a:up-m", 2, 1)

	// With a response in flight the socket cannot move to another upstream.
	if !writeWebSocketFrame(t, ctx, conn, createFrame("slow", "s1")) ||
		!expectWebSocketFrame(t, ctx, conn, `{"type":"response.created","response":{"id":"a:hold"},"stream_id":"s1"}`) ||
		!writeWebSocketFrame(t, ctx, conn, createFrame("o", "s2")) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, conn, http.StatusConflict, "socket_busy", "s2")
	if got := b.count(); got != 1 {
		t.Errorf("a refused create dialed its upstream: %d handshakes", got)
	}

	var models []string
	for _, row := range waitWebSocketRows(t, g, 7) {
		if row.Outcome == "completed" {
			models = append(models, row.ClientModel+">"+fmt.Sprint(deref(row.Provider))+"/"+fmt.Sprint(deref(row.UpstreamModel)))
		}
	}
	slices.Sort(models)
	if want := []string{"m>a/up-m", "m>a/up-m", "n>a/up-n", "o>b/o", "o>b/o"}; !slices.Equal(models, want) {
		t.Errorf("completed rows = %v, want %v", models, want)
	}
}

// An upstream error arrives as an event on an established socket; its text
// reaches the log row as an HTTP error body does.
func TestResponsesWebSocketUpstreamErrorLogged(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	up := newUpstream(t, echoSocket(t, ctx, "a"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: "*"
    targets: [{provider: a}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
	conn, rid := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"test"}})
	if !writeWebSocketFrame(t, ctx, conn, createFrame("fail", "")) ||
		!expectWebSocketFrame(t, ctx, conn, `{"type":"provider.ping"}`) ||
		!expectWebSocketFrame(t, ctx, conn, `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"slow down"}}`) {
		t.FailNow()
	}
	row := g.row(t, rid)
	if g.h.pins.Len() != 0 {
		t.Error("a connection heartbeat committed the rejected create's pin")
	}
	if row.Status != http.StatusTooManyRequests || row.Outcome != "upstream_error_event" || !strings.Contains(fmt.Sprint(deref(row.Error)), "slow down") {
		t.Errorf("error event row: status %d, outcome %s, error %v", row.Status, row.Outcome, deref(row.Error))
	}

	if !writeWebSocketFrame(t, ctx, conn, createFrame("failed", "")) {
		t.FailNow()
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range waitWebSocketRows(t, g, 2) {
		if row.RequestID != rid && (row.Outcome != "upstream_error_event" || !strings.Contains(fmt.Sprint(deref(row.Error)), "it broke")) {
			t.Errorf("response.failed row: outcome %s, error %v", row.Outcome, deref(row.Error))
		}
	}
}

// An inflight slot is held by a message being read and by a response in
// flight, not by an open socket (docs/forwarding.md).
func TestResponsesWebSocketInflight(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	up := newUpstream(t, echoSocket(t, ctx, "a"))
	g := newGateway(t, "server:\n  max_inflight: 1\nproviders:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: "*"
    targets: [{provider: a}]
`)
	busy, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	other, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if res := g.post(t, responsesWebSocketPath, `{"model":"m"}`); res.status != http.StatusOK {
		t.Fatalf("HTTP request beside two idle sockets = %d %s, want 200", res.status, res.body)
	}

	if !writeWebSocketFrame(t, ctx, busy, createFrame("hold", "")) ||
		!expectWebSocketFrame(t, ctx, busy, `{"type":"response.created","response":{"id":"a:hold"}}`) ||
		!writeWebSocketFrame(t, ctx, other, createFrame("m", "s")) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, other, http.StatusServiceUnavailable, "too_many_inflight", "s")
	if res := g.post(t, responsesWebSocketPath, `{"model":"m"}`); res.header.Get("X-Verbatim-Error") != "too_many_inflight" {
		t.Errorf("HTTP request beside a response in flight = %d %s, want too_many_inflight", res.status, res.body)
	}

	busy.CloseNow()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		if !writeWebSocketFrame(t, ctx, other, createFrame("m", "")) {
			t.FailNow()
		}
		_, body, err := other.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(body, "type").Str == "response.completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("create after the other socket closed = %s, want a completed response", body)
		}
	}
}

// A reload or the start of a shutdown closes a socket at once when it has no
// response in flight, otherwise when its responses end (docs/architecture.md).
func TestResponsesWebSocketDrain(t *testing.T) {
	const (
		create    = `{"type":"response.create","model":"m"}`
		created   = `{"type":"response.created","response":{"id":"resp_1"}}`
		completed = `{"type":"response.completed","response":{"id":"resp_1"}}`
		interrupt = `{"type":"response.interrupt","response_id":"resp_1"}`
	)
	for _, tc := range []struct {
		name  string
		drain func(*gateway)
	}{
		{"shutdown", func(g *gateway) { g.h.DrainWebSockets() }},
		{"reload", func(g *gateway) { g.h.SetConfig(g.cfg, g.h.Models()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upstream accept: %v", err)
					return
				}
				defer conn.CloseNow()
				if expectWebSocketFrame(t, ctx, conn, create) && writeWebSocketFrame(t, ctx, conn, created) &&
					expectWebSocketFrame(t, ctx, conn, interrupt) {
					writeWebSocketFrame(t, ctx, conn, completed)
					conn.Read(ctx)
				}
			})
			g := newGateway(t, "providers:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
			idle, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
			busy, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
			if !writeWebSocketFrame(t, ctx, busy, create) || !expectWebSocketFrame(t, ctx, busy, created) {
				t.FailNow()
			}
			tc.drain(g)
			if _, _, err := idle.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
				t.Errorf("idle socket read = %v, want a going-away close", err)
			}
			if !writeWebSocketFrame(t, ctx, busy, createFrame("m", "new")) {
				t.FailNow()
			}
			expectWebSocketError(t, ctx, busy, http.StatusServiceUnavailable, "gateway_draining", "new")
			if !writeWebSocketFrame(t, ctx, busy, interrupt) {
				t.FailNow()
			}
			if !expectWebSocketFrame(t, ctx, busy, completed) {
				t.FailNow()
			}
			if _, _, err := busy.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
				t.Errorf("busy socket read after its response = %v, want a going-away close", err)
			}
			if row := g.row(t, rid); row.Outcome != "completed" {
				t.Errorf("outcome = %s, want completed", row.Outcome)
			}
			if tc.name == "shutdown" {
				g.h.SetConfig(g.cfg, g.h.Models())
				res := g.do(t, http.MethodGet, responsesWebSocketPath, "", "Upgrade", "websocket")
				if res.status != 503 || res.header.Get("X-Verbatim-Error") != "gateway_draining" {
					t.Errorf("new upgrade after shutdown and reload = %d %s", res.status, res.body)
				}
			}
		})
	}
}

func TestResponsesWebSocketHandshakeFailover(t *testing.T) {
	const (
		create = `{ "type": "response.create", "model": "m", "input": "hello" }`
		delta  = `{ "type": "response.output_text.delta", "delta": "first" }`
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	noSocket := newUpstream(t, reply(http.StatusUpgradeRequired, `{"error":"no websocket here"}`))
	first := newUpstream(t, reply(http.StatusServiceUnavailable, `{"error":"busy"}`))
	second := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if expectWebSocketFrame(t, ctx, conn, create) {
			writeWebSocketFrame(t, ctx, conn, delta)
		}
		// Drop the connection before a terminal event.
	})
	third := newUpstream(t, reply(http.StatusServiceUnavailable, `{"error":"unexpected replay"}`))
	g := newGateway(t, "providers:\n"+websocketProvider("nosocket", noSocket.URL)+
		websocketProvider("first", first.URL)+websocketProvider("second", second.URL)+websocketProvider("third", third.URL)+`
routes:
  - model: m
    targets:
      - {provider: nosocket}
      - {provider: first, priority: 2}
      - {provider: first, priority: 2, model: alternative}
      - {provider: second, priority: 3}
      - {provider: third, priority: 4}
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, create) || !expectWebSocketFrame(t, ctx, conn, delta) {
		t.FailNow()
	}
	if _, body, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("read after upstream dropped = %s, %v (context %v), want socket closure", body, err, ctx.Err())
	}
	row := onlyRow(t, g)
	if deref(row.Provider) != "second" || row.Outcome != "truncated" {
		t.Errorf("log provider = %v, outcome = %s, want second and truncated", deref(row.Provider), row.Outcome)
	}
	if n, a, b, c := noSocket.count(), first.count(), second.count(), third.count(); n != 1 || a != 1 || b != 1 || c != 0 {
		t.Errorf("upstream handshakes = %d, %d, %d, %d, want 1, 1, 1, 0", n, a, b, c)
	}
}

func TestResponsesWebSocketClosePendingTurn(t *testing.T) {
	const (
		create   = `{"type":"response.create","model":"m"}`
		created  = `{"type":"response.created","response":{"id":"resp_pending"}}`
		code     = websocket.StatusCode(4001)
		reason   = "cancelled by client"
		httpBody = `{"model":"m"}`
	)
	for _, tc := range []struct {
		name, idleTimeout, outcome string
	}{
		{"client close", "10s", "client_cancelled"},
		{"shutdown", "10s", "truncated"},
		{"idle timeout", "500ms", "truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			upClosed := make(chan error, 1)
			up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					reply(http.StatusOK, `{}`)(w, r)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upstream accept: %v", err)
					return
				}
				defer conn.CloseNow()
				if expectWebSocketFrame(t, ctx, conn, create) && writeWebSocketFrame(t, ctx, conn, created) {
					_, _, err := conn.Read(ctx)
					upClosed <- err
				}
			})
			g := newGateway(t, "server:\n  max_inflight: 1\n  idle_timeout: "+tc.idleTimeout+"\nproviders:\n"+
				websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
			conn, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
			if !writeWebSocketFrame(t, ctx, conn, create) || !expectWebSocketFrame(t, ctx, conn, created) {
				t.FailNow()
			}
			if tc.name == "client close" {
				if err := conn.Close(code, reason); err != nil {
					t.Fatalf("client close: %v", err)
				}
			} else {
				if tc.name == "shutdown" {
					g.h.CloseWebSockets()
				}
				if _, body, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
					t.Fatalf("read = %q, %v, want gateway to close the socket", body, err)
				}
			}
			select {
			case err := <-upClosed:
				if err == nil || errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("upstream read returned %v, want gateway to close the socket", err)
				}
				if tc.name == "client close" {
					ce, ok := errors.AsType[websocket.CloseError](err)
					if !ok || ce.Code != code || ce.Reason != reason {
						t.Errorf("upstream close = %v, want status %d and reason %q", err, code, reason)
					}
				}
			case <-ctx.Done():
				t.Fatal("upstream socket did not close")
			}
			if !g.h.Wait(time.Second) {
				t.Fatal("gateway did not finish the pending turn")
			}
			row := g.row(t, rid)
			if row.Outcome != tc.outcome {
				t.Errorf("outcome = %s, want %s", row.Outcome, tc.outcome)
			}
			if tc.name == "idle timeout" && (row.Error == nil || !strings.Contains(*row.Error, "idle")) {
				t.Errorf("idle timeout log error = %v", deref(row.Error))
			}
			// The handler releases its slot as it returns after logging.
			for deadline := time.Now().Add(time.Second); ; {
				res := g.post(t, responsesWebSocketPath, httpBody)
				if res.status == http.StatusOK {
					break
				}
				if res.header.Get("X-Verbatim-Error") != "too_many_inflight" || time.Now().After(deadline) {
					t.Fatalf("HTTP request after WebSocket closed = %d %s, want 200", res.status, res.body)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

func TestResponsesWebSocketStreamlessErrorSoleLane(t *testing.T) {
	const (
		create1  = `{"type":"response.create","stream_id":"s1","model":"m","input":"first"}`
		created1 = `{"type":"response.created","stream_id":"s1","response":{"id":"resp_1"}}`
		err500   = `{"type":"error","status":500,"error":{"code":"server_error","message":"upstream failed"}}`
		create2  = `{"type":"response.create","stream_id":"s1","model":"m","input":"second"}`
		done2    = `{"type":"response.completed","stream_id":"s1","response":{"id":"resp_2"}}`
		create3  = `{"type":"response.create","stream_id":"s3","model":"m","input":"third"}`
		created3 = `{"type":"response.created","stream_id":"s3","response":{"id":"resp_3"}}`
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sendDrainErr := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if !expectWebSocketFrame(t, ctx, conn, create1) ||
			!writeWebSocketFrame(t, ctx, conn, created1) ||
			!writeWebSocketFrame(t, ctx, conn, err500) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, create2) ||
			!writeWebSocketFrame(t, ctx, conn, done2) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, create3) ||
			!writeWebSocketFrame(t, ctx, conn, created3) {
			return
		}
		select {
		case <-sendDrainErr:
		case <-ctx.Done():
			return
		}
		if writeWebSocketFrame(t, ctx, conn, err500) {
			_, _, _ = conn.Read(ctx)
		}
	})
	g := newGateway(t, "server:\n  max_inflight: 1\n  idle_timeout: 150ms\nproviders:\n"+
		websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	conn, firstID := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, create1) ||
		!expectWebSocketFrame(t, ctx, conn, created1) ||
		!expectWebSocketFrame(t, ctx, conn, err500) {
		t.FailNow()
	}
	if got := g.h.inflight.Load(); got != 0 {
		t.Fatalf("inflight after streamless error = %d, want 0", got)
	}
	// Waiting past idle_timeout proves the timer was stopped and the socket stays open.
	time.Sleep(220 * time.Millisecond)
	if !writeWebSocketFrame(t, ctx, conn, create2) || !expectWebSocketFrame(t, ctx, conn, done2) {
		t.FailNow()
	}

	var firstRow, secondRow *store.Request
	for _, row := range waitWebSocketRows(t, g, 2) {
		r := row
		if row.RequestID == firstID {
			firstRow = &r
		} else {
			secondRow = &r
		}
	}
	for deadline := time.Now().Add(time.Second); g.h.inflight.Load() != 0; {
		if time.Now().After(deadline) {
			t.Fatalf("inflight after second turn = %d, want 0", g.h.inflight.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if firstRow == nil || secondRow == nil {
		t.Fatalf("missing expected log rows: first=%v second=%v", firstRow, secondRow)
	}
	if firstRow.Status != http.StatusInternalServerError || firstRow.Outcome != outcomeErrorEvent {
		t.Errorf("first row = status:%d outcome:%s, want 500 %s", firstRow.Status, firstRow.Outcome, outcomeErrorEvent)
	}
	if firstRow.Error == nil || !strings.Contains(*firstRow.Error, "server_error") {
		t.Errorf("first row error = %v, want server_error", deref(firstRow.Error))
	}
	if secondRow.Status != http.StatusOK || secondRow.Outcome != outcomeCompleted {
		t.Errorf("second row = status:%d outcome:%s, want 200 %s", secondRow.Status, secondRow.Outcome, outcomeCompleted)
	}

	// Start a third turn, begin draining, then deliver a streamless error:
	// s.active drops to 0 and s.wake closes the socket immediately with 1001.
	if !writeWebSocketFrame(t, ctx, conn, create3) || !expectWebSocketFrame(t, ctx, conn, created3) {
		t.FailNow()
	}
	g.h.DrainWebSockets()
	close(sendDrainErr)
	if !expectWebSocketFrame(t, ctx, conn, err500) {
		t.FailNow()
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("close after drain = %v, want status 1001", err)
	}
}

func TestResponsesWebSocketStreamlessErrorMultipleLanes(t *testing.T) {
	const (
		create1  = `{"type":"response.create","stream_id":"s1","model":"m","input":"one"}`
		created1 = `{"type":"response.created","stream_id":"s1","response":{"id":"resp_1"}}`
		create2  = `{"type":"response.create","stream_id":"s2","model":"m","input":"two"}`
		created2 = `{"type":"response.created","stream_id":"s2","response":{"id":"resp_2"}}`
		err500   = `{"type":"error","status":500,"error":{"code":"server_error","message":"ambiguous"}}`
		done2    = `{"type":"response.completed","stream_id":"s2","response":{"id":"resp_2"}}`
		done1    = `{"type":"response.completed","stream_id":"s1","response":{"id":"resp_1"}}`
	)

	t.Run("forwards_without_completing_either_lane", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		release := make(chan struct{})
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("upstream accept: %v", err)
				return
			}
			defer conn.CloseNow()
			if !expectWebSocketFrame(t, ctx, conn, create1) ||
				!writeWebSocketFrame(t, ctx, conn, created1) ||
				!expectWebSocketFrame(t, ctx, conn, create2) ||
				!writeWebSocketFrame(t, ctx, conn, created2) ||
				!writeWebSocketFrame(t, ctx, conn, err500) {
				return
			}
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			if writeWebSocketFrame(t, ctx, conn, done2) && writeWebSocketFrame(t, ctx, conn, done1) {
				_, _, _ = conn.Read(ctx)
			}
		})
		g := newGateway(t, "providers:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
		conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
		if !writeWebSocketFrame(t, ctx, conn, create1) || !expectWebSocketFrame(t, ctx, conn, created1) ||
			!writeWebSocketFrame(t, ctx, conn, create2) || !expectWebSocketFrame(t, ctx, conn, created2) ||
			!expectWebSocketFrame(t, ctx, conn, err500) {
			t.FailNow()
		}
		if got := g.h.inflight.Load(); got != 2 {
			t.Fatalf("inflight after ambiguous streamless error = %d, want 2", got)
		}
		close(release)
		if !expectWebSocketFrame(t, ctx, conn, done2) || !expectWebSocketFrame(t, ctx, conn, done1) {
			t.FailNow()
		}
		if got := g.h.inflight.Load(); got != 0 {
			t.Fatalf("inflight after both lanes completed = %d, want 0", got)
		}
		for _, row := range waitWebSocketRows(t, g, 2) {
			if row.Status != http.StatusOK || row.Outcome != outcomeCompleted {
				t.Errorf("row = status:%d outcome:%s, want 200 %s", row.Status, row.Outcome, outcomeCompleted)
			}
		}
	})

	t.Run("does_not_extend_idle_timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("upstream accept: %v", err)
				return
			}
			defer conn.CloseNow()
			if !expectWebSocketFrame(t, ctx, conn, create1) ||
				!writeWebSocketFrame(t, ctx, conn, created1) ||
				!expectWebSocketFrame(t, ctx, conn, create2) ||
				!writeWebSocketFrame(t, ctx, conn, created2) {
				return
			}
			tick := time.NewTicker(40 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-tick.C:
					if conn.Write(ctx, websocket.MessageText, []byte(err500)) != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			}
		})
		g := newGateway(t, "server:\n  idle_timeout: 180ms\nproviders:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
		conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
		if !writeWebSocketFrame(t, ctx, conn, create1) || !expectWebSocketFrame(t, ctx, conn, created1) ||
			!writeWebSocketFrame(t, ctx, conn, create2) || !expectWebSocketFrame(t, ctx, conn, created2) {
			t.FailNow()
		}
		readCtx, readCancel := context.WithTimeout(ctx, time.Second)
		defer readCancel()
		var sawErr int
		for {
			kind, body, err := conn.Read(readCtx)
			if err != nil {
				if readCtx.Err() != nil {
					t.Fatalf("socket stayed open for 1s after %d streamless errors; idle_timeout was extended", sawErr)
				}
				break
			}
			if kind != websocket.MessageText || string(body) != err500 {
				t.Fatalf("unexpected frame %v %q", kind, body)
			}
			sawErr++
		}
		if sawErr == 0 {
			t.Fatal("expected at least one streamless error frame before idle timeout")
		}
		for _, row := range waitWebSocketRows(t, g, 2) {
			if row.Outcome != outcomeTruncated {
				t.Errorf("row outcome = %s, want %s", row.Outcome, outcomeTruncated)
			}
		}
	})
}

// echoSocket is an upstream that answers every create with one event whose
// response id names the upstream and the model it was sent: an error for the
// models "fail" and "failed", only response.created for "hold", otherwise a
// completed response. A POST gets an empty 200.
func echoSocket(t *testing.T, ctx context.Context, name string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			reply(http.StatusOK, `{}`)(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		for {
			_, body, err := conn.Read(ctx)
			if err != nil {
				return
			}
			create := gjson.ParseBytes(body)
			model := create.Get("model").Str
			event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"%s:%s"}}`, name, model)
			switch model {
			case "fail":
				if !writeWebSocketFrame(t, ctx, conn, `{"type":"provider.ping"}`) {
					return
				}
				event = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
			case "failed":
				event = `{"type":"response.failed","response":{"id":"resp_failed","error":{"code":"server_error","message":"it broke"}}}`
			case "hold":
				event = fmt.Sprintf(`{"type":"response.created","response":{"id":"%s:hold"}}`, name)
			}
			if id := create.Get("stream_id"); id.Exists() {
				event, _ = sjson.Set(event, "stream_id", id.Str)
			}
			if conn.Write(ctx, websocket.MessageText, []byte(event)) != nil {
				return
			}
		}
	}
}

func createFrame(model, streamID string) string {
	if streamID == "" {
		return fmt.Sprintf(`{"type":"response.create","model":%q}`, model)
	}
	return fmt.Sprintf(`{"type":"response.create","stream_id":%q,"model":%q}`, streamID, model)
}

func dialResponsesWebSocket(t *testing.T, ctx context.Context, g *gateway, query string, header http.Header) (*websocket.Conn, string) {
	t.Helper()
	conn, resp, err := websocket.Dial(ctx, g.URL+responsesWebSocketPath+query, &websocket.DialOptions{HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn, resp.Header.Get("X-Verbatim-Request-Id")
}

func expectWebSocketFrame(t *testing.T, ctx context.Context, conn *websocket.Conn, want string) bool {
	t.Helper()
	kind, body, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageText || string(body) != want {
		t.Errorf("read frame = %v %q, err = %v, want text %q", kind, body, err, want)
		return false
	}
	return true
}

func expectWebSocketError(t *testing.T, ctx context.Context, conn *websocket.Conn, status int, code, streamID string) {
	t.Helper()
	kind, body, err := conn.Read(ctx)
	event := gjson.ParseBytes(body)
	if err != nil || kind != websocket.MessageText || event.Get("type").Str != "error" || event.Get("status").Int() != int64(status) ||
		event.Get("error.code").Str != code || event.Get("stream_id").Str != streamID {
		t.Fatalf("got %q, err = %v, want error event %d %s on stream %q", body, err, status, code, streamID)
	}
}

func writeWebSocketFrame(t *testing.T, ctx context.Context, conn *websocket.Conn, body string) bool {
	t.Helper()
	if err := conn.Write(ctx, websocket.MessageText, []byte(body)); err != nil {
		t.Errorf("write frame %q: %v", body, err)
		return false
	}
	return true
}

func assertWebSocketOwner(t *testing.T, g *gateway, id, wantModel string) {
	t.Helper()
	if p, model, ok, err := g.store.Owner(id); p != "a" || model != wantModel || !ok || err != nil {
		t.Errorf("owner of %s = %q %q, found = %v, err = %v, want a %q", id, p, model, ok, err, wantModel)
	}
}

func waitWebSocketRows(t *testing.T, g *gateway, count int) []store.Request {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := g.store.Requests(store.RequestFilter{Limit: count + 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == count {
			return rows
		}
		if len(rows) > count || time.Now().After(deadline) {
			t.Fatalf("got %d log rows, want %d", len(rows), count)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

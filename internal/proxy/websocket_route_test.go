package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/legibet/verbatim/internal/affinity"
	"github.com/legibet/verbatim/internal/protocol"
	"github.com/legibet/verbatim/internal/route"
)

func TestWebSocketRoutingReuseDoesNotRotate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newUpstream(t, echoSocket(t, ctx, "a"))
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: bootstrap
    targets: [{provider: a}]
  - model: m
    balance: round_robin
    targets: [{provider: b}, {provider: a, model: mapped}]
affinity:
  fallback: none
  rules:
    - match: {protocol: responses}
      key: [{header: x-session-id}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", http.Header{"X-Session-Id": {"session"}})
	expectSocketCreate(t, ctx, conn, createFrame("bootstrap", ""), `{"type":"response.completed","response":{"id":"a:bootstrap"}}`)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"a:mapped"}}`)
	if got := a.count(); got != 1 {
		t.Fatalf("reuse made %d handshakes to a, want 1", got)
	}
	if pins := g.h.pins.ByEndpoint(); pins["a.responses"] != 2 || len(pins) != 1 {
		t.Errorf("pins after reuse = %v, want both on a.responses", pins)
	}

	fresh, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, fresh, createFrame("m", ""), `{"type":"response.completed","response":{"id":"b:m"}}`)
}

func TestWebSocketRoutingStrictConcurrentReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newUpstream(t, echoSocket(t, ctx, "a"))
	dialed, release := make(chan struct{}, 1), make(chan struct{})
	echoB := echoSocket(t, ctx, "b")
	b := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		dialed <- struct{}{}
		select {
		case <-release:
			echoB(w, r)
		case <-ctx.Done():
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: slow
    targets: [{provider: a, model: hold}]
  - model: m
    balance: round_robin
    targets: [{provider: b}, {provider: a}]
affinity:
  mode: strict
  fallback: none
  rules:
    - match: {model: m}
      key: [{header: x-session-id}]
`)
	header := http.Header{"X-Session-Id": {"shared"}}
	attached, _ := dialResponsesWebSocket(t, ctx, g, "", header)
	expectSocketCreate(t, ctx, attached, createFrame("slow", ""), `{"type":"response.created","response":{"id":"a:hold"}}`)
	pending, _ := dialResponsesWebSocket(t, ctx, g, "", header)
	if !writeWebSocketFrame(t, ctx, pending, createFrame("m", "")) {
		t.FailNow()
	}
	select {
	case <-dialed:
	case <-ctx.Done():
		t.Fatal("expected the first turn to reserve and dial b")
	}

	if !writeWebSocketFrame(t, ctx, attached, createFrame("m", "blocked")) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, attached, http.StatusConflict, "socket_busy", "blocked")
	if pins := g.h.pins.ByEndpoint(); pins["b.responses"] != 1 || len(pins) != 1 {
		t.Errorf("pins during the blocked handshake = %v, want only the reservation for b.responses", pins)
	}
	close(release)
	if !expectWebSocketFrame(t, ctx, pending, `{"type":"response.completed","response":{"id":"b:m"}}`) {
		t.FailNow()
	}

	fresh, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, fresh, createFrame("m", ""), `{"type":"response.completed","response":{"id":"a:m"}}`)
}

func TestWebSocketRoutingOwnerRefreshesMatchingPin(t *testing.T) {
	for _, tc := range []struct {
		name string
		pin  route.TargetID
		keep bool
	}{
		{name: "matching", pin: route.TargetID{Provider: "a", Model: "mapped"}, keep: true},
		{name: "same provider other model", pin: route.TargetID{Provider: "a", Model: "other"}},
		{name: "other provider", pin: route.TargetID{Provider: "b", Model: "m"}},
		{name: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := newUpstream(t, echoSocket(t, ctx, "a"))
			b := newUpstream(t, echoSocket(t, ctx, "b"))
			pins := affinity.NewPins(time.Hour, 2)
			g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, model: mapped}, {provider: b}]
affinity:
  mode: strict
  fallback: none
  rules:
    - key: [{header: x-session-id}]
`, func(opts *Options) { opts.Pins = pins })
			hdr := http.Header{"X-Session-Id": {"session"}}
			key, _, ok := g.h.rt.Load().rules.Key(protocol.Lookup(protocol.Responses), "m", hdr, nil)
			if !ok {
				t.Fatal("missing affinity key")
			}
			session := affinity.PinKey{Protocol: protocol.Responses, Key: key, Model: "m"}
			if tc.pin.Provider != "" {
				pins.Commit(session, tc.pin)
			}
			pins.Commit(affinity.PinKey{Key: "other"}, route.TargetID{Provider: "a"})
			if err := g.store.RecordOwner("original", "a", "mapped"); err != nil {
				t.Fatal(err)
			}
			conn, _ := dialResponsesWebSocket(t, ctx, g, "", hdr)
			expectSocketCreate(t, ctx, conn, `{"type":"response.create","model":"m","previous_response_id":"original"}`,
				`{"type":"response.completed","response":{"id":"a:mapped"}}`)

			if tc.pin.Provider == "" && pins.Len() != 1 {
				t.Fatal("owner continuation created a pin")
			}
			// Inserting a third pin evicts the continuation's pin unless
			// using that owner refreshed it.
			pins.Commit(affinity.PinKey{Key: "new"}, route.TargetID{Provider: "a"})
			if got, found := pins.Get(session); tc.keep != found || (found && got != tc.pin) {
				t.Errorf("session pin = %+v, found = %v, want retained = %v", got, found, tc.keep)
			}
		})
	}
}

func TestWebSocketRoutingOpenBreakerSkipsAttachedProvider(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newUpstream(t, echoSocket(t, ctx, "a"))
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: bootstrap
    targets: [{provider: a}]
  - model: m
    targets: [{provider: a}, {provider: b}]
breaker:
  failure_threshold: 1
  cooldown: 1h
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("bootstrap", ""), `{"type":"response.completed","response":{"id":"a:bootstrap"}}`)
	g.h.rt.Load().breakers.Failure("a.responses", nil)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"b:m"}}`)
	if a.count() != 1 || b.count() != 1 {
		t.Errorf("handshakes to a/b = %d/%d, want 1/1", a.count(), b.count())
	}
}

func TestWebSocketRoutingHalfOpenProbeReusesSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		create     = `{"type":"response.create","model":"m","stream_id":"probe"}`
		created    = `{"type":"response.created","stream_id":"probe","response":{"id":"resp_probe"}}`
		complete   = `{"type":"provider.complete"}`
		completed  = `{"type":"response.completed","stream_id":"probe","response":{"id":"resp_probe"}}`
		bootstrap  = `{"type":"response.completed","response":{"id":"resp_bootstrap"}}`
		notFound   = `{"type":"error","status":404,"error":{"code":"model_not_found","message":"missing"}}`
		second     = `{"type":"response.create","model":"m","stream_id":"second"}`
		secondDone = `{"type":"response.completed","stream_id":"second","response":{"id":"resp_second"}}`
	)
	probeStarted, releaseProbe := make(chan struct{}), make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) || !writeWebSocketFrame(t, ctx, conn, bootstrap) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) || !writeWebSocketFrame(t, ctx, conn, notFound) {
			return
		}
		if !expectWebSocketFrame(t, ctx, conn, create) {
			return
		}
		close(probeStarted)
		select {
		case <-releaseProbe:
		case <-ctx.Done():
			return
		}
		if !writeWebSocketFrame(t, ctx, conn, created) {
			return
		}
		if expectWebSocketFrame(t, ctx, conn, second) && writeWebSocketFrame(t, ctx, conn, secondDone) &&
			expectWebSocketFrame(t, ctx, conn, complete) && writeWebSocketFrame(t, ctx, conn, completed) {
			_, _, _ = conn.Read(ctx)
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	breakers := route.NewBreakers(1, 0)
	g.h.rt.Load().breakers = breakers
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), bootstrap)
	breakers.Failure("a.responses", nil)
	// A non-counted failover error releases the half-open probe without closing or counting.
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), notFound)
	if state := breakers.State("a.responses"); state.State != "half_open" || state.Failures != 1 {
		t.Errorf("breaker after 404 probe = %+v, want half-open with the original failure", state)
	}

	// While the probe awaits its first event, another socket's create is blocked.
	if !writeWebSocketFrame(t, ctx, conn, create) {
		t.FailNow()
	}
	select {
	case <-probeStarted:
	case <-ctx.Done():
		t.Fatal("probe did not reach upstream")
	}
	other, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, other, createFrame("m", "blocked")) {
		t.FailNow()
	}
	expectWebSocketError(t, ctx, other, http.StatusBadGateway, "all_upstreams_open", "blocked")

	// The first committed event closes the breaker immediately, before completion.
	close(releaseProbe)
	if !expectWebSocketFrame(t, ctx, conn, created) {
		t.FailNow()
	}
	if state := breakers.State("a.responses"); state.State != "closed" || state.Failures != 0 {
		t.Errorf("breaker after response.created = %+v, want closed", state)
	}
	expectSocketCreate(t, ctx, conn, second, secondDone)
	expectSocketCreate(t, ctx, conn, complete, completed)
	if got := up.count(); got != 1 {
		t.Errorf("half-open probe made %d handshakes, want 1", got)
	}
}

func expectSocketCreate(t *testing.T, ctx context.Context, conn *websocket.Conn, create, event string) {
	t.Helper()
	if !writeWebSocketFrame(t, ctx, conn, create) || !expectWebSocketFrame(t, ctx, conn, event) {
		t.FailNow()
	}
}

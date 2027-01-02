package proxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/legibet/verbatim/internal/route"
)

func TestWebSocketFailoverBeforeFirstEvent(t *testing.T) {
	const (
		pingFrame = `{"type":"provider.ping"}`
		err429    = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"busy"}}`
		err404    = `{"type":"error","status":404,"error":{"code":"model_not_found","message":"missing"}}`
		err400    = `{"type":"error","status":400,"error":{"code":"model_not_found","message":"unknown provider"}}`
	)
	for _, tc := range []struct {
		name           string
		providerExtra  []string
		headerTimeout  string
		handler        func(t *testing.T, ctx context.Context) http.HandlerFunc
		expectPing     bool
		wantFailures   int
		wantAttemptSt  int64
		wantErrSubstr  string
		wantExcerptSub string
	}{
		{
			name: "eof_after_101",
			handler: func(t *testing.T, ctx context.Context) http.HandlerFunc {
				t.Helper()
				return func(w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("upstream accept: %v", err)
						return
					}
					_, _, _ = conn.Read(ctx)
					conn.CloseNow()
				}
			},
			wantFailures:  1,
			wantErrSubstr: "closed before first event",
		},
		{
			name: "error_event_429",
			handler: func(t *testing.T, ctx context.Context) http.HandlerFunc {
				t.Helper()
				return func(w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("upstream accept: %v", err)
						return
					}
					defer conn.CloseNow()
					if _, _, err := conn.Read(ctx); err == nil {
						writeWebSocketFrame(t, ctx, conn, err429)
					}
				}
			},
			wantFailures:   1,
			wantAttemptSt:  429,
			wantExcerptSub: "rate_limit_exceeded",
		},
		{
			name: "ping_then_404_not_counted",
			handler: func(t *testing.T, ctx context.Context) http.HandlerFunc {
				t.Helper()
				return func(w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("upstream accept: %v", err)
						return
					}
					defer conn.CloseNow()
					if _, _, err := conn.Read(ctx); err == nil {
						writeWebSocketFrame(t, ctx, conn, pingFrame)
						writeWebSocketFrame(t, ctx, conn, err404)
					}
				}
			},
			expectPing:     true,
			wantFailures:   0,
			wantAttemptSt:  404,
			wantExcerptSub: "model_not_found",
		},
		{
			name:          "failover_on_400_not_counted",
			providerExtra: []string{"failover_on: [400]"},
			handler: func(t *testing.T, ctx context.Context) http.HandlerFunc {
				t.Helper()
				return func(w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("upstream accept: %v", err)
						return
					}
					defer conn.CloseNow()
					if _, _, err := conn.Read(ctx); err == nil {
						writeWebSocketFrame(t, ctx, conn, err400)
					}
				}
			},
			wantFailures:   0,
			wantAttemptSt:  400,
			wantExcerptSub: "unknown provider",
		},
		{
			name:          "header_timeout_not_extended_by_pings",
			headerTimeout: "150ms",
			handler: func(t *testing.T, ctx context.Context) http.HandlerFunc {
				t.Helper()
				return func(w http.ResponseWriter, r *http.Request) {
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Errorf("upstream accept: %v", err)
						return
					}
					defer conn.CloseNow()
					if _, _, err := conn.Read(ctx); err != nil {
						return
					}
					tick := time.NewTicker(40 * time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-tick.C:
							if conn.Write(ctx, websocket.MessageText, []byte(pingFrame)) != nil {
								return
							}
						case <-ctx.Done():
							return
						}
					}
				}
			},
			wantFailures:  1,
			wantErrSubstr: "header_timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := newUpstream(t, tc.handler(t, ctx))
			b := newUpstream(t, echoSocket(t, ctx, "b"))
			aEndpoint := fmt.Sprintf("  a:\n    key: key-a\n    endpoints:\n      responses: {base_url: %q, websocket: true", a.URL)
			if tc.headerTimeout != "" {
				aEndpoint += fmt.Sprintf(", header_timeout: %q", tc.headerTimeout)
			}
			aEndpoint += "}\n"
			for _, line := range tc.providerExtra {
				aEndpoint += "    " + line + "\n"
			}
			g := newGateway(t, "providers:\n"+aEndpoint+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets:
      - {provider: a, priority: 1}
      - {provider: b, priority: 2}
affinity:
  rules: [{key: [{header: session-id}]}]
`)
			conn, rid := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
			if !writeWebSocketFrame(t, ctx, conn, createFrame("m", "")) {
				t.FailNow()
			}
			wantCompleted := `{"type":"response.completed","response":{"id":"b:m"}}`
			var sawPing bool
			for {
				kind, body, err := conn.Read(ctx)
				if err != nil {
					t.Fatalf("read frame: %v", err)
				}
				if kind == websocket.MessageText && string(body) == pingFrame {
					sawPing = true
					continue
				}
				if kind != websocket.MessageText || string(body) != wantCompleted {
					t.Fatalf("got %q, want %q", body, wantCompleted)
				}
				break
			}
			if tc.expectPing && !sawPing {
				t.Error("expected provider.ping to pass through before failover")
			}

			row := g.row(t, rid)
			if deref(row.Provider) != "b" || row.Status != http.StatusOK || row.Outcome != "completed" || row.Attempts != 2 {
				t.Fatalf("row = provider:%v status:%d outcome:%s attempts:%d", deref(row.Provider), row.Status, row.Outcome, row.Attempts)
			}
			if row.TTFBMS == nil {
				t.Error("expected ttfb_ms to be recorded")
			}
			if tc.wantAttemptSt != 0 {
				if got := gjson.Get(row.AttemptLog, "0.status").Int(); got != tc.wantAttemptSt {
					t.Errorf("attempt[0].status = %d, want %d (%s)", got, tc.wantAttemptSt, row.AttemptLog)
				}
				if got := gjson.Get(row.AttemptLog, "0.error").Str; got != "" {
					t.Errorf("attempt[0].error = %q, want empty for status event", got)
				}
				if !strings.Contains(gjson.Get(row.AttemptLog, "0.excerpt").Str, tc.wantExcerptSub) {
					t.Errorf("attempt[0].excerpt = %q, want %q", gjson.Get(row.AttemptLog, "0.excerpt").Str, tc.wantExcerptSub)
				}
			}
			if tc.wantErrSubstr != "" {
				if !strings.Contains(gjson.Get(row.AttemptLog, "0.error").Str, tc.wantErrSubstr) {
					t.Errorf("attempt[0].error = %q, want %q", gjson.Get(row.AttemptLog, "0.error").Str, tc.wantErrSubstr)
				}
			}
			if got := gjson.Get(row.AttemptLog, "1.status").Int(); got != 200 {
				t.Errorf("attempt[1].status = %d, want 200 (%s)", got, row.AttemptLog)
			}
			if state := g.h.rt.Load().breakers.State("a.responses"); state.Failures != tc.wantFailures {
				t.Errorf("a.responses failures = %d, want %d", state.Failures, tc.wantFailures)
			}
			if pins := g.h.pins.ByEndpoint(); pins["b.responses"] != 1 || len(pins) != 1 {
				t.Errorf("pins = %v, want committed to b.responses", pins)
			}
			if p, _, ok, err := g.store.Owner("b:m"); err != nil || !ok || p != "b" {
				t.Errorf("owner of b:m = %q ok=%v err=%v, want b", p, ok, err)
			}
		})
	}
}

func TestWebSocketNonFailoverFirstEventCommits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		event      string
		wantStatus int
	}{
		{
			name:       "error_400",
			event:      `{"type":"error","status":400,"error":{"code":"invalid_request","message":"bad param"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "response_failed_without_status",
			event:      `{"type":"response.failed","response":{"id":"resp_failed","error":{"code":"server_error","message":"it broke"}}}`,
			wantStatus: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upstream accept: %v", err)
					return
				}
				defer conn.CloseNow()
				if _, _, err := conn.Read(ctx); err == nil {
					writeWebSocketFrame(t, ctx, conn, tc.event)
					_, _, _ = conn.Read(ctx)
				}
			})
			b := newUpstream(t, echoSocket(t, ctx, "b"))
			g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
			breakers := route.NewBreakers(1, 0)
			g.h.rt.Load().breakers = breakers
			breakers.Failure("a.responses", nil)
			conn, rid := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
			expectSocketCreate(t, ctx, conn, createFrame("m", ""), tc.event)
			if got := b.count(); got != 0 {
				t.Errorf("b got %d handshakes, want 0", got)
			}
			row := g.row(t, rid)
			if row.Status != tc.wantStatus || row.Outcome != "upstream_error_event" || row.Attempts != 1 {
				t.Errorf("row = status:%d outcome:%s attempts:%d", row.Status, row.Outcome, row.Attempts)
			}
			if state := g.h.rt.Load().breakers.State("a.responses"); state.State != "closed" || state.Failures != 0 {
				t.Errorf("a.responses breaker = %+v, want closed", state)
			}
			if pins := g.h.pins.ByEndpoint(); pins["a.responses"] != 1 || len(pins) != 1 {
				t.Errorf("pins = %v, want committed to a.responses", pins)
			}
		})
	}
}

func TestWebSocketExhaustion(t *testing.T) {
	const err429 = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"slow down"}}`
	eofHandler := func(t *testing.T, ctx context.Context) http.HandlerFunc {
		t.Helper()
		return func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("upstream accept: %v", err)
				return
			}
			_, _, _ = conn.Read(ctx)
			conn.CloseNow()
		}
	}
	err429Handler := func(t *testing.T, ctx context.Context) http.HandlerFunc {
		t.Helper()
		return func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("upstream accept: %v", err)
				return
			}
			defer conn.CloseNow()
			if _, _, err := conn.Read(ctx); err == nil {
				writeWebSocketFrame(t, ctx, conn, err429)
			}
		}
	}

	t.Run("eof_then_429_returns_last_event", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		a := newUpstream(t, eofHandler(t, ctx))
		b := newUpstream(t, err429Handler(t, ctx))
		g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
		conn, rid := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
		expectSocketCreate(t, ctx, conn, createFrame("m", ""), err429)
		row := g.row(t, rid)
		if deref(row.Provider) != "b" || row.Status != http.StatusTooManyRequests || row.Outcome != "upstream_error_event" || row.Attempts != 2 || row.TTFBMS == nil {
			t.Errorf("row = provider:%v status:%d outcome:%s attempts:%d ttfb:%v", deref(row.Provider), row.Status, row.Outcome, row.Attempts, row.TTFBMS)
		}
		if g.h.pins.Len() != 0 {
			t.Errorf("exhaustion kept %d pins, want 0", g.h.pins.Len())
		}
	})

	t.Run("429_then_eof_returns_502", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		a := newUpstream(t, err429Handler(t, ctx))
		b := newUpstream(t, eofHandler(t, ctx))
		g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
		conn, rid := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
		if !writeWebSocketFrame(t, ctx, conn, createFrame("m", "s1")) {
			t.FailNow()
		}
		expectWebSocketError(t, ctx, conn, http.StatusBadGateway, "all_upstreams_failed", "s1")
		row := g.row(t, rid)
		if deref(row.Provider) != "b" || row.Status != http.StatusBadGateway || row.Outcome != "gateway_error" || row.Attempts != 2 || row.TTFBMS != nil {
			t.Errorf("row = provider:%v status:%d outcome:%s attempts:%d ttfb:%v", deref(row.Provider), row.Status, row.Outcome, row.Attempts, row.TTFBMS)
		}
		if g.h.pins.Len() != 0 {
			t.Errorf("exhaustion kept %d pins, want 0", g.h.pins.Len())
		}
	})

	t.Run("429_then_open_breaker_returns_429", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		a := newUpstream(t, err429Handler(t, ctx))
		b := newUpstream(t, echoSocket(t, ctx, "b"))
		g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
breaker:
  failure_threshold: 1
  cooldown: 1h
`)
		g.h.rt.Load().breakers.Failure("b.responses", nil)
		conn, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
		expectSocketCreate(t, ctx, conn, createFrame("m", ""), err429)
		row := g.row(t, rid)
		if deref(row.Provider) != "a" || row.Status != http.StatusTooManyRequests || row.Attempts != 1 {
			t.Errorf("row = provider:%v status:%d attempts:%d", deref(row.Provider), row.Status, row.Attempts)
		}
		if b.count() != 0 {
			t.Errorf("skipped provider b got %d handshakes", b.count())
		}
	})
}

func TestWebSocketModelSwitchFailureKeepsAttachedUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const err503 = `{"type":"error","status":503,"error":{"code":"server_error","message":"overloaded"}}`
	a := newUpstream(t, echoSocket(t, ctx, "a"))
	b := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(ctx); err == nil {
			writeWebSocketFrame(t, ctx, conn, err503)
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: ma
    targets: [{provider: a}]
  - model: mb
    targets: [{provider: b}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("ma", ""), `{"type":"response.completed","response":{"id":"a:ma"}}`)
	expectSocketCreate(t, ctx, conn, createFrame("mb", ""), err503)
	// b accepted 101 then failed before commit; a must still be attached without a new dial.
	expectSocketCreate(t, ctx, conn, createFrame("ma", ""), `{"type":"response.completed","response":{"id":"a:ma"}}`)
	if a.count() != 1 || b.count() != 1 {
		t.Errorf("handshakes a/b = %d/%d, want 1/1", a.count(), b.count())
	}
}

func TestWebSocketReusedIdleUpstreamFailover(t *testing.T) {
	for _, tc := range []struct {
		name         string
		secondAction func(t *testing.T, ctx context.Context, conn *websocket.Conn)
		wantFailures int
	}{
		{
			name: "eof_on_second_turn",
			secondAction: func(_ *testing.T, _ context.Context, conn *websocket.Conn) {
				conn.CloseNow()
			},
			wantFailures: 1,
		},
		{
			name: "429_on_second_turn",
			secondAction: func(t *testing.T, ctx context.Context, conn *websocket.Conn) {
				t.Helper()
				writeWebSocketFrame(t, ctx, conn, `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"busy"}}`)
				_, _, _ = conn.Read(ctx)
			},
			wantFailures: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upstream accept: %v", err)
					return
				}
				defer conn.CloseNow()
				if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) ||
					!writeWebSocketFrame(t, ctx, conn, `{"type":"response.completed","response":{"id":"a:1"}}`) {
					return
				}
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
				tc.secondAction(t, ctx, conn)
			})
			b := newUpstream(t, echoSocket(t, ctx, "b"))
			g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
`)
			conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
			expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"a:1"}}`)
			expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"b:m"}}`)
			// Subsequent turn reuses b directly.
			expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"b:m"}}`)
			if a.count() != 1 || b.count() != 1 {
				t.Errorf("handshakes a/b = %d/%d, want 1/1", a.count(), b.count())
			}
			if state := g.h.rt.Load().breakers.State("a.responses"); state.Failures != tc.wantFailures {
				t.Errorf("a.responses failures = %d, want %d", state.Failures, tc.wantFailures)
			}
		})
	}
}

func TestWebSocketInterruptHeldUntilCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		create    = `{"type":"response.create","stream_id":"s1","model":"m"}`
		interrupt = `{"type":"response.interrupt","stream_id":"s1"}`
		created   = `{"type":"response.created","stream_id":"s1","response":{"id":"b:s1"}}`
		completed = `{"type":"response.completed","stream_id":"s1","response":{"id":"b:s1"}}`
	)
	aGotCreate, dropA := make(chan struct{}), make(chan struct{})
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		if expectWebSocketFrame(t, ctx, conn, create) {
			close(aGotCreate)
			select {
			case <-dropA:
			case <-ctx.Done():
			}
		}
		conn.CloseNow()
	})
	b := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if expectWebSocketFrame(t, ctx, conn, create) &&
			writeWebSocketFrame(t, ctx, conn, created) &&
			expectWebSocketFrame(t, ctx, conn, interrupt) &&
			writeWebSocketFrame(t, ctx, conn, completed) {
			_, _, _ = conn.Read(ctx)
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, create) {
		t.FailNow()
	}
	select {
	case <-aGotCreate:
	case <-ctx.Done():
		t.Fatal("a did not receive create")
	}
	// Send interrupt while a is awaiting its first event, then let a fail over to b.
	if !writeWebSocketFrame(t, ctx, conn, interrupt) {
		t.FailNow()
	}
	close(dropA)
	if !expectWebSocketFrame(t, ctx, conn, created) || !expectWebSocketFrame(t, ctx, conn, completed) {
		t.FailNow()
	}
}

func TestWebSocketBusySocketNoFailover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		create1  = `{"type":"response.create","stream_id":"s1","model":"hold"}`
		created1 = `{"type":"response.created","stream_id":"s1","response":{"id":"a:1"}}`
		done1    = `{"type":"response.completed","stream_id":"s1","response":{"id":"a:1"}}`
		create2  = `{"type":"response.create","stream_id":"s2","model":"m"}`
		err429   = `{"type":"error","stream_id":"s2","status":429,"error":{"code":"rate_limit_exceeded","message":"busy"}}`
		finish1  = `{"type":"provider.finish"}`
	)
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if expectWebSocketFrame(t, ctx, conn, create1) &&
			writeWebSocketFrame(t, ctx, conn, created1) &&
			expectWebSocketFrame(t, ctx, conn, create2) &&
			writeWebSocketFrame(t, ctx, conn, err429) &&
			expectWebSocketFrame(t, ctx, conn, finish1) &&
			writeWebSocketFrame(t, ctx, conn, done1) {
			_, _, _ = conn.Read(ctx)
		}
	})
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: hold
    targets: [{provider: a}]
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
	expectSocketCreate(t, ctx, conn, create1, created1)
	// Turn 2 arrives while s1 is in flight: stays on a, gets 429 directly without touching b.
	expectSocketCreate(t, ctx, conn, create2, err429)
	expectSocketCreate(t, ctx, conn, finish1, done1)
	if b.count() != 0 {
		t.Errorf("busy socket dialed b %d times, want 0", b.count())
	}
	if state := g.h.rt.Load().breakers.State("a.responses"); state.Failures != 1 {
		t.Errorf("a.responses failures = %d, want 1", state.Failures)
	}
	// Only hold's pin was committed; m's 429 released its reservation.
	if pins := g.h.pins.Len(); pins != 1 {
		t.Errorf("pins = %d, want 1 (only hold)", pins)
	}
}

func TestWebSocketSameProviderDifferentModelAfter404(t *testing.T) {
	newHandler := func(t *testing.T, ctx context.Context) http.HandlerFunc {
		t.Helper()
		return func(w http.ResponseWriter, r *http.Request) {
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
				model := gjson.GetBytes(body, "model").Str
				if model == "missing" {
					writeWebSocketFrame(t, ctx, conn, `{"type":"error","status":404,"error":{"code":"model_not_found","message":"no such model"}}`)
					return // closes the socket right after 404
				}
				if !writeWebSocketFrame(t, ctx, conn, fmt.Sprintf(`{"type":"response.completed","response":{"id":"a:%s"}}`, model)) {
					return
				}
			}
		}
	}

	for _, tc := range []struct {
		name      string
		bootstrap bool
		wantDials int
	}{
		{name: "trial_connection", bootstrap: false, wantDials: 2},
		{name: "reused_connection_closes_after_404", bootstrap: true, wantDials: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := newUpstream(t, newHandler(t, ctx))
			g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: warm
    targets: [{provider: a}]
  - model: m
    targets:
      - {provider: a, model: missing, priority: 1}
      - {provider: a, model: ok, priority: 2}
`)
			conn, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
			if tc.bootstrap {
				expectSocketCreate(t, ctx, conn, createFrame("warm", ""), `{"type":"response.completed","response":{"id":"a:warm"}}`)
			}
			expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"a:ok"}}`)
			wantRows := 1
			if tc.bootstrap {
				wantRows = 2
			}
			var found bool
			for _, row := range waitWebSocketRows(t, g, wantRows) {
				if row.ClientModel == "m" {
					found = true
					if deref(row.UpstreamModel) != "ok" || row.Attempts != 2 {
						t.Errorf("row = upstream_model:%v attempts:%d, want ok and 2 (rid=%s)", deref(row.UpstreamModel), row.Attempts, rid)
					}
				}
			}
			if !found {
				t.Fatal("missing log row for m")
			}
			if got := a.count(); got != tc.wantDials {
				t.Errorf("handshakes to a = %d, want %d", got, tc.wantDials)
			}
		})
	}
}

func TestWebSocketFirstEventStreamIDMatching(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		untaggedCreated = `{"type":"response.created","response":{"id":"stray"}}`
		untaggedErr429  = `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"busy"}}`
	)
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(ctx); err == nil {
			// Untagged non-error event must not commit lane "s1"; untagged error does match and fails over.
			writeWebSocketFrame(t, ctx, conn, untaggedCreated)
			writeWebSocketFrame(t, ctx, conn, untaggedErr429)
		}
	})
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
`)
	conn, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, createFrame("m", "s1")) {
		t.FailNow()
	}
	if !expectWebSocketFrame(t, ctx, conn, untaggedCreated) ||
		!expectWebSocketFrame(t, ctx, conn, `{"type":"response.completed","response":{"id":"b:m"},"stream_id":"s1"}`) {
		t.FailNow()
	}
	row := g.row(t, rid)
	if deref(row.Provider) != "b" || row.Attempts != 2 {
		t.Errorf("row = provider:%v attempts:%d, want b and 2", deref(row.Provider), row.Attempts)
	}
}

func TestWebSocketBusyTurnDisconnectBeforeFirstEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		create1  = `{"type":"response.create","stream_id":"s1","model":"hold"}`
		created1 = `{"type":"response.created","stream_id":"s1","response":{"id":"a:1"}}`
		create2  = `{"type":"response.create","stream_id":"s2","model":"m"}`
	)
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		if expectWebSocketFrame(t, ctx, conn, create1) &&
			writeWebSocketFrame(t, ctx, conn, created1) &&
			expectWebSocketFrame(t, ctx, conn, create2) {
			conn.CloseNow()
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: hold
    targets: [{provider: a}]
  - model: m
    targets: [{provider: a}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, create1, created1)
	if !writeWebSocketFrame(t, ctx, conn, create2) {
		t.FailNow()
	}
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("expected socket closure after upstream dropped")
	}
	var sawSecond bool
	for _, row := range waitWebSocketRows(t, g, 2) {
		if row.ClientModel == "m" {
			sawSecond = true
			if row.Outcome != "truncated" || gjson.Get(row.AttemptLog, "0.error").Str == "" {
				t.Errorf("uncommitted busy row = outcome:%s attempt_log:%s, want truncated with attempt error", row.Outcome, row.AttemptLog)
			}
		}
	}
	if !sawSecond {
		t.Fatal("missing log row for busy turn m")
	}
	if state := g.h.rt.Load().breakers.State("a.responses"); state.Failures != 1 {
		t.Errorf("a.responses failures = %d, want 1", state.Failures)
	}
}

func TestWebSocketHandshake101DoesNotResetBreaker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		_, _, _ = conn.Read(ctx)
		conn.CloseNow()
	})
	b := newUpstream(t, echoSocket(t, ctx, "b"))
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+websocketProvider("b", b.URL)+`
routes:
  - model: m
    targets: [{provider: a, priority: 1}, {provider: b, priority: 2}]
breaker:
  failure_threshold: 2
  cooldown: 1h
`)
	g.h.rt.Load().breakers.Failure("a.responses", nil)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"b:m"}}`)
	if state := g.h.rt.Load().breakers.State("a.responses"); state.State != "open" || state.Failures != 2 {
		t.Errorf("a.responses breaker = %+v, want open with 2 failures", state)
	}
}

func TestWebSocketIdleUpstreamCloseRedials(t *testing.T) {
	for _, tc := range []struct {
		name      string
		closeConn func(*websocket.Conn)
	}{
		{
			name:      "normal_closure",
			closeConn: func(c *websocket.Conn) { _ = c.Close(websocket.StatusNormalClosure, "idle timeout") },
		},
		{
			name:      "abrupt_eof",
			closeConn: func(c *websocket.Conn) { _ = c.CloseNow() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const (
				turn1     = `{"type":"response.create","model":"m","input":"hi"}`
				done1     = `{"type":"response.completed","response":{"id":"resp_1"}}`
				turn2     = `{"type":"response.create","model":"m","previous_response_id":"resp_1","input":"again"}`
				done2     = `{"type":"response.completed","response":{"id":"resp_2"}}`
				interrupt = `{"type":"response.interrupt","stream_id":"s1"}`
			)
			var handshakes atomic.Int32
			firstClosed := make(chan struct{})
			a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Errorf("upstream accept: %v", err)
					return
				}
				defer conn.CloseNow()
				if handshakes.Add(1) == 1 {
					if expectWebSocketFrame(t, ctx, conn, turn1) && writeWebSocketFrame(t, ctx, conn, done1) {
						tc.closeConn(conn)
						close(firstClosed)
					}
					return
				}
				if expectWebSocketFrame(t, ctx, conn, turn2) && writeWebSocketFrame(t, ctx, conn, done2) {
					_, _, _ = conn.Read(ctx)
				}
			})
			g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
affinity:
  rules: [{key: [{header: session-id}]}]
`)
			conn, _ := dialResponsesWebSocket(t, ctx, g, "", http.Header{"Session-Id": {"s"}})
			expectSocketCreate(t, ctx, conn, turn1, done1)
			select {
			case <-firstClosed:
			case <-ctx.Done():
				t.Fatal("first upstream did not close")
			}
			// Allow the gateway's upstream reader to observe EOF and detach.
			time.Sleep(25 * time.Millisecond)

			// Non-create frame while detached returns 400 invalid_request and keeps the socket open.
			if !writeWebSocketFrame(t, ctx, conn, interrupt) {
				t.FailNow()
			}
			expectWebSocketError(t, ctx, conn, http.StatusBadRequest, "invalid_request", "s1")

			// Next response.create redials a fresh upstream connection and succeeds.
			expectSocketCreate(t, ctx, conn, turn2, done2)
			if got := a.count(); got != 2 {
				t.Errorf("upstream handshakes = %d, want 2", got)
			}
			for _, row := range waitWebSocketRows(t, g, 2) {
				if row.Outcome != outcomeCompleted || deref(row.Provider) != "a" {
					t.Errorf("unexpected row: provider=%v outcome=%s", deref(row.Provider), row.Outcome)
				}
			}
			waitInflightZero(t, g)
		})
	}
}

func TestWebSocketPostFailoverUpstreamCloseRedials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		done1  = `{"type":"response.completed","response":{"id":"a:1"}}`
		err503 = `{"type":"error","status":503,"error":{"code":"server_error","message":"overloaded"}}`
		done3  = `{"type":"response.completed","response":{"id":"a:3"}}`
	)
	var handshakes atomic.Int32
	firstClosed := make(chan struct{})
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if handshakes.Add(1) == 1 {
			if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) || !writeWebSocketFrame(t, ctx, conn, done1) {
				return
			}
			if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) || !writeWebSocketFrame(t, ctx, conn, err503) {
				return
			}
			_ = conn.Close(websocket.StatusGoingAway, "overloaded")
			close(firstClosed)
			return
		}
		if expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) && writeWebSocketFrame(t, ctx, conn, done3) {
			_, _, _ = conn.Read(ctx)
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
breaker:
  failure_threshold: 5
  cooldown: 1h
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), done1)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), err503)
	select {
	case <-firstClosed:
	case <-ctx.Done():
		t.Fatal("first upstream did not close after 503")
	}
	time.Sleep(25 * time.Millisecond)

	// Client socket stayed open and redials on turn 3.
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), done3)
	if got := a.count(); got != 2 {
		t.Errorf("upstream handshakes = %d, want 2", got)
	}
	var completed, errEvents int
	for _, row := range waitWebSocketRows(t, g, 3) {
		switch row.Outcome {
		case outcomeCompleted:
			completed++
		case outcomeErrorEvent:
			errEvents++
			if row.Status != http.StatusServiceUnavailable {
				t.Errorf("error event status = %d, want 503", row.Status)
			}
		default:
			t.Errorf("unexpected row outcome = %s", row.Outcome)
		}
	}
	if completed != 2 || errEvents != 1 {
		t.Errorf("outcomes completed=%d error_event=%d, want 2 and 1", completed, errEvents)
	}
	waitInflightZero(t, g)
}

func TestWebSocketActiveTurnNormalCloseTruncates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const (
		create  = `{"type":"response.create","model":"m"}`
		created = `{"type":"response.created","response":{"id":"resp_active"}}`
	)
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if expectWebSocketFrame(t, ctx, conn, create) && writeWebSocketFrame(t, ctx, conn, created) {
			_ = conn.Close(websocket.StatusNormalClosure, "upstream closing mid-turn")
		}
	})
	g := newGateway(t, "providers:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	conn, rid := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, create, created)
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("read after active-turn normal close = %v, want StatusNormalClosure", err)
	}
	if !g.h.Wait(time.Second) {
		t.Fatal("gateway handler did not exit after active-turn close")
	}
	row := g.row(t, rid)
	if row.Outcome != "truncated" {
		t.Errorf("outcome = %s, want truncated", row.Outcome)
	}
	if got := g.h.inflight.Load(); got != 0 {
		t.Errorf("inflight = %d, want 0", got)
	}
}

func TestWebSocketIdleClientWriteErrorClosesSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	startFlood := make(chan struct{})
	upDone := make(chan error, 1)
	pad := strings.Repeat("x", 256<<10)
	pingFrame := fmt.Sprintf(`{"type":"provider.ping","pad":%q}`, pad)
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upstream accept: %v", err)
			return
		}
		defer conn.CloseNow()
		if !expectWebSocketFrame(t, ctx, conn, createFrame("m", "")) ||
			!writeWebSocketFrame(t, ctx, conn, `{"type":"response.completed","response":{"id":"a:1"}}`) {
			return
		}
		select {
		case <-startFlood:
		case <-ctx.Done():
			return
		}
		for {
			if err := conn.Write(ctx, websocket.MessageText, []byte(pingFrame)); err != nil {
				upDone <- err
				return
			}
		}
	})
	g := newGateway(t, "server:\n  idle_timeout: 150ms\nproviders:\n"+websocketProvider("a", a.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	expectSocketCreate(t, ctx, conn, createFrame("m", ""), `{"type":"response.completed","response":{"id":"a:1"}}`)

	// Stop reading on the client socket while the idle upstream sends non-turn
	// frames. Once the loopback buffer fills, writing to s.client times out and
	// produces a clientWriteError, which must tear down the socket rather than
	// detaching the upstream.
	close(startFlood)
	if !g.h.Wait(3 * time.Second) {
		t.Fatal("gateway did not tear down idle socket after clientWriteError")
	}
	select {
	case err := <-upDone:
		if err == nil {
			t.Error("expected upstream write to fail when gateway closed socket")
		}
	case <-ctx.Done():
		t.Fatal("upstream handler did not exit")
	}
	waitInflightZero(t, g)
}

func waitInflightZero(t *testing.T, g *gateway) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		if g.h.inflight.Load() == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("inflight = %d, want 0", g.h.inflight.Load())
		}
	}
}

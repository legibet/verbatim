package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"
)

func TestResponsesWebSocketControlAtCapacity(t *testing.T) {
	const (
		create    = `{"type":"response.create","stream_id":"active","model":"m"}`
		created   = `{"type":"response.created","stream_id":"active","response":{"id":"resp_1"}}`
		control   = `{ "type": "provider.client_event", "value": [ 3 ] }`
		interrupt = `{ "stream_id": "active", "type": "response.interrupt" }`
		completed = `{"type":"response.completed","stream_id":"active","response":{"id":"resp_1"}}`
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
		if expectWebSocketFrame(t, ctx, conn, create) &&
			writeWebSocketFrame(t, ctx, conn, created) &&
			expectWebSocketFrame(t, ctx, conn, control) &&
			expectWebSocketFrame(t, ctx, conn, interrupt) {
			writeWebSocketFrame(t, ctx, conn, completed)
		}
	})
	g := newGateway(t, "server:\n  max_inflight: 1\nproviders:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	conn, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, conn, create) || !expectWebSocketFrame(t, ctx, conn, created) {
		t.FailNow()
	}
	for _, tc := range []struct {
		frame, streamID string
	}{
		{create, "active"},
		{`{"type":"response.interrupt","stream_id":"other"}`, "other"},
		{`{"type":"provider.client_event","stream_id":"active","value":"` + strings.Repeat("x", 64<<10) + `"}`, "active"},
	} {
		if !writeWebSocketFrame(t, ctx, conn, tc.frame) {
			t.FailNow()
		}
		expectWebSocketError(t, ctx, conn, http.StatusServiceUnavailable, "too_many_inflight", tc.streamID)
	}
	if !writeWebSocketFrame(t, ctx, conn, control) ||
		!writeWebSocketFrame(t, ctx, conn, interrupt) ||
		!expectWebSocketFrame(t, ctx, conn, completed) {
		t.FailNow()
	}
}

func TestResponsesWebSocketRefusedFragmentDoesNotHoldSlot(t *testing.T) {
	const (
		create    = `{"type":"response.create","model":"m"}`
		created   = `{"type":"response.created","response":{"id":"resp_1"}}`
		completed = `{"type":"response.completed","response":{"id":"resp_1"}}`
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finish := make(chan struct{})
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
		if !expectWebSocketFrame(t, ctx, conn, create) || !writeWebSocketFrame(t, ctx, conn, created) {
			return
		}
		select {
		case <-finish:
			writeWebSocketFrame(t, ctx, conn, completed)
		case <-ctx.Done():
		}
	})
	g := newGateway(t, "server:\n  max_inflight: 1\nproviders:\n"+websocketProvider("a", up.URL)+`
routes:
  - model: m
    targets: [{provider: a}]
`)
	busy, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	slow, _ := dialResponsesWebSocket(t, ctx, g, "", nil)
	if !writeWebSocketFrame(t, ctx, busy, create) || !expectWebSocketFrame(t, ctx, busy, created) {
		t.FailNow()
	}
	writer, err := slow.Writer(ctx, websocket.MessageText)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, `{"type":"response.create","stream_id":"slow","model":`+strings.Repeat(" ", 64<<10)); err != nil {
		t.Fatal(err)
	}
	refusal := make(chan error, 1)
	go func() {
		kind, body, err := slow.Read(ctx)
		event := gjson.ParseBytes(body)
		if err == nil && (kind != websocket.MessageText || event.Get("error.code").Str != "too_many_inflight" ||
			event.Get("stream_id").Str != "slow") {
			err = fmt.Errorf("expected too_many_inflight on stream slow, got %q", body)
		}
		refusal <- err
	}()
	// A pong confirms the gateway consumed the first data frame while blocked
	// on the rest of the message.
	if err := slow.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	close(finish)
	if !expectWebSocketFrame(t, ctx, busy, completed) {
		t.FailNow()
	}
	if res := g.post(t, responsesWebSocketPath, `{"model":"m"}`); res.status != http.StatusOK {
		t.Errorf("HTTP request during discard = %d %s, want 200", res.status, res.body)
	}
	if _, err := io.WriteString(writer, `"m"}`); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-refusal; err != nil {
		t.Fatal(err)
	}
}

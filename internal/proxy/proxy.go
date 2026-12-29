// Package proxy is the data plane: it serves the protocol entry points, runs
// the attempt loop with failover, circuit breaking, session affinity and
// response ownership, streams the committed response back unchanged, and
// records one log row per request. The behavior is specified in docs/.
package proxy

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/legibet/verbatim/internal/affinity"
	"github.com/legibet/verbatim/internal/config"
	"github.com/legibet/verbatim/internal/models"
	"github.com/legibet/verbatim/internal/pricing"
	"github.com/legibet/verbatim/internal/protocol"
	"github.com/legibet/verbatim/internal/route"
	"github.com/legibet/verbatim/internal/store"
)

// Options are the gateway's collaborators that outlive a configuration.
type Options struct {
	Config  *config.Config // the initial configuration; SetConfig replaces it
	Models  *models.Cache  // the model lists for Config
	Pins    *affinity.Pins
	Store   *store.Store
	Pricing *pricing.Table // initial table; SetPricing replaces it; nil prices nothing
}

// Handler serves the data plane: the protocol entry points, the model
// listings, /healthz, and the Responses operations verbatim rejects. The UI
// is mounted next to it by the caller.
type Handler struct {
	rt      atomic.Pointer[runtime]
	pins    *affinity.Pins
	store   *store.Store
	pricing atomic.Pointer[pricing.Table]
	// inflight counts forwarded requests against server.max_inflight. It
	// lives here rather than in the runtime so that requests still running
	// after a reload keep counting.
	inflight      atomic.Int64
	draining      atomic.Bool    // shutdown persists across configuration swaps
	exchanges     sync.WaitGroup // forwarded requests that have not yet recorded their row
	mux           *http.ServeMux
	socketContext context.Context // cancelled to cut every WebSocket
	closeSockets  context.CancelCauseFunc
}

// compiledOverride is a config.Override with Set.Value marshaled once at
// SetConfig time instead of on every request attempt.
type compiledOverride struct {
	isSet bool
	path  string
	raw   []byte
	err   error
}

// runtime is everything the handler builds from one configuration. A reload
// replaces it whole; a request keeps the one it started with, so its attempts
// and limits all come from one configuration.
type runtime struct {
	cfg       *config.Config
	routes    *route.Table
	rules     *affinity.Rules
	breakers  *route.Breakers
	models    *models.Cache
	overrides map[string][]compiledOverride
	// transports holds each endpoint's transport, by config.EndpointName;
	// endpoints with the same header_timeout share one, and with it their
	// idle connections.
	transports   map[string]*http.Transport
	socketClient *http.Client // nil unless an endpoint enables WebSocket
	// retired is closed, by retire, when a newer configuration replaces this
	// one or the gateway shuts down. A WebSocket accepted under it then
	// closes as soon as it has no response in flight.
	retired chan struct{}
	retire  func()
}

// New builds the handler for o.Config.
func New(o Options) *Handler {
	h := &Handler{
		pins:  o.Pins,
		store: o.Store,
		mux:   http.NewServeMux(),
	}
	h.socketContext, h.closeSockets = context.WithCancelCause(context.Background())
	h.SetConfig(o.Config, o.Models)
	h.pricing.Store(o.Pricing)

	h.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	h.mux.HandleFunc("GET /v1/models", h.listModels)
	h.mux.HandleFunc("GET /v1/responses", h.responsesSocket)
	// Responses resource operations are not supported (docs/forwarding.md).
	for _, pattern := range []string{
		"GET /v1/responses/{id}",
		"DELETE /v1/responses/{id}",
		"POST /v1/responses/{id}/cancel",
		"GET /v1/responses/{id}/input_items",
		"POST /v1/responses/compact",
	} {
		h.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, protocol.Lookup(protocol.Responses), http.StatusNotFound, "unsupported_operation",
				r.Method+" "+r.URL.Path+" is not supported by verbatim")
		})
	}
	h.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	return h
}

// SetConfig installs a configuration, validated by config.Load, and the model
// lists built for it. Requests already running finish under the previous
// one, and so do the responses in flight on a WebSocket, which closes after
// them. Pins are kept; breaker state and upstream connections start afresh.
func (h *Handler) SetConfig(cfg *config.Config, mc *models.Cache) {
	// A transport never asks for or decodes a content encoding, so the client
	// gets the provider's bytes, and it is used directly rather than through
	// a Client, so redirects are forwarded, not followed.
	byTimeout := map[time.Duration]*http.Transport{}
	transports := map[string]*http.Transport{}
	overrides := make(map[string][]compiledOverride, len(cfg.Providers))
	var socketClient *http.Client
	for name, p := range cfg.Providers {
		if len(p.Overrides) > 0 {
			ops := make([]compiledOverride, len(p.Overrides))
			for i, o := range p.Overrides {
				if o.Set != nil {
					raw, err := json.Marshal(o.Set.Value)
					ops[i] = compiledOverride{isSet: true, path: o.Set.Path, raw: raw, err: err}
				} else {
					ops[i] = compiledOverride{path: o.Delete}
				}
			}
			overrides[name] = ops
		}
		for proto, e := range p.Endpoints {
			d := e.HeaderTimeout.Std()
			if byTimeout[d] == nil {
				t := http.DefaultTransport.(*http.Transport).Clone()
				t.DisableCompression = true
				t.ResponseHeaderTimeout = d
				t.MaxIdleConnsPerHost = 32
				byTimeout[d] = t
			}
			transports[config.EndpointName(name, proto)] = byTimeout[d]
			if e.Websocket && socketClient == nil {
				socketClient = newSocketClient()
			}
		}
	}
	retired := make(chan struct{})
	old := h.rt.Swap(&runtime{
		cfg:          cfg,
		routes:       route.New(cfg),
		rules:        affinity.NewRules(cfg.Affinity),
		breakers:     route.NewBreakers(cfg.Breaker.FailureThreshold, cfg.Breaker.Cooldown.Std()),
		models:       mc,
		overrides:    overrides,
		transports:   transports,
		socketClient: socketClient,
		retired:      retired,
		retire:       sync.OnceFunc(func() { close(retired) }),
	})
	if old != nil {
		old.retire()
	}
}

// Config returns the configuration new requests are served with.
func (h *Handler) Config() *config.Config { return h.rt.Load().cfg }

// DrainWebSockets closes every WebSocket that has no response in flight, and
// the others as their responses end. http.Server.Shutdown leaves upgraded
// connections to the handler that took them.
func (h *Handler) DrainWebSockets() {
	h.draining.Store(true)
	h.rt.Load().retire()
}

// CloseWebSockets cuts the WebSockets that are still open.
func (h *Handler) CloseWebSockets() { h.closeSockets(errShutdown) }

// acquireSlot reserves capacity before buffering an HTTP body or a WS message.
func (h *Handler) acquireSlot(limit int) bool {
	for n := h.inflight.Load(); n < int64(limit); n = h.inflight.Load() {
		if h.inflight.CompareAndSwap(n, n+1) {
			return true
		}
	}
	return false
}

// ServeHTTP tags every response with a request id, sends the protocol entry
// points to the attempt loop, and everything else to the internal mux.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := newRequestID()
	w.Header().Set("X-Verbatim-Request-Id", id)
	if p, op, ok := protocol.MatchPath(r.Method, r.URL.Path); ok {
		h.forward(w, r, id, p, op)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// Wait waits, at most timeout, until every forwarded request has handed its
// log row to the store, and reports whether they all did. A server that cut
// connections at shutdown calls it before closing the store, so that the
// handlers still finishing do not lose their rows.
func (h *Handler) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		h.exchanges.Wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// SetPricing replaces the price table used for new log rows.
func (h *Handler) SetPricing(t *pricing.Table) { h.pricing.Store(t) }

// Pricing returns the price table new log rows are priced with.
func (h *Handler) Pricing() *pricing.Table { return h.pricing.Load() }

// Models returns the model lists of the configuration being served.
func (h *Handler) Models() *models.Cache { return h.rt.Load().models }

// Stats returns a snapshot of the gateway's in-memory state.
func (h *Handler) Stats() Stats {
	rt := h.rt.Load()
	return Stats{
		Breakers:   rt.breakers.Snapshot(),
		Pins:       h.pins.ByEndpoint(),
		PinsTotal:  h.pins.Len(),
		Models:     rt.models.States(),
		LogDropped: h.store.Dropped(),
	}
}

// authorized checks the client key (docs/forwarding.md): any carrier
// matching is enough.
func (rt *runtime) authorized(r *http.Request) bool {
	key := []byte(rt.cfg.Server.APIKey)
	if len(key) == 0 {
		return true
	}
	match := func(v string) bool { return v != "" && subtle.ConstantTimeCompare([]byte(v), key) == 1 }
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") && match(token) {
		return true
	}
	return match(r.Header.Get("X-Api-Key")) || match(r.Header.Get("X-Goog-Api-Key"))
}

// listModels serves the OpenAI/Anthropic superset listing (docs/routing.md).
func (h *Handler) listModels(w http.ResponseWriter, r *http.Request) {
	rt := h.rt.Load()
	if !rt.authorized(r) {
		writeError(w, protocol.Lookup(protocol.Chat), http.StatusUnauthorized, "unauthenticated", "missing or invalid API key")
		return
	}
	type model struct {
		ID          string `json:"id"`
		Object      string `json:"object"`
		Created     int64  `json:"created"`
		OwnedBy     string `json:"owned_by"`
		Type        string `json:"type"`
		DisplayName string `json:"display_name"`
		CreatedAt   string `json:"created_at"`
	}
	names := rt.models.Names(r.Context())
	data := make([]model, 0, len(names))
	for _, n := range names {
		data = append(data, model{ID: n.Name, Object: "model", OwnedBy: "verbatim", Type: "model", DisplayName: n.Name, CreatedAt: "1970-01-01T00:00:00Z"})
	}
	var first, last *string
	if len(names) > 0 {
		first, last = &names[0].Name, &names[len(names)-1].Name
	}
	writeJSON(w, http.StatusOK, struct {
		Object  string  `json:"object"`
		Data    []model `json:"data"`
		HasMore bool    `json:"has_more"`
		FirstID *string `json:"first_id"`
		LastID  *string `json:"last_id"`
	}{"list", data, false, first, last})
}

// writeError writes a verbatim-generated error in the protocol's native
// shape, marked with x-verbatim-error (docs/forwarding.md).
func writeError(w http.ResponseWriter, p protocol.Protocol, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Verbatim-Error", code)
	w.WriteHeader(status)
	w.Write(p.ErrorBody(status, code, msg))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

package models

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/legibet/verbatim/internal/config"
)

// provider serves GET /models with the pages given, keyed by the after_id
// query parameter, and records the headers of the last request.
type provider struct {
	*httptest.Server
	header atomic.Pointer[http.Header]
	fail   atomic.Bool
	hits   atomic.Int64 // requests served
}

func newProvider(t *testing.T, pages map[string]string) *provider {
	t.Helper()
	p := &provider{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		h := r.Header.Clone()
		p.header.Store(&h)
		body, ok := pages[r.URL.Query().Get("after_id")]
		if p.fail.Load() || !strings.HasSuffix(r.URL.Path, "/models") || !ok {
			w.WriteHeader(500)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(p.Close)
	return p
}

func openai(ids ...string) string {
	s := `{"object":"list","data":[`
	for i, id := range ids {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf(`{"id":%q,"object":"model"}`, id)
	}
	return s + "]}"
}

func TestNamesAndFetch(t *testing.T) {
	chat := newProvider(t, map[string]string{"": openai("gpt-4o", "gpt-5", "o3", "gpt-5", "kimi-k3")})
	anth := newProvider(t, map[string]string{
		"":         `{"data":[{"id":"claude-a"},{"id":"claude-b"}],"has_more":true,"last_id":"claude-b"}`,
		"claude-b": `{"data":[{"id":"claude-c"},{"id":"gpt-6"}],"has_more":false,"last_id":"gpt-6"}`,
	})
	prefixed := newProvider(t, map[string]string{"": openai("openai/gpt-7", "openai/gpt-5", "openai/gpt-4x", "openai/o3", "other/gpt-8")})
	rewrite := newProvider(t, map[string]string{"": openai("fixed")})
	unused := newProvider(t, map[string]string{"": openai("kimi-k3")})

	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  multi:
    key: km
    endpoints:
      chat: {base_url: %s}
      anthropic: {base_url: %s}
  prefixed: {key: kp, endpoints: {chat: {base_url: %s}}}
  rewrite: {key: kr, headers: {x-extra: "1", x-drop: null}, endpoints: {chat: {base_url: %s}}}
  unused: {key: ku, endpoints: {chat: {base_url: %s}}}
routes:
  - model: kimi-k3
    targets: [{provider: unused}]
  - model: kimi-k4
    targets: [{provider: unused}]
  - model: "gpt-4*"
    discover: false
    targets: [{provider: unused}]
  - model: "gpt-*"
    targets: [{provider: multi}, {provider: prefixed, model: "openai/gpt-*"}, {provider: rewrite, model: fixed}]
  - model: "claude-*"
    targets: [{provider: multi.anthropic}, {provider: rewrite, model: fixed}]
  - model: "*"
    discover: false
    targets: [{provider: multi.chat}]
`, chat.URL, anth.URL, prefixed.URL, rewrite.URL, unused.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg, time.Minute, time.Second)
	var fetched []string
	for _, e := range c.endpoints {
		fetched = append(fetched, e.name())
	}
	if want := []string{"multi.anthropic", "multi.chat", "prefixed.chat", "rewrite.chat", "unused.chat"}; !slices.Equal(fetched, want) {
		t.Fatalf("endpoints to fetch = %v, want %v", fetched, want)
	}
	if got := names(c); !slices.Equal(got, []string{"kimi-k3", "kimi-k4"}) {
		t.Errorf("before any fetch: %v", got)
	}
	for _, e := range c.endpoints {
		if err := c.refresh(context.Background(), e); err != nil {
			t.Fatalf("%s: %v", e.name(), err)
		}
	}

	// A provider target reads every endpoint's list, in protocol order:
	// multi's anthropic list gives gpt-6 under gpt-*, its chat list gpt-5.
	// gpt-4o belongs to the earlier gpt-4* route; o3 matches no pattern;
	// prefixed's ids map back through openai/gpt-* to gpt-7 and gpt-5 (already
	// listed) and gpt-4x (owned by gpt-4*); the others do not match it.
	want := []string{"kimi-k3", "kimi-k4", "gpt-6", "gpt-5", "gpt-7", "claude-a", "claude-b", "claude-c"}
	if got := names(c); !slices.Equal(got, want) {
		t.Errorf("Names() = %v\nwant %v", got, want)
	}
	// rewrite lists fixed, so it serves every gpt-* name on chat. multi.chat
	// lists neither gpt-6 nor gpt-7, and no endpoint lists kimi-k4.
	for _, l := range c.Names(context.Background()) {
		var want []string
		switch l.Name {
		case "kimi-k3":
			want = []string{"chat kimi-k3 unused:kimi-k3"}
		case "kimi-k4":
			want = nil
		case "gpt-6":
			want = []string{"chat gpt-* rewrite:fixed", "anthropic gpt-* multi:gpt-6"}
		case "gpt-5":
			want = []string{"chat gpt-* multi:gpt-5 prefixed:openai/gpt-5 rewrite:fixed"}
		default:
			continue
		}
		var got []string
		for _, s := range l.Served {
			g := string(s.Protocol) + " " + s.Route
			for _, cand := range s.Targets {
				g += " " + cand.Provider + ":" + cand.Model
			}
			got = append(got, g)
		}
		if !slices.Equal(got, want) {
			t.Errorf("Names() %s: %q, want %q", l.Name, got, want)
		}
	}

	if h := rewrite.header.Load(); h == nil || h.Get("x-extra") != "1" {
		t.Error("a fixed-model target's endpoint was not fetched with its headers")
	}

	h := *chat.header.Load()
	if h.Get("Authorization") != "Bearer km" {
		t.Errorf("chat auth: %v", h)
	}
	h = *anth.header.Load()
	if h.Get("X-Api-Key") != "km" || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("Authorization") != "" {
		t.Errorf("anthropic headers: %v", h)
	}
	states := c.States()
	if s := states["multi.chat"]; len(states) != 5 || s.Fetched.IsZero() || s.Err != "" {
		t.Errorf("States() = %v", states)
	}

	// A failed refresh keeps the previous list and records the error; the
	// next success clears it.
	chat.fail.Store(true)
	c.Refresh(context.Background())
	if got := names(c); !slices.Equal(got, want) {
		t.Errorf("after a failed refresh: %v", got)
	}
	if s := c.States()["multi.chat"]; s.Fetched.IsZero() || !strings.Contains(s.Err, "HTTP 500") {
		t.Errorf("after a failed refresh: %+v", s)
	}
	chat.fail.Store(false)
	c.Refresh(context.Background())
	if s := c.States()["multi.chat"]; s.Err != "" {
		t.Errorf("after a successful refresh: %+v", s)
	}
}

func TestStartWarms(t *testing.T) {
	p := newProvider(t, map[string]string{"": openai("m-1")})
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "m-*"
    targets: [{provider: p}]
`, p.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg, time.Minute, time.Second)
	ctx := t.Context()
	c.Start(ctx)
	// Names called right after Start waits for the first fetch.
	if got := names(c); !slices.Equal(got, []string{"m-1"}) {
		t.Errorf("Names() = %v", got)
	}
}

func TestNamesDiscoversResponsesWebsocket(t *testing.T) {
	httpOnly := newProvider(t, map[string]string{"": openai("gpt-http", "gpt-both")})
	websocket := newProvider(t, map[string]string{"": openai("ws/gpt-socket", "ws/gpt-both")})
	shadowed := newProvider(t, map[string]string{"": openai("gpt-shadowed")})
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  http: {key: k, endpoints: {responses: {base_url: %s}}}
  socket: {key: k, endpoints: {responses: {base_url: %s, websocket: true}}}
  shadowed: {key: k, endpoints: {responses: {base_url: %s}}}
routes:
  - model: "gpt-*"
    targets: [{provider: http}]
  - model: "*"
    targets: [{provider: shadowed}, {provider: socket, model: "ws/*"}]
`, httpOnly.URL, websocket.URL, shadowed.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}

	c := New(cfg, time.Minute, time.Second)
	c.Refresh(t.Context())
	listed := c.Names(t.Context())
	var got []string
	for _, l := range listed {
		got = append(got, l.Name)
	}
	if want := []string{"gpt-http", "gpt-both", "gpt-socket"}; !slices.Equal(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	for _, want := range []struct {
		index                     int
		route, provider, upstream string
	}{
		{1, "gpt-*", "http", "gpt-both"},
		{2, "*", "socket", "ws/gpt-socket"},
	} {
		l := listed[want.index]
		if len(l.Served) != 1 || l.Served[0].Protocol != "responses" || l.Served[0].Route != want.route ||
			len(l.Served[0].Targets) != 1 || l.Served[0].Targets[0].Provider != want.provider ||
			l.Served[0].Targets[0].Model != want.upstream {
			t.Errorf("Names() %s: served = %+v, want responses %s %s:%s", l.Name, l.Served, want.route, want.provider, want.upstream)
		}
	}
}

func TestNamesSkipsEmptyName(t *testing.T) {
	// Under "*" with model "local/*", the listed "local/" maps back to "".
	p := newProvider(t, map[string]string{"": openai("local/", "local/llama3")})
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "*"
    targets: [{provider: p, model: "local/*"}]
`, p.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg, time.Minute, time.Second)
	if err := c.refresh(context.Background(), endpoint{"p", "chat"}); err != nil {
		t.Fatal(err)
	}
	if got := names(c); !slices.Equal(got, []string{"llama3"}) {
		t.Errorf("Names() = %q", got)
	}
}

// A Gemini list is paged by pageToken, names its models "models/{id}", and
// is asked for with the key in x-goog-api-key.
func TestFetchGeminiList(t *testing.T) {
	var keys []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("X-Goog-Api-Key")+r.Header.Get("Authorization"))
		switch {
		case r.URL.Path != "/v1beta/models":
			w.WriteHeader(404)
		case r.URL.Query().Get("pageToken") == "":
			io.WriteString(w, `{"models":[{"name":"models/gemini-4-carbon"},{"name":"models/gemini-embedding-001"}],"nextPageToken":"p2"}`)
		case r.URL.Query().Get("pageToken") == "p2":
			io.WriteString(w, `{"models":[{"name":"models/gemini-4-neon"}]}`)
		}
	}))
	defer up.Close()
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  google: {key: kg, endpoints: {gemini: {base_url: %s}}}
routes:
  - model: "gemini-4-*"
    targets: [{provider: google}]
`, up.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg, time.Minute, time.Second)
	if err := c.refresh(context.Background(), endpoint{"google", "gemini"}); err != nil {
		t.Fatal(err)
	}
	if got := names(c); !slices.Equal(got, []string{"gemini-4-carbon", "gemini-4-neon"}) {
		t.Errorf("Names() = %q", got)
	}
	if !slices.Equal(keys, []string{"kg", "kg"}) {
		t.Errorf("credentials sent = %q", keys)
	}
}

// A provider's configured Accept-Encoding must not leave discovery with
// compressed bytes: the transport negotiates and decodes the list itself.
func TestFetchDecompresses(t *testing.T) {
	var asked atomic.Value
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Header.Get("Accept-Encoding"))
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			io.WriteString(w, openai("m-1", "m-2"))
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		io.WriteString(zw, openai("m-1", "m-2"))
		zw.Close()
	}))
	t.Cleanup(p.Close)
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, headers: {Accept-Encoding: gzip}, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "m-*"
    targets: [{provider: p}]
`, p.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg, time.Minute, time.Second)
	if err := c.refresh(context.Background(), endpoint{"p", "chat"}); err != nil {
		t.Fatal(err)
	}
	if got := names(c); !slices.Equal(got, []string{"m-1", "m-2"}) {
		t.Errorf("Names() = %v", got)
	}
	if got := asked.Load(); got != "gzip" {
		t.Errorf("provider was asked for Accept-Encoding %q, want the transport's gzip", got)
	}
}

func TestAuthorize(t *testing.T) {
	v := "set"
	h := http.Header{"X-Drop": {"1"}, "Authorization": {"Bearer client"}}
	Authorize(h, config.Provider{Key: "k", Headers: map[string]*string{"x-drop": nil, "x-api-key": &v, "x-new": &v}}, config.Endpoint{Auth: "x-api-key"})
	if h.Get("X-Drop") != "" || h.Get("X-New") != "set" || h.Get("X-Api-Key") != "k" {
		t.Errorf("headers = %v", h)
	}
	h = http.Header{}
	Authorize(h, config.Provider{Key: "k"}, config.Endpoint{Auth: "none"})
	if len(h) != 0 {
		t.Errorf("auth none set %v", h)
	}
}

// A failing endpoint warns when its fetches start failing, not on every retry.
func TestFailureWarnsOnce(t *testing.T) {
	p := newProvider(t, map[string]string{"": openai("m-1")})
	p.fail.Store(true)
	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "m-*"
    targets: [{provider: p}]
`, p.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// A TTL this short retries a failed fetch every 5ms.
	c := New(cfg, 5*time.Millisecond, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// await waits until the provider has served n more requests. A fetch logs
	// before the next one starts, so every fetch but the last has logged.
	await := func(n int64) {
		t.Helper()
		want := p.hits.Load() + n
		for deadline := time.Now().Add(5 * time.Second); p.hits.Load() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the provider served %d of %d requests", p.hits.Load(), want)
			}
		}
	}
	c.Start(ctx)
	await(10)
	p.fail.Store(false)
	for deadline := time.Now().Add(5 * time.Second); len(names(c)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the list was never fetched")
		}
	}
	p.fail.Store(true)
	await(10)
	cancel()

	out := logs.String()
	if warns, infos := strings.Count(out, "level=WARN"), strings.Count(out, "level=INFO"); warns != 2 || infos != 1 {
		t.Errorf("%d warnings and %d info lines, want 2 and 1:\n%s", warns, infos, out)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// names returns the listed names alone.
func names(c *Cache) []string {
	var out []string
	for _, l := range c.Names(context.Background()) {
		out = append(out, l.Name)
	}
	return out
}

func TestNamesSnapshotCaching(t *testing.T) {
	var body atomic.Pointer[string]
	var fail atomic.Bool
	initial := openai()
	body.Store(&initial)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() || !strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, *body.Load())
	}))
	t.Cleanup(up.Close)

	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "m-*"
    targets: [{provider: p}]
`, up.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	c := New(cfg, time.Minute, time.Second)

	// Empty listing before any fetch caches cleanly via listedValid.
	empty1 := c.Names(ctx)
	if len(empty1) != 0 {
		t.Fatalf("before fetch: got %v, want empty", empty1)
	}
	c.mu.Lock()
	validEmpty := c.listedValid && c.listedGen == c.gen
	c.mu.Unlock()
	if !validEmpty {
		t.Fatal("empty listing was not marked valid in cache")
	}
	if empty2 := c.Names(ctx); len(empty2) != 0 {
		t.Fatalf("second empty call: got %v, want empty", empty2)
	}

	// Successful refresh with an empty upstream list still caches cleanly.
	c.Refresh(ctx)
	if got := c.Names(ctx); len(got) != 0 {
		t.Fatalf("after empty refresh: got %v, want empty", got)
	}
	c.mu.Lock()
	validAfterEmptyRefresh := c.listedValid && c.listedGen == c.gen
	c.mu.Unlock()
	if !validAfterEmptyRefresh {
		t.Fatal("empty listing after refresh was not marked valid in cache")
	}

	// Successful refresh invalidates the previous snapshot and populates a new one.
	firstList := openai("m-1", "m-2")
	body.Store(&firstList)
	c.Refresh(ctx)

	got1 := c.Names(ctx)
	if got := []string{got1[0].Name, got1[1].Name}; !slices.Equal(got, []string{"m-1", "m-2"}) {
		t.Fatalf("after refresh: got %v, want [m-1 m-2]", got)
	}
	got2 := c.Names(ctx)
	if len(got2) != len(got1) || &got2[0] != &got1[0] {
		t.Fatal("repeat Names call did not reuse the cached snapshot")
	}

	// Failed refresh keeps the previous endpoint list and retains the cached snapshot.
	fail.Store(true)
	c.Refresh(ctx)
	got3 := c.Names(ctx)
	if len(got3) != len(got1) || &got3[0] != &got1[0] {
		t.Fatal("failed refresh invalidated the cached snapshot")
	}
	if s := c.States()["p.chat"]; !strings.Contains(s.Err, "HTTP 500") {
		t.Fatalf("failed refresh state = %+v, want HTTP 500 error", s)
	}

	// Next successful refresh invalidates the snapshot and serves the updated list.
	fail.Store(false)
	secondList := openai("m-1", "m-3")
	body.Store(&secondList)
	c.Refresh(ctx)

	got4 := c.Names(ctx)
	if len(got4) != 2 || got4[0].Name != "m-1" || got4[1].Name != "m-3" {
		t.Fatalf("after second refresh: got %+v, want [m-1 m-3]", got4)
	}
	if &got4[0] == &got1[0] {
		t.Fatal("successful refresh did not replace the cached snapshot")
	}
}

func TestNamesConcurrentRefreshRace(t *testing.T) {
	var body atomic.Pointer[string]
	var fail atomic.Bool
	v1 := openai("m-1", "m-2")
	v2 := openai("m-1", "m-3", "m-4")
	body.Store(&v1)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, *body.Load())
	}))
	t.Cleanup(up.Close)

	cfg, _, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  p: {key: k, endpoints: {chat: {base_url: %s}}}
routes:
  - model: "m-*"
    targets: [{provider: p}]
`, up.URL)), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	c := New(cfg, time.Minute, time.Second)
	c.Refresh(ctx)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					for _, l := range c.Names(ctx) {
						_ = l.Name
						for _, sv := range l.Served {
							_ = len(sv.Targets)
						}
					}
				}
			}
		})
	}

	for i := range 20 {
		switch i % 3 {
		case 0:
			fail.Store(false)
			body.Store(&v2)
		case 1:
			fail.Store(true)
		case 2:
			fail.Store(false)
			body.Store(&v1)
		}
		c.Refresh(ctx)
	}
	fail.Store(false)
	body.Store(&v2)
	c.Refresh(ctx)

	close(stop)
	wg.Wait()

	var final []string
	for _, l := range c.Names(ctx) {
		final = append(final, l.Name)
	}
	if !slices.Equal(final, []string{"m-1", "m-3", "m-4"}) {
		t.Fatalf("final Names() = %v, want [m-1 m-3 m-4]", final)
	}
}

func BenchmarkNames(b *testing.B) {
	var p1IDs, p2IDs, p3IDs []string
	for i := range 200 {
		p1IDs = append(p1IDs, fmt.Sprintf("gpt-model-%03d", i))
		p2IDs = append(p2IDs, fmt.Sprintf("openai/gpt-model-%03d", i))
	}
	for i := range 150 {
		p3IDs = append(p3IDs, fmt.Sprintf("claude-model-%03d", i))
	}

	cfg, _, err := config.Parse([]byte(`
providers:
  p1:
    key: k1
    endpoints:
      chat: {base_url: http://example.invalid}
      responses: {base_url: http://example.invalid}
  p2:
    key: k2
    endpoints:
      chat: {base_url: http://example.invalid}
      responses: {base_url: http://example.invalid, websocket: true}
  p3:
    key: k3
    endpoints:
      anthropic: {base_url: http://example.invalid}
      chat: {base_url: http://example.invalid}
routes:
  - model: exact-1
    targets: [{provider: p1}]
  - model: exact-2
    targets: [{provider: p2}]
  - model: exact-3
    targets: [{provider: p3}]
  - model: "gpt-model-00*"
    targets: [{provider: p1}, {provider: p2, model: "openai/gpt-model-00*"}]
  - model: "gpt-model-01*"
    targets: [{provider: p1}, {provider: p2, model: "openai/gpt-model-01*"}]
  - model: "gpt-model-02*"
    targets: [{provider: p1}, {provider: p2, model: "openai/gpt-model-02*"}]
  - model: "gpt-*"
    targets: [{provider: p1}, {provider: p2, model: "openai/gpt-*"}]
  - model: "claude-model-00*"
    targets: [{provider: p3.anthropic}]
  - model: "claude-model-01*"
    targets: [{provider: p3.anthropic}]
  - model: "claude-*"
    targets: [{provider: p3}]
  - model: "*"
    discover: false
    targets: [{provider: p1.chat}]
`), "bench.yaml")
	if err != nil {
		b.Fatal(err)
	}

	makeList := func(ids []string) list {
		idSet := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			idSet[id] = struct{}{}
		}
		return list{ids: ids, idSet: idSet, fetched: time.Now()}
	}

	c := New(cfg, time.Minute, time.Second)
	c.lists["p1.chat"] = makeList(p1IDs)
	c.lists["p1.responses"] = makeList(p1IDs)
	c.lists["p2.chat"] = makeList(p2IDs)
	c.lists["p2.responses"] = makeList(p2IDs)
	c.lists["p3.anthropic"] = makeList(p3IDs)
	c.lists["p3.chat"] = makeList(p3IDs)
	ctx := b.Context()

	b.Run("Cached", func(b *testing.B) {
		_ = c.Names(ctx)
		b.ResetTimer()
		for b.Loop() {
			if len(c.Names(ctx)) == 0 {
				b.Fatal("empty listing")
			}
		}
	})

	b.Run("Miss", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			c.mu.Lock()
			c.gen++
			c.listed = nil
			c.listedValid = false
			c.mu.Unlock()
			b.StartTimer()
			if len(c.Names(ctx)) == 0 {
				b.Fatal("empty listing")
			}
		}
	})
}

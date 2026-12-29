package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T, queue int) *Store {
	t.Helper()
	s, err := open(filepath.Join(t.TempDir(), "sub", "v.db"), 0, queue)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// flush waits until the writer has stored n rows.
func flush(t *testing.T, s *Store, n int) {
	t.Helper()
	for range 500 {
		var got int
		if err := s.r.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("writer did not store %d rows", n)
}

var base = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

type rowSpec struct {
	at         time.Duration
	proto, op  string
	model      string
	route      string
	provider   string
	status     int
	outcome    string
	input, out int64
	cost       *float64
	noUsage    bool
	noTTFB     bool // upstream headers were never committed
	attempts   string
}

func (r rowSpec) request(i int) *Request {
	q := &Request{
		TS:          base.Add(r.at),
		RequestID:   fmt.Sprintf("req-%d", i),
		Protocol:    r.proto,
		Operation:   r.op,
		ClientModel: r.model,
		Route:       new(r.route),
		Provider:    new(r.provider),
		Status:      r.status,
		Outcome:     r.outcome,
		Attempts:    1,
		RoutingJSON: `{}`,
		AttemptLog:  r.attempts,
		CostUSD:     r.cost,
	}
	if q.AttemptLog == "" {
		q.AttemptLog = fmt.Sprintf(`[{"provider":%q,"status":%d}]`, r.provider, r.status)
	}
	if !r.noTTFB {
		q.TTFBMS = new(int64(50))
	}
	if !r.noUsage {
		q.InputTokens = new(r.input)
		q.OutputTokens = new(r.out)
		q.UsageJSON = new(`{}`)
	}
	return q
}

var fixture = []rowSpec{
	{at: 0, proto: "anthropic", op: "create", model: "kimi-k3", route: "kimi-k3", provider: "moonshot", status: 200, outcome: "completed", input: 100, out: 10, cost: new(0.5)},
	{at: time.Hour, proto: "anthropic", op: "count_tokens", model: "kimi-k3", route: "kimi-k3", provider: "moonshot", status: 200, outcome: "completed", input: 999},
	{at: 2 * time.Hour, proto: "chat", op: "create", model: "gpt-5.5", route: "gpt-*", provider: "openai", status: 200, outcome: "upstream_error_event", input: 50, out: 5},
	{at: 25 * time.Hour, proto: "chat", op: "create", model: "gpt-5.5", route: "gpt-*", provider: "openai", status: 429, outcome: "completed", noUsage: true,
		attempts: `[{"provider":"relay","status":503},{"provider":"openai","status":429}]`},
	{at: 26 * time.Hour, proto: "responses", op: "create", model: "my_model%", route: "*", provider: "relay", status: 502, outcome: "gateway_error", noUsage: true, noTTFB: true,
		attempts: `[{"provider":"relay","error":"dial"},{"provider":"openai","error":"dial"}]`},
	{at: 27 * time.Hour, proto: "anthropic", op: "create", model: "kimi-k3", route: "kimi-k3", provider: "moonshot", status: 200, outcome: "completed", input: 10, out: 1, cost: new(0.25)},
}

func seed(t *testing.T, s *Store) {
	t.Helper()
	for i, r := range fixture {
		s.Record(r.request(i))
	}
	flush(t, s, len(fixture))
}

// A database written by an older binary is migrated in place: its rows are
// kept and the new columns read as NULL.
func TestMigrateFromVersion1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(migrations[0] + `; PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO requests (ts, request_id, protocol, operation, client_model, status, outcome,
		stream, attempts, attempts_ms, total_ms, routing_json, attempt_log, input_tokens)
		VALUES (1, 'old', 'chat', 'create', 'm', 200, 'completed', 0, 1, 0, 5, '{}', '[]', 7)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := open(path, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.RequestByRequestID("old")
	if err != nil || *r.InputTokens != 7 || r.InputImageTokens != nil {
		t.Fatalf("old row after migration: %+v, %v", r, err)
	}
}

func TestRoundTrip(t *testing.T) {
	s := openTest(t, 16)
	in := &Request{
		TS: base, RequestID: "abc", UpstreamRequestID: new("up-1"),
		Protocol: "anthropic", Operation: "create", ClientModel: "m",
		Route: new("m"), Provider: new("p"), UpstreamModel: new("um"),
		Status: 200, Outcome: "completed", Stream: true, Attempts: 2,
		AttemptsMS: 30, TTFBMS: new(int64(40)), TotalMS: 90,
		RoutingJSON: `{"route":"m"}`, AttemptLog: `[]`, AffinityKey: new("k"),
		InputTokens: new(int64(1)), CacheReadTokens: new(int64(2)), CacheWriteTokens: new(int64(3)),
		CacheWrite1hTokens: new(int64(1)), OutputTokens: new(int64(4)), ReasoningTokens: new(int64(2)),
		InputImageTokens: new(int64(1)), OutputImageTokens: new(int64(3)),
		UsageJSON: new(`{"x":1}`), CostUSD: new(1.5), PriceKey: new("m"), PriceJSON: new(`{}`), Error: nil,
	}
	s.Record(in)
	flush(t, s, 1)

	got, err := s.RequestByRequestID("abc")
	if err != nil {
		t.Fatal(err)
	}
	in.ID = got.ID
	if fmt.Sprintf("%+v", deref(*got)) != fmt.Sprintf("%+v", deref(*in)) || !got.TS.Equal(in.TS) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", deref(*got), deref(*in))
	}
	if got.Error != nil || got.TTFBMS == nil {
		t.Fatal("nullable columns not preserved")
	}
	byID, err := s.Request(got.ID)
	if err != nil || byID.RequestID != "abc" {
		t.Fatalf("Request(id) = %v, %v", byID, err)
	}
	if _, err := s.Request(9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id: err = %v", err)
	}
	if _, err := s.RequestByRequestID("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing request id: err = %v", err)
	}
}

// deref renders pointer fields as values so rows can be compared as text.
func deref(r Request) map[string]any {
	str := func(p *string) any {
		if p == nil {
			return nil
		}
		return *p
	}
	num := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	var cost any
	if r.CostUSD != nil {
		cost = *r.CostUSD
	}
	return map[string]any{
		"id": r.ID, "ts": r.TS.UnixMilli(), "rid": r.RequestID, "urid": str(r.UpstreamRequestID),
		"proto": r.Protocol, "op": r.Operation, "model": r.ClientModel, "route": str(r.Route),
		"provider": str(r.Provider), "umodel": str(r.UpstreamModel), "status": r.Status,
		"outcome": r.Outcome, "stream": r.Stream, "attempts": r.Attempts, "ams": r.AttemptsMS,
		"ttfb": num(r.TTFBMS), "total": r.TotalMS, "routing": r.RoutingJSON, "alog": r.AttemptLog,
		"akey": str(r.AffinityKey), "in": num(r.InputTokens), "cr": num(r.CacheReadTokens),
		"cw": num(r.CacheWriteTokens), "cw1h": num(r.CacheWrite1hTokens), "out": num(r.OutputTokens),
		"reason": num(r.ReasoningTokens), "inimg": num(r.InputImageTokens), "outimg": num(r.OutputImageTokens),
		"usage": str(r.UsageJSON), "cost": cost,
		"pkey": str(r.PriceKey), "pjson": str(r.PriceJSON), "err": str(r.Error),
	}
}

func TestRequestsFilters(t *testing.T) {
	s := openTest(t, 16)
	seed(t, s)
	ids := func(rs []Request) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.RequestID)
		}
		return out
	}
	all, err := s.Requests(RequestFilter{})
	if err != nil {
		t.Fatal(err)
	}
	idOf := map[string]int64{}
	for _, r := range all {
		idOf[r.RequestID] = r.ID
	}

	tests := []struct {
		name string
		f    RequestFilter
		want string
	}{
		{"all newest first", RequestFilter{}, "[req-5 req-4 req-3 req-2 req-1 req-0]"},
		{"since", RequestFilter{Since: base.Add(25 * time.Hour)}, "[req-5 req-4 req-3]"},
		{"until exclusive", RequestFilter{Until: base.Add(2 * time.Hour)}, "[req-1 req-0]"},
		{"protocol", RequestFilter{Protocol: "chat"}, "[req-3 req-2]"},
		{"provider", RequestFilter{Provider: "moonshot"}, "[req-5 req-1 req-0]"},
		{"route", RequestFilter{Route: "*"}, "[req-4]"},
		{"outcome", RequestFilter{Outcome: "upstream_error_event"}, "[req-2]"},
		{"status 4xx", RequestFilter{StatusClass: 4}, "[req-3]"},
		{"status 5xx", RequestFilter{StatusClass: 5}, "[req-4]"},
		{"model substring", RequestFilter{ModelContains: "GPT-5"}, "[req-3 req-2]"},
		{"model wildcard literal", RequestFilter{ModelContains: "_model%"}, "[req-4]"},
		{"model underscore literal", RequestFilter{ModelContains: "_"}, "[req-4]"},
		{"errors only", RequestFilter{ErrorsOnly: true}, "[req-4 req-3 req-2]"},
		{"limit", RequestFilter{Limit: 2}, "[req-5 req-4]"},
		{"before cursor", RequestFilter{BeforeID: idOf["req-3"], Limit: 2}, "[req-2 req-1]"},
		{"after cursor ascending", RequestFilter{AfterID: idOf["req-3"]}, "[req-4 req-5]"},
		{"combined", RequestFilter{Protocol: "anthropic", Since: base.Add(time.Minute)}, "[req-5 req-1]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.Requests(tt.f)
			if err != nil {
				t.Fatal(err)
			}
			if g := fmt.Sprint(ids(got)); g != tt.want {
				t.Fatalf("got %s, want %s", g, tt.want)
			}
		})
	}
}

func TestRequestFilterEffectiveLimit(t *testing.T) {
	tests := []struct {
		name  string
		limit int
		want  int
	}{
		{"negative", -5, 100},
		{"zero", 0, 100},
		{"minimum positive", 1, 1},
		{"in range", 50, 50},
		{"default value", 100, 100},
		{"maximum", 1000, 1000},
		{"above maximum", 1001, 1000},
		{"far above maximum", 5000, 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (RequestFilter{Limit: tt.limit}).EffectiveLimit(); got != tt.want {
				t.Fatalf("RequestFilter{Limit: %d}.EffectiveLimit() = %d, want %d", tt.limit, got, tt.want)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	s := openTest(t, 16)
	seed(t, s)
	search := rowSpec{at: 3 * time.Hour, proto: "responses", op: "search", model: "kimi-k3", route: "kimi-k3", provider: "moonshot", status: 200, outcome: "completed", noUsage: true}
	s.Record(search.request(len(fixture)))
	flush(t, s, len(fixture)+1)

	rows, total, err := s.Usage(UsageFilter{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	// count_tokens (req-1, input 999) and search (req-6) are excluded everywhere.
	want := Aggregate{Requests: 5, Errors: 3, Input: 160, Output: 16, CostUSD: 0.75, Unpriced: 1, NoUsage: 2}
	if total != want {
		t.Fatalf("total = %+v, want %+v", total, want)
	}
	if fmt.Sprint(keys(rows)) != "[kimi-k3 gpt-5.5 my_model%]" {
		t.Fatalf("model order = %v", keys(rows))
	}
	if rows[0].Requests != 2 || rows[0].Input != 110 || rows[0].CostUSD != 0.75 {
		t.Fatalf("kimi-k3 = %+v", rows[0])
	}
	if rows[1].Unpriced != 1 || rows[1].NoUsage != 1 || rows[1].Errors != 2 {
		t.Fatalf("gpt-5.5 = %+v", rows[1])
	}

	tests := []struct {
		by   string
		f    UsageFilter
		want string
	}{
		{"provider", UsageFilter{}, "[moonshot openai relay]"},
		{"route", UsageFilter{}, "[kimi-k3 gpt-* *]"},
		{"day", UsageFilter{}, "[2026-10-01 2026-10-02]"},
		{"day", UsageFilter{Model: "kimi-k3"}, "[2026-10-01 2026-10-02]"},
		{"model", UsageFilter{Protocol: "chat"}, "[gpt-5.5]"},
		{"model", UsageFilter{Provider: "relay"}, "[my_model%]"},
		{"model", UsageFilter{Route: "kimi-k3", Since: base.Add(time.Hour)}, "[kimi-k3]"},
		{"model", UsageFilter{Until: base.Add(time.Hour)}, "[kimi-k3]"},
	}
	for _, tt := range tests {
		rows, _, err := s.Usage(tt.f, tt.by)
		if err != nil {
			t.Fatal(err)
		}
		if g := fmt.Sprint(keys(rows)); g != tt.want {
			t.Errorf("by %s %+v: got %s, want %s", tt.by, tt.f, g, tt.want)
		}
	}
	day, _, _ := s.Usage(UsageFilter{}, "day")
	if day[0].Requests != 2 || day[1].Requests != 3 {
		t.Fatalf("day counts = %+v", day)
	}
	if _, _, err := s.Usage(UsageFilter{}, "week"); err == nil {
		t.Fatal("unknown grouping accepted")
	}

	unpriced, err := s.UnpricedModels(UsageFilter{}, func(string, string, string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(unpriced) != "[{gpt-5.5 1}]" {
		t.Fatalf("unpriced = %v", unpriced)
	}
	// A name the price table prices now is no longer listed.
	unpriced, _ = s.UnpricedModels(UsageFilter{}, func(_, client, _ string) bool { return client == "gpt-5.5" })
	if len(unpriced) != 0 {
		t.Fatalf("unpriced once priced = %v", unpriced)
	}
}

// The speed sums cover only delivered text creates with output, and time
// only the committed attempt.
func TestUsageSpeed(t *testing.T) {
	s := openTest(t, 16)
	ok := rowSpec{proto: "chat", op: "create", model: "m", provider: "p", status: 200, outcome: "completed", input: 10, out: 100}
	rows := []struct {
		spec          rowSpec
		total, failed int64
	}{
		{ok, 2000, 0},   // counted: 100 tokens in 2 s
		{ok, 1500, 500}, // counted: 100 tokens in the 1 s after a failed attempt
		{func() rowSpec { r := ok; r.outcome = "truncated"; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.outcome = "upstream_error_event"; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.status = 499; r.outcome = "client_cancelled"; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.status = 304; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.proto, r.op = "images", "generate"; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.out = 0; return r }(), 1000, 0},
		{func() rowSpec { r := ok; r.noUsage = true; return r }(), 1000, 0},
		{ok, 300, 300}, // no time left for the committed attempt
	}
	for i, r := range rows {
		q := r.spec.request(i)
		q.TotalMS, q.AttemptsMS = r.total, r.failed
		s.Record(q)
	}
	flush(t, s, len(rows))

	_, total, err := s.Usage(UsageFilter{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if total.SpeedOutput != 200 || total.SpeedMS != 3000 {
		t.Fatalf("speed sums = %d tokens / %d ms, want 200 / 3000", total.SpeedOutput, total.SpeedMS)
	}
}

func keys(rows []Aggregate) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Key)
	}
	return out
}

func TestEndpointStats(t *testing.T) {
	s := openTest(t, 16)
	seed(t, s)
	// A client that went away before openai sent headers: openai was chosen
	// but nothing was committed.
	s.Record(rowSpec{at: 28 * time.Hour, proto: "chat", op: "create", model: "gpt-5.5", route: "gpt-*", provider: "openai",
		status: 499, outcome: "client_cancelled", noUsage: true, noTTFB: true}.request(len(fixture)))
	// Committed stream truncated mid-body, and an uncommitted busy WebSocket
	// turn whose upstream dropped before its first event.
	s.Record(rowSpec{at: 29 * time.Hour, proto: "chat", op: "create", model: "gpt-5.5", route: "gpt-*", provider: "openai",
		status: 200, outcome: "truncated", noUsage: true}.request(len(fixture) + 1))
	s.Record(rowSpec{at: 30 * time.Hour, proto: "responses", op: "create", model: "gpt-5.5", route: "gpt-*", provider: "relay",
		status: 200, outcome: "truncated", noUsage: true, noTTFB: true}.request(len(fixture) + 2))
	flush(t, s, len(fixture)+3)
	got, err := s.EndpointStats(base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// relay failed over once under chat and once under responses.
	want := map[Endpoint]EndpointStats{
		{"moonshot", "anthropic"}: {Committed: 2},
		{"openai", "chat"}:        {Committed: 3, ErrorEvents: 1, Truncated: 1},
		{"relay", "chat"}:         {Failover: 1},
		{"relay", "responses"}:    {Failover: 1, Truncated: 1},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestOwnership(t *testing.T) {
	s := openTest(t, 16)
	if _, _, ok, err := s.Owner("resp_1"); ok || err != nil {
		t.Fatalf("unknown id: ok=%v err=%v", ok, err)
	}
	if err := s.RecordOwner("resp_1", "openai", "gpt-5.5"); err != nil {
		t.Fatal(err)
	}
	p, m, ok, err := s.Owner("resp_1")
	if err != nil || !ok || p != "openai" || m != "gpt-5.5" {
		t.Fatalf("Owner = %q %q %v %v", p, m, ok, err)
	}
	if err := s.RecordOwner("resp_1", "relay", "x"); err != nil {
		t.Fatal(err)
	}
	if p, _, _, _ := s.Owner("resp_1"); p != "relay" {
		t.Fatalf("re-record kept %q", p)
	}
}

func TestSweep(t *testing.T) {
	s := openTest(t, 16)
	seed(t, s)
	if err := s.RecordOwner("resp_new", "p", "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.w.Exec(`INSERT INTO owned_responses VALUES ('resp_old', 'p', 'm', ?)`, base.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	s.sweep(base.Add(2 * time.Hour)) // rows at 0 and 1h go
	rows, err := s.Requests(RequestFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("after sweep %d rows, want 4", len(rows))
	}
	if _, _, ok, _ := s.Owner("resp_old"); ok {
		t.Fatal("old ownership row survived")
	}
	if _, _, ok, _ := s.Owner("resp_new"); !ok {
		t.Fatal("new ownership row deleted")
	}
}

func TestQueueOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	s, err := open(path, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Hold the writer's only connection so it stalls and the queue fills.
	conn, err := s.w.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const n = 50
	for i := range n {
		s.Record(fixture[0].request(i))
	}
	if s.Dropped() == 0 {
		t.Fatal("nothing dropped with a stalled writer")
	}
	conn.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := open(path, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var stored int64
	s2.r.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&stored)
	if stored+s.Dropped() != n {
		t.Fatalf("stored %d + dropped %d != %d", stored, s.Dropped(), n)
	}
	s.Record(fixture[0].request(n))
	if s.Dropped() == 0 || stored+s.Dropped() != n+1 {
		t.Fatal("record after close not counted as dropped")
	}
}

func TestCloseDrains(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	s, err := Open(path, 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range 1000 {
		s.Record(&Request{TS: now, RequestID: fmt.Sprint(i), Protocol: "chat", Operation: "create",
			ClientModel: "m", Status: 200, Outcome: "completed", RoutingJSON: "{}", AttemptLog: "[]"})
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.Dropped() != 0 {
		t.Fatalf("dropped %d", s.Dropped())
	}
	s, err = Open(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.r.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1000 {
		t.Fatalf("stored %d rows, want 1000", n)
	}
	var mode string
	s.r.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "wal" {
		t.Fatalf("journal_mode = %q", mode)
	}
}

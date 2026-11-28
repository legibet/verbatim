package route

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestBreakers() (*Breakers, *clock) {
	c := &clock{t: time.Unix(1000, 0)}
	b := NewBreakers(3, 30*time.Second)
	b.now = c.now
	return b, c
}

func TestBreakerOpensAtThreshold(t *testing.T) {
	b, c := newTestBreakers()
	b.Failure("p", nil)
	b.Failure("p", nil)
	if !admit(b, "p") || b.State("p").State != "closed" {
		t.Fatal("opened before threshold")
	}
	b.Failure("p", nil)
	st := b.State("p")
	if st.State != "open" || st.Failures != 3 || !st.OpenUntil.Equal(c.t.Add(30*time.Second)) {
		t.Fatalf("state %+v", st)
	}
	if admit(b, "p") {
		t.Fatal("admitted while open")
	}
	if !admit(b, "other") {
		t.Fatal("breakers are not per endpoint")
	}
}

func TestBreakerSuccessResetsCounter(t *testing.T) {
	b, _ := newTestBreakers()
	b.Failure("p", nil)
	b.Failure("p", nil)
	b.Success("p", nil)
	b.Failure("p", nil)
	b.Failure("p", nil)
	if st := b.State("p"); st.State != "closed" || st.Failures != 2 {
		t.Fatalf("state %+v", st)
	}
}

func TestBreakerHalfOpen(t *testing.T) {
	b, c := newTestBreakers()
	for range 3 {
		b.Failure("p", nil)
	}
	c.t = c.t.Add(30 * time.Second)
	if st := b.State("p"); st.State != "half_open" {
		t.Fatalf("after cooldown: %+v", st)
	}
	if !b.WouldAdmit("p") {
		t.Fatal("WouldAdmit refused the free probe")
	}
	ok, probe := b.Admit("p")
	if !ok || probe == nil {
		t.Fatal("probe not admitted after cooldown")
	}
	if admit(b, "p") || b.WouldAdmit("p") {
		t.Fatal("second caller admitted while probing")
	}

	// A failed probe reopens for another cooldown.
	b.Failure("p", probe)
	if st := b.State("p"); st.State != "open" || !st.OpenUntil.Equal(c.t.Add(30*time.Second)) {
		t.Fatalf("after failed probe: %+v", st)
	}
	if admit(b, "p") || b.WouldAdmit("p") {
		t.Fatal("admitted right after failed probe")
	}

	// A successful probe closes.
	c.t = c.t.Add(30 * time.Second)
	ok, probe = b.Admit("p")
	if !ok || probe == nil {
		t.Fatal("second probe not admitted")
	}
	b.FinishProbe(probe, true)
	if st := b.State("p"); st.State != "closed" || st.Failures != 0 || !st.OpenUntil.IsZero() {
		t.Fatalf("after successful probe: %+v", st)
	}
	for range 2 {
		if !admit(b, "p") || !b.WouldAdmit("p") {
			t.Fatal("closed breaker refused")
		}
	}
}

func TestBreakerAbandon(t *testing.T) {
	b, c := newTestBreakers()
	for range 3 {
		b.Failure("p", nil)
	}
	c.t = c.t.Add(time.Minute)
	ok, probe := b.Admit("p")
	if !ok || probe == nil {
		t.Fatal("probe not admitted")
	}
	b.FinishProbe(probe, false)
	if !admit(b, "p") {
		t.Fatal("no new probe after abandon")
	}
	if admit(b, "p") {
		t.Fatal("two probes after abandon")
	}
}

func TestBreakerFailureWhileOpenDoesNotExtend(t *testing.T) {
	b, c := newTestBreakers()
	for range 3 {
		b.Failure("p", nil)
	}
	until := b.State("p").OpenUntil
	c.t = c.t.Add(10 * time.Second)
	b.Failure("p", nil) // a straggler admitted before the breaker opened
	if st := b.State("p"); !st.OpenUntil.Equal(until) || st.Failures != 4 {
		t.Fatalf("state %+v", st)
	}
}

func TestBreakerHalfOpenAdmitsExactlyOneConcurrently(t *testing.T) {
	b, c := newTestBreakers()
	for range 3 {
		b.Failure("p", nil)
	}
	c.t = c.t.Add(time.Minute)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if admit(b, "p") {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	if n := admitted.Load(); n != 1 {
		t.Fatalf("%d probes admitted", n)
	}
}

func TestBreakerSnapshot(t *testing.T) {
	b, _ := newTestBreakers()
	admit(b, "a")
	for range 3 {
		b.Failure("b", nil)
	}
	s := b.Snapshot()
	if len(s) != 2 || s["a"].State != "closed" || s["b"].State != "open" {
		t.Fatalf("snapshot %+v", s)
	}
}

// admit discards the probe for tests that only care about admission.
func admit(b *Breakers, provider string) bool {
	ok, _ := b.Admit(provider)
	return ok
}

func TestAdmitReportsProbe(t *testing.T) {
	b := NewBreakers(1, time.Second)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	if _, probe := b.Admit("p"); probe != nil {
		t.Fatal("closed breaker reported a probe")
	}
	b.Failure("p", nil)
	now = now.Add(2 * time.Second)
	if ok, probe := b.Admit("p"); !ok || probe == nil {
		t.Fatalf("after cooldown: ok=%v probe=%v, want true and a probe", ok, probe)
	}
	if ok, _ := b.Admit("p"); ok {
		t.Fatal("second caller admitted during probe")
	}
}

func TestBreakerStaleFailureLeavesProbeAlone(t *testing.T) {
	b := NewBreakers(1, time.Second)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	b.Failure("p", nil) // opens
	now = now.Add(2 * time.Second)
	if ok, probe := b.Admit("p"); !ok || probe == nil {
		t.Fatal("expected the probe to be admitted")
	}
	// An attempt admitted while the breaker was still closed fails late: it
	// must not end the probe or restart the cooldown.
	b.Failure("p", nil)
	if st := b.State("p"); st.State != "half_open" {
		t.Fatalf("state = %q, want half_open", st.State)
	}
	if ok, _ := b.Admit("p"); ok {
		t.Fatal("a second probe was admitted while the first is in flight")
	}
	b.Success("p", nil)
	if st := b.State("p"); st.State != "closed" {
		t.Fatalf("state after probe success = %q", st.State)
	}
}

// An attempt admitted while the breaker was closed commits during a probe
// and closes the breaker. The probe's failure is then one ordinary failure.
func TestBreakerProbeFailureAfterSuccess(t *testing.T) {
	b := NewBreakers(2, time.Second)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	b.Failure("p", nil)
	b.Failure("p", nil) // opens
	now = now.Add(2 * time.Second)
	ok, probe := b.Admit("p")
	if !ok || probe == nil {
		t.Fatal("expected the probe to be admitted")
	}
	b.Success("p", nil) // the earlier attempt commits
	b.Failure("p", probe)
	if st := b.State("p"); st.State != "closed" || st.Failures != 1 {
		t.Fatalf("state = %+v, want closed with 1 failure", st)
	}
}

func TestBreakerSupersededProbeLeavesNewProbeInFlight(t *testing.T) {
	for _, name := range []string{"abandoned", "failed", "succeeded"} {
		t.Run(name, func(t *testing.T) {
			b, c := newTestBreakers()
			for range 3 {
				b.Failure("p", nil)
			}
			c.t = c.t.Add(time.Minute)
			ok, old := b.Admit("p")
			if !ok || old == nil {
				t.Fatal("first probe was not admitted")
			}

			// A response from an earlier attempt resets the breaker while
			// the old probe is still in flight. Open it again and admit a
			// replacement probe after cooldown.
			b.Success("p", nil)
			for range 3 {
				b.Failure("p", nil)
			}
			c.t = c.t.Add(time.Minute)
			ok, current := b.Admit("p")
			if !ok || current == nil {
				t.Fatal("replacement probe was not admitted")
			}

			switch name {
			case "failed":
				b.Failure("p", old)
			case "succeeded":
				b.Success("p", old)
			default:
				b.FinishProbe(old, false)
			}
			if st := b.State("p"); st.State != "half_open" {
				t.Fatalf("after stale result: %+v, want half_open", st)
			}
			if admit(b, "p") {
				t.Fatal("admitted a second probe while the replacement was still running")
			}
			b.FinishProbe(current, true)
			if st := b.State("p"); st.State != "closed" {
				t.Fatalf("after replacement probe succeeds: %+v, want closed", st)
			}
		})
	}
}

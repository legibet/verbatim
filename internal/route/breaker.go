package route

import (
	"sync"
	"time"
)

// Breakers holds one circuit breaker per provider endpoint, keyed by
// config.EndpointName (docs/routing.md). It is safe for concurrent use.
type Breakers struct {
	threshold int
	cooldown  time.Duration
	now       func() time.Time // replaced in tests

	mu sync.Mutex
	m  map[string]*breaker
}

// breaker is closed when openUntil is zero. Otherwise it is open until
// openUntil, and half-open once that has passed; probe marks the one
// request admitted in half-open state.
type breaker struct {
	failures  int
	openUntil time.Time
	probe     *Probe
}

// Probe identifies one half-open admission.
type Probe struct{ endpoint string }

// State is an endpoint's breaker state for display.
type State struct {
	State     string    // "closed" | "open" | "half_open"
	Failures  int       // consecutive counted failures
	OpenUntil time.Time // zero unless open
}

// NewBreakers returns breakers that open after threshold consecutive counted
// failures and stay open for cooldown.
func NewBreakers(threshold int, cooldown time.Duration) *Breakers {
	return &Breakers{threshold: threshold, cooldown: cooldown, now: time.Now, m: make(map[string]*breaker)}
}

func (b *Breakers) get(endpoint string) *breaker {
	br := b.m[endpoint]
	if br == nil {
		br = &breaker{}
		b.m[endpoint] = br
	}
	return br
}

// Admit reports whether an attempt to the endpoint may be dispatched now. A
// closed breaker admits everyone; an open one admits no one until the
// cooldown has passed, then admits exactly one probe and refuses everyone
// else until the probe is resolved. An ordinary admission returns a nil probe.
func (b *Breakers) Admit(endpoint string) (ok bool, probe *Probe) {
	b.mu.Lock()
	defer b.mu.Unlock()
	br := b.get(endpoint)
	switch {
	case br.openUntil.IsZero():
		return true, nil
	case br.probe != nil || b.now().Before(br.openUntil):
		return false, nil
	default:
		br.probe = &Probe{endpoint: endpoint}
		return true, br.probe
	}
}

// FinishProbe closes the breaker on a successful probe. With no verdict it
// releases the probe so another request can try immediately. Ordinary
// admissions and superseded probes have no effect.
func (b *Breakers) FinishProbe(probe *Probe, success bool) {
	if probe == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	br := b.get(probe.endpoint)
	if br.probe != probe {
		return
	}
	if success {
		*br = breaker{}
	} else {
		br.probe = nil
	}
}

// WouldAdmit reports whether Admit would admit an attempt to the endpoint
// now, without taking the half-open probe.
func (b *Breakers) WouldAdmit(endpoint string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	br := b.get(endpoint)
	return br.openUntil.IsZero() || br.probe == nil && !b.now().Before(br.openUntil)
}

// Success records a committed response: the breaker closes and the
// consecutive failure counter resets.
func (b *Breakers) Success(endpoint string, probe *Probe) {
	if probe != nil {
		b.FinishProbe(probe, true)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	*b.get(endpoint) = breaker{}
}

// Failure records a counted failure. A closed breaker opens when the counter
// reaches the threshold. The current probe's failure reopens the breaker
// for another cooldown. Ordinary admissions and superseded probes count
// toward the threshold and leave any current probe in flight.
func (b *Breakers) Failure(endpoint string, probe *Probe) {
	b.mu.Lock()
	defer b.mu.Unlock()
	br := b.get(endpoint)
	br.failures++
	switch {
	case probe != nil && br.probe == probe:
		br.probe = nil
		br.openUntil = b.now().Add(b.cooldown)
	case br.openUntil.IsZero() && br.failures >= b.threshold:
		br.openUntil = b.now().Add(b.cooldown)
	}
}

// State returns the current state of the endpoint's breaker.
func (b *Breakers) State(endpoint string) State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state(b.get(endpoint))
}

// Snapshot returns the state of every endpoint the breakers have seen.
func (b *Breakers) Snapshot() map[string]State {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]State, len(b.m))
	for name, br := range b.m {
		out[name] = b.state(br)
	}
	return out
}

func (b *Breakers) state(br *breaker) State {
	switch {
	case br.openUntil.IsZero():
		return State{State: "closed", Failures: br.failures}
	case br.probe != nil || !b.now().Before(br.openUntil):
		return State{State: "half_open", Failures: br.failures}
	default:
		return State{State: "open", Failures: br.failures, OpenUntil: br.openUntil}
	}
}

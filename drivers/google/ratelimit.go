// Copyright 2018 Drone.IO Inc
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package google

import (
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// rateLimitState holds the rate-limit signal shared by every concurrent
// Create and Destroy on one provider, one regionLimit per region, since
// Compute's write quota is per project per region. Both publish into it; only
// Create reads it to pace itself.
type rateLimitState struct {
	// mu guards regions.
	mu      sync.Mutex
	regions map[string]*regionLimit

	// minWindow and maxWindow clamp every recorded or waited Retry-After. The
	// floor keeps a tiny Retry-After from turning the paced retry loop into a
	// spin, and the cap keeps a huge one from stalling every Create. A zero
	// value disables that bound.
	minWindow time.Duration
	maxWindow time.Duration

	// maxWaitRetries bounds consecutive rate-limit hits in one Create that
	// arrive without an intervening wait, so a zero Retry-After can't cause a
	// tight loop.
	maxWaitRetries int
}

// regionLimit is the rate-limit state of one region.
type regionLimit struct {
	// mu guards until, recovering and pending. It is separate from turn
	// because a turn is held for a whole attempt while mu is held only
	// briefly.
	mu sync.Mutex
	// until is when the most recent rate limit expires. While it is in the
	// future, Create calls wait instead of rediscovering the limit.
	until time.Time
	// recovering is set by every recorded rate limit and stays set after the
	// window expires, until a turn holder finishes its insert with nobody
	// queued behind it. Like a circuit breaker's half-open state, it keeps
	// new Create calls queueing for a turn rather than inserting beside the
	// recovery insert.
	recovering bool
	// pending counts Create calls waiting for the turn, including while they
	// wait out the window. It excludes the holder.
	pending int

	// turn is a weight-1 semaphore: the holder makes the next insert. Use
	// turnSem, which constructs it on first use.
	turn     *semaphore.Weighted
	turnOnce sync.Once
}

// regionOf returns the region of a zone: "us-central1-a" is in "us-central1".
func regionOf(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 {
		return zone[:i]
	}
	return zone
}

// region returns the state for zone's region, creating it on first use.
func (r *rateLimitState) region(zone string) *regionLimit {
	key := regionOf(zone)
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.regions[key]
	if !ok {
		if r.regions == nil {
			r.regions = map[string]*regionLimit{}
		}
		l = &regionLimit{}
		r.regions[key] = l
	}
	return l
}

// turnSem returns the turn semaphore, constructing it on first use.
func (l *regionLimit) turnSem() *semaphore.Weighted {
	l.turnOnce.Do(func() {
		l.turn = semaphore.NewWeighted(1)
	})
	return l.turn
}

// clamp bounds a Retry-After to [minWindow, maxWindow].
func (r *rateLimitState) clamp(d time.Duration) time.Duration {
	if r.maxWindow > 0 && d > r.maxWindow {
		d = r.maxWindow
	}
	if d < r.minWindow {
		d = r.minWindow
	}
	return d
}

// init applies defaults. Call it once, from New.
func (r *rateLimitState) init() {
	if r.minWindow == 0 {
		r.minWindow = time.Second
	}
	if r.maxWindow == 0 {
		r.maxWindow = time.Minute
	}
	if r.maxWaitRetries == 0 {
		r.maxWaitRetries = 5
	}
}

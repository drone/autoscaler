// Copyright 2018 Drone.IO Inc
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package google

import (
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// rateLimitState is the rate-limit signal shared by every concurrent Create
// and Destroy on one provider. Both publish into it; only Create reads it to
// pace itself.
type rateLimitState struct {
	// mu guards until. It is separate from turn because a turn is held for a
	// whole attempt while mu is held only briefly.
	mu sync.Mutex
	// until is when the most recent rate limit expires. While it is in the
	// future, Create calls wait instead of rediscovering the limit.
	until time.Time

	// turn is a weight-1 semaphore: the holder makes the next attempt. Unlike
	// mu, it must be constructed (see init).
	turn *semaphore.Weighted

	// maxOperationRetries bounds rate-limit retries while polling one
	// operation. The reaper's Destroy has no deadline of its own.
	maxOperationRetries int

	// maxWaitRetries bounds consecutive rate-limit hits in one Create that
	// arrive without an intervening wait, so a zero Retry-After can't cause a
	// tight loop.
	maxWaitRetries int
}

// init applies defaults and constructs turn. Call it once, from New.
func (r *rateLimitState) init() {
	if r.maxOperationRetries == 0 {
		r.maxOperationRetries = 5
	}
	if r.maxWaitRetries == 0 {
		r.maxWaitRetries = 5
	}
	r.turn = semaphore.NewWeighted(1)
}

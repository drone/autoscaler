// Copyright 2018 Drone.IO Inc
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package google

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drone/autoscaler"
	"github.com/drone/autoscaler/drivers/internal/userdata"
	"github.com/h2non/gock"
)

func TestDefaults(t *testing.T) {
	v, err := New(
		WithClient(http.DefaultClient),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	if got, want := p.diskSize, int64(50); got != want {
		t.Errorf("Want diskSize %d, got %d", want, got)
	}
	if got, want := p.diskType, "pd-standard"; got != want {
		t.Errorf("Want diskType %s, got %s", want, got)
	}
	if got, want := p.image, "ubuntu-os-cloud/global/images/ubuntu-2004-focal-v20220712"; got != want {
		t.Errorf("Want image %q, got %q", want, got)
	}
	if got, want := p.network, "global/networks/default"; got != want {
		t.Errorf("Want network %q, got %q", want, got)
	}
	if !reflect.DeepEqual(p.scopes, defaultScopes) {
		t.Errorf("Want default scopes")
	}
	if got, want := p.size, "n1-standard-1"; got != want {
		t.Errorf("Want size %q, got %q", want, got)
	}
	if p.sizesAlt != nil {
		t.Errorf("Want no fallback machine types by default, got %q", p.sizesAlt)
	}
	if got, want := p.sizes(), []string{"n1-standard-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Want sizes %q with no alt configured, got %q", want, got)
	}
	if p.diskTypesAlt != nil {
		t.Errorf("Want no fallback disk types by default, got %q", p.diskTypesAlt)
	}
	if got, want := p.diskTypes(), []string{"pd-standard"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Want diskTypes %q with no alt configured, got %q", want, got)
	}
	if !reflect.DeepEqual(p.tags, defaultTags) {
		t.Errorf("Want default tags")
	}
	if p.userdata != userdata.T {
		t.Errorf("Want default userdata template")
	}
	if p.userdataKey != "user-data" {
		t.Errorf("Want default userdata key")
	}
	if got, want := p.zones, []string{"us-central1-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Want region %q, got %q", want, got)
	}
}

func TestWaitZoneOperationSuccess(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(200).
		BodyString(`{ "status": "DONE" }`)

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
}

func TestWaitZoneOperationTransientErrorRetry(t *testing.T) {
	defer gock.Off()

	// First call returns 503 Service Unavailable (transient error)
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(503).
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    503,
				"message": "Service Unavailable",
			},
		})

	// Subsequent calls succeed
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Times(5).
		Reply(200).
		BodyString(`{ "status": "DONE" }`)

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	if err != nil {
		t.Errorf("Expected no error after retry, got %v", err)
	}
}

func TestWaitZoneOperationNonTransientError(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(400).
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    400,
				"message": "Bad Request",
			},
		})

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	if err == nil {
		t.Errorf("Expected error for non-transient error, got nil")
	}
}

func TestWaitZoneOperationNotFound(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(404).
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    404,
				"message": "Not Found",
			},
		})

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	if err != autoscaler.ErrInstanceNotFound {
		t.Errorf("Expected ErrInstanceNotFound, got %v", err)
	}
}

func TestWaitGlobalOperationSuccess(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/global/operations/op-123").
		Reply(200).
		BodyString(`{ "status": "DONE" }`)

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitGlobalOperation(context.Background(), "op-123")
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
}

func TestWaitGlobalOperationTransientErrorRetry(t *testing.T) {
	defer gock.Off()

	// First call returns 503 Service Unavailable (transient error)
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/global/operations/op-123").
		Reply(503).
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    503,
				"message": "Service Unavailable",
			},
		})

	// Subsequent calls succeed
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/global/operations/op-123").
		Times(5).
		Reply(200).
		BodyString(`{ "status": "DONE" }`)

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitGlobalOperation(context.Background(), "op-123")
	if err != nil {
		t.Errorf("Expected no error after retry, got %v", err)
	}
}

// TestWaitZoneOperationErrorWaitsForDone verifies that an operation which
// already carries an error but is still RUNNING keeps being polled, and the
// error is only returned once the operation is DONE. A failed insert (e.g. a
// stockout) reports its error while Compute Engine is still tearing the
// instance down, and the instance name stays reserved until then - so a
// caller acting on the error early could re-insert the same name and hit a
// 409 alreadyExists.
func TestWaitZoneOperationErrorWaitsForDone(t *testing.T) {
	defer gock.Off()

	opError := map[string]interface{}{
		"errors": []map[string]interface{}{
			{
				"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
				"message": "The zone does not have enough resources available",
			},
		},
	}
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(200).
		JSON(map[string]interface{}{"status": "RUNNING", "error": opError})
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(200).
		JSON(map[string]interface{}{"status": "DONE", "error": opError})

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	var opErr *operationError
	if !errors.As(err, &opErr) {
		t.Fatalf("Expected an operationError, got %v", err)
	}
	if got, want := opErr.Code, "ZONE_RESOURCE_POOL_EXHAUSTED"; got != want {
		t.Errorf("Want error code %q, got %q", want, got)
	}
	if pending := len(gock.Pending()); pending != 0 {
		t.Errorf("Expected the operation to be polled until DONE, %d poll(s) never made", pending)
	}
}

func TestWaitZoneOperationRateLimitRetry(t *testing.T) {
	defer gock.Off()

	// First call returns 429 with Retry-After: 0 (retry immediately)
	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(429).
		AddHeader("Retry-After", "0").
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    429,
				"message": "Too Many Requests",
			},
		})

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(200).
		BodyString(`{ "status": "DONE" }`)

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
		WithRateLimit(1000),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitZoneOperation(context.Background(), "op-123", "us-central1-a")
	if err != nil {
		t.Errorf("Expected no error after rate limit retry, got %v", err)
	}
}

func TestWaitGlobalOperationNonTransientError(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/global/operations/op-123").
		Reply(400).
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    400,
				"message": "Bad Request",
			},
		})

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	err = p.waitGlobalOperation(context.Background(), "op-123")
	if err == nil {
		t.Errorf("Expected error for non-transient error, got nil")
	}
}

func TestDefaultTimeouts(t *testing.T) {
	v, err := New(
		WithClient(http.DefaultClient),
	)
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)

	if got := p.createTimeout; got != 0 {
		t.Errorf("Want createTimeout disabled (0) by default, got %s", got)
	}
	if got, want := p.destroyTimeout, 15*time.Minute; got != want {
		t.Errorf("Want destroyTimeout %s, got %s", want, got)
	}
	if got, want := p.maxTransientDelay, 5*time.Second; got != want {
		t.Errorf("Want maxTransientDelay %s, got %s", want, got)
	}
}

func TestWithCreateTimeoutSetsLimit(t *testing.T) {
	v, err := New(
		WithClient(http.DefaultClient),
		WithCreateTimeout(45*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.(*provider).createTimeout, 45*time.Second; got != want {
		t.Errorf("Want createTimeout %s, got %s", want, got)
	}
}

func TestNonPositiveCreateTimeoutDisablesLimit(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		v, err := New(
			WithClient(http.DefaultClient),
			WithCreateTimeout(d),
		)
		if err != nil {
			t.Fatal(err)
		}
		if got := v.(*provider).createTimeout; got > 0 {
			t.Errorf("Want no createTimeout for %s, got %s", d, got)
		}
	}
}

// TestWaitOperationDoesNotRecordRateLimit verifies that a rate limit hit while
// polling an operation is a read-quota hit: it is waited out by this call but
// does not pause other callers' inserts via the shared window. The ctx
// deadline is short enough that waitUntilFits refuses to wait out the 5s
// Retry-After, so the test doesn't need to sleep.
func TestWaitOperationDoesNotRecordRateLimit(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Reply(429).
		AddHeader("Retry-After", "5").
		JSON(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    429,
				"message": "Too Many Requests",
			},
		})

	v, err := New(
		WithClient(http.DefaultClient),
		WithProject("my-project"),
		WithRateLimit(1000),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.init.Do(func() {})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err = p.waitZoneOperation(ctx, "op-123", "us-central1-a")
	if err == nil {
		t.Fatalf("expected waitZoneOperation to give up rather than wait past its deadline")
	}
	if _, limited := p.rateLimitBackoff(testZone); limited {
		t.Errorf("expected an operation-poll rate limit not to be recorded in the shared insert window")
	}
}

// TestWaitOperationRateLimitIsBoundedByDeadline verifies that a poll that
// keeps getting rate limited is retried until ctx ends, not given up after a
// fixed count, and that none of it is recorded in the shared insert window.
func TestWaitOperationRateLimitIsBoundedByDeadline(t *testing.T) {
	defer gock.Off()

	gock.New("https://compute.googleapis.com").
		Get("/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123").
		Persist().
		Reply(429).
		AddHeader("Retry-After", "0").
		JSON(map[string]interface{}{
			"error": map[string]interface{}{"code": 429, "message": "Too Many Requests"},
		})

	v, err := New(WithClient(http.DefaultClient), WithProject("my-project"), WithRateLimit(1000))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	p.init.Do(func() {})
	p.rateLimit.minWindow = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.waitZoneOperation(ctx, "op-123", "us-central1-a"); err == nil {
		t.Fatalf("expected waitZoneOperation to return an error once ctx ends")
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond || elapsed > time.Second {
		t.Errorf("expected polling to continue until near the 100ms deadline, took %s", elapsed)
	}
	if _, limited := p.rateLimitBackoff(testZone); limited {
		t.Errorf("expected poll rate limits not to be recorded in the shared insert window")
	}
}

func TestRateLimitBackoff(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	if _, limited := p.rateLimitBackoff(testZone); limited {
		t.Errorf("expected no backoff in effect before any recordRateLimit call")
	}

	p.recordRateLimit(testZone, time.Minute)

	remaining, limited := p.rateLimitBackoff(testZone)
	if !limited {
		t.Fatalf("expected a backoff to be in effect right after recordRateLimit")
	}
	if remaining <= 0 || remaining > time.Minute {
		t.Errorf("expected remaining backoff in (0, 1m], got %v", remaining)
	}
}

func TestRateLimitBackoffDoesNotShrink(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	p.recordRateLimit(testZone, time.Minute)
	p.recordRateLimit(testZone, time.Millisecond) // shorter - should not shrink the window

	remaining, limited := p.rateLimitBackoff(testZone)
	if !limited {
		t.Fatalf("expected the backoff to still be in effect")
	}
	if remaining < 30*time.Second {
		t.Errorf("expected the longer backoff window to still apply, got remaining=%v", remaining)
	}
}

func TestRateLimitBackoffExpires(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	p.rateLimit.minWindow = 0
	p.recordRateLimit(testZone, time.Millisecond)
	time.Sleep(10 * time.Millisecond)

	if _, limited := p.rateLimitBackoff(testZone); limited {
		t.Errorf("expected the backoff to have expired")
	}
}

// TestRateLimitTrackingIsRaceFree exercises recordRateLimit/rateLimitBackoff
// from many goroutines concurrently against the same provider - the shape
// every real Create call uses it in, since engine/alloc.go runs one
// allocation goroutine per pending server against a single shared provider.
// Run with -race to be meaningful.
func TestRateLimitTrackingIsRaceFree(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			p.recordRateLimit(testZone, time.Millisecond)
		}()
		go func() {
			defer wg.Done()
			p.rateLimitBackoff(testZone)
		}()
	}
	wg.Wait()
}

// testZone is the zone the rate-limit tests use. The default zone is in the
// same region.
const testZone = "us-central1-a"

// rateLimitTurnHeld reports whether the shared rate-limit turn is
// currently claimed, without claiming it itself - rateLimit.turn is a
// weight-1 semaphore used directly as the turn-claim primitive (see
// waitForRateLimitTurn in create.go), so tests can't just read a bool;
// TryAcquire then immediately release to peek without side effects.
func (p *provider) rateLimitTurnHeld() bool {
	if p.rateLimit.region(testZone).turnSem().TryAcquire(1) {
		p.rateLimit.region(testZone).turnSem().Release(1)
		return false
	}
	return true
}

// TestWaitForRateLimitTurnClaimsImmediatelyWhenClear verifies that, with no
// active backoff window and no other call holding the turn, waitForRateLimitTurn
// returns immediately having claimed it.
func TestWaitForRateLimitTurnClaimsImmediatelyWhenClear(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	start := time.Now()
	if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("expected an immediate claim, took %s", elapsed)
	}
	if !p.rateLimitTurnHeld() {
		t.Errorf("expected the turn to be claimed")
	}
}

// TestWaitForRateLimitTurnWaitsOutWindowThenClaims verifies that an active
// backoff window is waited out before the turn is claimed.
func TestWaitForRateLimitTurnWaitsOutWindowThenClaims(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.recordRateLimit(testZone, 20*time.Millisecond)

	start := time.Now()
	if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Errorf("expected to have waited out the window (~20ms), only took %s", elapsed)
	}
	if !p.rateLimitTurnHeld() {
		t.Errorf("expected the turn to be claimed after the window cleared")
	}
}

// TestWaitForRateLimitTurnBlocksWhenContended verifies that, if the window
// has already cleared but another call is currently holding the turn,
// waitForRateLimitTurn blocks (rather than failing) until the turn is
// released, then claims it immediately - no polling delay, since the
// semaphore wakes a queued waiter as soon as Release is called.
func TestWaitForRateLimitTurnBlocksWhenContended(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	// Simulates another call already holding the turn, with no active
	// window - otherwise this call would wait out the window first and
	// never reach the contended path this test means to exercise.
	p.rateLimit.region(testZone).turnSem().Acquire(context.Background(), 1)

	released := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		p.rateLimit.region(testZone).turnSem().Release(1)
		close(released)
	}()

	start := time.Now()
	err = p.waitForRateLimitTurn(context.Background(), testZone)
	<-released
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Errorf("expected to have blocked until the turn was released (~20ms), only took %s", elapsed)
	}
	if !p.rateLimitTurnHeld() {
		t.Errorf("expected the turn to be claimed once released")
	}
}

// TestWaitForRateLimitTurnCancelledWaiterDoesNotBlockNext verifies that a
// queued waiter whose ctx ends is dequeued immediately, without blocking a
// subsequent waiter behind it from claiming the turn once it's released.
func TestWaitForRateLimitTurnCancelledWaiterDoesNotBlockNext(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.rateLimit.region(testZone).turnSem().Acquire(context.Background(), 1)

	// First waiter queues behind the held turn, then has its ctx cancelled
	// before the turn is ever released.
	ctx1, cancel1 := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- p.waitForRateLimitTurn(ctx1, testZone)
	}()
	time.Sleep(10 * time.Millisecond) // let the first waiter start queueing
	cancel1()
	if err := <-firstDone; err == nil {
		t.Fatalf("expected the cancelled waiter to return an error")
	}

	// Second waiter queues after the first, and should still successfully
	// claim the turn once released - not wait behind the cancelled one.
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- p.waitForRateLimitTurn(context.Background(), testZone)
	}()
	time.Sleep(10 * time.Millisecond)
	p.rateLimit.region(testZone).turnSem().Release(1)

	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("expected the second waiter to claim the turn, got error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("expected the second waiter to claim the turn promptly, it appears blocked")
	}
}

// TestWaitForRateLimitTurnRewaitsWhenWindowExtendedBeforeRelease verifies
// the recheck-after-acquire path: a waiter that queued while the window was
// clear must not attempt the instant the turn is released, because the
// holder it took the turn from extends the window on its way out
// (recordRateLimit runs before the release - see attemptInZone). It should
// hand the turn back and wait the new window out instead of slipping in an
// unpaced attempt against a limit it never looked at.
func TestWaitForRateLimitTurnRewaitsWhenWindowExtendedBeforeRelease(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	// Held with no active window, so the waiter below queues on the
	// semaphore rather than waiting out a window first - otherwise it never
	// reaches the recheck path this test means to exercise.
	p.rateLimit.region(testZone).turnSem().Acquire(context.Background(), 1)

	const window = 120 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		done <- p.waitForRateLimitTurn(context.Background(), testZone)
	}()
	time.Sleep(20 * time.Millisecond) // let the waiter queue on the turn

	// Mimics attemptInZone's ordering exactly: record the limit, then
	// release the turn.
	p.recordRateLimit(testZone, window)
	released := time.Now()
	p.rateLimit.region(testZone).turnSem().Release(1)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected the waiter to eventually claim the turn, got error: %v", err)
		}
		if waited := time.Since(released); waited < window/2 {
			t.Errorf("expected the waiter to hand the turn back and wait out the new %s window, but it returned %s after the release", window, waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("expected the waiter to return once the new window cleared, it appears blocked")
	}
	if !p.rateLimitTurnHeld() {
		t.Errorf("expected the turn to be claimed once the new window cleared")
	}
}

// TestWaitForRateLimitTurnGivesUpWhenWindowOutlastsDeadline verifies that
// waitForRateLimitTurn fails immediately - without actually waiting - if
// the active window is longer than ctx has left, rather than waiting into
// an opaque context deadline exceeded.
func TestWaitForRateLimitTurnGivesUpWhenWindowOutlastsDeadline(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.recordRateLimit(testZone, time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = p.waitForRateLimitTurn(ctx, testZone)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected an error")
	}
	if !strings.Contains(err.Error(), "rate limited") {
		t.Errorf("expected a rate-limited error, got: %v", err)
	}
	if elapsed > 5*time.Millisecond {
		t.Errorf("expected an immediate return rather than waiting for ctx's own deadline, took %s", elapsed)
	}
	if p.rateLimitTurnHeld() {
		t.Errorf("expected no turn to be claimed")
	}
}

// TestWaitForRateLimitTurnRespectsContextCancellation verifies that
// waitForRateLimitTurn returns as soon as ctx is cancelled while waiting
// out an active window, rather than blocking for the full window.
func TestWaitForRateLimitTurnRespectsContextCancellation(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)
	p.recordRateLimit(testZone, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err = p.waitForRateLimitTurn(ctx, testZone)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected an error from cancellation")
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("expected to return shortly after cancellation, took %s", elapsed)
	}
}

// TestWaitForRateLimitTurnSerializesMultipleWaiters verifies that, with
// many goroutines waiting for a turn concurrently (the shape engine/alloc.go
// creates - one allocation goroutine per pending server, all against the
// same provider), at most one holds the turn at any given moment. Run with
// -race to be meaningful.
func TestWaitForRateLimitTurnSerializesMultipleWaiters(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	var holders int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			n := atomic.AddInt32(&holders, 1)
			if n > 1 {
				t.Errorf("expected at most one concurrent turn holder, got %d", n)
			}
			time.Sleep(time.Millisecond)
			atomic.AddInt32(&holders, -1)
			p.rateLimit.region(testZone).turnSem().Release(1)
		}()
	}
	wg.Wait()
}

func TestMinAttemptTimeWithoutCreateTimeout(t *testing.T) {
	p := &provider{}
	if got := p.minAttemptTime(); got != 0 {
		t.Errorf("Want minAttemptTime 0 when createTimeout is unset, got %s", got)
	}
	p.createTimeout = 6 * time.Minute
	if got, want := p.minAttemptTime(), time.Minute; got != want {
		t.Errorf("Want minAttemptTime %s, got %s", want, got)
	}
}

// TestWaitOperationPollsThroughRateLimits verifies that rate-limited polls,
// mixed with ordinary RUNNING ones, are waited out until the operation is DONE.
func TestWaitOperationPollsThroughRateLimits(t *testing.T) {
	defer gock.Off()

	op := "/compute/v1/projects/my-project/zones/us-central1-a/operations/op-123"
	limited := func() {
		gock.New("https://compute.googleapis.com").Get(op).Reply(429).
			AddHeader("Retry-After", "0").
			JSON(map[string]interface{}{"error": map[string]interface{}{"code": 429, "message": "Too Many Requests"}})
	}
	running := func() {
		gock.New("https://compute.googleapis.com").Get(op).Reply(200).BodyString(`{ "status": "RUNNING" }`)
	}
	limited()
	running()
	limited()
	gock.New("https://compute.googleapis.com").Get(op).Reply(200).BodyString(`{ "status": "DONE" }`)

	v, err := New(WithClient(http.DefaultClient), WithProject("my-project"), WithRateLimit(1000))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	p.init.Do(func() {})
	p.rateLimit.minWindow = time.Millisecond

	if err := p.waitZoneOperation(context.Background(), "op-123", "us-central1-a"); err != nil {
		t.Fatalf("expected the rate-limited polls to be waited out, got %v", err)
	}
	if !gock.IsDone() {
		t.Errorf("expected every mocked poll to be consumed")
	}
}

func TestRecordRateLimitClampsWindow(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)

	p.recordRateLimit(testZone, time.Hour)
	if remaining, _ := p.rateLimitBackoff(testZone); remaining > time.Minute {
		t.Errorf("expected a huge Retry-After to be capped at 1m, got %s", remaining)
	}

	p.rateLimit.region(testZone).until = time.Time{}
	p.recordRateLimit(testZone, time.Millisecond)
	if remaining, _ := p.rateLimitBackoff(testZone); remaining < 500*time.Millisecond {
		t.Errorf("expected a tiny Retry-After to be raised to the 1s floor, got %s", remaining)
	}
}

// TestZeroValueProviderRateLimitTurn verifies a provider built without New
// still has a usable turn.
func TestZeroValueProviderRateLimitTurn(t *testing.T) {
	p := &provider{}
	if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
		t.Fatal(err)
	}
	p.rateLimit.region(testZone).turnSem().Release(1)
}

// TestRecoveryKeepsArrivalsQueuedAfterWindowExpires verifies that once the
// window has expired but the recovery insert is still in flight, a new Create
// queues for the turn instead of inserting beside it, and that recovery ends
// once the holder finishes with nobody queued.
func TestRecoveryKeepsArrivalsQueuedAfterWindowExpires(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	p.rateLimit.minWindow = time.Millisecond

	if p.rateLimited(testZone) {
		t.Fatal("expected a healthy provider to not be rate limited")
	}

	p.recordRateLimit(testZone, time.Millisecond)
	if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // the window expires; the holder is still inserting
	if _, limited := p.rateLimitBackoff(testZone); limited {
		t.Fatal("expected the window to have expired")
	}
	if !p.rateLimited(testZone) {
		t.Fatal("expected arrivals to stay on the recovery path while the recovery insert is in flight")
	}

	// A new arrival waits behind the holder.
	claimed := make(chan error, 1)
	go func() { claimed <- p.waitForRateLimitTurn(context.Background(), testZone) }()
	select {
	case err := <-claimed:
		t.Fatalf("expected the arrival to queue behind the holder, got %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	// The holder finishing with someone queued does not end recovery.
	p.releaseTurn(testZone)
	if err := <-claimed; err != nil {
		t.Fatal(err)
	}
	if !p.rateLimited(testZone) {
		t.Fatal("expected recovery to continue while the queued call holds the turn")
	}

	// The last holder finishing with nobody queued ends it.
	p.releaseTurn(testZone)
	if p.rateLimited(testZone) {
		t.Fatal("expected concurrent inserts to resume once the queue drained")
	}
}

// TestRecoveryContinuesWhenHolderIsRateLimitedAgain verifies that a holder
// whose insert is rate limited extends recovery rather than ending it.
func TestRecoveryContinuesWhenHolderIsRateLimitedAgain(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	p.recordRateLimit(testZone, time.Millisecond)
	if err := p.waitForRateLimitTurn(context.Background(), testZone); err != nil {
		t.Fatal(err)
	}
	p.recordRateLimit(testZone, time.Hour) // the recovery insert is limited too
	p.releaseTurn(testZone)
	if !p.rateLimited(testZone) {
		t.Fatal("expected to still be rate limited")
	}
}

// TestWaitForRateLimitTurnLeavesMinAttemptWhileQueued verifies that the wait
// for the turn is bounded so it leaves the minimum attempt time, and that the
// holder keeps its turn.
func TestWaitForRateLimitTurnLeavesMinAttemptWhileQueued(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient), WithCreateTimeout(600*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider) // minAttemptTime is 100ms
	p.rateLimit.region(testZone).turnSem().Acquire(context.Background(), 1)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = p.waitForRateLimitTurn(ctx, testZone)
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected a rate limited error, got %v", err)
	}
	if ctx.Err() != nil {
		t.Errorf("expected to give up before the caller's deadline, ctx err: %v", ctx.Err())
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("expected to give up about 100ms before the deadline, took %s", elapsed)
	}
	if !p.rateLimitTurnHeld() {
		t.Error("expected the holder to keep the turn")
	}
}

// TestWaitForRateLimitTurnRechecksBudgetAfterAcquiring verifies that a turn
// acquired with too little time left is released without an attempt.
func TestWaitForRateLimitTurnRechecksBudgetAfterAcquiring(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient), WithCreateTimeout(600*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)

	// Less than the 100ms minimum attempt remains, and the turn is free.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = p.waitForRateLimitTurn(ctx, testZone)
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected a rate limited error, got %v", err)
	}
	if p.rateLimitTurnHeld() {
		t.Error("expected the unused turn to be released")
	}
}

func TestRegionOf(t *testing.T) {
	for zone, want := range map[string]string{
		"us-central1-a":             "us-central1",
		"us-east1-b":                "us-east1",
		"europe-west4-c":            "europe-west4",
		"northamerica-northeast1-a": "northamerica-northeast1",
		"nodash":                    "nodash",
	} {
		if got := regionOf(zone); got != want {
			t.Errorf("regionOf(%q) = %q, want %q", zone, got, want)
		}
	}
}

// TestRateLimitIsScopedToRegion verifies that a rate limit recorded for one
// region neither pauses nor queues Create calls in another, while zones of
// the same region share it, since the write quota is per project per region.
func TestRateLimitIsScopedToRegion(t *testing.T) {
	v, err := New(WithClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	p.recordRateLimit("us-east1-b", time.Hour)

	if !p.rateLimited("us-east1-b") || !p.rateLimited("us-east1-c") {
		t.Error("expected every zone of the limited region to be rate limited")
	}
	if p.rateLimited("us-central1-a") {
		t.Error("expected another region to be unaffected")
	}

	// A Create for the healthy region does not wait for a turn.
	s := &createSearch{p: p}
	waited, err := s.waitTurnIfLimited(context.Background(), "us-central1-a", "n1-standard-1")
	if err != nil || waited {
		t.Errorf("expected no wait in the healthy region, got waited=%v err=%v", waited, err)
	}

	// The turn is per region too: holding one doesn't block the other.
	p.rateLimit.region("us-east1-b").turnSem().Acquire(context.Background(), 1)
	if !p.rateLimit.region("us-central1-a").turnSem().TryAcquire(1) {
		t.Error("expected the turn of another region to be free")
	}
}

func TestDiskTypesDefaultsToPrimaryForEveryFallbackSize(t *testing.T) {
	v, err := New(
		WithClient(http.DefaultClient),
		WithDiskType("pd-ssd"),
		WithMachineType("n1-standard-4"),
		WithMachineTypeAlt([]string{"n1-standard-2", "n1-standard-1"}),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	got := p.diskTypes()
	want := []string{"pd-ssd", "pd-ssd", "pd-ssd"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Want diskTypes %q when DiskTypeAlt is unset, got %q", want, got)
	}
}

func TestDiskTypesPairedWithMachineTypeAlt(t *testing.T) {
	v, err := New(
		WithClient(http.DefaultClient),
		WithDiskType("pd-ssd"),
		WithMachineType("n1-standard-4"),
		WithMachineTypeAlt([]string{"n1-standard-2", "n1-standard-1"}),
		WithDiskTypeAlt([]string{"pd-balanced", "pd-standard"}),
	)
	if err != nil {
		t.Error(err)
		return
	}
	p := v.(*provider)

	got := p.diskTypes()
	want := []string{"pd-ssd", "pd-balanced", "pd-standard"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Want diskTypes %q paired with sizes, got %q", want, got)
	}
}

func TestNewRejectsMismatchedDiskTypeAltLength(t *testing.T) {
	_, err := New(
		WithClient(http.DefaultClient),
		WithMachineType("n1-standard-4"),
		WithMachineTypeAlt([]string{"n1-standard-2", "n1-standard-1"}),
		WithDiskTypeAlt([]string{"pd-balanced"}),
	)
	if err == nil {
		t.Fatalf("expected an error when DiskTypeAlt length doesn't match MachineTypeAlt")
	}
}

func TestNewDerivesCreateSearchTimeout(t *testing.T) {
	// 7 sizes x 3 zones = 21 candidates: the 3m attempt timeout plus 10s for
	// each of the 20 before the last.
	v, err := New(
		WithCreateTimeout(3*time.Minute),
		WithMachineType("n4-standard-8"),
		WithMachineTypeAlt([]string{"a", "b", "c", "d", "e", "f"}),
		WithZones("us-central1-a", "us-central1-b", "us-central1-c"),
	)
	if err != nil {
		t.Fatal(err)
	}
	p := v.(*provider)
	if got, want := p.createSearchTimeout, 3*time.Minute+200*time.Second; got != want {
		t.Errorf("Want derived createSearchTimeout %s, got %s", want, got)
	}

	// The derived value follows createTimeout.
	v, err = New(WithCreateTimeout(10*time.Minute), WithZones("us-central1-a"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.(*provider).createSearchTimeout, 10*time.Minute; got != want {
		t.Errorf("Want createSearchTimeout %s from a 10m createTimeout, got %s", want, got)
	}

	// Unset, zero and negative values disable both limits.
	for _, opts := range [][]Option{
		nil,
		{WithCreateTimeout(0)},
		{WithCreateTimeout(-time.Second)},
	} {
		v, err = New(append(opts, WithZones("us-central1-a", "us-central1-b"))...)
		if err != nil {
			t.Fatal(err)
		}
		if got := v.(*provider).createSearchTimeout; got != 0 {
			t.Errorf("Want no createSearchTimeout without a createTimeout, got %s", got)
		}
	}
}

// Copyright 2018 Drone.IO Inc
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package google

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/drone/autoscaler"
	"github.com/drone/autoscaler/logger"
	"github.com/google/uuid"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

// abandonSearchError signals a failure that applies to every remaining
// candidate, not just this zone or machine type, so Create stops entirely
// rather than trying the next one. Used for a name conflict: every candidate
// in a call shares the same instance name, so all are equally blocked.
type abandonSearchError struct {
	Err error
}

// Error implements the error interface.
func (e *abandonSearchError) Error() string { return e.Err.Error() }

// Unwrap lets errors.Is/errors.As see through to the underlying error.
func (e *abandonSearchError) Unwrap() error { return e.Err }

// insertUnconfirmedError signals that Google may have accepted an Insert (so
// the name may be reserved and the VM may exist) but its outcome couldn't be
// confirmed: the Insert got no definitive answer, the operation poll gave up
// or ctx ended, or the follow-up Get failed. It is not an Insert rejection
// and must never be retried as one - re-inserting the same name just 409s.
//
// It is always returned with a partial *autoscaler.Instance (ID and Region).
// That lets the engine record the VM on the errored server, so the reaper
// destroys it instead of only deleting the DB row (empty server.ID) and
// orphaning a running VM.
type insertUnconfirmedError struct {
	Err error
}

// Error implements the error interface.
func (e *insertUnconfirmedError) Error() string {
	return fmt.Sprintf("instance insert may have been accepted but its outcome could not be confirmed: %s", e.Err)
}

// Unwrap lets errors.Is/errors.As see through to the underlying error.
func (e *insertUnconfirmedError) Unwrap() error { return e.Err }

// rateLimitBackoff reports the time left in the shared backoff window for
// zone's region, if any.
func (p *provider) rateLimitBackoff(zone string) (time.Duration, bool) {
	l := p.rateLimit.region(zone)
	l.mu.Lock()
	defer l.mu.Unlock()
	remaining := time.Until(l.until)
	if remaining <= 0 {
		return 0, false
	}
	return remaining, true
}

// rateLimited reports whether Create calls to zone's region must queue for a
// turn: the window is active, or it has expired but recovery is not finished
// (see regionLimit.recovering).
func (p *provider) rateLimited(zone string) bool {
	l := p.rateLimit.region(zone)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recovering || time.Now().Before(l.until)
}

// releaseTurn gives up zone's region's turn. If nobody is queued behind it and
// the window has expired, recovery is over and Create calls to that region
// insert concurrently again. The caller must record any rate limit from its
// insert first.
func (p *provider) releaseTurn(zone string) {
	l := p.rateLimit.region(zone)
	l.mu.Lock()
	if l.pending == 0 && !time.Now().Before(l.until) {
		l.recovering = false
	}
	l.mu.Unlock()
	l.turnSem().Release(1)
}

// recordRateLimit starts or extends the backoff window for zone's region,
// clamped to [minWindow, maxWindow], and enters recovery. It never shrinks the
// window. A zone's rate limit does not affect other regions: the write quota
// is per project per region.
func (p *provider) recordRateLimit(zone string, after time.Duration) {
	after = p.rateLimit.clamp(after)
	l := p.rateLimit.region(zone)
	l.mu.Lock()
	defer l.mu.Unlock()
	until := time.Now().Add(after)
	if until.After(l.until) {
		l.until = until
	}
	l.recovering = true
}

// attemptInZone makes one createInZone attempt. If this attempt holds the turn
// (waited), createInZone gives it up as soon as the insert request returns,
// since only the insert counts against the write quota. The deferred release
// covers every other path, including a panic.
func (p *provider) attemptInZone(ctx context.Context, opts autoscaler.InstanceCreateOpts, zone, size, diskType string, waited bool) (*autoscaler.Instance, error) {
	insertDone := func() {}
	if waited {
		var once sync.Once
		insertDone = func() { once.Do(func() { p.releaseTurn(zone) }) }
		defer insertDone()
	}
	// Bounds this attempt only, not the wait for a turn.
	if p.createTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.createTimeout)
		defer cancel()
	}
	return p.createInZone(ctx, opts, zone, size, diskType, insertDone)
}

// minAttemptTime is the least time that must remain to start an attempt after
// a rate-limit wait, so the attempt isn't cut off mid-insert. It is 0 when no
// createTimeout is set.
func (p *provider) minAttemptTime() time.Duration {
	if p.createTimeout <= 0 {
		return 0
	}
	return p.createTimeout / 6
}

// waitUntilFits returns an error if waiting wait, then still having
// minRemaining, would pass ctx's deadline. This gives a clear rate-limited
// error instead of an opaque deadline exceeded.
func waitUntilFits(ctx context.Context, wait, minRemaining time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait+minRemaining).After(deadline) {
		return fmt.Errorf("rate limited: waiting %s would leave less than %s of this call's remaining time (%s) - giving up rather than waiting into a deadline", wait, minRemaining, time.Until(deadline))
	}
	return nil
}

// errNoTimeForTurn is returned when no turn became available early enough to
// leave minAttemptTime for the insert.
func errNoTimeForTurn(ctx context.Context, minRemaining time.Duration) error {
	deadline, _ := ctx.Deadline()
	return fmt.Errorf("rate limited: no turn to attempt came available with at least %s of this call's remaining time (%s) - giving up rather than inserting into a deadline", minRemaining, time.Until(deadline))
}

// waitForRateLimitTurn waits out the shared backoff window, then claims the
// turn, queueing in order on a best-effort basis. It returns an error if ctx
// ends or if no turn is available early enough to leave minAttemptTime. The
// caller releases the turn with releaseTurn.
func (p *provider) waitForRateLimitTurn(ctx context.Context, zone string) error {
	l := p.rateLimit.region(zone)
	l.mu.Lock()
	l.pending++
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.pending--
		l.mu.Unlock()
	}()

	minAttempt := p.minAttemptTime()
	// Bounds the wait for the turn so it leaves minAttempt, so a call queued
	// behind a slow holder gives up instead of starting an attempt that
	// can't finish.
	acquireCtx := ctx
	if deadline, ok := ctx.Deadline(); ok && minAttempt > 0 {
		var cancel context.CancelFunc
		acquireCtx, cancel = context.WithDeadline(ctx, deadline.Add(-minAttempt))
		defer cancel()
	}
	for {
		if remaining, limited := p.rateLimitBackoff(zone); limited {
			if err := waitUntilFits(ctx, remaining, minAttempt); err != nil {
				return err
			}
			if err := sleepOrDone(ctx, remaining); err != nil {
				return err
			}
			continue // the window may have been extended while waiting
		}

		// Only one call attempts at a time while limited. The holder
		// releases the turn once its insert returns (see attemptInZone).
		if err := l.turnSem().Acquire(acquireCtx, 1); err != nil {
			if ctx.Err() == nil {
				return errNoTimeForTurn(ctx, minAttempt)
			}
			return err
		}
		// The budget may have run down while queued, or the previous holder
		// may have extended the window before releasing. Give the turn back
		// in either case.
		if err := waitUntilFits(ctx, 0, minAttempt); err != nil {
			l.turnSem().Release(1)
			return errNoTimeForTurn(ctx, minAttempt)
		}
		if _, limited := p.rateLimitBackoff(zone); limited {
			l.turnSem().Release(1)
			continue
		}
		return nil
	}
}

// createSearch carries the state of one Create call.
type createSearch struct {
	p    *provider
	opts autoscaler.InstanceCreateOpts

	// rateLimitHitsWithoutWaiting counts consecutive hits taken without
	// waiting for a turn (see rateLimitState.maxWaitRetries). A paced hit
	// resets it.
	rateLimitHitsWithoutWaiting int
}

// Create provisions an instance, trying every configured machine type across
// every configured zone before giving up. If createTimeout is set,
// createSearchTimeout bounds the whole search, including rate-limit waits.
func (p *provider) Create(ctx context.Context, opts autoscaler.InstanceCreateOpts) (*autoscaler.Instance, error) {
	if p.createSearchTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.createSearchTimeout)
		defer cancel()
	}

	s := &createSearch{p: p, opts: opts}

	err := errors.New("no machine types or zones configured")
	sizes := p.sizes()
	diskTypes := p.diskTypes()

	var instance *autoscaler.Instance
	for i, size := range sizes {
		instance, err = s.tryAllZones(ctx, size, diskTypes[i])
		if instance != nil {
			return instance, err
		}
		var abandon *abandonSearchError
		if errors.As(err, &abandon) {
			// Stop trying other machine types too; err already explains
			// why (see abandonSearchError).
			return nil, err
		}
		// No special case needed for a rate-limit give-up: the next size's
		// first attempt hits the same check, and rateLimitHitsWithoutWaiting
		// is shared across sizes, so it gives up the same way.
	}

	return nil, fmt.Errorf("failed to create instance, no available machine types or zones: %w", err)
}

// tryAllZones attempts size (using diskType for its boot disk) in every
// configured zone (random order), continuing past each error - see tryZone
// for what happens on any one zone, and noteZoneOutcome for what a zone's
// final outcome means for the rest of this search.
func (s *createSearch) tryAllZones(ctx context.Context, size, diskType string) (*autoscaler.Instance, error) {
	var instance *autoscaler.Instance
	var stop bool
	// Must stay non-nil: if p.zones is ever empty the loop below never
	// runs, and this is what gets wrapped into the error Create
	// ultimately returns. See TestCreateWithNoZonesConfigured.
	err := fmt.Errorf("no zones configured for machine type %q", size)
	var attempted, skipped int
	for _, zone := range s.p.shuffledZones() {
		if remaining, cooling := s.p.familyCooldowns.remaining(familyKey(zone, size)); cooling {
			// Never touch err here: it may already hold a more
			// informative error from an earlier zone (shuffle order makes
			// this nondeterministic), and this candidate isn't attempted
			// at all.
			skipped++
			logger.FromContext(ctx).
				WithField("zone", zone).
				WithField("size", size).
				WithField("remaining", remaining).
				Infoln("skipping zone whose machine family recently hit a CPU quota in this region")
			continue
		}
		if remaining, cooling := s.p.stockouts.remaining(zoneSize{zone, size}); cooling {
			// Same reasoning as the family-quota skip above.
			skipped++
			logger.FromContext(ctx).
				WithField("zone", zone).
				WithField("size", size).
				WithField("remaining", remaining).
				Infoln("skipping zone that recently stocked out for this machine type")
			continue
		}
		attempted++
		instance, err, stop = s.tryZone(ctx, zone, size, diskType)
		if instance != nil {
			return instance, err
		}
		if stop {
			return nil, err
		}
		s.noteZoneOutcome(ctx, zone, size, diskType, err)
	}
	if attempted == 0 && skipped > 0 {
		return nil, fmt.Errorf("every zone for machine type %q is cooling down from a recent stockout or quota exhaustion", size)
	}
	return nil, err
}

// tryZone attempts size in zone, waiting out any rate limit first and
// retrying after one. stopZones reports whether tryAllZones should give up on
// this size entirely; an *abandonSearchError also stops the other machine
// types (see Create).
func (s *createSearch) tryZone(ctx context.Context, zone, size, diskType string) (instance *autoscaler.Instance, err error, stopZones bool) {
	for {
		waited, err := s.waitTurnIfLimited(ctx, zone, size)
		if err != nil {
			return nil, err, true
		}

		instance, err = s.p.attemptInZone(ctx, s.opts, zone, size, diskType, waited)
		// An instance, even with an error, means the insert may have been
		// accepted (see insertUnconfirmedError). Stop the search and never
		// retry it.
		if instance != nil {
			return instance, err, false
		}

		var rl *retryAfterError
		if errors.As(err, &rl) {
			if giveUpErr := s.noteRateLimitHit(ctx, zone, size, rl, waited); giveUpErr != nil {
				return nil, giveUpErr, true
			}
			continue
		}

		if isNameConflictError(err) {
			logger.FromContext(ctx).
				WithField("zone", zone).
				WithField("size", size).
				WithField("name", s.opts.Name).
				WithError(err).
				Errorln("instance name already in use, abandoning the rest of this search")
			return nil, &abandonSearchError{Err: err}, true
		}
		return nil, err, false
	}
}

// waitTurnIfLimited waits for a turn if a rate limit is in effect and reports
// whether this attempt holds it.
func (s *createSearch) waitTurnIfLimited(ctx context.Context, zone, size string) (waited bool, err error) {
	if !s.p.rateLimited(zone) {
		return false, nil
	}
	logger.FromContext(ctx).
		WithField("zone", zone).
		WithField("size", size).
		Infoln("rate limited, waiting for a turn to attempt")
	if err := s.p.waitForRateLimitTurn(ctx, zone); err != nil {
		logger.FromContext(ctx).
			WithField("zone", zone).
			WithField("size", size).
			WithError(err).
			Infoln("rate limited, giving up while waiting for a turn")
		return false, err
	}
	return true, nil
}

// noteRateLimitHit counts a hit that wasn't preceded by a wait and returns an
// error once the cap is exceeded. A paced hit resets the count.
func (s *createSearch) noteRateLimitHit(ctx context.Context, zone, size string, rl *retryAfterError, waited bool) error {
	if waited {
		s.rateLimitHitsWithoutWaiting = 0
		return nil
	}
	s.rateLimitHitsWithoutWaiting++
	if s.rateLimitHitsWithoutWaiting <= s.p.rateLimit.maxWaitRetries {
		return nil
	}
	logger.FromContext(ctx).
		WithField("zone", zone).
		WithField("size", size).
		WithField("hits", s.rateLimitHitsWithoutWaiting).
		Infoln("rate limited, giving up - hit the limit too many times in a row without a chance to wait")
	return fmt.Errorf("rate limited: hit the limit %d times in a row without waiting - giving up: %w", s.rateLimitHitsWithoutWaiting, rl)
}

// noteZoneOutcome logs and records a candidate's final outcome. It is the only
// place an insert failure is logged, so each outcome is logged exactly once.
func (s *createSearch) noteZoneOutcome(ctx context.Context, zone, size, diskType string, err error) {
	switch {
	case isFamilyQuotaError(err):
		s.p.familyCooldowns.record(familyKey(zone, size), s.p.familyQuotaCooldown)
		logger.FromContext(ctx).
			WithField("zone", zone).
			WithField("size", size).
			WithField("cooldown", s.p.familyQuotaCooldown).
			WithError(err).
			Infoln("machine family vCPU quota exhausted in this region, marking the family unavailable region-wide for the cooldown period")
	case isStockoutError(err):
		s.p.stockouts.record(zoneSize{zone, size}, s.p.stockoutCooldown)
		logger.FromContext(ctx).
			WithField("zone", zone).
			WithField("size", size).
			WithField("cooldown", s.p.stockoutCooldown).
			WithError(err).
			Infoln("machine type unavailable in zone, trying next zone")
	case ctx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)):
		// The search itself is out of time, so each remaining candidate
		// fails instantly with the same context error; logging every one
		// is noise.
	default:
		// Unrecognized - most likely a permanent misconfiguration (bad
		// image permission, invalid machine type, etc.) rather than
		// something expected to clear on retry, so it needs to reach
		// Error-level alerting even if a later candidate happens to
		// succeed and Create as a whole doesn't fail.
		var opErr *operationError
		entry := logger.FromContext(ctx).
			WithField("zone", zone).
			WithField("size", size).
			WithField("image", s.p.image).
			WithField("diskType", diskType).
			WithField("name", s.opts.Name).
			WithError(err)
		if errors.As(err, &opErr) && opErr.Code != "" {
			entry = entry.WithField("code", opErr.Code)
		}
		entry.Errorln("instance insert failed")
	}
}

// createInZone provisions one instance of size in zone. It calls insertDone as
// soon as the insert request has returned, accepted or not.
func (p *provider) createInZone(ctx context.Context, opts autoscaler.InstanceCreateOpts, zone, size, diskType string, insertDone func()) (*autoscaler.Instance, error) {
	p.init.Do(func() {
		p.setup(ctx)
	})

	buf := new(bytes.Buffer)
	err := p.userdata.Execute(buf, &opts)
	if err != nil {
		return nil, err
	}

	name := strings.ToLower(opts.Name)

	logger := logger.FromContext(ctx).
		WithField("zone", zone).
		WithField("image", p.image).
		WithField("size", size).
		WithField("diskType", diskType).
		WithField("name", opts.Name)

	logger.Debugln("instance insert")

	networkConfig := []*compute.AccessConfig{}
	if !p.privateIP {
		networkConfig = []*compute.AccessConfig{
			{
				Name: "External NAT",
				Type: "ONE_TO_ONE_NAT",
			},
		}
	}

	in := &compute.Instance{
		Name:           name,
		Zone:           fmt.Sprintf("projects/%s/zones/%s", p.project, zone),
		MinCpuPlatform: "Automatic",
		MachineType:    fmt.Sprintf("projects/%s/zones/%s/machineTypes/%s", p.project, zone, size),
		Metadata: &compute.Metadata{
			Items: []*compute.MetadataItems{
				{
					Key:   p.userdataKey,
					Value: googleapi.String(buf.String()),
				},
			},
		},
		Tags: &compute.Tags{
			Items: p.tags,
		},
		Disks: []*compute.AttachedDisk{
			{
				Type:       "PERSISTENT",
				Boot:       true,
				Mode:       "READ_WRITE",
				AutoDelete: true,
				DeviceName: name,
				InitializeParams: &compute.AttachedDiskInitializeParams{
					SourceImage: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s", p.image),
					DiskType:    fmt.Sprintf("projects/%s/zones/%s/diskTypes/%s", p.project, zone, diskType),
					DiskSizeGb:  p.diskSize,
				},
			},
		},
		CanIpForward: false,
		NetworkInterfaces: []*compute.NetworkInterface{
			{
				Network:       p.network,
				Subnetwork:    p.subnetwork,
				StackType:     p.stackType,
				AccessConfigs: networkConfig,
			},
		},
		Labels: p.labels,
		Scheduling: &compute.Scheduling{
			Preemptible:       false,
			OnHostMaintenance: "MIGRATE",
			AutomaticRestart:  googleapi.Bool(true),
		},
		DeletionProtection: false,
		ServiceAccounts: []*compute.ServiceAccount{
			{
				Scopes: p.scopes,
				Email:  p.serviceAccountEmail,
			},
		},
	}

	// Cannot add this in the same way as v4 access configs since the instance creation
	// fails if any v6 access configs are specified for an instance with IPV4_ONLY stack type
	if p.stackType == "IPV4_IPV6" {
		in.NetworkInterfaces[0].Ipv6AccessConfigs = []*compute.AccessConfig{
			{
				Name:        "external-ipv6",
				Type:        "DIRECT_IPV6",
				NetworkTier: "PREMIUM",
			},
		}
	}

	// This UUID is used to make sure retried inserts are treated as the same call
	// in case an insert returns a transient error but is still actioned on google's
	// api side.
	requestID := uuid.New().String()

	// An expired ctx means no request was sent, so there is nothing to
	// clean up.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var op *compute.Operation
	// doWithRetry returns only the last attempt's error. If an earlier attempt
	// got no definitive answer from Google (transient status, network or context
	// error), it may have been accepted, so record that. The instance is then
	// returned as unconfirmed for the reaper even when the final error was a
	// definitive rejection.
	possibleCreationHidden := false
	err = doWithRetry(ctx, "instances.insert", p.maxTransientDelay, func() error {
		var err error
		op, err = p.service.Instances.Insert(p.project, zone, in).RequestId(requestID).Context(ctx).Do()
		if err != nil && !insertOutcomeKnown(err) {
			possibleCreationHidden = true
		}
		return err
	})
	// Record before giving up the turn so the next holder sees the window.
	var rl *retryAfterError
	if errors.As(err, &rl) {
		p.recordRateLimit(zone, rl.retryAfter)
	}
	insertDone()
	if err != nil {
		if possibleCreationHidden || !insertOutcomeKnown(err) {
			if errors.Is(err, context.DeadlineExceeded) {
				logger.WithError(err).
					Warnln("slow response from provider: the instance insert request did not complete in time, leaving the instance for the reaper")
			}
			return p.unconfirmedInsert(opts, name, zone, size, err)
		}
		return nil, err
	}

	logger.Debugln("pending instance insert operation")
	// TODO: may be worth moving these pollings to a separate loop in Allocate
	// that way polling is decoupled from the initial creation loop and can be more
	// robust between insert calls / and be safe during autoscaler restarts.
	err = p.waitZoneOperation(ctx, op.Name, zone)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			logger.WithError(err).
				Warnln("slow response from provider: the instance insert did not finish in time, leaving the instance for the reaper")
		}
		return p.unconfirmedInsert(opts, name, zone, size, err)
	}

	logger.Debugln("instance insert operation complete")

	var resp *compute.Instance
	err = doWithRetry(ctx, "instances.get", p.maxTransientDelay, func() error {
		var err error
		resp, err = p.service.Instances.Get(p.project, zone, name).Context(ctx).Do()
		return err
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			logger.WithError(err).
				Warnln("slow response from provider: the instance details were not available in time, leaving the instance for the reaper")
		} else {
			logger.WithError(err).
				Errorln("cannot get instance details")
		}
		return p.unconfirmedInsert(opts, name, zone, size, err)
	}
	if resp == nil {
		return nil, errors.New("instances.Get returned no details")
	}

	address := resp.NetworkInterfaces[0].NetworkIP

	if !p.privateIP {
		address = resp.NetworkInterfaces[0].AccessConfigs[0].NatIP
	}

	instance := &autoscaler.Instance{
		Provider:            autoscaler.ProviderGoogle,
		ID:                  name,
		Name:                opts.Name,
		Image:               p.image,
		Region:              zone,
		Size:                size,
		Address:             address,
		ServiceAccountEmail: p.serviceAccountEmail,
		Scopes:              p.scopes,
	}

	logger.
		WithField("name", instance.Name).
		WithField("ip", instance.Address).
		Debugln("instance inserted")

	return instance, nil
}

// insertOutcomeKnown reports whether err from an Insert is a definitive answer
// from Google (a rejection such as a stockout, quota, rate limit or conflict),
// so nothing was created. Anything else - a context error, a network error, or
// a transient status that survived every retry - leaves the outcome unknown:
// the request may have been accepted.
func insertOutcomeKnown(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && (isStockoutError(gerr) || !isTransientError(gerr))
}

// unconfirmedInsert handles a failure after an Insert that may have been
// accepted. An *operationError (only reported once DONE) means nothing was
// created, so err is returned as-is with no instance. Anything else is an
// unknown outcome: return the instance's identity with an
// *insertUnconfirmedError.
func (p *provider) unconfirmedInsert(opts autoscaler.InstanceCreateOpts, name, zone, size string, err error) (*autoscaler.Instance, error) {
	var opErr *operationError
	if errors.As(err, &opErr) {
		return nil, err
	}
	return &autoscaler.Instance{
		Provider:            autoscaler.ProviderGoogle,
		ID:                  name,
		Name:                opts.Name,
		Image:               p.image,
		Region:              zone,
		Size:                size,
		ServiceAccountEmail: p.serviceAccountEmail,
		Scopes:              p.scopes,
	}, &insertUnconfirmedError{Err: err}
}

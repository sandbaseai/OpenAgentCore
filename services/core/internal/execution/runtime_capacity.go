package execution

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
)

// DefaultSandboxCapacityRetry is how long an Environment keeps retrying a
// Create that its Provider refuses for rate limit or capacity.
const DefaultSandboxCapacityRetry = 2 * time.Minute

// capacityBackoff spaces the retries of one Environment; the last step repeats.
// A longer provider retry time replaces a step.
var capacityBackoff = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}

// capacityDeferral is one Environment's run of capacity-refused Creates. It is
// process memory: a Core restart starts a new window.
type capacityDeferral struct {
	tenant           string
	first, notBefore time.Time
	attempts         int
}

func (r *runtimeLifecycle) capacityWindow() time.Duration {
	if r.capacityRetry > 0 {
		return r.capacityRetry
	}
	return DefaultSandboxCapacityRetry
}

// capacityWait is the time left before an Environment's next Create.
func (r *runtimeLifecycle) capacityWait(environment string, now time.Time) time.Duration {
	if wait := r.deferred[environment].notBefore.Sub(now); wait > 0 {
		return wait
	}
	return 0
}

// Reclaim at most one inactive entry per refusal. A slow placement
// scan cannot prove that another Environment stopped waiting.
func (r *runtimeLifecycle) pruneCapacity(ctx context.Context, current string, now time.Time) {
	for id, d := range r.deferred {
		if id == current || now.Sub(d.first) <= 2*r.capacityWindow() {
			continue
		}
		owner, err := r.reader.EnvironmentAllocation(ctx, deployment.AllocationKey{TenantID: d.tenant, EnvironmentID: id})
		if errors.Is(err, deployment.ErrNotFound) || (err == nil && (owner.Ended || owner.Expired || (owner.State == "released" && !owner.CapacityDeferred()))) {
			delete(r.deferred, id)
		}
		return
	}
}

// recordCapacity schedules the next Create of a refused Environment and
// reports false once its retry window has ended.
func (r *runtimeLifecycle) recordCapacity(key deployment.AllocationKey, retryAfter time.Duration, now time.Time) (time.Duration, bool) {
	environment := key.EnvironmentID
	window := r.capacityWindow()
	if r.deferred == nil {
		r.deferred = make(map[string]capacityDeferral)
	}
	d, found := r.deferred[environment]
	if !found {
		d.tenant = key.TenantID
		d.first = now
	}
	if now.Sub(d.first) >= window {
		delete(r.deferred, environment)
		return 0, false
	}
	delay := capacityBackoff[min(d.attempts, len(capacityBackoff)-1)]
	// ±20% jitter keeps Environments refused together from retrying together.
	delay = time.Duration(float64(delay) * (0.8 + 0.4*rand.Float64()))
	delay = max(delay, retryAfter)
	// The last attempt starts when the window ends rather than after it.
	if end := d.first.Add(window); now.Add(delay).After(end) {
		delay = end.Sub(now)
	}
	d.attempts++
	d.notBefore = now.Add(delay)
	r.deferred[environment] = d
	return delay, true
}

// A reserved node may go offline before it can accept another Create.
// Restart the in-memory window after a Core restart, but never let failed
// preparation hold a deferred reservation indefinitely.
func (r *runtimeLifecycle) expiredCapacityID(ctx context.Context, key deployment.AllocationKey, cause error) string {
	if errors.Is(cause, deployment.ErrPlacementDemandLapsed) {
		return ""
	}
	owner, err := r.reader.EnvironmentAllocation(ctx, key)
	if err != nil || !owner.CapacityDeferred() {
		return ""
	}
	now := time.Now()
	d, found := r.deferred[key.EnvironmentID]
	if !found {
		r.recordCapacity(key, 0, now)
		return ""
	}
	if now.Sub(d.first) >= r.capacityWindow() {
		return owner.ID
	}
	return ""
}

// settleCapacity releases a capacity-refused Create, which proved absence.
// Within the retry window the Environment and its input keep waiting for a
// fresh allocation; afterwards the Environment fails with the capacity reason.
func (r *runtimeLifecycle) settleCapacity(ctx context.Context, owner deployment.Allocation, info sandbox.Info, err error) (deployment.Allocation, error) {
	// Contradictory evidence cannot authorize release or another Create.
	var hint *sandbox.CapacityError
	var multiple interface{ Unwrap() []error }
	if errors.As(err, &multiple) || info.Reference != runtimeReference(owner) || !info.CreateSettled || info.State != "absent" || info.ProviderID != "" || info.BootstrapComplete || (errors.As(err, &hint) && (hint == nil || hint.RetryAfter < 0)) {
		return owner, sandbox.ErrComputeUnconfirmed
	}

	retryAfter := time.Duration(0)
	if hint != nil {
		retryAfter = hint.RetryAfter
	}
	now := time.Now()
	r.pruneCapacity(ctx, owner.EnvironmentID, now)
	delay, retry := r.recordCapacity(owner.Key(), retryAfter, now)
	release := r.deployment.ReleaseCapacityRefusedCreation
	if retry {
		release = r.deployment.DeferAbsentCreation
		log.Ctx(ctx).Warn("sandbox Create refused for capacity; retrying", "environment_id", owner.EnvironmentID,
			"allocation_id", owner.ID, "attempt", r.deferred[owner.EnvironmentID].attempts, "retry_in_ms", delay.Milliseconds())
	} else {
		log.Ctx(ctx).Warn("sandbox Create refused for capacity; retry window ended", "environment_id", owner.EnvironmentID,
			"allocation_id", owner.ID, "window_ms", r.capacityWindow().Milliseconds())
	}
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	released, releaseErr := release(record, owner)
	if releaseErr != nil {
		return owner, releaseErr
	}
	return released, err
}

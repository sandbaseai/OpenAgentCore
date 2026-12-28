package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
)

func TestCapacityBackoffHonorsRetryAfterAndEndsWithTheWindow(t *testing.T) {
	r := &runtimeLifecycle{}
	now := time.Now()
	environment := "environment"
	var elapsed time.Duration
	for i, step := range capacityBackoff[:4] {
		delay, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: environment}, 0, now.Add(elapsed))
		if !retry || delay < step*8/10 || delay > step*12/10 {
			t.Fatal("step", i, delay, retry)
		}
		if wait := r.capacityWait(environment, now.Add(elapsed)); wait != delay {
			t.Fatal("wait does not follow the schedule", wait, delay)
		}
		elapsed += delay
	}
	// A longer provider retry time replaces the step, bounded by the window.
	delay, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: environment}, 45*time.Second, now.Add(elapsed))
	if !retry || delay != min(45*time.Second, DefaultSandboxCapacityRetry-elapsed) {
		t.Fatal("Retry-After not honored", delay, elapsed)
	}
	if _, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: environment}, 0, now.Add(DefaultSandboxCapacityRetry)); retry {
		t.Fatal("retry continued after the window")
	}
	if r.capacityWait(environment, now.Add(DefaultSandboxCapacityRetry)) != 0 {
		t.Fatal("ended window still holds the Environment")
	}
}

func TestCapacityWindowIsConfigurableAndEntriesExpire(t *testing.T) {
	r := &runtimeLifecycle{capacityRetry: 10 * time.Second}
	now := time.Now()
	if delay, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: "a"}, time.Minute, now); !retry || delay != 10*time.Second {
		t.Fatal("window not applied", delay, retry)
	}
	r.recordCapacity(deployment.AllocationKey{EnvironmentID: "b"}, 0, now.Add(time.Minute))
	if _, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: "a"}, 0, now.Add(time.Minute)); retry {
		t.Fatal("unrelated refusal restarted expired window")
	}
	// A retry revisited long after its window ends the window instead of
	// starting a new one.
	if _, retry := r.recordCapacity(deployment.AllocationKey{EnvironmentID: "b"}, 0, now.Add(time.Hour)); retry {
		t.Fatal("a late retry restarted its window")
	}
}

func TestOfflineNodeDeferredPlacementExpiresOnlyForRefusedOwner(t *testing.T) {
	owner := deployment.Allocation{ID: "refused", State: "released", ComputePhase: "disabled", CreateSettled: true, ComputeState: []byte(`{"capacity_deferred":true}`)}
	r := &runtimeLifecycle{reader: &strictDeploymentReader{t: t, environmentAllocation: func(context.Context, deployment.AllocationKey) (deployment.Allocation, error) { return owner, nil }}}
	key := deployment.AllocationKey{EnvironmentID: "env"}
	if r.expiredCapacityID(t.Context(), key, sandbox.ErrComputeUnconfirmed) != "" {
		t.Fatal("restart did not grant a fresh retry window")
	}
	r.deferred[key.EnvironmentID] = capacityDeferral{first: time.Now().Add(-2 * r.capacityWindow())}
	if r.expiredCapacityID(t.Context(), key, sandbox.ErrComputeUnconfirmed) != owner.ID {
		t.Fatal("offline node kept a deferred reservation past its deadline")
	}
	if r.expiredCapacityID(t.Context(), key, deployment.ErrPlacementDemandLapsed) != "" {
		t.Fatal("lapsed input consumed the final attempt before demand was rechecked")
	}
	owner.ComputeState = []byte(`{}`)
	if r.expiredCapacityID(t.Context(), key, sandbox.ErrComputeUnconfirmed) != "" {
		t.Fatal("a normal release cannot authorize capacity failure")
	}
}

func TestContradictoryCapacityEvidenceRetainsOwner(t *testing.T) {
	owner := deployment.Allocation{ID: "allocation", TenantID: "tenant", EnvironmentID: "environment", State: "creating"}
	absent := sandbox.Info{Reference: runtimeReference(owner), State: "absent", CreateSettled: true}
	for _, test := range []struct {
		info sandbox.Info
		err  error
	}{
		{sandbox.Info{Reference: absent.Reference, State: "absent", CreateSettled: true, ProviderID: "live"}, sandbox.ErrCapacity},
		{sandbox.Info{Reference: absent.Reference, State: "absent", CreateSettled: true, BootstrapComplete: true}, sandbox.ErrCapacity},
		{sandbox.Info{Reference: absent.Reference, State: "absent"}, sandbox.ErrCapacity},
		{sandbox.Info{State: "absent", CreateSettled: true}, sandbox.ErrCapacity},
		{absent, &sandbox.CapacityError{RetryAfter: -1}},
		{absent, (*sandbox.CapacityError)(nil)},
		{absent, errors.Join(sandbox.ErrCapacity, sandbox.ErrExists)},
	} {
		r := &runtimeLifecycle{}
		got, err := r.settleCapacity(t.Context(), owner, test.info, test.err)
		if got.ID != owner.ID || got.CreateSettled || !errors.Is(err, sandbox.ErrComputeUnconfirmed) || len(r.deferred) != 0 {
			t.Fatal("ambiguous outcome must remain observable", got, err)
		}
	}
}

func TestCapacityPruningRequiresEvidence(t *testing.T) {
	now := time.Now()
	owner := deployment.Allocation{State: "released", CreateSettled: true, ComputePhase: "disabled", ComputeState: []byte(`{"capacity_deferred":true}`)}
	key := deployment.AllocationKey{TenantID: "tenant", EnvironmentID: "waiting"}
	r := &runtimeLifecycle{reader: &strictDeploymentReader{t: t, environmentAllocation: func(_ context.Context, k deployment.AllocationKey) (deployment.Allocation, error) {
		if k != key {
			t.Fatal("wrong owner")
		}
		return owner, nil
	}}}
	r.recordCapacity(key, 0, now.Add(-time.Hour))
	r.pruneCapacity(t.Context(), "other", now)
	if len(r.deferred) != 1 {
		t.Fatal("lost a live deadline")
	}
	owner.ComputeState = []byte(`{}`)
	r.pruneCapacity(t.Context(), "other", now)
	if len(r.deferred) != 0 {
		t.Fatal("retained an inactive entry")
	}
}

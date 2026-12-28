package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/execution"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimegateway"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/google/uuid"
)

type absentCreationProvider struct {
	lifecycleProvider
	cancel         context.CancelFunc
	foreign        bool
	observeSettled bool
}

func (p *absentCreationProvider) Create(_ context.Context, b sandbox.Bootstrap) (sandbox.Info, error) {
	p.creates++
	if p.cancel != nil {
		p.cancel()
	}
	if p.observeSettled {
		return sandbox.Info{}, errors.New("fixture: uncertain response")
	}
	ref := b.Reference
	if p.foreign {
		ref.AllocationID = uuid.NewString()
	}
	return sandbox.Info{Reference: ref, State: "absent", CreateSettled: true}, sandbox.ErrInvalid
}
func (p *absentCreationProvider) GetInfo(_ context.Context, r sandbox.Reference) (sandbox.Info, error) {
	if p.observeSettled {
		return sandbox.Info{Reference: r, State: "absent", CreateSettled: true}, nil
	}
	return sandbox.Info{}, sandbox.ErrNotFound
}
func TestManagedRuntimeConfirmedAbsentCreateReleasesAtomically(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "live caller", true: "cancelled caller"}[cancelled], func(t *testing.T) {
			s, key := configuredStore(t)
			p := &absentCreationProvider{}
			w, _ := managedWorker(t, s, key, p)
			tenant, session, environment := managedSession(t, s)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelled {
				p.cancel = cancel
			}
			owner, err := w.ProvisionEnvironment(ctx, tenant, environment.ID, key)
			if err == nil || owner.State != "released" || !owner.CreateSettled {
				t.Fatal("confirmed absence not atomically released", owner, err)
			}
			if p.kills != 0 || p.creates != 1 {
				t.Fatal("absence proof still called external cleanup", p.kills, p.creates)
			}
			stored, err := deploymentStore(s).EnvironmentAllocation(t.Context(), deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment.ID})
			if err != nil || stored.State != "released" || !stored.CreateSettled {
				t.Fatal("release not durable", err)
			}
			if _, ok, err := sessionAdapter(s).GetDeviceCredential(t.Context(), owner.DeviceID); err != nil || ok {
				t.Fatal("released credential retained authority", err)
			}
			value, err := sessionAdapter(s).GetSession(t.Context(), tenant, session.ID)
			if err != nil || value.Environment.Status != "failed" {
				t.Fatal("environment not terminated", err)
			}
			if err := w.ReconcileManagedRuntimes(t.Context()); err != nil {
				t.Fatal(err)
			}
			if p.kills != 0 {
				t.Fatal("released absence was cleaned again")
			}
		})
	}
}
func TestManagedRuntimeForeignAbsenceCannotReleaseCreation(t *testing.T) {
	s, key := configuredStore(t)
	p := &absentCreationProvider{foreign: true}
	w, _ := managedWorker(t, s, key, p)
	tenant, _, environment := managedSession(t, s)
	if _, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key); err == nil {
		t.Fatal("foreign absence accepted")
	}
	owner, err := deploymentStore(s).EnvironmentAllocation(t.Context(), deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment.ID})
	if err != nil || owner.CreateSettled || owner.State == "released" {
		t.Fatal("foreign proof settled original attempt", owner, err)
	}
}
func TestManagedRuntimeObservedSettlementAllowsOwnedCleanup(t *testing.T) {
	s, key := configuredStore(t)
	p := &absentCreationProvider{observeSettled: true}
	w, _ := managedWorker(t, s, key, p)
	tenant, session, environment := managedSession(t, s)
	if _, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key); err == nil {
		t.Fatal("uncertain Create succeeded")
	}
	if err := sessionService(t, s).DeleteSession(t.Context(), sessions.DeleteSessionCommand{TenantID: tenant, SessionID: session.ID}); err != nil {
		t.Fatal(err)
	}
	reconcileManagedState(t, w, s, tenant, environment.ID, "released")
	if p.kills != 1 || p.creates != 1 {
		t.Fatal("settled observation replayed Create or skipped cleanup", p.creates, p.kills)
	}
}

// capacityProvider refuses every Create for capacity with settled absence.
type capacityProvider struct {
	lifecycleProvider
	references []sandbox.Reference
}

func (p *capacityProvider) Create(_ context.Context, b sandbox.Bootstrap) (sandbox.Info, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates++
	p.references = append(p.references, b.Reference)
	return sandbox.Info{Reference: b.Reference, State: "absent", CreateSettled: true}, &sandbox.CapacityError{}
}

func capacityWorker(t *testing.T, s *Store, key string, p sandbox.SandboxProvider, window time.Duration) *execution.Worker {
	t.Helper()
	w, err := startNextWorker(t, t.Context(), s, &execution.Dispatcher{Registry: runtimegateway.NewRegistry(), ManagedRuntimes: webRuntimes(t, s, key, p, nil), SandboxCapacityRetry: window})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx, cancel := context.WithCancel(context.Background()); cancel(); _ = w.Run(ctx) })
	return w
}

func TestManagedRuntimeCapacityRefusalKeepsTheEnvironmentPreparing(t *testing.T) {
	s, key := configuredStore(t)
	p := &capacityProvider{}
	w := capacityWorker(t, s, key, p, 0)
	tenant, session, environment := managedSession(t, s)
	owner, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key)
	if !errors.Is(err, sandbox.ErrCapacity) || owner.State != "released" || !owner.CreateSettled {
		t.Fatal("capacity refusal not released for a retry", owner, err)
	}
	if _, ok, err := sessionAdapter(s).GetDeviceCredential(t.Context(), owner.DeviceID); err != nil || ok {
		t.Fatal("refused allocation kept its credential", err)
	}
	value, err := sessionAdapter(s).GetSession(t.Context(), tenant, session.ID)
	if err != nil || value.Environment.Status == "failed" || value.EnvironmentFailure != nil {
		t.Fatal("capacity refusal failed the Environment", value.Environment.Status, err)
	}
	// The backoff holds the next Create back; no request reaches the Provider.
	if _, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key); !errors.Is(err, sandbox.ErrCapacity) || p.creates != 1 {
		t.Fatal("retry ignored the backoff", err, p.creates)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key); !errors.Is(err, sandbox.ErrCapacity) || p.creates != 2 {
		t.Fatal("Environment not retried after the backoff", err, p.creates)
	}
	if p.references[0].AllocationID == p.references[1].AllocationID {
		t.Fatal("retry replayed the refused allocation's Create")
	}
}

func TestManagedRuntimeCapacityRefusalFailsAfterTheRetryWindow(t *testing.T) {
	s, key := configuredStore(t)
	p := &capacityProvider{}
	w := capacityWorker(t, s, key, p, 50*time.Millisecond)
	tenant, session, environment := managedSession(t, s)
	if _, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key); !errors.Is(err, sandbox.ErrCapacity) {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	owner, err := w.ProvisionEnvironment(t.Context(), tenant, environment.ID, key)
	if !errors.Is(err, sandbox.ErrCapacity) || owner.State != "released" || p.creates != 2 {
		t.Fatal("final refusal not released", owner, err, p.creates)
	}
	value, err := sessionAdapter(s).GetSession(t.Context(), tenant, session.ID)
	if err != nil || value.Environment.Status != "failed" || value.EnvironmentFailure == nil || value.EnvironmentFailure.Reason != sessions.CapacityFailureReason {
		t.Fatal("window end did not fail the Environment with the capacity reason", value.EnvironmentFailure, err)
	}
	if p.kills != 0 {
		t.Fatal("absence proof called external cleanup")
	}
}

// A workspace incompatible with the direct deployment prevents another
// Create. Only an already deferred Environment has a capacity deadline.
func TestManagedRuntimeCapacityWindowEndsDuringLocalPreparation(t *testing.T) {
	s, key := configuredStore(t)
	p := &capacityProvider{}
	w := capacityWorker(t, s, key, p, 40*time.Millisecond)
	ctx := t.Context()
	tenant, session, environment := managedSession(t, s)
	first, err := w.ProvisionEnvironment(ctx, tenant, environment.ID, key)
	if !errors.Is(err, sandbox.ErrCapacity) || !first.CapacityDeferred() {
		t.Fatal("expected a deferred Create", err)
	}
	freshTenant, freshSession, freshEnvironment := managedSession(t, s)
	config := uuid.NewString()
	if _, err := s.pool.Exec(ctx, `INSERT INTO workspace_fs_configurations(id,adapter,parameters) VALUES($1,'fixture','{}')`, config); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{environment.ID, freshEnvironment.ID} {
		if _, err := s.pool.Exec(ctx, `INSERT INTO environment_workspaces(object_id,environment_id,configuration_id,state,attachment) VALUES($1,$2,$3,'ready','{}')`, uuid.NewString(), id, config); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(80 * time.Millisecond)
	if _, err := w.ProvisionEnvironment(ctx, freshTenant, freshEnvironment.ID, key); err == nil {
		t.Fatal("unexpected first Create")
	}
	if value, err := sessionAdapter(s).GetSession(ctx, freshTenant, freshSession.ID); err != nil || value.EnvironmentFailure != nil || value.Environment.Status == "failed" {
		t.Fatal("first preparation acquired a capacity deadline", err)
	}
	if _, err := w.ProvisionEnvironment(ctx, tenant, environment.ID, key); err == nil {
		t.Fatal("unexpected retry")
	}
	value, err := sessionAdapter(s).GetSession(ctx, tenant, session.ID)
	if err != nil || value.Environment.Status != "failed" || value.EnvironmentFailure == nil || value.EnvironmentFailure.Reason != sessions.CapacityFailureReason || p.creates != 1 || p.kills != 0 {
		t.Fatal("failed preparation did not end the exact deferred Create", value.EnvironmentFailure, err, p.creates, p.kills)
	}
}

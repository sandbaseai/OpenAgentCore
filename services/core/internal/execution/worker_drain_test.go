package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/persistence/postgres/pgtest"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimegateway"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/google/uuid"
)

// A draining Worker keeps running admitted work, admits nothing new and
// returns nil, without its context ending, once the admitted work finishes.
func TestWorkerDrainWaitsForAdmittedWork(t *testing.T) {
	owner, deployments, deploymentReader, pool := resetManagerDB(t, nil)
	lease := &closeCountingLease{t: t, inner: owner.Lease}
	reader, service := testSessions(t, pool, pgtest.CredentialKey(t))
	dispatcher := &Dispatcher{Registry: runtimegateway.NewRegistry(), Credentials: &recordingCredentials{}, Observer: unusedObserver{t}, Deployment: deployments, DeploymentReader: deploymentReader, Sessions: service, SessionsReader: reader, ManagedRuntimes: unusedRuntimes(t)}
	worker, err := StartWorker(t.Context(), dispatcher, Owner{Lease: lease, Deployment: owner.Deployment, Sessions: owner.Sessions})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	// An Environment initialization is in flight when the drain starts.
	if !worker.admitInitialization() {
		t.Fatal("a running Worker refused an initialization")
	}
	worker.Drain()
	worker.Drain()
	if worker.admitInitialization() {
		t.Fatal("a draining Worker admitted an initialization")
	}
	write := fileWriteRequest{ctx: t.Context(), deadline: time.Now().Add(time.Minute), environment: sessions.Environment{AttachedSessionID: uuid.NewString()}, path: "a.txt", result: make(chan fileWriteResult, 1)}
	select {
	case worker.fileWrites <- write:
	case <-time.After(5 * time.Second):
		t.Fatal("a draining Worker stopped answering file writes")
	}
	if result := <-write.result; !errors.Is(result.err, ErrExecutionUnavailable) {
		t.Fatal("a draining Worker admitted a file write", result.err)
	}
	select {
	case err := <-done:
		t.Fatal("Run returned before the admitted work finished", err)
	case <-time.After(time.Second):
	}
	lease.closable.Store(true)
	worker.releaseInitialization()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("drained Run =", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the admitted work finished")
	}
	if ctx.Err() != nil {
		t.Fatal("the drain needed the context to end")
	}
	if closes := lease.closes.Load(); closes != 1 {
		t.Fatal("Run closed the lease", closes, "times")
	}
}

// An idle Worker drains at once.
func TestWorkerDrainReturnsWhenIdle(t *testing.T) {
	owner, deployments, deploymentReader, pool := resetManagerDB(t, nil)
	lease := &closeCountingLease{t: t, inner: owner.Lease}
	lease.closable.Store(true)
	reader, service := testSessions(t, pool, pgtest.CredentialKey(t))
	dispatcher := &Dispatcher{Registry: runtimegateway.NewRegistry(), Credentials: &recordingCredentials{}, Observer: unusedObserver{t}, Deployment: deployments, DeploymentReader: deploymentReader, Sessions: service, SessionsReader: reader, ManagedRuntimes: unusedRuntimes(t)}
	worker, err := StartWorker(t.Context(), dispatcher, Owner{Lease: lease, Deployment: owner.Deployment, Sessions: owner.Sessions})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- worker.Run(t.Context()) }()
	worker.Drain()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("drained Run =", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle Worker did not drain")
	}
}

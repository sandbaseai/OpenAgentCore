package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	v1 "github.com/MiniMax-AI/OpenAgentCore/contracts/agents-api/v1"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/identity"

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

// A stopping Worker has closed its runtime manager before its interrupted
// Turns settle; their retry is still stored for the next execution owner.
func TestStoppingWorkerQueuesHostedRetryAfterRuntimeManagerStops(t *testing.T) {
	owner, _, deploymentReader, pool := resetManagerDB(t, nil)
	initializeE2BDeployment(t, owner)
	reader, service := testSessions(t, pool, pgtest.CredentialKey(t))
	m := testRuntimeManager(t)
	m.stop()
	worker := &Worker{lease: owner.Lease, runtimes: m, draining: make(chan struct{}), scheduleWake: make(chan struct{}, 1), dispatcher: &Dispatcher{Sessions: service, SessionsReader: reader, DeploymentReader: deploymentReader, notifications: &executionNotifications{}}}
	worker.Drain()
	tenant := uuid.NewString()
	creation, err := service.CreateSession(t.Context(), tenant, sessions.CreateSession{Creator: identity.Subject{Kind: "service_account", ID: "fixture"}, Engine: "codex", IdempotencyKey: uuid.NewString(), Configuration: json.RawMessage(`{"agent":{"model":"test-model"},"environment":{"type":"openai_hosted"}}`), ModelProvider: &v1.ModelProviderInput{Protocol: "responses", BaseURL: "https://model.fixture.example/v1", APIKey: "fixture-key"}, ModelProviderSource: v1.ExecutionSourceSession})
	if err != nil {
		t.Fatal(err)
	}
	input := []sessions.Input{{Kind: "message", Payload: json.RawMessage(`{"input":[{"role":"user","content":[{"type":"input_text","text":"retry"}]}]}`)}}
	if _, err := worker.SubmitInputs(t.Context(), tenant, creation.Session.ID, "admitted", input); err == nil {
		t.Fatal("a closed runtime manager admitted an input")
	}
	host := workerRetryHost{Reader: reader, worker: worker, stopping: true}
	if _, err := host.SubmitInputs(t.Context(), tenant, creation.Session.ID, "auto-retry:fixture", input); !errors.Is(err, errInputQueued) {
		t.Fatal("stopping retry =", err)
	}
	var state string
	if err := pool.QueryRow(t.Context(), "SELECT state FROM environment_input_reservations WHERE session_id=$1 AND idempotency_key='auto-retry:fixture'", creation.Session.ID).Scan(&state); err != nil || state != "pending" {
		t.Fatal("queued retry", state, err)
	}
}

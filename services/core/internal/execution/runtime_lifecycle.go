package execution

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment/placement"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimedevice"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimegateway"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/workspacefs"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/workspaces"
	"github.com/google/uuid"
)

// RuntimeProvider binds one deployment to one sandbox installation.
// BackendFingerprint identifies its namespace independently of mutable sizing.
type RuntimeProvider struct {
	// PublishUnconfigured updates the shared observation cache after reset commit.
	PublishUnconfigured func(uint64)
	Generation          uint64
	Mode                string
	loadDeployment      func(context.Context) (*RuntimeProvider, error)
	prepareDeployment   RuntimeDeploymentPreparer
	ProviderKind        string
	CoreURL             string
	InstallationID      string
	BackendFingerprint  string
	Provider            sandbox.SandboxProvider
	Suspension          *RuntimeSuspensionPolicy
	Resources           sandbox.Resources
	// Network is the deployment's egress cap and NetworkSupport its Provider's
	// declaration; Session admission checks Environment policies against both.
	Network               sandbox.Network
	NetworkSupport        sandbox.NetworkSupport
	WorkspaceRequirements *workspacefs.Requirements
	Workspace             *workspacefs.Declaration
}

type runtimeLifecycle struct {
	workspaces       *workspaces.ExecutionOperations
	sessions         sessions.Reader
	sessionExecution *sessions.ExecutionOperations
	// deployment runs the allocation mutations on the lease; deployments and
	// reader run the pooled activity use case and reads.
	deployment      *deployment.ExecutionOperations
	deployments     *deployment.Service
	reader          deployment.Reader
	lease           Ownership
	registry        *runtimegateway.Registry
	config          RuntimeProvider
	nodeID          string
	gate            chan struct{}
	ctx             context.Context
	stop            context.CancelFunc
	cancelMu        sync.Mutex
	reconcileCancel context.CancelFunc
	cursor          string
	pendingCursor   string
	connections     map[string]*runtimeConnection
	awaiting        map[string]deployment.AllocationKey
	connectionWake  chan *runtimegateway.Session
	wakeHints       chan struct{}
	pendingWake     chan struct{}
	hintDestination func(string)
	placementWake   chan<- struct{}
	scheduleWake    chan<- struct{}
	// capacityRetry is Dispatcher.SandboxCapacityRetry; deferred holds the
	// capacity-refused Environments and is used only under gate.
	capacityRetry time.Duration
	deferred      map[string]capacityDeferral
}

func newRuntimeManager(owner Owner, deployments *deployment.Service, deploymentReader deployment.Reader, sessionReader sessions.Reader, registry *runtimegateway.Registry, config *RuntimeProvider) (*runtimeManager, error) {
	if config == nil {
		return nil, sandbox.ErrInvalid
	}
	id, err := uuid.Parse(config.InstallationID)
	if err != nil || id == uuid.Nil || id.String() != config.InstallationID || config.loadDeployment == nil || config.prepareDeployment == nil || registry == nil {
		return nil, sandbox.ErrInvalid
	}
	ctx, stop := context.WithCancel(context.Background())
	return &runtimeManager{workspaces: owner.Workspaces, workspaceGate: make(chan struct{}, 1), sessions: sessionReader, sessionExecution: owner.Sessions, deployment: owner.Deployment, deploymentService: deployments, deploymentReader: deploymentReader, lease: owner.Lease, registry: registry, setupInstallationID: config.InstallationID, loadDeployment: config.loadDeployment, prepareDeployment: config.prepareDeployment, publishUnconfigured: config.PublishUnconfigured, setupGate: make(chan struct{}, 1), mutationGate: make(chan struct{}, 1), ctx: ctx, cancel: stop, nodes: make(map[string]*runtimeNode), failed: make(chan error, 1), inventory: make(chan struct{}, 1), placementWake: make(chan struct{}, 1)}, nil
}

func validatedRuntimeProvider(config *RuntimeProvider, registry *runtimegateway.Registry) (RuntimeProvider, error) {
	u, err := url.Parse(config.CoreURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || config.Provider == nil || registry == nil {
		return RuntimeProvider{}, sandbox.ErrInvalid
	}
	id, err := uuid.Parse(config.InstallationID)
	fingerprint, fingerprintErr := hex.DecodeString(config.BackendFingerprint)
	if err != nil || id == uuid.Nil || id.String() != config.InstallationID || fingerprintErr != nil || len(fingerprint) != 32 || hex.EncodeToString(fingerprint) != config.BackendFingerprint {
		return RuntimeProvider{}, sandbox.ErrInvalid
	}
	if err := sandbox.ValidateProvider(config.Provider); err != nil {
		return RuntimeProvider{}, err
	}
	copied := *config
	if config.Workspace != nil {
		workspace := *config.Workspace
		copied.Workspace = &workspace
	}
	if config.WorkspaceRequirements != nil {
		requirements := *config.WorkspaceRequirements
		copied.WorkspaceRequirements = &requirements
	}
	if copied.ProviderKind == "" || (copied.Mode != string(sandbox.DeploymentNodes) && copied.Mode != string(sandbox.DeploymentDirect)) {
		return RuntimeProvider{}, sandbox.ErrInvalid
	}
	if config.Suspension != nil {
		policy := *config.Suspension
		if !sandbox.SupportsCheckpoint(config.Provider.ProviderOperations()) || policy.Retention < time.Second {
			return RuntimeProvider{}, sandbox.ErrInvalid
		}
		copied.Suspension = &policy
	}
	return copied, nil
}

func (r *runtimeLifecycle) lock(ctx context.Context) (err error) {
	started := time.Now()
	defer func() { observeExecutionStage(ctx, "runtime_gate_wait", started, err, "node_id", r.nodeID) }()
	select {
	case r.gate <- struct{}{}:
		if err := r.ctx.Err(); err != nil {
			<-r.gate
			return err
		}
		if err := ctx.Err(); err != nil {
			<-r.gate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
}

// ProvisionEnvironment is an internal bootstrap operation for an already
// authorized hosted Environment. It does not enable public hosted admission.
func (w *Worker) ProvisionEnvironment(ctx context.Context, tenant, environment, providerKey string) (deployment.Allocation, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx, finish, err := w.runtimes.enter(ctx)
	if err != nil {
		return deployment.Allocation{}, err
	}
	defer finish()
	ready, err := w.runtimes.ensureDeployment(ctx)
	if err != nil {
		return deployment.Allocation{}, err
	}
	if !ready {
		return deployment.Allocation{}, ErrExecutionUnavailable
	}
	key := deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment}
	existing, lookupErr := w.runtimes.deploymentReader.EnvironmentAllocation(ctx, key)
	if lookupErr != nil && !errors.Is(lookupErr, deployment.ErrNotFound) {
		return deployment.Allocation{}, lookupErr
	}
	if errors.Is(lookupErr, deployment.ErrNotFound) || existing.State == "released" {
		// The common ordered inventory is the only placement entry point.
		if _, err := w.runtimes.syncNodes(ctx); err != nil {
			return deployment.Allocation{}, err
		}
	}
	nodeID, err := w.runtimes.deploymentService.LifecycleNode(ctx, tenant, environment)
	if err != nil {
		return deployment.Allocation{}, err
	}
	node, err := w.runtimes.node(nodeID)
	if err != nil {
		return deployment.Allocation{}, err
	}
	r := node.lifecycle
	if err := r.lock(ctx); err != nil {
		return deployment.Allocation{}, err
	}
	defer func() { <-r.gate }()
	return r.provision(ctx, tenant, environment, providerKey)
}

// provision runs under the lifecycle gate and uses the durable one-shot receipt.
func (r *runtimeLifecycle) provision(ctx context.Context, tenant, environment, providerKey string) (deployment.Allocation, error) {
	var bootstrap sandbox.Bootstrap
	owner, err := r.reserveProvision(ctx, tenant, environment, providerKey, &bootstrap)
	if err != nil || owner.Replayed {
		return owner, err
	}

	info, err := r.createProvision(ctx, owner, bootstrap)
	return r.settleProvision(ctx, owner, info, err)
}

func (r *runtimeLifecycle) createProvision(ctx context.Context, owner deployment.Allocation, bootstrap sandbox.Bootstrap) (sandbox.Info, error) {
	started := time.Now()
	info, err := r.config.Provider.Create(ctx, bootstrap)
	observeExecutionStage(ctx, "provider_create", started, err, "allocation_id", owner.ID,
		"session_id", owner.AttachedSessionID, "environment_id", owner.EnvironmentID, "device_id", owner.DeviceID, "node_id", r.nodeID)
	logComputeStep(ctx, owner, "create", started, err)
	return info, err
}

// The lifecycle owner reserves capacity in scan order before starting a Provider call.
func (r *runtimeLifecycle) reserveProvision(ctx context.Context, tenant, environment, providerKey string, bootstrap *sandbox.Bootstrap) (result deployment.Allocation, resultErr error) {
	// The lifecycle lane, not provider configuration, owns node identity.
	if (r.nodeID == "") != (r.config.Mode == string(sandbox.DeploymentDirect)) {
		return deployment.Allocation{}, sandbox.ErrOwnership
	}
	if providerKey != r.config.InstallationID {
		return deployment.Allocation{}, sandbox.ErrInvalid
	}
	if wait := r.capacityWait(environment, time.Now()); wait > 0 {
		return deployment.Allocation{}, &sandbox.CapacityError{RetryAfter: wait}
	}

	if r.nodeID != "" {
		key := deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment}
		target, err := r.reader.LifecyclePlacement(ctx, key)
		if err != nil {
			return deployment.Allocation{}, err
		}
		if target.PlacementNodeID != r.nodeID {
			return deployment.Allocation{}, sandbox.ErrOwnership
		}
		if target.PlacementReleased && target.AllocationID == "" {
			return deployment.Allocation{}, deployment.ErrAllocationConflict
		}
		if !target.PlacementReleased {
			expected := placement.Reserved{NodeID: target.PlacementNodeID, Generation: target.PlacementGeneration}
			defer func() {
				if resultErr == nil || result.ID != "" {
					return
				}
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				// A lapsed demand can revive before the lock. No Create was
				// attempted, so a new wake must keep its final opportunity.
				lapsed := errors.Is(resultErr, deployment.ErrPlacementDemandLapsed)
				expiredID := r.expiredCapacityID(cleanup, key, resultErr)
				released, releaseErr := r.deployment.SettleFailedPlacement(cleanup, key, expected, expiredID)
				// Input that arrived since the check was skipped as reserved; rescan now, not at the next tick.
				if releaseErr == nil && released {
					delete(r.deferred, environment)
					if lapsed || expiredID != "" {
						r.freedSlot()
					}
				}
				resultErr = errors.Join(resultErr, releaseErr)
			}()
		}
	}
	environmentValue, err := r.sessions.GetEnvironment(ctx, tenant, environment)
	if err != nil {
		return deployment.Allocation{}, err
	}
	placement, err := parseEnvironmentPlacement(environmentValue.Configuration)
	if err != nil || placement.Type != "openai_hosted" {
		return deployment.Allocation{}, sandbox.ErrInvalid
	}
	key := deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment}
	existing, lookupErr := r.reader.EnvironmentAllocation(ctx, key)

	// Local preparation can consume the retry budget before another
	// Create reaches the Provider. Never settle an allocated attempt here.
	if lookupErr == nil && existing.CapacityDeferred() && existing.NodeID == "" && r.nodeID == "" {
		defer func() {
			if resultErr == nil || result.ID != "" {
				return
			}

			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			expiredID := r.expiredCapacityID(cleanup, key, resultErr)
			if expiredID == "" || expiredID != existing.ID {
				return
			}
			failed, err := r.deployment.ExpireDeferredDirectCreation(cleanup, key, providerKey, expiredID)
			if failed {
				delete(r.deferred, environment)
			}
			resultErr = errors.Join(resultErr, err)
		}()
	}
	if errors.Is(lookupErr, deployment.ErrNotFound) || (lookupErr == nil && existing.State == "released") {
		if r.config.Generation == 0 {
			return deployment.Allocation{}, ErrExecutionUnavailable
		}
		if err := r.computeFreshCapacity(ctx, providerKey); err != nil {
			return deployment.Allocation{}, err
		}
		if policy := r.config.Suspension; policy != nil && (r.config.ProviderKind == "" || r.config.Mode == "direct") {
			count, err := r.reader.CountRetainedAllocations(ctx, providerKey)
			if err != nil {
				return deployment.Allocation{}, err
			}
			if count >= int64(policy.MaxRetained) {
				return deployment.Allocation{}, ErrExecutionUnavailable
			}
		}
	} else if lookupErr != nil {
		return deployment.Allocation{}, lookupErr
	}
	spec, err := r.workspaceSpecification(ctx, deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment}, "")
	if err != nil {
		return deployment.Allocation{}, err
	}
	if environmentValue.ExternalWorkspace && spec.Workspace == nil {
		return deployment.Allocation{}, workspacefs.ErrUnsupported
	}
	var workspace *workspacefs.Binding
	if spec.Workspace != nil {
		existing, lookupErr := r.reader.EnvironmentAllocation(ctx, deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment})
		if lookupErr != nil && !errors.Is(lookupErr, deployment.ErrNotFound) {
			return deployment.Allocation{}, lookupErr
		}
		// Input that expired since the placement was reserved prepares nothing. A direct deployment has no placement demand.
		if r.config.Mode == string(sandbox.DeploymentNodes) && (errors.Is(lookupErr, deployment.ErrNotFound) || existing.State == "released") {
			lapsed, demandErr := r.reader.PlacementDemandLapsed(ctx, deployment.AllocationKey{TenantID: tenant, EnvironmentID: environment})
			if demandErr != nil {
				return deployment.Allocation{}, demandErr
			}
			if lapsed {
				return deployment.Allocation{}, deployment.ErrPlacementDemandLapsed
			}
		}
		if errors.Is(lookupErr, deployment.ErrNotFound) {
			workspace, err = r.workspaces.Ensure(ctx, tenant, environment, r.config.WorkspaceRequirements, spec.Resources.EnvironmentDiskMiB)
			if err == nil && workspace == nil {
				err = workspacefs.ErrUnavailable
			}
			if err != nil {
				return deployment.Allocation{}, err
			}
		} else if existing.State == "released" {
			workspace, err = r.workspaces.GetReady(ctx, tenant, environment, r.config.WorkspaceRequirements)
			if err != nil {
				return deployment.Allocation{}, err
			}
			if workspace == nil {
				return deployment.Allocation{}, workspacefs.ErrNotFound
			}
		} else if existing.NodeID != r.nodeID {
			return existing, sandbox.ErrOwnership
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return deployment.Allocation{}, err
	}
	token := hex.EncodeToString(secret)
	owner, err := r.deployment.ReserveAllocation(ctx, key, providerKey, runtimedevice.HashCredential(token))
	if err != nil {
		return owner, err
	}
	if owner.NodeID != r.nodeID {
		return owner, sandbox.ErrOwnership
	}
	if owner.Replayed {
		return owner, nil
	}
	if err := r.lease.CheckOwnership(ctx); err != nil {
		return owner, err
	}
	reserved, err := r.workspaceSpecification(ctx, owner.Key(), owner.ID)
	if err != nil {
		return owner, err
	}
	egress, err := r.environmentEgress(ctx, owner, environmentValue, reserved.Network)
	if err != nil {
		return owner, err
	}
	harness := ""
	if environmentValue.SessionOwned && environmentValue.AttachedSessionID != "" {
		session, err := r.sessions.GetSession(ctx, tenant, environmentValue.AttachedSessionID)
		if err != nil {
			return owner, err
		}
		harness = session.Engine
	}
	*bootstrap = sandbox.Bootstrap{
		Reference: runtimeReference(owner), DeviceID: owner.DeviceID,
		Workspace: workspace, Egress: egress, Harness: harness, CoreURL: r.config.CoreURL, Credential: token,
		SuspendControl: sandbox.SupportsCheckpoint(r.config.Provider.ProviderOperations()),
	}
	return owner, nil
}

func (r *runtimeLifecycle) settleProvision(ctx context.Context, owner deployment.Allocation, info sandbox.Info, err error) (deployment.Allocation, error) {
	absent := info.Reference == runtimeReference(owner) && info.CreateSettled && info.State == "absent"
	if errors.Is(err, sandbox.ErrCapacity) {
		return r.settleCapacity(ctx, owner, info, err)
	}
	delete(r.deferred, owner.EnvironmentID)
	if absent {
		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		released, releaseErr := r.deployment.ReleaseAbsentCreation(record, owner)
		cancel()
		if releaseErr != nil {
			return owner, releaseErr
		}
		if err == nil {
			err = sandbox.ErrComputeUnconfirmed
		}
		return released, err
	}
	if info.Reference == runtimeReference(owner) && info.CreateSettled {
		settled, settleErr := r.deployment.SettleCreation(ctx, owner)
		if settleErr != nil {
			return owner, settleErr
		}
		owner = settled
	}
	if err != nil {
		// Explicit invalid/foreign bootstrap cannot become an authorized Runtime.
		// Other failures may hide a successful Create; retain recovery for those.
		if errors.Is(err, sandbox.ErrInvalid) || errors.Is(err, sandbox.ErrOwnership) {
			if _, cleanupErr := r.deployment.RequestCleanup(ctx, owner); cleanupErr != nil {
				return owner, cleanupErr
			}
		}
		// Reconciliation observes the original allocation; it never sends Create again.
		return owner, err
	}
	if info.Reference != runtimeReference(owner) || info.ProviderID == "" || info.State != "running" || !info.BootstrapComplete {
		return owner, sandbox.ErrOwnership
	}
	owner, err = r.deployment.ObserveRunning(ctx, owner)
	if err != nil {
		return owner, err
	}
	// Bootstrap may already have established its authenticated Runtime connection.
	// Publish it now rather than waiting for the next maintenance observation.
	return owner, r.observeConnection(ctx, owner)
}

// ReconcileManagedRuntimes is also callable before serving admission. One scan
// observes existing allocations and bootstraps committed resources without an
// allocation. It never retries an existing Create or native work.
func (w *Worker) ReconcileManagedRuntimes(ctx context.Context) error {
	return w.runtimes.reconcile(ctx)
}

func (r *runtimeLifecycle) reconcile(ctx context.Context) (scanErr error) {
	ctx = lifecycleTrace(ctx)
	started := time.Now()
	log.Ctx(ctx).Info("runtime reconciliation started", "node_id", r.nodeID)
	defer func() { observeExecutionStage(ctx, "runtime_reconcile_total", started, scanErr, "node_id", r.nodeID) }()
	operation, finish, err := r.beginReconcile(ctx)
	if err != nil {
		return err
	}
	ctx = operation
	defer finish()
	inventoryAt := time.Now()
	rows, err := r.reader.LifecycleAllocations(ctx, r.nodeID, r.cursor)
	observeRuntimeInventory(ctx, inventoryAt, err, r.nodeID, false, len(rows))
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		wrapped := r.cursor != ""
		r.cursor = ""
		if wrapped {
			// Service the next page now instead of spending a ticker interval on EOF.
			// Refill only once so an empty store still returns without spinning.
			inventoryAt = time.Now()
			rows, err = r.reader.LifecycleAllocations(ctx, r.nodeID, "")
			observeRuntimeInventory(ctx, inventoryAt, err, r.nodeID, true, len(rows))
			if err != nil {
				return err
			}
		}
	}
	scanAt := time.Now()
	observed := 0
	defer func() {
		if len(rows) > 0 {
			observeExecutionStage(ctx, "runtime_reconcile", scanAt, scanErr, "node_id", r.nodeID, "allocation_count", len(rows), "observed_count", observed)
		}
	}()
	for _, owner := range rows {
		observed++
		r.cursor = owner.ID
		operation, stop := context.WithTimeout(ctx, 30*time.Second)
		observeAt := time.Now()
		err := r.observe(operation, owner)
		observeExecutionStage(ctx, "runtime_observe", observeAt, err, "allocation_id", owner.ID, "session_id", owner.AttachedSessionID, "node_id", r.nodeID)
		r.recordObservation(ctx, owner, err)
		stop()
		if err != nil {
			if ownership := r.lease.CheckOwnership(ctx); ownership != nil {
				return ownership
			}
			// Provider errors can include operator configuration. Log safe identity
			// only; retain the durable owner for the next bounded observation.
			log.Ctx(ctx).Warn("managed Runtime observation incomplete", "allocation_id", owner.ID)
		}
	}
	return r.provisionPending(ctx)
}

func (r *runtimeLifecycle) observe(ctx context.Context, owner deployment.Allocation) error {
	if owner.ProviderKey != r.config.InstallationID || owner.NodeID != r.nodeID {
		return sandbox.ErrOwnership
	}
	if owner.Ended || owner.Expired || owner.State == "cleanup_pending" {
		var err error
		owner, err = r.deployment.RequestCleanup(ctx, owner)
		if err != nil {
			return err
		}
		if peer, err := r.registry.LookupDevice(owner.DeviceID); err == nil {
			draining, err := peer.DrainArchivedCancellation(ctx)
			if err != nil {
				return err
			}
			if draining {
				return nil
			}
		}
		r.clearRuntimeState(owner)
	} else if owner.ComputePhase == "disabled" || owner.ComputePhase == "running" {
		if err := r.observeConnection(ctx, owner); err != nil {
			return err
		}
	}
	if owner.ComputePhase != "disabled" {
		return r.observeCompute(ctx, owner)
	}
	if owner.AttachedSessionID == "" && owner.State == "running" && owner.CreateSettled && r.config.Suspension == nil {
		// Without checkpoints, an idle unattached Environment requests its
		// compute release at the idle timeout.
		released, err := r.deployment.ReleaseIdleUnattached(ctx, owner)
		if err == nil {
			return r.observe(ctx, released)
		}
		if !errors.Is(err, deployment.ErrNotIdle) && !errors.Is(err, deployment.ErrAllocationConflict) {
			return err
		}
	}
	provider := r.config.Provider
	if owner.ProviderKey != r.config.InstallationID {
		return sandbox.ErrInvalid
	}
	if err := r.lease.CheckOwnership(ctx); err != nil {
		return err
	}
	// The start deadline bounds the wait whatever the Provider reports; the
	// database clock decides, and a refusal leaves the allocation as is.
	if owner.State == "creating" && time.Since(owner.CreatedAt) >= deployment.ComputeStartDeadline {
		released, err := r.deployment.ReleaseUnstarted(ctx, owner)
		if err == nil {
			return r.observe(ctx, released)
		}
		if !errors.Is(err, deployment.ErrAllocationConflict) {
			return err
		}
	}
	info, err := provider.GetInfo(ctx, runtimeReference(owner))
	cleanup := owner.Ended || owner.Expired || owner.State == "cleanup_pending"
	// An unreadable or drifted Provider state disqualifies execution, not
	// cleanup already authorized by Core: Kill independently verifies
	// ownership before removing anything.
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) && (!cleanup || errors.Is(err, sandbox.ErrOwnership)) {
		return err
	}
	// A configuration rejection still reports the Reference and settlement.
	invalidCleanup := cleanup && errors.Is(err, sandbox.ErrInvalid)
	running := err == nil && info.Reference == runtimeReference(owner) && info.ProviderID != "" && info.State == "running"
	if (err == nil || invalidCleanup && info.CreateSettled) && info.Reference != runtimeReference(owner) {
		return sandbox.ErrOwnership
	}
	settled := info.CreateSettled && (err == nil || invalidCleanup)
	if (settled || running && info.BootstrapComplete) && !owner.CreateSettled {
		// Explicit settlement can accompany a configuration rejection. Missing
		// compute, a timeout or a successful Kill alone cannot settle Create.
		owner, err = r.deployment.SettleCreation(ctx, owner)
		if err != nil {
			return err
		}
	}
	if owner.Ended || owner.Expired || owner.State == "cleanup_pending" {
		owner, err = r.deployment.RequestCleanup(ctx, owner)
		if err != nil {
			return err
		}
		if err := r.lease.CheckOwnership(ctx); err != nil {
			return err
		}
		if err := provider.Kill(ctx, runtimeReference(owner)); err != nil {
			return err
		}
		if !owner.CreateSettled {
			return nil // Keep scanning unknown creation; absence is not a final receipt.
		}
		_, err = r.deployment.ReleaseAllocation(ctx, owner)
		if err == nil {
			r.freedSlot()
		}
		return err
	}
	// A stopped or missing container does not authorize destroying retained
	// workspace/history. Preserve it until explicit cleanup or actual expiry.
	if !running || !info.BootstrapComplete {
		if owner.NodeID != "" {
			if errors.Is(err, sandbox.ErrNotFound) && owner.CreateSettled {
				return sandbox.ErrNotFound
			}
			return sandbox.ErrComputeUnconfirmed
		}
		return nil
	}
	owner, err = r.deployment.ObserveRunning(ctx, owner)
	if err != nil {
		return err
	}
	environment, err := r.sessions.GetEnvironment(ctx, owner.TenantID, owner.EnvironmentID)
	if err != nil {
		return err
	}
	if r.config.Suspension != nil && environment.Initialization == "complete" {
		return r.enableCompute(ctx, owner)
	}
	if !r.runtimeConnected(owner.DeviceID) {
		return nil
	}
	renewed, err := provider.Renew(ctx, runtimeReference(owner))
	if err != nil {
		return err
	}
	if renewed.Reference != runtimeReference(owner) || renewed.State != "running" || !renewed.BootstrapComplete {
		return sandbox.ErrOwnership
	}
	_, err = r.deployment.CheckRunning(ctx, owner)
	return err
}

// runtimeConnected is the renewal condition: running compute keeps its native
// lease while the allocation's Runtime holds an open connection.
func (r *runtimeLifecycle) runtimeConnected(device string) bool {
	peer, err := r.registry.LookupDevice(device)
	return err == nil && !peer.IsClosed()
}

// Environment identity owns connectivity; preparation has an independent owner.
func (r *runtimeLifecycle) clearRuntimeState(owner deployment.Allocation) {
	delete(r.connections, owner.EnvironmentID)
	r.forgetAwaitingConnection(owner.DeviceID)
}

func runtimeReference(owner deployment.Allocation) sandbox.Reference {
	return sandbox.Reference{TenantID: owner.TenantID, EnvironmentID: owner.EnvironmentID, AllocationID: owner.ID}
}

func (w *Worker) runManagedRuntimes(ctx context.Context) error {
	return w.runtimes.run(ctx)
}

// Manager deployments reserve capacity with Session placement before provisioning.
func (r *runtimeLifecycle) computeFreshCapacity(ctx context.Context, key string) error {
	if r.config.ProviderKind != "" && r.config.Mode != "direct" {
		return nil
	}
	return r.computeCapacity(ctx, key)
}

// workspaceSpecification reads the immutable generation selected for this
// Environment. A restore also fences the exact allocation before native I/O.
func (r *runtimeLifecycle) workspaceSpecification(ctx context.Context, key deployment.AllocationKey, allocationID string) (sandbox.DeploymentSpec, error) {
	target, err := r.reader.LifecyclePlacement(ctx, key)
	if err != nil {
		return sandbox.DeploymentSpec{}, err
	}
	if allocationID != "" && target.AllocationID != allocationID {
		return sandbox.DeploymentSpec{}, sandbox.ErrOwnership
	}
	var spec sandbox.DeploymentSpec
	if err := json.Unmarshal(target.Specification, &spec); err != nil {
		return sandbox.DeploymentSpec{}, sandbox.ErrInvalid
	}
	if spec.Workspace != nil {
		if r.workspaces == nil || r.config.WorkspaceRequirements == nil {
			return sandbox.DeploymentSpec{}, workspacefs.ErrUnavailable
		}
		if err := workspacefs.ValidateCombination(*r.config.WorkspaceRequirements, *spec.Workspace, spec.Resources.EnvironmentDiskMiB); err != nil {
			return sandbox.DeploymentSpec{}, err
		}
	}
	return spec, nil
}

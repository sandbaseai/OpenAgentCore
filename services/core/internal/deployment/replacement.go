package deployment

import (
	"context"
	"encoding/json"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/deployment/placement"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
)

// EnsurePlacement reserves first or retained demand before entering a node lifecycle.
// The Harness declaration and actual selected generation are validated
// before committing its reservation.
func (e *ExecutionOperations) EnsurePlacement(ctx context.Context, key AllocationKey, installation string) (placement.Reserved, error) {
	key, err := key.parse()
	if err != nil {
		return placement.Reserved{}, err
	}
	installation, err = parseID(installation)
	if err != nil {
		return placement.Reserved{}, err
	}
	var result placement.Reserved
	err = e.storage.WithReservation(ctx, key, func(locked sessions.LockedSession, tx ReservationTx) error {
		if err := locked.Public(); err != nil {
			return err
		}
		existing, found, err := tx.FindAllocation()
		if err != nil {
			return err
		}
		environment, err := tx.LoadEnvironment(ctx)
		if err != nil {
			return err
		}
		kind, err := sessions.EnvironmentType(environment.Configuration)
		if err != nil || kind != "openai_hosted" || environment.Status == "failed" || environment.Status == "expired" {
			return ErrAllocationConflict
		}
		if found {
			if existing.State != "released" {
				return ErrAllocationConflict
			}
			allowed, err := tx.CanReplaceAllocation()
			if err != nil {
				return err
			}
			if !allowed {
				return ErrAllocationConflict
			}
		} else if environment.Initialization != "pending" && environment.Initialization != "complete" {
			return ErrAllocationConflict
		}
		d, err := tx.LockDeployment()
		if err != nil {
			return err
		}
		if err := e.service.rules.CheckAdmission(d, installation); err != nil {
			return err
		}
		if d.Mode != string(sandbox.DeploymentNodes) {
			return ErrAllocationConflict
		}
		reserved, err := tx.LoadReserved()
		if err != nil {
			return err
		}
		if !reserved.Released {
			if err := placement.CheckReserved(reserved); err != nil {
				return err
			}
			result = reserved
			return nil
		}
		nodes, err := tx.LoadNodes()
		if err != nil {
			return err
		}
		filtered, err := e.eligibleNodes(d, nodes, locked.Engine, found || environment.ExternalWorkspace, tx.LoadGenerationSpecification)
		if err != nil {
			return err
		}

		selected, err := e.service.rules.DecidePlacement(d, filtered)
		if err != nil {
			return err
		}
		if selected == nil {
			return ErrAllocationConflict
		}
		if err := tx.ReservePlacement(*selected); err != nil {
			return err
		}
		result = placement.Reserved{NodeID: selected.NodeID, Generation: selected.Generation, Available: true}
		return nil
	})
	return result, err
}

// eligibleNodes applies one generation and Harness compatibility decision for
// allocation admission and capacity-pressure decisions. Retained files require
// another external-storage generation; new Sessions may select either kind.
func (e *ExecutionOperations) eligibleNodes(d placement.Deployment, nodes []placement.Node, engineKind string, retained bool, loadGeneration func(uint64) (GenerationSpecification, error)) ([]placement.Node, error) {
	// An Environment with no attached Session has no Harness and no native history to retain.
	historySupported := true
	if engineKind != "" {
		declaration, known := e.harnesses.Lookup(engineKind)
		if !known {
			return nil, sessions.ErrInvalidInput
		}
		historySupported = declaration.Capabilities.RetainedNativeHistory.IsSupported()
	}
	compatible := make(map[uint64]bool)
	filtered := make([]placement.Node, 0, len(nodes))
	for _, node := range nodes {
		if node.ReadyGeneration == nil {
			// Placement cannot select it, but preserves its preparing diagnosis.
			filtered = append(filtered, node)
			continue
		}
		generation := *node.ReadyGeneration
		accepts, known := compatible[generation]
		if !known {
			specification := d.Specification
			if generation != d.Generation {
				stored, err := loadGeneration(generation)
				if err != nil {
					return nil, err
				}
				specification = stored.Specification
			}
			var spec sandbox.DeploymentSpec
			if err := json.Unmarshal(specification, &spec); err != nil {
				return nil, err
			}
			accepts = (!retained || spec.Workspace != nil) && sessions.ValidateRetainedHistory(spec.Workspace != nil, historySupported) == nil
			compatible[generation] = accepts
		}
		if accepts {
			filtered = append(filtered, node)
		}
	}
	return filtered, nil
}

// ReleaseFailedPlacement yields a failed preparation attempt without touching
// filesystem identity or an allocation that already owns compute.
func (e *ExecutionOperations) ReleaseFailedPlacement(ctx context.Context, key AllocationKey, expected placement.Reserved) error {
	_, err := e.SettleFailedPlacement(ctx, key, expected, "")
	return err
}

// SettleFailedPlacement reports whether it released the reservation. A
// lapsed wake yields its slot without failing the retained Environment.
// Only the exact deferred allocation may exhaust its capacity window.
func (e *ExecutionOperations) SettleFailedPlacement(ctx context.Context, key AllocationKey, expected placement.Reserved, expiredID string) (bool, error) {
	key, err := key.parse()
	if err != nil {
		return false, err
	}
	if expected.NodeID == "" || expected.Generation == 0 {
		return false, sandbox.ErrInvalid
	}
	released := false
	err = e.storage.WithReservation(ctx, key, func(_ sessions.LockedSession, tx ReservationTx) error {
		if _, err := tx.LockDeployment(); err != nil {
			return err
		}
		existing, found, err := tx.FindAllocation()
		if err != nil {
			return err
		}
		if found && existing.State != "released" {
			return nil
		}
		reserved, err := tx.LoadReserved()
		if err != nil {
			return err
		}
		if reserved.Released || reserved.NodeID != expected.NodeID || reserved.Generation != expected.Generation {
			return nil
		}
		// A transient preparation failure must not orphan a deferred
		// Create. Without a reservation, the placement scan sees a released
		// allocation with no initialized workspace and cannot retry it.
		if found && existing.CapacityDeferred() && !existing.Ended && !existing.Expired &&
			existing.NodeID == reserved.NodeID && existing.DeploymentGeneration == reserved.Generation {
			environment, err := tx.LoadEnvironment(ctx)
			if err != nil {
				return err
			}
			if environment.Status != "failed" && environment.Status != "expired" {
				lapsed, err := tx.LoadPlacementDemandLapsed()
				if err != nil {
					return err
				}
				if !lapsed {
					if expiredID == "" || existing.ID != expiredID {
						return nil
					}
					if err := sessions.FailEnvironment(ctx, tx, environment, sessions.CapacityFailureReason, nil); err != nil {
						return err
					}
				}
			}
		}
		released = true
		return tx.ReleaseFailedPlacement(expected)
	})
	return released && err == nil, err
}

// ExpireDeferredDirectCreation settles a refused direct Create when local
// preparation prevented the last retry. It cannot end a new allocation or
// cross a deployment change, reset or public deletion.
func (e *ExecutionOperations) ExpireDeferredDirectCreation(ctx context.Context, key AllocationKey, installation, expiredID string) (bool, error) {
	key, err := key.parse()
	if err != nil {
		return false, err
	}
	if expiredID == "" || installation == "" {
		return false, ErrInvalidInput
	}
	failed := false
	err = e.storage.WithReservation(ctx, key, func(locked sessions.LockedSession, tx ReservationTx) error {
		if locked.Deleted {
			return nil
		}
		d, err := tx.LockDeployment()
		if err != nil {
			return err
		}
		if d.Mode != string(sandbox.DeploymentDirect) || d.Resetting || d.Generation == 0 || d.InstallationID != installation {
			return nil
		}
		current, found, err := tx.FindAllocation()
		if err != nil || !found {
			return err
		}
		if current.Key() != key || current.ID != expiredID || current.NodeID != "" || current.ProviderKey != installation ||
			current.DeploymentGeneration != d.Generation || current.Ended || current.Expired || !current.CapacityDeferred() {
			return nil
		}
		environment, err := tx.LoadEnvironment(ctx)
		if err != nil {
			return err
		}
		if environment.Status == "failed" || environment.Status == "expired" {
			return nil
		}
		if err := sessions.FailEnvironment(ctx, tx, environment, sessions.CapacityFailureReason, nil); err != nil {
			return err
		}
		failed = true
		return nil
	})
	return failed && err == nil, err
}

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	obslog "github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"

	v1 "github.com/MiniMax-AI/OpenAgentCore/contracts/agents-api/v1"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/workspacefs"
)

// errInputQueued reports an input reserved while the Worker drains: it is not
// admitted yet, and the next execution owner admits it before its deadline.
var errInputQueued = fmt.Errorf("%w: the input stays queued for the next execution owner", ErrExecutionUnavailable)

var (
	ErrEnvironmentInputExpired   = errors.New("environment input expired before admission")
	ErrEnvironmentInputCancelled = errors.New("environment input cancelled before admission")
	ErrExecutionUnavailable      = errors.New("execution ownership is unavailable")
)

func preparedEnvironmentConfiguration(configuration json.RawMessage) bool {
	var snapshot Snapshot
	return json.Unmarshal(configuration, &snapshot) == nil &&
		(snapshot.Environment.Type == "self_hosted" || snapshot.Environment.Type == "openai_hosted")
}

func (w *Worker) validateEnvironmentAdmission(ctx context.Context, engine string, configuration json.RawMessage) error {
	var snapshot Snapshot
	if json.Unmarshal(configuration, &snapshot) != nil {
		return sessions.ErrInvalidInput
	}
	switch snapshot.Environment.Type {
	case "self_hosted":
		if w.dispatcher.Registry == nil {
			return sessions.ErrInvalidInput
		}
	case "openai_hosted":
		ready, err := w.runtimes.ensureDeployment(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return ErrExecutionUnavailable
		}
	default:
		return sessions.ErrInvalidInput
	}
	return w.dispatcher.ValidateSessionConfiguration(engine, configuration)
}

func (w *Worker) validateCreation(ctx context.Context, input sessions.CreateSession) error {
	if err := w.dispatcher.ValidateEngineInputs(input.Engine, input.Configuration, input.InitialInputs); err != nil {
		return err
	}
	if preparedEnvironmentConfiguration(input.Configuration) {
		if err := w.validateEnvironmentAdmission(ctx, input.Engine, input.Configuration); err != nil {
			return err
		}
		var snapshot Snapshot
		if err := json.Unmarshal(input.Configuration, &snapshot); err != nil {
			return sessions.ErrInvalidInput
		}
		// An attached Environment passed workspace and network admission when it was created.
		if snapshot.Environment.Type == "openai_hosted" && input.EnvironmentID == "" {
			if err := w.runtimes.validateWorkspaceAdmission(ctx); err != nil {
				return err
			}
			if err := w.runtimes.validateNetworkAdmission(snapshot.Environment.Network); err != nil {
				return err
			}
		}
		if len(input.InitialInputs) == 0 && snapshot.Environment.Type == "self_hosted" {
			return nil
		}
		return w.checkAdmissionOwnership(ctx)
	}
	if !w.dispatcher.canAdmitInputs(input.Engine, input.Configuration) {
		return sessions.ErrInvalidInput
	}
	return nil
}

func (w *Worker) submitEnvironmentInputs(ctx context.Context, session sessions.Session, key string, inputs []sessions.Input) (receipts []sessions.InputReceipt, err error) {
	checkAt := time.Now()
	err = w.validateEnvironmentAdmission(ctx, session.Engine, session.Configuration)
	observeExecutionStage(ctx, "input_validate", checkAt, err, "session_id", session.ID)
	if err != nil {
		return nil, err
	}
	checkAt = time.Now()
	err = w.checkAdmissionOwnership(ctx)
	observeExecutionStage(ctx, "input_ownership", checkAt, err, "session_id", session.ID)
	if err != nil {
		return nil, err
	}
	kind := ""
	if len(inputs) > 0 {
		kind = inputs[0].Kind
	}
	if (kind == "cancel" || kind == "tool_result") && !slices.ContainsFunc(inputs, func(input sessions.Input) bool { return input.Kind != kind }) {
		// Neither kind creates a Turn. The Session lock preserves target and retry identity.
		return w.admitInputs(ctx, session.TenantID, session.ID, key, inputs)
	}
	changed, unsubscribe := w.dispatcher.notifications.subscribe(session.TenantID, session.ID)
	defer unsubscribe()
	reservedAt := time.Now()
	reserve, cancel := context.WithTimeout(ctx, 5*time.Second)
	reservation, err := w.dispatcher.Sessions.ReserveEnvironmentInput(reserve, session.TenantID, session.ID, key, inputs)
	cancel()
	observeExecutionStage(ctx, "input_reserve", reservedAt, err, "session_id", session.ID)
	if err != nil {
		return nil, err
	}
	obslog.Ctx(ctx).Info("environment input reserved", "session_id", session.ID,
		"reservation_id", reservation.ID, "execution_trace_id", reservationTraceID(reservation.ID).String(), "state", reservation.State)
	admittedAt := time.Now()
	var notificationWakeups, pollWakeups int
	lastWake := "none"
	defer func() {
		observeExecutionStage(ctx, "input_admission_wait", admittedAt, err,
			"session_id", session.ID, "reservation_id", reservation.ID, "state", reservation.State,
			"notification_wakeups", notificationWakeups, "poll_wakeups", pollWakeups, "last_wake_source", lastWake)
	}()
	w.wakeScheduler()
	if reservation.State == sessions.EnvironmentInputPending {
		w.hintRuntimeWake(ctx, session)
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch reservation.State {
		case sessions.EnvironmentInputAdmitted:
			return reservation.Receipts, nil
		case sessions.EnvironmentInputFailed:
			return nil, sessions.ErrEnvironmentUnavailable
		case sessions.EnvironmentInputExpired:
			return nil, ErrEnvironmentInputExpired
		case sessions.EnvironmentInputCancelled:
			return nil, ErrEnvironmentInputCancelled
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-w.draining:
			// A draining Worker admits nothing; the reservation stays pending
			// for the next execution owner until its deadline.
			return nil, errInputQueued
		case <-ticker.C:
			pollWakeups++
			lastWake = "poll"
		case <-changed:
			notificationWakeups++
			lastWake = "notification"
		}
		if err := w.checkAdmissionOwnership(ctx); err != nil {
			return nil, err
		}
		reservation, err = w.environmentInputOutcome(ctx, session, reservation)
		if err != nil {
			return nil, err
		}
	}
}

func (w *Worker) environmentInputOutcome(ctx context.Context, session sessions.Session, reservation sessions.EnvironmentInputReservation) (sessions.EnvironmentInputReservation, error) {
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The database rechecks its clock under the Session lock before settlement.
	var result sessions.EnvironmentInputReservation
	var err error
	if !time.Now().Before(reservation.Deadline) {
		result, err = w.dispatcher.Sessions.ExpireEnvironmentInput(read, session.TenantID, session.ID, reservation.ID)
	} else {
		result, err = w.dispatcher.SessionsReader.GetEnvironmentInputReservation(read, session.TenantID, session.ID, reservation.ID)
	}
	if err == nil && result.ID == reservation.ID {
		w.schedulingObservations.handlerOutcome(ctx, session.ID, result)
	}
	return result, err
}

func (w *Worker) checkAdmissionOwnership(ctx context.Context) error {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := w.CheckOwnership(check); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrExecutionUnavailable
	}
	return nil
}

func (m *runtimeManager) validateWorkspaceAdmission(ctx context.Context) error {
	m.mu.Lock()
	config := m.config
	m.mu.Unlock()
	if config.Workspace == nil {
		return nil
	}
	if m.workspaces == nil {
		return workspacefs.ErrUnavailable
	}
	declaration, err := m.workspaces.Declaration(ctx)
	if err != nil {
		return err
	}
	if declaration == nil {
		return workspacefs.ErrUnavailable
	}
	if config.WorkspaceRequirements == nil {
		return workspacefs.ErrUnsupported
	}
	return workspacefs.ValidateCombination(*config.WorkspaceRequirements, *declaration, config.Resources.EnvironmentDiskMiB)
}

// validateNetworkAdmission checks the Environment network policy against the
// current deployment: its Provider's declaration and its network cap.
func (m *runtimeManager) validateNetworkAdmission(policy *v1.EnvironmentNetworkInput) error {
	m.mu.Lock()
	config := m.config
	m.mu.Unlock()
	return admitNetwork(config.NetworkSupport, config.Network, policy)
}

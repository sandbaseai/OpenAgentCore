package execution

import (
	"context"
	"errors"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
)

type workerSchedule struct {
	turnCursor, environmentCursor string
	nextEnvironmentScan           time.Time
	environmentFirst              bool
}

type scheduledWork struct {
	sessions.ExecutionWork
	reservationID string
	observation   *schedulingObservation
}

func (s *workerSchedule) selectWork(ctx context.Context, w *Worker, devices []string, active map[string]bool, hinted bool, free int) ([]scheduledWork, error) {
	if hinted {
		s.nextEnvironmentScan = time.Time{}
	}
	turns, err := w.dispatcher.SessionsReader.ListExecutionWork(ctx, s.turnCursor, []string{sessions.TurnQueued}, devices)
	if err != nil {
		return nil, err
	}
	if len(turns) == 0 && s.turnCursor != "" {
		s.turnCursor = ""
		turns, err = w.dispatcher.SessionsReader.ListExecutionWork(ctx, "", []string{sessions.TurnQueued}, devices)
		if err != nil {
			return nil, err
		}
	}
	var environments []sessions.EnvironmentInputWork
	var environmentScanStarted time.Time
	if !time.Now().Before(s.nextEnvironmentScan) {
		environmentScanStarted = time.Now()
		environments, err = w.dispatcher.SessionsReader.ListEnvironmentInputWork(ctx, s.environmentCursor, devices)
		if err != nil {
			return nil, err
		}
		s.nextEnvironmentScan = time.Now().Add(time.Second)
		if len(environments) == 0 && s.environmentCursor != "" {
			s.environmentCursor = ""
			// Retry the first page now instead of spending a scan interval on EOF.
			// A single refill preserves the candidate bound and cannot spin when empty.
			environmentScanStarted = time.Now()
			environments, err = w.dispatcher.SessionsReader.ListEnvironmentInputWork(ctx, "", devices)
			if err != nil {
				return nil, err
			}
		}
	}
	var selected []scheduledWork
	for len(turns)+len(environments) > 0 && len(selected) < free {
		var item scheduledWork
		if len(environments) > 0 && (s.environmentFirst || len(turns) == 0) {
			value := environments[0]
			environments = environments[1:]
			s.environmentCursor = value.ReservationID
			item = scheduledWork{ExecutionWork: sessions.ExecutionWork{TenantID: value.TenantID, SessionID: value.SessionID}, reservationID: value.ReservationID}
			item.observation = w.schedulingObservations.candidateFromScan(value.ReservationID, value.SessionID, environmentScanStarted)
			s.environmentFirst = false
		} else {
			item.ExecutionWork = turns[0]
			turns = turns[1:]
			s.turnCursor = item.TurnID
			s.environmentFirst = true
		}
		if active[item.SessionID] {
			continue
		}
		var ready bool
		if item.reservationID == "" {
			ready, err = w.bind(ctx, item.ExecutionWork)
		} else {
			ready, err = w.bindDevice(schedulingContext(ctx, item.observation), item.TenantID, item.SessionID, nil)
			if errors.Is(err, sessions.ErrNotFound) || errors.Is(err, sessions.ErrDeviceBindingConflict) {
				continue
			}
			if err == nil && !ready {
				// The Environment is prepared without a Harness; a connected
				// Runtime that lacks the Session's Harness fails its input.
				missing, err := w.harnessUnavailable(ctx, item.TenantID, item.SessionID)
				if err != nil {
					return nil, err
				}
				if missing {
					if err := w.dispatcher.sessionExecution.FailEnvironmentInput(ctx, item.TenantID, item.SessionID, item.reservationID, "runtime_preparation_failed"); err != nil && !errors.Is(err, sessions.ErrNotFound) {
						return nil, err
					}
				}
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		if !ready {
			continue
		}
		observeSchedulingState(schedulingContext(ctx, item.observation), "eligible_seen")
		observeSchedulingState(schedulingContext(ctx, item.observation), "selected")
		active[item.SessionID] = true
		selected = append(selected, item)
	}
	return selected, nil
}

func (w *Worker) runEnvironmentInput(ctx context.Context, item scheduledWork) error {
	ctx = schedulingContext(ctx, item.observation)
	run, err := w.dispatcher.RunEnvironmentInput(ctx, w.lease, item.TenantID, item.SessionID, item.reservationID)
	if run.Reservation.State != "" && run.Reservation.State != sessions.EnvironmentInputPending {
		outcome := "unknown"
		if run.Reservation.State == sessions.EnvironmentInputAdmitted && err == nil {
			outcome = "completed"
		} else if errors.Is(err, context.Canceled) || run.Reservation.State == sessions.EnvironmentInputCancelled {
			outcome = "cancelled"
		} else if err != nil {
			outcome = "failed"
		}
		w.schedulingObservations.finish(ctx, item.observation, outcome)
	}
	if err == nil {
		w.maybeAutoRetry(ctx, item.TenantID, run.Turn)
		return nil
	}
	if errors.Is(err, errPreparationFailed) && run.Reservation.State == sessions.EnvironmentInputPending {
		err = w.dispatcher.sessionExecution.FailEnvironmentInput(ctx, item.TenantID, item.SessionID, item.reservationID, "runtime_preparation_failed")
		if err == nil {
			w.schedulingObservations.finish(ctx, item.observation, "failed")
		}
		return err
	}
	if run.Reservation.State == sessions.EnvironmentInputAdmitted {
		return err
	}
	if run.Reservation.State != sessions.EnvironmentInputPending && !errors.Is(err, sessions.ErrNotFound) {
		return err
	}
	if ctx.Err() == nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Ctx(ctx).Warn("oac-core environment preparation did not complete", "reservation_id", item.reservationID)
	}
	return nil
}

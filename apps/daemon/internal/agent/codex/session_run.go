package codex

import (
	"context"
	"fmt"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

func (s *Session) startNative(ctx context.Context, plan SessionPlan, turn proto.TurnSettings, req proto.PromptRequestPayload) error {
	threadStarted := time.Now()
	mode := "reuse"
	if s.currentThreadID() == "" {
		mode = "start"
		if req.AgentSessionID != "" || req.RequireExistingNativeSession {
			mode = "resume"
		}
		if err := s.resolveThread(req, plan); err != nil {
			s.boundary.thread(mode, threadStarted)
			return err
		}
	}
	s.boundary.thread(mode, threadStarted)

	input, err := nativeInput(req.Input)
	if err != nil {
		return err
	}
	turnParams := TurnStartParams{
		ThreadID:       s.currentThreadID(),
		Input:          input,
		OutputSchema:   plan.OutputSchema,
		Model:          turn.Model,
		Effort:         turn.ReasoningEffort,
		ApprovalPolicy: approvalPolicyNever, ApprovalsReviewer: approvalsReviewerUser,
	}
	if turn.ServiceTier != "" {
		turnParams.ServiceTier = turn.ServiceTier
	}
	if turn.Review == "auto_review" {
		turnParams.ApprovalPolicy, turnParams.ApprovalsReviewer = approvalPolicyOnRequest, turn.Review
	}
	if turn.Model != "" {
		s.resolvedModel = turn.Model
	}
	turnCtx, turnCancel := context.WithTimeout(ctx, 10*time.Second)
	_, ackErr := s.rpc.requestWithResult(withNativeBoundary(turnCtx, s.boundary), "turn/start", turnParams, s.bindTurnResult)
	turnCancel()
	if ackErr != nil {
		s.cfg.logger.Warn("codex: turn/start ack failed", "run_id", s.runID, "err", ackErr)
		return fmt.Errorf("codex: turn/start: %w", ackErr)
	}

	return nil
}

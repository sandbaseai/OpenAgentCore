package runtimegateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/google/uuid"
)

// ReadWorkspaceFile observes one private operation; cancellation never retries or cancels native work.
func (s *Session) ReadWorkspaceFile(ctx context.Context, request proto.WorkspaceReadPayload) (proto.WorkspaceReadResultPayload, error) {
	if request.Operation != "" {
		return proto.WorkspaceReadResultPayload{}, errors.New("agentdaemon gateway: invalid byte read operation")
	}
	return s.readWorkspace(ctx, request)
}

func (s *Session) ListWorkspaceDirectory(ctx context.Context, request proto.WorkspaceReadPayload) (proto.WorkspaceReadResultPayload, error) {
	request.Operation = "directory"
	return s.readWorkspace(ctx, request)
}

// WorkspaceReadRange reports whether this connection selected the workspace
// read range extension. Without it, byte reads carry no offset or identity.
func (s *Session) WorkspaceReadRange() bool { return s.workspaceReadRange }

// BeginWorkspaceContent admits the connection's single file content read.
// It never queues: false means another content read is in flight.
func (s *Session) BeginWorkspaceContent() (func(), bool) {
	s.workspaceReadMu.Lock()
	defer s.workspaceReadMu.Unlock()
	if s.workspaceContent {
		return nil, false
	}
	s.workspaceContent = true
	var once sync.Once
	return func() {
		once.Do(func() { s.workspaceReadMu.Lock(); s.workspaceContent = false; s.workspaceReadMu.Unlock() })
	}, true
}

func (s *Session) readWorkspace(ctx context.Context, request proto.WorkspaceReadPayload) (proto.WorkspaceReadResultPayload, error) {
	var result proto.WorkspaceReadResultPayload
	if !proto.ValidWorkspaceReadRequest(request, s.workspaceReadRange) {
		return result, errors.New("agentdaemon gateway: invalid workspace read")
	}
	id := uuid.NewString()
	env, err := proto.NewEnvelope(proto.TypeWorkspaceRead, id, request)
	if err != nil || len(env.Payload) > proto.WorkspaceReadMaxRequestBytes {
		return result, errors.New("agentdaemon gateway: invalid workspace read")
	}
	s.workspaceReadMu.Lock()
	if s.IsClosed() {
		s.workspaceReadMu.Unlock()
		return result, ErrSessionClosed
	}
	if len(s.workspaceReads) >= 4 {
		s.workspaceReadMu.Unlock()
		return result, errors.New("agentdaemon gateway: workspace read capacity")
	}
	if s.workspaceReads == nil {
		s.workspaceReads = make(map[string]chan proto.Envelope)
	}
	replies := make(chan proto.Envelope, 1)
	s.workspaceReads[id] = replies
	s.workspaceReadMu.Unlock()
	defer func() { s.workspaceReadMu.Lock(); delete(s.workspaceReads, id); s.workspaceReadMu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, 17*time.Second)
	defer cancel()
	if err = s.Send(ctx, env); err != nil {
		return result, err
	}
	select {
	case reply, ok := <-replies:
		if !ok {
			return result, ErrSessionClosed
		}
		if reply.DecodePayload(&result) != nil || !validWorkspaceOperationResult(result, request, s.workspaceReadRange) {
			return proto.WorkspaceReadResultPayload{}, errors.New("agentdaemon gateway: invalid workspace read response")
		}
		return result, nil
	case <-ctx.Done():
		return result, ctx.Err()
	case <-s.closed:
		return result, ErrSessionClosed
	}
}

func validWorkspaceOperationResult(result proto.WorkspaceReadResultPayload, request proto.WorkspaceReadPayload, ranged bool) bool {
	if request.Operation == "" && ranged {
		return validRangedFileRead(result, request)
	}
	if result.File != nil {
		return false
	}
	if request.Operation == "directory" && result.Outcome == "completed" {
		return result.CloseAcknowledged && result.ErrorCode == "" && len(result.Data) == 0 && !result.Truncated && proto.ValidWorkspaceDirectory(result.Directory, request.MaxEntries)
	}
	// Only a directory request can report that its path names no directory.
	if request.Operation == "directory" && result.Outcome == "rejected" && result.ErrorCode == proto.WorkspaceReadNotDirectory {
		return result.Directory == nil && len(result.Data) == 0 && !result.Truncated && !result.CloseAcknowledged
	}
	return validWorkspaceReadResult(result, request.MaxBytes)
}

// validRangedFileRead accepts a completed window with its file identity, or a
// base outcome without one. Only a ranged read can report a changed file.
func validRangedFileRead(result proto.WorkspaceReadResultPayload, request proto.WorkspaceReadPayload) bool {
	if result.Outcome == "completed" {
		offset := int64(0)
		if request.Offset != nil {
			offset = *request.Offset
		}
		return result.CloseAcknowledged && result.ErrorCode == "" && result.Directory == nil && proto.ValidWorkspaceFileRead(result, offset, request.MaxBytes)
	}
	if result.File != nil {
		return false
	}
	if result.Outcome == "rejected" && result.ErrorCode == proto.WorkspaceReadFileChanged {
		return result.Directory == nil && len(result.Data) == 0 && !result.Truncated && !result.CloseAcknowledged
	}
	return validWorkspaceReadResult(result, request.MaxBytes)
}

func validWorkspaceReadResult(result proto.WorkspaceReadResultPayload, limit int) bool {
	if result.Directory != nil {
		return false
	}
	if result.Outcome == "completed" {
		return result.CloseAcknowledged && result.ErrorCode == "" && len(result.Data) <= limit &&
			(!result.Truncated || len(result.Data) == limit)
	}
	if len(result.Data) != 0 || result.Truncated || result.CloseAcknowledged {
		return false
	}
	if result.Outcome == "unknown" {
		return result.ErrorCode == "read_unconfirmed"
	}
	if result.Outcome != "rejected" {
		return false
	}
	switch result.ErrorCode {
	case "invalid_request", "resource_unavailable", "read_capacity", "not_found", "permission_denied":
		return true
	default:
		return false
	}
}

func (s *Session) dispatchWorkspaceRead(env proto.Envelope) {
	s.workspaceReadMu.Lock()
	defer s.workspaceReadMu.Unlock()
	if replies := s.workspaceReads[env.ID]; replies != nil {
		select {
		case replies <- env:
		default:
		}
	}
}

func (s *Session) closeWorkspaceReads() {
	s.workspaceReadMu.Lock()
	defer s.workspaceReadMu.Unlock()
	for id, replies := range s.workspaceReads {
		close(replies)
		delete(s.workspaceReads, id)
	}
}

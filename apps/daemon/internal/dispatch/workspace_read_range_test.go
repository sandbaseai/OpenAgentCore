package dispatch_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/apps/daemon/internal/agent"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

func TestWorkspaceByteReadFollowsTheConnectionSelection(t *testing.T) {
	sender := &recSender{}
	p := &controlledPreparation{closed: make(chan struct{})}
	p.start = func(ctx context.Context, _ string, _ proto.MessageInput, out chan<- proto.Envelope) (agent.Session, error) {
		return &fakeSession{out: out, ctx: ctx, closeOutOnCancel: true}, nil
	}
	r := preparationRouter(t, sender, time.Minute, func(context.Context, proto.PromptRequestPayload) (preparedFixture, error) { return p, nil })
	data := bytes.Repeat([]byte("x"), 10)
	if err := os.WriteFile(filepath.Join(preparationDirectories.workspace, "range.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeExecutionPrepare, "prepare", preparationRequest()))
	ready := waitPreparationStatus(t, sender, "prepare", "ready", "")
	offset := int64(6)
	request := proto.WorkspaceReadPayload{Handle: ready.Handle, EnvironmentID: preparationEnvironmentID, Path: "range.bin", MaxBytes: 4}

	// A base connection never accepts an offset and never reports identity.
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeWorkspaceRead, "base", request))
	if got := waitWorkspaceRead(t, sender, "base"); got.Outcome != "completed" || !got.Truncated || len(got.Data) != 4 || got.File != nil {
		t.Fatal(got)
	}
	withOffset := request
	withOffset.Offset = &offset
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeWorkspaceRead, "base-offset", withOffset))
	if got := waitWorkspaceRead(t, sender, "base-offset"); got.Outcome != "rejected" || got.ErrorCode != "invalid_request" {
		t.Fatal("base connection accepted an offset", got)
	}

	r.SetWorkspaceReadRange(true)
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeWorkspaceRead, "ranged", withOffset))
	got := waitWorkspaceRead(t, sender, "ranged")
	if got.Outcome != "completed" || got.Truncated || !bytes.Equal(got.Data, data[6:]) || got.File == nil || got.File.SizeBytes != 10 {
		t.Fatal(got)
	}
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeWorkspaceRead, "ranged-first", request))
	first := waitWorkspaceRead(t, sender, "ranged-first")
	if first.Outcome != "completed" || !first.Truncated || first.File == nil || *first.File != *got.File {
		t.Fatal(first)
	}
	missing := request
	missing.Path = "missing.bin"
	_ = r.Handle(t.Context(), mustEnv(t, proto.TypeWorkspaceRead, "ranged-missing", missing))
	if got := waitWorkspaceRead(t, sender, "ranged-missing"); got.Outcome != "rejected" || got.ErrorCode != "not_found" || got.File != nil {
		t.Fatal(got)
	}
}

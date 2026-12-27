package runtimegateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

// A full chunk at the archive bound fits the export frame bound, and the frame
// fits one inbound transport frame.
func TestWorkspaceExportFullChunkFitsFrameBounds(t *testing.T) {
	data := bytes.Repeat([]byte{0xff}, proto.WorkspaceExportChunkBytes)
	env, err := proto.NewEnvelope(proto.TypeWorkspaceExportResult, "00000000-0000-0000-0000-000000000000", proto.WorkspaceExportResultPayload{Outcome: "chunk", Offset: proto.WorkspaceExportMaxBytes, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(env)
	if err != nil || len(env.Payload) > proto.WorkspaceExportMaxFrameBytes || int64(len(encoded)) >= ReadLimit {
		t.Fatal("full chunk exceeds a frame bound", err, len(env.Payload), len(encoded))
	}
}

// Core accepts any chunk size up to its bound, so a Runtime that still sends
// smaller chunks keeps working; offsets follow the bytes actually received.
func TestWorkspaceExportAcceptsSmallerAndFullChunks(t *testing.T) {
	for _, size := range []int{64 << 10, proto.WorkspaceExportChunkBytes} {
		s := newTestSession(newFakeConn(), "device", "test", nil, nil)
		chunks := [][]byte{bytes.Repeat([]byte{1}, size), bytes.Repeat([]byte{2}, size), []byte("tail")}
		want := bytes.Join(chunks, nil)
		done := make(chan error, 1)
		go func() {
			done <- s.ExportWorkspaceOutputs(t.Context(), proto.WorkspaceExportPayload{Handle: "prepared", EnvironmentID: "env"}, func(r io.Reader) error {
				got, err := io.ReadAll(io.LimitReader(r, int64(len(want))))
				if err == nil && !bytes.Equal(got, want) {
					err = errors.New("bytes differ")
				}
				return err
			})
		}()
		var offset int64
		for _, chunk := range chunks {
			request := <-s.sendCh
			var pull proto.WorkspaceExportPayload
			if request.DecodePayload(&pull) != nil || pull.Offset != offset {
				t.Fatal("pull offset", size, pull)
			}
			exportReply(t, s, request.ID, proto.WorkspaceExportResultPayload{Outcome: "chunk", Offset: offset, Data: chunk})
			offset += int64(len(chunk))
		}
		request := <-s.sendCh
		exportReply(t, s, request.ID, proto.WorkspaceExportResultPayload{Outcome: "completed", Offset: offset})
		if err := <-done; err != nil {
			t.Fatal(size, err)
		}
		s.Close("test")
	}
}

func TestWorkspaceExportRejectsOversizedFrame(t *testing.T) {
	s := newTestSession(newFakeConn(), "device", "test", nil, nil)
	defer s.Close("test")
	done := make(chan error, 1)
	go func() {
		done <- s.ExportWorkspaceOutputs(t.Context(), proto.WorkspaceExportPayload{Handle: "prepared", EnvironmentID: "env"}, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
	}()
	request := <-s.sendCh
	padding := bytes.Repeat([]byte("x"), proto.WorkspaceExportMaxFrameBytes)
	env, err := proto.NewEnvelope(proto.TypeWorkspaceExportResult, request.ID, map[string]any{"outcome": "chunk", "offset": 0, "data": []byte("x"), "padding": string(padding)})
	if err != nil {
		t.Fatal(err)
	}
	s.dispatch(env)
	if err := <-done; err == nil {
		t.Fatal("oversized export frame accepted")
	}
}

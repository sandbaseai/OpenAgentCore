package dispatch

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/apps/daemon/internal/localworkspace"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/google/uuid"
)

// pullExport drives one export as the gateway does: one request in flight, the
// next sent only after a chunk arrives and rtt has elapsed.
func pullExport(t *testing.T, r *Router, s exportSender, request proto.WorkspaceExportPayload, rtt time.Duration) (sizes []int, total int64) {
	t.Helper()
	id := uuid.NewString()
	sendExport(t, r, id, request)
	for {
		p := readExport(t, s)
		if p.Offset != total {
			t.Fatal("wrong offset", p.Offset, total)
		}
		if p.Outcome == "completed" {
			return sizes, total
		}
		if p.Outcome != "chunk" || len(p.Data) == 0 || len(p.Data) > proto.WorkspaceExportChunkBytes {
			t.Fatal("invalid chunk", p.Outcome, len(p.Data))
		}
		sizes = append(sizes, len(p.Data))
		total += int64(len(p.Data))
		time.Sleep(rtt)
		select {
		case <-s.replies:
			t.Fatal("export pushed unrequested data")
		default:
		}
		sendExport(t, r, id, proto.WorkspaceExportPayload{Step: "next", Offset: total})
	}
}

func TestWorkspaceExportCoalescesFullChunks(t *testing.T) {
	r, s, request := exporterRouter(t, "normal")
	sizes, _ := pullExport(t, r, s, request, 0)
	if len(sizes) < 4 {
		t.Fatal("expected several chunks", sizes)
	}
	for _, size := range sizes[:len(sizes)-1] {
		if size != proto.WorkspaceExportChunkBytes {
			t.Fatal("short chunk before the tail", sizes)
		}
	}
}

// The production evidence was 30.7 MB in 471 pulls of about 205 ms each. With
// one pull per RTT, the chunk size bounds the rate.
func TestWorkspaceExportThirtyMegabytesAtTwoHundredMillisecondRTT(t *testing.T) {
	if testing.Short() {
		t.Skip("timed transfer")
	}
	const fileBytes = 30 << 20
	r, s, request := exporterRouterWithFile(t, "normal", fileBytes)
	started := time.Now()
	sizes, total := pullExport(t, r, s, request, 200*time.Millisecond)
	elapsed := time.Since(started)
	t.Logf("exported %d bytes in %d chunks in %s", total, len(sizes), elapsed)
	if total < fileBytes || elapsed >= 10*time.Second {
		t.Fatalf("exported %d bytes in %s", total, elapsed)
	}
}

type pieceReader struct {
	pieces [][]byte
	err    error
}

func (r *pieceReader) Read(p []byte) (int, error) {
	if len(r.pieces) == 0 {
		return 0, r.err
	}
	n := copy(p, r.pieces[0])
	if r.pieces[0] = r.pieces[0][n:]; len(r.pieces[0]) == 0 {
		r.pieces = r.pieces[1:]
	}
	return n, nil
}

func TestReadWorkspaceExportChunkOutcomes(t *testing.T) {
	buffer := make([]byte, 8)
	chunk := readWorkspaceExportChunk(&pieceReader{pieces: [][]byte{[]byte("abc"), []byte("defghij")}, err: io.EOF}, buffer, 0)
	if chunk.Outcome != "chunk" || string(chunk.Data) != "abcdefgh" {
		t.Fatal("short writes were not coalesced", chunk)
	}
	tail := &pieceReader{pieces: [][]byte{[]byte("xy")}, err: io.EOF}
	if chunk = readWorkspaceExportChunk(tail, buffer, 8); chunk.Outcome != "chunk" || string(chunk.Data) != "xy" || chunk.Offset != 8 {
		t.Fatal("tail chunk", chunk)
	}
	if chunk = readWorkspaceExportChunk(tail, buffer, 10); chunk.Outcome != "completed" || chunk.Data != nil {
		t.Fatal("clean EOF did not complete", chunk)
	}
	// Bytes read before a source failure are never sent: a failed result has no data.
	for _, err := range []error{errors.New("exporter failed"), io.ErrUnexpectedEOF} {
		if chunk = readWorkspaceExportChunk(&pieceReader{pieces: [][]byte{[]byte("abc")}, err: err}, buffer, 0); chunk.Outcome != "failed" || chunk.ErrorCode != "export_failed" || chunk.Data != nil {
			t.Fatal("source failure", err, chunk)
		}
	}
	// An output over the size bound keeps its own code so Core can report the limit.
	if chunk = readWorkspaceExportChunk(&pieceReader{err: fmt.Errorf("export: %w", localworkspace.ErrExportTooLarge)}, buffer, 0); chunk.Outcome != "failed" || chunk.ErrorCode != proto.WorkspaceExportTooLarge || chunk.Data != nil {
		t.Fatal("oversize output", chunk)
	}
	if chunk = readWorkspaceExportChunk(&pieceReader{pieces: [][]byte{[]byte("abc")}}, buffer, 0); chunk.Outcome != "failed" {
		t.Fatal("a stalled source must fail", chunk)
	}
	if chunk = readWorkspaceExportChunk(&pieceReader{pieces: [][]byte{[]byte("abc")}, err: io.EOF}, buffer, proto.WorkspaceExportMaxBytes-2); chunk.Outcome != "failed" {
		t.Fatal("archive bound exceeded", chunk)
	}
}

// Each export owns one reused chunk buffer; coalescing allocates nothing.
func TestReadWorkspaceExportChunkReusesBuffer(t *testing.T) {
	buffer := make([]byte, proto.WorkspaceExportChunkBytes)
	piece := make([]byte, 512)
	pieces := make([][]byte, proto.WorkspaceExportChunkBytes/len(piece))
	reader := &pieceReader{}
	allocs := testing.AllocsPerRun(10, func() {
		for i := range pieces {
			pieces[i] = piece
		}
		reader.pieces, reader.err = pieces, io.EOF
		if chunk := readWorkspaceExportChunk(reader, buffer, 0); len(chunk.Data) != len(buffer) || &chunk.Data[0] != &buffer[0] {
			t.Fatal("chunk does not use the export buffer")
		}
	})
	if allocs != 0 {
		t.Fatal("coalescing allocated", allocs)
	}
}

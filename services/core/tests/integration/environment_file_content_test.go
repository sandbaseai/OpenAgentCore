package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto/prototest"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/execution"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/gorilla/websocket"
)

// contentWorker starts a Worker whose device connection selected the
// workspace read range extension when ranged is true.
func contentWorker(t *testing.T, ranged bool) (*dispatchHarness, *execution.Worker, sessions.Environment) {
	t.Helper()
	if !ranged {
		return directoryWorker(t)
	}
	h, w, environment, _ := rangedContentWorker(t)
	return h, w, environment
}

// rangedContentWorker is contentWorker on a selecting connection that also
// returns the Worker's stop function.
func rangedContentWorker(t *testing.T) (*dispatchHarness, *execution.Worker, sessions.Environment, func() <-chan struct{}) {
	t.Helper()
	return stoppableDirectoryWorker(t, func(h *dispatchHarness, _ sessions.Environment) *execution.Worker {
		u, _ := url.Parse("ws" + strings.TrimPrefix(h.url, "http") + "/api/v1/agent-daemon/ws")
		u.RawQuery = url.Values{"device_id": {h.device.ID}, "version": {proto.Version}}.Encode()
		conn, response, err := websocket.DefaultDialer.Dial(u.String(), http.Header{"Authorization": {"Bearer " + h.credential}, proto.WorkspaceReadHeader: {proto.WorkspaceReadRangeV1}})
		if err != nil || response.Header.Get(proto.WorkspaceReadHeader) != proto.WorkspaceReadRangeV1 {
			t.Fatal("ranged connection was not selected", err)
		}
		previous := h.conn
		h.conn = conn
		_ = previous.Close()
		t.Cleanup(func() { conn.Close() })
		h.write("", proto.TypeHeartbeat, proto.HeartbeatPayload{SupportedAgentKinds: []proto.SupportedAgentKind{{Kind: "codex", Available: true, Capabilities: prototest.Capabilities(proto.AgentKindCapabilities{LocalEnvironment: proto.CapabilitySupported, Preparation: proto.CapabilitySupported, WorkspaceReadPreparation: proto.CapabilitySupported})}}})
		awaitDaemonRemoteCondition(t, t.Context(), 3*time.Second, "ranged connection", func() bool {
			peer, err := h.registry.LookupDevice(h.device.ID)
			if err != nil || !peer.WorkspaceReadRange() {
				return false
			}
			info, _, _ := peer.AgentKindStatus("codex")
			return info.Capabilities.WorkspaceReadPreparation.IsSupported()
		})
		return startWorker(t, t.Context(), h.s, h.d)
	})
}

type contentResult struct {
	file  execution.EnvironmentFile
	opens int
	body  bytes.Buffer
	err   error
}

func startContentRead(ctx context.Context, w *execution.Worker, environment sessions.Environment, path, ifNoneMatch string) <-chan *contentResult {
	ch := make(chan *contentResult, 1)
	go func() {
		result := &contentResult{}
		result.err = w.ReadEnvironmentFile(ctx, environment, path, ifNoneMatch, func(file execution.EnvironmentFile) (io.Writer, error) {
			result.file = file
			result.opens++
			return &result.body, nil
		})
		ch <- result
	}()
	return ch
}

func awaitContentResult(t *testing.T, ch <-chan *contentResult) *contentResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("content read did not return")
		return nil
	}
}

// preparedContent acknowledges the read-only preparation and returns its request ID.
func preparedContent(t *testing.T, h *dispatchHarness) string {
	t.Helper()
	frame := h.read(proto.TypeExecutionPrepare)
	var request proto.ExecutionPreparePayload
	if frame.DecodePayload(&request) != nil || !proto.ValidWorkspaceReadPreparation(request.Configuration) {
		t.Fatal("content read did not use the closed preparation profile")
	}
	handle := acknowledgePreparation(h, frame.ID)
	h.write(frame.ID, proto.TypePreparationStatus, proto.PreparationStatusPayload{Handle: handle, Revision: 2, State: "ready"})
	return frame.ID
}

func nextWorkspaceRead(t *testing.T, h *dispatchHarness) (string, proto.WorkspaceReadPayload) {
	t.Helper()
	frame := h.read(proto.TypeWorkspaceRead)
	var input proto.WorkspaceReadPayload
	if frame.DecodePayload(&input) != nil || input.Handle == "" {
		t.Fatal("content read lost its preparation binding")
	}
	return frame.ID, input
}

func releaseContent(t *testing.T, h *dispatchHarness, request string) {
	t.Helper()
	release := h.read(proto.TypeExecutionRelease)
	var input proto.ExecutionReleasePayload
	if release.ID != request || release.DecodePayload(&input) != nil || input.Handle == "" {
		t.Fatal("content read did not release its preparation")
	}
	h.write(request, proto.TypePreparationStatus, proto.PreparationStatusPayload{Handle: input.Handle, Revision: 3, State: "released"})
}

func answerWindow(t *testing.T, h *dispatchHarness, id string, input proto.WorkspaceReadPayload, file proto.WorkspaceFileIdentity, data []byte) {
	t.Helper()
	if input.Offset == nil || input.Operation != "" {
		t.Fatal("ranged read lacks its offset", input)
	}
	offset := *input.Offset
	end := min(offset+int64(input.MaxBytes), int64(len(data)))
	window := data[min(offset, end):end]
	h.write(id, proto.TypeWorkspaceReadResult, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: window, Truncated: end < file.SizeBytes, File: &file})
}

func TestEnvironmentFileContentStreamsRangedWindows(t *testing.T) {
	h, w, environment := contentWorker(t, true)
	data := make([]byte, proto.WorkspaceReadMaxBytes+5)
	for i := range data {
		data[i] = byte(i % 251)
	}
	file := proto.WorkspaceFileIdentity{SizeBytes: int64(len(data)), ModifiedUnixNS: 1_766_000_000_123_456_789, ChangedUnixNS: 1_766_000_000_223_456_789, Device: 7, Inode: 9}
	result := startContentRead(t.Context(), w, environment, "outputs/extras/score.wav", "")
	request := preparedContent(t, h)
	for _, want := range []int64{0, proto.WorkspaceReadMaxBytes} {
		id, input := nextWorkspaceRead(t, h)
		if *input.Offset != want || input.MaxBytes != proto.WorkspaceReadMaxBytes || input.Path != "outputs/extras/score.wav" || input.EnvironmentID != environment.ID {
			t.Fatal("unexpected window", *input.Offset, input.MaxBytes, input.Path)
		}
		answerWindow(t, h, id, input, file, data)
	}
	releaseContent(t, h, request)
	got := awaitContentResult(t, result)
	if got.err != nil || got.opens != 1 || !bytes.Equal(got.body.Bytes(), data) || got.file.SizeBytes != file.SizeBytes || got.file.NotModified ||
		got.file.ModifiedAt == nil || got.file.ModifiedAt.UnixNano() != file.ModifiedUnixNS || !strings.HasPrefix(got.file.ETag, `"`) || len(got.file.ETag) > 66 {
		t.Fatal("ranged content", got.err, got.opens, got.body.Len(), got.file)
	}

	// The same identity is a 304 after a one-byte probe.
	result = startContentRead(t.Context(), w, environment, "outputs/extras/score.wav", got.file.ETag)
	request = preparedContent(t, h)
	id, input := nextWorkspaceRead(t, h)
	if *input.Offset != 0 || input.MaxBytes != 1 {
		t.Fatal("validator probe read more than one byte", input.MaxBytes)
	}
	answerWindow(t, h, id, input, file, data)
	releaseContent(t, h, request)
	notModified := awaitContentResult(t, result)
	if notModified.err != nil || !notModified.file.NotModified || notModified.body.Len() != 0 || notModified.file.ETag != got.file.ETag {
		t.Fatal("matching validator", notModified.err, notModified.file)
	}

	// An in-place write that keeps the size and restores the modification
	// time advances only the change time; the old validator no longer matches.
	rewritten := bytes.Repeat([]byte("r"), len(data))
	overwritten := file
	overwritten.ChangedUnixNS++
	result = startContentRead(t.Context(), w, environment, "outputs/extras/score.wav", got.file.ETag)
	request = preparedContent(t, h)
	id, input = nextWorkspaceRead(t, h)
	answerWindow(t, h, id, input, overwritten, rewritten)
	for _, want := range []int64{0, proto.WorkspaceReadMaxBytes} {
		id, input := nextWorkspaceRead(t, h)
		if *input.Offset != want {
			t.Fatal("unexpected window", *input.Offset)
		}
		answerWindow(t, h, id, input, overwritten, rewritten)
	}
	releaseContent(t, h, request)
	changed := awaitContentResult(t, result)
	if changed.err != nil || changed.file.NotModified || !bytes.Equal(changed.body.Bytes(), rewritten) || changed.file.ETag == got.file.ETag ||
		changed.file.ModifiedAt.UnixNano() != file.ModifiedUnixNS {
		t.Fatal("overwrite with restored modification time", changed.err, changed.file, changed.body.Len())
	}
}

// A Runtime without a status change time yields a weak validator that still
// answers If-None-Match.
func TestEnvironmentFileContentWeakValidatorWithoutChangeTime(t *testing.T) {
	h, w, environment := contentWorker(t, true)
	data := []byte("weak")
	file := proto.WorkspaceFileIdentity{SizeBytes: int64(len(data)), ModifiedUnixNS: 3, Device: 1, Inode: 1}
	result := startContentRead(t.Context(), w, environment, "outputs/a.txt", "")
	request := preparedContent(t, h)
	id, input := nextWorkspaceRead(t, h)
	answerWindow(t, h, id, input, file, data)
	releaseContent(t, h, request)
	got := awaitContentResult(t, result)
	if got.err != nil || !bytes.Equal(got.body.Bytes(), data) || !strings.HasPrefix(got.file.ETag, `W/"i-`) {
		t.Fatal("weak validator", got.err, got.file)
	}
	result = startContentRead(t.Context(), w, environment, "outputs/a.txt", got.file.ETag)
	request = preparedContent(t, h)
	id, input = nextWorkspaceRead(t, h)
	answerWindow(t, h, id, input, file, data)
	releaseContent(t, h, request)
	if notModified := awaitContentResult(t, result); notModified.err != nil || !notModified.file.NotModified || notModified.file.ETag != got.file.ETag {
		t.Fatal("weak validator match", notModified.err, notModified.file)
	}
}

func TestEnvironmentFileContentAbortsWhenIdentityChanges(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*proto.WorkspaceFileIdentity)
	}{
		{"replacement", func(file *proto.WorkspaceFileIdentity) { file.Inode = 2 }},
		// An in-place write of the same length that restores the modification time.
		{"restored modification time", func(file *proto.WorkspaceFileIdentity) { file.ChangedUnixNS++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, w, environment := contentWorker(t, true)
			data := bytes.Repeat([]byte("a"), proto.WorkspaceReadMaxBytes+1)
			file := proto.WorkspaceFileIdentity{SizeBytes: int64(len(data)), ModifiedUnixNS: 1, ChangedUnixNS: 1, Device: 1, Inode: 1}
			result := startContentRead(t.Context(), w, environment, "outputs/a.bin", "")
			request := preparedContent(t, h)
			id, input := nextWorkspaceRead(t, h)
			answerWindow(t, h, id, input, file, data)
			id, input = nextWorkspaceRead(t, h)
			changed := file
			test.change(&changed)
			answerWindow(t, h, id, input, changed, data)
			releaseContent(t, h, request)
			got := awaitContentResult(t, result)
			if !errors.Is(got.err, execution.ErrEnvironmentFileChanged) || got.opens != 1 || int64(got.body.Len()) >= file.SizeBytes {
				t.Fatal("change between windows", got.err, got.body.Len())
			}
		})
	}
}

// A Worker that stops while a content read waits on the Runtime ends the read
// at once instead of holding Run until the read's own timeout.
func TestEnvironmentFileContentStopsWithTheWorker(t *testing.T) {
	h, w, environment, stop := rangedContentWorker(t)
	result := startContentRead(t.Context(), w, environment, "outputs/a.bin", "")
	request := preparedContent(t, h)
	nextWorkspaceRead(t, h)
	exited := stop()
	releaseContent(t, h, request)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("Run waited for the in-flight content read")
	}
	if got := awaitContentResult(t, result); !errors.Is(got.err, execution.ErrExecutionUnavailable) || got.opens != 0 {
		t.Fatal("content read outlived its Worker", got.err, got.opens)
	}
}

func TestEnvironmentFileContentRangedLimitsAndRejections(t *testing.T) {
	for _, test := range []struct {
		name   string
		result proto.WorkspaceReadResultPayload
		err    error
	}{
		{"too large", proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: bytes.Repeat([]byte("x"), proto.WorkspaceReadMaxBytes), Truncated: true, File: &proto.WorkspaceFileIdentity{SizeBytes: execution.EnvironmentFileMaxBytes + 1}}, execution.ErrEnvironmentFileTooLarge},
		{"not found", proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: "not_found"}, sessions.ErrNotFound},
		{"changed while read", proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: proto.WorkspaceReadFileChanged}, execution.ErrEnvironmentFileChanged},
		{"permission", proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: "permission_denied"}, execution.ErrExecutionUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, w, environment := contentWorker(t, true)
			result := startContentRead(t.Context(), w, environment, "outputs/a.bin", "")
			request := preparedContent(t, h)
			id, _ := nextWorkspaceRead(t, h)
			h.write(id, proto.TypeWorkspaceReadResult, test.result)
			releaseContent(t, h, request)
			got := awaitContentResult(t, result)
			if !errors.Is(got.err, test.err) || got.opens != 0 {
				t.Fatal(got.err, got.opens)
			}
		})
	}
}

func TestEnvironmentFileContentBaseConnectionReadsSmallFilesOnly(t *testing.T) {
	h, w, environment := contentWorker(t, false)
	result := startContentRead(t.Context(), w, environment, "outputs/extras/cover.png", "")
	request := preparedContent(t, h)
	// The base byte read checks only the final component; the parent chain is
	// confirmed first by a directory read, which never follows a link.
	id, input := nextWorkspaceRead(t, h)
	if input.Operation != "directory" || input.Path != "outputs/extras" {
		t.Fatal("parent chain was not checked", input)
	}
	h.write(id, proto.TypeWorkspaceReadResult, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Directory: &proto.WorkspaceDirectoryResult{Entries: []proto.WorkspaceDirectoryEntry{}}})
	id, input = nextWorkspaceRead(t, h)
	if input.Operation != "" || input.Offset != nil || input.MaxBytes != proto.WorkspaceReadMaxBytes {
		t.Fatal("base connection received an offset", input)
	}
	data := bytes.Repeat([]byte("p"), proto.WorkspaceReadMaxBytes)
	h.write(id, proto.TypeWorkspaceReadResult, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: data})
	releaseContent(t, h, request)
	got := awaitContentResult(t, result)
	if got.err != nil || !bytes.Equal(got.body.Bytes(), data) || got.file.ModifiedAt != nil || !strings.HasPrefix(got.file.ETag, `"c-`) {
		t.Fatal("small file", got.err, got.file)
	}

	// The same content is a 304; a larger file needs the extension.
	for _, test := range []struct {
		ifNoneMatch string
		result      proto.WorkspaceReadResultPayload
		check       func(*contentResult) bool
	}{
		{got.file.ETag, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: data}, func(r *contentResult) bool {
			return r.err == nil && r.file.NotModified && r.body.Len() == 0
		}},
		{"", proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: data, Truncated: true}, func(r *contentResult) bool {
			return errors.Is(r.err, execution.ErrRuntimeCapabilityUnavailable) && r.opens == 0
		}},
		{"", proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: "invalid_request"}, func(r *contentResult) bool {
			return errors.Is(r.err, sessions.ErrNotFound) && r.opens == 0
		}},
	} {
		result := startContentRead(t.Context(), w, environment, "outputs/extras/cover.png", test.ifNoneMatch)
		request := preparedContent(t, h)
		id, _ := nextWorkspaceRead(t, h)
		h.write(id, proto.TypeWorkspaceReadResult, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Directory: &proto.WorkspaceDirectoryResult{Entries: []proto.WorkspaceDirectoryEntry{}}})
		id, _ = nextWorkspaceRead(t, h)
		h.write(id, proto.TypeWorkspaceReadResult, test.result)
		releaseContent(t, h, request)
		if got := awaitContentResult(t, result); !test.check(got) {
			t.Fatal(test.ifNoneMatch, test.result.Outcome, got.err, got.file)
		}
	}

	// A linked or missing parent is not found.
	result = startContentRead(t.Context(), w, environment, "linked/cover.png", "")
	request = preparedContent(t, h)
	id, _ = nextWorkspaceRead(t, h)
	h.write(id, proto.TypeWorkspaceReadResult, proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: proto.WorkspaceReadNotDirectory})
	releaseContent(t, h, request)
	if got := awaitContentResult(t, result); !errors.Is(got.err, sessions.ErrNotFound) {
		t.Fatal("linked parent", got.err)
	}
}

func TestEnvironmentFileContentAdmitsOneReadPerConnection(t *testing.T) {
	h, w, environment := contentWorker(t, true)
	peer, err := h.registry.LookupDevice(h.device.ID)
	if err != nil {
		t.Fatal(err)
	}
	release, ok := peer.BeginWorkspaceContent()
	if !ok {
		t.Fatal("content admission unavailable")
	}
	result := startContentRead(t.Context(), w, environment, "outputs/a.bin", "")
	request := preparedContent(t, h)
	releaseContent(t, h, request)
	if got := awaitContentResult(t, result); !errors.Is(got.err, execution.ErrEnvironmentFileBusy) || got.opens != 0 {
		t.Fatal("second content read queued or ran", got.err)
	}
	// Directory reads keep their own capacity while a content read is in flight.
	listing := startDirectoryRead(t.Context(), w, environment)
	request, read := prepareDirectoryRead(t, h, environment)
	completeDirectoryRead(t, h, request, read, false, false)
	if got := awaitDirectoryResult(t, listing); got.err != nil {
		t.Fatal("directory read blocked by content read", got.err)
	}
	release()
}

// A second content read of an idle Environment is busy while the first holds
// the Session's reservation; it does not fall through to a generic failure.
func TestEnvironmentFileContentOverlappingReadsOfAnIdleEnvironment(t *testing.T) {
	h, w, environment := contentWorker(t, true)
	data := []byte("first")
	file := proto.WorkspaceFileIdentity{SizeBytes: int64(len(data)), ModifiedUnixNS: 1, ChangedUnixNS: 1, Device: 1, Inode: 1}
	first := startContentRead(t.Context(), w, environment, "outputs/a.txt", "")
	request := preparedContent(t, h)
	id, input := nextWorkspaceRead(t, h)
	if got := awaitContentResult(t, startContentRead(t.Context(), w, environment, "outputs/b.txt", "")); !errors.Is(got.err, execution.ErrEnvironmentFileBusy) || got.opens != 0 {
		t.Fatal("overlapping content read", got.err, got.opens)
	}
	answerWindow(t, h, id, input, file, data)
	releaseContent(t, h, request)
	if got := awaitContentResult(t, first); got.err != nil || !bytes.Equal(got.body.Bytes(), data) {
		t.Fatal("first content read", got.err, got.body.Len())
	}
}

// A content read during a running Turn targets that Run and does not use the
// export slot, so Artifact capture at Turn completion proceeds meanwhile.
func TestEnvironmentFileContentDuringActiveRunLeavesCaptureIndependent(t *testing.T) {
	h, w, environment := contentWorker(t, true)
	awaitFixtureCapabilities(t, h, workerEnvironmentCapabilities())
	pending, err := sessionService(t, h.s).ReserveEnvironmentInput(t.Context(), h.tenant, h.session.ID, "execute", []sessions.Input{messageInput("work")})
	if err != nil {
		t.Fatal(err)
	}
	prepare := h.read(proto.TypeExecutionPrepare)
	handle := acknowledgePreparation(h, prepare.ID)
	h.write(prepare.ID, proto.TypePreparationStatus, proto.PreparationStatusPayload{Handle: handle, Revision: 2, State: "ready"})
	frame := h.read(proto.TypeExecutionStart)
	var start proto.ExecutionStartPayload
	if frame.DecodePayload(&start) != nil || start.RunID == "" {
		t.Fatal("execution did not start")
	}
	h.write(prepare.ID, proto.TypePreparationStatus, proto.PreparationStatusPayload{Handle: handle, Revision: 3, State: "started", RunID: start.RunID})
	data := bytes.Repeat([]byte("m"), proto.WorkspaceReadMaxBytes+1)
	file := proto.WorkspaceFileIdentity{SizeBytes: int64(len(data)), ModifiedUnixNS: 5, ChangedUnixNS: 6, Device: 1, Inode: 1}
	result := startContentRead(t.Context(), w, environment, "outputs/extras/music.wav", "")
	read := h.read(proto.TypeWorkspaceRead)
	var input proto.WorkspaceReadPayload
	if read.DecodePayload(&input) != nil || input.RunID != start.RunID || input.Handle != "" {
		t.Fatal("active content read selected another owner")
	}
	answerWindow(t, h, read.ID, input, file, data)
	second := h.read(proto.TypeWorkspaceRead)
	var secondInput proto.WorkspaceReadPayload
	if second.DecodePayload(&secondInput) != nil || secondInput.Offset == nil || *secondInput.Offset != proto.WorkspaceReadMaxBytes {
		t.Fatal("second window", secondInput)
	}
	h.write(start.RunID, proto.TypeDone, proto.DonePayload{Content: "finished"})
	completeEmptyArtifactExport(t, h)
	run := awaitWorkerEnvironmentRun(t, t.Context(), h.s, h.tenant, pending)
	if run.Turn.Status != sessions.TurnCompleted {
		t.Fatal("content read changed the Turn outcome", run.Turn.Status)
	}
	answerWindow(t, h, second.ID, secondInput, file, data)
	if got := awaitContentResult(t, result); got.err != nil || !bytes.Equal(got.body.Bytes(), data) {
		t.Fatal("active content read", got.err, got.body.Len())
	}
	assertPreparationReleased(t, h, prepare.ID, handle)
}

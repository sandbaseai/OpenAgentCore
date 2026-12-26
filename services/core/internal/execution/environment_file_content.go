package execution

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"path"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimegateway"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
)

// EnvironmentFileMaxBytes is the content read bound, the artifact file bound.
const EnvironmentFileMaxBytes = proto.WorkspaceReadMaxOffset

// environmentFileTimeout bounds one content read, including the Runtime wake.
const environmentFileTimeout = 120 * time.Second

var (
	// ErrEnvironmentFileTooLarge reports a file above EnvironmentFileMaxBytes.
	ErrEnvironmentFileTooLarge = errors.New("environment file exceeds the content read bound")
	// ErrEnvironmentFileBusy reports another content read in flight on the
	// same Runtime connection. Content reads never queue.
	ErrEnvironmentFileBusy = errors.New("environment file content read already in flight on this Runtime connection")
	// ErrRuntimeCapabilityUnavailable reports a file above one base byte read
	// on a Runtime connection without the workspace read range extension.
	ErrRuntimeCapabilityUnavailable = errors.New("runtime connection cannot read this file")
	// ErrEnvironmentFileChanged reports a file whose identity changed between
	// ranged reads, after the response metadata was committed.
	ErrEnvironmentFileChanged = errors.New("environment file changed during the content read")
)

// EnvironmentFile is the metadata of one content read. ModifiedAt is set only
// when the Runtime reported the file identity.
type EnvironmentFile struct {
	SizeBytes   int64
	ETag        string
	ModifiedAt  *time.Time
	NotModified bool
}

// contentRead delivers one file through a fenced sink. Once the caller stops
// waiting, the sink refuses further writes, so a Worker goroutine never
// touches the caller's writer after ReadEnvironmentFile returns.
type contentRead struct {
	ifNoneMatch string
	mu          sync.Mutex
	closed      bool
	open        func(EnvironmentFile) (io.Writer, error)
	writer      io.Writer
}

func (c *contentRead) begin(file EnvironmentFile) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.writer != nil {
		return ErrExecutionUnavailable
	}
	writer, err := c.open(file)
	if err != nil {
		return err
	}
	if writer == nil {
		writer = io.Discard
	}
	c.writer = writer
	return nil
}

func (c *contentRead) write(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.writer == nil {
		return ErrExecutionUnavailable
	}
	_, err := c.writer.Write(data)
	return err
}

func (c *contentRead) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

// ReadEnvironmentFile reads one regular workspace file through the Worker
// without admitting model input. open receives the metadata exactly once
// before any byte; a NotModified file receives no bytes. After open, a
// returned error means the delivered bytes are incomplete.
func (w *Worker) ReadEnvironmentFile(ctx context.Context, environment sessions.Environment, file, ifNoneMatch string, open func(EnvironmentFile) (io.Writer, error)) error {
	ctx, cancel := context.WithTimeout(ctx, environmentFileTimeout)
	defer cancel()
	content := &contentRead{ifNoneMatch: ifNoneMatch, open: open}
	defer content.close()
	current, err := w.dispatcher.SessionsReader.GetEnvironment(ctx, environment.TenantID, environment.ID)
	if err != nil {
		return err
	}
	if current.AttachedSessionID != environment.AttachedSessionID {
		return sessions.ErrNotFound
	}
	if err := w.waitRuntimeAwake(ctx, current); err != nil {
		return err
	}
	request := directoryReadRequest{ctx: ctx, environment: current, path: file, result: make(chan directoryReadResult, 1), content: content}
	select {
	case w.directoryReads <- request:
	case <-ctx.Done():
		return ErrExecutionUnavailable
	case <-w.stopped:
		return ErrExecutionUnavailable
	}
	select {
	case result := <-request.result:
		return result.err
	case <-ctx.Done():
		return ErrExecutionUnavailable
	case <-w.stopped:
		return ErrExecutionUnavailable
	}
}

func (c *contentRead) read(ctx context.Context, peer *runtimegateway.Session, target proto.WorkspaceReadPayload) error {
	release, ok := peer.BeginWorkspaceContent()
	if !ok {
		return ErrEnvironmentFileBusy
	}
	defer release()
	if peer.WorkspaceReadRange() {
		return c.readRanged(ctx, peer, target)
	}
	return c.readBase(ctx, peer, target)
}

// readRanged streams the file in protocol-sized windows. The first window
// fixes the identity; any later difference aborts the delivered response.
func (c *contentRead) readRanged(ctx context.Context, peer *runtimegateway.Session, target proto.WorkspaceReadPayload) error {
	window := func(offset int64, limit int) (proto.WorkspaceReadResultPayload, error) {
		request := target
		request.Offset, request.MaxBytes = &offset, limit
		result, err := peer.ReadWorkspaceFile(ctx, request)
		if err != nil {
			return result, ErrExecutionUnavailable
		}
		if result.Outcome != "completed" {
			return result, contentReadError(result)
		}
		if result.File.SizeBytes > EnvironmentFileMaxBytes {
			return result, ErrEnvironmentFileTooLarge
		}
		return result, nil
	}
	if c.ifNoneMatch != "" {
		probe, err := window(0, 1)
		if err != nil {
			return err
		}
		if identityETag(*probe.File) == c.ifNoneMatch {
			return c.begin(rangedFile(*probe.File, true))
		}
	}
	var identity proto.WorkspaceFileIdentity
	for offset := int64(0); ; {
		result, err := window(offset, proto.WorkspaceReadMaxBytes)
		if err != nil {
			// After the first window, a missing, replaced or oversized file is a change.
			if offset > 0 && !errors.Is(err, ErrExecutionUnavailable) {
				log.Ctx(ctx).Warn("environment_file_changed", "environment_id", target.EnvironmentID)
				return ErrEnvironmentFileChanged
			}
			return err
		}
		if offset == 0 {
			identity = *result.File
			if err := c.begin(rangedFile(identity, false)); err != nil {
				return err
			}
		} else if *result.File != identity {
			log.Ctx(ctx).Warn("environment_file_changed", "environment_id", target.EnvironmentID)
			return ErrEnvironmentFileChanged
		}
		if err := c.write(result.Data); err != nil {
			return err
		}
		offset += int64(len(result.Data))
		if offset >= identity.SizeBytes {
			return nil
		}
	}
}

// readBase reads a file that fits in one base byte read. The base read
// checks only the final component, so the parent chain is first confirmed as
// real directories by a directory read, which never follows a link. A parent
// replaced by an in-workspace link between the two reads is still followed;
// only the range extension checks the chain within the read itself.
func (c *contentRead) readBase(ctx context.Context, peer *runtimegateway.Session, target proto.WorkspaceReadPayload) error {
	if parent := path.Dir(target.Path); parent != "." {
		listing := target
		listing.Path, listing.MaxEntries = parent, 1
		result, err := peer.ListWorkspaceDirectory(ctx, listing)
		switch {
		case err != nil:
			return ErrExecutionUnavailable
		case result.Outcome == "rejected" && (result.ErrorCode == proto.WorkspaceReadNotDirectory || result.ErrorCode == "not_found"):
			return sessions.ErrNotFound
		case result.Outcome != "completed":
			return ErrExecutionUnavailable
		}
	}
	read := target
	read.MaxBytes = proto.WorkspaceReadMaxBytes
	result, err := peer.ReadWorkspaceFile(ctx, read)
	if err != nil {
		return ErrExecutionUnavailable
	}
	if result.Outcome != "completed" {
		return contentReadError(result)
	}
	if result.Truncated {
		return ErrRuntimeCapabilityUnavailable
	}
	digest := sha256.Sum256(result.Data)
	file := EnvironmentFile{SizeBytes: int64(len(result.Data)), ETag: `"c-` + base64.RawURLEncoding.EncodeToString(digest[:]) + `"`}
	if file.ETag == c.ifNoneMatch {
		file.NotModified = true
		return c.begin(file)
	}
	if err := c.begin(file); err != nil {
		return err
	}
	return c.write(result.Data)
}

// contentReadError maps a Runtime refusal. The base reader refuses a
// non-regular final component as an invalid request; Core validated the
// request itself, so both refusals mean the path names no readable file.
func contentReadError(result proto.WorkspaceReadResultPayload) error {
	if result.Outcome == "rejected" {
		switch result.ErrorCode {
		case "not_found", "invalid_request":
			return sessions.ErrNotFound
		case proto.WorkspaceReadFileChanged:
			return ErrEnvironmentFileChanged
		}
	}
	return ErrExecutionUnavailable
}

func rangedFile(identity proto.WorkspaceFileIdentity, notModified bool) EnvironmentFile {
	modified := time.Unix(0, identity.ModifiedUnixNS).UTC()
	return EnvironmentFile{SizeBytes: identity.SizeBytes, ETag: identityETag(identity), ModifiedAt: &modified, NotModified: notModified}
}

// identityETag derives an opaque validator from the file identity. Without a
// status change time a write that keeps the size and restores the
// modification time keeps the identity, so the validator is weak.
func identityETag(identity proto.WorkspaceFileIdentity) string {
	var raw [40]byte
	binary.BigEndian.PutUint64(raw[0:], uint64(identity.SizeBytes))
	binary.BigEndian.PutUint64(raw[8:], uint64(identity.ModifiedUnixNS))
	binary.BigEndian.PutUint64(raw[16:], uint64(identity.ChangedUnixNS))
	binary.BigEndian.PutUint64(raw[24:], identity.Device)
	binary.BigEndian.PutUint64(raw[32:], identity.Inode)
	digest := sha256.Sum256(raw[:])
	tag := `"i-` + base64.RawURLEncoding.EncodeToString(digest[:]) + `"`
	if identity.ChangedUnixNS == 0 {
		return "W/" + tag
	}
	return tag
}

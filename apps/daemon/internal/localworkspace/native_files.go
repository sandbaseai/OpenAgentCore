package localworkspace

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/google/uuid"
)

// Logical API paths stay slash-separated on every host. os.Root anchors API
// file operations to the selected workspace; it does not constrain native tools.
func nativeAPIPath(path string) (string, error) {
	if path == "" {
		return ".", nil
	}
	if path == "." || len(path) > 4096 || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00\r\n") {
		return "", fs.ErrInvalid
	}
	return filepath.Localize(path)
}

func (b *Binding) listNativeDirectory(ctx context.Context, path string, limit int) (*proto.WorkspaceDirectoryResult, error) {
	if b == nil || ctx.Err() != nil {
		return nil, ErrWorkspaceReadUnavailable
	}
	local, err := nativeAPIPath(path)
	if err != nil {
		return nil, ErrWorkspaceReadInvalid
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return nil, ErrWorkspaceReadUnavailable
	}
	defer root.Close()
	if local != "." {
		partial := ""
		for _, part := range strings.Split(path, "/") {
			partial = filepath.Join(partial, part)
			info, err := root.Lstat(partial)
			if errors.Is(err, fs.ErrPermission) {
				return nil, fs.ErrPermission
			}
			if err != nil || !info.IsDir() {
				return nil, ErrWorkspaceNotDirectory
			}
		}
	}
	dir, err := openNativePath(root, local)
	if errors.Is(err, fs.ErrPermission) {
		return nil, fs.ErrPermission
	}
	if err != nil {
		return nil, ErrWorkspaceNotDirectory
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit + 1)
	if err != nil && err != io.EOF {
		return nil, ErrWorkspaceNotDirectory
	}
	if ctx.Err() != nil {
		return nil, ErrWorkspaceReadUnavailable
	}
	truncated := len(entries) > limit
	if truncated {
		entries = entries[:limit]
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	result := &proto.WorkspaceDirectoryResult{Entries: []proto.WorkspaceDirectoryEntry{}, Truncated: truncated}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, ErrWorkspaceReadUncertain
		}
		item := proto.WorkspaceDirectoryEntry{Name: entry.Name(), Kind: "other"}
		switch {
		case info.Mode().IsRegular():
			item.Kind = "file"
			size := info.Size()
			item.SizeBytes = &size
		case info.IsDir():
			item.Kind = "directory"
		case info.Mode()&os.ModeSymlink != 0:
			item.Kind = "symlink"
		}
		result.Entries = append(result.Entries, item)
	}
	if !proto.ValidWorkspaceDirectory(result, limit) {
		return nil, ErrWorkspaceReadInvalid
	}
	return result, nil
}

func (b *Binding) writeNativeFile(ctx context.Context, path string, data []byte) (WorkspaceWriteResult, error) {
	result := WorkspaceWriteResult{}
	local, err := nativeAPIPath(path)
	if err != nil {
		return result, ErrWorkspaceWriteInvalid
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return result, ErrWorkspaceWriteUnavailable
	}
	defer root.Close()
	if err = root.MkdirAll(filepath.Dir(local), 0700); err != nil {
		return result, unpublishedWriteError(err)
	}
	temporary := ".oac-write-" + uuid.NewString()
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return result, unpublishedWriteError(err)
	}
	defer root.Remove(temporary)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return result, unpublishedWriteError(errors.Join(err, closeErr))
	}
	// Link publishes complete bytes without replacing an existing destination.
	if err = root.Link(temporary, local); err != nil {
		if info, e := root.Lstat(local); e == nil {
			if info.IsDir() {
				return result, ErrWorkspaceWriteDirectory
			}
			return result, ErrWorkspaceWriteUnsafe
		} else if errors.Is(e, fs.ErrNotExist) {
			return result, unpublishedWriteError(err)
		}
		return result, ErrWorkspaceWriteRejected
	}
	return WorkspaceWriteResult{SizeBytes: int64(len(data))}, nil
}

// unpublishedWriteError applies only before this operation publishes a file.
// Parent directories or a temporary file may already have been created.
func unpublishedWriteError(err error) error {
	if storageExhausted(err) {
		return ErrWorkspaceWriteUnavailable
	}
	return ErrWorkspaceWriteRejected
}

const artifactEntries = 4096

// ErrExportTooLarge reports an output file or an export over its size bound.
var ErrExportTooLarge = errors.New("workspace export exceeds file bound")

type nativeExport struct {
	ctx     context.Context
	root    *os.Root
	archive *tar.Writer
	entries int
	bytes   int64
}

func (b *Binding) exportNativeOutputs(ctx context.Context, output io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	archive := tar.NewWriter(output)
	info, err := root.Lstat("outputs")
	if errors.Is(err, fs.ErrNotExist) {
		return archive.Close()
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("workspace outputs is not a directory")
	}
	exporter := nativeExport{ctx: ctx, root: root, archive: archive}
	if err = exporter.walk("outputs", 0); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return archive.Close()
}
func (x *nativeExport) walk(path string, depth int) error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	if depth > 64 || len(path) > 4096 {
		return errors.New("workspace export exceeds traversal bound")
	}
	dir, err := openNativePath(x.root, path)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(artifactEntries + 1)
	_ = dir.Close()
	if err != nil && err != io.EOF {
		return err
	}
	x.entries += len(entries)
	if x.entries > artifactEntries {
		return errors.New("workspace export exceeds entry bound")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := path + "/" + entry.Name()
		if _, err := nativeAPIPath(name); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			continue
		case info.IsDir():
			if err = x.walk(name, depth+1); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err = x.append(name); err != nil {
				return err
			}
		default:
			return errors.New("workspace output is not a regular file")
		}
	}
	return nil
}
func (x *nativeExport) append(path string) error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	file, err := openNativePath(x.root, path)
	if err != nil {
		return err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return err
	}
	size := before.Size()
	if !before.Mode().IsRegular() || size < 0 {
		return errors.New("workspace export entry changed type")
	}
	if size > proto.WorkspaceExportFileBytes || size > proto.WorkspaceExportFilesBytes-x.bytes {
		return ErrExportTooLarge
	}
	x.bytes += size
	if err = x.archive.WriteHeader(&tar.Header{Name: path, Typeflag: tar.TypeReg, Mode: 0600, Size: size, Format: tar.FormatPAX}); err != nil {
		return err
	}
	if _, err = io.CopyN(x.archive, nativeContextReader{ctx: x.ctx, reader: file}, size); err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil {
		return err
	}
	if after.Size() != size || !after.ModTime().Equal(before.ModTime()) {
		return errors.New("workspace output changed during export")
	}
	return nil
}

type nativeContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r nativeContextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(data)
}

// ReadWorkspaceFile returns the existing protocol's bounded prefix; the wire
// has no offset field. Non-regular entries cannot become unbounded streams.
func (b *Binding) ReadWorkspaceFile(ctx context.Context, path string, limit int) (WorkspaceReadResult, error) {
	result := WorkspaceReadResult{}
	if b == nil || ctx.Err() != nil {
		return result, ErrWorkspaceReadUnavailable
	}
	if path == "" || limit < 1 || limit > proto.WorkspaceReadMaxBytes {
		return result, ErrWorkspaceReadInvalid
	}
	local, err := nativeAPIPath(path)
	if err != nil {
		return result, ErrWorkspaceReadInvalid
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return result, ErrWorkspaceReadUnavailable
	}
	defer root.Close()
	info, err := root.Lstat(local)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, ErrWorkspaceReadInvalid
	}
	file, err := openNativePath(root, local)
	if err != nil {
		return result, err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return result, ErrWorkspaceReadUncertain
	}
	if !info.Mode().IsRegular() {
		return result, ErrWorkspaceReadInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(nativeContextReader{ctx: ctx, reader: file}, int64(limit)+1))
	if err != nil {
		return result, ErrWorkspaceReadUncertain
	}
	result.Truncated = len(raw) > limit
	if result.Truncated {
		raw = raw[:limit]
	}
	result.Data = raw
	return result, nil
}

// ReadWorkspaceFileRange reads one window of a regular file for the workspace
// read range extension. No path component may be a symbolic link; a link,
// directory or other non-regular entry at any level reads as missing. The
// identity comes from the opened descriptor, and a change between the stats
// before and after the read rejects it instead of returning mixed bytes.
func (b *Binding) ReadWorkspaceFileRange(ctx context.Context, path string, offset int64, limit int) (WorkspaceReadResult, error) {
	result := WorkspaceReadResult{}
	if b == nil || ctx.Err() != nil {
		return result, ErrWorkspaceReadUnavailable
	}
	if path == "" || offset < 0 || offset > proto.WorkspaceReadMaxOffset || limit < 1 || limit > proto.WorkspaceReadMaxBytes {
		return result, ErrWorkspaceReadInvalid
	}
	local, err := nativeAPIPath(path)
	if err != nil {
		return result, ErrWorkspaceReadInvalid
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return result, ErrWorkspaceReadUnavailable
	}
	defer root.Close()
	if _, err = nativeRegularChain(root, path); err != nil {
		return result, err
	}
	file, err := openNativePath(root, local)
	if errors.Is(err, fs.ErrPermission) {
		return result, fs.ErrPermission
	}
	if err != nil {
		// The entry became a link, FIFO or other entry after the check.
		return result, fs.ErrNotExist
	}
	defer file.Close()
	before, err := nativeFileIdentity(file)
	if err != nil {
		return result, err
	}
	expected := min(max(before.SizeBytes-offset, 0), int64(limit))
	data := make([]byte, expected)
	if expected > 0 {
		if _, err = io.ReadFull(nativeContextReader{ctx: ctx, reader: io.NewSectionReader(file, offset, expected)}, data); err != nil {
			if ctx.Err() != nil {
				return result, ErrWorkspaceReadUncertain
			}
			return result, ErrWorkspaceFileChanged
		}
	}
	after, err := nativeFileIdentity(file)
	if err != nil {
		return result, err
	}
	if after != before {
		return result, ErrWorkspaceFileChanged
	}
	// os.Root follows in-workspace links in parent components. Checking the
	// chain again after the read proves that the opened file is still the one
	// the link-free path names, so a parent swapped for a link reads as missing.
	final, err := nativeRegularChain(root, path)
	if err != nil {
		return result, err
	}
	if opened, err := file.Stat(); err != nil || !os.SameFile(final, opened) {
		return result, fs.ErrNotExist
	}
	return WorkspaceReadResult{Data: data, Truncated: offset+expected < before.SizeBytes, File: &before}, nil
}

// nativeRegularChain requires every parent component to be a directory and
// the final component to be a regular file, all without following a link.
func nativeRegularChain(root *os.Root, path string) (os.FileInfo, error) {
	parts := strings.Split(path, "/")
	partial := ""
	var info os.FileInfo
	for i, part := range parts {
		partial = filepath.Join(partial, part)
		var err error
		info, err = root.Lstat(partial)
		switch {
		case errors.Is(err, fs.ErrPermission):
			return nil, fs.ErrPermission
		case err != nil:
			return nil, fs.ErrNotExist
		case i < len(parts)-1 && !info.IsDir(), i == len(parts)-1 && !info.Mode().IsRegular():
			return nil, fs.ErrNotExist
		}
	}
	return info, nil
}

func nativeFileIdentity(file *os.File) (proto.WorkspaceFileIdentity, error) {
	info, err := file.Stat()
	if err != nil {
		return proto.WorkspaceFileIdentity{}, ErrWorkspaceReadUncertain
	}
	if !info.Mode().IsRegular() {
		return proto.WorkspaceFileIdentity{}, fs.ErrNotExist
	}
	device, inode, changed, err := nativeFileID(file, info)
	if err != nil {
		return proto.WorkspaceFileIdentity{}, ErrWorkspaceReadUncertain
	}
	return proto.WorkspaceFileIdentity{SizeBytes: info.Size(), ModifiedUnixNS: info.ModTime().UnixNano(), ChangedUnixNS: changed, Device: device, Inode: inode}, nil
}

package localworkspace

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

func TestNativeRangedReadWindowsAndIdentity(t *testing.T) {
	b := nativeFileBinding(t)
	data := bytes.Repeat([]byte("0123456789"), 10)
	if _, err := b.WriteWorkspaceFile(t.Context(), "outputs/extras/a.bin", data); err != nil {
		t.Fatal(err)
	}
	first, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/extras/a.bin", 0, 40)
	if err != nil || !first.Truncated || !bytes.Equal(first.Data, data[:40]) || first.File == nil || first.File.SizeBytes != 100 || first.File.ModifiedUnixNS == 0 {
		t.Fatal(first, err)
	}
	if runtime.GOOS != "windows" && first.File.Inode == 0 {
		t.Fatal("inode missing", first.File)
	}
	last, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/extras/a.bin", 80, 40)
	if err != nil || last.Truncated || !bytes.Equal(last.Data, data[80:]) || *last.File != *first.File {
		t.Fatal(last, err)
	}
	past, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/extras/a.bin", 200, 40)
	if err != nil || past.Truncated || len(past.Data) != 0 || *past.File != *first.File {
		t.Fatal(past, err)
	}
	for _, offset := range []int64{-1, proto.WorkspaceReadMaxOffset + 1} {
		if _, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/extras/a.bin", offset, 1); !errors.Is(err, ErrWorkspaceReadInvalid) {
			t.Fatal(offset, err)
		}
	}
	for _, limit := range []int{0, proto.WorkspaceReadMaxBytes + 1} {
		if _, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/extras/a.bin", 0, limit); !errors.Is(err, ErrWorkspaceReadInvalid) {
			t.Fatal(limit, err)
		}
	}
	for _, path := range []string{"", "../a.bin", "outputs/../outputs/extras/a.bin"} {
		if _, err := b.ReadWorkspaceFileRange(t.Context(), path, 0, 1); !errors.Is(err, ErrWorkspaceReadInvalid) {
			t.Fatal(path, err)
		}
	}
	for _, path := range []string{"missing", "outputs/extras", "outputs/extras/a.bin/child"} {
		if _, err := b.ReadWorkspaceFileRange(t.Context(), path, 0, 1); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(path, err)
		}
	}
}

func TestNativeRangedReadDetectsReplacementAndTruncation(t *testing.T) {
	b := nativeFileBinding(t)
	path := filepath.Join(b.workspace, "outputs", "a.bin")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 64), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/a.bin", 0, 32)
	if err != nil {
		t.Fatal(err)
	}
	// Replacement between windows: same size, new inode.
	replacement := path + ".next"
	if err := os.WriteFile(replacement, bytes.Repeat([]byte("b"), 64), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	second, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/a.bin", 32, 32)
	if err != nil || *second.File == *first.File {
		t.Fatal("replacement kept the identity", second.File, first.File, err)
	}
	// Truncation between windows changes the size and modification time.
	before := *second.File
	if err := os.Truncate(path, 10); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, time.Now(), time.Now().Add(time.Second))
	third, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/a.bin", 32, 32)
	if err != nil || third.File.SizeBytes != 10 || len(third.Data) != 0 || *third.File == before {
		t.Fatal("truncation", third, err)
	}
}

// An in-place write that keeps the size and restores the modification time
// still changes the identity through the status change time.
func TestNativeRangedReadDetectsRestoredModificationTime(t *testing.T) {
	b := nativeFileBinding(t)
	path := filepath.Join(b.workspace, "outputs", "a.bin")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 64), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/a.bin", 0, 32)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if first.File.ChangedUnixNS != 0 {
			t.Fatal("Windows reported a change time a process can set", first.File)
		}
		return
	}
	if first.File.ChangedUnixNS == 0 {
		t.Fatal("change time missing", first.File)
	}
	modified := time.Unix(0, first.File.ModifiedUnixNS)
	// The change time has the file system's timestamp granularity, so a write
	// within the same tick as the original can keep it; a later one cannot.
	for attempt := 0; ; attempt++ {
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('b' + attempt%2)}, 64), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		second, err := b.ReadWorkspaceFileRange(t.Context(), "outputs/a.bin", 32, 32)
		if err != nil {
			t.Fatal(err)
		}
		kept := *second.File
		kept.ChangedUnixNS = first.File.ChangedUnixNS
		if kept != *first.File {
			t.Fatal("overwrite did not keep size, modification time and inode", second.File, first.File)
		}
		if second.File.ChangedUnixNS != first.File.ChangedUnixNS {
			return
		}
		if attempt == 50 {
			t.Fatal("overwrite kept the change time", second.File)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNativeRangedReadNeverFollowsLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need elevated rights on Windows")
	}
	b := nativeFileBinding(t)
	if _, err := b.WriteWorkspaceFile(t.Context(), "real/file.txt", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"final.txt": filepath.Join(b.workspace, "real", "file.txt"),
		"dir":       filepath.Join(b.workspace, "real"),
		"escape":    outside,
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(b.workspace, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"final.txt", "dir/file.txt", "escape"} {
		if got, err := b.ReadWorkspaceFileRange(t.Context(), path, 0, 16); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(path, got, err)
		}
	}
	if got, err := b.ReadWorkspaceFileRange(t.Context(), "real/file.txt", 0, 16); err != nil || string(got.Data) != "secret" {
		t.Fatal(got, err)
	}
}

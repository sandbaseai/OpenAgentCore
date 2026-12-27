package localworkspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeDirectoryAPI(t *testing.T) {
	b := nativeFileBinding(t)
	if err := os.Mkdir(filepath.Join(b.workspace, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.workspace, "nested", "data.bin"), []byte{0, 1, 255, 17}, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := b.ListWorkspaceDirectory(t.Context(), "nested", 10)
	if err != nil || got.Truncated || len(got.Entries) != 1 || got.Entries[0].Name != "data.bin" || got.Entries[0].SizeBytes == nil || *got.Entries[0].SizeBytes != 4 {
		t.Fatal(got, err)
	}
	for _, path := range []string{"missing", "nested/data.bin"} {
		if _, err := b.ListWorkspaceDirectory(t.Context(), path, 10); !errors.Is(err, ErrWorkspaceNotDirectory) {
			t.Fatal(path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(b.workspace, "second"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = b.ListWorkspaceDirectory(t.Context(), "", 1)
	if err != nil || !got.Truncated || len(got.Entries) != 1 {
		t.Fatal(got, err)
	}
}

func TestNativeFileReadPrefixAndEntryKinds(t *testing.T) {
	b := nativeFileBinding(t)
	if _, err := b.WriteWorkspaceFile(t.Context(), "nested/file", []byte{0, 255, 17}); err != nil {
		t.Fatal(err)
	}
	got, err := b.ReadWorkspaceFile(t.Context(), "nested/file", 2)
	if err != nil || !got.Truncated || len(got.Data) != 2 || got.Data[1] != 255 {
		t.Fatal(got, err)
	}
	got, err = b.ReadWorkspaceFile(t.Context(), "nested/file", 3)
	if err != nil || got.Truncated || len(got.Data) != 3 {
		t.Fatal(got, err)
	}
	if _, err = b.ReadWorkspaceFile(t.Context(), "nested", 3); !errors.Is(err, ErrWorkspaceReadInvalid) {
		t.Fatal(err)
	}
	if _, err = b.ReadWorkspaceFile(t.Context(), "missing", 3); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// Directory entries report links by their own type and never follow them, and
// a path through a link is not a directory.
func TestNativeDirectoryReportsLinksWithoutFollowing(t *testing.T) {
	b := nativeFileBinding(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(b.workspace, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.workspace, "file"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"outside-dir": outside, "inside-dir": filepath.Join(b.workspace, "src"), "outside-file": filepath.Join(outside, "secret")} {
		if err := os.Symlink(target, filepath.Join(b.workspace, name)); err != nil {
			t.Skip("symbolic links unavailable", err)
		}
	}
	got, err := b.ListWorkspaceDirectory(t.Context(), "", 10)
	if err != nil || got.Truncated {
		t.Fatal(got, err)
	}
	kinds := map[string]string{}
	for _, entry := range got.Entries {
		kinds[entry.Name] = entry.Kind
		if entry.Kind != "file" && entry.SizeBytes != nil {
			t.Fatal("size on a non-file entry", entry)
		}
	}
	want := map[string]string{"src": "directory", "file": "file", "outside-dir": "symlink", "inside-dir": "symlink", "outside-file": "symlink"}
	for name, kind := range want {
		if kinds[name] != kind {
			t.Fatal("entry kind", name, kinds)
		}
	}
	for _, path := range []string{"outside-dir", "inside-dir", "inside-dir/nested"} {
		if _, err := b.ListWorkspaceDirectory(t.Context(), path, 10); !errors.Is(err, ErrWorkspaceNotDirectory) {
			t.Fatal("a link was followed", path, err)
		}
	}
}

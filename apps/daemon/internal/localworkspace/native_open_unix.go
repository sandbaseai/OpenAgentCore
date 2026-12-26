//go:build unix

package localworkspace

import (
	"errors"
	"os"
	"syscall"
)

// A file or directory can become a FIFO after its metadata was checked.
// Opening must return before the caller validates the opened descriptor.
func openNativePath(root *os.Root, path string) (*os.File, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// nativeFileID reports the device, inode and status change time of an
// opened file.
func nativeFileID(_ *os.File, info os.FileInfo) (uint64, uint64, int64, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, errors.New("file identity unavailable")
	}
	return uint64(stat.Dev), uint64(stat.Ino), nativeChangeTime(stat), nil
}

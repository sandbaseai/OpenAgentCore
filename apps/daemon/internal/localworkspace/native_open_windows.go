package localworkspace

import (
	"os"
	"syscall"
)

func openNativePath(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}

// nativeFileID reports the volume serial number and file index of an opened
// file. Windows lets a process with write access set a file's change time, so
// no change time is reported.
func nativeFileID(file *os.File, _ os.FileInfo) (uint64, uint64, int64, error) {
	var data syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &data); err != nil {
		return 0, 0, 0, err
	}
	return uint64(data.VolumeSerialNumber), uint64(data.FileIndexHigh)<<32 | uint64(data.FileIndexLow), 0, nil
}

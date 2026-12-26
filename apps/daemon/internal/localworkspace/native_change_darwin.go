package localworkspace

import "syscall"

// nativeChangeTime reports the status change time, which every write and
// timestamp update advances and no process can set back.
func nativeChangeTime(stat *syscall.Stat_t) int64 {
	return stat.Ctimespec.Nano()
}

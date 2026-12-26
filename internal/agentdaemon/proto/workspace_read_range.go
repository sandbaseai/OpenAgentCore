package proto

import "errors"

// The workspace read range extension keeps Version unchanged. Only a
// connection whose authenticated upgrade selected it carries byte offsets and
// file identity; every other connection keeps the base byte read.
const (
	WorkspaceReadHeader  = "X-Oac-Workspace-Read"
	WorkspaceReadRangeV1 = "range-v1"
	// WorkspaceReadMaxOffset bounds an offset to the largest file a ranged
	// read serves, the artifact file bound.
	WorkspaceReadMaxOffset int64 = 200 << 20
	// WorkspaceReadFileChanged rejects a ranged byte read whose file identity
	// changed while the Runtime read it.
	WorkspaceReadFileChanged = "file_changed"
)

// WorkspaceFileIdentity is the opened regular file's metadata. Equal values
// across ranged reads mean no replacement, truncation or write was observed.
// ChangedUnixNS is the status change time, which every write and timestamp
// update advances and no process can set back. A Runtime whose platform keeps
// no such time omits it, and then a write that keeps the size and restores
// the modification time leaves the identity unchanged.
type WorkspaceFileIdentity struct {
	SizeBytes      int64  `json:"size_bytes"`
	ModifiedUnixNS int64  `json:"modified_unix_ns"`
	ChangedUnixNS  int64  `json:"changed_unix_ns,omitempty"`
	Device         uint64 `json:"device"`
	Inode          uint64 `json:"inode"`
}

// NegotiateWorkspaceRead validates one optional upgrade offer or selection.
// Absence explicitly selects the base byte read.
func NegotiateWorkspaceRead(values []string) (bool, error) {
	if len(values) == 0 {
		return false, nil
	}
	if len(values) == 1 && values[0] == WorkspaceReadRangeV1 {
		return true, nil
	}
	return false, errors.New("unsupported workspace read selection")
}

// ValidWorkspaceFileRead checks a completed ranged byte read against its
// request: the data is exactly the requested window of the reported file.
func ValidWorkspaceFileRead(result WorkspaceReadResultPayload, offset int64, limit int) bool {
	file := result.File
	if file == nil || file.SizeBytes < 0 || file.ChangedUnixNS < 0 || offset < 0 || limit < 1 {
		return false
	}
	expected := min(max(file.SizeBytes-offset, 0), int64(limit))
	return int64(len(result.Data)) == expected && result.Truncated == (offset+expected < file.SizeBytes)
}

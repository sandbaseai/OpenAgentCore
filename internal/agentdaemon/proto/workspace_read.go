package proto

const (
	TypeWorkspaceRead            = "workspace_read"
	TypeWorkspaceReadResult      = "workspace_read_result"
	WorkspaceReadMaxBytes        = 1 << 20
	WorkspaceReadMaxRequestBytes = 8 << 10
	WorkspaceReadMaxIDBytes      = 128
	// WorkspaceReadNotDirectory rejects a directory read whose own path is
	// missing, a regular file or a symbolic link. The link is never followed.
	WorkspaceReadNotDirectory = "not_directory"
)

// WorkspaceReadPayload targets one existing resource on the current daemon connection.
type WorkspaceReadPayload struct {
	Handle        string `json:"handle,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	EnvironmentID string `json:"environment_id"`
	Path          string `json:"path"`
	MaxBytes      int    `json:"max_bytes"`
	Operation     string `json:"operation,omitempty"`
	MaxEntries    int    `json:"max_entries,omitempty"`
	// Offset is the first byte of a byte read. Only a connection that selected
	// the workspace read range extension carries it.
	Offset *int64 `json:"offset,omitempty"`
}

// WorkspaceReadResultPayload never infers file settlement from local process exit.
type WorkspaceReadResultPayload struct {
	Outcome           string                    `json:"outcome"`
	Data              []byte                    `json:"data,omitempty"`
	Truncated         bool                      `json:"truncated,omitempty"`
	CloseAcknowledged bool                      `json:"close_acknowledged,omitempty"`
	ErrorCode         string                    `json:"error_code,omitempty"`
	Directory         *WorkspaceDirectoryResult `json:"directory,omitempty"`
	// File is present exactly on a completed byte read of a connection that
	// selected the workspace read range extension.
	File *WorkspaceFileIdentity `json:"file,omitempty"`
}

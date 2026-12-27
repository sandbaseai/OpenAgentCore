package v1

// EnvironmentEntry is one direct child of a workspace directory, returned by the
// OpenAgentCore entries extension. A regular file carries size_bytes; a
// directory does not.
type EnvironmentEntry struct {
	EnvironmentID string `json:"environment_id" binding:"required"`
	Object        string `json:"object" binding:"required" enums:"agent.environment.entry"`
	Path          string `json:"path" binding:"required"`
	Type          string `json:"type" binding:"required" enums:"file,directory"`
	SizeBytes     *int64 `json:"size_bytes,omitempty"`
}

// EnvironmentEntryList is one page of EnvironmentEntry, paged like EnvironmentFileList.
type EnvironmentEntryList struct {
	Object  string             `json:"object" binding:"required" enums:"page"`
	Data    []EnvironmentEntry `json:"data" binding:"required"`
	Next    *string            `json:"next" binding:"required" extensions:"x-nullable"`
	HasMore bool               `json:"has_more" binding:"required"`
}

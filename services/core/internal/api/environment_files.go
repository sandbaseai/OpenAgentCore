package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	v1 "github.com/MiniMax-AI/OpenAgentCore/contracts/agents-api/v1"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/execution"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/go-chi/chi/v5"
)

// EnvironmentWorkspaces reads and writes a connected Environment's live
// workspace through its Runtime.
type EnvironmentWorkspaces interface {
	ReadEnvironmentDirectory(context.Context, sessions.Environment, string) (proto.WorkspaceDirectoryResult, error)
	WriteEnvironmentFile(context.Context, sessions.Environment, string, []byte) (int64, error)
	ReadEnvironmentFile(context.Context, sessions.Environment, string, string, func(execution.EnvironmentFile) (io.Writer, error)) error
}

func (h *Handler) listEnvironmentFiles(w http.ResponseWriter, r *http.Request) {
	environment, options, entries, ok := h.readEnvironmentDirectoryListing(w, r, "agent.environment.file")
	if !ok {
		return
	}
	files := make([]v1.EnvironmentFile, 0, len(entries))
	for _, entry := range entries {
		if entry.Kind == "file" {
			files = append(files, v1.EnvironmentFile{
				EnvironmentID: environment.ID, Object: "agent.environment.file",
				Path: path.Join(options.directory, entry.Name), SizeBytes: *entry.SizeBytes,
			})
		}
	}
	sortEnvironmentPaths(files, options, func(file v1.EnvironmentFile) string { return file.Path })
	data, next, err := environmentFilePage(files, options)
	if err != nil {
		if !writeFieldError(w, err) {
			writeSessionsError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, v1.EnvironmentFileList{Object: "page", Data: data, Next: next, HasMore: next != nil})
}

// readEnvironmentDirectoryListing validates a listing request for resource and
// reads the complete requested directory. It writes the response on failure.
func (h *Handler) readEnvironmentDirectoryListing(w http.ResponseWriter, r *http.Request, resource string) (sessions.Environment, environmentFileOptions, []proto.WorkspaceDirectoryEntry, bool) {
	environment, err := h.EnvironmentsReader.GetEnvironment(r.Context(), tenantID(r), chi.URLParam(r, "environment_id"))
	if err != nil {
		writeSessionsError(w, r, err)
		return environment, environmentFileOptions{}, nil, false
	}
	options, ok := readEnvironmentFileQuery(w, r, environment, resource)
	if !ok || !environmentFilesAccessible(w, environment) {
		return environment, options, nil, false
	}
	if !execution.LocalWorkspaceConfiguration(environment.Configuration) {
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
		return environment, options, nil, false
	}
	// Allow the Worker's 45-second observation budget plus response delivery.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(50 * time.Second)); err != nil {
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
		return environment, options, nil, false
	}
	result, err := h.Execution.Workspaces.ReadEnvironmentDirectory(r.Context(), environment, options.relativeDirectory)
	if err != nil {
		writeSessionsError(w, r, err)
		return environment, options, nil, false
	}
	if result.Truncated || !proto.ValidWorkspaceDirectory(&result, proto.WorkspaceDirectoryMaxEntries) {
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
		return environment, options, nil, false
	}
	return environment, options, result.Entries, true
}

// sortEnvironmentPaths orders a listing by path in byte order. All entries
// share one parent, so comparing their final components is sufficient.
func sortEnvironmentPaths[T any](items []T, options environmentFileOptions, path func(T) string) {
	slices.SortFunc(items, func(a, b T) int {
		comparison := strings.Compare(path(a), path(b))
		if !options.ascending {
			return -comparison
		}
		return comparison
	})
}

var errHostedEnvironmentProvisioning = &fieldError{message: "the hosted environment is still provisioning; wait until it is connected before accessing files"}

// environmentFilesAccessible rejects Files operations on an Environment no
// Session is attached to, and on an openai_hosted Environment whose first
// connection has not been observed (HE-18). Callers run it after the
// tenant-scoped lookup, so foreign Environments stay missing.
func environmentFilesAccessible(w http.ResponseWriter, environment sessions.Environment) bool {
	if environment.AttachedSessionID == "" {
		writeError(w, http.StatusConflict, "conflict_error", "Attach a session to this environment before using its files.")
		return false
	}
	var configuration struct {
		Type string `json:"type"`
	}
	if environment.Status == "pending" && json.Unmarshal(environment.Configuration, &configuration) == nil && configuration.Type == "openai_hosted" {
		environmentFileDiagnostic(w, nil, rejectionHostedEnvironmentProvisioning)
		writeFieldError(w, errHostedEnvironmentProvisioning)
		return false
	}
	return true
}

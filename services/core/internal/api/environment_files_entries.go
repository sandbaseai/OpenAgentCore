package api

import (
	"net/http"
	"path"

	v1 "github.com/MiniMax-AI/OpenAgentCore/contracts/agents-api/v1"
)

// @Summary List Environment directory entries
// @Description OpenAgentCore extension. Project key only. Lists the regular files and directories directly in one directory of a connected Environment's live workspace, without recursion. Symbolic links and other entries are left out and never followed. Path, paging and errors follow the official Environment files list; a token from one route is invalid on the other.
// @Tags Environments
// @Produce json
// @Security ProjectKey
// @Param environment_id path string true "Environment ID"
// @Param path query string false "Absolute canonical directory inside /workspace; default /workspace"
// @Param limit query int false "Page size, 1 to 100; default 20"
// @Param order query string false "Path byte order; default desc" Enums(asc, desc)
// @Param page query string false "The next token of the previous page, with the same path, order and limit"
// @Success 200 {object} v1.EnvironmentEntryList
// @Failure 400,401,404,409,500,503 {object} v1.ErrorResponse
// @Router /v1/agents/environments/{environment_id}/files/entries [get]
func (h *Handler) listEnvironmentEntries(w http.ResponseWriter, r *http.Request) {
	environment, options, entries, ok := h.readEnvironmentDirectoryListing(w, r, "agent.environment.entry")
	if !ok {
		return
	}
	items := make([]v1.EnvironmentEntry, 0, len(entries))
	for _, entry := range entries {
		// Symbolic links and other kinds are never listed, so callers cannot follow them.
		if entry.Kind == "file" || entry.Kind == "directory" {
			items = append(items, v1.EnvironmentEntry{
				EnvironmentID: environment.ID, Object: "agent.environment.entry",
				Path: path.Join(options.directory, entry.Name), Type: entry.Kind, SizeBytes: entry.SizeBytes,
			})
		}
	}
	sortEnvironmentPaths(items, options, func(entry v1.EnvironmentEntry) string { return entry.Path })
	data, next, err := environmentFilePage(items, options)
	if err != nil {
		if !writeFieldError(w, err) {
			writeSessionsError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, v1.EnvironmentEntryList{Object: "page", Data: data, Next: next, HasMore: next != nil})
}

package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/runtimebootstrap"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/execution"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
	"github.com/go-chi/chi/v5"
)

var errEnvironmentFileContentPath = &fieldError{param: "path", message: "Missing required parameter: 'path'."}

// @Summary Read an Environment file
// @Description OpenAgentCore extension. Project key only. Returns the complete bytes of one regular file in a connected Environment's live workspace. A symbolic link at any level, a directory and a missing file are not found. The ETag is an opaque strong or weak validator; If-None-Match with the current value returns 304. A file above 1 MiB on a Runtime connection without the workspace read range extension returns runtime_capability_unavailable. Another content read in flight on the same Runtime connection returns execution_unavailable with Retry-After. A body shorter than Content-Length means the file changed during the read and must be discarded.
// @Tags Environments
// @Produce octet-stream
// @Security ProjectKey
// @Param environment_id path string true "Environment ID"
// @Param path query string true "Absolute canonical path inside /workspace"
// @Param If-None-Match header string false "An ETag returned earlier, sent unchanged"
// @Success 200 {file} file "File bytes"
// @Success 304 "The file still has the ETag in If-None-Match"
// @Header 200,304 {string} ETag "Opaque validator of the file version; weak (W/) when the Runtime reports no status change time"
// @Header 200,304 {string} Last-Modified "File modification time, present only when the Runtime reports file identity"
// @Header 200 {string} Content-Disposition "attachment with the final path component"
// @Failure 400,401,404,405,409,413,500 {object} v1.ErrorResponse
// @Failure 503 {object} v1.ErrorResponse "execution_unavailable, with Retry-After when another content read is in flight, or runtime_capability_unavailable"
// @Header 503 {string} Retry-After "Seconds before retrying a content read rejected as busy"
// @Router /v1/agents/environments/{environment_id}/files/content [get]
func (h *Handler) environmentFileContent(w http.ResponseWriter, r *http.Request) {
	environment, err := h.EnvironmentsReader.GetEnvironment(r.Context(), tenantID(r), chi.URLParam(r, "environment_id"))
	if err != nil {
		writeSessionsError(w, r, err)
		return
	}
	// Unknown keys are ignored, as on the list route; malformed encoding is rejected.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeSessionsError(w, r, sessions.ErrInvalidInput)
		return
	}
	if len(q["path"]) > 1 {
		writeListDuplicateError(w, r, "path", []string{"path"})
		return
	}
	requested, exists := q["path"]
	if !exists {
		writeFieldError(w, errEnvironmentFileContentPath)
		return
	}
	if err := environmentFileCreatePathError(requested[0]); err != nil {
		writeFieldError(w, err)
		return
	}
	if !environmentFilesAccessible(w, environment) {
		return
	}
	if !execution.LocalWorkspaceConfiguration(environment.Configuration) {
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(120 * time.Second)); err != nil {
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
		return
	}
	ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match"))
	filename := path.Base(requested[0])
	started, size, written := false, int64(0), int64(0)
	err = h.Execution.Workspaces.ReadEnvironmentFile(r.Context(), environment, strings.TrimPrefix(requested[0], runtimebootstrap.PublicWorkspace+"/"), ifNoneMatch, func(file execution.EnvironmentFile) (io.Writer, error) {
		header := w.Header()
		header.Set("ETag", file.ETag)
		header.Set("Cache-Control", "no-store")
		if file.ModifiedAt != nil {
			header.Set("Last-Modified", file.ModifiedAt.Format(http.TimeFormat))
		}
		started = true
		if file.NotModified {
			w.WriteHeader(http.StatusNotModified)
			return nil, nil
		}
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))
		header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		header.Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		size = file.SizeBytes
		return countingWriter{w: w, n: &written}, nil
	})
	if started {
		// A short or failed body is the documented change signal; never
		// append an error to bytes already committed.
		if err != nil && written != size {
			panic(http.ErrAbortHandler)
		}
		return
	}
	switch {
	case err == nil:
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
	case errors.Is(err, execution.ErrEnvironmentFileTooLarge):
		writeContentTooLarge(w)
	case errors.Is(err, execution.ErrRuntimeCapabilityUnavailable):
		writeError(w, http.StatusServiceUnavailable, "runtime_capability_unavailable", "This Runtime connection reads files up to 1 MiB; reconnect it with a Runtime that supports ranged workspace reads.")
	case errors.Is(err, execution.ErrEnvironmentFileBusy):
		w.Header().Set("Retry-After", "1")
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
	case errors.Is(err, execution.ErrEnvironmentFileChanged):
		writeSessionsError(w, r, execution.ErrExecutionUnavailable)
	default:
		writeSessionsError(w, r, err)
	}
}

type countingWriter struct {
	w io.Writer
	n *int64
}

func (c countingWriter) Write(data []byte) (int, error) {
	n, err := c.w.Write(data)
	*c.n += int64(n)
	return n, err
}

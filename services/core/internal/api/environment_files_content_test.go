package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/execution"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sessions"
)

type environmentContentFixture struct {
	reads       int
	path        string
	ifNoneMatch string
	file        execution.EnvironmentFile
	data        []byte
	// fail is returned before metadata; failAfter after writing data.
	fail, failAfter error
}

func (c *environmentContentFixture) read(_ context.Context, _ sessions.Environment, path, ifNoneMatch string, open func(execution.EnvironmentFile) (io.Writer, error)) error {
	c.reads++
	c.path, c.ifNoneMatch = path, ifNoneMatch
	if c.fail != nil {
		return c.fail
	}
	file := c.file
	file.NotModified = ifNoneMatch != "" && ifNoneMatch == file.ETag
	writer, err := open(file)
	if err != nil || file.NotModified {
		return err
	}
	if _, err := writer.Write(c.data); err != nil {
		return err
	}
	return c.failAfter
}

func environmentContentHandler(t *testing.T) (http.Handler, *environmentFilesFixture, *environmentContentFixture) {
	t.Helper()
	content := &environmentContentFixture{data: []byte("hello"), file: execution.EnvironmentFile{SizeBytes: 5, ETag: `"i-abc"`}}
	h, f := environmentFilesHandler(t, func(_ *Dependencies, fakes *testFakes) {
		fakes.workspaces.readEnvironmentFile = content.read
		fakes.metrics.recordUnavailable = func() {}
	})
	return h, f, content
}

func requestEnvironmentContent(h http.Handler, id, query, key string, header http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/v1/agents/environments/"+id+"/files/content"+query, nil)
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("OpenAI-Beta", "agents=v1")
	for name, values := range header {
		r.Header[name] = values
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(environmentFilesRecorder{w}, r)
	return w
}

func TestEnvironmentFileContentStreamsBytesWithValidators(t *testing.T) {
	h, f, content := environmentContentHandler(t)
	modified := time.Date(2026, 12, 26, 1, 2, 3, 400, time.UTC)
	content.file.ModifiedAt = &modified
	w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/outputs/extras/%E9%85%8D%E4%B9%90.wav&unknown=1", "files-key", nil)
	if w.Code != 200 || w.Body.String() != "hello" || content.path != "outputs/extras/配乐.wav" {
		t.Fatal(w.Code, w.Body, content.path)
	}
	header := w.Header()
	for name, want := range map[string]string{
		"Content-Type": "application/octet-stream", "Content-Length": "5", "ETag": `"i-abc"`, "Last-Modified": "Sat, 26 Dec 2026 01:02:03 GMT",
		"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Content-Disposition": "attachment; filename*=utf-8''%E9%85%8D%E4%B9%90.wav",
	} {
		if got := header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	// The base path has a content-derived ETag and no file identity.
	content.file = execution.EnvironmentFile{SizeBytes: 5, ETag: `"c-xyz"`}
	w = requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a.txt", "files-key", nil)
	if w.Code != 200 || w.Header().Get("Last-Modified") != "" || w.Header().Get("ETag") != `"c-xyz"` || w.Header().Get("Content-Disposition") != `attachment; filename=a.txt` {
		t.Fatal(w.Code, w.Header())
	}
}

func TestEnvironmentFileContentNotModified(t *testing.T) {
	h, f, content := environmentContentHandler(t)
	modified := time.Unix(1, 0).UTC()
	content.file.ModifiedAt = &modified
	w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a.txt", "files-key", http.Header{"If-None-Match": {` "i-abc" `}})
	if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != `"i-abc"` || w.Header().Get("Last-Modified") == "" || w.Header().Get("Cache-Control") != "no-store" || content.ifNoneMatch != `"i-abc"` {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
	w = requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a.txt", "files-key", http.Header{"If-None-Match": {`"i-old"`}})
	if w.Code != 200 || w.Body.String() != "hello" {
		t.Fatal(w.Code)
	}
}

func TestEnvironmentFileContentRejectsInvalidPathsBeforeRead(t *testing.T) {
	for _, query := range []string{
		"", "?path=", "?path=relative", "?path=/workspace", "?path=/workspace/", "?path=/workspace-sibling/a", "?path=/workspace/a/../b", "?path=/workspace/./a", "?path=/workspace//a",
		"?path=/workspace/%00", "?path=/workspace/%5C", "?path=/workspace/%0A", "?path=/workspace/%0D", "?path=/workspace/%FF", "?path=/workspace/a&path=/workspace/b", "?path=/workspace/" + strings.Repeat("a", 4086), "?bad=%GG",
	} {
		h, f, content := environmentContentHandler(t)
		w := requestEnvironmentContent(h, f.environment.ID, query, "files-key", nil)
		if w.Code != 400 || content.reads != 0 {
			t.Fatal(query, w.Code, w.Body)
		}
	}
	h, f, content := environmentContentHandler(t)
	if w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/"+strings.Repeat("a", 4085), "files-key", nil); w.Code != 200 || content.reads != 1 {
		t.Fatal("4096-byte path refused", w.Code)
	}
}

func TestEnvironmentFileContentScopeAndEnvironmentState(t *testing.T) {
	h, f, content := environmentContentHandler(t)
	w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/foreign-secret&path=x", "other-key", nil)
	if w.Code != 404 || content.reads != 0 || strings.Contains(w.Body.String(), "foreign-secret") {
		t.Fatal("foreign Environment inspected", w.Code, w.Body)
	}
	if w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a", "invalid", nil); w.Code != 401 || content.reads != 0 {
		t.Fatal("unauthenticated read", w.Code)
	}
	attached := f.environment.AttachedSessionID
	f.environment.AttachedSessionID = ""
	w = requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a", "files-key", nil)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "Attach a session") || content.reads != 0 {
		t.Fatal("standalone Environment read", w.Code, w.Body)
	}
	f.environment.AttachedSessionID = attached
	f.environment.Status = "pending"
	f.environment.Configuration = json.RawMessage(`{"type":"openai_hosted"}`)
	w = requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a", "files-key", nil)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "still provisioning") || content.reads != 0 {
		t.Fatal("pending hosted Environment read", w.Code, w.Body)
	}
	f.environment.Status = "connected"
	f.environment.Configuration = json.RawMessage(`{"type":"none"}`)
	w = requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a", "files-key", nil)
	if w.Code != 503 || content.reads != 0 {
		t.Fatal("none Environment read", w.Code, w.Body)
	}
	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodDelete} {
		r := httptest.NewRequest(method, "/v1/agents/environments/"+f.environment.ID+"/files/content?path=/workspace/a", nil)
		r.Header.Set("Authorization", "Bearer files-key")
		r.Header.Set("OpenAI-Beta", "agents=v1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 405 || content.reads != 0 {
			t.Fatal(method, rec.Code)
		}
	}
}

func TestEnvironmentFileContentErrors(t *testing.T) {
	for _, test := range []struct {
		err        error
		status     int
		code       string
		retryAfter string
	}{
		{sessions.ErrNotFound, 404, `"not_found_error"`, ""},
		{execution.ErrEnvironmentFileTooLarge, 413, `"request_too_large"`, ""},
		{execution.ErrRuntimeCapabilityUnavailable, 503, `"runtime_capability_unavailable"`, ""},
		{execution.ErrEnvironmentFileBusy, 503, `"execution_unavailable"`, "1"},
		{execution.ErrExecutionUnavailable, 503, `"execution_unavailable"`, ""},
		{execution.ErrEnvironmentFileChanged, 503, `"execution_unavailable"`, ""},
		{errors.New("private-native-secret"), 500, "", ""},
	} {
		h, f, content := environmentContentHandler(t)
		content.fail = test.err
		w := requestEnvironmentContent(h, f.environment.ID, "?path=/workspace/a", "files-key", nil)
		if w.Code != test.status || !strings.Contains(w.Body.String(), test.code) || w.Header().Get("Retry-After") != test.retryAfter || strings.Contains(w.Body.String(), "private-native-secret") {
			t.Fatal(test.err, w.Code, w.Header(), w.Body)
		}
	}
}

func getEnvironmentContent(t *testing.T, failAfter error, size int64) (*http.Response, []byte, error) {
	t.Helper()
	h, f, content := environmentContentHandler(t)
	content.file.SizeBytes, content.failAfter = size, failAfter
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/agents/environments/"+f.environment.ID+"/files/content?path=/workspace/a", nil)
	request.Header.Set("Authorization", "Bearer files-key")
	request.Header.Set("OpenAI-Beta", "agents=v1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return response, body, err
}

func TestEnvironmentFileContentAbortsAChangedBody(t *testing.T) {
	// The connection closes before the declared length: either no response
	// arrives or the body is short. Neither is a complete file.
	response, body, err := getEnvironmentContent(t, execution.ErrEnvironmentFileChanged, 10)
	if err == nil || response != nil && (response.ContentLength != 10 || len(body) >= 10) {
		t.Fatal("changed body was not aborted", err, len(body))
	}
	// A failure after the complete body, such as an unconfirmed release, keeps the response.
	response, body, err = getEnvironmentContent(t, execution.ErrExecutionUnavailable, 5)
	if err != nil || response.StatusCode != 200 || !bytes.Equal(body, []byte("hello")) {
		t.Fatal(err, len(body))
	}
}

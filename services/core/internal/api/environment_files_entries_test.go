package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	v1 "github.com/MiniMax-AI/OpenAgentCore/contracts/agents-api/v1"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

func requestEnvironmentEntries(h http.Handler, method, id, query, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/v1/agents/environments/"+id+"/files/entries"+query, nil)
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("OpenAI-Beta", "agents=v1")
	w := httptest.NewRecorder()
	h.ServeHTTP(environmentFilesRecorder{w}, r)
	return w
}

func decodeEnvironmentEntries(t *testing.T, w *httptest.ResponseRecorder) v1.EnvironmentEntryList {
	t.Helper()
	var page v1.EnvironmentEntryList
	var fields map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || json.Unmarshal(w.Body.Bytes(), &fields) != nil || page.Data == nil {
		t.Fatal("invalid entry page", w.Code, w.Body)
	}
	if len(fields) != 4 || fields["object"] != "page" || page.HasMore != (page.Next != nil) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected wire page", w.Header(), fields)
	}
	return page
}

func TestEnvironmentEntriesListFilesAndDirectoriesOnly(t *testing.T) {
	for _, order := range []string{"", "asc"} {
		h, f := environmentFilesHandler(t)
		f.result.Entries = []proto.WorkspaceDirectoryEntry{
			environmentFileEntry("b.txt", 7), {Name: "src", Kind: "directory"}, environmentFileEntry("empty", 0),
			{Name: "link-to-dir", Kind: "symlink"}, {Name: "fifo", Kind: "other"}, {Name: "a", Kind: "directory"},
		}
		q := url.Values{"path": {"/workspace/project"}, "limit": {"3"}}
		if order != "" {
			q.Set("order", order)
		}
		var got []v1.EnvironmentEntry
		for index := 0; index < 2; index++ {
			page := decodeEnvironmentEntries(t, requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?"+q.Encode(), "files-key"))
			got = append(got, page.Data...)
			if index == 0 {
				if len(page.Data) != 3 || page.Next == nil {
					t.Fatal("first page", page)
				}
				q.Set("page", *page.Next)
			} else if len(page.Data) != 1 || page.Next != nil {
				t.Fatal("last page", page)
			}
		}
		size := func(n int64) *int64 { return &n }
		want := []v1.EnvironmentEntry{
			{Path: "/workspace/project/src", Type: "directory"},
			{Path: "/workspace/project/empty", Type: "file", SizeBytes: size(0)},
			{Path: "/workspace/project/b.txt", Type: "file", SizeBytes: size(7)},
			{Path: "/workspace/project/a", Type: "directory"},
		}
		if order == "asc" {
			want = []v1.EnvironmentEntry{want[3], want[2], want[1], want[0]}
		}
		for i := range want {
			want[i].EnvironmentID, want[i].Object = f.environment.ID, "agent.environment.entry"
		}
		if !reflect.DeepEqual(got, want) || f.directory != "project" {
			t.Fatalf("entries %+v, directory %q", got, f.directory)
		}
	}
}

func TestEnvironmentEntriesDirectoryJSONOmitsSize(t *testing.T) {
	h, f := environmentFilesHandler(t)
	f.result.Entries = []proto.WorkspaceDirectoryEntry{{Name: "src", Kind: "directory"}, environmentFileEntry("empty", 0)}
	w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?order=asc", "files-key")
	var page struct {
		Data []map[string]any `json:"data"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Data) != 2 {
		t.Fatal(w.Code, w.Body)
	}
	if _, ok := page.Data[0]["size_bytes"]; !ok || page.Data[0]["type"] != "file" {
		t.Fatal("an empty file must report size_bytes 0", page.Data[0])
	}
	if _, ok := page.Data[1]["size_bytes"]; ok || page.Data[1]["type"] != "directory" || len(page.Data[1]) != 4 {
		t.Fatal("a directory has no size_bytes", page.Data[1])
	}
}

func TestEnvironmentEntriesTokensBindRouteAndListing(t *testing.T) {
	h, f := environmentFilesHandler(t)
	f.result.Entries = []proto.WorkspaceDirectoryEntry{environmentFileEntry("a", 1), environmentFileEntry("b", 2), environmentFileEntry("c", 3)}
	files := decodeEnvironmentFiles(t, requestEnvironmentFiles(h, f.environment.ID, "?limit=1", "files-key"))
	entries := decodeEnvironmentEntries(t, requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?limit=1", "files-key"))
	if files.Next == nil || entries.Next == nil {
		t.Fatal("missing continuation")
	}
	reads := f.reads
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?limit=1&page="+url.QueryEscape(*files.Next), "files-key"); w.Code != 400 || f.reads != reads {
		t.Fatal("a files token paged entries", w.Code, w.Body)
	}
	if w := requestEnvironmentFiles(h, f.environment.ID, "?limit=1&page="+url.QueryEscape(*entries.Next), "files-key"); w.Code != 400 || f.reads != reads {
		t.Fatal("an entries token paged files", w.Code, w.Body)
	}
	for name, query := range map[string]string{"limit": "?limit=2&page=", "path": "?limit=1&path=/workspace/x&page=", "order": "?limit=1&order=asc&page="} {
		if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, query+url.QueryEscape(*entries.Next), "files-key"); w.Code != 400 {
			t.Fatal("a token survived a changed", name, w.Code)
		}
	}
	// A type change under the same name invalidates the token.
	f.result.Entries[2] = proto.WorkspaceDirectoryEntry{Name: "c", Kind: "directory"}
	w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?limit=1&page="+url.QueryEscape(*entries.Next), "files-key")
	assertListQueryError(t, w, "invalid_request_error", nil, "Invalid file page token for this request")
}

func TestEnvironmentEntriesRejectEscapesBeforeRead(t *testing.T) {
	for _, query := range []string{
		"path=relative", "path=/", "path=/etc", "path=/workspace-sibling", "path=/workspace/..", "path=/workspace/../etc", "path=/workspace/a/../../etc", "path=/workspace/./a", "path=/workspace/a/", "path=/workspace//a",
		"path=/workspace/%00", "path=/workspace/%5C..", "path=/workspace/%0D", "path=/workspace/%FF", "path=x&path=y", "path=" + strings.Repeat("a", 4097), "limit=0", "limit=101", "page=x", "bad=%GG",
	} {
		h, f := environmentFilesHandler(t)
		if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "?"+query, "files-key"); w.Code != 400 || f.reads != 0 {
			t.Fatal("invalid query reached runtime", query, w.Code, w.Body)
		}
	}
}

func TestEnvironmentEntriesBoundsAndAccess(t *testing.T) {
	unavailable := 0
	h, f := environmentFilesHandler(t, countEnvironmentFilesUnavailable(&unavailable))
	f.result = proto.WorkspaceDirectoryResult{Entries: []proto.WorkspaceDirectoryEntry{environmentFileEntry("a", 1)}, Truncated: true}
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "files-key"); w.Code != 503 || strings.Contains(w.Body.String(), `"data"`) {
		t.Fatal("a truncated directory returned a partial page", w.Code, w.Body)
	}
	f.result = proto.WorkspaceDirectoryResult{Entries: []proto.WorkspaceDirectoryEntry{{Name: "../escape", Kind: "file"}}}
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "files-key"); w.Code != 503 {
		t.Fatal("an invalid Runtime entry was listed", w.Code, w.Body)
	}
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "other-key"); w.Code != 404 {
		t.Fatal("foreign Environment", w.Code)
	}
	if w := requestEnvironmentEntries(h, http.MethodHead, f.environment.ID, "", "files-key"); w.Code != 405 {
		t.Fatal("HEAD", w.Code)
	}
	reads := f.reads
	attached := f.environment.AttachedSessionID
	f.environment.AttachedSessionID = ""
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "files-key"); w.Code != 409 || !strings.Contains(w.Body.String(), "Attach a session") || f.reads != reads {
		t.Fatal("standalone Environment", w.Code, w.Body)
	}
	f.environment.AttachedSessionID = attached
	f.environment.Status, f.environment.Configuration = "pending", json.RawMessage(`{"type":"openai_hosted"}`)
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "files-key"); w.Code != 400 || f.reads != reads {
		t.Fatal("pending hosted Environment", w.Code, w.Body)
	}
	f.environment.Status, f.environment.Configuration = "connected", json.RawMessage(`{"type":"none"}`)
	if w := requestEnvironmentEntries(h, http.MethodGet, f.environment.ID, "", "files-key"); w.Code != 503 || f.reads != reads {
		t.Fatal("none Environment", w.Code, w.Body)
	}
	if unavailable != 3 {
		t.Fatal("unavailability not counted", unavailable)
	}
}

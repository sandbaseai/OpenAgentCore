package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNegotiateWorkspaceRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		ranged bool
		ok     bool
	}{
		{"absent selects the base read", nil, false, true},
		{"exact offer selects the extension", []string{WorkspaceReadRangeV1}, true, true},
		{"unknown value", []string{"range-v2"}, false, false},
		{"empty value", []string{""}, false, false},
		{"repeated value", []string{WorkspaceReadRangeV1, WorkspaceReadRangeV1}, false, false},
	} {
		ranged, err := NegotiateWorkspaceRead(tc.values)
		if ranged != tc.ranged || (err == nil) != tc.ok {
			t.Errorf("%s: ranged=%v err=%v", tc.name, ranged, err)
		}
	}
}

func TestWorkspaceReadOffsetRequiresTheExtension(t *testing.T) {
	offset := func(v int64) *int64 { return &v }
	read := WorkspaceReadPayload{RunID: "run", EnvironmentID: "env", Path: "a", MaxBytes: WorkspaceReadMaxBytes}
	if !ValidWorkspaceReadRequest(read, false) || !ValidWorkspaceReadRequest(read, true) {
		t.Fatal("byte read without an offset rejected")
	}
	for _, value := range []int64{0, 1, WorkspaceReadMaxOffset} {
		read.Offset = offset(value)
		if ValidWorkspaceReadRequest(read, false) {
			t.Fatalf("offset %d accepted without the extension", value)
		}
		if !ValidWorkspaceReadRequest(read, true) {
			t.Fatalf("offset %d rejected with the extension", value)
		}
	}
	for _, value := range []int64{-1, WorkspaceReadMaxOffset + 1} {
		read.Offset = offset(value)
		if ValidWorkspaceReadRequest(read, true) {
			t.Fatalf("offset %d accepted", value)
		}
	}
	directory := WorkspaceReadPayload{RunID: "run", EnvironmentID: "env", Operation: "directory", MaxEntries: 1, Offset: offset(0)}
	if ValidWorkspaceReadRequest(directory, true) {
		t.Fatal("directory read accepted an offset")
	}
}

func TestWorkspaceReadRangeWireFields(t *testing.T) {
	base, _ := json.Marshal(WorkspaceReadPayload{RunID: "run", EnvironmentID: "env", Path: "a", MaxBytes: 1})
	if strings.Contains(string(base), "offset") {
		t.Fatalf("base read carries an offset: %s", base)
	}
	zero := int64(0)
	ranged, _ := json.Marshal(WorkspaceReadPayload{RunID: "run", EnvironmentID: "env", Path: "a", MaxBytes: 1, Offset: &zero})
	if !strings.Contains(string(ranged), `"offset":0`) {
		t.Fatalf("explicit zero offset dropped: %s", ranged)
	}
	result, _ := json.Marshal(WorkspaceReadResultPayload{Outcome: "completed", File: &WorkspaceFileIdentity{SizeBytes: 3, ModifiedUnixNS: 4, ChangedUnixNS: 7, Device: 5, Inode: 6}})
	if !strings.Contains(string(result), `"file":{"size_bytes":3,"modified_unix_ns":4,"changed_unix_ns":7,"device":5,"inode":6}`) {
		t.Fatalf("file identity wire form: %s", result)
	}
	// A Runtime without a status change time omits it.
	result, _ = json.Marshal(WorkspaceReadResultPayload{Outcome: "completed", File: &WorkspaceFileIdentity{SizeBytes: 3, ModifiedUnixNS: 4, Device: 5, Inode: 6}})
	if !strings.Contains(string(result), `"file":{"size_bytes":3,"modified_unix_ns":4,"device":5,"inode":6}`) {
		t.Fatalf("file identity without change time: %s", result)
	}
}

func TestValidWorkspaceFileRead(t *testing.T) {
	file := &WorkspaceFileIdentity{SizeBytes: 5}
	for _, tc := range []struct {
		offset    int64
		limit     int
		data      string
		truncated bool
		valid     bool
	}{
		{0, 2, "ab", true, true},
		{4, 2, "e", false, true},
		{5, 2, "", false, true},
		{9, 2, "", false, true},
		{0, 2, "a", true, false},
		{0, 2, "ab", false, false},
		{4, 2, "e", true, false},
		{3, 2, "de", false, true},
	} {
		result := WorkspaceReadResultPayload{Outcome: "completed", Data: []byte(tc.data), Truncated: tc.truncated, File: file}
		if ValidWorkspaceFileRead(result, tc.offset, tc.limit) != tc.valid {
			t.Errorf("offset %d limit %d data %q truncated %v: want %v", tc.offset, tc.limit, tc.data, tc.truncated, tc.valid)
		}
	}
	if ValidWorkspaceFileRead(WorkspaceReadResultPayload{Outcome: "completed"}, 0, 1) {
		t.Fatal("read without identity accepted")
	}
	if ValidWorkspaceFileRead(WorkspaceReadResultPayload{Outcome: "completed", File: &WorkspaceFileIdentity{SizeBytes: 0, ChangedUnixNS: -1}}, 0, 1) {
		t.Fatal("negative change time accepted")
	}
}

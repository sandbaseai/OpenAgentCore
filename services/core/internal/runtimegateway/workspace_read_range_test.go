package runtimegateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimedevice"
	"github.com/gorilla/websocket"
)

func TestWebSocketNegotiatesWorkspaceReadRange(t *testing.T) {
	const credential = "synthetic-runtime-credential"
	for _, tc := range []struct {
		name   string
		offer  []string
		status int
		ranged bool
	}{
		{"absent", nil, http.StatusSwitchingProtocols, false},
		{"selected", []string{proto.WorkspaceReadRangeV1}, http.StatusSwitchingProtocols, true},
		{"unknown", []string{"range-v2"}, http.StatusBadRequest, false},
		{"empty", []string{""}, http.StatusBadRequest, false},
		{"repeated", []string{proto.WorkspaceReadRangeV1, proto.WorkspaceReadRangeV1}, http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			handler := NewHandler(HandlerConfig{
				Registry: registry,
				Authenticator: NewAuthenticator(&stubRuntimeStore{ok: true, row: runtimedevice.Credential{
					ID: "device", Type: runtimedevice.RuntimeTypeAgentDaemon,
					CredentialHash: runtimedevice.HashCredential(credential),
				}}),
			})
			server := httptest.NewServer(http.HandlerFunc(handler.WS))
			defer server.Close()
			query := url.Values{"device_id": {"device"}, "version": {proto.Version}}
			header := http.Header{"Authorization": {"Bearer " + credential}}
			for _, value := range tc.offer {
				header.Add(proto.WorkspaceReadHeader, value)
			}
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"?"+query.Encode(), header)
			if response == nil {
				t.Fatalf("missing upgrade response: %v", err)
			}
			defer response.Body.Close()
			if conn != nil {
				defer conn.Close()
			}
			if response.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", response.StatusCode, tc.status)
			}
			if tc.status != http.StatusSwitchingProtocols {
				return
			}
			selection := response.Header.Values(proto.WorkspaceReadHeader)
			if tc.ranged != (len(selection) == 1 && selection[0] == proto.WorkspaceReadRangeV1) || !tc.ranged && len(selection) != 0 {
				t.Fatalf("selection = %v", selection)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				if peer, err := registry.LookupDevice("device"); err == nil {
					if peer.WorkspaceReadRange() != tc.ranged {
						t.Fatalf("session selection = %v", peer.WorkspaceReadRange())
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("session not registered")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

func rangedReply(t *testing.T, ranged bool, request proto.WorkspaceReadPayload, result proto.WorkspaceReadResultPayload) (proto.WorkspaceReadPayload, error) {
	t.Helper()
	s := newTestSession(newFakeConn(), "device", "test", nil, nil)
	s.workspaceReadRange = ranged
	defer s.Close("test")
	done := make(chan error, 1)
	go func() { _, err := s.ReadWorkspaceFile(t.Context(), request); done <- err }()
	select {
	case env := <-s.sendCh:
		var sent proto.WorkspaceReadPayload
		_ = env.DecodePayload(&sent)
		reply, _ := proto.NewEnvelope(proto.TypeWorkspaceReadResult, env.ID, result)
		s.dispatch(reply)
		return sent, <-done
	case err := <-done:
		return proto.WorkspaceReadPayload{}, err
	}
}

func TestRangedWorkspaceReadCarriesOffsetAndIdentity(t *testing.T) {
	offset := int64(4)
	request := workspaceReadRequest()
	request.MaxBytes, request.Offset = 4, &offset
	file := &proto.WorkspaceFileIdentity{SizeBytes: 10, ModifiedUnixNS: 1, Device: 2, Inode: 3}
	complete := proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: []byte("4567"), Truncated: true, File: file}

	// A base connection never sends an offset to the Runtime.
	if _, err := rangedReply(t, false, request, complete); err == nil {
		t.Fatal("offset sent on a base connection")
	}
	sent, err := rangedReply(t, true, request, complete)
	if err != nil || sent.Offset == nil || *sent.Offset != 4 {
		t.Fatal("ranged read", sent.Offset, err)
	}
	for name, result := range map[string]proto.WorkspaceReadResultPayload{
		"missing identity":      {Outcome: "completed", CloseAcknowledged: true, Data: []byte("4567"), Truncated: true},
		"short window":          {Outcome: "completed", CloseAcknowledged: true, Data: []byte("45"), Truncated: true, File: file},
		"wrong truncation":      {Outcome: "completed", CloseAcknowledged: true, Data: []byte("4567"), File: file},
		"identity on rejection": {Outcome: "rejected", ErrorCode: "not_found", File: file},
	} {
		if _, err := rangedReply(t, true, request, result); err == nil {
			t.Fatal(name, "accepted")
		}
	}
	if _, err := rangedReply(t, true, request, proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: proto.WorkspaceReadFileChanged}); err != nil {
		t.Fatal("ranged change rejection refused", err)
	}

	base := workspaceReadRequest()
	base.MaxBytes = 4
	if _, err := rangedReply(t, false, base, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: []byte("0123"), Truncated: true, File: file}); err == nil {
		t.Fatal("identity accepted on a base connection")
	}
	if _, err := rangedReply(t, false, base, proto.WorkspaceReadResultPayload{Outcome: "rejected", ErrorCode: proto.WorkspaceReadFileChanged}); err == nil {
		t.Fatal("change rejection accepted on a base connection")
	}
	if _, err := rangedReply(t, false, base, proto.WorkspaceReadResultPayload{Outcome: "completed", CloseAcknowledged: true, Data: []byte("0123"), Truncated: true}); err != nil {
		t.Fatal("base read refused", err)
	}
}

func TestWorkspaceContentAdmitsOneReadPerConnection(t *testing.T) {
	s := newTestSession(newFakeConn(), "device", "test", nil, nil)
	defer s.Close("test")
	release, ok := s.BeginWorkspaceContent()
	if !ok {
		t.Fatal("first content read refused")
	}
	if _, ok := s.BeginWorkspaceContent(); ok {
		t.Fatal("second content read admitted")
	}
	release()
	release()
	again, ok := s.BeginWorkspaceContent()
	if !ok {
		t.Fatal("released content read still held")
	}
	again()
}

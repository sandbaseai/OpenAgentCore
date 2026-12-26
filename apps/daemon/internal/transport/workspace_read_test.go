package transport_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/MiniMax-AI/OpenAgentCore/apps/daemon/internal/transport"
	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
)

// The daemon offers the workspace read range extension on every upgrade and
// uses it only when the 101 response selects exactly that value.
func TestDialNegotiatesWorkspaceReadRange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selection []string
		ranged    bool
		permanent bool
	}{
		{"selected", []string{proto.WorkspaceReadRangeV1}, true, false},
		{"not selected", nil, false, false},
		{"unknown selection", []string{"range-v2"}, false, true},
		{"repeated selection", []string{proto.WorkspaceReadRangeV1, proto.WorkspaceReadRangeV1}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offered := make(chan []string, 1)
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offered <- r.Header.Values(proto.WorkspaceReadHeader)
				header := http.Header{}
				for _, value := range tc.selection {
					header.Add(proto.WorkspaceReadHeader, value)
				}
				conn, err := upgrader.Upgrade(w, r, header)
				if err != nil {
					return
				}
				defer conn.Close()
				_, _, _ = conn.ReadMessage()
			}))
			defer srv.Close()
			conn, err := transport.Dial(context.Background(), transport.DialOptions{WSURL: httpToWS(srv.URL), DeviceID: "rt", Credential: "secret", DaemonVersion: proto.Version})
			if got := <-offered; len(got) != 1 || got[0] != proto.WorkspaceReadRangeV1 {
				t.Fatalf("offer = %v", got)
			}
			if tc.permanent {
				if !errors.Is(err, transport.ErrPermanent) {
					t.Fatalf("invalid selection err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if conn.WorkspaceReadRange() != tc.ranged {
				t.Fatalf("WorkspaceReadRange = %v", conn.WorkspaceReadRange())
			}
		})
	}
}

package execution

import (
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/agentdaemon/proto"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/runtimegateway"
)

// A read-only preparation that idles out during a long export settles as
// expired; that receipt confirms cleanup as release does.
func TestReadOnlyReleaseAcceptsExpiredCleanupAfterLongExport(t *testing.T) {
	for _, test := range []struct {
		name, state, handle, run, code string
		wantOK                         bool
	}{
		{"expired", "expired", "prepared", "", "", true},
		{"released", "released", "prepared", "", "", true},
		{"wrong_handle", "expired", "foreign", "", "", false},
		{"native_run", "expired", "prepared", "native", "", false},
		{"cleanup_error", "expired", "prepared", "", "cleanup_failed", false},
		{"failed", "failed", "prepared", "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := runtimegateway.NewSession(nil, "device", "test", nil, nil)
			replies := make(chan proto.Envelope, 1)
			env, err := proto.NewEnvelope(proto.TypePreparationStatus, "prepare", proto.PreparationStatusPayload{Handle: test.handle, Revision: 3, State: test.state, RunID: test.run, ErrorCode: test.code})
			if err != nil {
				t.Fatal(err)
			}
			replies <- env
			p := &preparedStart{peer: peer, requestID: "prepare", handle: "prepared", sub: &runtimegateway.Subscription{Events: replies}}
			if err := p.releaseDirectory(); (err == nil) != test.wantOK {
				t.Fatalf("release=%v, wantOK=%v", err, test.wantOK)
			}
		})
	}
}

package node

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox/microsandbox"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
)

type settledProvider struct {
	fakeProvider
	info sandbox.Info
	err  error
}

func (p *settledProvider) Create(context.Context, sandbox.Bootstrap) (sandbox.Info, error) {
	return p.info, p.err
}
func (p *settledProvider) GetInfo(context.Context, sandbox.Reference) (sandbox.Info, error) {
	return p.info, p.err
}

func TestNodeCarriesCreationSettlementWithoutConvertingFailureToSuccess(t *testing.T) {
	ref := reference()
	for _, test := range []struct {
		name string
		info sandbox.Info
		err  error
		keep bool
	}{
		{"rejected before bootstrap", sandbox.Info{Reference: ref, ProviderID: "owned", CreateSettled: true}, sandbox.ErrInvalid, true},
		{"capacity", sandbox.Info{Reference: ref, State: "absent", CreateSettled: true}, &sandbox.CapacityError{RetryAfter: 3*time.Second + 1}, true},
		{"confirmed absent", sandbox.Info{Reference: ref, State: "absent", CreateSettled: true}, sandbox.ErrInvalid, true},
		{"observed absent", sandbox.Info{Reference: ref, State: "absent", CreateSettled: true}, nil, true},
		{"unsettled error", sandbox.Info{Reference: ref, ProviderID: "owned"}, sandbox.ErrInvalid, false},
		{"foreign settlement", sandbox.Info{Reference: reference(), ProviderID: "foreign", CreateSettled: true}, sandbox.ErrInvalid, false},
		{"absent but ready", sandbox.Info{Reference: ref, State: "absent", CreateSettled: true, BootstrapComplete: true}, sandbox.ErrInvalid, false},
		{"missing compute identity", sandbox.Info{Reference: ref, CreateSettled: true}, sandbox.ErrInvalid, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := identity()
			hub := newTestHub(HubOptions{
				Authenticate: func(context.Context, string, string) (Identity, error) { return id, nil },
				OwnerEpoch:   func(context.Context) (uint64, error) { return 1, nil },
			})
			defer hub.Close()
			server := httptest.NewServer(hub)
			defer server.Close()
			dir := stateDir(t)
			stored, err := InitIdentity(dir, server.URL, id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- runProvider(ctx, AgentConfig{CoreURL: server.URL, StateDirectory: dir, Identity: id, Credential: stored.Credential},
					&settledProvider{info: test.info, err: test.err}, probe)
			}()
			defer func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(5 * time.Second):
					t.Error("node did not stop")
				}
			}()
			wait(t, func() bool { return hub.Online(id.NodeID) })
			proxy := hub.Proxy(id.NodeID, microsandbox.Operations(), 1)
			for i, operation := range []func(context.Context) (sandbox.Info, error){
				func(ctx context.Context) (sandbox.Info, error) {
					return proxy.Create(ctx, sandbox.Bootstrap{Reference: ref, Harness: "codex"})
				},
				func(ctx context.Context) (sandbox.Info, error) { return proxy.GetInfo(ctx, ref) },
			} {
				call, stop := context.WithTimeout(ctx, 3*time.Second)
				info, err := operation(call)
				stop()
				if errors.Is(test.err, sandbox.ErrCapacity) {
					var refused *sandbox.CapacityError
					if i == 0 {
						if info != test.info || !errors.Is(err, sandbox.ErrCapacity) || !errors.As(err, &refused) || refused.RetryAfter != 3*time.Second+1 {
							t.Fatalf("lost Create refusal: %+v, %v", info, err)
						}
					} else if !errors.Is(err, sandbox.ErrComputeUnconfirmed) || info != (sandbox.Info{}) {
						t.Fatalf("GetInfo carried capacity: %+v, %v", info, err)
					}
					continue
				}
				if !errors.Is(err, test.err) {
					t.Fatalf("operation error changed: %v", err)
				}
				if test.keep && info != test.info || !test.keep && info != (sandbox.Info{}) {
					t.Fatalf("incorrect settlement forwarding: %+v", info)
				}
			}
		})
	}
}

func TestCapacityRequiresCreateAbsence(t *testing.T) {
	ref := reference()
	q := request{ID: ref.AllocationID, Reference: ref, Operation: "create", TimeoutMillis: 1000, Bootstrap: &sandbox.Bootstrap{Reference: ref, Harness: "codex"}}
	absent := sandbox.Info{Reference: ref, State: "absent", CreateSettled: true}
	reject := func(q request, out response) {
		t.Helper()
		if result, err := q.result(out); !errors.Is(err, sandbox.ErrComputeUnconfirmed) || result.Info != nil {
			t.Fatalf("accepted invalid capacity evidence %q: %+v, %v", out.ErrorCode, result, err)
		}
	}
	for _, raw := range []string{"", "-1", "0", "00", "01", "+1", " 1", "1.5", "1e3", "9223372036854775808"} {
		reject(q, response{ErrorCode: "capacity:" + raw, Info: &absent})
	}
	for _, info := range []sandbox.Info{
		{Reference: reference(), State: "absent", CreateSettled: true},
		{Reference: ref, State: "absent"},
		{Reference: ref, State: "absent", CreateSettled: true, ProviderID: "owned"},
		{Reference: ref, State: "absent", CreateSettled: true, BootstrapComplete: true},
		{Reference: ref, State: "running", CreateSettled: true, ProviderID: "owned"},
	} {
		reject(q, response{ErrorCode: "capacity", Info: &info})
		out, _ := execute(t.Context(), &settledProvider{info: info, err: sandbox.ErrCapacity}, q)
		if out.ErrorCode != "unconfirmed" || out.Info != nil {
			t.Fatalf("sent invalid evidence: %+v", out)
		}
	}
	reject(q, response{ErrorCode: "capacity", Info: &absent, Restored: true})
	reject(q, response{ErrorCode: "capacity"})
	reject(request{Operation: "info", Reference: ref}, response{ErrorCode: "capacity", Info: &absent})
	out, _ := execute(t.Context(), &settledProvider{info: absent, err: &sandbox.CapacityError{RetryAfter: -1}}, q)
	if out.ErrorCode != "unconfirmed" || out.Info != nil {
		t.Fatalf("sent negative hint: %+v", out)
	}
	if code := errorCode(errors.Join(sandbox.ErrCapacity, sandbox.ErrComputeUnconfirmed)); code != "unconfirmed" {
		t.Fatal(code)
	}
	for _, delay := range []time.Duration{0, 1, 1<<63 - 1} {
		out, _ := execute(t.Context(), &settledProvider{info: absent, err: &sandbox.CapacityError{RetryAfter: delay}}, q)
		result, err := q.result(out)
		var typed *sandbox.CapacityError
		if !errors.Is(err, sandbox.ErrCapacity) || result.Info == nil || *result.Info != absent || delay > 0 && (!errors.As(err, &typed) || typed.RetryAfter != delay) {
			t.Fatalf("capacity hint %v lost: %+v, %v", delay, result, err)
		}
	}
	if _, err := q.result(response{ErrorCode: "unconfirmed", Info: &absent}); !errors.Is(err, sandbox.ErrComputeUnconfirmed) {
		t.Fatalf("inferred capacity from legacy response: %v", err)
	}
}

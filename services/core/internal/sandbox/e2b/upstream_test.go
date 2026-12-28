package e2b

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
	"github.com/google/uuid"
)

// fastCooldown shortens the cooldown steps for one test.
func fastCooldown(t *testing.T, step time.Duration) {
	t.Helper()
	backoff, probe := cooldownBackoff, probeWait
	cooldownBackoff, probeWait = []time.Duration{step, 2 * step}, step/4
	t.Cleanup(func() { cooldownBackoff, probeWait = backoff, probe })
}

func refusal(r sandbox.Reference, retryAfter int) Response {
	return Response{Version: ProtocolVersion, ErrorCode: "rate_limited",
		Info:     &sandbox.Info{Reference: r, State: "absent", CreateSettled: true},
		Upstream: &Upstream{Status: 429, Code: "rate_limit_exceeded", RetryAfterSeconds: retryAfter}}
}

func createBootstrap(r sandbox.Reference) sandbox.Bootstrap {
	return sandbox.Bootstrap{Reference: r, SessionID: uuid.NewString(), DeviceID: uuid.NewString(), CoreURL: "https://core.example/api/v1", Credential: "synthetic"}
}

func TestGateHonorsRetryAfterAndBacksOffWithoutIt(t *testing.T) {
	now := time.Now()
	g := &upstreamGate{}
	wait, ticket := g.admit(now)
	if wait != 0 || ticket.probe {
		t.Fatal("an unrefused API is closed")
	}
	if cooldown := g.settle(ticket, true, true, 30*time.Second, now); cooldown != 30*time.Second {
		t.Fatal("Retry-After not honored", cooldown)
	}
	if wait, _ := g.admit(now.Add(10 * time.Second)); wait != 20*time.Second {
		t.Fatal("cooldown not shared", wait)
	}
	g = &upstreamGate{}
	var previous time.Duration
	for i, step := range cooldownBackoff {
		cooldown := g.settle(gateTicket{}, true, true, 0, now)
		// The gate keeps the longest cooldown; each step lies within its jitter.
		if cooldown < previous || cooldown > step*12/10 || cooldown < min(step*8/10, previous) && i > 0 {
			t.Fatal("step", i, cooldown)
		}
		previous = cooldown
	}
	_, probe := g.admit(now.Add(time.Hour))
	g.settle(probe, false, true, 0, now.Add(time.Hour))
	if wait, next := g.admit(now.Add(time.Hour)); g.strikes != 0 || wait != 0 || next.probe {
		t.Fatal("an answered probe did not reopen the API")
	}
}

func TestGateAdmitsOneProbeAfterCooldown(t *testing.T) {
	now := time.Now()
	g := &upstreamGate{}
	g.settle(gateTicket{}, true, true, time.Second, now)
	later := now.Add(time.Minute)
	wait, probe := g.admit(later)
	if wait != 0 || !probe.probe {
		t.Fatal("probe refused")
	}
	if wait, _ := g.admit(later); wait == 0 {
		t.Fatal("a second call ran beside the probe")
	}
	// A probe without an API answer, such as a helper that did not start,
	// keeps the refusal count and lets the next caller probe.
	g.settle(probe, false, false, 0, later)
	if wait, next := g.admit(later); g.strikes != 1 || wait != 0 || !next.probe {
		t.Fatal("unanswered probe changed the refusal state")
	}
}

// A call admitted before a refusal, or a probe that a later refusal overtook,
// never reopens the API or releases another probe.
func TestGateReopensOnlyForTheCurrentProbe(t *testing.T) {
	now := time.Now()
	g := &upstreamGate{}
	_, early := g.admit(now)
	g.settle(gateTicket{}, true, true, 0, now)
	g.settle(early, false, true, 0, now)
	if g.strikes != 1 {
		t.Fatal("a call admitted before the refusal reopened the API")
	}
	later := now.Add(time.Minute)
	_, probe := g.admit(later)
	// Another call admitted before the probe is refused while the probe runs.
	g.settle(early, true, true, 0, later)
	if wait, _ := g.admit(later.Add(time.Minute)); wait == 0 {
		t.Fatal("a refusal beside the probe released the probe slot")
	}
	g.settle(probe, false, true, 0, later)
	if g.strikes != 2 {
		t.Fatal("a probe overtaken by a refusal reopened the API")
	}
	if wait, next := g.admit(later.Add(time.Minute)); wait != 0 || !next.probe {
		t.Fatal("the next caller is not the probe")
	}
}

func TestRateLimitedCreateProvesAbsenceAndClosesTheGate(t *testing.T) {
	p, f, r := fixture(t)
	f.response = refusal(r, 7)
	info, err := p.Create(bounded(t), createBootstrap(r))
	var capacity *sandbox.CapacityError
	if !errors.As(err, &capacity) || !errors.Is(err, sandbox.ErrCapacity) || capacity.RetryAfter != 7*time.Second {
		t.Fatal("capacity refusal not typed", err)
	}
	if info.State != "absent" || !info.CreateSettled {
		t.Fatal("refusal lacks absence proof", info)
	}
	// While the API cools down a Create is refused without starting the helper.
	other := sandbox.Reference{TenantID: r.TenantID, EnvironmentID: uuid.NewString(), AllocationID: uuid.NewString()}
	info, err = p.Create(bounded(t), createBootstrap(other))
	if !errors.As(err, &capacity) || capacity.RetryAfter <= 6*time.Second || len(f.requests) != 1 {
		t.Fatal("cooling API was called", err, len(f.requests))
	}
	if info.Reference != other || info.State != "absent" || !info.CreateSettled {
		t.Fatal("held Create lacks absence proof", info)
	}
}

func TestRateLimitedCreateWithoutAbsenceStaysUnconfirmed(t *testing.T) {
	p, f, r := fixture(t)
	f.response = refusal(r, 0)
	f.response.Info = &sandbox.Info{Reference: r, State: "unknown", ProviderID: "native"}
	if _, err := p.Create(bounded(t), createBootstrap(r)); !errors.Is(err, sandbox.ErrComputeUnconfirmed) || errors.Is(err, sandbox.ErrCapacity) {
		t.Fatal("a refusal after allocation became a capacity outcome", err)
	}
}

func TestRateLimitedInspectWaitsOutTheCooldown(t *testing.T) {
	fastCooldown(t, 40*time.Millisecond)
	p, f, r := fixture(t)
	f.response = refusal(r, 0)
	f.response.Info = &sandbox.Info{Reference: r}
	if _, err := p.GetInfo(bounded(t), r); !errors.Is(err, sandbox.ErrComputeUnconfirmed) {
		t.Fatal(err)
	}
	f.response = Response{Version: ProtocolVersion, Info: &sandbox.Info{Reference: r, State: "running", ProviderID: "native", CreateSettled: true}}
	started := time.Now()
	if _, err := p.GetInfo(bounded(t), r); err != nil || time.Since(started) < 25*time.Millisecond {
		t.Fatal("inspect did not wait for the cooldown", err, time.Since(started))
	}
	// An inspection whose deadline ends inside the cooldown never starts.
	f.response = refusal(r, 1)
	f.response.Info = &sandbox.Info{Reference: r}
	_, _ = p.GetInfo(bounded(t), r)
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	calls := len(f.requests)
	if _, err := p.GetInfo(short, r); !errors.Is(err, sandbox.ErrComputeUnconfirmed) || len(f.requests) != calls {
		t.Fatal("inspect ran during the cooldown", err)
	}
}

type scriptedCaller struct {
	mu        sync.Mutex
	responses []Response
	requests  []Request
}

func (s *scriptedCaller) Call(_ context.Context, q Request) (Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, q)
	out := s.responses[0]
	if len(s.responses) > 1 {
		s.responses = s.responses[1:]
	}
	return out, nil
}

func TestKillRetriesRefusalsUntilConfirmed(t *testing.T) {
	fastCooldown(t, 20*time.Millisecond)
	p, _, r := fixture(t)
	gone := Response{Version: ProtocolVersion, Info: &sandbox.Info{Reference: r, State: "absent", CreateSettled: true}}
	limited := refusal(r, 0)
	limited.Info = &sandbox.Info{Reference: r}
	s := &scriptedCaller{responses: []Response{limited, limited, gone}}
	p.caller = s
	if err := p.Kill(bounded(t), r); err != nil || len(s.requests) != 3 {
		t.Fatal("kill not retried to confirmation", err, len(s.requests))
	}
	// A cleanup refused at every attempt keeps the unknown outcome for reconciliation.
	s = &scriptedCaller{responses: []Response{limited}}
	p.caller = s
	if err := p.Kill(bounded(t), r); !errors.Is(err, sandbox.ErrComputeUnconfirmed) || len(s.requests) != maxCleanupAttempts {
		t.Fatal("refused kill not bounded", err, len(s.requests))
	}
}

// blockingCaller refuses every request while counting concurrent helpers.
type blockingCaller struct {
	calls, active, peak atomic.Int32
	response            func(Request) Response
}

func (b *blockingCaller) Call(_ context.Context, q Request) (Response, error) {
	b.calls.Add(1)
	active := b.active.Add(1)
	for {
		peak := b.peak.Load()
		if active <= peak || b.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	b.active.Add(-1)
	return b.response(q), nil
}

func TestConcurrentSessionsShareOneCooldown(t *testing.T) {
	fastCooldown(t, 50*time.Millisecond)
	shared := gateFor("https://api.shared-gate.example")
	if gateFor("https://api.shared-gate.example") != shared {
		t.Fatal("one API has two gates")
	}
	caller := &blockingCaller{}
	caller.response = func(q Request) Response {
		limited := refusal(q.Reference, 0)
		limited.Info.State, limited.Info.CreateSettled = "absent", true
		return limited
	}
	providers := make([]*Provider, 2)
	for i := range providers {
		p, _, _ := fixture(t)
		p.caller, p.gate = caller, shared
		providers[i] = p
	}
	// The first refusal closes the API for every Provider and Session.
	r := sandbox.Reference{TenantID: uuid.NewString(), EnvironmentID: uuid.NewString(), AllocationID: uuid.NewString()}
	if _, err := providers[0].Create(bounded(t), createBootstrap(r)); !errors.Is(err, sandbox.ErrCapacity) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := sandbox.Reference{TenantID: uuid.NewString(), EnvironmentID: uuid.NewString(), AllocationID: uuid.NewString()}
			if _, err := providers[i%2].Create(bounded(t), createBootstrap(r)); !errors.Is(err, sandbox.ErrCapacity) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if caller.calls.Load() != 1 {
		t.Fatal("Creates reached a cooling API", caller.calls.Load())
	}
	// After the cooldown, calls that wait admit a single probe at a time.
	time.Sleep(130 * time.Millisecond)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := sandbox.Reference{TenantID: uuid.NewString(), EnvironmentID: uuid.NewString(), AllocationID: uuid.NewString()}
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, _ = providers[i%2].GetInfo(ctx, r)
		}()
	}
	wg.Wait()
	// Probes run one after another, and each refusal lengthens the cooldown.
	if caller.peak.Load() != 1 || caller.calls.Load()-1 >= 8 {
		t.Fatal("refused API received concurrent retries", caller.peak.Load(), caller.calls.Load())
	}
}

func TestUpstreamWireBounds(t *testing.T) {
	for _, tc := range []struct {
		response Response
		valid    bool
	}{
		{Response{Version: ProtocolVersion, ErrorCode: "rate_limited", Upstream: &Upstream{Status: 429, Code: "rate_limit_exceeded", RetryAfterSeconds: 3600}}, true},
		{Response{Version: ProtocolVersion, ErrorCode: "unconfirmed", Upstream: &Upstream{Status: 500}}, true},
		{Response{Version: ProtocolVersion, Upstream: &Upstream{Status: 429}}, false},
		{Response{Version: ProtocolVersion, ErrorCode: "rate_limited", Upstream: &Upstream{Status: 200}}, false},
		{Response{Version: ProtocolVersion, ErrorCode: "rate_limited", Upstream: &Upstream{Status: 429, Code: "has space"}}, false},
		{Response{Version: ProtocolVersion, ErrorCode: "rate_limited", Upstream: &Upstream{Status: 429, RetryAfterSeconds: 3601}}, false},
	} {
		if (tc.response.Validate() == nil) != tc.valid {
			t.Fatalf("%+v", tc.response.Upstream)
		}
	}
}

func TestUpstreamLogCode(t *testing.T) {
	for code, want := range map[string]string{
		"sandbox_capacity_unavailable": "sandbox_capacity_unavailable",
		"sandbox_no_compatible_node":   "sandbox_no_compatible_node",
		"rate_limit_exceeded":          "rate_limit_exceeded",
		"concurrency_limit_exceeded":   "concurrency_limit_exceeded",
		"private-account-secret":       "",
	} {
		u := Upstream{Status: 429, Code: code, RetryAfterSeconds: 7}
		if u.validate() != nil || u.logCode() != want {
			t.Errorf("unexpected refusal log code for %q", code)
		}
	}
}

func TestLocalHelperResultDoesNotReopenOrigin(t *testing.T) {
	p, f, _ := fixture(t)
	p.gate = &upstreamGate{strikes: 2}
	f.response = Response{Version: ProtocolVersion}
	for _, answered := range []bool{false, true} {
		f.response.APIAnswered = answered
		if _, err := p.gatedCall(bounded(t), Request{Operation: "delete_snapshot"}, true); err != nil {
			t.Fatal(err)
		}
		if p.gate.probing || (!answered && p.gate.strikes != 2) || (answered && p.gate.strikes != 0) {
			t.Fatalf("answered=%v strikes=%d", answered, p.gate.strikes)
		}
	}
}

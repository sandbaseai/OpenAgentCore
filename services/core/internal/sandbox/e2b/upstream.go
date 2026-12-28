package e2b

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	obslog "github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
)

// Upstream is the E2B API's refusal behind a helper error: its HTTP status,
// the API's own error code when it is a short identifier, and its
// Retry-After in seconds. It never carries a message, URL or credential.
type Upstream struct {
	Status            int
	Code              string `json:",omitempty"`
	RetryAfterSeconds int    `json:",omitempty"`
}

// MaxRetryAfterSeconds bounds an honored Retry-After.
const MaxRetryAfterSeconds = 3600

// logCode also filters responses from helpers that accept arbitrary identifiers.
func (u Upstream) logCode() string {
	switch u.Code {
	case "rate_limit_exceeded", "concurrency_limit_exceeded", "sandbox_capacity_unavailable", "sandbox_no_compatible_node":
		return u.Code
	}
	return ""
}

func (u Upstream) validate() error {
	if u.Status < 400 || u.Status > 599 || len(u.Code) > 64 || u.RetryAfterSeconds < 0 || u.RetryAfterSeconds > MaxRetryAfterSeconds {
		return sandbox.ErrInvalid
	}
	for _, r := range u.Code {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return sandbox.ErrInvalid
		}
	}
	return nil
}

// cooldownBackoff spaces the cooldowns of consecutive refusals; the last step
// repeats. A longer Retry-After replaces a step.
var cooldownBackoff = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}

// probeWait is how often a call held behind a cooldown probe checks again.
var probeWait = 500 * time.Millisecond

// upstreamGate holds back the helper calls of one E2B API origin, for the whole
// Core process, once the API refused a request with 429 or 503. Calls wait out
// the cooldown; then one probe runs alone, and only its answer reopens the API
// to every Session. Concurrent Sessions therefore never retry together.
type upstreamGate struct {
	mu      sync.Mutex
	until   time.Time
	strikes int
	// epoch counts refusals, so a probe admitted before the latest refusal
	// cannot reopen the API.
	epoch   uint64
	probing bool
}

// gateTicket is one admitted call: the refusal epoch it saw and whether it is
// the probe. Only the probe of the current epoch reopens the API.
type gateTicket struct {
	epoch uint64
	probe bool
}

var upstreamGates sync.Map // normalized API URL → *upstreamGate

func gateFor(apiURL string) *upstreamGate {
	if apiURL == "" {
		apiURL = OfficialAPIURL
	}
	gate, _ := upstreamGates.LoadOrStore(apiURL, &upstreamGate{})
	return gate.(*upstreamGate)
}

// admit returns zero when a call may start now, otherwise how long to wait.
// A call admitted after refusals is the probe.
func (g *upstreamGate) admit(now time.Time) (time.Duration, gateTicket) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if wait := g.until.Sub(now); wait > 0 {
		return wait, gateTicket{}
	}
	if g.strikes == 0 {
		return 0, gateTicket{epoch: g.epoch}
	}
	if g.probing {
		return probeWait, gateTicket{}
	}
	g.probing = true
	return 0, gateTicket{epoch: g.epoch, probe: true}
}

// settle records the outcome of an admitted call: limited for a 429 or 503
// refusal, answered for any other API answer, neither when the helper did not
// report one. Any call's refusal closes the API; a call admitted before the
// latest refusal, or beside the probe, never reopens it.
func (g *upstreamGate) settle(ticket gateTicket, limited, answered bool, retryAfter time.Duration, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ticket.probe {
		g.probing = false
	}
	switch {
	case limited:
		delay := cooldownBackoff[min(g.strikes, len(cooldownBackoff)-1)]
		// ±20% jitter keeps separate Core processes on one key apart.
		delay = max(time.Duration(float64(delay)*(0.8+0.4*rand.Float64())), retryAfter)
		g.strikes++
		g.epoch++
		if until := now.Add(delay); until.After(g.until) {
			g.until = until
		}
		return g.until.Sub(now)
	case answered && ticket.probe && ticket.epoch == g.epoch:
		g.strikes = 0
	}
	return 0
}

// errGateClosed is a call held back by the cooldown past its deadline. Like a
// helper that did not start, it has no effect.
var errGateClosed = errors.New("E2B API cooling down")

// gatedCall runs one helper request through the origin's gate. A Create, and
// an observation when wait is false, return at once while the gate is closed;
// other calls wait within their deadline.
func (p *Provider) gatedCall(ctx context.Context, q Request, wait bool) (Response, error) {
	gate := p.gate
	if gate == nil {
		gate = gateFor(p.config.APIURL)
	}
	var ticket gateTicket
	for {
		var delay time.Duration
		delay, ticket = gate.admit(time.Now())
		if delay == 0 {
			break
		}
		deadline, _ := ctx.Deadline()
		if q.Operation == "create" {
			return Response{}, &sandbox.CapacityError{RetryAfter: delay}
		}
		if !wait || time.Until(deadline) <= delay {
			return Response{}, errGateClosed
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Response{}, errGateClosed
		case <-timer.C:
		}
	}
	out, err := p.caller.Call(ctx, q)
	limited := err == nil && out.ErrorCode == "rate_limited"
	retryAfter := time.Duration(0)
	if limited && out.Upstream != nil {
		retryAfter = time.Duration(out.Upstream.RetryAfterSeconds) * time.Second
	}
	cooldown := gate.settle(ticket, limited, err == nil && out.Version == ProtocolVersion && out.APIAnswered, retryAfter, time.Now())
	if err == nil && out.Upstream != nil {
		// The upstream status and code are the only refusal details Core logs.
		obslog.Ctx(ctx).Warn("e2b helper upstream refusal", "operation", q.Operation, "error_code", out.ErrorCode,
			"upstream_status", out.Upstream.Status, "upstream_code", out.Upstream.logCode(), "retry_after_s", out.Upstream.RetryAfterSeconds,
			"cooldown_ms", cooldown.Milliseconds(), "environment_id", q.Reference.EnvironmentID, "allocation_id", q.Reference.AllocationID)
	}
	return out, err
}

// errRateLimited marks an operation the E2B API refused with 429 or 503.
var errRateLimited = errors.New("E2B API refused the request for rate limit or capacity")

// maxCleanupAttempts bounds the repetitions of one refused cleanup call.
const maxCleanupAttempts = 4

// retryRefused repeats an idempotent cleanup that the E2B API refused for rate
// limit or capacity, so a refusal does not leave a sandbox holding quota. Each
// attempt waits out the shared cooldown within the caller's deadline. A cleanup
// still refused keeps its allocation's cleanup intent; reconciliation retries it.
func (p *Provider) retryRefused(ctx context.Context, operation string, r sandbox.Reference, attempt func() error) error {
	var err error
	refused := false
	for i := 1; ; i++ {
		err = attempt()
		limited := errors.Is(err, errRateLimited)
		refused = refused || limited
		if !limited || i == maxCleanupAttempts || ctx.Err() != nil {
			break
		}
	}
	if err != nil && refused {
		obslog.Ctx(ctx).Warn("e2b cleanup refused for rate limit; allocation kept for cleanup", "operation", operation,
			"environment_id", r.EnvironmentID, "allocation_id", r.AllocationID)
	}
	return err
}

package execution

import (
	"testing"
	"time"
)

func TestCapacityBackoffHonorsRetryAfterAndEndsWithTheWindow(t *testing.T) {
	r := &runtimeLifecycle{}
	now := time.Now()
	environment := "environment"
	var elapsed time.Duration
	for i, step := range capacityBackoff[:4] {
		delay, retry := r.recordCapacity(environment, 0, now.Add(elapsed))
		if !retry || delay < step*8/10 || delay > step*12/10 {
			t.Fatal("step", i, delay, retry)
		}
		if wait := r.capacityWait(environment, now.Add(elapsed)); wait != delay {
			t.Fatal("wait does not follow the schedule", wait, delay)
		}
		elapsed += delay
	}
	// A longer provider retry time replaces the step, bounded by the window.
	delay, retry := r.recordCapacity(environment, 45*time.Second, now.Add(elapsed))
	if !retry || delay != min(45*time.Second, DefaultSandboxCapacityRetry-elapsed) {
		t.Fatal("Retry-After not honored", delay, elapsed)
	}
	if _, retry := r.recordCapacity(environment, 0, now.Add(DefaultSandboxCapacityRetry)); retry {
		t.Fatal("retry continued after the window")
	}
	if r.capacityWait(environment, now.Add(DefaultSandboxCapacityRetry)) != 0 {
		t.Fatal("ended window still holds the Environment")
	}
}

func TestCapacityWindowIsConfigurableAndEntriesExpire(t *testing.T) {
	r := &runtimeLifecycle{capacityRetry: 10 * time.Second}
	now := time.Now()
	if delay, retry := r.recordCapacity("a", time.Minute, now); !retry || delay != 10*time.Second {
		t.Fatal("window not applied", delay, retry)
	}
	r.recordCapacity("b", 0, now.Add(time.Minute))
	if _, found := r.deferred["a"]; found {
		t.Fatal("stale deferral retained")
	}
	// A retry revisited long after its window ends the window instead of
	// starting a new one.
	if _, retry := r.recordCapacity("b", 0, now.Add(time.Hour)); retry {
		t.Fatal("a late retry restarted its window")
	}
}

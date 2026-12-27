package codex

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/apps/daemon/internal/agent"
	"github.com/MiniMax-AI/OpenAgentCore/apps/daemon/internal/agent/contracttest"
)

func TestMCPRequiredDiscoveryRequiresPinnedNative(t *testing.T) {
	for _, version := range []string{"codex-cli 0.180.0", "codex-cli 0.179.0", "codex-cli 0.181.0"} {
		runtime := discoverWithCheck(t.Context(), agent.DiscoveryOptions{Stdout: io.Discard, Stderr: io.Discard}, Declaration.Info(), func(context.Context, string) (string, error) { return version, nil })

		if !runtime.Info.Available || runtime.Executor == nil || runtime.Info.Capabilities.WorkspaceReadPreparation.IsSupported() != SupportsLocalEnvironment(version) {
			t.Fatalf("factories: %+v", runtime)
		}
		if runtime.Info.Capabilities.MCPHTTPRequired.IsSupported() != (version == "codex-cli 0.180.0") {
			t.Fatal("unverified native combination advertised")
		}
		if runtime.Info.Capabilities.NativeSessionRecovery.IsSupported() != (version == "codex-cli 0.180.0") {
			t.Fatal("unverified native recovery advertised")
		}
	}
}

// Discovery narrows the declaration for the installed host and never widens it.
func TestDiscoveryOnlyNarrowsDeclaration(t *testing.T) {
	for _, version := range []string{"codex-cli 0.180.0", "codex-cli 0.179.0"} {
		runtime := discoverWithCheck(t.Context(), agent.DiscoveryOptions{Stdout: io.Discard, Stderr: io.Discard}, Declaration.Info(), func(context.Context, string) (string, error) { return version, nil })
		contracttest.RequireNarrowed(t, Declaration.Capabilities, runtime.Info.Capabilities)
	}
}

func TestUnavailableRuntimeHasNoExecutionFactories(t *testing.T) {
	runtime := discoverWithCheck(t.Context(), agent.DiscoveryOptions{Stdout: io.Discard, Stderr: io.Discard}, Declaration.Info(), func(context.Context, string) (string, error) { return "", errors.New("missing") })
	if runtime.Info.Available || runtime.Executor != nil {
		t.Fatalf("unavailable runtime: %+v", runtime)
	}
}

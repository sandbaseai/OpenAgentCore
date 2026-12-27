package mcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWorkspaceReadinessRejectsOldCleanupContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("MiniMax adapter supports Linux and macOS")
	}
	for _, protocol := range []int{2, 3} {
		t.Run(fmt.Sprint(protocol), func(t *testing.T) {
			dir := t.TempDir()
			node := filepath.Join(dir, "node")
			body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '{\"protocol\":%d,\"native\":\"0.8.5\",\"source\":\"bafeb38276f881d152fbb17848f81f3b063cdc9a\"}'\n", protocol)
			if err := os.WriteFile(node, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			err := CheckWorkspace(context.Background(), WorkspaceConfig{Node: node, Companion: dir})
			if (err == nil) != (protocol == 3) {
				t.Fatalf("protocol %d readiness: %v", protocol, err)
			}
		})
	}
}

func TestValidateWorkspaceReadinessRejectsInvalidDescriptors(t *testing.T) {
	for _, raw := range []string{"", "null", "{", strings.Repeat(" ", 4097),
		`{"protocol":2,"native":"0.8.5","source":"bafeb38276f881d152fbb17848f81f3b063cdc9a"}`,
		`{"protocol":3,"native":"0.4.11","source":"bafeb38276f881d152fbb17848f81f3b063cdc9a"}`,
		`{"protocol":3,"native":"0.8.5","source":"other"}`} {
		if err := ValidateWorkspaceReadiness([]byte(raw)); err == nil || err.Error() != "mcode: workspace companion check failed" {
			t.Fatal("invalid descriptor accepted or exposed", err)
		}
	}
}

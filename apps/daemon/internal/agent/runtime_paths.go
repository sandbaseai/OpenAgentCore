package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// StateDir returns an adapter-owned state directory scoped to one agent
// state. It never derives runtime state from the subprocess cwd.
func StateDir(root, agentKind, agentStateKey string) (string, error) {
	kind := safeRuntimePathPart(agentKind)
	if kind == "" {
		return "", fmt.Errorf("agent: invalid agent kind %q", agentKind)
	}
	return sessionPath(root, filepath.Join("runtime", kind, "state"), agentStateKey)
}

// CodexHistoryDir preserves the absolute paths recorded in native rollouts and indexes.
func CodexHistoryDir(root, agentStateKey string) (string, error) {
	return sessionPath(root, codexHistoryDirectory, agentStateKey)
}

const codexHistoryDirectory = "daemon/agent-sessions"

func sessionPath(root, directory, agentStateKey string) (string, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", fmt.Errorf("agent: state root must be a clean absolute directory")
	}
	parts := safeRuntimePathParts(agentStateKey)
	if len(parts) == 0 {
		return "", fmt.Errorf("agent: invalid agent state key %q", agentStateKey)
	}
	return filepath.Join(append([]string{root, directory}, parts...)...), nil
}

func safeRuntimePathParts(value string) []string {
	raw := strings.Split(value, "/")
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		if safe := safeRuntimePathPart(part); safe != "" {
			parts = append(parts, safe)
		}
	}
	return parts
}

func safeRuntimePathPart(value string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(value) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	value = b.String()
	if value == "." || value == ".." {
		return ""
	}
	return value
}

// RemoveSessionState deletes the state directory of every key but keepKey under
// both roots, for every agent kind. It lists directories instead of tracking
// Sessions, so it also covers state left by earlier processes and checkpoints.
func RemoveSessionState(stateRoot, runtimeRoot, keepKey string) error {
	keep := safeRuntimePathParts(keepKey)
	if len(keep) != 1 {
		return fmt.Errorf("agent: invalid agent state key %q", keepKey)
	}
	for _, root := range []string{stateRoot, runtimeRoot} {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return fmt.Errorf("agent: state root must be a clean absolute directory")
		}
		kinds, err := os.ReadDir(filepath.Join(root, "runtime"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, kind := range kinds {
			if !kind.IsDir() {
				continue
			}
			states := filepath.Join(root, "runtime", kind.Name(), "state")
			if err := removeOtherStateKeys(states, keep[0]); err != nil {
				return err
			}
		}
		if err := removeOtherStateKeys(filepath.Join(root, codexHistoryDirectory), keep[0]); err != nil {
			return err
		}
	}
	return nil
}

func removeOtherStateKeys(states, keep string) error {
	entries, err := os.ReadDir(states)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != keep {
			if err := os.RemoveAll(filepath.Join(states, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

package harness_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
)

// TestRealHost runs the real harness-host (and the Agent SDK) as a process, pointed at
// a Claude Code CLI that doesn't exist, so no model is called. It's opt-in:
//
//	TELETYPE_TEST_HARNESS_HOST=$PWD/apps/harness-host/src/main.ts go test ./internal/harness
//
// TELETYPE_TEST_NODE picks the node binary (default: node on the PATH).
func TestRealHost(t *testing.T) {
	host := os.Getenv("TELETYPE_TEST_HARNESS_HOST")
	if host == "" {
		t.Skip("set TELETYPE_TEST_HARNESS_HOST to harness-host's main.ts")
	}
	node := os.Getenv("TELETYPE_TEST_NODE")
	if node == "" {
		node = "node"
	}
	cmd := []string{node, host}
	missing := "/nonexistent/claude"
	if v := os.Getenv("TELETYPE_TEST_MISSING_CLI"); v != "" {
		missing = v
	}
	h := &harness.Host{Command: cmd, CLIs: map[string]string{harness.ClaudeCode: missing}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := h.Run(ctx, harness.Start{Harness: harness.ClaudeCode, Prompt: "hi", WorkDir: os.TempDir()}, harness.Handler{
		Permission: func(context.Context, harness.Message) (bool, string) { return false, "no" },
	})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

package harness_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness/harnesstest"
)

func TestParse(t *testing.T) {
	for _, c := range []struct {
		model, name, sub string
		ok               bool
	}{
		{"claude-code", "claude-code", "", true},
		{"claude-code:opus", "claude-code", "opus", true},
		{"codex:gpt-5", "codex", "gpt-5", true},
		{"anthropic:claude-opus-5-5", "", "", false},
		{"claude-codex", "", "", false},
	} {
		name, sub, ok := harness.Parse(c.model)
		if name != c.name || sub != c.sub || ok != c.ok {
			t.Errorf("Parse(%q) = %q %q %v", c.model, name, sub, ok)
		}
	}
}

func TestRun(t *testing.T) {
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		c.Send(harness.Message{Type: "ready", Session: "cc-1", Model: "claude-test"})
		c.Send(harness.Message{Type: "text_delta", Text: "Look"})
		// Two calls in parallel: both are decided, independently.
		var wg sync.WaitGroup
		var ls, rm harness.Decision
		wg.Add(2)
		go func() { defer wg.Done(); ls, _ = c.Ask("t1", "Bash", `{"command":"ls"}`) }()
		go func() { defer wg.Done(); rm, _ = c.Ask("t2", "Bash", `{"command":"rm -rf /"}`) }()
		wg.Wait()
		if !ls.Allow || rm.Allow || rm.Message != "no" {
			c.Send(harness.Message{Type: "error", Text: "bad decisions"})
			return
		}
		c.Send(harness.Message{Type: "tool_result", ID: "t1", Text: "a b"})
		c.Send(harness.Message{Type: "assistant", Text: "Looked: " + s.Prompt})
		c.Finish("Looked: " + s.Prompt)
	}}
	h := fake.Host()
	var msgs []string
	res, err := h.Run(context.Background(), harness.Start{Harness: harness.ClaudeCode, Prompt: "hi", WorkDir: "/tmp"}, harness.Handler{
		OnMessage: func(m harness.Message) { msgs = append(msgs, m.Type) },
		Permission: func(ctx context.Context, m harness.Message) (bool, string) {
			if strings.Contains(string(m.Input), "rm") {
				return false, "no"
			}
			return true, ""
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Looked: hi" || res.Usage.InputTokens != 10 {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Equal(msgs, []string{"ready", "text_delta", "tool_result", "assistant"}) {
		t.Fatalf("messages = %v", msgs)
	}
	if s := fake.Starts()[0]; s.Type != "start" || s.Executable != "/usr/local/bin/claude" {
		t.Fatalf("start = %+v", s)
	}
}

func TestRunInterrupt(t *testing.T) {
	stopped := make(chan struct{})
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		defer close(stopped)
		if _, ok := c.Ask("t1", "Bash", `{"command":"sleep 100"}`); ok {
			// The runtime denies calls once the turn is cancelled; the host then
			// gets the interrupt.
			<-c.Interrupted()
		}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan struct{})
	go func() { <-asked; cancel() }()
	_, err := fake.Host().Run(ctx, harness.Start{Harness: harness.ClaudeCode}, harness.Handler{
		Permission: func(ctx context.Context, m harness.Message) (bool, string) {
			close(asked)
			<-ctx.Done()
			return false, "cancelled"
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the host didn't stop")
	}
}

func TestRunFailures(t *testing.T) {
	h := (&harnesstest.Fake{Script: func(harness.Start, *harnesstest.Conn) {}}).Host()
	if _, err := h.Run(context.Background(), harness.Start{Harness: harness.ClaudeCode}, harness.Handler{}); !errors.Is(err, harness.ErrNoResult) {
		t.Fatalf("no result: %v", err)
	}
	h = (&harnesstest.Fake{Script: func(_ harness.Start, c *harnesstest.Conn) {
		c.Send(harness.Message{Type: "error", Text: "claude: not logged in"})
	}}).Host()
	if _, err := h.Run(context.Background(), harness.Start{Harness: harness.ClaudeCode}, harness.Handler{}); err == nil || err.Error() != "claude: not logged in" {
		t.Fatalf("error: %v", err)
	}
	delete(h.CLIs, harness.Codex)
	if _, err := h.Run(context.Background(), harness.Start{Harness: harness.Codex}, harness.Handler{}); !errors.Is(err, harness.ErrUnavailable) {
		t.Fatalf("codex: %v", err)
	}
}

func TestStatus(t *testing.T) {
	var checks []harness.Start
	var mu sync.Mutex
	fake := &harnesstest.Fake{Script: func(s harness.Start, c *harnesstest.Conn) {
		mu.Lock()
		checks = append(checks, s)
		mu.Unlock()
		switch s.Harness {
		case harness.ClaudeCode:
			c.Send(harness.Message{Type: "status", SignedIn: true, Account: "Claude Max", Version: "2.1.335"})
		case harness.Codex:
			c.Send(harness.Message{Type: "status", Text: "Codex isn't signed in. To sign in, run `codex login`."})
		}
	}}
	h := fake.Host()
	h.Auth = harness.AuthAPIKey
	ctx := context.Background()
	if st := h.Status(ctx, harness.ClaudeCode); !st.SignedIn || st.Account != "Claude Max" || st.Version != "2.1.335" || st.CLI != "/usr/local/bin/claude" || st.Problem != "" {
		t.Fatalf("claude status = %+v", st)
	}
	if st := h.Status(ctx, harness.Codex); st.SignedIn || !strings.Contains(st.Problem, "codex login") {
		t.Fatalf("codex status = %+v", st)
	}
	// Answers are reused for a while.
	h.Status(ctx, harness.ClaudeCode)
	if len(checks) != 2 || checks[0].Type != "status" || checks[0].Executable != "/usr/local/bin/claude" || checks[0].Auth != harness.AuthAPIKey {
		t.Fatalf("checks = %+v", checks)
	}
	h2 := (&harnesstest.Fake{Script: func(harness.Start, *harnesstest.Conn) {}}).Host()
	delete(h2.CLIs, harness.Codex)
	if st := h2.Status(ctx, harness.Codex); st.CLI != "" || !strings.Contains(st.Problem, "isn't installed") {
		t.Fatalf("missing codex = %+v", st)
	}
	if st := h2.Status(ctx, harness.ClaudeCode); st.SignedIn || st.Problem != "harness-host stopped without answering" {
		t.Fatalf("silent host = %+v", st)
	}
}

func TestDetect(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "main.ts")
	cli := filepath.Join(dir, "claude")
	for _, p := range []string{host, cli} {
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if h := harness.Detect(filepath.Join(dir, "missing.ts"), map[string]string{harness.ClaudeCode: cli}, nil); h != nil {
		t.Fatalf("detected a missing host: %+v", h)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node isn't installed")
	}
	h := harness.Detect(host, map[string]string{harness.ClaudeCode: cli}, nil)
	if h == nil || !strings.HasSuffix(h.Command[1], "main.ts") || !h.Has(harness.ClaudeCode) {
		t.Fatalf("host = %+v", h)
	}
	if caps := h.Capabilities(); !slices.Contains(caps, "harness:claude-code") {
		t.Fatalf("capabilities = %v", caps)
	}
	codex := filepath.Join(dir, "codex")
	if err := os.WriteFile(codex, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	h = harness.Detect(host, map[string]string{harness.Codex: codex}, nil)
	if h == nil || h.CLIs[harness.Codex] != codex {
		t.Fatalf("codex host = %+v", h)
	}
}

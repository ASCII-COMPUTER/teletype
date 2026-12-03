package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

func newEnv(t *testing.T) *Env {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &Env{WorkDir: t.TempDir(), Store: store}
}

func run(t *testing.T, env *Env, name, input string) (string, error) {
	t.Helper()
	tool, ok := Default().Get(name)
	if !ok {
		t.Fatalf("no tool %s", name)
	}
	if err := tool.Validate(json.RawMessage(input)); err != nil {
		return "", err
	}
	return tool.Run(context.Background(), env, json.RawMessage(input))
}

func TestValidate(t *testing.T) {
	tool, _ := Default().Get("fs_read")
	for input, ok := range map[string]bool{
		`{"path":"a"}`:                true,
		`{"path":"a","limit":10}`:     true,
		`{}`:                          false, // missing path
		`{"path":7}`:                  false,
		`{"path":"a","limit":1.5}`:    false,
		`{"path":"a","limit":"10"}`:   false,
		`[]`:                          false,
		`{"path":"a"`:                 false,
		`{"path":"a","extra":"fine"}`: true,
	} {
		err := tool.Validate(json.RawMessage(input))
		if (err == nil) != ok {
			t.Errorf("Validate(%s) = %v, want ok=%v", input, err, ok)
		}
		if err != nil && !errors.Is(err, ErrInvalidInput) {
			t.Errorf("Validate(%s) error isn't ErrInvalidInput: %v", input, err)
		}
	}
}

func TestFiles(t *testing.T) {
	env := newEnv(t)
	if _, err := run(t, env, "fs_write", `{"path":"sub/a.txt","content":"one\ntwo\nthree\ntwo\n"}`); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, env, "fs_read", `{"path":"sub/a.txt","offset":2,"limit":2}`)
	if err != nil || !strings.Contains(out, "2\ttwo") || !strings.Contains(out, "3\tthree") || strings.Contains(out, "one") {
		t.Fatalf("fs_read = %q, %v", out, err)
	}
	if _, err := run(t, env, "fs_edit", `{"path":"sub/a.txt","old_text":"two","new_text":"2"}`); err == nil || !strings.Contains(err.Error(), "2 times") {
		t.Fatalf("ambiguous edit: %v", err)
	}
	if _, err := run(t, env, "fs_edit", `{"path":"sub/a.txt","old_text":"three\ntwo","new_text":"3\n2"}`); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(env.WorkDir, "sub", "a.txt"))
	if string(data) != "one\ntwo\n3\n2\n" {
		t.Fatalf("file = %q", data)
	}
	out, err = run(t, env, "fs_list", `{"path":"sub"}`)
	if err != nil || !strings.Contains(out, "a.txt") {
		t.Fatalf("fs_list = %q, %v", out, err)
	}
	os.WriteFile(filepath.Join(env.WorkDir, "bin"), []byte{0xff, 0xfe, 0x00, 0x01}, 0o644)
	if _, err := run(t, env, "fs_read", `{"path":"bin"}`); err == nil {
		t.Fatal("read a binary file")
	}
}

func TestShell(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	env := newEnv(t)
	out, err := run(t, env, "shell", `{"command":"echo hello; pwd"}`)
	if err != nil || !strings.Contains(out, "hello") || !strings.Contains(out, env.WorkDir) || !strings.Contains(out, "[exit code 0]") {
		t.Fatalf("shell = %q, %v", out, err)
	}
	out, err = run(t, env, "shell", `{"command":"echo oops >&2; exit 3"}`)
	if err != nil || !strings.Contains(out, "oops") || !strings.Contains(out, "[exit code 3]") {
		t.Fatalf("failing command = %q, %v", out, err)
	}
	if _, err := run(t, env, "shell", `{"command":"sleep 5","timeout_seconds":1}`); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}
}

func TestKnowledge(t *testing.T) {
	env := newEnv(t)
	appended := 0
	env.OnAppend = func() { appended++ }
	if _, err := run(t, env, "kb_record", `{"kind":"service.deployed","data":{"service":"api","host":"server","via":"docker compose"}}`); err != nil {
		t.Fatal(err)
	}
	run(t, env, "kb_record", `{"kind":"host.info","data":{"host":"server","os":"debian"}}`)
	if appended != 2 {
		t.Fatalf("OnAppend called %d times", appended)
	}
	for _, bad := range []string{
		`{"kind":"network.member.added","data":{}}`,
		`{"kind":"agent.tool_call","data":{}}`,
		`{"kind":"Bad Kind","data":{}}`,
		`{"kind":"x","data":"not an object"}`,
	} {
		if _, err := run(t, env, "kb_record", bad); err == nil {
			t.Errorf("kb_record accepted %s", bad)
		}
	}

	out, err := run(t, env, "kb_search", `{"query":"DOCKER api"}`)
	if err != nil || !strings.Contains(out, "1 entries") || !strings.Contains(out, "docker compose") {
		t.Fatalf("search = %q, %v", out, err)
	}
	out, _ = run(t, env, "kb_search", `{"query":"server","kind":"host."}`)
	if !strings.Contains(out, "debian") || strings.Contains(out, "docker") {
		t.Fatalf("kind prefix search = %q", out)
	}
	out, _ = run(t, env, "kb_search", `{"query":"100%_"}`)
	if !strings.Contains(out, "No matching") {
		t.Fatalf("wildcards weren't escaped: %q", out)
	}
}

func TestFilterAndMatch(t *testing.T) {
	s := Default().Filter([]string{"fs_*", "kb_search"})
	if got := strings.Join(s.Names(), ","); got != "fs_edit,fs_list,fs_read,fs_write,kb_search" {
		t.Fatalf("filtered = %s", got)
	}
	if !Match("*", "shell") || Match("fs", "fs_read") || !Match("fs_read", "fs_read") {
		t.Fatal("Match")
	}
}

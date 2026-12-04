// Package harness runs agent turns on external harnesses (Claude Code and Codex)
// through harness-host, a small TypeScript program that wraps each harness's CLI: the
// Agent SDK for Claude Code, `codex app-server` for Codex. The harness is the user's
// own: harness-host drives the CLI they installed and signed in to, so a Claude or
// ChatGPT subscription works, and TELETYPE never handles its credentials.
//
// The runtime starts one harness-host process per turn and talks JSON lines over its
// stdin and stdout:
//
//	runtime -> host: {"type":"start",...}, then {"type":"decision",...} per permission
//	                 request, and {"type":"interrupt"} to stop the turn
//	host -> runtime: {"type":"ready"}, text and thinking (deltas and whole blocks),
//	                 {"type":"permission"} before a tool call, {"type":"tool_use"} for
//	                 one the harness made without asking, {"type":"tool_result"}, and
//	                 finally {"type":"result"} (or {"type":"error"})
//
// A sign-in check is one {"type":"status"} line each way.
//
// Every tool call the harness would ask about waits for a decision, so the node's
// policy and the user's approvals cover the harness's own tools too. The harnesses run
// so that they ask about anything that changes the machine; what they run without
// asking (Codex's known-safe read-only commands) is reported.
package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Harness names, as used in session models ("claude-code" or "claude-code:opus").
const (
	ClaudeCode = "claude-code"
	Codex      = "codex"
)

// Names lists the external harnesses TELETYPE knows.
var Names = []string{ClaudeCode, Codex}

// Auth modes: how a harness CLI signs in.
const (
	// AuthLogin uses the CLI's own sign-in (`claude` /login, `codex login`), which
	// can be a Claude or ChatGPT subscription. API-key variables are hidden from the CLI.
	AuthLogin = "login"
	// AuthAPIKey passes the daemon's ANTHROPIC_API_KEY or OPENAI_API_KEY through.
	AuthAPIKey = "api_key"
)

// clis are the commands each harness drives.
var clis = map[string]string{ClaudeCode: "claude", Codex: "codex"}

// Parse splits a session model into an external harness and the model it should use
// ("" for the harness's default). ok is false for other models.
func Parse(model string) (name, sub string, ok bool) {
	for _, n := range Names {
		if model == n {
			return n, "", true
		}
		if rest, found := strings.CutPrefix(model, n+":"); found {
			return n, rest, true
		}
	}
	return "", "", false
}

// Capability is the node capability saying a harness can run there.
func Capability(name string) string { return "harness:" + name }

// Start begins a turn.
type Start struct {
	Type    string `json:"type"` // "start"
	Harness string `json:"harness"`
	Prompt  string `json:"prompt"`
	// Model is the harness's model ("" for its default).
	Model   string `json:"model,omitempty"`
	WorkDir string `json:"cwd"`
	// Resume continues the harness's own session from an earlier turn.
	Resume string `json:"resume,omitempty"`
	// System is appended to the harness's own system prompt.
	System string `json:"system,omitempty"`
	// Executable is the harness CLI to drive.
	Executable string `json:"executable,omitempty"`
	// MCP is TELETYPE's bridge, for the knowledge base, memory and delegation.
	MCP *MCPServer `json:"mcp,omitempty"`
	// Disallowed tools are removed from the harness.
	Disallowed []string `json:"disallowed_tools,omitempty"`
	// Auth is AuthLogin or AuthAPIKey.
	Auth string `json:"auth,omitempty"`
}

// MCPServer is an MCP server for the harness to connect to.
type MCPServer struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Token string `json:"token"`
}

// Message is one line from harness-host.
type Message struct {
	// Type is ready, text_delta, thinking_delta, assistant, thinking, permission,
	// tool_use, tool_result, result, status or error.
	Type string `json:"type"`
	// Session (ready) is the harness's own session ID, for resuming.
	Session string `json:"session,omitempty"`
	// Model (ready, result) is the model answering.
	Model string `json:"model,omitempty"`
	// Version (ready) is the harness's version.
	Version string `json:"version,omitempty"`
	// Auth (ready) says what the harness is signed in with, e.g. "Claude Max",
	// "ChatGPT Plus" or "API key".
	Auth string `json:"auth,omitempty"`
	// Text is the message's text; on tool_use, why the harness didn't ask.
	Text string `json:"text,omitempty"`
	// ID, Tool and Input describe a tool call (permission, tool_use; ID also on
	// tool_result).
	ID      string          `json:"id,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
	// Stop, Usage and CostUSD describe a finished turn (result).
	Stop    string  `json:"stop,omitempty"`
	Usage   *Usage  `json:"usage,omitempty"`
	CostUSD float64 `json:"cost_usd,omitempty"`
	// SignedIn and Account answer a status check.
	SignedIn bool   `json:"signed_in,omitempty"`
	Account  string `json:"account,omitempty"`
}

// Usage counts a turn's tokens.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
}

// Decision answers a permission request.
type Decision struct {
	Type    string `json:"type"` // "decision"
	ID      string `json:"id"`
	Allow   bool   `json:"allow"`
	Message string `json:"message,omitempty"`
}

// Handler receives a turn's messages.
type Handler struct {
	// OnMessage gets every message but permission requests, in order.
	OnMessage func(Message)
	// Permission decides a tool call. Calls made in parallel are decided concurrently;
	// ctx ends when the turn does. message explains a denial to the harness's model.
	Permission func(ctx context.Context, m Message) (allow bool, message string)
}

// Proc is a running harness-host.
type Proc struct {
	In   io.WriteCloser
	Out  io.Reader
	Wait func() error
	Kill func()
}

// Host runs turns through harness-host.
type Host struct {
	// Command runs harness-host: the program and its arguments.
	Command []string
	// CLIs maps each available harness to the CLI it drives.
	CLIs map[string]string
	Log  *slog.Logger
	// Spawn starts harness-host; tests replace it. The default runs Command.
	Spawn func() (*Proc, error)
	// Grace is how long an interrupted turn gets to stop before the host is killed
	// (default 5s).
	Grace time.Duration
	// Auth is how the harness CLIs sign in: AuthLogin (the default) or AuthAPIKey.
	Auth string

	statusMu sync.Mutex
	statuses map[string]cachedStatus
}

type cachedStatus struct {
	s  Status
	at time.Time
}

// Errors.
var (
	ErrUnavailable = errors.New("harness isn't available on this node")
	ErrNoResult    = errors.New("the harness stopped without finishing the turn")
)

// Has reports whether a harness can run here.
func (h *Host) Has(name string) bool {
	if h == nil {
		return false
	}
	_, ok := h.CLIs[name]
	return ok
}

// Capabilities are the node capabilities for the harnesses available here.
func (h *Host) Capabilities() []string {
	if h == nil {
		return nil
	}
	var out []string
	for _, n := range Names {
		if h.Has(n) {
			out = append(out, Capability(n))
		}
	}
	return out
}

// Detect finds harness-host and the harness CLIs it can drive. hostPath (from config
// or TELETYPE_HARNESS_HOST) overrides looking for teletype-harness-host on the PATH
// and next to this executable; a .ts or .js path runs with node. cliPaths override
// finding each CLI on the PATH. It returns nil if harness-host or every CLI is
// missing.
func Detect(hostPath string, cliPaths map[string]string, log *slog.Logger) *Host {
	if log == nil {
		log = slog.Default()
	}
	cmd := hostCommand(hostPath)
	if cmd == nil {
		return nil
	}
	if cmd[0] == "" {
		log.Warn("Claude Code and Codex sessions need Node.js on the PATH; install it and restart the node", "harness_host", cmd[1])
		return nil
	}
	h := &Host{Command: cmd, CLIs: map[string]string{}, Log: log}
	for _, n := range Names {
		p := cliPaths[n]
		if p == "" {
			p, _ = exec.LookPath(clis[n])
		}
		if p != "" {
			h.CLIs[n] = p
		}
	}
	if len(h.CLIs) == 0 {
		return nil
	}
	return h
}

// hostCommand returns the command that runs harness-host, nil if there's none, or
// {"", script} for a script when node isn't installed.
func hostCommand(path string) []string {
	if path == "" {
		path = os.Getenv("TELETYPE_HARNESS_HOST")
	}
	if path == "" {
		if p, err := exec.LookPath("teletype-harness-host"); err == nil {
			path = p
		} else if exe, err := os.Executable(); err == nil {
			for _, name := range []string{"teletype-harness-host", "teletype-harness-host.exe", "teletype-harness-host.mjs"} {
				if p := filepath.Join(filepath.Dir(exe), name); fileExists(p) {
					path = p
					break
				}
			}
		}
	}
	if path == "" || !fileExists(path) {
		return nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".js", ".mjs":
		// Without node the script can't run: an empty command says so.
		node, _ := exec.LookPath("node")
		return []string{node, path}
	}
	return []string{path}
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func (h *Host) log() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}

func (h *Host) spawn() (*Proc, error) {
	if h.Spawn != nil {
		return h.Spawn()
	}
	cmd := exec.Command(h.Command[0], h.Command[1:]...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &logWriter{log: h.log()}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting harness-host: %w", err)
	}
	return &Proc{In: in, Out: out, Wait: cmd.Wait, Kill: func() { cmd.Process.Kill() }}, nil
}

// Run runs one turn and returns its result message. If ctx ends first, the turn is
// interrupted and ctx's error returned.
func (h *Host) Run(ctx context.Context, start Start, hd Handler) (Message, error) {
	if !h.Has(start.Harness) {
		return Message{}, fmt.Errorf("%s: %w", start.Harness, ErrUnavailable)
	}
	start.Type = "start"
	if start.Executable == "" {
		start.Executable = h.CLIs[start.Harness]
	}
	if start.Auth == "" {
		start.Auth = h.auth()
	}
	p, err := h.spawn()
	if err != nil {
		return Message{}, err
	}
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		p.In.Write(append(b, '\n'))
	}
	write(start)

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var pending sync.WaitGroup
	var result, failure *Message
	done := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(p.Out)
		sc.Buffer(make([]byte, 64<<10), 32<<20)
		for sc.Scan() {
			var m Message
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				h.log().Warn("harness-host sent a malformed line", "err", err)
				continue
			}
			switch m.Type {
			case "permission":
				pending.Add(1)
				go func() {
					defer pending.Done()
					allow, msg := hd.Permission(pctx, m)
					write(Decision{Type: "decision", ID: m.ID, Allow: allow, Message: msg})
				}()
			case "result":
				result = &m
			case "error":
				failure = &m
			default:
				if hd.OnMessage != nil {
					hd.OnMessage(m)
				}
			}
		}
		done <- sc.Err()
	}()

	select {
	case <-done:
	case <-ctx.Done():
		write(map[string]string{"type": "interrupt"})
		grace := h.Grace
		if grace == 0 {
			grace = 5 * time.Second
		}
		select {
		case <-done:
		case <-time.After(grace):
			p.Kill()
			<-done
		}
	}
	cancel()
	p.In.Close()
	pending.Wait()
	werr := p.Wait()
	switch {
	case ctx.Err() != nil:
		return Message{}, ctx.Err()
	case failure != nil:
		return Message{}, errors.New(failure.Text)
	case result != nil:
		return *result, nil
	case werr != nil:
		return Message{}, fmt.Errorf("%w (%v)", ErrNoResult, werr)
	}
	return Message{}, ErrNoResult
}

func (h *Host) auth() string {
	if h.Auth == "" {
		return AuthLogin
	}
	return h.Auth
}

// Status is a harness's state on this node.
type Status struct {
	Harness string
	// CLI is the harness CLI found here; "" if it isn't installed.
	CLI      string
	SignedIn bool
	// Account is what it's signed in with, e.g. "Claude Max" or "ChatGPT Plus".
	Account string
	Version string
	// Problem says why it can't run, and what to do about it.
	Problem string
}

// statusTTL is how long a sign-in check is reused; checking starts the CLI.
const statusTTL = time.Minute

// statusTimeout bounds one check: the CLI starting and reading its account.
const statusTimeout = 90 * time.Second

// Status checks whether a harness is installed and signed in, without sending
// anything to a model. Answers are reused for a minute.
func (h *Host) Status(ctx context.Context, name string) Status {
	st := Status{Harness: name}
	if !h.Has(name) {
		st.Problem = fmt.Sprintf("%s isn't installed on this node (or TELETYPE can't find it; set harness_clis)", clis[name])
		return st
	}
	st.CLI = h.CLIs[name]
	h.statusMu.Lock()
	c, ok := h.statuses[name]
	h.statusMu.Unlock()
	if ok && time.Since(c.at) < statusTTL {
		return c.s
	}
	m, err := h.check(ctx, name)
	switch {
	case err != nil:
		st.Problem = err.Error()
	default:
		st.SignedIn, st.Account, st.Version, st.Problem = m.SignedIn, m.Account, m.Version, m.Text
	}
	if ctx.Err() == nil {
		h.statusMu.Lock()
		if h.statuses == nil {
			h.statuses = map[string]cachedStatus{}
		}
		h.statuses[name] = cachedStatus{s: st, at: time.Now()}
		h.statusMu.Unlock()
	}
	return st
}

// check runs one status exchange with harness-host.
func (h *Host) check(ctx context.Context, name string) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	p, err := h.spawn()
	if err != nil {
		return Message{}, err
	}
	b, _ := json.Marshal(map[string]string{"type": "status", "harness": name, "executable": h.CLIs[name], "auth": h.auth()})
	p.In.Write(append(b, '\n'))
	got := make(chan Message, 1)
	go func() {
		defer close(got)
		sc := bufio.NewScanner(p.Out)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var m Message
			if json.Unmarshal(sc.Bytes(), &m) == nil && (m.Type == "status" || m.Type == "error") {
				got <- m
				return
			}
		}
	}()
	var m Message
	var ok bool
	select {
	case m, ok = <-got:
	case <-ctx.Done():
	}
	p.In.Close()
	if !ok {
		p.Kill()
	}
	p.Wait()
	switch {
	case ctx.Err() != nil && !ok:
		return Message{}, fmt.Errorf("checking %s took too long", name)
	case !ok:
		return Message{}, errors.New("harness-host stopped without answering")
	case m.Type == "error":
		return Message{}, errors.New(m.Text)
	}
	return m, nil
}

// logWriter logs harness-host's stderr line by line.
type logWriter struct {
	log *slog.Logger
	mu  sync.Mutex
	buf []byte
}

func (w *logWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			w.log.Info("harness-host", "line", line)
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.buf = w.buf[:0]
	}
	return len(b), nil
}

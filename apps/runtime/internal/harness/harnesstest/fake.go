// Package harnesstest provides a scripted harness-host for tests.
package harnesstest

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
)

// Fake stands in for harness-host: each turn, or sign-in check, runs Script
// in-process.
type Fake struct {
	// Script plays one turn (start.Type "start") or status check ("status"). When it
	// returns, the host exits.
	Script func(start harness.Start, c *Conn)

	mu     sync.Mutex
	starts []harness.Start
}

// Host returns a Host that runs turns on the fake, with Claude Code and Codex
// available.
func (f *Fake) Host() *harness.Host {
	return &harness.Host{
		CLIs:  map[string]string{harness.ClaudeCode: "/usr/local/bin/claude", harness.Codex: "/usr/local/bin/codex"},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Spawn: f.spawn,
		Grace: 2 * time.Second,
	}
}

// Starts returns the turns started so far.
func (f *Fake) Starts() []harness.Start {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]harness.Start(nil), f.starts...)
}

func (f *Fake) spawn() (*harness.Proc, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &Conn{out: outW, waiting: map[string]chan harness.Decision{}, interrupted: make(chan struct{})}
	started := make(chan harness.Start, 1)
	go c.read(inR, started)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer outW.Close()
		start, ok := <-started
		if !ok {
			return
		}
		f.mu.Lock()
		f.starts = append(f.starts, start)
		f.mu.Unlock()
		f.Script(start, c)
	}()
	return &harness.Proc{
		In:   inW,
		Out:  outR,
		Wait: func() error { <-done; return nil },
		Kill: func() {
			outW.CloseWithError(io.ErrClosedPipe)
			inR.CloseWithError(io.ErrClosedPipe)
		},
	}, nil
}

// Conn is a turn's connection to the runtime, from the host's side.
type Conn struct {
	out io.Writer

	mu          sync.Mutex
	waiting     map[string]chan harness.Decision
	interrupted chan struct{}
	once        sync.Once
}

func (c *Conn) read(r io.Reader, started chan<- harness.Start) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<22)
	first := true
	for sc.Scan() {
		if first {
			first = false
			var s harness.Start
			json.Unmarshal(sc.Bytes(), &s)
			started <- s
			continue
		}
		var d harness.Decision
		json.Unmarshal(sc.Bytes(), &d)
		switch d.Type {
		case "interrupt":
			c.once.Do(func() { close(c.interrupted) })
		case "decision":
			c.mu.Lock()
			ch := c.waiting[d.ID]
			delete(c.waiting, d.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- d
			}
		}
	}
	if first {
		close(started)
	}
	c.once.Do(func() { close(c.interrupted) })
}

// Send writes a message to the runtime.
func (c *Conn) Send(m harness.Message) {
	b, _ := json.Marshal(m)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out.Write(append(b, '\n'))
}

// Ask requests permission for a tool call and waits for the decision. ok is false if
// the turn was interrupted first.
func (c *Conn) Ask(id, tool, input string) (d harness.Decision, ok bool) {
	ch := make(chan harness.Decision, 1)
	c.mu.Lock()
	c.waiting[id] = ch
	c.mu.Unlock()
	c.Send(harness.Message{Type: "permission", ID: id, Tool: tool, Input: json.RawMessage(input)})
	select {
	case d := <-ch:
		return d, true
	case <-c.interrupted:
		return d, false
	}
}

// Interrupted is closed when the runtime interrupts the turn (or goes away).
func (c *Conn) Interrupted() <-chan struct{} { return c.interrupted }

// Finish ends the turn successfully with text as the harness's final answer.
func (c *Conn) Finish(text string) {
	c.Send(harness.Message{Type: "result", Text: text, Stop: "end_turn", Model: "claude-test",
		Usage: &harness.Usage{InputTokens: 10, OutputTokens: 5}})
}

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

const (
	defaultShellTimeout = 2 * time.Minute
	maxShellTimeout     = 30 * time.Minute
	maxShellOutput      = 64 << 10
)

// shellCommand builds the command that runs a shell snippet on this OS.
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}

func shellName() string {
	if runtime.GOOS == "windows" {
		return "PowerShell"
	}
	return "/bin/sh"
}

func shell() *Tool {
	return &Tool{
		Name: "shell",
		Description: "Run a command on this node with " + shellName() + ", in the working directory. " +
			"Returns combined stdout and stderr and the exit code. Not interactive: commands that wait for input fail.",
		Schema: schema(`{"type":"object","properties":{
			"command":{"type":"string","description":"The command line to run"},
			"timeout_seconds":{"type":"integer","description":"Kill the command after this many seconds (default 120, max 1800)"}},
			"required":["command"]}`),
		Run: func(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
			var in struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout_seconds"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", err
			}
			timeout := defaultShellTimeout
			if in.Timeout > 0 {
				timeout = min(time.Duration(in.Timeout)*time.Second, maxShellTimeout)
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			cmd := shellCommand(ctx, in.Command)
			cmd.Dir = env.WorkDir
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			cmd.WaitDelay = 5 * time.Second
			err := cmd.Run()
			result := truncate(out.String(), maxShellOutput)
			var exitErr *exec.ExitError
			switch {
			case ctx.Err() == context.DeadlineExceeded:
				return result, fmt.Errorf("timed out after %s", timeout)
			case errors.As(err, &exitErr):
				// A non-zero exit is a normal result the model should see, not a tool failure.
				return fmt.Sprintf("%s\n[exit code %d]", result, exitErr.ExitCode()), nil
			case err != nil:
				return result, err
			}
			return result + "\n[exit code 0]", nil
		},
	}
}

package update

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Checker looks for new releases in the background. When Apply is set (the node runs
// as a service and auto-update is on), it installs them and calls Restart.
type Checker struct {
	Client  *Client
	Current string
	// Dir is where the binaries are installed (default: next to the running binary).
	Dir string
	// Apply installs new releases by itself; otherwise the checker only reports them.
	Apply bool
	// Restart is called after a release was installed, to run the new binary.
	Restart func()
	Log     *slog.Logger

	First time.Duration // first check after start (default 1m)
	Every time.Duration // then this often (default 24h)

	mu     sync.Mutex
	latest string
}

// Available returns a newer release's version, or "" when this one is current.
func (c *Checker) Available() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if Newer(c.latest, c.Current) {
		return c.latest
	}
	return ""
}

func (c *Checker) log() *slog.Logger {
	if c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

// Run checks until ctx ends. Dev builds aren't checked.
func (c *Checker) Run(ctx context.Context) {
	if !IsRelease(c.Current) {
		return
	}
	first, every := c.First, c.Every
	if first == 0 {
		first = time.Minute
	}
	if every == 0 {
		every = 24 * time.Hour
	}
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if c.Check(ctx) {
			return
		}
		t.Reset(every)
	}
}

// Check looks once, and installs a newer release if Apply is set. It reports whether
// it installed one (and called Restart).
func (c *Checker) Check(ctx context.Context) bool {
	latest, err := c.Client.Latest(ctx)
	if err != nil {
		if !errors.Is(err, ErrNoRelease) && ctx.Err() == nil {
			c.log().Warn("update check failed", "err", err)
		}
		return false
	}
	c.mu.Lock()
	c.latest = latest
	c.mu.Unlock()
	if !Newer(latest, c.Current) {
		return false
	}
	if !c.Apply {
		c.log().Info("a new release is out; run `teletype update`", "version", latest, "current", c.Current)
		return false
	}
	dir := c.Dir
	if dir == "" {
		if dir, err = InstallDir(); err != nil {
			c.log().Warn("update: can't find the install directory", "err", err)
			return false
		}
	}
	c.log().Info("installing update", "version", latest, "current", c.Current, "dir", dir)
	files, err := c.Client.Fetch(ctx, latest)
	if err == nil {
		err = Install(dir, files)
	}
	if err != nil {
		c.log().Warn("update failed; run `teletype update` to retry", "version", latest, "err", err)
		return false
	}
	if c.Restart != nil {
		c.Restart()
	}
	return true
}

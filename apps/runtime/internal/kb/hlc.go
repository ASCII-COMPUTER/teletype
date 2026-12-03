package kb

import (
	"sync"
	"time"
)

// Hybrid logical clock timestamps pack 48 bits of unix milliseconds and a 16-bit
// counter into a uint64, so they sort by wall time but never go backwards and stay
// unique per node even when the wall clock stalls or jumps back.
const (
	hlcCounterBits = 16
	// maxForwardDrift bounds how far a remote timestamp may pull our clock ahead of
	// our wall clock. A peer with a wildly wrong clock can't drag everyone forward.
	maxForwardDrift = time.Minute
)

// Clock is a hybrid logical clock.
type Clock struct {
	mu   sync.Mutex
	last uint64
	now  func() time.Time
}

// NewClock returns a clock using the system time.
func NewClock() *Clock { return &Clock{now: time.Now} }

func physical(t time.Time) uint64 { return uint64(t.UnixMilli()) << hlcCounterBits }

// Now returns a timestamp greater than every timestamp previously returned or observed.
func (c *Clock) Now() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := physical(c.now()); p > c.last {
		c.last = p
	} else {
		c.last++
	}
	return c.last
}

// Observe merges a timestamp seen on an incoming entry so later local timestamps sort
// after it. Timestamps too far in the future are ignored for clock purposes.
func (c *Clock) Observe(ts uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ts > physical(c.now().Add(maxForwardDrift)) {
		return
	}
	if ts > c.last {
		c.last = ts
	}
}

// HLCTime extracts the wall-clock part of an HLC timestamp.
func HLCTime(ts uint64) time.Time {
	return time.UnixMilli(int64(ts >> hlcCounterBits))
}

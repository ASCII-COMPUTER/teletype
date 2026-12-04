package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// Registrar keeps the cloud's copy of the network's membership current: it sends the
// membership entries when they change, and at least once per Interval, which also
// tells the cloud this node still uses its relay seat.
type Registrar struct {
	Client *Client
	Store  *kb.Store
	Log    *slog.Logger
	// Interval is the longest time between registrations (default 24h).
	Interval time.Duration
	// CheckEvery is how often the entries are compared with the last ones sent (default
	// 5m), catching changes that arrive by sync.
	CheckEvery time.Duration
	// Debounce groups kicks that come close together (default 2s).
	Debounce time.Duration

	kick chan struct{}

	mu sync.Mutex
	// force asks the next pass to send even if nothing changed. It is separate from
	// digest so a Force during a registration in flight isn't undone when it finishes.
	force    bool
	digest   string
	at       time.Time
	lastErr  error
	noCloud  bool
	lastSeen *Registered
}

// NewRegistrar returns a registrar; call Run to start it.
func NewRegistrar(c *Client, store *kb.Store, log *slog.Logger) *Registrar {
	if log == nil {
		log = slog.Default()
	}
	return &Registrar{Client: c, Store: store, Log: log, kick: make(chan struct{}, 1)}
}

// Kick asks for a registration soon, if the entries changed. It never blocks.
func (r *Registrar) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Force asks for a registration soon even if nothing changed (e.g. the relay says the
// cloud doesn't know this node).
func (r *Registrar) Force() {
	r.mu.Lock()
	r.force = true
	r.mu.Unlock()
	r.Kick()
}

// Status reports the last registration: when it succeeded, what the cloud said, and
// the last error. noCloud means the relay has no cloud (a self-hosted relay).
func (r *Registrar) Status() (at time.Time, reg *Registered, err error, noCloud bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at, r.lastSeen, r.lastErr, r.noCloud
}

// Run registers until ctx ends.
func (r *Registrar) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	check := r.CheckEvery
	if check <= 0 {
		check = 5 * time.Minute
	}
	debounce := r.Debounce
	if debounce <= 0 {
		debounce = 2 * time.Second
	}
	retry := time.Minute
	timer := time.NewTimer(0) // register on start
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.kick:
			// Let a burst of writes settle, then go.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(debounce)
			continue
		case <-timer.C:
		}
		err := r.once(ctx, interval)
		switch {
		case err == nil:
			retry = time.Minute
			timer.Reset(check)
		case errors.Is(err, errNoCloud):
			timer.Reset(interval)
		default:
			if ctx.Err() != nil {
				return
			}
			r.Log.Warn("registering with the cloud", "err", err)
			timer.Reset(retry)
			retry = min(retry*2, time.Hour)
		}
	}
}

var errNoCloud = errors.New("the relay has no cloud")

// once registers if the entries changed or the last registration is older than
// interval.
func (r *Registrar) once(ctx context.Context, interval time.Duration) error {
	entries, err := MembershipEntries(ctx, r.Store)
	if err != nil {
		return err
	}
	digest := Digest(entries)
	r.mu.Lock()
	fresh := !r.force && r.digest == digest && time.Since(r.at) < interval
	forced := r.force
	r.force = false
	r.mu.Unlock()
	if fresh {
		return nil
	}
	reg, err := r.Client.Register(ctx, entries)
	r.mu.Lock()
	defer r.mu.Unlock()
	var ce *Error
	if errors.As(err, &ce) && ce.Status == http.StatusNotFound && ce.Code == "" {
		// A relay without the cloud answers 404 with no error code. Ask again only when
		// something changes, or after interval.
		r.noCloud, r.lastErr = true, nil
		r.digest, r.at = digest, time.Now()
		return errNoCloud
	}
	r.noCloud = false
	if err != nil {
		r.lastErr = err
		// Try again next time even if nothing changes.
		r.force = r.force || forced
		return err
	}
	r.digest, r.at, r.lastErr, r.lastSeen = digest, time.Now(), nil, reg
	r.Log.Debug("registered with the cloud", "members", reg.Members, "surfaces", reg.Surfaces, "rejected", reg.Rejected)
	return nil
}

// Digest identifies a set of entries, whatever their order.
func Digest(entries []*kb.Entry) string {
	hashes := make([]string, len(entries))
	for i, e := range entries {
		h := e.Hash()
		hashes[i] = string(h[:])
	}
	sort.Strings(hashes)
	sum := sha256.New()
	for _, h := range hashes {
		sum.Write([]byte(h))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

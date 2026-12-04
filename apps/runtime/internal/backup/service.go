package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

// KeyFile is where a node keeps the backup key (as its recovery code) in its data
// directory. Like the node key, it never goes in the KB.
const KeyFile = "backup.key"

// Errors from the service.
var (
	ErrNoRelay = errors.New("backups live on a hosted relay, and this node doesn't use one")
	ErrNoCloud = errors.New("this relay doesn't keep backups")
	ErrOff     = errors.New("backups are off on this node")
	ErrNoNet   = errors.New("this node isn't in a network yet")
)

// Service makes this node's automatic backups, and turns them on and off.
type Service struct {
	// KeyPath is the backup key's file (KeyFile in the data directory).
	KeyPath string
	Store   *kb.Store
	// NetworkID returns the current network, or "".
	NetworkID func() string
	// Cloud returns a client for the relay's control plane, or nil without a relay.
	Cloud func() *cloud.Client
	Log   *slog.Logger
	// Interval is the most time between backups when the KB changed (default 24h).
	Interval time.Duration
	// CheckEvery is how often to see whether one is due (default 1h).
	CheckEvery time.Duration
	// FirstCheck is when the first check runs after start (default 2m: the relay
	// connects first).
	FirstCheck time.Duration
	Now        func() time.Time

	kick chan struct{}
	run  sync.Mutex // one backup at a time

	mu      sync.Mutex
	lastErr error
	lastAt  time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// LoadKey returns this node's backup key, or nil if it has none.
func (s *Service) LoadKey() (*Key, error) {
	data, err := os.ReadFile(s.KeyPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k, err := ParseCode(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.KeyPath, err)
	}
	return &k, nil
}

func (s *Service) saveKey(k Key) error {
	if err := os.MkdirAll(filepath.Dir(s.KeyPath), 0o700); err != nil {
		return err
	}
	tmp := s.KeyPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(k.Code()+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.KeyPath)
}

func (s *Service) client() (*cloud.Client, error) {
	if s.NetworkID == nil || s.NetworkID() == "" {
		return nil, ErrNoNet
	}
	var c *cloud.Client
	if s.Cloud != nil {
		c = s.Cloud()
	}
	if c == nil {
		return nil, ErrNoRelay
	}
	return c, nil
}

// noCloud reports whether err means the relay has no control plane, or one without
// backups.
func noCloud(err error) bool {
	var ce *cloud.Error
	return errors.As(err, &ce) && ((ce.Status == http.StatusNotFound && ce.Code == "") || ce.Code == "no_backups_here")
}

// Status is the network's backups as this node sees them.
type Status struct {
	// Available: the relay keeps backups.
	Available bool
	// Cloud is the cloud's answer (nil when unavailable).
	Cloud *cloud.Backups
	// ThisNode: this node holds the network's current key and uploads.
	ThisNode bool
	// HasKey: this node holds a key (maybe one the network no longer uses).
	HasKey  bool
	LastErr error
	LastAt  time.Time
}

// Status asks the cloud about the network's backups.
func (s *Service) Status(ctx context.Context) (*Status, error) {
	st := &Status{}
	s.mu.Lock()
	st.LastErr, st.LastAt = s.lastErr, s.lastAt
	s.mu.Unlock()
	k, err := s.LoadKey()
	if err != nil {
		return nil, err
	}
	st.HasKey = k != nil
	c, err := s.client()
	if errors.Is(err, ErrNoRelay) || errors.Is(err, ErrNoNet) {
		return st, nil
	}
	b, err := c.Backups(ctx)
	if noCloud(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Available, st.Cloud = true, b
	st.ThisNode = k != nil && b.VaultID != "" && k.VaultID() == b.VaultID
	return st, nil
}

// Enable turns backups on. With an empty code it makes a new key and returns its
// recovery code (shown once; the cloud never has it). With a code, this node joins the
// backups that code opens. replace lets a new code replace the network's current one,
// deleting the backups made under it.
func (s *Service) Enable(ctx context.Context, code string, replace bool) (newCode string, err error) {
	c, err := s.client()
	if err != nil {
		return "", err
	}
	var k Key
	if code == "" {
		if k, err = NewKey(); err != nil {
			return "", err
		}
		newCode = k.Code()
	} else if k, err = ParseCode(code); err != nil {
		return "", err
	}
	if _, err := c.SetVault(ctx, k.VaultID(), k.AuthHash(), replace); err != nil {
		if noCloud(err) {
			return "", ErrNoCloud
		}
		return "", err
	}
	if err := s.saveKey(k); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.lastErr = nil
	s.mu.Unlock()
	s.Kick()
	return newCode, nil
}

// Disable turns backups off for the whole network, deleting them, and forgets the key.
func (s *Service) Disable(ctx context.Context) error {
	c, err := s.client()
	if err != nil {
		return err
	}
	if err := c.DeleteBackups(ctx); err != nil {
		if noCloud(err) {
			return ErrNoCloud
		}
		return err
	}
	if err := os.Remove(s.KeyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// BackUpNow backs up now, unless the KB is unchanged since the last backup (then it returns
// that one).
func (s *Service) BackUpNow(ctx context.Context) (*cloud.BackupInfo, error) {
	return s.backup(ctx, true)
}

// backup takes and uploads a snapshot. Unless forced, it only does so when the newest
// backup is older than Interval and the KB changed since. It returns what's newest.
func (s *Service) backup(ctx context.Context, force bool) (*cloud.BackupInfo, error) {
	s.run.Lock()
	defer s.run.Unlock()
	k, err := s.LoadKey()
	if err != nil {
		return nil, err
	}
	if k == nil {
		return nil, ErrOff
	}
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	list, err := c.Backups(ctx)
	if noCloud(err) {
		return nil, ErrNoCloud
	}
	if err != nil {
		return nil, err
	}
	if list.VaultID != k.VaultID() {
		if list.VaultID == "" {
			return nil, errors.New("backups were turned off for the network; turn them on again to resume")
		}
		return nil, errors.New("the network's backups use another recovery code now; run `teletype backup enable --code CODE` with it")
	}
	now := s.now()
	snap, err := Take(ctx, s.Store, s.NetworkID(), now)
	if err != nil {
		return nil, err
	}
	if len(list.Backups) > 0 {
		newest := list.Backups[0]
		if newest.Digest == snap.Digest {
			return &newest, nil // nothing new
		}
		if !force && now.Sub(time.Unix(newest.CreatedAt, 0)) < s.interval() {
			return &newest, nil
		}
	}
	sealed, err := k.Seal(snap.Plain)
	if err != nil {
		return nil, err
	}
	if list.MaxBytes > 0 && int64(len(sealed)) > list.MaxBytes {
		return nil, fmt.Errorf("the knowledge base is too large to back up here (%d MB; the relay takes %d MB)", len(sealed)/1e6, list.MaxBytes/1e6)
	}
	info, err := c.UploadBackup(ctx, cloud.BackupMeta{VaultID: k.VaultID(), Entries: snap.Entries, Digest: snap.Digest}, sealed)
	if err != nil {
		return nil, err
	}
	s.log().Info("backed up the knowledge base", "entries", snap.Entries, "bytes", info.Size)
	return info, nil
}

func (s *Service) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return 24 * time.Hour
}

// Kick asks for a backup check soon. It never blocks.
func (s *Service) Kick() {
	s.mu.Lock()
	if s.kick == nil {
		s.kick = make(chan struct{}, 1)
	}
	kick := s.kick
	s.mu.Unlock()
	select {
	case kick <- struct{}{}:
	default:
	}
}

// Run backs up when due until ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	if s.kick == nil {
		s.kick = make(chan struct{}, 1)
	}
	kick := s.kick
	s.mu.Unlock()
	every := s.CheckEvery
	if every <= 0 {
		every = time.Hour
	}
	first := s.FirstCheck
	if first <= 0 {
		first = 2 * time.Minute
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-timer.C:
		}
		_, err := s.backup(ctx, false)
		if ctx.Err() != nil {
			return
		}
		quiet := errors.Is(err, ErrOff) || errors.Is(err, ErrNoRelay) || errors.Is(err, ErrNoNet) || errors.Is(err, ErrNoCloud)
		s.mu.Lock()
		changed := (err == nil) != (s.lastErr == nil) || (err != nil && s.lastErr != nil && err.Error() != s.lastErr.Error())
		if quiet {
			s.lastErr = nil
		} else {
			s.lastErr = err
		}
		if err == nil {
			s.lastAt = s.now()
		}
		s.mu.Unlock()
		if err != nil && !quiet && changed {
			s.log().Warn("backing up the knowledge base", "err", err)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(every)
	}
}

// RestoreResult is what a restore did.
type RestoreResult struct {
	Snapshots int
	// Entries is how many entries the newest snapshot holds; New, how many entries (from
	// all snapshots) this node didn't have.
	Entries   int64
	New       int64
	Skipped   int64
	NetworkID string
}

// ErrOtherNetwork means the backups belong to a network other than this node's.
var ErrOtherNetwork = errors.New("those backups are of another network than this node's; restore on a node that isn't in a network")

// MaxDownload caps one backup's size on download.
const MaxDownload = 64 << 20

// Restore reads every backup the code opens on the relay and adds their entries to the
// store: the union of all of them, so a snapshot from a node that was behind loses
// nothing. networkID is this node's network ("" if none); backups of another network
// are refused.
func Restore(ctx context.Context, store *kb.Store, relayURL, code, networkID string) (*RestoreResult, error) {
	k, err := ParseCode(code)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(relayURL) == "" {
		return nil, errors.New("which relay has the backups? (pass its URL)")
	}
	vc := &cloud.VaultClient{Base: relayURL, VaultID: k.VaultID(), Token: k.Token()}
	list, err := vc.List(ctx)
	var ce *cloud.Error
	if errors.As(err, &ce) && (ce.Code == "no_backups" || (ce.Status == http.StatusNotFound && ce.Code == "")) {
		return nil, errors.New("there are no backups for this recovery code on that relay")
	}
	if noCloud(err) {
		return nil, ErrNoCloud
	}
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("there are no backups for this recovery code yet")
	}
	res := &RestoreResult{}
	for i, b := range list {
		sealed, err := vc.Download(ctx, b.Name, MaxDownload)
		if err != nil {
			return res, fmt.Errorf("downloading backup %s: %w", b.Name, err)
		}
		plain, err := k.Open(sealed)
		if err != nil {
			return res, err
		}
		snap, err := Read(plain)
		if err != nil {
			return res, err
		}
		if networkID != "" && snap.GetNetworkId() != networkID {
			return res, ErrOtherNetwork
		}
		got, err := Ingest(ctx, store, snap)
		if err != nil {
			return res, err
		}
		if i == 0 {
			res.Entries, res.NetworkID = got.Entries, snap.GetNetworkId()
		}
		res.Snapshots++
		res.New += got.New
		res.Skipped += got.Skipped
	}
	return res, nil
}

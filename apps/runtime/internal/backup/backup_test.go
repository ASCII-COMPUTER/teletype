package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
)

func ident(t *testing.T, b byte) *identity.Identity {
	t.Helper()
	id, err := identity.FromSeed(bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newStore(t *testing.T, id *identity.Identity) *kb.Store {
	t.Helper()
	s, err := kb.Open(filepath.Join(t.TempDir(), "kb.db"), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCode(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	code := k.Code()
	if !strings.HasPrefix(code, CodePrefix) || len(code) != len(CodePrefix)+55+10 {
		t.Fatalf("code %q", code)
	}
	for _, variant := range []string{code, strings.ToUpper(code), strings.ReplaceAll(code, "-", " "), "  " + strings.TrimPrefix(code, CodePrefix) + "\n"} {
		got, err := ParseCode(variant)
		if err != nil || got != k {
			t.Errorf("ParseCode(%q) = %v", variant, err)
		}
	}
	// One wrong character is caught.
	body := []byte(strings.TrimPrefix(code, CodePrefix))
	if body[3] == 'a' {
		body[3] = 'b'
	} else {
		body[3] = 'a'
	}
	if _, err := ParseCode(CodePrefix + string(body)); !errors.Is(err, ErrBadCode) {
		t.Errorf("typo accepted: %v", err)
	}
	if _, err := ParseCode("tt-backup-short"); !errors.Is(err, ErrBadCode) {
		t.Error("short code accepted")
	}

	// The derived values are distinct, stable, and the right shapes.
	if len(k.VaultID()) != 32 || k.VaultID() != k.VaultID() {
		t.Errorf("vault ID %q", k.VaultID())
	}
	sum := sha256.Sum256([]byte(k.Token()))
	if k.AuthHash() != hex.EncodeToString(sum[:]) || strings.Contains(k.Token(), k.VaultID()) {
		t.Error("auth hash isn't SHA-256 of the token")
	}
}

func TestSeal(t *testing.T) {
	k, _ := NewKey()
	other, _ := NewKey()
	plain := []byte("the knowledge base")
	sealed, err := k.Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("plaintext visible")
	}
	if got, err := k.Open(sealed); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Open = %q, %v", got, err)
	}
	again, _ := k.Seal(plain)
	if bytes.Equal(again, sealed) {
		t.Error("same nonce twice")
	}
	if _, err := other.Open(sealed); !errors.Is(err, ErrNotOurs) {
		t.Errorf("other key opened it: %v", err)
	}
	for _, at := range []int{0, 4, 7, len(sealed) - 1} {
		bad := bytes.Clone(sealed)
		bad[at] ^= 1
		if _, err := k.Open(bad); err == nil {
			t.Errorf("tampered byte %d accepted", at)
		}
	}
}

// fill writes some entries from a, and from b (synced into a's store).
func fill(t *testing.T, ctx context.Context, sa, sb *kb.Store) string {
	t.Helper()
	netID, err := network.Found(ctx, sa)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		sa.Append(ctx, "note", []byte(fmt.Sprintf(`{"text":"a %d"}`, i)))
		sb.Append(ctx, "note", []byte(fmt.Sprintf(`{"text":"b %d"}`, i)))
	}
	if _, err := kb.Sync(ctx, sa, sb); err != nil {
		t.Fatal(err)
	}
	return netID
}

func TestTakeAndIngest(t *testing.T) {
	ctx := context.Background()
	a, b, fresh := ident(t, 1), ident(t, 2), ident(t, 3)
	sa, sb, sf := newStore(t, a), newStore(t, b), newStore(t, fresh)
	netID := fill(t, ctx, sa, sb)

	snap, err := Take(ctx, sa, netID, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Entries != 11 {
		t.Fatalf("entries = %d, want 11", snap.Entries)
	}
	vv, _ := sa.VersionVector(ctx)
	if snap.Digest != VersionDigest(vv) {
		t.Error("digest isn't the version vector's")
	}
	read, err := Read(snap.Plain)
	if err != nil || read.GetNetworkId() != netID || read.GetNodeId() != a.ID().String() {
		t.Fatalf("Read = %v, %v", read, err)
	}

	got, err := Ingest(ctx, sf, read)
	if err != nil || got.New != 11 || got.Skipped != 0 {
		t.Fatalf("Ingest = %+v, %v", got, err)
	}
	n, _ := sf.Count(ctx)
	if n != 11 {
		t.Fatalf("restored %d entries", n)
	}
	// Again: nothing new.
	if got, err := Ingest(ctx, sf, read); err != nil || got.New != 0 {
		t.Fatalf("second Ingest = %+v, %v", got, err)
	}
	// Into a's own store: its own log is skipped, the rest are there already.
	if got, err := Ingest(ctx, sa, read); err != nil || got.New != 0 || got.Skipped != 0 {
		t.Fatalf("Ingest into the source = %+v, %v", got, err)
	}

	// A damaged entry ends its author's log there; the other log is unaffected.
	sf2 := newStore(t, ident(t, 4))
	read.Entries[1].Payload = []byte(`{"text":"forged"}`)
	got, err = Ingest(ctx, sf2, read)
	if err != nil {
		t.Fatal(err)
	}
	if got.New+got.Skipped != 11 || got.Skipped == 0 || got.New < 5 {
		t.Fatalf("Ingest with a forged entry = %+v", got)
	}
}

// fakeCloud is the backup part of apps/cloud, for one network (no signatures checked).
type fakeCloud struct {
	t        *testing.T
	mu       sync.Mutex
	vault    string
	authHash string
	objects  map[string][]byte
	rows     []cloud.BackupInfo
	now      int64
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	p := strings.TrimPrefix(r.URL.Path, cloud.PathPrefix)
	switch {
	case strings.HasPrefix(p, "vaults/"):
		parts := strings.Split(p, "/")
		sum := sha256.Sum256([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
		if parts[1] != f.vault || hex.EncodeToString(sum[:]) != f.authHash {
			reply(404, map[string]string{"code": "no_backups", "message": "no backups"})
			return
		}
		if len(parts) == 3 {
			reply(200, map[string]any{"backups": f.rows})
			return
		}
		w.Write(f.objects[parts[3]])
	case strings.HasSuffix(p, "/backups/vault") && r.Method == http.MethodPut:
		var in struct {
			VaultID, AuthHash string
			Replace           bool
		}
		json.NewDecoder(r.Body).Decode(&in)
		if f.vault != "" && f.vault != in.VaultID && !in.Replace {
			reply(409, map[string]string{"code": "vault_exists", "message": "already has backups"})
			return
		}
		if f.vault != in.VaultID {
			f.rows, f.objects = nil, map[string][]byte{}
		}
		f.vault, f.authHash = in.VaultID, in.AuthHash
		reply(200, map[string]bool{"replaced": false})
	case strings.HasSuffix(p, "/backups") && r.Method == http.MethodGet:
		reply(200, cloud.Backups{VaultID: f.vault, Backups: f.rows, Keep: 14, MaxBytes: 1 << 20})
	case strings.HasSuffix(p, "/backups") && r.Method == http.MethodDelete:
		f.vault, f.rows, f.objects = "", nil, map[string][]byte{}
		reply(200, map[string]any{})
	case strings.HasSuffix(p, "/backups") && r.Method == http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		n := binary.BigEndian.Uint32(body)
		var meta cloud.BackupMeta
		if err := json.Unmarshal(body[4:4+n], &meta); err != nil {
			f.t.Errorf("upload meta: %v", err)
		}
		if meta.VaultID != f.vault {
			reply(409, map[string]string{"code": "vault_mismatch", "message": "mismatch"})
			return
		}
		f.now++
		name := fmt.Sprintf("%012d-%08x", f.now, len(f.rows))
		f.objects[name] = body[4+n:]
		info := cloud.BackupInfo{Name: name, Size: int64(len(body) - 4 - int(n)), CreatedAt: f.now, Entries: meta.Entries, Digest: meta.Digest}
		f.rows = append([]cloud.BackupInfo{info}, f.rows...)
		reply(200, info)
	default:
		reply(404, map[string]string{"code": "not_found"})
	}
}

func TestServiceAndRestore(t *testing.T) {
	ctx := context.Background()
	a, b := ident(t, 1), ident(t, 2)
	sa, sb := newStore(t, a), newStore(t, b)
	netID := fill(t, ctx, sa, sb)
	fc := &fakeCloud{t: t, objects: map[string][]byte{}, now: 1_800_000_000}
	srv := httptest.NewServer(fc)
	defer srv.Close()

	clock := time.Unix(1_800_000_000, 0)
	svc := func(id *identity.Identity, store *kb.Store, dir string) *Service {
		return &Service{
			KeyPath:   filepath.Join(dir, KeyFile),
			Store:     store,
			NetworkID: func() string { return netID },
			Cloud:     func() *cloud.Client { return &cloud.Client{Base: srv.URL, NetworkID: netID, Identity: id} },
			Now:       func() time.Time { return clock },
		}
	}
	dirA := t.TempDir()
	A := svc(a, sa, dirA)

	if _, err := A.BackUpNow(ctx); !errors.Is(err, ErrOff) {
		t.Fatalf("Now before enabling = %v", err)
	}
	st, err := A.Status(ctx)
	if err != nil || !st.Available || st.Cloud.VaultID != "" || st.HasKey {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	code, err := A.Enable(ctx, "", false)
	if err != nil || !strings.HasPrefix(code, CodePrefix) {
		t.Fatalf("Enable = %q, %v", code, err)
	}
	k, err := A.LoadKey()
	if err != nil || k == nil || k.Code() != code {
		t.Fatalf("key on disk = %v, %v", k, err)
	}

	info, err := A.BackUpNow(ctx)
	if err != nil || info == nil || info.Entries != 11 {
		t.Fatalf("Now = %+v, %v", info, err)
	}
	if bytes.Contains(fc.objects[info.Name], []byte(`"text":"a 1"`)) {
		t.Fatal("the cloud got plaintext")
	}
	// Unchanged: no second upload, even when forced.
	if again, _ := A.BackUpNow(ctx); again.Name != info.Name || len(fc.rows) != 1 {
		t.Fatal("re-uploaded an unchanged knowledge base")
	}
	// Changed, but the last backup is recent: the automatic one waits.
	sa.Append(ctx, "note", []byte(`{"text":"later"}`))
	if got, _ := A.backup(ctx, false); got.Name != info.Name {
		t.Fatal("backed up before the interval")
	}
	clock = clock.Add(25 * time.Hour)
	fc.now += 25 * 3600
	got, err := A.backup(ctx, false)
	if err != nil || got.Name == info.Name || got.Entries != 12 {
		t.Fatalf("due backup = %+v, %v", got, err)
	}
	st, _ = A.Status(ctx)
	if !st.ThisNode || len(st.Cloud.Backups) != 2 {
		t.Fatalf("Status = %+v", st)
	}

	// Another member joins the backups with the code; a new code needs replace.
	B := svc(b, sb, t.TempDir())
	if _, err := B.Enable(ctx, "", false); err == nil {
		t.Fatal("a second code replaced the first without asking")
	}
	if _, err := B.Enable(ctx, code, false); err != nil {
		t.Fatal(err)
	}
	if st, _ := B.Status(ctx); !st.ThisNode {
		t.Fatal("B doesn't upload with the shared code")
	}

	// A restore on a new machine with the code alone: everything comes back.
	fresh := newStore(t, ident(t, 9))
	res, err := Restore(ctx, fresh, srv.URL+"/", code, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshots != 2 || res.Entries != 12 || res.New != 12 || res.NetworkID != netID {
		t.Fatalf("Restore = %+v", res)
	}
	n, _ := fresh.Count(ctx)
	if n != 12 {
		t.Fatalf("restored %d entries", n)
	}
	// The knowledge is there, by its original authors.
	notes, _ := fresh.List(ctx, kb.Filter{Kind: "note", Limit: 100})
	var texts []string
	for _, e := range notes {
		texts = append(texts, string(e.Payload))
	}
	sort.Strings(texts)
	if !strings.Contains(strings.Join(texts, ","), `"later"`) {
		t.Errorf("notes = %v", texts)
	}

	// Wrong code, and a node in another network, are refused.
	other, _ := NewKey()
	if _, err := Restore(ctx, newStore(t, ident(t, 8)), srv.URL, other.Code(), ""); err == nil || !strings.Contains(err.Error(), "no backups") {
		t.Errorf("wrong code: %v", err)
	}
	if _, err := Restore(ctx, newStore(t, ident(t, 7)), srv.URL, code, "someothernetwork"); !errors.Is(err, ErrOtherNetwork) {
		t.Errorf("other network: %v", err)
	}

	// Off for the network: the backups go, and A's next one says so.
	if err := B.Disable(ctx); err != nil {
		t.Fatal(err)
	}
	if k, _ := B.LoadKey(); k != nil {
		t.Error("B kept the key")
	}
	if _, err := A.BackUpNow(ctx); err == nil || !strings.Contains(err.Error(), "turned off") {
		t.Errorf("A after disable: %v", err)
	}
}

func TestServiceWithoutRelay(t *testing.T) {
	ctx := context.Background()
	s := &Service{KeyPath: filepath.Join(t.TempDir(), KeyFile), Store: newStore(t, ident(t, 1)),
		NetworkID: func() string { return "n1" }, Cloud: func() *cloud.Client { return nil }}
	if _, err := s.Enable(ctx, "", false); !errors.Is(err, ErrNoRelay) {
		t.Errorf("Enable = %v", err)
	}
	st, err := s.Status(ctx)
	if err != nil || st.Available {
		t.Errorf("Status = %+v, %v", st, err)
	}
	// A self-hosted relay: a plain 404.
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	s.Cloud = func() *cloud.Client { return &cloud.Client{Base: srv.URL, NetworkID: "n1", Identity: ident(t, 1)} }
	if _, err := s.Enable(ctx, "", false); !errors.Is(err, ErrNoCloud) {
		t.Errorf("Enable on a self-hosted relay = %v", err)
	}
	if st, err := s.Status(ctx); err != nil || st.Available {
		t.Errorf("Status on a self-hosted relay = %+v, %v", st, err)
	}
}

func TestRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := ident(t, 1), ident(t, 2)
	sa, sb := newStore(t, a), newStore(t, b)
	netID := fill(t, ctx, sa, sb)
	fc := &fakeCloud{t: t, objects: map[string][]byte{}, now: 1}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	s := &Service{
		KeyPath: filepath.Join(t.TempDir(), KeyFile), Store: sa, NetworkID: func() string { return netID },
		Cloud:      func() *cloud.Client { return &cloud.Client{Base: srv.URL, NetworkID: netID, Identity: a} },
		FirstCheck: time.Hour, CheckEvery: time.Hour,
	}
	go s.Run(ctx)
	if _, err := s.Enable(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	// Enabling kicks a first backup.
	deadline := time.Now().Add(5 * time.Second)
	for {
		fc.mu.Lock()
		n := len(fc.rows)
		fc.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no backup after enabling")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

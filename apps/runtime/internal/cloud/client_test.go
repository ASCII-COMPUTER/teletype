package cloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
)

// fakeCloud checks each request's signature the way apps/cloud does and records it.
type fakeCloud struct {
	t        *testing.T
	mu       sync.Mutex
	requests []string // "METHOD path"
	bodies   [][]byte
	handle   func(w http.ResponseWriter, r *http.Request, body []byte)
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	i := strings.Index(r.URL.Path, PathPrefix)
	if i < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	path := r.URL.Path[i:]
	node, err := identity.ParseNodeID(r.Header.Get("X-Teletype-Node"))
	sig, _ := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Teletype-Signature"))
	// A restore (under vaults/) has the recovery code's token, not a node signature.
	restore := strings.HasPrefix(path, PathPrefix+"vaults/")
	if !restore && (err != nil || !identity.Verify(node, []byte(RequestMessage(r.Method, path, r.Header.Get("X-Teletype-Timestamp"), body)), sig)) {
		f.t.Errorf("bad signature on %s %s", r.Method, path)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+path)
	f.bodies = append(f.bodies, body)
	f.mu.Unlock()
	f.handle(w, r, body)
}

func (f *fakeCloud) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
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

func TestClient(t *testing.T) {
	id := ident(t, 1)
	fc := &fakeCloud{t: t}
	fc.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/membership"):
			var in struct{ Entries []Entry }
			if err := json.Unmarshal(body, &in); err != nil || len(in.Entries) != 2 {
				t.Errorf("membership body %s", body)
			}
			writeJSON(w, 200, Registered{NetworkID: "n1", Members: 1, Accepted: 2})
		case r.Method == "GET":
			writeJSON(w, 200, map[string]any{
				"networkId": "n1", "plan": "free", "status": "active", "seatIdleDays": 30,
				"relayNodes": map[string]int{"free": 2, "paid": 0, "allowed": 2, "used": 1},
				"seats":      []map[string]any{{"node": id.ID().String(), "since": 10, "lastSeen": 20, "active": true}},
			})
		case r.Method == "DELETE":
			writeJSON(w, 403, map[string]string{"code": "not_a_member", "message": "only members may do that"})
		}
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()

	// The relay URL may have a path and a ws scheme; the API sits under it.
	c := &Client{Base: strings.Replace(srv.URL, "http", "ws", 1) + "/relay/", NetworkID: "n1", Identity: id}
	ctx := context.Background()

	store := newStore(t, id)
	if _, err := network.Found(ctx, store); err != nil {
		t.Fatal(err)
	}
	store.Append(ctx, "note", []byte(`{"text":"not sent"}`))
	store.Append(ctx, network.KindNodeProfile, []byte(`{"addrs":["10.0.0.1:7341"]}`))
	store.Append(ctx, "surface.paired", []byte(`{"surface":"00"}`))
	entries, err := MembershipEntries(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := c.Register(ctx, entries)
	if err != nil || reg.Members != 1 || reg.Accepted != 2 {
		t.Fatalf("Register = %+v, %v", reg, err)
	}
	if body := string(fc.bodies[0]); strings.Contains(body, "10.0.0.1") || strings.Contains(body, "not sent") {
		t.Errorf("sent more than membership: %s", body)
	}

	plan, err := c.Plan(ctx)
	if err != nil || plan.RelayNodes.Allowed != 2 || len(plan.Seats) != 1 || !plan.Seats[0].Active {
		t.Fatalf("Plan = %+v, %v", plan, err)
	}

	err = c.ReleaseSeat(ctx, "tt1x")
	var ce *Error
	if !errors.As(err, &ce) || ce.Status != 403 || ce.Code != "not_a_member" || err.Error() != "only members may do that" {
		t.Fatalf("ReleaseSeat = %v", err)
	}
	want := []string{"POST /v1/cloud/networks/n1/membership", "GET /v1/cloud/networks/n1", "DELETE /v1/cloud/networks/n1/seats/tt1x"}
	if strings.Join(fc.requests, ",") != strings.Join(want, ",") {
		t.Errorf("requests = %v", fc.requests)
	}

	if _, err := (&Client{Base: "ftp://x", Identity: id}).Plan(ctx); err == nil {
		t.Error("ftp relay accepted")
	}
}

func TestBilling(t *testing.T) {
	id := ident(t, 1)
	fc := &fakeCloud{t: t}
	subscribed := false
	fc.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/billing/upgrade"):
			var in struct{ Seats int }
			if err := json.Unmarshal(body, &in); err != nil || in.Seats != 3 {
				t.Errorf("upgrade body %s", body)
			}
			if subscribed {
				writeJSON(w, 200, map[string]any{"changed": true})
			} else {
				writeJSON(w, 200, map[string]any{"url": "https://pay.example/c/1"})
			}
		case strings.HasSuffix(r.URL.Path, "/billing/portal"):
			if !subscribed {
				writeJSON(w, 404, map[string]string{"code": "no_subscription", "message": "never paid"})
				return
			}
			if string(body) != `{"returnUrl":"https://back.example"}` {
				t.Errorf("portal body %s", body)
			}
			writeJSON(w, 200, map[string]any{"url": "https://pay.example/portal"})
		case r.Method == "GET":
			writeJSON(w, 200, map[string]any{"networkId": "n1", "billing": map[string]bool{"available": true, "subscribed": subscribed}})
		}
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	c := &Client{Base: srv.URL, NetworkID: "n1", Identity: id}
	ctx := context.Background()

	up, err := c.BuySeats(ctx, 3)
	if err != nil || up.URL != "https://pay.example/c/1" || up.Changed {
		t.Fatalf("BuySeats = %+v, %v", up, err)
	}
	_, err = c.BillingPortal(ctx, "https://back.example")
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "no_subscription" {
		t.Fatalf("BillingPortal before paying = %v", err)
	}
	subscribed = true
	if up, err = c.BuySeats(ctx, 3); err != nil || up.URL != "" || !up.Changed {
		t.Fatalf("BuySeats again = %+v, %v", up, err)
	}
	if u, err := c.BillingPortal(ctx, "https://back.example"); err != nil || u != "https://pay.example/portal" {
		t.Fatalf("BillingPortal = %q, %v", u, err)
	}
	plan, err := c.Plan(ctx)
	if err != nil || !plan.Billing.Available || !plan.Billing.Subscribed {
		t.Fatalf("Plan = %+v, %v", plan, err)
	}
}

// uploadVectorMeta is the upload header apps/cloud's backups.test.ts expects for the same
// metadata, byte for byte.
const uploadVectorMeta = `{"vaultId":"0123456789abcdef0123456789abcdef","entries":5,"digest":"cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}`

func TestBackupClient(t *testing.T) {
	id := ident(t, 1)
	fc := &fakeCloud{t: t}
	var uploaded []byte
	fc.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/backups/vault"):
			if string(body) != `{"authHash":"aa","replace":true,"vaultId":"v1"}` {
				t.Errorf("vault body %s", body)
			}
			writeJSON(w, 200, map[string]bool{"replaced": true})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/backups"):
			if r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("upload content type %q", r.Header.Get("Content-Type"))
			}
			uploaded = body
			writeJSON(w, 200, map[string]any{"name": "000000000001-00000000", "size": 3, "createdAt": 1})
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/networks/n1/backups"):
			writeJSON(w, 200, map[string]any{"vaultId": "v1", "keep": 14, "quotaBytes": 100, "maxBytes": 25, "usedBytes": 3,
				"backups": []map[string]any{{"name": "b1", "size": 3, "createdAt": 1, "node": "tt1x", "entries": 5, "digest": "dd"}}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/cloud/vaults/v1/backups"):
			if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Teletype-Node") != "" {
				t.Errorf("restore headers %v", r.Header)
			}
			if strings.HasSuffix(r.URL.Path, "/b1") {
				w.Write([]byte{9, 9, 9})
				return
			}
			writeJSON(w, 200, map[string]any{"backups": []map[string]any{{"name": "b1", "size": 3, "createdAt": 1, "entries": 5}}})
		default:
			writeJSON(w, 404, map[string]string{"code": "no_backups", "message": "no backups"})
		}
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	c := &Client{Base: srv.URL, NetworkID: "n1", Identity: id}
	ctx := context.Background()

	if replaced, err := c.SetVault(ctx, "v1", "aa", true); err != nil || !replaced {
		t.Fatalf("SetVault = %v, %v", replaced, err)
	}
	info, err := c.UploadBackup(ctx, BackupMeta{VaultID: "0123456789abcdef0123456789abcdef", Entries: 5, Digest: "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}, []byte{1, 2, 3})
	if err != nil || info.Name == "" {
		t.Fatalf("UploadBackup = %+v, %v", info, err)
	}
	want := append(append([]byte{0, 0, 0, byte(len(uploadVectorMeta))}, uploadVectorMeta...), 1, 2, 3)
	if !bytes.Equal(uploaded, want) {
		t.Errorf("upload body\n got %q\nwant %q", uploaded, want)
	}
	// The upload was signed over the whole body (the fake checks every signature).
	b, err := c.Backups(ctx)
	if err != nil || b.VaultID != "v1" || len(b.Backups) != 1 || b.Backups[0].Digest != "dd" || b.MaxBytes != 25 {
		t.Fatalf("Backups = %+v, %v", b, err)
	}

	vc := &VaultClient{Base: srv.URL, VaultID: "v1", Token: "tok"}
	list, err := vc.List(ctx)
	if err != nil || len(list) != 1 || list[0].Entries != 5 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	data, err := vc.Download(ctx, "b1", 10)
	if err != nil || !bytes.Equal(data, []byte{9, 9, 9}) {
		t.Fatalf("Download = %v, %v", data, err)
	}
	if _, err := vc.Download(ctx, "b1", 2); err == nil {
		t.Error("oversized download accepted")
	}
	_, err = (&VaultClient{Base: srv.URL, VaultID: "nope", Token: "tok"}).List(ctx)
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "no_backups" {
		t.Errorf("unknown vault = %v", err)
	}
}

func TestRegistrar(t *testing.T) {
	id := ident(t, 1)
	var fail atomic.Bool
	fc := &fakeCloud{t: t}
	fc.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		if fail.Load() {
			writeJSON(w, 500, map[string]string{"code": "internal", "message": "boom"})
			return
		}
		writeJSON(w, 200, Registered{NetworkID: "n1", Members: 1})
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newStore(t, id)
	network.Found(ctx, store)
	r := NewRegistrar(&Client{Base: srv.URL, NetworkID: "n1", Identity: id}, store, nil)
	r.Debounce = 10 * time.Millisecond
	go r.Run(ctx)

	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for fc.count() < n {
			if time.Now().After(deadline) {
				t.Fatalf("got %d registrations, want %d", fc.count(), n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(1) // on start

	// Nothing changed: a kick doesn't send again.
	r.Kick()
	time.Sleep(100 * time.Millisecond)
	if fc.count() != 1 {
		t.Fatalf("re-sent unchanged entries")
	}
	// A note isn't membership either.
	store.Append(ctx, "note", []byte(`{}`))
	r.Kick()
	time.Sleep(100 * time.Millisecond)
	if fc.count() != 1 {
		t.Fatalf("re-sent after an unrelated write")
	}
	// A pairing is.
	store.Append(ctx, "surface.paired", []byte(`{"surface":"00"}`))
	r.Kick()
	waitFor(2)
	// Force re-sends even when nothing changed.
	r.Force()
	waitFor(3)
	at, reg, err, noCloud := r.Status()
	if at.IsZero() || reg == nil || err != nil || noCloud {
		t.Fatalf("Status = %v %+v %v %v", at, reg, err, noCloud)
	}

	fail.Store(true)
	r.Force()
	waitFor(4)
	// The cloud has answered; the registrar records the error once it reads the reply.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, err, _ := r.Status()
		if err != nil && err.Error() == "boom" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Status err = %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A Force while a registration is in flight still sends again afterwards.
func TestRegistrarForceDuringRegistration(t *testing.T) {
	id := ident(t, 1)
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var n atomic.Int32
	fc := &fakeCloud{t: t}
	fc.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		if n.Add(1) == 1 {
			close(inFlight)
			<-release
		}
		writeJSON(w, 200, Registered{NetworkID: "n1", Members: 1})
	}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newStore(t, id)
	network.Found(ctx, store)
	r := NewRegistrar(&Client{Base: srv.URL, NetworkID: "n1", Identity: id}, store, nil)
	r.Debounce = time.Millisecond
	go r.Run(ctx)
	<-inFlight
	r.Force()
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for n.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the Force during the first registration was lost")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRegistrarWithoutCloud(t *testing.T) {
	id := ident(t, 1)
	// A self-hosted relay: no cloud, plain 404s.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newStore(t, id)
	network.Found(ctx, store)
	r := NewRegistrar(&Client{Base: srv.URL, NetworkID: "n1", Identity: id}, store, nil)
	go r.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err, noCloud := r.Status(); noCloud && err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never noticed the relay has no cloud")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 1 {
		t.Errorf("asked %d times; a relay without a cloud should be left alone", hits.Load())
	}
}

// TestRequestVector pins the signed request format; apps/cloud's api.test.ts checks the
// same vector.
func TestRequestVector(t *testing.T) {
	id := ident(t, 1)
	msg := RequestMessage("POST", "/v1/cloud/networks/4d2ca4d15045e8b3ed70962cfb8b2f2f/membership", "1800000000", []byte(`{"entries":[]}`))
	sig := base64.RawURLEncoding.EncodeToString(id.Sign([]byte(msg)))
	const want = "A1MmZTNskdfZtQJLJr6m4U0MrZMfAJBmBuJaYWPfGKKUvRzWCrBH63vEuHsOGsrIIwBkn1R4XZCozct2l-j6BA"
	if id.ID().String() != "tt1rkeohxlubhyzl7ks3mwtzos5olfgocn7dwkbeg7toseadnapn5oa" || sig != want {
		t.Fatalf("node %s signed %q as %s, want %s", id.ID(), msg, sig, want)
	}
}

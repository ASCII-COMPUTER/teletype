package push

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// fakeExpo records what it's sent and answers each message with the ticket tickets
// picks for its token.
type fakeExpo struct {
	mu      sync.Mutex
	got     []expoMessage
	tickets func(token string) string
	hits    chan struct{}
}

func (f *fakeExpo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var msgs []expoMessage
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&msgs) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.got = append(f.got, msgs...)
	f.mu.Unlock()
	var out []string
	for _, m := range msgs {
		out = append(out, f.tickets(m.To))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"data":[` + strings.Join(out, ",") + `]}`))
	if f.hits != nil {
		f.hits <- struct{}{}
	}
}

func (f *fakeExpo) messages() []expoMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]expoMessage(nil), f.got...)
}

const ok = `{"status":"ok","id":"x"}`

func newRegistry(t *testing.T) *surface.Registry {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{3}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &surface.Registry{Store: store, Trusted: func(_ context.Context, a identity.NodeID) bool { return a == ident.ID() }}
}

// pairDevice pairs a surface with the registry, as Pair does over a link.
func pairDevice(t *testing.T, r *surface.Registry, seed byte, name string) surface.Surface {
	t.Helper()
	pub := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)).Public().(ed25519.PublicKey)
	key, _ := surface.PublicKey(pub)
	s, err := r.Pair(context.Background(), pub, key, name, "android")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidExpoToken(t *testing.T) {
	for tok, want := range map[string]bool{
		"ExponentPushToken[xxxxxxxxxxxxxxxxxxxxxx]": true,
		"ExpoPushToken[AbC-123_xyz0]":               true,
		"ExponentPushToken[]":                       false,
		"ExponentPushToken[short]":                  false,
		"fcm:abcdef":                                false,
		"ExponentPushToken[ok-token] extra":         false,
	} {
		if ValidExpoToken(tok) != want {
			t.Errorf("ValidExpoToken(%q) = %v", tok, !want)
		}
	}
}

func TestSend(t *testing.T) {
	ctx := context.Background()
	r := newRegistry(t)
	phone := pairDevice(t, r, 1, "Pixel 9")
	tablet := pairDevice(t, r, 2, "Tab")
	pairDevice(t, r, 3, "Laptop") // never registers for push

	const phoneTok, tabletTok = "ExponentPushToken[phone-token-1]", "ExponentPushToken[tablet-token]"
	if err := r.SetPush(ctx, phone.ID, ServiceExpo, phoneTok); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPush(ctx, tablet.ID, ServiceExpo, tabletTok); err != nil {
		t.Fatal(err)
	}
	// The tablet's app was uninstalled: Expo no longer knows its token.
	expo := &fakeExpo{tickets: func(tok string) string {
		if tok == tabletTok {
			return `{"status":"error","message":"not registered","details":{"error":"DeviceNotRegistered"}}`
		}
		return ok
	}}
	srv := httptest.NewServer(expo)
	defer srv.Close()
	n := &Notifier{Registry: r, URL: srv.URL}

	msg := Message{Title: "Approval needed", Body: "@ops wants to use shell on box", Channel: "approvals", Data: map[string]string{"session": "s1"}}
	if err := n.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}
	got := expo.messages()
	if len(got) != 2 {
		t.Fatalf("sent %d messages, want one per registered device: %+v", len(got), got)
	}
	for _, m := range got {
		if m.Title != msg.Title || m.Body != msg.Body || m.Data["session"] != "s1" || m.ChannelID != "approvals" || m.Priority != "high" {
			t.Fatalf("message = %+v", m)
		}
	}
	// The dead token is forgotten; the phone still gets notifications.
	list, _ := r.List(ctx)
	for _, s := range list {
		want := map[string]string{phone.ID: phoneTok}[s.ID]
		if s.PushToken != want {
			t.Errorf("%s token = %q, want %q", s.Name, s.PushToken, want)
		}
	}
	if err := n.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if got := expo.messages()[2:]; len(got) != 1 || got[0].To != phoneTok {
		t.Fatalf("second send = %+v", got)
	}

	// Stopping notifications and unpairing both stop them.
	if err := r.SetPush(ctx, phone.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.SetPush(ctx, tablet.ID, ServiceExpo, tabletTok); err != nil {
		t.Fatal(err)
	}
	if err := r.Revoke(ctx, tablet.ID); err != nil {
		t.Fatal(err)
	}
	if err := n.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if got := expo.messages()[3:]; len(got) != 0 {
		t.Fatalf("sent after stopping and unpairing: %+v", got)
	}
}

func TestSendErrors(t *testing.T) {
	ctx := context.Background()
	r := newRegistry(t)
	phone := pairDevice(t, r, 1, "Pixel 9")
	r.SetPush(ctx, phone.ID, ServiceExpo, "ExponentPushToken[phone-token-1]")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := (&Notifier{Registry: r, URL: srv.URL}).Send(ctx, Message{Title: "t"}); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("Send to a failing service = %v", err)
	}
	// Another per-message error is reported, and the token kept.
	expo := &fakeExpo{tickets: func(string) string {
		return `{"status":"error","message":"message too big","details":{"error":"MessageTooBig"}}`
	}}
	srv2 := httptest.NewServer(expo)
	defer srv2.Close()
	if err := (&Notifier{Registry: r, URL: srv2.URL}).Send(ctx, Message{Title: "t"}); err == nil || !strings.Contains(err.Error(), "message too big") {
		t.Fatalf("Send = %v", err)
	}
	if s, _ := r.Get(ctx, phone.ID); s.PushToken == "" {
		t.Fatal("token dropped after a message error")
	}
}

func TestRepairingDropsOldToken(t *testing.T) {
	ctx := context.Background()
	r := newRegistry(t)
	phone := pairDevice(t, r, 1, "Pixel 9")
	r.SetPush(ctx, phone.ID, ServiceExpo, "ExponentPushToken[old-install-1]")
	time.Sleep(2 * time.Millisecond)
	// The same key pairs again (a reinstall that kept its key): the token it had
	// belongs to the old install until it registers again.
	pairDevice(t, r, 1, "Pixel 9")
	if s, _ := r.Get(ctx, phone.ID); s.PushToken != "" {
		t.Fatalf("token after pairing again = %q", s.PushToken)
	}
}

func TestApprovals(t *testing.T) {
	ctx := context.Background()
	r := newRegistry(t)
	phone := pairDevice(t, r, 1, "Pixel 9")
	r.SetPush(ctx, phone.ID, ServiceExpo, "ExponentPushToken[phone-token-1]")
	expo := &fakeExpo{tickets: func(string) string { return ok }, hits: make(chan struct{}, 10)}
	srv := httptest.NewServer(expo)
	defer srv.Close()
	hook := (&Notifier{Registry: r, URL: srv.URL}).Approvals("node-1", "box")

	// A delegated session's call shows in the session that delegated it, which
	// notifies; the delegated one doesn't.
	hook(agent.Info{ID: "child", Delegation: &agent.Delegation{ParentSession: "s1"}}, agent.Event{CallID: "c1", Tool: "shell"})
	hook(agent.Info{ID: "s1", Specialist: "ops", Thread: "t1"}, agent.Event{CallID: "child/c1", Tool: "shell", Via: &agent.Via{Session: "child", Specialist: "gpu", Node: "server"}})
	select {
	case <-expo.hits:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	select {
	case <-expo.hits:
		t.Fatal("the delegated session notified too")
	case <-time.After(200 * time.Millisecond):
	}
	got := expo.messages()
	if len(got) != 1 {
		t.Fatalf("messages = %+v", got)
	}
	m := got[0]
	if m.Title != "Approval needed" || m.Body != "@gpu wants to use shell on server" || m.ChannelID != "approvals" {
		t.Fatalf("message = %+v", m)
	}
	if m.Data["kind"] != "approval" || m.Data["node"] != "node-1" || m.Data["session"] != "s1" || m.Data["call"] != "child/c1" || m.Data["thread"] != "t1" {
		t.Fatalf("data = %v", m.Data)
	}
}

func TestApprovalMessage(t *testing.T) {
	m := ApprovalMessage("n", "box", agent.Info{ID: "s"}, agent.Event{Tool: "fs_write", Input: json.RawMessage(`{"path":"secret.txt"}`)})
	if m.Body != "The agent wants to use fs_write on box" {
		t.Fatalf("body = %q", m.Body)
	}
	// Never the tool's input.
	for _, v := range append([]string{m.Title, m.Body}, m.Data["kind"], m.Data["call"]) {
		if strings.Contains(v, "secret") {
			t.Fatalf("message leaks the input: %+v", m)
		}
	}
}

func TestRegistryTellsPeers(t *testing.T) {
	ctx := context.Background()
	r := newRegistry(t)
	writes := 0
	r.OnAppend = func() { writes++ }
	s := pairDevice(t, r, 1, "Pixel 9")
	r.SetPush(ctx, s.ID, ServiceExpo, "ExponentPushToken[phone-token-1]")
	r.SetPush(ctx, s.ID, ServiceExpo, "ExponentPushToken[phone-token-1]") // unchanged: nothing written
	r.Revoke(ctx, s.ID)
	if writes != 3 {
		t.Fatalf("OnAppend called %d times, want 3 (pair, push, revoke)", writes)
	}
}

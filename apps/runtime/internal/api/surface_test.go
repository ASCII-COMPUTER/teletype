package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// surfaceNode serves a node's API to surfaces over WebSockets, as the peer port does.
type surfaceNode struct {
	ident    *identity.Identity
	surfaces *SurfaceService
	url      string
}

func newSurfaceNode(t *testing.T) *surfaceNode {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{7}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	svc := &SurfaceService{
		Registry: &surface.Registry{Store: store, Trusted: func(_ context.Context, a identity.NodeID) bool { return a == ident.ID() }},
		Self:     ident.ID(),
		SelfName: "box",
		Addrs:    func() []string { return []string{"192.0.2.1:7341"} },
	}
	key, err := surface.StaticKey(ident.Signer().(ed25519.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	links := &surface.Server{
		Static: key,
		Handler: NewSurfaceHandler(
			&NodeService{ID: ident.ID(), Name: "box", StartedAt: time.Now()},
			&KnowledgeService{Store: store}, nil, nil, nil, svc,
		),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(surface.WebSocketPath, links.ServeWebSocket)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &surfaceNode{ident: ident, surfaces: svc, url: "ws://" + strings.TrimPrefix(srv.URL, "http://") + surface.WebSocketPath}
}

// device is a surface: its key and its clients on a link to the node.
type device struct {
	id      string
	node    teletypev1connect.NodeServiceClient
	surface teletypev1connect.SurfaceServiceClient
}

func connectDevice(t *testing.T, n *surfaceNode, seed byte) *device {
	t.Helper()
	ctx := context.Background()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32))
	key, _ := surface.StaticKey(priv)
	nodeKey, _ := surface.PublicKey(n.ident.ID().PublicKey())
	conn, err := surface.DialWebSocket(ctx, n.url)
	if err != nil {
		t.Fatal(err)
	}
	l, err := surface.Dial(ctx, conn, key, nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	c := surface.NewClient(l)
	t.Cleanup(func() { c.Close() })
	hc := &http.Client{Transport: c}
	return &device{
		id:      hex.EncodeToString(priv.Public().(ed25519.PublicKey)),
		node:    teletypev1connect.NewNodeServiceClient(hc, "http://surface"),
		surface: teletypev1connect.NewSurfaceServiceClient(hc, "http://surface"),
	}
}

func pairingSecret(t *testing.T, n *surfaceNode) []byte {
	t.Helper()
	res, err := n.surfaces.CreatePairing(context.Background(), connect.NewRequest(&teletypev1.CreatePairingRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	p, node, err := surface.DecodePairing(res.Msg.GetCode(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if node != n.ident.ID() || p.GetNodeName() != "box" || p.GetAddrs()[0] != "192.0.2.1:7341" {
		t.Fatalf("pairing = %+v", p)
	}
	return p.GetSecret()
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

func TestSurfacePairing(t *testing.T) {
	ctx := context.Background()
	n := newSurfaceNode(t)
	phone := connectDevice(t, n, 1)

	// Unpaired, a device can only pair.
	if _, err := phone.node.GetNodeInfo(ctx, connect.NewRequest(&teletypev1.GetNodeInfoRequest{})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("unpaired GetNodeInfo: %v", err)
	}
	secret := pairingSecret(t, n)
	pair := func(d *device, id string, secret []byte) error {
		_, err := d.surface.Pair(ctx, connect.NewRequest(&teletypev1.PairRequest{Secret: secret, SurfaceId: id, Name: "Pixel", Platform: "android"}))
		return err
	}
	if err := pair(phone, phone.id, make([]byte, 32)); code(err) != connect.CodePermissionDenied {
		t.Fatalf("bad secret: %v", err)
	}
	// Another key than the link's can't be paired.
	other := connectDevice(t, n, 2)
	if err := pair(phone, other.id, secret); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("someone else's key: %v", err)
	}
	if err := pair(phone, phone.id, secret); err != nil {
		t.Fatal(err)
	}
	// The code is single-use.
	if err := pair(other, other.id, secret); code(err) != connect.CodePermissionDenied {
		t.Fatalf("reused code: %v", err)
	}

	info, err := phone.node.GetNodeInfo(ctx, connect.NewRequest(&teletypev1.GetNodeInfoRequest{}))
	if err != nil || info.Msg.GetNode().GetName() != "box" {
		t.Fatalf("paired GetNodeInfo: %v", err)
	}
	list, err := phone.surface.ListSurfaces(ctx, connect.NewRequest(&teletypev1.ListSurfacesRequest{}))
	if err != nil || len(list.Msg.GetSurfaces()) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	if s := list.Msg.GetSurfaces()[0]; s.GetId() != phone.id || !s.GetCurrent() || s.GetName() != "Pixel" || s.GetPlatform() != "android" || s.GetPairedBy() != n.ident.ID().String() {
		t.Fatalf("surface = %+v", s)
	}

	// Pairing over the local API makes no sense.
	if _, err := n.surfaces.Pair(ctx, connect.NewRequest(&teletypev1.PairRequest{})); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("local Pair: %v", err)
	}

	// Unpaired, it's refused at once, and can't pair again with the same key.
	if _, err := n.surfaces.RevokeSurface(ctx, connect.NewRequest(&teletypev1.RevokeSurfaceRequest{Id: phone.id})); err != nil {
		t.Fatal(err)
	}
	if _, err := phone.node.GetNodeInfo(ctx, connect.NewRequest(&teletypev1.GetNodeInfoRequest{})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("revoked GetNodeInfo: %v", err)
	}
	if err := pair(phone, phone.id, pairingSecret(t, n)); code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "pair again") {
		t.Fatalf("re-pairing a revoked key: %v", err)
	}
	if _, err := n.surfaces.RevokeSurface(ctx, connect.NewRequest(&teletypev1.RevokeSurfaceRequest{Id: phone.id})); code(err) != connect.CodeNotFound {
		t.Fatalf("revoking twice: %v", err)
	}
}

func TestSurfacePush(t *testing.T) {
	ctx := context.Background()
	n := newSurfaceNode(t)
	phone := connectDevice(t, n, 1)
	setPush := func(d *device, service, token string) error {
		_, err := d.surface.SetPush(ctx, connect.NewRequest(&teletypev1.SetPushRequest{Service: service, Token: token}))
		return err
	}
	pushOn := func() bool {
		list, err := n.surfaces.ListSurfaces(ctx, connect.NewRequest(&teletypev1.ListSurfacesRequest{}))
		if err != nil || len(list.Msg.GetSurfaces()) != 1 {
			t.Fatalf("list: %v %v", list, err)
		}
		return list.Msg.GetSurfaces()[0].GetPush()
	}
	const token = "ExponentPushToken[abcdefghijklmnop]"

	// Unpaired, a device can't register (the link refuses everything but Pair).
	if err := setPush(phone, "expo", token); code(err) != connect.CodePermissionDenied {
		t.Fatalf("unpaired SetPush: %v", err)
	}
	if _, err := phone.surface.Pair(ctx, connect.NewRequest(&teletypev1.PairRequest{Secret: pairingSecret(t, n), SurfaceId: phone.id, Name: "Pixel", Platform: "android"})); err != nil {
		t.Fatal(err)
	}
	if err := setPush(phone, "fcm", token); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown service: %v", err)
	}
	if err := setPush(phone, "expo", "not a token"); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad token: %v", err)
	}
	if pushOn() {
		t.Fatal("push on after bad registrations")
	}
	if err := setPush(phone, "expo", token); err != nil {
		t.Fatal(err)
	}
	if !pushOn() {
		t.Fatal("push off after registering")
	}
	if s, _ := n.surfaces.Registry.Get(ctx, phone.id); s.PushToken != token || s.PushService != "expo" {
		t.Fatalf("registry = %+v", s)
	}
	if err := setPush(phone, "", ""); err != nil {
		t.Fatal(err)
	}
	if pushOn() {
		t.Fatal("push on after clearing")
	}
	// Only a device registers itself.
	if _, err := n.surfaces.SetPush(ctx, connect.NewRequest(&teletypev1.SetPushRequest{Service: "expo", Token: token})); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("local SetPush: %v", err)
	}
}

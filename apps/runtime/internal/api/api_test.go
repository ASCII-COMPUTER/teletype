package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kbwire"
)

type testNode struct {
	store *kb.Store
	url   string
}

func startNode(t *testing.T, seed byte) testNode {
	t.Helper()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{seed}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	h := NewHandler(
		&NodeService{ID: ident.ID(), Name: "test", StartedAt: time.Now()},
		&KnowledgeService{Store: store},
		nil,
		nil,
		nil,
		nil,
		nil,
	)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return testNode{store: store, url: srv.URL}
}

func TestSyncOverHTTP(t *testing.T) {
	ctx := context.Background()
	a, b := startNode(t, 1), startNode(t, 2)

	client := teletypev1connect.NewKnowledgeServiceClient(http.DefaultClient, a.url)
	for _, payload := range []string{`{"service":"api","host":"server"}`, `{"service":"db","host":"server"}`} {
		_, err := client.Append(ctx, connect.NewRequest(&teletypev1.AppendRequest{Kind: "service.deployed", Payload: []byte(payload)}))
		if err != nil {
			t.Fatal(err)
		}
	}

	res, err := kb.Sync(ctx, b.store, kbwire.Remote{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ingested != 2 {
		t.Fatalf("ingested %d, want 2", res.Ingested)
	}
	got, err := b.store.List(ctx, kb.Filter{Kind: "service.deployed", Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("b has %d entries (err %v)", len(got), err)
	}
}

func TestAppendRejectsInvalidKind(t *testing.T) {
	a := startNode(t, 1)
	client := teletypev1connect.NewKnowledgeServiceClient(http.DefaultClient, a.url)
	_, err := client.Append(context.Background(), connect.NewRequest(&teletypev1.AppendRequest{Kind: ""}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("got %v, want InvalidArgument", err)
	}
}

func TestRejectsNonLoopbackHost(t *testing.T) {
	a := startNode(t, 1)
	req, _ := http.NewRequest("GET", a.url+"/healthz", nil)
	req.Host = "evil.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", resp.StatusCode)
	}
}

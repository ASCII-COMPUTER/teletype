package runbook

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
)

func TestRunbooks(t *testing.T) {
	ctx := context.Background()
	ident, _ := identity.FromSeed(bytes.Repeat([]byte{1}, 32))
	store, err := kb.Open(":memory:", ident)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if got := Slug("Deploy acme to the Home Server!"); got != "deploy-acme-to-the-home-server" {
		t.Errorf("Slug = %q", got)
	}
	for _, bad := range []Runbook{
		{ID: "Bad Id", Title: "t", Steps: []Step{{Do: "x"}}},
		{ID: "ok", Steps: []Step{{Do: "x"}}},                                      // no title
		{ID: "ok", Title: "t"},                                                    // no steps
		{ID: "ok", Title: "t", Steps: []Step{{Run: "ls"}}},                        // step without do
		{ID: "ok", Title: "t", Steps: []Step{{Do: "x"}}, AppliesTo: []string{""}}, // empty tag
	} {
		if _, err := Put(ctx, store, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Put(%+v) = %v", bad, err)
		}
	}

	r := Runbook{ID: "deploy-acme", Title: "Deploy acme", Summary: "Runs on server.", Steps: []Step{{Do: "Start it", Run: "docker compose up -d", On: "server"}}, Source: Source{Session: "s1"}}
	if _, err := Put(ctx, store, r); err != nil {
		t.Fatal(err)
	}
	r.Title = "Deploy acme (v2)"
	if _, err := Put(ctx, store, r); err != nil {
		t.Fatal(err)
	}
	Put(ctx, store, Runbook{ID: "restore-db", Title: "Restore the database", Steps: []Step{{Do: "Restore"}}})

	got, ok, _ := Get(ctx, store, "deploy-acme")
	if !ok || got.Title != "Deploy acme (v2)" {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	if list, _ := List(ctx, store, "ACME compose"); len(list) != 1 || list[0].ID != "deploy-acme" {
		t.Fatalf("List(query) = %+v", list)
	}
	if list, _ := List(ctx, store, ""); len(list) != 2 || list[0].ID != "restore-db" {
		t.Fatalf("List = %+v", list)
	}
	if e, ok, _ := FromSession(ctx, store, "s1"); !ok || e.ID != "deploy-acme" {
		t.Fatalf("FromSession = %+v, %v", e, ok)
	}
	md := got.Markdown()
	for _, want := range []string{"# Deploy acme (v2)", "1. Start it (on server)", "docker compose up -d"} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown is missing %q:\n%s", want, md)
		}
	}

	if err := Delete(ctx, store, "deploy-acme"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := Get(ctx, store, "deploy-acme"); ok {
		t.Fatal("deleted runbook still there")
	}
	if err := Delete(ctx, store, "deploy-acme"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete twice = %v", err)
	}
}

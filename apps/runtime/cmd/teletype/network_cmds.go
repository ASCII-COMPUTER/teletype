package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

func runInvite(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("invite", flag.ExitOnError)
	ttl := fs.Duration("ttl", 15*time.Minute, "how long the invite is valid (max 24h)")
	_ = fs.Parse(args)
	res, err := networkClient().CreateInvite(ctx, connect.NewRequest(&teletypev1.CreateInviteRequest{
		TtlSeconds: uint32(ttl.Seconds()),
	}))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Invite (single use, expires %s). On the other machine run:\n\n",
		res.Msg.GetExpiresAt().AsTime().Local().Format(time.DateTime))
	fmt.Printf("teletype join %s\n", res.Msg.GetCode())
	return nil
}

func runJoin(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: teletype join CODE")
	}
	res, err := networkClient().JoinNetwork(ctx, connect.NewRequest(&teletypev1.JoinNetworkRequest{Code: args[0]}))
	if err != nil {
		return err
	}
	fmt.Printf("joined network %s via %s\n", res.Msg.GetNetworkId(), res.Msg.GetInviter())
	return nil
}

func runPeers(ctx context.Context) error {
	res, err := networkClient().GetNetwork(ctx, connect.NewRequest(&teletypev1.GetNetworkRequest{}))
	if err != nil {
		return err
	}
	if res.Msg.GetNetworkId() == "" {
		fmt.Println("This node isn't in a network yet. Run `teletype invite` to start one, or `teletype join CODE`.")
		return nil
	}
	fmt.Printf("network %s\n", res.Msg.GetNetworkId())
	if r := res.Msg.GetRelayUrl(); r != "" {
		state := "connected"
		if !res.Msg.GetRelayConnected() {
			state = "connecting"
			if e := res.Msg.GetRelayError(); e != "" {
				state = "disconnected: " + e
			}
		}
		fmt.Printf("relay   %s (%s)\n", r, state)
	}
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tNODE\tSTATUS\tADDRESS\tLAST SEEN")
	for _, m := range res.Msg.GetMembers() {
		name := m.GetName()
		if m.GetIsFounder() {
			name += " (founder)"
		}
		status, addr, seen := "this node", strings.Join(m.GetAddrs(), ","), ""
		if st := m.GetStatus(); !m.GetIsSelf() {
			switch {
			case st.GetOnline():
				status, addr = "online", st.GetAddr()
			case st.GetLastError() != "":
				status = "unreachable"
			default:
				status = "unknown"
			}
			if st.GetLastSeen() != nil {
				seen = st.GetLastSeen().AsTime().Local().Format(time.DateTime)
			}
		}
		node := m.GetNodeId()
		if id, err := identity.ParseNodeID(node); err == nil {
			node = id.Short()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", name, node, status, addr, seen)
	}
	return w.Flush()
}

func runSync(ctx context.Context) error {
	res, err := networkClient().SyncNow(ctx, connect.NewRequest(&teletypev1.SyncNowRequest{}))
	if err != nil {
		return err
	}
	fmt.Printf("ingested %d entries\n", res.Msg.GetIngested())
	for _, e := range res.Msg.GetErrors() {
		fmt.Fprintln(os.Stderr, "  error:", e)
	}
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
)

// runPlan shows the hosted relay's plan, frees a seat, or buys seats:
// teletype plan [release NODE | buy N | billing].
func runPlan(ctx context.Context, args []string) error {
	switch {
	case len(args) == 0:
		return showPlan(ctx)
	case args[0] == "release" && len(args) == 2:
		return releaseSeat(ctx, args[1])
	case args[0] == "buy" && len(args) == 2:
		return buySeats(ctx, args[1])
	case args[0] == "billing" && len(args) == 1:
		return billingPortal(ctx)
	default:
		return errors.New("usage: teletype plan [release NODE | buy N | billing]")
	}
}

func showPlan(ctx context.Context) error {
	res, err := networkClient().GetPlan(ctx, connect.NewRequest(&teletypev1.GetPlanRequest{}))
	if err != nil {
		return err
	}
	p := res.Msg
	if p.GetRelayUrl() == "" {
		fmt.Println("This node doesn't use a relay, so there's no plan: direct and LAN routes are free and unlimited.")
		return nil
	}
	if !p.GetHosted() {
		fmt.Printf("relay %s has no plan: a relay of your own is unlimited.\n", p.GetRelayUrl())
		return nil
	}
	plan := p.GetPlan()
	if s := p.GetStatus(); s != "" && s != "active" {
		plan += " (" + strings.ReplaceAll(s, "_", " ") + ")"
	}
	fmt.Printf("relay   %s\n", p.GetRelayUrl())
	fmt.Printf("plan    %s\n", plan)
	fmt.Printf("seats   %d of %d in use (%d free", p.GetRelayNodesUsed(), p.GetRelayNodesAllowed(), p.GetRelayNodesFree())
	if paid := p.GetRelayNodesPaid(); paid > 0 {
		fmt.Printf(" + %d paid", paid)
	}
	fmt.Println(")")
	if role := p.GetRelayRole(); role != "" && role != "member" {
		fmt.Printf("this node: connected as a %s\n", role)
	}
	if e := p.GetRegisterError(); e != "" {
		fmt.Printf("last registration failed: %s\n", e)
	}
	if len(p.GetSeats()) > 0 {
		fmt.Println()
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tNODE\tSINCE\tLAST USED\t")
		for _, s := range p.GetSeats() {
			state := ""
			if !s.GetActive() {
				state = fmt.Sprintf("lapsed (unused %d+ days)", p.GetSeatIdleDays())
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.GetName(), s.GetNodeId(),
				s.GetSince().AsTime().Local().Format(time.DateOnly),
				s.GetLastSeen().AsTime().Local().Format(time.DateOnly), state)
		}
		w.Flush()
	}
	if p.GetRelayNodesUsed() >= p.GetRelayNodesAllowed() {
		fmt.Print("\nEvery seat is taken: another node can't use the relay until one is released (teletype plan release NODE)")
		if p.GetBillingAvailable() {
			fmt.Print(" or paid for (teletype plan buy N)")
		}
		fmt.Println(".")
	}
	if p.GetSubscribed() {
		fmt.Println("\nInvoices, payment method and cancelling: teletype plan billing")
	}
	return nil
}

// buySeats sets the network's paid relay seats: a checkout for a new subscription, or
// a change to the current one.
func buySeats(ctx context.Context, arg string) error {
	n, err := strconv.ParseUint(arg, 10, 32)
	if err != nil || n < 1 {
		return fmt.Errorf("N is the number of paid seats (1 or more), not %q", arg)
	}
	res, err := networkClient().BuyRelaySeats(ctx, connect.NewRequest(&teletypev1.BuyRelaySeatsRequest{PaidSeats: uint32(n)}))
	if err != nil {
		return err
	}
	if u := res.Msg.GetCheckoutUrl(); u != "" {
		fmt.Printf("Open this link to pay for %d relay seat%s:\n\n  %s\n\nThe plan updates once the payment goes through (teletype plan).\n", n, plural(n), u)
		return nil
	}
	fmt.Printf("The network's subscription now has %d paid relay seat%s; the plan updates in a moment (teletype plan).\n", n, plural(n))
	return nil
}

// billingPortal prints a link to the network's billing portal.
func billingPortal(ctx context.Context) error {
	res, err := networkClient().GetBillingPortal(ctx, connect.NewRequest(&teletypev1.GetBillingPortalRequest{}))
	if err != nil {
		return err
	}
	fmt.Printf("Invoices, payment method and cancelling:\n\n  %s\n", res.Msg.GetUrl())
	return nil
}

func plural(n uint64) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// releaseSeat frees the seat of a member, named by node ID or name.
func releaseSeat(ctx context.Context, who string) error {
	id := who
	if !strings.HasPrefix(who, "tt1") {
		net, err := networkClient().GetNetwork(ctx, connect.NewRequest(&teletypev1.GetNetworkRequest{}))
		if err != nil {
			return err
		}
		var matches []string
		for _, m := range net.Msg.GetMembers() {
			if strings.EqualFold(m.GetName(), who) {
				matches = append(matches, m.GetNodeId())
			}
		}
		switch len(matches) {
		case 0:
			return fmt.Errorf("no member is named %q; use its node ID", who)
		case 1:
			id = matches[0]
		default:
			return fmt.Errorf("%d members are named %q; use a node ID", len(matches), who)
		}
	}
	if _, err := networkClient().ReleaseRelaySeat(ctx, connect.NewRequest(&teletypev1.ReleaseRelaySeatRequest{NodeId: id})); err != nil {
		return err
	}
	fmt.Printf("Released %s's relay seat.\n", who)
	return nil
}

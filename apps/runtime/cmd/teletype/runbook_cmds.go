package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
)

const runbookUsage = `usage:
  teletype runbook ls [WORDS...]          list runbooks (containing all the words)
  teletype runbook show ID                print a runbook
  teletype runbook distill SESSION        distill (or update) a runbook from a session now
  teletype runbook rm ID                  delete a runbook`

func runRunbook(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(runbookUsage)
	}
	c := agentClient()
	switch args[0] {
	case "ls", "list":
		res, err := c.ListRunbooks(ctx, connect.NewRequest(&teletypev1.ListRunbooksRequest{Query: strings.Join(args[1:], " ")}))
		if err != nil {
			return err
		}
		if len(res.Msg.GetRunbooks()) == 0 {
			fmt.Println("No runbooks yet. Nodes distill them from sessions that change something.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tTITLE\tFROM\tUPDATED")
		for _, r := range res.Msg.GetRunbooks() {
			from := r.GetSourceNodeName()
			if s := r.GetSourceSpecialist(); s != "" {
				from = "@" + s + " on " + from
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.GetId(), r.GetTitle(), from, r.GetUpdatedAt().AsTime().Local().Format("2006-01-02 15:04"))
		}
		return tw.Flush()
	case "show":
		if len(args) != 2 {
			return errors.New(runbookUsage)
		}
		res, err := c.ListRunbooks(ctx, connect.NewRequest(&teletypev1.ListRunbooksRequest{Id: args[1]}))
		if err != nil {
			return err
		}
		if len(res.Msg.GetRunbooks()) == 0 {
			return fmt.Errorf("no runbook %q", args[1])
		}
		r := res.Msg.GetRunbooks()[0]
		fmt.Print(r.GetMarkdown())
		fmt.Printf("\n(distilled from session %s on %s, updated %s)\n", r.GetSourceSession(), r.GetSourceNodeName(), r.GetUpdatedAt().AsTime().Local().Format("2006-01-02 15:04"))
		return nil
	case "distill":
		if len(args) != 2 {
			return errors.New(runbookUsage)
		}
		fmt.Fprintln(os.Stderr, "Distilling…")
		res, err := c.DistillRunbook(ctx, connect.NewRequest(&teletypev1.DistillRunbookRequest{SessionId: args[1]}))
		if err != nil {
			return err
		}
		if r := res.Msg.GetRunbook(); r != nil {
			fmt.Printf("Saved runbook %s.\n\n%s", r.GetId(), r.GetMarkdown())
			return nil
		}
		fmt.Println("No runbook saved: " + res.Msg.GetSkipped())
		return nil
	case "rm", "delete":
		if len(args) != 2 {
			return errors.New(runbookUsage)
		}
		if _, err := c.DeleteRunbook(ctx, connect.NewRequest(&teletypev1.DeleteRunbookRequest{Id: args[1]})); err != nil {
			return err
		}
		fmt.Printf("Deleted runbook %s.\n", args[1])
		return nil
	}
	return errors.New(runbookUsage)
}

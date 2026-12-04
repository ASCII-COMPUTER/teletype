package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
)

// runBackup shows or changes the network's encrypted backups:
// teletype backup [enable [--code CODE] [--replace] | now | disable].
func runBackup(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return showBackups(ctx)
	}
	switch args[0] {
	case "enable":
		return enableBackups(ctx, args[1:])
	case "now":
		res, err := networkClient().BackUpNow(ctx, connect.NewRequest(&teletypev1.BackUpNowRequest{}))
		if err != nil {
			return err
		}
		b := res.Msg.GetBackup()
		fmt.Printf("Backed up: %d entries, %s, %s.\n", b.GetEntries(), size(b.GetSize()), b.GetCreatedAt().AsTime().Local().Format(time.DateTime))
		return nil
	case "disable":
		if len(args) != 2 || args[1] != "--yes" {
			return errors.New("this deletes the network's backups for every node; run `teletype backup disable --yes` to go ahead")
		}
		if _, err := networkClient().DisableBackups(ctx, connect.NewRequest(&teletypev1.DisableBackupsRequest{})); err != nil {
			return err
		}
		fmt.Println("Backups are off, and the network's backups are deleted.")
		return nil
	default:
		return errors.New("usage: teletype backup [enable [--code CODE] [--replace] | now | disable --yes]")
	}
}

func showBackups(ctx context.Context) error {
	res, err := networkClient().GetBackups(ctx, connect.NewRequest(&teletypev1.GetBackupsRequest{}))
	if err != nil {
		return err
	}
	b := res.Msg
	switch {
	case !b.GetAvailable():
		fmt.Println("Backups live on a hosted relay, and this node doesn't use one that keeps them.")
		return nil
	case !b.GetEnabled():
		fmt.Println("Backups are off. Turn them on with: teletype backup enable")
		return nil
	}
	fmt.Printf("backups  on, %d kept, %s of %s used\n", len(b.GetBackups()), size(b.GetUsedBytes()), size(b.GetQuotaBytes()))
	if b.GetThisNode() {
		fmt.Println("this     uploads daily when the knowledge base changes")
	} else {
		fmt.Println("this     doesn't upload (another node does; add this one with: teletype backup enable --code CODE)")
	}
	if e := b.GetLastError(); e != "" {
		fmt.Printf("error    %s\n", e)
	}
	if len(b.GetBackups()) > 0 {
		fmt.Println()
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "WHEN\tENTRIES\tSIZE\tFROM\t")
		for _, x := range b.GetBackups() {
			from := x.GetNodeName()
			if from == "" {
				from = x.GetNodeId()
			}
			fmt.Fprintf(w, "%s\t%d\t%s\t%s\t\n", x.GetCreatedAt().AsTime().Local().Format(time.DateTime), x.GetEntries(), size(x.GetSize()), from)
		}
		w.Flush()
	}
	return nil
}

func enableBackups(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backup enable", flag.ContinueOnError)
	code := fs.String("code", "", "the network's recovery code, to add this node to its backups")
	replace := fs.Bool("replace", false, "replace the network's backups under another code (deletes them)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := networkClient().EnableBackups(ctx, connect.NewRequest(&teletypev1.EnableBackupsRequest{RecoveryCode: *code, Replace: *replace}))
	if err != nil {
		return err
	}
	if c := res.Msg.GetRecoveryCode(); c != "" {
		fmt.Printf(`Backups are on. This is the network's recovery code:

  %s

Save it somewhere safe, away from these machines (a password manager, or on paper).
It's the only way to restore: the backups are encrypted with it, and it isn't stored
anywhere but on this node. With it, "teletype restore CODE" brings the knowledge base
back on any machine. Other nodes can upload too: teletype backup enable --code CODE
`, c)
		return nil
	}
	fmt.Println("Backups are on; this node uploads them too.")
	return nil
}

// runRestore adds the entries of a network's backups to this node.
func runRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	relay := fs.String("relay", "", "the relay with the backups (default: this node's relay)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: teletype restore [--relay URL] CODE")
	}
	res, err := networkClient().RestoreBackup(ctx, connect.NewRequest(&teletypev1.RestoreBackupRequest{RecoveryCode: fs.Arg(0), RelayUrl: *relay}))
	if err != nil {
		return err
	}
	r := res.Msg
	fmt.Printf("Restored from %d backup%s: %d entries, %d new here.\n", r.GetSnapshots(), plural(uint64(r.GetSnapshots())), r.GetEntries(), r.GetNewEntries())
	return nil
}

func size(n uint64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.0f KB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d B", n)
}

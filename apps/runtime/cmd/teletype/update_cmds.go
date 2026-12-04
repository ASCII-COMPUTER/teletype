package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/ascii-computer/teletype/apps/runtime/internal/config"
	"github.com/ascii-computer/teletype/apps/runtime/internal/service"
	"github.com/ascii-computer/teletype/apps/runtime/internal/update"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
)

func runUpdate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	dataDir := dataDirFlag(fs)
	check := fs.Bool("check", false, "only say whether a new release is out")
	force := fs.Bool("force", false, "install the latest release even if this build is a dev build or already current")
	_ = fs.Parse(args)

	repo := os.Getenv("TELETYPE_REPO")
	if repo == "" {
		if cfg, err := config.Load(*dataDir); err == nil {
			repo = cfg.UpdateRepo
		}
	}
	client := &update.Client{Repo: repo}
	current := version.String()
	latest, err := client.Latest(ctx)
	if errors.Is(err, update.ErrNoRelease) {
		fmt.Println("No release has been published yet.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking for updates: %w", err)
	}
	newer := update.Newer(latest, current)
	switch {
	case *check:
		if newer {
			fmt.Printf("%s is out (this is %s). Run `teletype update` to install it.\n", latest, current)
		} else {
			fmt.Printf("Up to date: %s (latest release %s).\n", current, latest)
		}
		return nil
	case !update.IsRelease(current) && !*force:
		return fmt.Errorf("this is a development build (%s); `teletype update --force` replaces it with %s", current, latest)
	case !newer && !*force:
		fmt.Printf("Up to date: %s.\n", current)
		return nil
	}

	dir, err := update.InstallDir()
	if err != nil {
		return err
	}
	fmt.Printf("Downloading %s...\n", latest)
	files, err := client.Fetch(ctx, latest)
	if err != nil {
		return err
	}
	if err := update.Install(dir, files); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("can't write to %s; run the install script again, or this command with the rights to write there", dir)
		}
		return err
	}
	fmt.Printf("Installed %s in %s.\n", latest, dir)

	m := service.New()
	if m.Installed() {
		if err := m.Restart(); err != nil {
			return fmt.Errorf("restarting the service: %w", err)
		}
		return waitForNode(ctx, "Restarted the service:")
	}
	if n, err := nodeInfo(ctx); err == nil {
		fmt.Printf("The node %s is still running %s; restart it to run %s.\n", n.GetName(), n.GetVersion(), latest)
	}
	return nil
}

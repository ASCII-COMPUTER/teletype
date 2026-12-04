package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/internal/service"
	"github.com/ascii-computer/teletype/apps/runtime/internal/update"
)

const serviceUsage = `usage:
  teletype service install [--data-dir DIR]   run the node in the background, started at login
  teletype service uninstall                  stop it and remove it
  teletype service start|stop|restart
  teletype service status
  teletype service logs [-n LINES] [-f]       the node's log (-f: keep following it)`

func runService(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(serviceUsage)
	}
	m := service.New()
	switch args[0] {
	case "install":
		return serviceInstall(ctx, m, args[1:])
	case "uninstall", "remove":
		if !m.Installed() {
			fmt.Println("The service isn't installed.")
			return nil
		}
		if err := m.Uninstall(); err != nil {
			return err
		}
		fmt.Println("Stopped the node and removed the service. Your data is still in place.")
		return nil
	case "start":
		if err := requireInstalled(m); err != nil {
			return err
		}
		if err := m.Start(); err != nil {
			return err
		}
		return waitForNode(ctx, "Started.")
	case "stop":
		if err := requireInstalled(m); err != nil {
			return err
		}
		if err := m.Stop(); err != nil {
			return err
		}
		fmt.Println("Stopped. It starts again at your next login, or with `teletype service start`.")
		return nil
	case "restart":
		if err := requireInstalled(m); err != nil {
			return err
		}
		if err := m.Restart(); err != nil {
			return err
		}
		return waitForNode(ctx, "Restarted.")
	case "status":
		return serviceStatus(ctx, m)
	case "logs", "log":
		return serviceLogs(ctx, m, args[1:])
	}
	return errors.New(serviceUsage)
}

func requireInstalled(m *service.Manager) error {
	if !m.Installed() {
		return errors.New("the service isn't installed; run `teletype service install`")
	}
	return nil
}

func logPath(dataDir string) string { return filepath.Join(dataDir, "logs", "daemon.log") }

func serviceInstall(ctx context.Context, m *service.Manager, args []string) error {
	fs := flag.NewFlagSet("service install", flag.ExitOnError)
	dataDir := dataDirFlag(fs)
	_ = fs.Parse(args)
	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		return err
	}
	bin, err := update.InstallDir()
	if err != nil {
		return err
	}
	exe := filepath.Join(bin, "teletype")
	switch runtime.GOOS {
	case "windows":
		exe = filepath.Join(bin, service.BackgroundExe)
		if _, err := os.Stat(exe); err != nil {
			return fmt.Errorf("%s isn't next to teletype.exe; reinstall from a release (the install script puts both in place)", service.BackgroundExe)
		}
	case "linux", "darwin":
	default:
		return service.ErrUnsupported
	}

	// A node already running in a terminal holds the ports the service needs.
	if !m.Installed() {
		if n, err := nodeInfo(ctx); err == nil {
			return fmt.Errorf("a node (%s) is already running at %s; stop it (Ctrl-C in its terminal) and run this again", n.GetName(), apiAddr())
		}
	}

	spec := service.Spec{
		Exe:    exe,
		Args:   []string{"daemon", "--service", "--data-dir", dir, "--log-file", logPath(dir)},
		Path:   os.Getenv("PATH"),
		LogDir: filepath.Join(dir, "logs"),
	}
	if runtime.GOOS == "windows" {
		spec.Path = "" // the Run key inherits the user's environment
	}
	hints, err := m.Install(spec)
	if err != nil {
		return err
	}
	if err := waitForNode(ctx, "Installed: the node now runs in the background and starts at login."); err != nil {
		return err
	}
	for _, h := range hints {
		fmt.Println(h)
	}
	fmt.Printf("Logs: teletype service logs   Web UI: %s\n", apiAddr())
	return nil
}

func nodeInfo(ctx context.Context) (*teletypev1.NodeInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nodeClient, _ := clients()
	res, err := nodeClient.GetNodeInfo(ctx, connect.NewRequest(&teletypev1.GetNodeInfoRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetNode(), nil
}

// waitForNode waits for the node's API to answer, then prints msg and its version.
func waitForNode(ctx context.Context, msg string) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		n, err := nodeInfo(ctx)
		if err == nil {
			fmt.Printf("%s %s (%s) is running.\n", msg, n.GetName(), n.GetVersion())
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the node hasn't come up at %s; see `teletype service logs`", apiAddr())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func serviceStatus(ctx context.Context, m *service.Manager) error {
	if m.Installed() {
		fmt.Println("service:  installed (starts at login)")
	} else {
		fmt.Println("service:  not installed (`teletype service install`)")
	}
	n, err := nodeInfo(ctx)
	if err != nil {
		fmt.Printf("node:     not running at %s\n", apiAddr())
		return nil
	}
	how := "in a terminal"
	if n.GetService() {
		how = "as the service"
	}
	fmt.Printf("node:     %s, %s, running %s since %s\n", n.GetName(), n.GetVersion(), how, n.GetStartedAt().AsTime().Local().Format(time.DateTime))
	if u := n.GetUpdateAvailable(); u != "" {
		fmt.Printf("update:   %s is out; run `teletype update`\n", u)
	}
	return nil
}

func serviceLogs(ctx context.Context, m *service.Manager, args []string) error {
	fs := flag.NewFlagSet("service logs", flag.ExitOnError)
	dataDir := dataDirFlag(fs)
	lines := fs.Int("n", 50, "lines to show")
	follow := fs.Bool("f", false, "keep printing new lines")
	_ = fs.Parse(args)
	path := logPath(*dataDir)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		msg := "No log yet at " + path + "."
		if h := m.LogHint(); h != "" {
			msg += " Startup errors may be in: " + h
		}
		fmt.Println(msg)
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := printTail(f, *lines); err != nil {
		return err
	}
	if !*follow {
		return nil
	}
	// Follow, reopening when the file rotates (shrinks or is replaced).
	pos, _ := f.Seek(0, io.SeekCurrent)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if st.Size() < pos {
			f.Close()
			if f, err = os.Open(path); err != nil {
				return err
			}
			pos = 0
		}
		n, _ := io.Copy(os.Stdout, f)
		pos += n
	}
}

// printTail prints the last n lines of f and leaves f at its end.
func printTail(f *os.File, n int) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	// Logs rotate at 10 MB; reading the last 1 MB is plenty for any sane n.
	start := max(st.Size()-1<<20, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	var ring []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	first := start > 0
	for sc.Scan() {
		if first { // probably a partial line
			first = false
			continue
		}
		ring = append(ring, sc.Text())
		if len(ring) > n {
			ring = ring[1:]
		}
	}
	for _, l := range ring {
		fmt.Println(l)
	}
	_, err = f.Seek(0, io.SeekEnd)
	return err
}

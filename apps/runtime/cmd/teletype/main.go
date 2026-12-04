// Command teletype is the TELETYPE runtime (`teletype daemon`) and its CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/config"
	"github.com/ascii-computer/teletype/apps/runtime/internal/daemon"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/logfile"
	"github.com/ascii-computer/teletype/apps/runtime/internal/service"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
)

const usage = `teletype: an AI agent that runs on all your machines.

Usage:
  teletype inbox [--all | --box inbox|needs|working|board|done]    your threads with agents, newest first
  teletype send [--to NODE] [--wait] [@SPECIALIST] "MESSAGE"       send work to an agent (to nobody: the board picks one);
                                                                   the reply lands in the inbox
  teletype open THREAD                                             read a thread (marks it read)
  teletype reply [--wait] THREAD "MESSAGE"                         continue a thread
  teletype forward [--to NODE] [--reassign] THREAD [@SPECIALIST] ["NOTE"]
                                                                   hand a thread to another agent
  teletype done [--undo] THREAD...                                 mark threads done
  teletype daemon [--data-dir DIR] [--listen ADDR] [--peer-listen ADDR] [--name NAME] [--log-file PATH]
                                                                   run this node
  teletype chat [@SPECIALIST] [--model PROVIDER:MODEL] [--session ID]
                                                                   chat with the agent on this node, outside the inbox
  teletype harnesses                                               Claude Code and Codex: installed and signed in?
  teletype specialist ls|show|put|rm|memory                        manage specialists (permanent agents)
  teletype runbook ls|show|distill|rm                              runbooks distilled from sessions
  teletype mcp [@SPECIALIST]                                       serve this node's tools to an MCP client over stdio
  teletype status                                                  show node + knowledge base status
  teletype invite [--ttl 15m]                                      create a one-time invite code
  teletype join CODE                                               join another node's network
  teletype peers                                                   list network members and their status
  teletype sync                                                    sync with every member now
  teletype plan [release NODE | buy N | billing]                   hosted relay seats; free one, buy N paid ones, manage billing
  teletype backup [enable [--code CODE] | now | disable --yes]     encrypted backups of the knowledge base (hosted relay)
  teletype restore [--relay URL] CODE                              bring the knowledge base back from backups
  teletype pair                                                    pair a phone or other device (prints a QR code)
  teletype devices [rm ID]                                         list paired devices, or unpair one
  teletype kb add KIND [JSON]                                      append an entry (JSON from arg or stdin)
  teletype kb ls [--kind KIND] [--limit N]                         list entries, newest first
  teletype id [--data-dir DIR]                                     print this node's ID
  teletype service install|status|logs|restart|uninstall          run the node in the background, started at login
  teletype update [--check]                                        install the latest release (a service updates itself)
  teletype version                                                 print the version

Client commands talk to the daemon at $TELETYPE_ADDR (default http://` + config.DefaultListen + `).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if os.Args[1] == "chat" {
		// chat handles Ctrl-C itself: it stops the current turn, not the program.
		sigs = sigs[1:]
	}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "inbox":
		err = runInbox(ctx, args)
	case "send":
		err = runSend(ctx, args)
	case "open":
		err = runOpen(ctx, args)
	case "reply":
		err = runReply(ctx, args)
	case "forward":
		err = runForward(ctx, args)
	case "done":
		err = runDone(ctx, args)
	case "chat":
		err = runChat(ctx, args)
	case "specialist", "specialists":
		err = runSpecialist(ctx, args)
	case "runbook", "runbooks":
		err = runRunbook(ctx, args)
	case "mcp":
		err = runMCP(ctx, args)
	case "harnesses":
		err = runHarnesses(ctx)
	case "daemon":
		err = runDaemon(ctx, args)
	case "status":
		err = runStatus(ctx)
	case "kb":
		err = runKB(ctx, args)
	case "pair":
		err = runPair(ctx, args)
	case "devices":
		err = runDevices(ctx, args)
	case "invite":
		err = runInvite(ctx, args)
	case "join":
		err = runJoin(ctx, args)
	case "peers":
		err = runPeers(ctx)
	case "plan":
		err = runPlan(ctx, args)
	case "backup":
		err = runBackup(ctx, args)
	case "restore":
		err = runRestore(ctx, args)
	case "service":
		err = runService(ctx, args)
	case "update", "upgrade":
		err = runUpdate(ctx, args)
	case "sync":
		err = runSync(ctx)
	case "id":
		err = runID(args)
	case "version", "--version", "-v":
		fmt.Println(version.String())
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "teletype: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "teletype:", err)
		os.Exit(1)
	}
}

func dataDirFlag(fs *flag.FlagSet) *string {
	def, err := config.DefaultDataDir()
	if err != nil {
		def = ".teletype"
	}
	return fs.String("data-dir", def, "node data directory (env TELETYPE_DATA_DIR)")
}

func runDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	dataDir := dataDirFlag(fs)
	listen := fs.String("listen", "", "local API listen address (default "+config.DefaultListen+")")
	peerListen := fs.String("peer-listen", "", "node-to-node listen address (default "+config.DefaultPeerListen+")")
	name := fs.String("name", "", "node name (default hostname)")
	relayURL := fs.String("relay", "", "relay URL for reaching peers that aren't directly reachable")
	asService := fs.Bool("service", false, "run under a service manager (set by `teletype service install`): install updates and restart into them")
	logFile := fs.String("log-file", "", "write logs to this file (rotated at 10 MB) instead of stderr")
	_ = fs.Parse(args)

	cfg, err := config.Load(*dataDir)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *name != "" {
		cfg.Name = *name
	}
	if *peerListen != "" {
		cfg.PeerListen = *peerListen
	}
	if *relayURL != "" {
		cfg.RelayURL = *relayURL
	}
	level := slog.LevelInfo
	if os.Getenv("TELETYPE_LOG") == "debug" {
		level = slog.LevelDebug
	}
	var out io.Writer = os.Stderr
	if *logFile != "" {
		lf, err := logfile.Open(*logFile, 0)
		if err != nil {
			return fmt.Errorf("log file: %w", err)
		}
		defer lf.Close()
		out = lf
		// Panics bypass the logger; keep them next to the log (teletypew.exe has no
		// console to print them to).
		if crash, err := os.OpenFile(*logFile+".crash", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_ = debug.SetCrashOutput(crash, debug.CrashOptions{})
			_ = crash.Close()
		}
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
	err = daemon.RunWith(ctx, cfg, log, daemon.Options{Service: *asService})
	if errors.Is(err, daemon.ErrRestart) {
		log.Info("starting the new release")
		if runtime.GOOS == "windows" {
			// Nothing restarts a program from the Run key, so start the new binary (it
			// was swapped in under the same name) before exiting.
			exe, xerr := os.Executable()
			if xerr != nil {
				return xerr
			}
			return service.Detach(exe, os.Args[1:])
		}
		// systemd (Restart=always) and launchd (KeepAlive) start it again.
		return nil
	}
	return err
}

func runID(args []string) error {
	fs := flag.NewFlagSet("id", flag.ExitOnError)
	dataDir := dataDirFlag(fs)
	_ = fs.Parse(args)
	cfg, err := config.Load(*dataDir)
	if err != nil {
		return err
	}
	ident, err := identity.Load(cfg.KeyPath())
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no node key in %s; start the node once with `teletype daemon`", cfg.DataDir)
	}
	if err != nil {
		return err
	}
	fmt.Println(ident.ID())
	return nil
}

func apiAddr() string {
	if a := os.Getenv("TELETYPE_ADDR"); a != "" {
		return strings.TrimRight(a, "/")
	}
	return "http://" + config.DefaultListen
}

var httpClient = &http.Client{Timeout: 2 * time.Minute}

func clients() (teletypev1connect.NodeServiceClient, teletypev1connect.KnowledgeServiceClient) {
	return teletypev1connect.NewNodeServiceClient(httpClient, apiAddr()),
		teletypev1connect.NewKnowledgeServiceClient(httpClient, apiAddr())
}

func networkClient() teletypev1connect.NetworkServiceClient {
	return teletypev1connect.NewNetworkServiceClient(httpClient, apiAddr())
}

func runStatus(ctx context.Context) error {
	nodeClient, kbClient := clients()
	info, err := nodeClient.GetNodeInfo(ctx, connect.NewRequest(&teletypev1.GetNodeInfoRequest{}))
	if err != nil {
		return fmt.Errorf("can't reach daemon at %s: %w", apiAddr(), err)
	}
	st, err := kbClient.GetStatus(ctx, connect.NewRequest(&teletypev1.GetStatusRequest{}))
	if err != nil {
		return err
	}
	n := info.Msg.GetNode()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "node\t%s\n", n.GetNodeId())
	fmt.Fprintf(w, "name\t%s\n", n.GetName())
	fmt.Fprintf(w, "version\t%s (%s/%s)\n", n.GetVersion(), n.GetOs(), n.GetArch())
	fmt.Fprintf(w, "up since\t%s\n", n.GetStartedAt().AsTime().Local().Format(time.DateTime))
	if u := n.GetUpdateAvailable(); u != "" {
		fmt.Fprintf(w, "update\t%s is out; run `teletype update`\n", u)
	}
	fmt.Fprintf(w, "kb entries\t%d\n", st.Msg.GetTotalEntries())
	authors := make([]string, 0, len(st.Msg.GetVersionVector()))
	for a := range st.Msg.GetVersionVector() {
		authors = append(authors, a)
	}
	sort.Strings(authors)
	for _, a := range authors {
		label := a
		if a == n.GetNodeId() {
			label += " (this node)"
		}
		fmt.Fprintf(w, "  log\t%s @ %d\n", label, st.Msg.GetVersionVector()[a])
	}
	return w.Flush()
}

func runKB(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: teletype kb add|ls ...")
	}
	_, kbClient := clients()
	switch args[0] {
	case "add":
		if len(args) < 2 {
			return errors.New("usage: teletype kb add KIND [JSON]")
		}
		var payload []byte
		if len(args) >= 3 {
			payload = []byte(strings.Join(args[2:], " "))
		} else {
			var err error
			if payload, err = readStdin(); err != nil {
				return err
			}
		}
		if len(payload) > 0 && !json.Valid(payload) {
			return errors.New("payload is not valid JSON")
		}
		res, err := kbClient.Append(ctx, connect.NewRequest(&teletypev1.AppendRequest{Kind: args[1], Payload: payload}))
		if err != nil {
			return err
		}
		e := res.Msg.GetEntry()
		fmt.Printf("appended %s #%d\n", e.GetKind(), e.GetSeq())
		return nil
	case "ls":
		fs := flag.NewFlagSet("kb ls", flag.ExitOnError)
		kind := fs.String("kind", "", "only entries of this kind")
		limit := fs.Uint("limit", 20, "max entries")
		_ = fs.Parse(args[1:])
		res, err := kbClient.List(ctx, connect.NewRequest(&teletypev1.ListRequest{Kind: *kind, Limit: uint32(*limit)}))
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "TIME\tAUTHOR\tSEQ\tKIND\tPAYLOAD")
		for _, e := range res.Msg.GetEntries() {
			author := e.GetAuthor()
			if id, err := identity.ParseNodeID(author); err == nil {
				author = id.Short()
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
				kb.HLCTime(e.GetHlc()).Local().Format(time.DateTime), author, e.GetSeq(), e.GetKind(), truncate(string(e.GetPayload()), 80))
		}
		return w.Flush()
	}
	return fmt.Errorf("unknown kb command %q", args[0])
}

func readStdin() ([]byte, error) {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice != 0 {
		return nil, nil // interactive terminal: no payload
	}
	var b strings.Builder
	buf := make([]byte, 32*1024)
	for {
		n, err := os.Stdin.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
		if b.Len() > kb.MaxPayloadLen {
			return nil, fmt.Errorf("payload larger than %d bytes", kb.MaxPayloadLen)
		}
	}
	return []byte(strings.TrimSpace(b.String())), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

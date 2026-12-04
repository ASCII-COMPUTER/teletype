// Package daemon wires the runtime together and runs it.
package daemon

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/api"
	"github.com/ascii-computer/teletype/apps/runtime/internal/backup"
	"github.com/ascii-computer/teletype/apps/runtime/internal/cloud"
	"github.com/ascii-computer/teletype/apps/runtime/internal/config"
	"github.com/ascii-computer/teletype/apps/runtime/internal/harness"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/network"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
	"github.com/ascii-computer/teletype/apps/runtime/internal/policy"
	"github.com/ascii-computer/teletype/apps/runtime/internal/push"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
	"github.com/ascii-computer/teletype/apps/runtime/internal/tools"
	"github.com/ascii-computer/teletype/apps/runtime/internal/update"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
	"github.com/ascii-computer/teletype/apps/runtime/internal/webui"
)

// ErrRestart is returned by RunWith when the node stopped so that a newly installed
// release can start in its place.
var ErrRestart = errors.New("restarting to run the new release")

// Options are how the node was started.
type Options struct {
	// Service is set when a service manager runs the node (`teletype service`). It
	// then installs new releases by itself (unless the config turns that off) and
	// returns ErrRestart to have the new binary started.
	Service bool
}

// Run starts the node and blocks until ctx is cancelled.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	return RunWith(ctx, cfg, log, Options{})
}

// RunWith is Run with options.
func RunWith(ctx context.Context, cfg *config.Config, log *slog.Logger, opts Options) error {
	if err := config.CheckListen(cfg.Listen); err != nil {
		return err
	}
	if err := config.CheckRelayURL(cfg.RelayURL); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	ident, created, err := identity.LoadOrCreate(cfg.KeyPath())
	if err != nil {
		return fmt.Errorf("node key: %w", err)
	}
	if created {
		log.Info("generated new node identity", "path", cfg.KeyPath())
	}
	store, err := kb.Open(cfg.KBPath(), ident)
	if err != nil {
		return fmt.Errorf("knowledge base: %w", err)
	}
	defer store.Close()
	state, err := network.LoadState(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("network state: %w", err)
	}

	// External harnesses (Claude Code, Codex) are capabilities, so specialists on them
	// are placed where they can run.
	harnesses := harness.Detect(cfg.HarnessHost, cfg.HarnessCLIs, log.With("component", "harness"))
	if harnesses != nil {
		harnesses.Auth = cfg.HarnessAuth
	}
	capabilities := specialist.DetectCapabilities(append(slices.Clone(cfg.Capabilities), harnesses.Capabilities()...))

	// Surfaces (phones, desktop apps, browsers) reach the node's API over surface links
	// on the peer port, directly or through the relay. The handler is set below, once
	// the services exist.
	surfaceKey, err := surface.StaticKey(ident.Signer().(ed25519.PrivateKey))
	if err != nil {
		return err
	}
	surfaceLinks := &surface.Server{Static: surfaceKey, Log: log.With("component", "surface")}
	peers, err := peer.New(peer.Config{
		Identity:     ident,
		Store:        store,
		State:        state,
		Name:         cfg.Name,
		ListenAddr:   cfg.PeerListen,
		Advertise:    cfg.Advertise,
		RelayURL:     cfg.RelayURL,
		DisableLAN:   cfg.DisableLAN,
		Capabilities: capabilities,
		Log:          log.With("component", "peer"),
		Surfaces:     surfaceLinks,
	})
	if err != nil {
		return err
	}
	providers, err := providerRegistry(cfg)
	if err != nil {
		return err
	}
	defaultModel := cfg.DefaultModel
	if defaultModel == "" {
		defaultModel = DefaultModel
	}
	if _, _, err := providers.Resolve(defaultModel); err != nil {
		return fmt.Errorf("default_model: %w", err)
	}
	if cfg.RouterModel != "" {
		if _, _, err := providers.Resolve(cfg.RouterModel); err != nil {
			return fmt.Errorf("router_model: %w", err)
		}
	}
	if cfg.RunbookModel != "" {
		if _, _, err := providers.Resolve(cfg.RunbookModel); err != nil {
			return fmt.Errorf("runbook_model: %w", err)
		}
	}
	workDir := cfg.WorkDir
	if workDir == "" {
		if workDir, err = os.UserHomeDir(); err != nil {
			return err
		}
	}
	// Listen before starting agents: harnesses reach the MCP bridge on this address.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	sessions, err := agent.OpenStore(cfg.AgentDBPath())
	if err != nil {
		return fmt.Errorf("agent sessions: %w", err)
	}
	defer sessions.Close()
	surfaces := &surface.Registry{Store: store, Trusted: func(ctx context.Context, author identity.NodeID) bool {
		if author == ident.ID() {
			return true
		}
		mem, err := peers.Membership(ctx)
		return err == nil && mem.Has(author)
	}, OnAppend: peers.NotifyPeers}
	var onAsk func(agent.Info, agent.Event)
	if !cfg.DisablePush {
		notifier := &push.Notifier{Registry: surfaces, URL: cfg.PushURL, Log: log.With("component", "push")}
		onAsk = notifier.Approvals(ident.ID().String(), cfg.Name)
	}
	// The thread service is made after the agents, which post to its board.
	var threadSvc *api.ThreadService
	postBoard := func(ctx context.Context, p agent.BoardPost) (string, error) {
		if threadSvc == nil {
			return "", errors.New("the board isn't ready yet")
		}
		return threadSvc.PostBoard(ctx, p)
	}
	maxRunning := cfg.MaxRunningSessions
	switch {
	case maxRunning == 0:
		maxRunning = 4
	case maxRunning < 0:
		maxRunning = 0
	}
	agents, err := agent.NewManager(agent.Config{
		Store:               sessions,
		KB:                  store,
		Providers:           providers,
		DefaultModel:        defaultModel,
		Effort:              cfg.Effort,
		WorkDir:             workDir,
		Tools:               tools.Default(),
		Policy:              policy.Rules{Allow: cfg.Policy.Allow, Ask: cfg.Policy.Ask, Deny: cfg.Policy.Deny},
		NodeName:            cfg.Name,
		OnAppend:            peers.NotifyPeers,
		OnAsk:               onAsk,
		Self:                specialist.Node{ID: ident.ID(), Name: cfg.Name, Capabilities: capabilities},
		Members:             memberNodes(peers, ident.ID(), cfg.Name, capabilities),
		RouterModel:         cfg.RouterModel,
		RemotePolicy:        policy.Rules{Allow: cfg.RemotePolicy.Allow, Ask: cfg.RemotePolicy.Ask, Deny: cfg.RemotePolicy.Deny},
		Remote:              &api.PeerSessions{Peers: peers, Store: sessions},
		RunbookModel:        cfg.RunbookModel,
		DisableAutoRunbooks: cfg.DisableAutoRunbooks,
		Harness:             harnesses,
		BridgeURL:           "http://" + ln.Addr().String() + api.MCPPath,
		PostBoard:           postBoard,
		Log:                 log.With("component", "agent"),
	})
	if err != nil {
		return err
	}
	defer agents.Close()

	// Other nodes reach this node's agent API over the peer link (members only).
	peers.Handle(teletypev1connect.NewAgentServiceHandler(&api.AgentService{
		Agents: agents, Self: ident.ID(), SelfName: cfg.Name,
		ForPeers: true, RefuseRemote: cfg.DisableRemoteSessions, MaxRunning: maxRunning,
	}))
	if err := peers.Listen(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// New releases: a service installs them and restarts; otherwise the node only
	// says one is out (in GetNodeInfo and the log).
	var restarting atomic.Bool
	updates := &update.Checker{
		Client:  &update.Client{Repo: updateRepo(cfg)},
		Current: version.String(),
		Apply:   opts.Service && !cfg.DisableAutoUpdate,
		Restart: func() { restarting.Store(true); cancel() },
		Log:     log.With("component", "update"),
	}
	if dir, err := update.InstallDir(); err == nil {
		update.Cleanup(dir) // what a previous update on Windows couldn't delete
	}
	if !cfg.DisableUpdateCheck {
		go updates.Run(ctx)
	}

	nodeSvc := &api.NodeService{ID: ident.ID(), Name: cfg.Name, StartedAt: time.Now(), Service: opts.Service, UpdateAvailable: updates.Available}
	knowledgeSvc := &api.KnowledgeService{Store: store, OnAppend: peers.NotifyPeers}
	// Encrypted backups of the KB on the hosted relay's control plane, when turned on.
	backups := &backup.Service{
		KeyPath:   filepath.Join(cfg.DataDir, backup.KeyFile),
		Store:     store,
		NetworkID: state.ID,
		Cloud: func() *cloud.Client {
			c, _ := peers.Cloud()
			return c
		},
		Log: log.With("component", "backup"),
	}
	go backups.Run(ctx)
	networkSvc := &api.NetworkService{Peers: peers, State: state, Backups: backups}
	agentSvc := &api.AgentService{Agents: agents, Self: ident.ID(), SelfName: cfg.Name, Peers: peers, MaxRunning: maxRunning}
	surfaceSvc := &api.SurfaceService{
		Registry:      surfaces,
		Self:          ident.ID(),
		SelfName:      cfg.Name,
		NetworkID:     state.ID,
		Addrs:         peers.AdvertisedAddrs,
		Relays:        peers.AdvertisedRelays,
		EnsureNetwork: peers.EnsureNetwork,
	}
	threadSvc = &api.ThreadService{Agents: agentSvc, KB: store, OnAppend: peers.NotifyPeers, Log: log.With("component", "board")}
	go threadSvc.RunBoard(ctx)
	surfaceLinks.Handler = api.NewSurfaceHandler(nodeSvc, knowledgeSvc, networkSvc, agentSvc, threadSvc, surfaceSvc)
	handler := api.NewHandler(nodeSvc, knowledgeSvc, networkSvc, agentSvc, threadSvc, surfaceSvc, webui.Handler())
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	log.Info("teletype node running",
		"node", ident.ID().String(),
		"name", cfg.Name,
		"version", version.String(),
		"api", "http://"+ln.Addr().String(),
		"peer", peers.Addr().String(),
		"network", state.ID(),
		"harnesses", harnesses.Capabilities(),
		"data", cfg.DataDir,
	)

	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	go func() { errc <- peers.Run(ctx) }()

	select {
	case err = <-errc:
		cancel()
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if serr := srv.Shutdown(shutdownCtx); serr != nil && !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if err == nil && restarting.Load() {
		return ErrRestart
	}
	return err
}

func updateRepo(cfg *config.Config) string {
	if r := os.Getenv("TELETYPE_REPO"); r != "" {
		return r
	}
	return cfg.UpdateRepo
}

// Package daemon wires the runtime together and runs it.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/api"
	"github.com/ascii-computer/teletype/apps/runtime/internal/config"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/kb"
	"github.com/ascii-computer/teletype/apps/runtime/internal/version"
	"github.com/ascii-computer/teletype/apps/runtime/internal/webui"
)

// Run starts the node and blocks until ctx is cancelled.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if err := config.CheckListen(cfg.Listen); err != nil {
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

	handler := api.NewHandler(
		&api.NodeService{ID: ident.ID(), Name: cfg.Name, StartedAt: time.Now()},
		&api.KnowledgeService{Store: store},
		webui.Handler(),
	)
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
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
		"data", cfg.DataDir,
	)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

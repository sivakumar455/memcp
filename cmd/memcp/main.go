// memcp is an agent memory system for MCP (Model Context Protocol).
// It provides persistent memory, persona/soul files, skill evolution,
// and optional background daemon capabilities for AI coding assistants.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/sivakumar455/memcp/internal/config"
	"github.com/sivakumar455/memcp/internal/daemon"
	"github.com/sivakumar455/memcp/internal/embedding"
	"github.com/sivakumar455/memcp/internal/engine"
	"github.com/sivakumar455/memcp/internal/gateway"
	"github.com/sivakumar455/memcp/internal/logger"
	mcpserver "github.com/sivakumar455/memcp/internal/mcp"
	"github.com/sivakumar455/memcp/internal/memory"
	"github.com/sivakumar455/memcp/internal/observation"
	"github.com/sivakumar455/memcp/internal/shim"
	"github.com/sivakumar455/memcp/internal/webui"

	// Upstream extension (public example)
	extWebhook "github.com/sivakumar455/memcp/extensions/webhook"
)

var Version = "dev"

// Extension hook points — set by extensions_site.go (build tag: site)
var (
	siteRegisterFn func(d *daemon.Daemon, cfg *config.Config)
	siteWebhookFn  func(cfg *config.Config, d *daemon.Daemon) http.Handler
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "memcp",
		Short: "Agent memory system for MCP",
		Long: `memcp provides persistent memory, persona/soul files, skill evolution,
and background task management for AI coding assistants via MCP.`,
		RunE: runStandalone,
		Args: cobra.ArbitraryArgs,
	}

	rootCmd.Flags().String("config", "", "Config name (overrides MEMCP_CONFIG env var)")
	rootCmd.Flags().String("data-dir", "", "Data directory (overrides MEMCP_DATA_DIR env var)")
	rootCmd.Flags().Bool("daemon", false, "Enable daemon add-on (background task polling)")
	rootCmd.Flags().Bool("shim", false, "Run in shim mode (transparent observation)")
	rootCmd.Flags().String("name", "", "Backend name for shim mode")
	rootCmd.Flags().Bool("http", false, "Start the HTTP Gateway server on 127.0.0.1:8787")

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("memcp %s\n", Version)
		},
	}

	dashboardCmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Launch the memcp live dashboard",
		RunE:  runDashboard,
	}

	reindexCmd := &cobra.Command{
		Use:   "reindex-embeddings",
		Short: "Re-generate vector embeddings for all findings using the current provider",
		RunE:  runReindex,
	}
	reindexCmd.Flags().Bool("dry-run", false, "Show count of findings that would be re-embedded without making changes")

	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(dashboardCmd)
	rootCmd.AddCommand(reindexCmd)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func runStandalone(cmd *cobra.Command, args []string) error {
	dataDir, _ := cmd.Flags().GetString("data-dir")
	if dataDir == "" {
		dataDir = os.Getenv("MEMCP_DATA_DIR")
	}

	if cfgName, _ := cmd.Flags().GetString("config"); cfgName != "" {
		os.Setenv("MEMCP_CONFIG", cfgName)
	}

	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			dataDir = filepath.Join(home, ".memcp")
		} else {
			dataDir = "."
		}
	}

	cfg, err := config.Load(dataDir)
	if err != nil {
		fmt.Printf("Warning: failed to load config: %v\n", err)
	}

	logger.Setup(cfg.Logging.Level, cfg.Logging.Dir)

	// Shim mode
	isShim, _ := cmd.Flags().GetBool("shim")
	if isShim {
		backendName, _ := cmd.Flags().GetString("name")
		if backendName == "" && len(args) > 0 {
			backendName = args[0]
		}

		slog.Info("memcp starting", "version", Version, "mode", "shim", "backend", backendName)

		eng, err := engine.NewObserverOnly(cfg)
		if err != nil {
			return fmt.Errorf("initializing observer engine: %w", err)
		}
		defer eng.Close()

		obs := observation.New(eng.Store, eng.MemMgr, cfg.Observation, nil)
		return shim.RunShim(args, obs, backendName)
	}

	slog.Info("memcp starting", "version", Version, "mode", "standalone")

	eng, err := engine.New(cfg)
	if err != nil {
		return fmt.Errorf("initializing engine: %w", err)
	}
	defer eng.Close()

	// Daemon mode
	isDaemon, _ := cmd.Flags().GetBool("daemon")
	var d *daemon.Daemon
	if isDaemon || cfg.Daemon.Enabled || os.Getenv("MEMCP_DAEMON") == "true" {
		lock, ok := daemon.TryAcquireDaemonLock(dataDir)
		if !ok {
			slog.Warn("Another memcp daemon is running, skipping daemon scheduler")
		} else {
			defer lock.Release()

			saveFn := func(key, content, tags string, importance int) error {
				_, err := eng.MemMgr.SaveExplicit(key, content, tags, importance, "", "daemon", "daemon")
				return err
			}

			d = daemon.New(cfg.Daemon, eng.Store, saveFn)

			registerExtensions(d, cfg)

			ctx := context.Background()
			if err := d.Start(ctx); err != nil {
				slog.Error("daemon start failed", "error", err)
			} else {
				defer d.Stop()

				eng.TaskSummaryFn = func() string {
					s, _ := d.TaskStore().PendingSummary(10)
					return s
				}
			}
		}
	}

	// HTTP Gateway
	isHTTP, _ := cmd.Flags().GetBool("http")
	if isHTTP || cfg.Gateway.Enabled {
		lock, ok := gateway.TryAcquireGatewayLock(dataDir)
		if !ok {
			slog.Warn("Another memcp gateway is running, skipping HTTP Gateway")
		} else {
			defer lock.Release()

			gw := gateway.NewServer(cfg.Gateway, eng.Store, eng.MemMgr, eng.Persona, eng.EvoEngine)

			if d != nil && siteWebhookFn != nil {
				if handler := siteWebhookFn(cfg, d); handler != nil {
					gw.SetWebhookHandler("/webhook/bitbucket", handler)
				}
			}

			go func() {
				if err := gw.Start(); err != nil && err != http.ErrServerClosed {
					slog.Error("gateway start failed", "error", err)
					os.Exit(1)
				}
			}()
		}
	}

	// MCP server
	srv := mcpserver.New(eng, Version)

	if d != nil {
		srv.RegisterTaskTools()
	}

	srv.RegisterWorkflowTools()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		slog.Info("shutting down...")
		cancel()
	}()

	return srv.Run(ctx)
}

// registerExtensions conditionally registers extension watchers based on config.
func registerExtensions(d *daemon.Daemon, cfg *config.Config) {
	// Webhook is always available (upstream example extension).
	_ = extWebhook.NewWatcher

	// Site extensions — populated at compile time via build tags (see extensions_site.go).
	if siteRegisterFn != nil {
		siteRegisterFn(d, cfg)
	}
}

func runReindex(cmd *cobra.Command, args []string) error {
	dataDir, _ := cmd.Flags().GetString("data-dir")
	if dataDir == "" {
		dataDir = os.Getenv("MEMCP_DATA_DIR")
	}
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			dataDir = filepath.Join(home, ".memcp")
		} else {
			dataDir = "."
		}
	}

	cfg, err := config.Load(dataDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	logger.Setup(cfg.Logging.Level, cfg.Logging.Dir)

	if !cfg.Memory.VectorSearch.Enabled {
		fmt.Println("Vector search is disabled in configuration. Nothing to reindex.")
		return nil
	}

	store, err := memory.NewStore(cfg.Memory.DBPath)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer store.Close()

	embedder, err := embedding.NewProvider(cfg.Memory.VectorSearch)
	if err != nil {
		return fmt.Errorf("failed to initialize embedding provider: %w", err)
	}
	if embedder != nil {
		defer embedder.Close()
	}

	providerName := embedding.ProviderName(cfg.Memory.VectorSearch)
	adapter := &reindexStoreAdapter{store: store}
	reindexer := embedding.NewReindexer(adapter, embedder, providerName)

	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if dryRun {
		count, err := reindexer.DryRun(false)
		if err != nil {
			return fmt.Errorf("dry run failed: %w", err)
		}
		fmt.Printf("Would re-embed %d findings using provider %q\n", count, providerName)
		return nil
	}

	fmt.Printf("Re-indexing all findings with provider %q...\n", providerName)
	count, err := reindexer.ReindexAll(false)
	if err != nil {
		return fmt.Errorf("reindex failed: %w", err)
	}

	fmt.Printf("Successfully re-indexed %d findings.\n", count)
	return nil
}

// reindexStoreAdapter wraps *memory.Store to satisfy embedding.ReindexStore.
type reindexStoreAdapter struct {
	store *memory.Store
}

func (a *reindexStoreAdapter) GetMeta(key string) string {
	return a.store.GetMeta(key)
}

func (a *reindexStoreAdapter) SetMeta(key, value string) error {
	return a.store.SetMeta(key, value)
}

func (a *reindexStoreAdapter) FindingsForReindex(onlyNulls bool) ([]embedding.ReindexFinding, error) {
	findings, err := a.store.FindingsForReindex(onlyNulls)
	if err != nil {
		return nil, err
	}
	result := make([]embedding.ReindexFinding, len(findings))
	for i, f := range findings {
		result[i] = embedding.ReindexFinding{
			ID:      f.ID,
			Key:     f.Key,
			Content: f.Content,
		}
	}
	return result, nil
}

func (a *reindexStoreAdapter) UpdateFindingEmbedding(id string, emb []float32) error {
	return a.store.UpdateFindingEmbedding(id, emb)
}

func runDashboard(cmd *cobra.Command, args []string) error {
	dataDir, _ := cmd.Flags().GetString("data-dir")
	if dataDir == "" {
		dataDir = os.Getenv("MEMCP_DATA_DIR")
	}
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			dataDir = filepath.Join(home, ".memcp")
		} else {
			dataDir = "."
		}
	}

	cfg, err := config.Load(dataDir)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	logger.Setup(cfg.Logging.Level, cfg.Logging.Dir)

	eng, err := engine.New(cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize engine: %w", err)
	}
	defer eng.Close()

	srv, err := webui.NewServer(cfg, eng.Store)
	if err != nil {
		return fmt.Errorf("failed to initialize web ui: %w", err)
	}

	srv.SetPersona(eng.Persona)
	srv.SetEvolution(eng.EvoEngine)
	srv.SetWorkflows(eng.Workflows)

	// Always create a read-only daemon handle so the dashboard can show tasks
	// from the shared SQLite DB, regardless of whether a daemon process is running.
	saveFn := func(key, content, tags string, importance int) error {
		_, err := eng.MemMgr.SaveExplicit(key, content, tags, importance, "", "daemon", "daemon")
		return err
	}
	d := daemon.New(cfg.Daemon, eng.Store, saveFn)
	srv.SetDaemon(d)
	slog.Info("dashboard: task store connected (read-only, tasks populated by daemon process)")

	addr := "127.0.0.1:8788"
	fmt.Printf("\n  memcp dashboard → http://%s\n\n", addr)
	return srv.Start(addr)
}

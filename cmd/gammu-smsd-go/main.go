package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/notifier"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

var (
	version = "dev"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to YAML configuration file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("gammu-smsd-go %s\n", version)
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.Log.Level)
	slog.SetDefault(logger)

	logger.Info("starting gammu-smsd-go",
		"version", version,
		"config", *configPath,
		"devices", len(cfg.Devices),
		"inbox_storage_mode", cfg.MySQL.InboxStorageMode,
		"telegram_enabled", cfg.Telegram.IsEnabled(),
	)

	// Initialize libgammu locales once on the main thread before spawning worker goroutines.
	gammu.InitGlobal()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.OpenMySQL(ctx, cfg.MySQL)
	if err != nil {
		logger.Error("connect to MySQL failed", "error", err)
		os.Exit(1)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			logger.Warn("close MySQL connection failed", "error", closeErr)
		}
	}()
	logger.Info("connected to MySQL successfully", "auto_migrate", cfg.MySQL.AutoMigrateEnabled())

	var disp *notifier.Dispatcher
	var tgClient *notifier.TelegramClient
	var triggerFn func()
	if cfg.Telegram.IsEnabled() {
		tgClient, err = notifier.NewTelegramClient(cfg.Telegram)
		if err != nil {
			logger.Error("initialize Telegram client failed", "error", err)
			os.Exit(1)
		}
		disp = notifier.NewDispatcher(
			st,
			tgClient,
			logger.With("component", "telegram"),
			cfg.Telegram.MaxRetries,
			cfg.Telegram.RetryScanInterval,
		)
		disp.Start(ctx)
		triggerFn = disp.Trigger
	}

	factory := gammu.NewFactory()
	mgr := worker.NewManager(cfg, factory, st, logger.With("component", "tty"), worker.WorkerOptions{
		GammuDebug:          cfg.Log.GammuDebug,
		EnqueueSMSPush:      cfg.Telegram.IsEnabled(),
		NotifyDeviceEvents:  cfg.Telegram.IsEnabled() && cfg.Telegram.NotifyDeviceEventsEnabled(),
		DeviceAlertCooldown: cfg.Telegram.DeviceAlertCooldown,
		TriggerNotifier:     triggerFn,
		LockOSThread:        true,
	})
	if err := mgr.LoadAliasesFromStore(ctx); err != nil {
		logger.Warn("load persisted SIM aliases from MySQL failed, continuing with config profiles only", "error", err)
	}
	mgr.Start(ctx)

	var cmdHandler *notifier.CommandHandler
	if cfg.Telegram.CommandsAreEnabled() && tgClient != nil {
		ctrl := &daemonController{
			mgr:       mgr,
			store:     st,
			version:   version,
			inboxMode: cfg.MySQL.InboxStorageMode,
		}
		cmdHandler = notifier.NewCommandHandler(
			cfg.Telegram,
			tgClient,
			ctrl,
			logger.With("component", "tg_commands"),
		)
		cmdHandler.Start(ctx)
	}

	<-ctx.Done()
	logger.Info("shutdown signal received, stopping Telegram commands, TTY workers, and dispatcher")

	if cmdHandler != nil {
		cmdHandler.Wait()
	}
	mgr.Wait()
	if disp != nil {
		disp.Wait()
	}

	logger.Info("gammu-smsd-go stopped cleanly")
}

type daemonController struct {
	mgr       *worker.Manager
	store     store.Store
	version   string
	inboxMode string
}

func (c *daemonController) StartedAt() time.Time                     { return c.mgr.StartedAt() }
func (c *daemonController) Version() string                          { return c.version }
func (c *daemonController) InboxStorageMode() string                 { return c.inboxMode }
func (c *daemonController) DeviceSnapshots() []worker.DeviceStatusSnapshot { return c.mgr.Snapshots() }
func (c *daemonController) QueueStats(ctx context.Context) (store.QueueStats, error) {
	return c.store.GetQueueStats(ctx)
}
func (c *daemonController) SendSMS(ctx context.Context, selector, recipient, text, creatorID string) (worker.SendSMSOutcome, error) {
	return c.mgr.SendSMS(ctx, selector, recipient, text, creatorID)
}
func (c *daemonController) BindSIMAlias(ctx context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error) {
	return c.mgr.BindSIMAlias(ctx, selector, alias, label)
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: lvl,
	}))
}

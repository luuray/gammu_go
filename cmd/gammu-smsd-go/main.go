package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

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
	var triggerFn func()
	if cfg.Telegram.IsEnabled() {
		tgClient, err := notifier.NewTelegramClient(cfg.Telegram)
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
	mgr.Start(ctx)

	<-ctx.Done()
	logger.Info("shutdown signal received, stopping TTY workers and Telegram dispatcher")

	mgr.Wait()
	if disp != nil {
		disp.Wait()
	}

	logger.Info("gammu-smsd-go stopped cleanly")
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

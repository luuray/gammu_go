package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/notifier"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/wizard"
	"github.com/luuray/gammu_go/internal/worker"
)

var (
	version = "dev"
)

func main() {
	rawArgs := os.Args[1:]
	if len(rawArgs) == 1 && (rawArgs[0] == "-h" || rawArgs[0] == "--help") {
		rawArgs = []string{"help"}
	}
	if subcmd, subArgs, ok := extractWizardOrScanArgs(rawArgs); ok {
		var code int
		if wizard.IsWizardSubcommand(subcmd) {
			if strings.EqualFold(subcmd, "rebind") {
				subArgs = append(subArgs, "-only", "rebind")
			}
			// RunWizardCLI manages SIGINT (double Ctrl-C to abort) and SIGTERM directly.
			code = wizard.RunWizardCLI(context.Background(), subArgs, os.Stdin, os.Stdout, os.Stderr, version, nil)
		} else {
			cliCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			code = wizard.RunScanCLI(cliCtx, subArgs, os.Stdout, os.Stderr, nil)
			stop()
		}
		os.Exit(code)
	}
	if shouldDispatchCLI(rawArgs) {
		cliCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		code := control.RunCLI(cliCtx, rawArgs, os.Stdin, os.Stdout, os.Stderr, version, nil)
		stop()
		os.Exit(code)
	}

	// Support optional explicit "serve" / "daemon" subcommand while preserving default flag usage.
	daemonArgs := rawArgs
	if len(daemonArgs) > 0 && (strings.EqualFold(daemonArgs[0], "serve") || strings.EqualFold(daemonArgs[0], "daemon")) {
		daemonArgs = daemonArgs[1:]
	}

	fs := flag.NewFlagSet("gammu-smsd-go", flag.ExitOnError)
	configPath := fs.String("config", "config.yaml", "path to YAML configuration file")
	showVersion := fs.Bool("version", false, "print version and exit")
	_ = fs.Parse(daemonArgs)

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
		logger.Error("initialize MySQL store failed", "error", err)
		os.Exit(1)
	}
	st.SetLogger(logger.With("component", "mysql"))
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			logger.Warn("close MySQL connection failed", "error", closeErr)
		}
	}()
	if dbHealth := st.DBHealth(); dbHealth.Online {
		logger.Info("connected to MySQL successfully", "auto_migrate", cfg.MySQL.AutoMigrateEnabled())
	} else {
		logger.Warn("MySQL unavailable at startup; starting in degraded mode and auto-reconnecting in background",
			"error", dbHealth.LastError,
		)
	}

	var disp *notifier.Dispatcher
	var quiet *notifier.QuietHours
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
		triggerFn = disp.Trigger
	}

	factory := gammu.NewFactory()
	mgr := worker.NewManager(cfg, factory, st, logger.With("component", "tty"), worker.WorkerOptions{
		GammuDebug:          cfg.Log.GammuDebug,
		EnqueueSMSPush:      cfg.Telegram.IsEnabled(),
		NotifyDeviceEvents:  cfg.Telegram.IsEnabled() && cfg.Telegram.NotifyDeviceEventsEnabled(),
		DeviceAlertCooldown: cfg.Telegram.DeviceAlertCooldown,
		DeviceAlertDebounce: cfg.Telegram.DeviceAlertDebounce,
		TriggerNotifier:     triggerFn,
		LockOSThread:        true,
	})
	if disp != nil {
		quiet, err = disp.EnableQuietHours(cfg.Telegram.DND, st, mgr.Snapshots)
		if err != nil {
			logger.Error("initialize Telegram quiet hours failed", "error", err)
			os.Exit(1)
		}
		if st.DBHealth().Online {
			if err := quiet.Load(ctx); err != nil {
				logger.Warn("load quiet hours failed; dispatcher will retry", "error", err)
			}
		}
		disp.Start(ctx)
	}
	if st.DBHealth().Online {
		if err := mgr.LoadAliasesFromStore(ctx); err != nil {
			logger.Warn("load persisted SIM aliases from MySQL failed, continuing with config profiles only", "error", err)
		}
	}

	// Wire automatic MySQL reconnect callbacks and direct Telegram DB status alerts
	// (bypassing MySQL queue so admins are notified even while MySQL itself is down).
	var dbAlertMu sync.Mutex
	var lastDBDownAlert time.Time
	st.SetHooks(
		func(rCtx context.Context) {
			if err := mgr.LoadAliasesFromStore(rCtx); err != nil && rCtx.Err() == nil {
				logger.Warn("reload persisted SIM aliases after MySQL reconnect failed", "error", err)
			}
			if triggerFn != nil {
				triggerFn()
			}
		},
		func(online bool, reason string) {
			if !cfg.Telegram.IsEnabled() || !cfg.Telegram.NotifyDeviceEventsEnabled() || tgClient == nil {
				return
			}
			if !online {
				dbAlertMu.Lock()
				if !lastDBDownAlert.IsZero() && time.Since(lastDBDownAlert) < cfg.Telegram.DeviceAlertCooldown {
					dbAlertMu.Unlock()
					return
				}
				lastDBDownAlert = time.Now()
				dbAlertMu.Unlock()
			}
			var message string
			if online {
				message = "🟢 MySQL 数据库连接已恢复\n后台已自动刷新连接池并同步表结构，离线期间滞留在 SIM 卡的新短信与队列将自动补推。"
			} else {
				message = "🔴 MySQL 数据库连接已断开\n后台正在持续自动重连；断连期间收到的新短信会安全保留在 SIM 卡内不删除，待恢复后自动补入库。\n原因：" + reason
			}
			alertCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// A degraded startup may not have loaded Telegram overrides yet.
			if online {
				if err := quiet.Load(alertCtx); err != nil {
					logger.Warn("load quiet hours before MySQL recovery alert", "error", err)
				}
			}
			disp.DatabaseAlert(alertCtx, message)
		},
	)
	st.StartMonitor(ctx)
	mgr.Start(ctx)

	ctrl := &daemonController{
		mgr:       mgr,
		bindings:  config.NewBindingFile(*configPath, cfg),
		store:     st,
		version:   version,
		inboxMode: cfg.MySQL.InboxStorageMode,
	}

	var ctrlServer *control.Server
	if sockPath, enabled := control.ResolveDaemonSocketPath(cfg.Service.ControlSocket); enabled {
		sockMode, err := cfg.Service.ParseSocketFileMode()
		if err != nil {
			logger.Error("invalid control socket mode", "error", err)
			os.Exit(1)
		}
		ln, err := control.ListenUnixSafe(sockPath, sockMode)
		if err != nil {
			logger.Error("start local control unix socket failed", "socket", sockPath, "error", err)
			os.Exit(1)
		}
		ctrlServer = control.NewServer(ctrl, sockPath, logger.With("component", "control"))
		ctrlServer.Start(ln)
		logger.Info("local CLI control socket listening", "socket", sockPath, "mode", fmt.Sprintf("%04o", sockMode))
	}

	var cmdHandler *notifier.CommandHandler
	if cfg.Telegram.CommandsAreEnabled() && tgClient != nil {
		cmdHandler = notifier.NewCommandHandler(
			cfg.Telegram,
			tgClient,
			ctrl,
			logger.With("component", "tg_commands"),
		)
		cmdHandler.SetQuietHours(quiet)
		cmdHandler.Start(ctx)
	}

	<-ctx.Done()
	logger.Info("shutdown signal received, stopping control socket, Telegram commands, TTY workers, dispatcher, and DB monitor")

	if ctrlServer != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := ctrlServer.Shutdown(shutCtx); err != nil {
			logger.Warn("shutdown local control socket failed", "error", err)
		}
		cancel()
	}
	if cmdHandler != nil {
		cmdHandler.Wait()
	}
	mgr.Wait()
	if disp != nil {
		disp.Wait()
	}
	st.Wait()

	logger.Info("gammu-smsd-go stopped cleanly")
}

// extractWizardOrScanArgs checks whether argv invokes `wizard`/`init`/`setup`/`configure`/`rebind`
// or `scan`/`probe`, forwarding any leading global flags (-config, -socket, -json) into subArgs.
func extractWizardOrScanArgs(args []string) (string, []string, bool) {
	var prefix []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if wizard.IsSubcommand(a) {
				merged := make([]string, 0, len(prefix)+len(args)-i-1)
				merged = append(merged, prefix...)
				merged = append(merged, args[i+1:]...)
				return a, merged, true
			}
			return "", nil, false
		}
		prefix = append(prefix, a)
		switch a {
		case "-socket", "--socket", "-config", "--config":
			if i+1 < len(args) {
				i++
				prefix = append(prefix, args[i])
			}
		}
	}
	return "", nil, false
}

// shouldDispatchCLI inspects argv to determine whether the user invoked a CLI client
// subcommand (status/devices/usb/rescan/send/alias/version/help), allowing global
// flags like -socket, -config, or -json to appear before the subcommand.
func shouldDispatchCLI(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return control.IsCLISubcommand(a)
		}
		switch a {
		case "-socket", "--socket", "-config", "--config":
			i++ // skip flag value
		}
	}
	return false
}

type daemonController struct {
	mgr       *worker.Manager
	bindings  *config.BindingFile
	store     store.Store
	version   string
	inboxMode string
}

func (c *daemonController) StartedAt() time.Time                     { return c.mgr.StartedAt() }
func (c *daemonController) Version() string                          { return c.version }
func (c *daemonController) InboxStorageMode() string                 { return c.inboxMode }
func (c *daemonController) DBHealth() store.DBHealthSnapshot         { return c.store.DBHealth() }
func (c *daemonController) DeviceSnapshots() []worker.DeviceStatusSnapshot { return c.mgr.Snapshots() }
func (c *daemonController) ProbeSIM(ctx context.Context, port string) (gammu.SIMIdentity, error) {
	return c.mgr.ProbeSIM(ctx, port)
}
func (c *daemonController) RescanUSB(ctx context.Context) ([]worker.USBBinding, error) {
	return c.mgr.RescanUSB(ctx, wizard.ScanUSB, c.bindings.Save)
}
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

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"src.solsynth.dev/solsynth/maidcafe/internal/agent"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

type App struct {
	cfg           config.DaemonConfig
	audit         *AuditLogger
	executor      *WebhookExecutor
	ops           *nativeOpRunner
	metrics       *MetricsCollector
	publisher     *atomic.Pointer[CloudPublisher]
	relay         *WebhookRelay
	hub           *StreamHub
	alarms        *alarmEvaluator
	containers    *ContainersCollector
	composeStacks *composeStackStore
	// tasks holds the long native operations currently running as tasks, so a
	// client can follow one instead of waiting on the request that started it.
	tasks           *taskStore
	images          *ImagesCollector
	processes       *ProcessesCollector
	systemd         *SystemdCollector
	runtimes        *RuntimesCollector
	databaseMetrics *DatabaseMetricsCollector
	logs            *LogsCollector
	logAlerts       *logAlertEvaluator
	logUpload       *logUploadBuffer
	updateCheck     *updateChecker
	watched         *watchedProcessStore
	jobs            *jobRunner
	terminal        *terminalManager
	terminalRelay   *terminalRelay
	// agent is the coding-agent session module (`maidagent`): discovery of
	// agent CLIs running in tmux, their captured output and input, and the
	// file helpers the GUI needs.
	agent *agentManager
	// agentMgr runs provider-neutral structured/RPC/tmux sessions with
	// persisted history and normalized event streams.
	agentMgr *agent.Manager
	// agentRelay connects to the cloud's agent-operation relay (gRPC stream
	// with HTTPS polling fallback).
	agentRelay *agentRelay
	agentOpsMu sync.Mutex
	agentOps   map[string]context.CancelFunc
	// priv runs the root-capable helper for writes inside a privileged file
	// root. Nil when this host has no way to elevate (no sudo and not root);
	// a privileged write then reports that instead of failing on permissions.
	priv *privRunner
	// selfUpdate checks DistributionCenter for a newer daemon build, verifies
	// the artifact, installs it and signals Run to re-exec the new binary.
	selfUpdate *selfUpdater
	// stateVersion is the version recorded for the running executable by the
	// self-update state file, if one matches its digest. It overrides the
	// on-disk daemon.version across reloads.
	stateVersion string
	server       *http.Server
	listenerMu   sync.RWMutex
	listener     net.Listener
	// router is the daemon's HTTP surface; the gRPC bridge reuses it so both
	// transports share validation, module gating and response shapes.
	router *gin.Engine
	// grpcHTTP serves gRPC on the TCP listener via h2c; grpcSocket serves the
	// same service on the local Unix socket.
	grpcHTTP       *grpc.Server
	grpcSocket     *grpc.Server
	socketListener net.Listener
	logger         *slog.Logger
	// configPath is the TOML file the daemon was started with; empty means
	// environment-only configuration (hot reload and the config API are
	// disabled then).
	configPath string
	// rt holds the reloadable configuration slice; readers load it once per
	// request or tick, so a swap never tears a run in half.
	rt atomic.Pointer[reloadableConfig]
}

// publish returns the current cloud publisher, or nil when cloud publishing
// is not configured.
func (a *App) publish() *CloudPublisher {
	if a.publisher == nil {
		return nil
	}
	return a.publisher.Load()
}

// hasModule reports whether the startup module selection includes [name].
// Module selection is deliberately startup-only: route tables, collectors and
// relay loops are built once from it, while a module's inner policy switches
// stay hot-reloadable.
func (a *App) hasModule(name string) bool {
	return a != nil && a.cfg.Modules.Allows(name)
}

func NewApp(cfg config.DaemonConfig, logger *slog.Logger) (*App, error) {
	if err := (&config.Config{Daemon: cfg}).ValidateDaemon(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	modules := cfg.Modules
	appliedVersion := ""
	if version, ok := resolveAppliedVersion(cfg); ok {
		appliedVersion = version
		cfg.Version = version
	}

	var audit *AuditLogger
	if modules.Allows(config.ModuleAudit) {
		audit = NewAuditLogger(cfg.AuditPath, logger)
	}
	executor := NewWebhookExecutor(cfg)
	if !modules.Allows(config.ModuleWebhooks) {
		executor.SetHooks(nil, nil)
	}
	executor.SetAuditLogger(audit)

	publisherBox := &atomic.Pointer[CloudPublisher]{}
	publisher, err := NewCloudPublisher(cfg, logger)
	if err != nil {
		return nil, err
	}
	if publisher != nil {
		publisherBox.Store(publisher)
	}

	var metrics *MetricsCollector
	if modules.Allows(config.ModuleMetrics) {
		metrics, err = NewMetricsCollector(cfg, executor)
		if err != nil {
			return nil, fmt.Errorf("open metrics history: %w", err)
		}
	}

	runtimeProbe := &runtimeProbeState{}
	processTable := &processTableCache{}

	var priv *privRunner
	if modules.Allows(config.ModuleFiles) || modules.Allows(config.ModuleOperations) || modules.Allows(config.ModuleSelfUpdate) {
		priv = newPrivRunner()
	}
	var tasks *taskStore
	var ops *nativeOpRunner
	if modules.Allows(config.ModuleOperations) {
		tasks = newTaskStore()
		ops = &nativeOpRunner{
			executor:  executor,
			runtimes:  probeContainerRuntimes,
			publisher: publisherBox,
			tasks:     tasks,
		}
		ops.SetScriptTimeout(cfg.ScriptTimeout)
		if priv != nil {
			ops.SetPrivilegedPolicy(cfg.Priv, priv)
		}
	}

	var watchedStore *watchedProcessStore
	var historyStore *processHistoryStore
	var runtimes *RuntimesCollector
	if modules.Allows(config.ModuleRuntimes) {
		watchedStore = newWatchedProcessStore(cfg.WatchedProcessesFile, cfg.WatchedProcesses)
		historyDir := ""
		if strings.TrimSpace(cfg.MetricsHistoryPath) != "" {
			historyDir = filepath.Join(cfg.MetricsHistoryPath, "process-history")
		}
		historyStore = newProcessHistoryStore(historyDir, cfg.MetricsRetentionDays)
		runtimes = &RuntimesCollector{
			limit: cfg.ProcessesLimit, runtimes: cfg.Runtimes,
			watched: watchedStore, history: historyStore, table: processTable,
		}
	}

	var logStore *containerLogStore
	var logs *LogsCollector
	var logAlerts *logAlertEvaluator
	var logUpload *logUploadBuffer
	if modules.Allows(config.ModuleLogs) {
		logStore = newContainerLogStore(cfg.LogsDir, cfg.MetricsRetentionDays)
		logs = &LogsCollector{probe: runtimeProbe, store: logStore, logger: logger}
		logAlerts = newLogAlertEvaluator()
		logAlerts.SetAlerts(cfg.LogAlerts)
		logUpload = newLogUploadBuffer()
	}

	var composeStacks *composeStackStore
	if modules.Allows(config.ModuleCompose) {
		composeStacks = newComposeStackStore(cfg.Compose.StacksPath, logger)
		if ops != nil {
			ops.SetComposeStacks(composeStacks)
		}
	}

	var jobs *jobRunner
	if modules.Allows(config.ModuleJobs) {
		jobs = newJobRunner(executor, ops, publisherBox, logger)
		if !modules.Allows(config.ModuleNotifications) {
			jobs.notify = false
		}
	}
	var alarms *alarmEvaluator
	if modules.Allows(config.ModuleAlarms) {
		alarms = newAlarmEvaluator()
	}
	var hub *StreamHub
	if modules.Allows(config.ModuleStream) {
		hub = NewStreamHub()
	}

	var containers *ContainersCollector
	if modules.Allows(config.ModuleContainers) {
		containers = &ContainersCollector{probe: runtimeProbe}
	}
	var images *ImagesCollector
	if modules.Allows(config.ModuleImages) {
		images = &ImagesCollector{probe: runtimeProbe}
	}
	var processes *ProcessesCollector
	if modules.Allows(config.ModuleProcesses) {
		processes = &ProcessesCollector{limit: cfg.ProcessesLimit, table: processTable}
	}
	var systemd *SystemdCollector
	if modules.Allows(config.ModuleSystemd) {
		systemd = &SystemdCollector{}
	}
	var databaseMetrics *DatabaseMetricsCollector
	if modules.Allows(config.ModuleDatabase) {
		databaseMetrics = &DatabaseMetricsCollector{}
	}
	var terminal *terminalManager
	if modules.Allows(config.ModuleTerminal) {
		terminal = newTerminalManager(logger, audit)
	}
	var agentMgr *agent.Manager
	if modules.Allows(config.ModuleAgent) {
		agentMgr = agent.NewManager(cfg.Agent, logger)
	}

	app := &App{
		cfg:             cfg,
		audit:           audit,
		executor:        executor,
		ops:             ops,
		metrics:         metrics,
		publisher:       publisherBox,
		hub:             hub,
		alarms:          alarms,
		containers:      containers,
		composeStacks:   composeStacks,
		tasks:           tasks,
		images:          images,
		processes:       processes,
		systemd:         systemd,
		runtimes:        runtimes,
		databaseMetrics: databaseMetrics,
		logs:            logs,
		logAlerts:       logAlerts,
		logUpload:       logUpload,
		watched:         watchedStore,
		jobs:            jobs,
		terminal:        terminal,
		agentMgr:        agentMgr,
		priv:            priv,
		stateVersion:    appliedVersion,
		logger:          logger,
	}
	if modules.Allows(config.ModuleSelfUpdate) {
		app.selfUpdate = newSelfUpdater(app)
	}
	app.rt.Store(newReloadableConfig(cfg))
	if modules.Allows(config.ModuleAgent) {
		app.agent = newAgentManager(func() config.AgentConfig {
			return app.rt.Load().agent
		}, logger)
		app.agentOps = make(map[string]context.CancelFunc)
		app.agentRelay = newAgentRelay(app)
	}
	// The update checker resolves containers through the app's own container
	// snapshot, so it is wired after construction.
	if modules.Allows(config.ModuleUpdates) {
		app.updateCheck = newUpdateChecker(app.containersForRead, newRegistryClient())
	}
	if modules.Allows(config.ModuleWebhooks) || modules.Allows(config.ModuleOperations) {
		app.relay = NewWebhookRelay(publisherBox, executor, ops, logger)
	}
	// The relayed terminal is outbound, so it works in the stdio transport too;
	// it only exists when the operator enabled it and the daemon has a cloud to
	// poll. The policy is re-read from the reloadable snapshot on every use, so
	// a reload can turn sessions off without a restart.
	if modules.Allows(config.ModuleTerminal) && cfg.Terminal.Relay.Enabled {
		app.terminalRelay = newTerminalRelay(publisherBox, app.terminal, func() config.TerminalConfig {
			return app.rt.Load().terminal
		}, logger)
	}
	if modules.Allows(config.ModuleNotifications) {
		executor.SetCompletionHandler(func(hook config.WebhookConfig, ok bool, exitCode int, stderr string, duration time.Duration) {
			p := publisherBox.Load()
			if p == nil || (!ok && !hook.NotifyOnFailure) || (ok && !hook.NotifyOnSuccess) {
				return
			}
			kind, title := "webhook.failure", "Webhook "+hook.Label()+" failed"
			if ok {
				kind, title = "webhook.success", "Webhook "+hook.Label()+" completed"
			}
			body := strings.TrimSpace(stderr)
			if len(body) > 4096 {
				body = body[:4096]
			}
			p.PublishNotification(context.Background(), notificationPayload{Kind: kind, Title: title, Body: body, Metadata: map[string]any{"name": hook.Name, "display_name": hook.Label(), "exit_code": exitCode, "duration_ms": duration.Milliseconds()}})
		})
	}

	if strings.EqualFold(strings.TrimSpace(cfg.Transport), "stdio") {
		app.server = nil
		return app, nil
	}
	router := app.buildRouter()
	app.router = router
	app.grpcHTTP = newGRPCServer(app)
	app.server = &http.Server{
		Addr:              cfg.Listen,
		Handler:           h2c.NewHandler(multiplexGRPC(app.grpcHTTP, router), &http2.Server{}),
		ReadHeaderTimeout: cfg.RequestTimeout,
		ReadTimeout:       cfg.RequestTimeout,
		// No WriteTimeout: responses are small JSON written after the handler
		// finishes, and executions are bounded by the executor's per-run
		// timeout. A write deadline equal to RequestTimeout would kill every
		// execution longer than that — configured actions, and native ops
		// like compose pull — on the loopback HTTP path.
		IdleTimeout: cfg.RequestTimeout,
	}
	return app, nil
}

// nativeOpHandler serves one native operation route. [identity] builds the
// operation slug and path-derived params from the request; [decorate] merges
// JSON body fields (e.g. `force` for container remove, `directory` for
// compose) into the params. Authentication mirrors the actions route: the
// metrics secret bearer plus a body signature.
func (a *App) nativeOpHandler(
	ops *nativeOpRunner,
	identity func(c *gin.Context) (string, opParams),
	decorate func(values map[string]any, p *opParams),
) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, a.rt.Load().maxBodyBytes+1))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
			return
		}
		if int64(len(body)) > a.rt.Load().maxBodyBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "request body too large"})
			return
		}
		if !signatureValid(a.cfg.MetricsSecret, body, c.GetHeader("X-MaidCafe-Signature")) {
			c.JSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
			return
		}
		slug, params := identity(c)
		if decorate != nil && len(body) > 0 {
			var values map[string]any
			if err := json.Unmarshal(body, &values); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid JSON body"})
				return
			}
			decorate(values, &params)
		}
		// The operations that pull images run for minutes, longer than any
		// client waits for a response. They are started as tasks: the client
		// gets the task's id and follows it, and the run no longer depends on
		// the connection that asked for it. Everything else is quick enough to
		// answer in the request.
		if taskNativeOp(slug) {
			task, requestErr := ops.dispatchTask(
				c.Request.Context(),
				slug,
				params,
				"http",
				c.GetHeader("X-MaidCafe-Invoked-By"),
			)
			if requestErr != nil {
				c.JSON(requestErr.status, gin.H{"ok": false, "error": requestErr.message})
				return
			}
			c.JSON(http.StatusAccepted, gin.H{"ok": true, "task": task.snapshot()})
			return
		}
		response, status, requestErr := ops.dispatch(
			c.Request.Context(),
			slug,
			params,
			"http",
			c.GetHeader("X-MaidCafe-Invoked-By"),
		)
		if requestErr != nil {
			c.JSON(requestErr.status, gin.H{"ok": false, "error": requestErr.message})
			return
		}
		c.JSON(status, response)
	}
}

func (a *App) Start() error {
	listener, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen daemon: %w", err)
	}
	a.listenerMu.Lock()
	a.listener = listener
	a.listenerMu.Unlock()
	a.server.Addr = listener.Addr().String()
	go func() {
		if err := a.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.logger.Error("daemon server stopped", "error", err)
		}
	}()
	a.startSocket()
	return nil
}

// startSocket binds the local gRPC Unix socket when daemon.socket is set.
// A socket that cannot be bound (for example a dev run without /run access)
// is logged and skipped rather than taking down the HTTP endpoint; the daemon
// stays fully usable over HTTP/TCP gRPC without it.
func (a *App) startSocket() {
	path := strings.TrimSpace(a.cfg.Socket)
	if path == "" {
		return
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			a.logger.Warn("grpc socket directory unavailable; continuing without local socket", "socket", path, "error", err)
			return
		}
	}
	if _, err := os.Lstat(path); err == nil {
		_ = os.Remove(path)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		a.logger.Warn("grpc socket listen failed; continuing without local socket", "socket", path, "error", err)
		return
	}
	if err := os.Chmod(path, 0o660); err != nil {
		a.logger.Warn("grpc socket chmod failed", "socket", path, "error", err)
	}
	server := newGRPCServer(a)
	a.listenerMu.Lock()
	a.socketListener = listener
	a.grpcSocket = server
	a.listenerMu.Unlock()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			a.logger.Error("daemon grpc socket stopped", "socket", path, "error", err)
		}
	}()
	a.logger.Info("daemon grpc socket listening", "socket", path)
}

func (a *App) ListenAddr() string {
	a.listenerMu.RLock()
	defer a.listenerMu.RUnlock()
	if a.listener == nil {
		return ""
	}
	return a.listener.Addr().String()
}

func (a *App) Run(ctx context.Context) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	// The relay is outbound and needs no listener, so it runs in both
	// transports and stops with the app context.
	if a.terminalRelay != nil {
		go a.terminalRelay.Run(runCtx)
	}
	if a.agentRelay != nil {
		go a.agentRelay.Run(runCtx)
	}
	if strings.EqualFold(strings.TrimSpace(a.cfg.Transport), "stdio") {
		return a.runStdio(runCtx)
	}
	if err := a.Start(); err != nil {
		return err
	}
	if a.metrics != nil {
		a.metrics.Record()
	}
	if a.relay != nil {
		go a.relay.Run(runCtx)
	}
	a.startStreamCollectors(runCtx)
	a.startSelfUpdater(runCtx)
	if a.jobs != nil {
		go a.jobs.Run(runCtx)
	}
	if a.hasModule(config.ModuleConfig) {
		go a.watchConfig(runCtx)
	}
	// The metrics cadence is reloadable, so a fixed ticker cannot capture it;
	// a 1s base tick checks the current interval instead. A disabled metrics
	// module leaves the channel nil so the select still waits for shutdown or
	// self-update restart without doing any work.
	var baseC <-chan time.Time
	if a.metrics != nil {
		base := time.NewTicker(time.Second)
		defer base.Stop()
		baseC = base.C
	}
	var lastMetrics time.Time
	shutdown := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return a.Shutdown(shutdownCtx)
	}
	for {
		select {
		case <-ctx.Done():
			return shutdown()
		case <-a.selfUpdateRestartCh():
			shutdownErr := shutdown()
			cancelRun()
			if shutdownErr != nil {
				a.logger.Warn("self-update shutdown was incomplete", "error", shutdownErr)
			}
			path := a.selfUpdate.restartExecPath()
			a.logger.Info("restarting daemon after self-update", "executable", path)
			if err := a.selfUpdate.exec(path); err != nil {
				return fmt.Errorf("self-update restart: %w", err)
			}
			return ErrSelfUpdateRestart
		case now := <-baseC:
			interval := a.rt.Load().intervals.metrics
			if interval <= 0 || now.Sub(lastMetrics) < interval {
				continue
			}
			lastMetrics = now
			metrics := a.metrics.Record()
			rt := a.rt.Load()
			if pub := a.publish(); pub != nil {
				pub.PublishMetrics(context.Background(), metrics)
				report := make([]config.WebhookConfig, 0, len(rt.actions)+len(config.NativeOpNames))
				if a.hasModule(config.ModuleOperations) {
					report = append(report, nativeOpReport()...)
				}
				if a.hasModule(config.ModuleWebhooks) {
					report = append(report, rt.actions...)
				}
				pub.PublishActions(context.Background(), report)
				if a.alarms != nil && a.hasModule(config.ModuleAlarms) {
					for _, notification := range a.alarms.evaluate(rt.alarms, metrics, now) {
						pub.PublishNotification(context.Background(), notification)
					}
				}
				if rt.statusUploadEnabled && a.containers != nil {
					a.publishContainerStatus(context.Background(), pub, rt)
				}
				if a.alarms != nil && a.containers != nil && a.hasModule(config.ModuleAlarms) {
					for _, alarm := range rt.alarms {
						if alarm.Kind != "container_down" || alarm.Enabled != nil && !*alarm.Enabled {
							continue
						}
						data, err := a.containers.snapshot(context.Background())
						if err != nil {
							a.logger.Warn("container alarm evaluation failed", "error", err)
							break
						}
						var sample containersPayload
						if err := json.Unmarshal(data, &sample); err != nil {
							a.logger.Warn("container alarm payload invalid", "error", err)
							break
						}
						for _, notification := range a.alarms.evaluateContainers(rt.alarms, sample, now) {
							pub.PublishNotification(context.Background(), notification)
						}
						break
					}
				}
			}
		}
	}
}

// selfUpdateRestartCh returns the restart signal channel, or a nil channel
// (blocks forever in select) for an App built without a self-updater.
func (a *App) selfUpdateRestartCh() <-chan struct{} {
	if a.selfUpdate == nil {
		return nil
	}
	return a.selfUpdate.restartCh
}

func (a *App) Shutdown(ctx context.Context) error {
	// Hijacked terminal connections are invisible to http.Server.Shutdown, so
	// they have to be closed before the server drains.
	if a.terminal != nil {
		a.terminal.CloseAll()
	}
	if a.agent != nil {
		a.agent.CloseAll()
	}
	if a.agentMgr != nil {
		a.agentMgr.Close()
	}
	a.agentOpsMu.Lock()
	for _, cancel := range a.agentOps {
		cancel()
	}
	a.agentOpsMu.Unlock()
	// A task is work the daemon owns, not the client that asked for it: a pull
	// left running past the daemon would write to a store nothing is tracking
	// any more, and whoever started it lost sight of it with the daemon.
	if a.tasks != nil {
		a.tasks.cancelAll()
	}
	if a.grpcHTTP != nil {
		a.grpcHTTP.Stop()
	}
	if a.grpcSocket != nil {
		a.grpcSocket.Stop()
	}
	if a.socketListener != nil {
		_ = a.socketListener.Close()
	}
	if a.server == nil {
		return nil
	}
	return a.server.Shutdown(ctx)
}

// startStreamCollectors launches one ticker goroutine per enabled stream event
// type (HTTP transport only). Each collector runs only while at least one SSE
// subscriber wants its type; the metric collector reuses MetricsCollector.
// Collect (no persistence), never Record. Intervals are read from the
// reloadable state on every tick, so a config reload applies immediately.
func (a *App) startStreamCollectors(ctx context.Context) {
	if a.hub != nil {
		if a.metrics != nil {
			a.runStreamCollector(ctx, "metric", func(rt *reloadableConfig) time.Duration { return rt.intervals.stream }, func(ctx context.Context) ([]byte, error) {
				return json.Marshal(a.metrics.Collect())
			})
		}
		if a.containers != nil {
			a.runStreamCollector(ctx, "containers", func(rt *reloadableConfig) time.Duration { return rt.intervals.containers }, a.containers.collect)
		}
		if a.images != nil {
			a.runStreamCollector(ctx, "images", func(rt *reloadableConfig) time.Duration { return rt.intervals.images }, a.images.collect)
		}
		if a.processes != nil {
			a.runProcessesStreamCollector(ctx, func(rt *reloadableConfig) time.Duration { return rt.intervals.processes })
		}
		if a.systemd != nil {
			a.runStreamCollector(ctx, "systemd", func(rt *reloadableConfig) time.Duration { return rt.intervals.systemd }, a.systemd.collect)
		}
		if a.runtimes != nil {
			a.runStreamCollector(ctx, "runtimes", func(rt *reloadableConfig) time.Duration { return rt.intervals.runtimes }, a.runtimes.collect)
		}
		if a.databaseMetrics != nil {
			a.runStreamCollector(ctx, "databaseMetrics", func(rt *reloadableConfig) time.Duration { return rt.intervals.database }, a.databaseMetrics.collect)
		}
	}
	// Process history accumulates regardless of SSE subscribers so charts
	// show usage even while no client is connected.
	if a.runtimes != nil {
		a.runHistoryCollector(ctx, func(rt *reloadableConfig) time.Duration { return rt.intervals.runtimes }, a.runtimes.recordHistory)
	}
	if a.logs != nil {
		a.runLogsCollector(ctx)
	}
	a.runUpdateChecker(ctx)
}

// runUpdateChecker refreshes the published-image comparison on
// `daemon.updateCheckInterval` (0 disables the cadence, and an on-demand check
// still works). Unlike the stream collectors this is not gated on subscribers:
// the answer is a badge a client reads whenever it opens a page, so the daemon
// keeps it current rather than making the first reader wait for a registry.
func (a *App) runUpdateChecker(ctx context.Context) {
	if a.updateCheck == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		// The first round is delayed so a host that restarts often does not
		// re-check every registry on every boot; while the cadence is disabled
		// the deadline keeps moving, so re-enabling it starts from the delay
		// again instead of firing immediately.
		next := time.Now().Add(updateCheckStartupDelay)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				interval := rt.intervals.updateCheck
				if interval <= 0 {
					next = now.Add(updateCheckStartupDelay)
					continue
				}
				if now.Before(next) {
					continue
				}
				a.updateCheck.CheckAll(ctx, interval)
				next = time.Now().Add(interval)
			}
		}
	}()
}

// runHistoryCollector ticks a recording callback at interval without the
// subscriber gate stream collectors use. Disabled when interval <= 0.
func (a *App) runHistoryCollector(ctx context.Context, interval func(*reloadableConfig) time.Duration, record func(context.Context)) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				i := interval(rt)
				if i <= 0 || now.Sub(last) < i {
					continue
				}
				last = now
				record(ctx)
			}
		}
	}()
}

func (a *App) runStreamCollector(ctx context.Context, event string, interval func(*reloadableConfig) time.Duration, collect func(context.Context) ([]byte, error)) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				i := interval(rt)
				if i <= 0 || now.Sub(last) < i {
					continue
				}
				last = now
				// Per-type gating: zero subscribers means zero collection work.
				if a.hub.Subscribers(event) == 0 {
					continue
				}
				data, err := collect(ctx)
				if err != nil {
					a.logger.Debug("stream collector failed", "event", event, "error", err)
					continue
				}
				if len(data) > 0 {
					a.hub.Broadcast(event, data)
				}
			}
		}
	}()
}

// runProcessesStreamCollector ticks the processes collector on the stream
// cadence while at least one SSE subscriber wants `processes`. The complete
// process table is collected once and sliced per subscriber inside
// StreamHub.BroadcastProcesses, so subscribers with different caps share a
// single ps run.
func (a *App) runProcessesStreamCollector(ctx context.Context, interval func(*reloadableConfig) time.Duration) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				i := interval(rt)
				if i <= 0 || now.Sub(last) < i {
					continue
				}
				last = now
				if a.hub.Subscribers("processes") == 0 {
					continue
				}
				entries, err := a.processes.collectEntries(ctx, 0)
				if err != nil {
					a.logger.Debug("stream collector failed", "event", "processes", "error", err)
					continue
				}
				a.hub.BroadcastProcesses(entries)
			}
		}
	}()
}

// runLogsCollector captures container logs on the logs cadence regardless of
// subscribers (the disk store is the durable record), broadcasting the delta
// to `logs` subscribers when any are connected. Disabled when logsInterval
// is 0.
func (a *App) runLogsCollector(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				interval := rt.intervals.logs
				if interval <= 0 || now.Sub(last) < interval {
					continue
				}
				last = now
				data, err := a.containers.snapshot(ctx)
				if err != nil {
					a.logger.Debug("logs collector: container snapshot failed", "error", err)
					continue
				}
				var payload containersPayload
				if err := json.Unmarshal(data, &payload); err != nil {
					continue
				}
				runtimes := make(map[string][]containerEntry, len(payload.Runtimes))
				for _, runtime := range payload.Runtimes {
					runtimes[runtime.Runtime] = runtime.Containers
				}
				entryByID := make(map[string]containerEntry, len(payload.Runtimes))
				for _, runtime := range payload.Runtimes {
					for _, c := range runtime.Containers {
						entryByID[c.ID] = c
					}
				}
				collected, err := a.logs.collect(ctx, runtimes)
				if err != nil {
					a.logger.Debug("logs collector failed", "error", err)
					continue
				}
				if len(collected) > 0 {
					pub := a.publish()
					for id, lines := range collected {
						if a.hasModule(config.ModuleNotifications) {
							for _, line := range lines {
								for _, match := range a.logAlerts.Match(id, line) {
									if pub == nil {
										continue
									}
									body := strings.TrimSpace(match.Line.Line)
									if len(body) > 4096 {
										body = body[:4096]
									}
									pub.PublishNotification(ctx, notificationPayload{
										Kind:  "daemon.log_alert",
										Title: match.Title,
										Body:  body,
										Metadata: map[string]any{
											"alert": match.Rule, "container": match.Container,
											"timestamp": match.Line.TS,
										},
									})
								}
							}
						}
						if a.isContainerManaged(id, entryByID[id]) {
							a.logUpload.Add(id, lines)
						}
						if a.hub == nil || a.hub.Subscribers("logs") == 0 {
							continue
						}
						frame, marshalErr := json.Marshal(logsFramePayload{Container: id, Lines: lines})
						if marshalErr == nil {
							a.hub.Broadcast("logs", frame)
						}
					}
				}
				a.logUpload.Flush(ctx, a.publish(), rt.logsUploadEnabled, rt.logsUploadInterval, rt.logsUploadBatchLines, rt.logsUploadMinLevel)
			}
		}
	}()
}
func (a *App) isContainerManaged(id string, entry containerEntry) bool {
	rt := a.rt.Load()
	if rt == nil {
		return true
	}
	return matchManagedContainer(id, entry.Name, entry.ComposeProject, rt.managedContainers, rt.managedComposes)
}

// publishContainerStatus snapshots the current container set, filters to the
// managed allowlist, and pushes one bounded status batch to the cloud on the
// metrics tick. Non-managed containers are skipped so logs/status for
// unmanaged workloads never leave the host.
//
// The batch also names the runtimes it covers — the ones this snapshot
// enumerated successfully — because that is what lets the cloud retire a
// container that is gone rather than keep serving it in its last state. A
// runtime whose listing failed is left out of the coverage, so its containers
// are held at their last known state instead of being deleted on a hiccup.
func (a *App) publishContainerStatus(ctx context.Context, pub *CloudPublisher, rt *reloadableConfig) {
	data, err := a.containers.snapshot(ctx)
	if err != nil {
		a.logger.Warn("container status snapshot failed", "error", err)
		return
	}
	var payload containersPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		a.logger.Warn("container status snapshot unreadable", "error", err)
		return
	}
	for _, group := range payload.Runtimes {
		if group.Error != nil && *group.Error != "" {
			a.logger.Warn("container runtime unavailable for status upload",
				"runtime", group.Runtime, "store", group.Store, "error", *group.Error)
		}
	}
	entries, covered := containerStatusBatch(payload, rt)
	if len(covered) == 0 {
		a.logger.Warn("container status upload skipped: no runtime answered",
			"runtimes", len(payload.Runtimes))
		return
	}
	pub.PublishContainerStatus(ctx, containerStatusPayload{
		Containers: entries, Runtimes: covered, SentAt: time.Now().UTC(),
	})
}

// containerStatusBatch reduces a container snapshot to the status batch the
// cloud stores: the managed containers, each tagged with its runtime, plus the
// runtimes this snapshot covered. A runtime is covered when it was enumerated
// successfully — an empty container list from a runtime that answered is a
// covered, empty set, which is how the cloud learns that its containers are
// gone.
func containerStatusBatch(payload containersPayload, rt *reloadableConfig) ([]containerStatusEntry, []string) {
	entries := make([]containerStatusEntry, 0, 8)
	covered := make([]string, 0, len(payload.Runtimes))
	order := make([]string, 0, len(payload.Runtimes))
	partial := make(map[string]bool, len(payload.Runtimes))
	for _, group := range payload.Runtimes {
		known := false
		for _, seen := range order {
			if seen == group.Runtime {
				known = true
				break
			}
		}
		if !known {
			order = append(order, group.Runtime)
		}
		if !group.Available || group.Error != nil {
			// A store of this runtime did not answer, so this snapshot is not
			// the runtime's whole truth: its containers are held at their last
			// known state rather than retired from a batch that is missing the
			// other store's half.
			partial[group.Runtime] = true
			continue
		}
		for _, c := range group.Containers {
			if !matchManagedContainer(c.ID, c.Name, c.ComposeProject, rt.managedContainers, rt.managedComposes) {
				continue
			}
			entries = append(entries, containerStatusEntry{
				ContainerID:    c.ID,
				Runtime:        group.Runtime,
				Name:           c.Name,
				Image:          c.Image,
				State:          c.State,
				Status:         c.Status,
				ComposeProject: c.ComposeProject,
			})
		}
	}
	for _, runtime := range order {
		if !partial[runtime] {
			covered = append(covered, runtime)
		}
	}
	return entries, covered
}

// matchManagedContainer reports whether a container belongs to the managed
// allowlist. An empty allowlist matches everything (backward-compatible with
// the pre-scoping behavior). Containers match by exact Name or ID prefix;
// compose projects match by exact ComposeProject label.
func matchManagedContainer(id, name, compose string, containers, composes []string) bool {
	if len(containers) == 0 && len(composes) == 0 {
		return true
	}
	for _, c := range containers {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if c == name || strings.HasPrefix(id, c) {
			return true
		}
	}
	for _, c := range composes {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if c == compose {
			return true
		}
	}
	return false
}

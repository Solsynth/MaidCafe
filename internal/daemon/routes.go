package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

// buildRouter mounts only the HTTP surface of the modules selected at
// startup. Core liveness (/health) is always present; every feature route and
// its background collectors live behind one module gate so disabling a
// feature removes its surface rather than leaving inert handlers behind.
func (a *App) buildRouter() *gin.Engine {
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(func(c *gin.Context) {
		start := time.Now()
		c.Next()
		a.logger.Info("http request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
	router.Use(corsMiddleware(func() config.TerminalConfig {
		return a.rt.Load().terminal
	}))

	authorizeMetrics := func(c *gin.Context) {
		if !authorizedRequest(c.Request, a.cfg.MetricsSecret) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
			return
		}
		c.Next()
	}

	// Liveness is core: an operator or process supervisor must always be able
	// to tell the daemon is alive even with every feature module disabled.
	router.GET("/health", authorizeMetrics, func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"ok":      true,
			"mode":    "daemon",
			"id":      a.cfg.ID,
			"version": a.cfg.Version,
		})
	})

	if a.hasModule(config.ModuleConfig) {
		router.GET("/api/v1/config", authorizeMetrics, a.handleGetConfig)
		router.PATCH("/api/v1/config", authorizeMetrics, a.handlePatchConfig)
	}
	if a.hasModule(config.ModuleMetrics) {
		a.mountMetricsRoutes(router, authorizeMetrics)
	}
	if a.hasModule(config.ModuleStream) {
		router.GET("/api/v1/stream", authorizeMetrics, func(c *gin.Context) {
			handleStream(c, a.hub, a.rt.Load())
		})
	}
	if a.hasModule(config.ModuleTerminal) {
		// The terminal authenticates inside the handler: a browser cannot set
		// an Authorization header on a WebSocket handshake, so the credential
		// may arrive as a Sec-WebSocket-Protocol token instead.
		router.GET("/api/v1/terminal", a.handleTerminal)
		router.GET("/api/v1/terminal/sessions", a.handleTerminalSessions)
		router.DELETE("/api/v1/terminal/sessions/:name", a.handleTerminalSessionKill)
	}
	if a.hasModule(config.ModuleAgent) {
		a.mountAgentRoutes(router)
	}
	if a.hasModule(config.ModuleContainers) {
		router.GET("/api/v1/containers", authorizeMetrics, a.handleContainerSnapshot)
		router.GET("/api/v1/containers/:id/inspect", authorizeMetrics, a.handleContainerInspect)
		router.GET("/api/v1/containers/:id/stats", authorizeMetrics, a.handleContainerStats)
	}
	if a.hasModule(config.ModuleImages) {
		router.GET("/api/v1/images", authorizeMetrics, a.handleImageSnapshot)
	}
	if a.hasModule(config.ModuleProcesses) {
		router.GET("/api/v1/processes", authorizeMetrics, a.handleProcessesSnapshot)
	}
	if a.hasModule(config.ModuleSystemd) {
		router.GET("/api/v1/systemd", authorizeMetrics, func(c *gin.Context) {
			data, err := a.systemd.snapshot(c.Request.Context())
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
				return
			}
			c.Data(http.StatusOK, "application/json; charset=utf-8", data)
		})
	}
	if a.hasModule(config.ModuleRuntimes) {
		a.mountRuntimeRoutes(router, authorizeMetrics)
	}
	if a.hasModule(config.ModuleDatabase) {
		router.GET("/api/v1/database-metrics", authorizeMetrics, func(c *gin.Context) {
			data, err := a.databaseMetrics.collect(c.Request.Context())
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
				return
			}
			c.Data(http.StatusOK, "application/json; charset=utf-8", data)
		})
	}
	if a.hasModule(config.ModuleUpdates) {
		router.GET("/api/v1/containers/:id/update-check", authorizeMetrics, a.handleContainerUpdateCheck)
		router.GET("/api/v1/updates", authorizeMetrics, a.handleContainerUpdates)
	}
	if a.hasModule(config.ModuleLogs) {
		router.GET("/api/v1/containers/:id/logs", authorizeMetrics, a.handleContainerLogs)
	}
	if a.hasModule(config.ModuleSelfUpdate) {
		router.GET("/api/v1/self-update", authorizeMetrics, a.handleSelfUpdateStatus)
	}
	if a.hasModule(config.ModuleWebhooks) {
		router.POST("/api/v1/actions/:name", authorizeMetrics, a.handleActionInvoke)
		router.POST("/api/v1/webhooks/:name", a.executor.GinHandler())
	}
	if a.hasModule(config.ModuleOperations) {
		a.mountOperationRoutes(router, authorizeMetrics)
	}
	if a.hasModule(config.ModuleCompose) {
		router.GET("/api/v1/compose/stacks", authorizeMetrics, a.handleComposeStacks)
		router.POST("/api/v1/compose/stacks/scan", authorizeMetrics, a.handleComposeStacksScan)
		router.DELETE("/api/v1/compose/stacks/:project", authorizeMetrics, a.handleComposeStackRemove)
	}
	if a.hasModule(config.ModuleAudit) {
		a.mountAuditRoutes(router, authorizeMetrics)
	}
	if a.hasModule(config.ModuleNotifications) {
		a.mountNotificationRoutes(router, authorizeMetrics)
	}
	if a.hasModule(config.ModuleFiles) {
		a.mountFileRoutes(router)
	}
	return router
}

func (a *App) mountMetricsRoutes(router *gin.Engine, authorizeMetrics gin.HandlerFunc) {
	router.GET("/api/v1/metrics", authorizeMetrics, func(c *gin.Context) {
		c.JSON(http.StatusOK, a.metrics.Collect())
	})
	router.GET("/api/v1/health", authorizeMetrics, func(c *gin.Context) {
		sample := a.metrics.Collect()
		c.JSON(http.StatusOK, evaluateHealth(sample, sample.SentAt))
	})
	router.GET("/api/v1/metrics/history", authorizeMetrics, func(c *gin.Context) {
		parseTime := func(name string) (*time.Time, error) {
			raw := strings.TrimSpace(c.Query(name))
			if raw == "" {
				return nil, nil
			}
			value, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return nil, fmt.Errorf("%s must be RFC3339", name)
			}
			return &value, nil
		}
		from, err := parseTime("from")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
			return
		}
		to, err := parseTime("to")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
			return
		}
		before, err := parseTime("before")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
			return
		}
		limit := 100
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "limit must be a positive integer"})
				return
			}
			limit = parsed
		}
		c.JSON(http.StatusOK, gin.H{"metrics": a.metrics.History(MetricsHistoryQuery{
			From: from, To: to, Before: before, Limit: limit,
		})})
	})
}

func (a *App) handleContainerSnapshot(c *gin.Context) {
	data, err := a.containers.snapshot(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
}

func (a *App) handleImageSnapshot(c *gin.Context) {
	data, err := a.images.snapshot(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
}

func (a *App) handleProcessesSnapshot(c *gin.Context) {
	limit, err := parseProcessesLimit(c.Query("limit"), a.cfg.ProcessesLimit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	entries, err := a.processes.collectEntries(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	data, err := json.Marshal(processesPayload{Processes: entries})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
}

func (a *App) mountRuntimeRoutes(router *gin.Engine, authorizeMetrics gin.HandlerFunc) {
	router.GET("/api/v1/runtimes", authorizeMetrics, func(c *gin.Context) {
		data, err := a.runtimes.collect(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", data)
	})
	router.GET("/api/v1/watched-processes", authorizeMetrics, func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"processes": a.watched.List()})
	})
	router.POST("/api/v1/watched-processes", authorizeMetrics, func(c *gin.Context) {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, a.rt.Load().maxBodyBytes+1))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
			return
		}
		if int64(len(body)) > a.rt.Load().maxBodyBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "request body too large"})
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid JSON body"})
			return
		}
		name := strings.TrimSpace(req.Name)
		if !config.ValidWatchedProcessName(name) {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "name must match [A-Za-z0-9][A-Za-z0-9._-]*"})
			return
		}
		processes, addErr := a.watched.Add(name)
		if addErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": addErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"processes": processes})
	})
	router.DELETE("/api/v1/watched-processes/:name", authorizeMetrics, func(c *gin.Context) {
		processes, removeErr := a.watched.Remove(c.Param("name"))
		if removeErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": removeErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"processes": processes})
	})
	router.GET("/api/v1/process-history", authorizeMetrics, func(c *gin.Context) {
		name := strings.TrimSpace(c.Query("name"))
		if !config.ValidWatchedProcessName(name) {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "name must match [A-Za-z0-9][A-Za-z0-9._-]*"})
			return
		}
		parseTime := func(raw string) (*time.Time, error) {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return nil, nil
			}
			value, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, fmt.Errorf("must be RFC3339")
			}
			return &value, nil
		}
		from, err := parseTime(c.Query("from"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "from " + err.Error()})
			return
		}
		to, err := parseTime(c.Query("to"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "to " + err.Error()})
			return
		}
		limit := 500
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "limit must be a positive integer"})
				return
			}
			limit = parsed
		}
		samples := a.runtimes.history.Query(name, from, to, limit)
		c.JSON(http.StatusOK, gin.H{"name": name, "samples": samples})
	})
}

func (a *App) handleActionInvoke(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, a.rt.Load().maxBodyBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if int64(len(body)) > a.rt.Load().maxBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "request body too large"})
		return
	}
	// The Bearer check above authenticates the caller; the signature binds
	// the request to this exact body so it cannot be tampered in transit.
	if !signatureValid(a.cfg.MetricsSecret, body, c.GetHeader("X-MaidCafe-Signature")) {
		c.JSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
		return
	}
	response, requestErr := a.executor.RunAction(
		c.Request.Context(),
		c.Param("name"),
		body,
		"http",
		c.GetHeader("X-MaidCafe-Invoked-By"),
	)
	if requestErr != nil {
		c.JSON(
			requestErr.status,
			gin.H{"ok": false, "error": requestErr.message},
		)
		return
	}
	c.JSON(http.StatusOK, response)
}

func (a *App) mountOperationRoutes(router *gin.Engine, authorizeMetrics gin.HandlerFunc) {
	router.POST("/api/v1/containers/:id/:action", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		return "container." + c.Param("action"), opParams{target: c.Param("id")}
	}, func(values map[string]any, p *opParams) {
		if force, ok := values["force"].(bool); ok {
			p.force = force
		}
	}))
	router.POST("/api/v1/processes/:pid/kill", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		pid, _ := strconv.Atoi(c.Param("pid"))
		return "process.kill", opParams{pid: pid}
	}, nil))
	router.POST("/api/v1/systemd/:unit/:action", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		return "systemd." + c.Param("action"), opParams{target: c.Param("unit")}
	}, nil))
	router.POST("/api/v1/packages/:action", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		return "package." + c.Param("action"), opParams{}
	}, func(values map[string]any, p *opParams) {
		if name, ok := values["name"].(string); ok {
			p.name = name
		}
	}))
	router.POST("/api/v1/firewall/:action", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		return "firewall." + c.Param("action"), opParams{}
	}, func(values map[string]any, p *opParams) {
		if port, ok := values["port"].(string); ok {
			p.port = port
		}
		if protocol, ok := values["protocol"].(string); ok {
			p.protocol = protocol
		}
		if source, ok := values["source"].(string); ok {
			p.source = source
		}
		if action, ok := values["rule_action"].(string); ok {
			p.ruleAction = action
		}
	}))
	router.POST("/api/v1/compose/:project/:action", authorizeMetrics, a.nativeOpHandler(a.ops, func(c *gin.Context) (string, opParams) {
		return "compose." + c.Param("action"), opParams{target: c.Param("project")}
	}, func(values map[string]any, p *opParams) {
		if directory, ok := values["directory"].(string); ok {
			p.directory = directory
		}
	}))
	router.GET("/api/v1/tasks", authorizeMetrics, a.handleTaskList)
	router.GET("/api/v1/tasks/:id", authorizeMetrics, a.handleTaskGet)
	router.POST("/api/v1/tasks/:id/cancel", authorizeMetrics, a.handleTaskCancel)
}

func (a *App) mountAuditRoutes(router *gin.Engine, authorizeMetrics gin.HandlerFunc) {
	router.GET("/api/v1/audit", authorizeMetrics, func(c *gin.Context) {
		limit := 50
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "limit must be a positive integer"})
				return
			}
			limit = parsed
		}
		c.JSON(http.StatusOK, gin.H{"entries": a.audit.Recent(limit)})
	})
	router.DELETE("/api/v1/audit", authorizeMetrics, func(c *gin.Context) {
		if err := a.audit.Clear(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
}

func (a *App) mountNotificationRoutes(router *gin.Engine, authorizeMetrics gin.HandlerFunc) {
	router.POST("/api/v1/notifications/test", authorizeMetrics, func(c *gin.Context) {
		pub := a.publish()
		if pub == nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "cloud relay is not configured"})
			return
		}
		pub.PublishNotification(context.Background(), notificationPayload{
			Kind:  "test.notification",
			Title: "Test notification",
			Body:  "This is a test notification from the MaidCafe daemon.",
		})
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	router.POST("/api/v1/notifications", authorizeMetrics, func(c *gin.Context) {
		if a.publish() == nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "cloud relay is not configured"})
			return
		}
		var in struct {
			Kind     string         `json:"kind"`
			Title    string         `json:"title"`
			Subtitle string         `json:"subtitle"`
			Body     string         `json:"body"`
			Metadata map[string]any `json:"metadata"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid JSON body"})
			return
		}
		kind := strings.TrimSpace(in.Kind)
		if kind == "" {
			kind = "daemon.notification"
		}
		title := strings.TrimSpace(in.Title)
		body := strings.TrimSpace(in.Body)
		if title == "" || body == "" {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "title and body are required"})
			return
		}
		if len(body) > 4096 {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "body must be at most 4096 bytes"})
			return
		}
		a.publish().PublishNotification(context.Background(), notificationPayload{
			Kind:     kind,
			Title:    title,
			Subtitle: strings.TrimSpace(in.Subtitle),
			Body:     body,
			Metadata: in.Metadata,
		})
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
}

func (a *App) mountFileRoutes(router *gin.Engine) {
	mountFile := func(handler gin.HandlerFunc, path string, methods ...string) {
		for _, method := range methods {
			router.Handle(method, path, handler)
		}
	}
	mountFile(a.handleFileRoots, "/api/v1/files/roots", http.MethodGet, http.MethodPost)
	mountFile(a.handleFileList, "/api/v1/files/list", http.MethodGet, http.MethodPost)
	mountFile(a.handleFileStat, "/api/v1/files/stat", http.MethodGet, http.MethodPost)
	mountFile(a.handleFileRead, "/api/v1/files/read", http.MethodGet, http.MethodPost)
	mountFile(a.handleFileContent, "/api/v1/files/content", http.MethodGet)
	mountFile(a.handleFileWriteRaw, "/api/v1/files/content", http.MethodPut, http.MethodPost)
	mountFile(a.handleFileWrite, "/api/v1/files/write", http.MethodPost, http.MethodPut)
	mountFile(a.handleFileMkdir, "/api/v1/files/mkdir", http.MethodPost, http.MethodPut)
	mountFile(a.handleFileMove, "/api/v1/files/move", http.MethodPost, http.MethodPut)
	mountFile(a.handleFileCopy, "/api/v1/files/copy", http.MethodPost, http.MethodPut)
	mountFile(a.handleFileDelete, "/api/v1/files/delete", http.MethodPost, http.MethodDelete)
}

package daemon

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"src.solsynth.dev/solsynth/maidcafe/internal/agent"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

// Unified coding-agent HTTP surface. It serves provider-neutral structured/RPC
// sessions from internal/agent alongside the daemon's tmux/process discovery
// and hook sessions, under one /api/v1/agent API.
const agentMaxBodyBytes = 64 << 20

func (a *App) mountAgentRoutes(router *gin.Engine) {
	router.GET("/api/v1/agent/health", a.handleAgentHealth)
	router.GET("/api/v1/agent/capabilities", a.handleAgentCapabilities)
	router.GET("/api/v1/agent/permissions", a.handleAgentPermissionsList)
	router.GET("/api/v1/agent/sessions", a.handleAgentSessions)
	router.POST("/api/v1/agent/sessions", a.handleAgentStart)
	router.GET("/api/v1/agent/sessions/:id", a.handleAgentSessionGet)
	router.DELETE("/api/v1/agent/sessions/:id", a.handleAgentSessionDelete)
	router.POST("/api/v1/agent/sessions/:id/archive", a.handleAgentArchive)
	router.POST("/api/v1/agent/sessions/:id/unarchive", a.handleAgentUnarchive)
	router.POST("/api/v1/agent/sessions/:id/ack", a.handleAgentAck)
	router.DELETE("/api/v1/agent/sessions/:id/queue", a.handleAgentQueueClear)
	router.POST("/api/v1/agent/sessions/:id/permissions/:requestId", a.handleAgentPermissionRespond)
	router.GET("/api/v1/agent/sessions/:id/events", a.handleAgentEvents)
	router.GET("/api/v1/agent/sessions/:id/stream", a.handleAgentEventsStream)
	router.POST("/api/v1/agent/sessions/:id/input", a.handleAgentInput)
	router.POST("/api/v1/agent/sessions/:id/keys", a.handleAgentKeys)
	router.POST("/api/v1/agent/sessions/:id/abort", a.handleAgentAbort)
	router.PATCH("/api/v1/agent/sessions/:id/config", a.handleAgentConfig)
	router.GET("/api/v1/agent/sessions/:id/commands", a.handleAgentCommands)
	router.GET("/api/v1/agent/fs/list", a.handleAgentFsList)
	router.GET("/api/v1/agent/fs/complete", a.handleAgentFsComplete)
	router.GET("/api/v1/agent/sessions/:id/complete", a.handleAgentComplete)
	router.GET("/api/v1/agent/sessions/:id/preview", a.handleAgentPreview)
	router.POST("/api/v1/agent/sessions/:id/files", a.handleAgentUpload)
	router.GET("/api/v1/agent/sessions/:id/git/status", a.handleAgentGitStatus)
	router.GET("/api/v1/agent/sessions/:id/git/diff", a.handleAgentGitDiff)
	router.POST("/api/v1/agent/hooks", a.handleAgentHooks)
}

func agentExpectedSecret(policy config.AgentConfig, terminal config.TerminalConfig, metricsSecret string) string {
	if policy.Secret != "" {
		return policy.Secret
	}
	return terminalExpectedSecret(terminal, metricsSecret)
}

func (a *App) agentGate(c *gin.Context) (config.AgentConfig, bool) {
	policy := a.rt.Load().agent
	expected := agentExpectedSecret(policy, a.rt.Load().terminal, a.cfg.MetricsSecret)
	secret, ok := bearerSecret(c.Request)
	if !ok || expected == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(expected)) != 1 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
		return policy, false
	}
	if !policy.Enabled {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"ok": false, "error": "agent module disabled"})
		return policy, false
	}
	return policy, true
}

func writeAgentError(c *gin.Context, err error) {
	if err == nil {
		return
	}
	status := agent.StatusOf(err)
	if status == http.StatusInternalServerError {
		switch {
		case errors.Is(err, errAgentNoCwd), errors.Is(err, errAgentPathOutside):
			status = http.StatusBadRequest
		case errors.Is(err, errAgentNotInteractive), errors.Is(err, errAgentNotManaged):
			status = http.StatusConflict
		case errors.Is(err, errAgentTooMany):
			status = http.StatusTooManyRequests
		case errors.Is(err, errAgentTmuxUnavailable):
			status = http.StatusNotImplemented
		}
	}
	c.JSON(status, gin.H{"ok": false, "error": err.Error()})
}

func (a *App) readAgentJSON(c *gin.Context, limit int64, target any) bool {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "read request body"})
		return false
	}
	if int64(len(body)) > limit {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "request body too large"})
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "request body is required"})
		return false
	}
	if err := json.Unmarshal(body, target); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid JSON body"})
		return false
	}
	return true
}

func parseAgentWait(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var wait time.Duration
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
		wait = time.Duration(seconds * float64(time.Second))
	} else if parsed, err := time.ParseDuration(raw); err == nil {
		wait = parsed
	}
	if wait < 0 {
		wait = 0
	}
	if wait > 30*time.Second {
		wait = 30 * time.Second
	}
	return wait
}

func (a *App) ownSession(id string) (agent.SessionView, bool) {
	view, err := a.agentMgr.Get(id)
	return view, err == nil
}

func (a *App) handleAgentHealth(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	health := a.agentMgr.Health()
	c.JSON(http.StatusOK, gin.H{
		"ok":       true,
		"module":   "maidagent",
		"version":  health.Version,
		"tmux":     health.Tmux,
		"backends": health.Backends,
		"agents":   health.Agents,
	})
}

func (a *App) handleAgentCapabilities(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	agentID := strings.TrimSpace(c.Query("agent"))
	cwd := strings.TrimSpace(c.Query("cwd"))
	refresh := strings.EqualFold(strings.TrimSpace(c.Query("refresh")), "1") ||
		strings.EqualFold(strings.TrimSpace(c.Query("refresh")), "true")
	var ids []string
	if agentID == "" {
		for _, spec := range agent.Catalog {
			ids = append(ids, spec.ID)
		}
	} else {
		ids = []string{agentID}
	}
	results := make([]agent.Capabilities, 0, len(ids))
	for _, id := range ids {
		caps, err := a.agentMgr.Capabilities(c.Request.Context(), id, cwd, refresh)
		if err != nil {
			writeAgentError(c, err)
			return
		}
		results = append(results, caps)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "capabilities": results})
}

func (a *App) handleAgentSessions(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	includeArchived := strings.EqualFold(strings.TrimSpace(c.Query("include_archived")), "1") ||
		strings.EqualFold(strings.TrimSpace(c.Query("include_archived")), "true")
	sessions := make([]any, 0, 8)
	ownTmux := make(map[string]bool)
	for _, view := range a.agentMgr.ListFiltered(includeArchived) {
		sessions = append(sessions, view)
		if view.TmuxSession != "" {
			ownTmux[view.TmuxSession] = true
		}
	}
	discovered, tmuxInstalled := a.agent.discover(c.Request.Context(), policy, false)
	for _, view := range discovered {
		if view.TmuxSession != "" && ownTmux[view.TmuxSession] {
			continue
		}
		sessions = append(sessions, view)
	}
	c.JSON(http.StatusOK, gin.H{
		"ok": true, "sessions": sessions, "tmux": tmuxInstalled,
		"agents": agentCatalogViews(policy),
	})
}

func (a *App) handleAgentPermissionsList(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	perms := a.agentMgr.ListPendingPermissions()
	if perms == nil {
		perms = []agent.PermissionRequest{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "permissions": perms})
}

func (a *App) handleAgentPermissionRespond(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	var resp agent.PermissionResponse
	if !a.readAgentJSON(c, 64<<10, &resp) {
		return
	}
	if err := a.agentMgr.RespondPermission(c.Param("id"), c.Param("requestId"), resp); err != nil {
		writeAgentError(c, err)
		return
	}
	view, _ := a.agentMgr.Get(c.Param("id"))
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentArchive(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	view, err := a.agentMgr.Archive(c.Param("id"))
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentUnarchive(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	view, err := a.agentMgr.Unarchive(c.Param("id"))
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentAck(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	view, err := a.agentMgr.AckAttention(c.Param("id"))
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentQueueClear(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	if err := a.agentMgr.ClearQueue(c.Param("id")); err != nil {
		writeAgentError(c, err)
		return
	}
	view, _ := a.agentMgr.Get(c.Param("id"))
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentStart(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	var req agent.StartRequest
	if !a.readAgentJSON(c, 1<<20, &req) {
		return
	}
	view, err := a.agentMgr.Start(c.Request.Context(), req)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentSessionGet(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if view, found := a.ownSession(id); found {
		c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentSessionDelete(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if _, found := a.ownSession(id); found {
		if err := a.agentMgr.Delete(id); err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	if _, err := a.agent.resolveSession(c.Request.Context(), policy, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if err := a.agent.deleteSession(c.Request.Context(), policy, id); err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentEvents(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	wait := parseAgentWait(c.Query("wait"))
	if _, found := a.ownSession(id); found {
		var since uint64
		if raw := strings.TrimSpace(c.Query("since")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "since must be a non-negative integer"})
				return
			}
			since = parsed
		}
		page, err := a.agentMgr.Events(c.Request.Context(), id, since, wait)
		if err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok": true, "cursor": page.Cursor, "events": page.Events,
			"state": page.State, "commands": page.Commands,
		})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	a.agent.ensureCapture(c.Request.Context(), policy, view)
	a.agent.ensureWatcher(view)
	var since int64
	if raw := strings.TrimSpace(c.Query("since")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			since = parsed
		}
	}
	events, cursor := a.agent.events(c.Request.Context(), id, since, wait)
	if events == nil {
		events = []agentEvent{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "events": events, "cursor": cursor})
}

// handleAgentEventsStream is the SSE form of GET /events. It keeps one
// response open and pushes each event page as it changes, so clients do not
// have to reissue long-polls. The page payload matches /events.
func (a *App) handleAgentEventsStream(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	var since uint64
	if raw := strings.TrimSpace(c.Query("since")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "since must be a non-negative integer"})
			return
		}
		since = parsed
	}
	own := false
	if _, found := a.ownSession(id); found {
		own = true
	} else {
		view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
			return
		}
		a.agent.ensureCapture(c.Request.Context(), policy, view)
		a.agent.ensureWatcher(view)
	}

	w := c.Writer
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		_ = err
	}
	w.WriteHeader(http.StatusOK)
	w.Flush()
	if !writeSSEFrame(w, "hello", []byte(`{"stream":"agent-events","version":1}`)) {
		return
	}

	cursor := since
	const wait = 10 * time.Second
	for {
		if err := c.Request.Context().Err(); err != nil {
			return
		}
		var payload gin.H
		if own {
			page, err := a.agentMgr.Events(c.Request.Context(), id, cursor, wait)
			if err != nil {
				writeAgentStreamError(w, err)
				return
			}
			cursor = page.Cursor
			payload = gin.H{
				"ok": true, "cursor": page.Cursor, "events": page.Events,
				"state": page.State, "commands": page.Commands,
			}
		} else {
			events, next := a.agent.events(c.Request.Context(), id, int64(cursor), wait)
			if c.Request.Context().Err() != nil {
				return
			}
			if next > 0 {
				cursor = uint64(next)
			}
			if events == nil {
				events = []agentEvent{}
			}
			payload = gin.H{"ok": true, "cursor": cursor, "events": events}
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		if !writeSSEFrame(w, "events", data) {
			return
		}
	}
}

func writeAgentStreamError(w gin.ResponseWriter, err error) {
	if data, marshalErr := json.Marshal(gin.H{"ok": false, "error": err.Error()}); marshalErr == nil {
		_ = writeSSEFrame(w, "error", data)
	}
}

func (a *App) handleAgentInput(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	var req struct {
		Text   string        `json:"text"`
		Submit *bool         `json:"submit"`
		Mode   string        `json:"mode"`
		Images []agent.Image `json:"images"`
	}
	if !a.readAgentJSON(c, 16<<20, &req) {
		return
	}
	if _, found := a.ownSession(id); found {
		if err := a.agentMgr.Input(c.Request.Context(), id, agent.InputRequest{
			Text: req.Text, Submit: req.Submit, Mode: req.Mode, Images: req.Images,
		}); err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	submit := true
	if req.Submit != nil {
		submit = *req.Submit
	}
	if err := a.agent.sendInput(c.Request.Context(), policy, view, req.Text, submit); err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentKeys(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	var req struct {
		Keys []string `json:"keys"`
	}
	if !a.readAgentJSON(c, 64<<10, &req) {
		return
	}
	if _, found := a.ownSession(id); found {
		if err := a.agentMgr.Keys(c.Request.Context(), id, req.Keys); err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if err := a.agent.sendKeys(c.Request.Context(), policy, view, req.Keys); err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentAbort(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if _, found := a.ownSession(id); found {
		if err := a.agentMgr.Abort(c.Request.Context(), id); err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if view.TmuxPane != "" {
		_ = a.agent.sendKeys(c.Request.Context(), policy, view, []string{"C-c"})
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentConfig(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	id := c.Param("id")
	if _, found := a.ownSession(id); !found {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "session not found"})
		return
	}
	var patch agent.ConfigPatch
	if !a.readAgentJSON(c, 64<<10, &patch) {
		return
	}
	view, err := a.agentMgr.Configure(id, patch)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentCommands(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	commands, err := a.agentMgr.Commands(c.Param("id"))
	if err != nil {
		writeAgentError(c, err)
		return
	}
	if commands == nil {
		commands = []agent.SlashCommand{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "commands": commands})
}

func (a *App) handleAgentFsList(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	limit := 200
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	entries, err := agentListDirectory(c.Query("path"), limit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if entries == nil {
		entries = []agentFileEntry{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "entries": entries})
}

func (a *App) handleAgentFsComplete(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	cwd := strings.TrimSpace(c.Query("cwd"))
	if cwd == "" || !filepath.IsAbs(cwd) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "cwd must be an absolute path"})
		return
	}
	info, err := os.Stat(cwd)
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "cwd does not exist"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if !info.IsDir() {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "cwd is not a directory"})
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	entries, err := agentComplete(cwd, c.Query("path"), limit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if entries == nil {
		entries = []agentFileEntry{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "entries": entries})
}

func (a *App) handleAgentComplete(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if _, found := a.ownSession(id); found {
		entries, err := a.agentMgr.Complete(id, c.Query("path"), limit)
		if err != nil {
			writeAgentError(c, err)
			return
		}
		if entries == nil {
			entries = []agent.FileEntry{}
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "entries": entries})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	entries, err := agentComplete(view.Cwd, c.Query("path"), limit)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "entries": entries})
}

func (a *App) handleAgentPreview(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if _, found := a.ownSession(id); found {
		file, err := a.agentMgr.Preview(id, c.Query("path"))
		if err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "file": file})
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
		return
	}
	preview, err := agentPreviewFile(view.Cwd, c.Query("path"))
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "file": preview})
}

func (a *App) handleAgentUpload(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if _, found := a.ownSession(id); !found {
		if _, err := a.agent.resolveSession(c.Request.Context(), policy, id); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": err.Error()})
			return
		}
	}
	var req struct {
		Name          string `json:"name"`
		Dir           string `json:"dir"`
		Content       string `json:"content"`
		ContentBase64 string `json:"content_base64"`
	}
	if !a.readAgentJSON(c, 12<<20, &req) {
		return
	}
	var data []byte
	if strings.TrimSpace(req.ContentBase64) != "" {
		encoded := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, req.ContentBase64)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "content_base64 is not valid base64"})
			return
		}
		data = decoded
	} else {
		data = []byte(req.Content)
	}
	if len(data) > 8<<20 {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "file exceeds 8 MiB"})
		return
	}
	if _, found := a.ownSession(id); found {
		path, err := a.agentMgr.Upload(id, req.Name, req.Dir, data)
		if err != nil {
			writeAgentError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "path": path, "size": len(data)})
		return
	}
	view, _ := a.agent.resolveSession(c.Request.Context(), policy, id)
	path, err := agentUploadFile(view.Cwd, req.Dir, req.Name, data)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "path": path, "size": len(data)})
}

func (a *App) handleAgentGitStatus(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	id := c.Param("id")
	status, err := a.agentMgr.GitStatus(c.Request.Context(), id)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": status})
}

func (a *App) handleAgentGitDiff(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	id := c.Param("id")
	untracked := false
	if raw := strings.TrimSpace(c.Query("untracked")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "untracked must be a boolean"})
			return
		}
		untracked = parsed
	}
	diff, err := a.agentMgr.GitDiff(c.Request.Context(), id, c.Query("path"), untracked)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "diff": diff})
}

func (a *App) handleAgentHooks(c *gin.Context) {
	if _, ok := a.agentGate(c); !ok {
		return
	}
	var req agent.HookRequest
	if !a.readAgentJSON(c, 16<<20, &req) {
		return
	}
	view, event, err := a.agentMgr.Hooks(req)
	if err != nil {
		writeAgentError(c, err)
		return
	}
	var eventID int64
	if event.Cursor > 0 {
		eventID = int64(event.Cursor)
	}
	c.JSON(http.StatusOK, gin.H{
		"ok": true, "session_id": view.ID, "event_id": eventID,
		"session": view, "event": event,
	})
}

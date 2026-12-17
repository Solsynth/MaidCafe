package daemon

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func agentExpectedSecret(policy config.AgentConfig, terminal config.TerminalConfig, metricsSecret string) string {
	if policy.Secret != "" {
		return policy.Secret
	}
	return terminalExpectedSecret(terminal, metricsSecret)
}

// authorizeAgentHTTP accepts the agent secret, then the terminal secret, then
// metricsSecret — the same fallback chain the terminal uses.
func (a *App) authorizeAgentHTTP(c *gin.Context, policy config.AgentConfig) bool {
	secret, ok := bearerSecret(c.Request)
	expected := agentExpectedSecret(policy, a.rt.Load().terminal, a.cfg.MetricsSecret)
	if !ok || expected == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(expected)) != 1 {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
		return false
	}
	return true
}

func (a *App) agentGate(c *gin.Context) (config.AgentConfig, bool) {
	policy := a.rt.Load().agent
	if !a.authorizeAgentHTTP(c, policy) {
		return policy, false
	}
	if !policy.Enabled {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"ok": false, "error": "agent module disabled"})
		return policy, false
	}
	return policy, true
}

func agentWriteError(c *gin.Context, status int, err error) {
	message := "request failed"
	if err != nil {
		message = err.Error()
	}
	switch {
	case errors.Is(err, errAgentNoCwd):
		status = http.StatusBadRequest
	case errors.Is(err, errAgentPathOutside):
		status = http.StatusBadRequest
	case errors.Is(err, errAgentNotInteractive):
		status = http.StatusConflict
	case errors.Is(err, errAgentNotManaged):
		status = http.StatusConflict
	case errors.Is(err, errAgentTooMany):
		status = http.StatusTooManyRequests
	case errors.Is(err, errAgentTmuxUnavailable):
		status = http.StatusNotImplemented
	}
	c.JSON(status, gin.H{"ok": false, "error": message})
}

func readAgentJSON(c *gin.Context, limit int64, target any) bool {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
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

func (a *App) handleAgentHealth(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":      true,
		"module":  "maidagent",
		"version": "1",
		"tmux":    agentTmuxInstalled(),
		"agents":  agentCatalogViews(policy),
	})
}

func (a *App) handleAgentSessions(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	sessions, tmuxInstalled := a.agent.discover(c.Request.Context(), policy, false)
	c.JSON(http.StatusOK, gin.H{
		"ok":       true,
		"tmux":     tmuxInstalled,
		"agents":   agentCatalogViews(policy),
		"sessions": sessions,
	})
}

func (a *App) handleAgentSession(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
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
	if wait > agentLongPollMax {
		wait = agentLongPollMax
	}
	return wait
}

func (a *App) handleAgentEvents(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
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
	wait := parseAgentWait(c.Query("wait"))
	events, cursor := a.agent.events(c.Request.Context(), view.ID, since, wait)
	if events == nil {
		events = []agentEvent{}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "events": events, "cursor": cursor})
}

func (a *App) handleAgentInput(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	var req struct {
		Text   string `json:"text"`
		Submit *bool  `json:"submit"`
	}
	if !readAgentJSON(c, 2<<20, &req) {
		return
	}
	submit := true
	if req.Submit != nil {
		submit = *req.Submit
	}
	if err := a.agent.sendInput(c.Request.Context(), policy, view, req.Text, submit); err != nil {
		agentWriteError(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentKeys(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	var req struct {
		Keys []string `json:"keys"`
	}
	if !readAgentJSON(c, 64<<10, &req) {
		return
	}
	if err := a.agent.sendKeys(c.Request.Context(), policy, view, req.Keys); err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentStart(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	var req struct {
		Agent string `json:"agent"`
		Cwd   string `json:"cwd"`
		Title string `json:"title"`
	}
	if !readAgentJSON(c, 64<<10, &req) {
		return
	}
	view, err := a.agent.startSession(c.Request.Context(), policy, strings.TrimSpace(req.Agent), req.Cwd, req.Title)
	if err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session": view})
}

func (a *App) handleAgentDelete(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	if err := a.agent.deleteSession(c.Request.Context(), policy, c.Param("id")); err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) handleAgentComplete(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	entries, err := agentComplete(view.Cwd, c.Query("path"), limit)
	if err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "entries": entries})
}

func (a *App) handleAgentPreview(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	preview, err := agentPreviewFile(view.Cwd, c.Query("path"))
	if err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "file": preview})
}

func (a *App) handleAgentUpload(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	view, err := a.agent.resolveSession(c.Request.Context(), policy, c.Param("id"))
	if err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	var req struct {
		Name          string `json:"name"`
		Dir           string `json:"dir"`
		Content       string `json:"content"`
		ContentBase64 string `json:"content_base64"`
	}
	if !readAgentJSON(c, 12<<20, &req) {
		return
	}
	var data []byte
	if strings.TrimSpace(req.ContentBase64) != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.ContentBase64)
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
	path, err := agentUploadFile(view.Cwd, req.Dir, req.Name, data)
	if err != nil {
		agentWriteError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "path": path, "size": len(data)})
}

func (a *App) handleAgentHook(c *gin.Context) {
	policy, ok := a.agentGate(c)
	if !ok {
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Agent     string `json:"agent"`
		Title     string `json:"title"`
		Cwd       string `json:"cwd"`
		Event     *struct {
			Kind   string       `json:"kind"`
			Role   string       `json:"role"`
			Text   string       `json:"text"`
			Title  string       `json:"title"`
			Images []agentImage `json:"images"`
		} `json:"event"`
	}
	if !readAgentJSON(c, 16<<20, &req) {
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		if strings.TrimSpace(req.Agent) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "agent is required when creating a hook session"})
			return
		}
		if !agentAllowed(policy, req.Agent) {
			c.JSON(http.StatusForbidden, gin.H{"ok": false, "error": "agent is not allowed by daemon.agent.allowedAgents"})
			return
		}
		view := a.agent.registerHookSession(req.Agent, req.Title, req.Cwd)
		sessionID = view.ID
	} else if strings.HasPrefix(sessionID, "hook:") {
		a.agent.ensureHookMeta(sessionID, req.Agent, req.Title, req.Cwd)
	} else if _, err := a.agent.resolveSession(c.Request.Context(), policy, sessionID); err != nil {
		agentWriteError(c, http.StatusNotFound, err)
		return
	}
	var eventID int64
	if req.Event != nil {
		if len(req.Event.Images) > agentHookMaxImages {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "too many images on one event"})
			return
		}
		images := make([]agentImage, 0, len(req.Event.Images))
		for _, image := range req.Event.Images {
			clean, err := validateAgentImage(image)
			if err != nil {
				agentWriteError(c, http.StatusBadRequest, err)
				return
			}
			images = append(images, clean)
		}
		event := a.agent.appendEvent(sessionID, agentEvent{
			Kind:   strings.TrimSpace(req.Event.Kind),
			Role:   strings.TrimSpace(req.Event.Role),
			Text:   req.Event.Text,
			Title:  req.Event.Title,
			Images: images,
		})
		eventID = event.ID
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "session_id": sessionID, "event_id": eventID})
}

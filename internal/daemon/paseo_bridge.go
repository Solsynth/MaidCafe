package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

const (
	paseoBridgeMaxEvents = 200
	paseoPollMaxWait     = 30 * time.Second
)

// paseoBridgeEvent is one push event emitted by the PaseoMaid plugin (e.g.
// agent.turn.after, agent.permission.before, persona.report).
type paseoBridgeEvent struct {
	Seq     uint64          `json:"seq"`
	Event   string          `json:"event"`
	TS      int64           `json:"ts"`
	Summary string          `json:"summary,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type paseoOpResult struct {
	Status     string
	ResultJSON string
	Error      string
}

type paseoWireMessage struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Kind             string          `json:"kind,omitempty"`
	Payload          json.RawMessage `json:"payload,omitempty"`
	TimeoutSeconds   int             `json:"timeout_seconds,omitempty"`
	Status           string          `json:"status,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"`
	Error            string          `json:"error,omitempty"`
	PluginVersion    string          `json:"plugin_version,omitempty"`
	Capabilities     []string        `json:"capabilities,omitempty"`
	DaemonID         string          `json:"daemon_id,omitempty"`
	DaemonVersion    string          `json:"daemon_version,omitempty"`
	HeartbeatSeconds int             `json:"heartbeat_seconds,omitempty"`
	Event            string          `json:"event,omitempty"`
	Summary          string          `json:"summary,omitempty"`
	Data             json.RawMessage `json:"data,omitempty"`
	TS               int64           `json:"ts,omitempty"`
}

// paseoBridge owns the local WebSocket session from the PaseoMaid plugin and
// multiplexes cloud-relayed paseo.* operations plus plugin push events.
type paseoBridge struct {
	logger *slog.Logger

	mu            sync.Mutex
	conn          *websocket.Conn
	writeMu       sync.Mutex
	connected     bool
	pluginVersion string
	capabilities  []string
	connectedAt   time.Time
	pending       map[string]chan paseoOpResult

	eventsMu   sync.Mutex
	events     []paseoBridgeEvent
	nextSeq    uint64
	eventWake  chan struct{}
}

func newPaseoBridge(logger *slog.Logger) *paseoBridge {
	if logger == nil {
		logger = slog.Default()
	}
	return &paseoBridge{
		logger:    logger,
		pending:   make(map[string]chan paseoOpResult),
		eventWake: make(chan struct{}),
	}
}

// CloseAll closes any active PaseoMaid bridge socket and fails in-flight ops.
func (b *paseoBridge) CloseAll() {
	if b == nil {
		return
	}
	b.mu.Lock()
	conn := b.conn
	b.conn = nil
	b.connected = false
	pending := b.pending
	b.pending = make(map[string]chan paseoOpResult)
	b.mu.Unlock()

	if conn != nil {
		_ = conn.Close(websocket.StatusGoingAway, "daemon shutdown")
	}
	for _, ch := range pending {
		select {
		case ch <- paseoOpResult{Status: "failed", Error: "MaidCafe daemon shutting down"}:
		default:
		}
	}
}

func (b *paseoBridge) statusSnapshot() map[string]any {
	b.mu.Lock()
	connected := b.connected
	pluginVersion := b.pluginVersion
	caps := append([]string(nil), b.capabilities...)
	connectedAt := b.connectedAt
	b.mu.Unlock()

	b.eventsMu.Lock()
	eventCount := len(b.events)
	latestSeq := b.nextSeq
	b.eventsMu.Unlock()

	out := map[string]any{
		"ok":             true,
		"connected":      connected,
		"plugin_version": pluginVersion,
		"capabilities":   caps,
		"buffered_events": eventCount,
		"latest_seq":     latestSeq,
	}
	if !connectedAt.IsZero() {
		out["connected_at"] = connectedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (b *paseoBridge) sendJSON(ctx context.Context, conn *websocket.Conn, msg paseoWireMessage) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, raw)
}

func (b *paseoBridge) recordEvent(eventName, summary string, ts int64, data json.RawMessage) {
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	b.eventsMu.Lock()
	b.nextSeq++
	ev := paseoBridgeEvent{
		Seq:     b.nextSeq,
		Event:   eventName,
		TS:      ts,
		Summary: summary,
		Data:    data,
	}
	b.events = append(b.events, ev)
	if len(b.events) > paseoBridgeMaxEvents {
		b.events = append([]paseoBridgeEvent(nil), b.events[len(b.events)-paseoBridgeMaxEvents:]...)
	}
	close(b.eventWake)
	b.eventWake = make(chan struct{})
	b.eventsMu.Unlock()
}

func (b *paseoBridge) pollEvents(ctx context.Context, since uint64, wait time.Duration) ([]paseoBridgeEvent, uint64) {
	if wait < 0 {
		wait = 0
	}
	if wait > paseoPollMaxWait {
		wait = paseoPollMaxWait
	}
	deadline := time.Now().Add(wait)
	for {
		b.eventsMu.Lock()
		var matched []paseoBridgeEvent
		for _, ev := range b.events {
			if ev.Seq > since {
				matched = append(matched, ev)
			}
		}
		cursor := b.nextSeq
		wake := b.eventWake
		b.eventsMu.Unlock()

		if len(matched) > 0 || wait == 0 {
			if matched == nil {
				matched = []paseoBridgeEvent{}
			}
			return matched, cursor
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return []paseoBridgeEvent{}, cursor
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return []paseoBridgeEvent{}, cursor
		case <-wake:
			timer.Stop()
		case <-timer.C:
			return []paseoBridgeEvent{}, cursor
		}
	}
}

// dispatch sends one paseo.* operation to the connected PaseoMaid plugin and
// waits for its op_result or context cancellation.
func (b *paseoBridge) dispatch(ctx context.Context, op agentOperation) agentOperationOutcome {
	if b == nil {
		return agentOperationFailed(errors.New("Paseo bridge is unavailable"))
	}
	b.mu.Lock()
	conn := b.conn
	connected := b.connected
	if !connected || conn == nil {
		b.mu.Unlock()
		return agentOperationFailed(errors.New("PaseoMaid plugin is not connected to this MaidCafe daemon (install and enable PaseoMaid in Paseo)"))
	}
	ch := make(chan paseoOpResult, 1)
	b.pending[op.ID] = ch
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.pending, op.ID)
		b.mu.Unlock()
	}()

	payload := op.Payload
	if len(strings.TrimSpace(string(payload))) == 0 {
		payload = json.RawMessage(`{}`)
	}
	if err := b.sendJSON(ctx, conn, paseoWireMessage{
		Type:           "op",
		ID:             op.ID,
		Kind:           op.Kind,
		Payload:        payload,
		TimeoutSeconds: op.TimeoutSeconds,
	}); err != nil {
		return agentOperationFailed(fmt.Errorf("send operation to PaseoMaid: %w", err))
	}

	select {
	case res := <-ch:
		status := strings.ToLower(strings.TrimSpace(res.Status))
		if status == "" {
			status = "completed"
		}
		return agentOperationOutcome{
			Status:     status,
			ResultJSON: res.ResultJSON,
			Error:      res.Error,
		}
	case <-ctx.Done():
		_ = b.sendJSON(context.Background(), conn, paseoWireMessage{
			Type: "op_cancel",
			ID:   op.ID,
		})
		return agentOperationOutcome{
			Status: "canceled",
			Error:  "operation canceled",
		}
	}
}

func paseoExpectedSecret(agentCfg config.AgentConfig, termCfg config.TerminalConfig, metricsSecret string) string {
	if s := strings.TrimSpace(agentCfg.Secret); s != "" {
		return s
	}
	if s := strings.TrimSpace(termCfg.Secret); s != "" {
		return s
	}
	return strings.TrimSpace(metricsSecret)
}

func authorizePaseoBridgeRequest(r *http.Request, expected string) bool {
	if strings.TrimSpace(expected) == "" {
		return true
	}
	if authorizedRequest(r, expected) {
		return true
	}
	if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) == 1 {
			return true
		}
	}
	for _, proto := range strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		p := strings.TrimSpace(proto)
		if strings.HasPrefix(p, "bearer.") {
			tok := strings.TrimPrefix(p, "bearer.")
			if subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) == 1 {
				return true
			}
		}
	}
	return false
}

func (a *App) mountPaseoRoutes(router *gin.Engine) {
	router.GET("/api/v1/paseo/status", func(c *gin.Context) {
		rt := a.rt.Load()
		expected := paseoExpectedSecret(rt.agent, rt.terminal, a.cfg.MetricsSecret)
		if !authorizePaseoBridgeRequest(c.Request, expected) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
			return
		}
		if a.paseoBridge == nil {
			c.JSON(http.StatusOK, gin.H{"ok": true, "connected": false})
			return
		}
		c.JSON(http.StatusOK, a.paseoBridge.statusSnapshot())
	})

	router.GET("/api/v1/paseo/bridge", a.handlePaseoBridgeWS)
}

func (a *App) handlePaseoBridgeWS(c *gin.Context) {
	rt := a.rt.Load()
	if !rt.agent.Enabled {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"ok": false, "error": "agent/paseo module is disabled"})
		return
	}
	expected := paseoExpectedSecret(rt.agent, rt.terminal, a.cfg.MetricsSecret)
	if !authorizePaseoBridgeRequest(c.Request, expected) {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "unauthorized"})
		return
	}
	if a.paseoBridge == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": "paseo bridge unavailable"})
		return
	}

	conn, err := websocket.Accept(terminalWriter{c.Writer}, c.Request, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(8 << 20)

	b := a.paseoBridge
	b.mu.Lock()
	prev := b.conn
	b.conn = conn
	b.connected = true
	b.connectedAt = time.Now()
	b.mu.Unlock()
	if prev != nil {
		_ = prev.Close(websocket.StatusGoingAway, "replaced by new PaseoMaid connection")
	}

	b.logger.Info("PaseoMaid bridge connected", "remote", c.Request.RemoteAddr)
	defer func() {
		b.mu.Lock()
		if b.conn == conn {
			b.conn = nil
			b.connected = false
			for id, ch := range b.pending {
				select {
				case ch <- paseoOpResult{Status: "failed", Error: "PaseoMaid bridge disconnected"}:
				default:
				}
				delete(b.pending, id)
			}
		}
		b.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "bridge closed")
		b.logger.Info("PaseoMaid bridge disconnected", "remote", c.Request.RemoteAddr)
	}()

	ctx := c.Request.Context()
	for {
		typ, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg paseoWireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "hello":
			b.mu.Lock()
			if b.conn == conn {
				b.pluginVersion = strings.TrimSpace(msg.PluginVersion)
				b.capabilities = append([]string(nil), msg.Capabilities...)
			}
			b.mu.Unlock()
			_ = b.sendJSON(ctx, conn, paseoWireMessage{
				Type:             "hello_ack",
				DaemonID:         strings.TrimSpace(a.cfg.ID),
				DaemonVersion:    strings.TrimSpace(a.effectiveVersion(a.cfg.Version)),
				HeartbeatSeconds: 20,
			})
		case "ping":
			_ = b.sendJSON(ctx, conn, paseoWireMessage{
				Type: "pong",
				TS:   time.Now().UnixMilli(),
			})
		case "op_result":
			id := strings.TrimSpace(msg.ID)
			if id == "" {
				continue
			}
			resultJSON := "{}"
			if len(strings.TrimSpace(string(msg.Result))) > 0 {
				resultJSON = string(msg.Result)
			}
			b.mu.Lock()
			ch := b.pending[id]
			b.mu.Unlock()
			if ch != nil {
				select {
				case ch <- paseoOpResult{
					Status:     msg.Status,
					ResultJSON: resultJSON,
					Error:      msg.Error,
				}:
				default:
				}
			}
		case "event":
			if evName := strings.TrimSpace(msg.Event); evName != "" {
				b.recordEvent(evName, msg.Summary, msg.TS, msg.Data)
			}
		}
	}
}

func (a *App) executePaseoOperation(ctx context.Context, kind string, op agentOperation, raw json.RawMessage) agentOperationOutcome {
	policy := a.rt.Load().agent
	if !policy.Enabled {
		return agentOperationFailed(errors.New("agent/paseo module disabled"))
	}
	if a.paseoBridge == nil {
		return agentOperationFailed(errors.New("paseo bridge unavailable"))
	}
	switch kind {
	case "paseo.bridge.status":
		return agentOperationCompleted(a.paseoBridge.statusSnapshot())
	case "paseo.events.poll":
		var in struct {
			Since       uint64 `json:"since"`
			WaitSeconds int    `json:"wait_seconds"`
		}
		_ = json.Unmarshal(raw, &in)
		wait := time.Duration(in.WaitSeconds) * time.Second
		events, cursor := a.paseoBridge.pollEvents(ctx, in.Since, wait)
		return agentOperationCompleted(map[string]any{
			"ok":     true,
			"events": events,
			"cursor": cursor,
		})
	default:
		op.Kind = kind
		return a.paseoBridge.dispatch(ctx, op)
	}
}

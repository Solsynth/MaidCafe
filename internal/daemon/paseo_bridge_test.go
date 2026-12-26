package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func TestPaseoBridgeDispatchAndEvents(t *testing.T) {
	cfg := config.DaemonConfig{
		ID:            "daemon-test",
		Version:       "1.0.0",
		MetricsSecret: "secret-123",
		Agent:         config.AgentConfig{Enabled: true},
	}
	app := &App{
		cfg:         cfg,
		logger:      slog.Default(),
		paseoBridge: newPaseoBridge(slog.Default()),
		agentOps:    make(map[string]context.CancelFunc),
	}
	app.rt.Store(newReloadableConfig(cfg))
	router := app.buildRouter()
	srv := httptest.NewServer(router)
	defer srv.Close()

	// Without a connected plugin, paseo.* ops return an actionable error.
	offline := app.executeAgentOperation(context.Background(), agentOperation{
		ID: "op-offline", Kind: "paseo.agents.list", Payload: json.RawMessage(`{}`),
	})
	if offline.Status != "failed" || !strings.Contains(offline.Error, "PaseoMaid") {
		t.Fatalf("offline outcome = %#v", offline)
	}

	// Connect a fake PaseoMaid plugin over WebSocket.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/paseo/bridge?token=secret-123"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")

	helloRaw, _ := json.Marshal(paseoWireMessage{
		Type:          "hello",
		PluginVersion: "0.1.0",
		Capabilities:  []string{"paseo", "paseo.agents"},
	})
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	var ack paseoWireMessage
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Type != "hello_ack" || ack.DaemonID != "daemon-test" {
		t.Fatalf("hello_ack = %s", string(ackRaw))
	}

	// Fake plugin loop responding to one op.
	go func() {
		_, raw, readErr := conn.Read(ctx)
		if readErr != nil {
			return
		}
		var req paseoWireMessage
		_ = json.Unmarshal(raw, &req)
		if req.Type == "op" && req.Kind == "paseo.agents.create" {
			respRaw, _ := json.Marshal(paseoWireMessage{
				Type:   "op_result",
				ID:     req.ID,
				Status: "completed",
				Result: json.RawMessage(`{"agentId":"ag_123","status":"running"}`),
			})
			_ = conn.Write(ctx, websocket.MessageText, respRaw)
		}
	}()

	outcome := app.executeAgentOperation(ctx, agentOperation{
		ID:      "op-create",
		Kind:    "paseo.agents.create",
		Payload: json.RawMessage(`{"provider":"codex/gpt-5.4","prompt":"fix tests"}`),
	})
	if outcome.Status != "completed" || !strings.Contains(outcome.ResultJSON, `"ag_123"`) {
		t.Fatalf("create outcome = %#v", outcome)
	}

	// Push an event from the plugin and verify paseo.events.poll receives it.
	evRaw, _ := json.Marshal(paseoWireMessage{
		Type:    "event",
		Event:   "agent.turn.after",
		Summary: "Turn completed on ag_123",
		Data:    json.RawMessage(`{"agent_id":"ag_123","outcome":{"kind":"completed"}}`),
	})
	if err := conn.Write(ctx, websocket.MessageText, evRaw); err != nil {
		t.Fatalf("write event: %v", err)
	}

	polled := app.executeAgentOperation(ctx, agentOperation{
		ID:      "op-poll",
		Kind:    "paseo.events.poll",
		Payload: json.RawMessage(`{"since":0,"wait_seconds":2}`),
	})
	if polled.Status != "completed" || !strings.Contains(polled.ResultJSON, `"agent.turn.after"`) {
		t.Fatalf("poll outcome = %#v", polled)
	}
}

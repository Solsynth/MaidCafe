package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type agentOperation struct {
	ID             string
	Kind           string
	Payload        json.RawMessage
	TimeoutSeconds int
}

type agentOperationOutcome struct {
	Status     string
	ResultJSON string
	Error      string
}

type agentSpawnPayload struct {
	Agent  string `json:"agent"`
	Cwd    string `json:"cwd"`
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
}

type agentSendPayload struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Submit    *bool  `json:"submit"`
}

type agentEventsPayload struct {
	SessionID   string `json:"session_id"`
	Since       int64  `json:"since"`
	WaitSeconds int    `json:"wait_seconds"`
}

type agentClosePayload struct {
	SessionID string `json:"session_id"`
}

type agentOncePayload struct {
	Agent          string `json:"agent"`
	Prompt         string `json:"prompt"`
	Cwd            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func agentOperationFailed(err error) agentOperationOutcome {
	message := "request failed"
	if err != nil {
		message = err.Error()
	}
	return agentOperationOutcome{Status: "failed", Error: message}
}

func agentOperationCompleted(value any) agentOperationOutcome {
	encoded, err := json.Marshal(value)
	if err != nil {
		return agentOperationFailed(err)
	}
	return agentOperationOutcome{Status: "completed", ResultJSON: string(encoded)}
}

// executeAgentOperation dispatches one cloud-relayed workstation operation to
// the existing maidagent module. It is shared by the gRPC stream and the
// legacy HTTPS polling relay.
func (a *App) executeAgentOperation(ctx context.Context, op agentOperation) agentOperationOutcome {
	policy := a.rt.Load().agent
	if !policy.Enabled {
		return agentOperationFailed(fmt.Errorf("agent module disabled"))
	}
	if a.agent == nil {
		return agentOperationFailed(fmt.Errorf("agent module unavailable"))
	}
	raw := op.Payload
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = json.RawMessage(`{}`)
	}
	kind := strings.ToLower(strings.TrimSpace(op.Kind))
	switch kind {
	case "list":
		sessions, tmuxInstalled := a.agent.discover(ctx, policy, false)
		return agentOperationCompleted(map[string]any{
			"sessions": sessions,
			"tmux":     tmuxInstalled,
		})
	case "spawn":
		var in agentSpawnPayload
		if err := json.Unmarshal(raw, &in); err != nil {
			return agentOperationFailed(fmt.Errorf("invalid arguments: %w", err))
		}
		cwd, err := agentResolveOperationCwd(ctx, policy, in.Cwd)
		if err != nil {
			return agentOperationFailed(err)
		}
		view, err := a.agent.startSession(ctx, policy, strings.TrimSpace(in.Agent), cwd, in.Title)
		if err != nil {
			return agentOperationFailed(err)
		}
		if strings.TrimSpace(in.Prompt) != "" {
			if err := a.agent.sendInput(ctx, policy, view, in.Prompt, true); err != nil {
				return agentOperationFailed(fmt.Errorf("session %s spawned but prompt failed: %w", view.ID, err))
			}
		}
		return agentOperationCompleted(map[string]any{"session": view})
	case "send":
		var in agentSendPayload
		if err := json.Unmarshal(raw, &in); err != nil {
			return agentOperationFailed(fmt.Errorf("invalid arguments: %w", err))
		}
		view, err := a.agent.resolveSession(ctx, policy, strings.TrimSpace(in.SessionID))
		if err != nil {
			return agentOperationFailed(err)
		}
		submit := true
		if in.Submit != nil {
			submit = *in.Submit
		}
		if err := a.agent.sendInput(ctx, policy, view, in.Text, submit); err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{"ok": true, "session_id": view.ID})
	case "events":
		var in agentEventsPayload
		if err := json.Unmarshal(raw, &in); err != nil {
			return agentOperationFailed(fmt.Errorf("invalid arguments: %w", err))
		}
		view, err := a.agent.resolveSession(ctx, policy, strings.TrimSpace(in.SessionID))
		if err != nil {
			return agentOperationFailed(err)
		}
		a.agent.ensureCapture(ctx, policy, view)
		a.agent.ensureWatcher(view)
		wait := time.Duration(in.WaitSeconds) * time.Second
		if wait < 0 {
			wait = 0
		}
		if wait > agentLongPollMax {
			wait = agentLongPollMax
		}
		events, cursor := a.agent.events(ctx, view.ID, in.Since, wait)
		if events == nil {
			events = []agentEvent{}
		}
		if refreshed, resolveErr := a.agent.resolveSession(ctx, policy, view.ID); resolveErr == nil {
			view = refreshed
		}
		return agentOperationCompleted(map[string]any{
			"session": view,
			"events":  events,
			"cursor":  cursor,
		})
	case "close":
		var in agentClosePayload
		if err := json.Unmarshal(raw, &in); err != nil {
			return agentOperationFailed(fmt.Errorf("invalid arguments: %w", err))
		}
		sessionID := strings.TrimSpace(in.SessionID)
		if err := a.agent.deleteSession(ctx, policy, sessionID); err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{"closed": sessionID})
	case "once":
		var in agentOncePayload
		if err := json.Unmarshal(raw, &in); err != nil {
			return agentOperationFailed(fmt.Errorf("invalid arguments: %w", err))
		}
		timeout := in.TimeoutSeconds
		if timeout <= 0 {
			timeout = op.TimeoutSeconds
		}
		result, err := a.runAgentOnce(ctx, policy, in.Agent, in.Prompt, in.Cwd, timeout)
		if err != nil {
			if encoded, marshalErr := json.Marshal(result); marshalErr == nil && (result.Output != "" || result.Stderr != "" || result.ExitCode != 0) {
				return agentOperationOutcome{Status: "failed", ResultJSON: string(encoded), Error: err.Error()}
			}
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(result)
	default:
		return agentOperationFailed(fmt.Errorf("unsupported operation kind %q", op.Kind))
	}
}

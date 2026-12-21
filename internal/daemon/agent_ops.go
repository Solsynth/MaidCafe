package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/agent"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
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

type agentCapabilitiesPayload struct {
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd"`
	Refresh bool   `json:"refresh"`
}

type agentAbortPayload struct {
	SessionID string `json:"session_id"`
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

func agentOperationCompletedRaw(data []byte) agentOperationOutcome {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agentOperationOutcome{Status: "completed", ResultJSON: "{}"}
	}
	return agentOperationOutcome{Status: "completed", ResultJSON: string(data)}
}

// executeAgentOperation dispatches one cloud-relayed workstation operation to
// the daemon's modules (coding agents, files, host inspection, native ops,
// configured actions, tasks, and terminal sessions). It is shared by the gRPC
// stream and the legacy HTTPS polling relay.
func (a *App) executeAgentOperation(ctx context.Context, op agentOperation) agentOperationOutcome {
	raw := op.Payload
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = json.RawMessage(`{}`)
	}
	kind := strings.ToLower(strings.TrimSpace(op.Kind))

	// File operations (confined to configured daemon file roots).
	if isFileActionSlug(kind) {
		if !a.hasModule(config.ModuleFiles) {
			return agentOperationFailed(fmt.Errorf("files module disabled"))
		}
		result, reqErr := a.runStdioFileAction(ctx, kind, raw)
		if reqErr != nil {
			return agentOperationFailed(fmt.Errorf("%s", reqErr.message))
		}
		return agentOperationCompleted(result)
	}

	// Native host operations (container.*, process.kill, systemd.*, package.*, firewall.*, compose.*).
	if isNativeOpSlug(kind) {
		if !a.hasModule(config.ModuleOperations) || a.ops == nil {
			return agentOperationFailed(fmt.Errorf("operations module disabled"))
		}
		var params opParams
		var values map[string]any
		if json.Unmarshal(raw, &values) == nil {
			params = nativeParamsFromValues(kind, values)
		}
		result, _, reqErr := a.ops.dispatch(ctx, kind, params, "relay", "cloud-relay")
		if reqErr != nil {
			return agentOperationFailed(fmt.Errorf("%s", reqErr.message))
		}
		return agentOperationCompleted(result)
	}

	switch kind {
	case "list", "spawn", "send", "events", "close", "once", "agent.capabilities", "agent.abort":
		return a.executeCodingAgentOperation(ctx, kind, op, raw)

	case "metrics.snapshot":
		if !a.hasModule(config.ModuleMetrics) || a.metrics == nil {
			return agentOperationFailed(fmt.Errorf("metrics module disabled"))
		}
		return agentOperationCompleted(a.metrics.Collect())

	case "health.snapshot":
		if !a.hasModule(config.ModuleMetrics) || a.metrics == nil {
			return agentOperationFailed(fmt.Errorf("metrics module disabled"))
		}
		sample := a.metrics.Collect()
		return agentOperationCompleted(evaluateHealth(sample, sample.SentAt))

	case "processes.list":
		if !a.hasModule(config.ModuleProcesses) || a.processes == nil {
			return agentOperationFailed(fmt.Errorf("processes module disabled"))
		}
		var in struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(raw, &in)
		limit := a.cfg.ProcessesLimit
		if in.Limit > 0 {
			limit = in.Limit
		}
		if limit <= 0 {
			limit = 50
		}
		entries, err := a.processes.collectEntries(ctx, limit)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(processesPayload{Processes: entries})

	case "systemd.list":
		if !a.hasModule(config.ModuleSystemd) || a.systemd == nil {
			return agentOperationFailed(fmt.Errorf("systemd module disabled"))
		}
		data, err := a.systemd.snapshot(ctx)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompletedRaw(data)

	case "runtimes.list":
		if !a.hasModule(config.ModuleRuntimes) || a.runtimes == nil {
			return agentOperationFailed(fmt.Errorf("runtimes module disabled"))
		}
		data, err := a.runtimes.collect(ctx)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompletedRaw(data)

	case "containers.list":
		if !a.hasModule(config.ModuleContainers) || a.containers == nil {
			return agentOperationFailed(fmt.Errorf("containers module disabled"))
		}
		data, err := a.containers.snapshot(ctx)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompletedRaw(data)

	case "containers.inspect":
		if !a.hasModule(config.ModuleContainers) || a.containers == nil {
			return agentOperationFailed(fmt.Errorf("containers module disabled"))
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
			return agentOperationFailed(fmt.Errorf("container id is required"))
		}
		ref, found, err := a.resolveContainer(ctx, strings.TrimSpace(in.ID))
		if err != nil {
			return agentOperationFailed(err)
		}
		if !found {
			return agentOperationFailed(fmt.Errorf("no such container"))
		}
		info, err := inspectContainer(ctx, ref.Path, ref.ID)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{
			"container": ref.ID,
			"name":      ref.Name,
			"runtime":   ref.Runtime,
			"inspect":   json.RawMessage(info.JSON),
		})

	case "containers.stats":
		if !a.hasModule(config.ModuleContainers) || a.containers == nil {
			return agentOperationFailed(fmt.Errorf("containers module disabled"))
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
			return agentOperationFailed(fmt.Errorf("container id is required"))
		}
		ref, found, err := a.resolveContainer(ctx, strings.TrimSpace(in.ID))
		if err != nil {
			return agentOperationFailed(err)
		}
		if !found {
			return agentOperationFailed(fmt.Errorf("no such container"))
		}
		stats, err := containerStatsFor(ctx, ref)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(stats)

	case "containers.logs":
		if !a.hasModule(config.ModuleLogs) || a.logs == nil {
			return agentOperationFailed(fmt.Errorf("logs module disabled"))
		}
		var in struct {
			ID     string `json:"id"`
			Source string `json:"source"`
			Lines  int    `json:"lines"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
			return agentOperationFailed(fmt.Errorf("container id is required"))
		}
		source := strings.ToLower(strings.TrimSpace(in.Source))
		if source == "" {
			source = "captured"
		}
		if source != "captured" && source != "runtime" {
			return agentOperationFailed(fmt.Errorf("source must be captured or runtime"))
		}
		lines := in.Lines
		if lines <= 0 {
			lines = 200
		}
		if lines > containerLogRingLines {
			lines = containerLogRingLines
		}
		if source == "captured" {
			return agentOperationCompleted(map[string]any{
				"container": strings.TrimSpace(in.ID),
				"source":    source,
				"lines":     a.logs.store.Snapshot(strings.TrimSpace(in.ID), lines),
			})
		}
		ref, found, err := a.resolveContainer(ctx, strings.TrimSpace(in.ID))
		if err != nil {
			return agentOperationFailed(err)
		}
		if !found {
			return agentOperationFailed(fmt.Errorf("no such container"))
		}
		logLines, err := runtimeLogs(ctx, ref.Path, ref.ID, lines)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{
			"container": ref.ID,
			"name":      ref.Name,
			"source":    source,
			"lines":     logLines,
		})

	case "images.list":
		if !a.hasModule(config.ModuleImages) || a.images == nil {
			return agentOperationFailed(fmt.Errorf("images module disabled"))
		}
		data, err := a.images.snapshot(ctx)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompletedRaw(data)

	case "compose.stacks":
		if !a.hasModule(config.ModuleCompose) || a.composeStacks == nil {
			return agentOperationFailed(fmt.Errorf("compose module disabled"))
		}
		stacks, err := a.composeStackViews(ctx)
		if err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{
			"ok":     true,
			"stacks": stacks,
			"scan":   a.composeScanView(),
		})

	case "updates.list":
		if !a.hasModule(config.ModuleUpdates) || a.updateCheck == nil {
			return agentOperationFailed(fmt.Errorf("updates module disabled"))
		}
		a.updateCheck.ForgetStale(ctx)
		interval := int64(0)
		if rt := a.rt.Load(); rt != nil {
			interval = int64(rt.intervals.updateCheck.Seconds())
		}
		return agentOperationCompleted(containerUpdatesPayload{
			IntervalSeconds: interval,
			Containers:      a.updateCheck.Results(),
		})

	case "action.invoke":
		if !a.hasModule(config.ModuleWebhooks) || a.executor == nil {
			return agentOperationFailed(fmt.Errorf("webhooks module disabled"))
		}
		var in struct {
			Name string          `json:"name"`
			Body json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.Name) == "" {
			return agentOperationFailed(fmt.Errorf("action name is required"))
		}
		body := in.Body
		if len(strings.TrimSpace(string(body))) == 0 {
			body = json.RawMessage(`{}`)
		}
		resp, reqErr := a.executor.RunAction(ctx, strings.TrimSpace(in.Name), body, "relay", "cloud-relay")
		if reqErr != nil {
			return agentOperationFailed(fmt.Errorf("%s", reqErr.message))
		}
		return agentOperationCompleted(resp)

	case "tasks.list":
		if !a.hasModule(config.ModuleOperations) || a.tasks == nil {
			return agentOperationFailed(fmt.Errorf("operations module disabled"))
		}
		var in struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(raw, &in)
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > taskListLimit {
			limit = taskListLimit
		}
		return agentOperationCompleted(map[string]any{"ok": true, "tasks": a.tasks.list(limit)})

	case "tasks.get":
		if !a.hasModule(config.ModuleOperations) || a.tasks == nil {
			return agentOperationFailed(fmt.Errorf("operations module disabled"))
		}
		var in struct {
			ID    string `json:"id"`
			Since *int64 `json:"since"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
			return agentOperationFailed(fmt.Errorf("task id is required"))
		}
		task, ok := a.tasks.get(strings.TrimSpace(in.ID))
		if !ok {
			return agentOperationFailed(fmt.Errorf("no such task"))
		}
		since := int64(-1)
		if in.Since != nil && *in.Since >= 0 {
			since = *in.Since
		}
		chunk, from, truncated := task.outputSince(since)
		return agentOperationCompleted(taskResponse{
			OK:              true,
			Task:            task.snapshot(),
			Output:          string(chunk),
			OutputFrom:      from,
			OutputTruncated: truncated,
		})

	case "tasks.cancel":
		if !a.hasModule(config.ModuleOperations) || a.tasks == nil {
			return agentOperationFailed(fmt.Errorf("operations module disabled"))
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
			return agentOperationFailed(fmt.Errorf("task id is required"))
		}
		task, ok := a.tasks.get(strings.TrimSpace(in.ID))
		if !ok {
			return agentOperationFailed(fmt.Errorf("no such task"))
		}
		task.cancelRun()
		return agentOperationCompleted(map[string]any{"ok": true, "task": task.snapshot()})

	case "terminal.sessions":
		if !a.hasModule(config.ModuleTerminal) {
			return agentOperationFailed(fmt.Errorf("terminal module disabled"))
		}
		policy := a.rt.Load().terminal
		if !policy.Enabled {
			return agentOperationFailed(fmt.Errorf("terminal module disabled"))
		}
		var in struct {
			User string `json:"user"`
		}
		_ = json.Unmarshal(raw, &in)
		sessions, installed, err := listTmuxSessions(ctx, policy, strings.TrimSpace(in.User))
		if err != nil {
			return agentOperationFailed(err)
		}
		if !installed {
			return agentOperationFailed(errTerminalTmuxUnavailable)
		}
		if sessions == nil {
			sessions = []tmuxSessionView{}
		}
		return agentOperationCompleted(map[string]any{"ok": true, "tmux": true, "sessions": sessions})

	case "terminal.session.kill":
		if !a.hasModule(config.ModuleTerminal) {
			return agentOperationFailed(fmt.Errorf("terminal module disabled"))
		}
		policy := a.rt.Load().terminal
		if !policy.Enabled {
			return agentOperationFailed(fmt.Errorf("terminal module disabled"))
		}
		var in struct {
			Name string `json:"name"`
			User string `json:"user"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.Name) == "" {
			return agentOperationFailed(fmt.Errorf("session name is required"))
		}
		name := strings.TrimSpace(in.Name)
		if !terminalTmuxName.MatchString(name) {
			return agentOperationFailed(errTerminalTmuxInvalid)
		}
		if !terminalTmuxInstalled() {
			return agentOperationFailed(errTerminalTmuxUnavailable)
		}
		if !tmuxSessionExists(ctx, policy, strings.TrimSpace(in.User), name) {
			return agentOperationFailed(fmt.Errorf("no such tmux session"))
		}
		if err := killTmuxSession(ctx, policy, strings.TrimSpace(in.User), name); err != nil {
			return agentOperationFailed(err)
		}
		return agentOperationCompleted(map[string]any{"ok": true, "killed": name})

	default:
		return agentOperationFailed(fmt.Errorf("unsupported operation kind %q", op.Kind))
	}
}

func (a *App) executeCodingAgentOperation(ctx context.Context, kind string, op agentOperation, raw json.RawMessage) agentOperationOutcome {
	policy := a.rt.Load().agent
	if !policy.Enabled {
		return agentOperationFailed(fmt.Errorf("agent module disabled"))
	}
	if a.agent == nil {
		return agentOperationFailed(fmt.Errorf("agent module unavailable"))
	}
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
	case "agent.capabilities":
		var in agentCapabilitiesPayload
		_ = json.Unmarshal(raw, &in)
		if a.agentMgr == nil {
			return agentOperationCompleted(map[string]any{"ok": true, "capabilities": []agent.Capabilities{}})
		}
		var ids []string
		if strings.TrimSpace(in.Agent) == "" {
			for _, spec := range agent.Catalog {
				ids = append(ids, spec.ID)
			}
		} else {
			ids = []string{strings.TrimSpace(in.Agent)}
		}
		results := make([]agent.Capabilities, 0, len(ids))
		for _, id := range ids {
			caps, err := a.agentMgr.Capabilities(ctx, id, strings.TrimSpace(in.Cwd), in.Refresh)
			if err != nil {
				return agentOperationFailed(err)
			}
			results = append(results, caps)
		}
		return agentOperationCompleted(map[string]any{"ok": true, "capabilities": results})
	case "agent.abort":
		var in agentAbortPayload
		if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.SessionID) == "" {
			return agentOperationFailed(fmt.Errorf("session_id is required"))
		}
		id := strings.TrimSpace(in.SessionID)
		if a.agentMgr != nil {
			if _, found := a.ownSession(id); found {
				if err := a.agentMgr.Abort(ctx, id); err != nil {
					return agentOperationFailed(err)
				}
				return agentOperationCompleted(map[string]any{"ok": true, "aborted": id})
			}
		}
		view, err := a.agent.resolveSession(ctx, policy, id)
		if err != nil {
			return agentOperationFailed(err)
		}
		if view.TmuxPane != "" {
			_ = a.agent.sendKeys(ctx, policy, view, []string{"C-c"})
		}
		return agentOperationCompleted(map[string]any{"ok": true, "aborted": view.ID})
	default:
		return agentOperationFailed(fmt.Errorf("unsupported operation kind %q", op.Kind))
	}
}

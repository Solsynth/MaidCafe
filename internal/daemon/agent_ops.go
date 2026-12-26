package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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

	// Paseo subagent operations (bridged to local Paseo daemon via PaseoMaid plugin).
	if strings.HasPrefix(kind, "paseo.") {
		return a.executePaseoOperation(ctx, kind, op, raw)
	}

	switch kind {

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

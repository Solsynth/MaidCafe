package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const acpStartTimeout = 25 * time.Second

type acpError struct {
	Code    int
	Message string
}

type acpResponse struct {
	result map[string]any
	err    *acpError
}

// acpDriver speaks the Agent Client Protocol (JSON-RPC 2.0 over stdio) with
// agents that expose an ACP server (agy acp, opencode acp). One long-lived
// process owns one session; updates are normalized into the same event model
// as the other drivers.
type acpDriver struct {
	session *Session
	mgr     *Manager
	spec    AgentSpec

	mu      sync.Mutex
	startMu sync.Mutex
	writeMu sync.Mutex

	cmd         *exec.Cmd
	stdin       io.WriteCloser
	closed      bool
	ready       bool
	active      bool
	interrupted bool
	loading     bool
	lastStderr  string

	nextID        int
	pending       map[int]chan acpResponse
	sessionID     string
	options       map[string]any
	turnSeq       int
	assistantID   string
	assistantText string
	thinkingID    string
	thinkingText  string
	tools         map[string]Event
	queue         []InputRequest
}

func newACPDriver(session *Session, mgr *Manager, spec AgentSpec) *acpDriver {
	return &acpDriver{
		session: session, mgr: mgr, spec: spec,
		pending: map[int]chan acpResponse{},
		tools:   map[string]Event{},
	}
}

func (d *acpDriver) Start(ctx context.Context) error { return nil }

func (d *acpDriver) Busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

func (d *acpDriver) Send(ctx context.Context, req InputRequest) error {
	mode := normalizeInputMode(req.Mode)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return NewError(409, "session is closed")
	}
	if d.active {
		if mode == InputFollowUp || mode == InputSteer {
			d.queue = append(d.queue, req)
			queued := queuedTexts(d.queue)
			d.mu.Unlock()
			d.session.setQueuedPrompts(queued)
			return nil
		}
		d.mu.Unlock()
		return NewError(409, "a turn is already running in this session")
	}
	d.active = true
	d.interrupted = false
	d.resetTurnLocked()
	d.mu.Unlock()
	go d.deliverPrompt(req)
	return nil
}

func (d *acpDriver) ClearQueue() {
	d.mu.Lock()
	d.queue = nil
	d.mu.Unlock()
}

func queuedTexts(items []InputRequest) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Text
	}
	return out
}

func (d *acpDriver) resetTurnLocked() {
	d.assistantID = ""
	d.assistantText = ""
	d.thinkingID = ""
	d.thinkingText = ""
	d.tools = map[string]Event{}
}

func (d *acpDriver) deliverPrompt(input InputRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), acpStartTimeout+10*time.Second)
	defer cancel()
	if err := d.ensureStarted(ctx); err != nil {
		d.mu.Lock()
		stillActive := d.active && !d.closed
		d.mu.Unlock()
		if stillActive {
			d.failTurn("Failed to start ACP agent: " + err.Error())
		}
		return
	}
	d.mu.Lock()
	sessionID := d.sessionID
	closed := d.closed
	active := d.active
	d.mu.Unlock()
	if closed || !active || sessionID == "" {
		return
	}
	blocks := make([]map[string]any, 0, 1+len(input.Images))
	blocks = append(blocks, map[string]any{"type": "text", "text": input.Text})
	for _, img := range input.Images {
		if img.DataBase64 == "" {
			continue
		}
		mime := firstNonEmpty(img.MimeType, "image/png")
		blocks = append(blocks, map[string]any{
			"type":     "image",
			"data":     img.DataBase64,
			"mimeType": mime,
		})
	}
	req := map[string]any{
		"sessionId": sessionID,
		"prompt":    blocks,
	}
	id, ch, err := d.sendRequest("session/prompt", req)
	if err != nil {
		d.failTurn("Failed to send prompt: " + err.Error())
		return
	}
	response := <-ch
	_ = id
	d.finalizeStreams()
	if response.err != nil {
		message := response.err.Message
		if strings.Contains(strings.ToLower(message), "authentication required") ||
			response.err.Code == -32000 {
			message += " — sign in with the agent CLI first (for Antigravity run `agy acp --login` or sign in interactively)."
		}
		d.failTurn(message)
		return
	}
	if stop, ok := response.result["stopReason"].(string); ok && stop == "refusal" {
		d.session.emit(Event{Kind: EventError, Text: "Agent refused the prompt."})
	}
	d.finishTurn()
}

func (d *acpDriver) ensureStarted(ctx context.Context) error {
	d.startMu.Lock()
	defer d.startMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("session is closed")
	}
	if d.ready && d.cmd != nil {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	binary, err := d.mgr.resolveBinary(d.spec)
	if err != nil {
		return err
	}
	cwd := d.session.Cwd()
	cmd := d.mgr.command(binary, []string{"acp"}, cwd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s acp: %w", d.spec.ID, err)
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = cmd.Process.Kill()
		return errors.New("session is closed")
	}
	d.cmd = cmd
	d.stdin = stdin
	d.ready = false
	d.pending = map[int]chan acpResponse{}
	d.tools = map[string]Event{}
	d.mu.Unlock()
	d.session.setPID(cmd.Process.Pid, d.spec.ID+" acp")
	go d.readStderr(stderr)
	go d.readStdout(stdout)
	go func() {
		waitErr := cmd.Wait()
		d.handleExit(cmd, exitCodeOf(waitErr))
	}()

	initResult, err := d.requestSync(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "MaidCafe", "version": "1"},
	})
	if err != nil {
		d.abortStart(cmd, err)
		return err
	}
	_ = initResult

	cfg := d.session.configSnapshot()
	sessionID := ""
	var sessionResult map[string]any
	if cfg.ProviderSessionID != "" {
		d.mu.Lock()
		d.loading = true
		d.mu.Unlock()
		loaded, loadErr := d.requestSync(ctx, "session/load", map[string]any{
			"sessionId": cfg.ProviderSessionID, "cwd": cwd, "mcpServers": []any{},
		})
		d.mu.Lock()
		d.loading = false
		d.mu.Unlock()
		if loadErr == nil {
			sessionID = cfg.ProviderSessionID
			sessionResult = loaded
		}
	}
	if sessionID == "" {
		created, createErr := d.requestSync(ctx, "session/new", map[string]any{
			"cwd": cwd, "mcpServers": []any{},
		})
		if createErr != nil {
			d.abortStart(cmd, createErr)
			return createErr
		}
		sessionID = strVal(created["sessionId"])
		sessionResult = created
		if sessionID == "" {
			err := errors.New("ACP agent did not return a session id")
			d.abortStart(cmd, err)
			return err
		}
	}
	d.mu.Lock()
	d.sessionID = sessionID
	d.options = sessionResult
	d.ready = true
	d.mu.Unlock()
	d.session.setProviderSessionID(sessionID)
	if models, ok := sessionResult["models"].(map[string]any); ok {
		if modelID := strVal(models["currentModelId"]); modelID != "" {
			if d.session.configSnapshot().Model == "" {
				d.session.setModel(modelID)
			}
		}
	}
	go d.applyConfig(cfg)
	return nil
}

func (d *acpDriver) abortStart(cmd *exec.Cmd, err error) {
	d.mu.Lock()
	if d.cmd == cmd {
		d.cmd = nil
		d.stdin = nil
		d.ready = false
	}
	for id, ch := range d.pending {
		delete(d.pending, id)
		select {
		case ch <- acpResponse{err: &acpError{Code: -1, Message: err.Error()}}:
		default:
		}
	}
	d.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (d *acpDriver) requestSync(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	id, ch, err := d.sendRequest(method, params)
	if err != nil {
		return nil, err
	}
	_ = id
	select {
	case response := <-ch:
		if response.err != nil {
			return nil, errors.New(response.err.Message)
		}
		return response.result, nil
	case <-time.After(acpStartTimeout):
		d.removePending(id)
		return nil, fmt.Errorf("ACP %s timed out", method)
	case <-ctx.Done():
		d.removePending(id)
		return nil, ctx.Err()
	}
}

func (d *acpDriver) sendRequest(method string, params map[string]any) (int, chan acpResponse, error) {
	d.mu.Lock()
	if d.closed || d.stdin == nil {
		d.mu.Unlock()
		return 0, nil, errors.New("ACP agent is not running")
	}
	d.nextID++
	id := d.nextID
	ch := make(chan acpResponse, 1)
	d.pending[id] = ch
	d.mu.Unlock()
	payload := map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	}
	if err := d.writeJSON(payload); err != nil {
		d.removePending(id)
		return 0, nil, err
	}
	return id, ch, nil
}

func (d *acpDriver) sendNotification(method string, params map[string]any) error {
	return d.writeJSON(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (d *acpDriver) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.Lock()
	stdin := d.stdin
	closed := d.closed
	d.mu.Unlock()
	if closed || stdin == nil {
		return errors.New("ACP agent is not running")
	}
	_, err = stdin.Write(append(data, '\n'))
	return err
}

func (d *acpDriver) removePending(id int) {
	d.mu.Lock()
	if ch, ok := d.pending[id]; ok {
		delete(d.pending, id)
		close(ch)
	}
	d.mu.Unlock()
}

func (d *acpDriver) readStderr(reader io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			d.mu.Lock()
			d.lastStderr += string(buf[:n])
			if len(d.lastStderr) > 8192 {
				d.lastStderr = d.lastStderr[len(d.lastStderr)-8192:]
			}
			d.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (d *acpDriver) readStdout(reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		method := strVal(m["method"])
		if method != "" {
			params, _ := m["params"].(map[string]any)
			if idValue, hasID := m["id"]; hasID && idValue != nil {
				d.handleAgentRequest(idValue, method, params)
			} else {
				d.handleNotification(method, params)
			}
			continue
		}
		if rawID, hasID := m["id"]; hasID {
			id := intFromAny(rawID)
			if id == nil {
				continue
			}
			var response acpResponse
			if errMap, ok := m["error"].(map[string]any); ok {
				response.err = &acpError{Code: intPtrValue(errMap["code"]), Message: firstNonEmpty(strVal(errMap["message"]), "ACP request failed")}
			} else if result, ok := m["result"].(map[string]any); ok {
				response.result = result
			} else {
				response.result = map[string]any{}
			}
			d.mu.Lock()
			ch := d.pending[*id]
			delete(d.pending, *id)
			d.mu.Unlock()
			if ch != nil {
				ch <- response
			}
		}
	}
}

func intPtrValue(value any) int {
	if p := intPtr(value); p != nil {
		return *p
	}
	return 0
}

func (d *acpDriver) handleNotification(method string, params map[string]any) {
	if method != "session/update" || params == nil {
		return
	}
	d.mu.Lock()
	loading := d.loading
	d.mu.Unlock()
	if loading {
		return
	}
	update, _ := params["update"].(map[string]any)
	if update == nil {
		return
	}
	d.handleUpdate(update)
}

func (d *acpDriver) handleAgentRequest(rawID any, method string, params map[string]any) {
	respond := func(result any) {
		_ = d.writeJSON(map[string]any{"jsonrpc": "2.0", "id": rawID, "result": result})
	}
	fail := func(code int, message string) {
		_ = d.writeJSON(map[string]any{
			"jsonrpc": "2.0", "id": rawID,
			"error": map[string]any{"code": code, "message": message},
		})
	}
	switch method {
	case "session/request_permission":
		rawOptions, _ := params["options"].([]any)
		permOptions := make([]PermissionOption, 0, len(rawOptions))
		var allowOptionID, rejectOptionID string
		for _, raw := range rawOptions {
			option, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id := strVal(option["optionId"])
			if id == "" {
				continue
			}
			kind := strings.ToLower(strVal(option["kind"]))
			label := firstNonEmpty(strVal(option["name"]), strVal(option["label"]), id)
			behavior := "allow"
			if strings.Contains(kind, "reject") || strings.Contains(strings.ToLower(label), "reject") || strings.Contains(strings.ToLower(label), "deny") {
				behavior = "deny"
				if rejectOptionID == "" {
					rejectOptionID = id
				}
			} else if strings.Contains(kind, "allow_once") || kind == "allow" {
				allowOptionID = id
			} else if allowOptionID == "" && (strings.Contains(kind, "allow") || strings.Contains(strings.ToLower(label), "allow") || strings.Contains(strings.ToLower(label), "approve")) {
				allowOptionID = id
			}
			permOptions = append(permOptions, PermissionOption{
				ID: id, Label: label, Behavior: behavior, Kind: kind,
			})
		}

		mode := d.session.configSnapshot().PermissionMode
		// In fullAccess mode, auto-approve immediately like Paseo's unattended mode.
		if mode == "fullAccess" {
			if allowOptionID != "" {
				respond(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allowOptionID}})
			} else {
				respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			}
			return
		}

		// Surface interactive permission request to clients in a goroutine so
		// stdout reading is never blocked while waiting for user approval.
		toolCall, _ := params["toolCall"].(map[string]any)
		toolName := firstNonEmpty(strVal(toolCall["kind"]), strVal(toolCall["toolName"]), strVal(params["toolName"]), "tool")
		title := firstNonEmpty(strVal(toolCall["title"]), strVal(params["title"]), summarizeToolCall(toolName, toolCall["rawInput"]))
		desc := firstNonEmpty(strVal(params["description"]), strVal(toolCall["description"]))
		rawInput := toolCall["rawInput"]
		var inputStr string
		if rawInput != nil {
			inputStr = prettyJSON(rawInput)
		}
		var detail *ToolCallDetail
		if toolName != "" {
			detail = BuildToolCallDetail(toolName, rawInput, "")
		}
		permReq := PermissionRequest{
			Kind:        PermissionKindTool,
			Name:        toolName,
			Title:       title,
			Description: desc,
			Input:       inputStr,
			Detail:      detail,
			Options:     permOptions,
		}
		go func() {
			d.finalizeStreams()
			resp, err := d.session.requestPermission(context.Background(), permReq)
			if err != nil {
				respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
				return
			}
			chosen := trimSpace(resp.OptionID)
			if chosen == "" {
				if resp.Behavior == "allow" {
					chosen = allowOptionID
				} else {
					chosen = rejectOptionID
				}
			}
			if chosen != "" {
				respond(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": chosen}})
			} else {
				respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			}
		}()
	default:
		fail(-32601, "method not supported by MaidCafe ACP client: "+method)
	}
}

func (d *acpDriver) emitChunk(kind, text string) {
	if text == "" {
		return
	}
	d.mu.Lock()
	var event Event
	if kind == EventThinking {
		if d.thinkingID == "" {
			d.thinkingID = fmt.Sprintf("acp-think-%d-%d", d.turnSeq, d.nextID+1)
			d.nextID++
		}
		d.thinkingText += text
		event = Event{
			ID: d.thinkingID, Kind: EventThinking, Role: "assistant",
			Text: d.thinkingText, Streaming: true,
		}
	} else {
		if d.assistantID == "" {
			d.assistantID = fmt.Sprintf("acp-msg-%d-%d", d.turnSeq, d.nextID+1)
			d.nextID++
		}
		d.assistantText += text
		event = Event{
			ID: d.assistantID, Kind: EventMessage, Role: "assistant",
			Text: d.assistantText, Streaming: true,
		}
	}
	d.mu.Unlock()
	d.session.emitCoalesced(event)
}

func (d *acpDriver) finalizeStreams() {
	d.session.flushCoalescer()
	d.mu.Lock()
	var events []Event
	if d.assistantID != "" {
		events = append(events, Event{
			ID: d.assistantID, Kind: EventMessage, Role: "assistant",
			Text: d.assistantText, Streaming: false,
		})
		d.assistantID = ""
		d.assistantText = ""
	}
	if d.thinkingID != "" {
		events = append(events, Event{
			ID: d.thinkingID, Kind: EventThinking, Role: "assistant",
			Text: d.thinkingText, Streaming: false,
		})
		d.thinkingID = ""
		d.thinkingText = ""
	}
	d.mu.Unlock()
	for _, event := range events {
		d.session.emit(event)
	}
}

func (d *acpDriver) handleUpdate(update map[string]any) {
	switch strVal(update["sessionUpdate"]) {
	case "agent_message_chunk":
		if content, ok := update["content"].(map[string]any); ok {
			if strVal(content["type"]) == "text" {
				d.emitChunk(EventMessage, rawString(content["text"]))
			}
		}
	case "agent_thought_chunk":
		if content, ok := update["content"].(map[string]any); ok {
			if strVal(content["type"]) == "text" {
				d.emitChunk(EventThinking, rawString(content["text"]))
			}
		}
	case "tool_call", "tool_call_update":
		d.finalizeStreams()
		d.handleToolUpdate(update)
	case "plan":
		entries, _ := update["entries"].([]any)
		items := make([]TodoItem, 0, len(entries))
		for _, raw := range entries {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			content := firstNonEmpty(strVal(entry["content"]), strVal(entry["text"]))
			if content == "" {
				continue
			}
			items = append(items, TodoItem{
				Content: content, Status: normalizeTodoStatus(strVal(entry["status"])),
				Phase: strVal(entry["phase"]),
			})
		}
		d.session.updateHUD(&hudUpdate{TodosSet: true, Todos: items})
	case "usage_update":
		updateHUD := &hudUpdate{}
		if used := intPtr(update["used"]); used != nil {
			updateHUD.ContextUsed = used
		} else if tokens, ok := update["tokens"].(map[string]any); ok {
			if used := contextUsedFromTokenMap(tokens); used != nil {
				updateHUD.ContextUsed = used
			}
		}
		if window := firstIntPtr(intPtr(update["size"]), intPtr(update["contextWindow"])); window != nil {
			updateHUD.ContextWindow = window
		}
		if cost, ok := update["cost"].(map[string]any); ok {
			if amount := floatFromAny(cost["amount"]); amount != nil && *amount > 0 {
				d.session.emit(Event{
					Kind: EventMetrics, CostUSD: amount, Model: d.session.configSnapshot().Model,
				})
			}
		}
		d.session.updateHUD(updateHUD)
	case "available_commands_update":
		d.session.setCommands(parseSlashCommands(update["availableCommands"]))
	case "session_info_update":
		d.session.setTitle(firstNonEmpty(strVal(update["title"]), strVal(update["name"])))
	case "config_option_update":
		d.updateConfigFromOptions(update["configOptions"])
	}
}

func (d *acpDriver) updateConfigFromOptions(raw any) {
	options, ok := raw.([]any)
	if !ok {
		return
	}
	for _, item := range options {
		opt, ok := item.(map[string]any)
		if !ok {
			continue
		}
		value := strVal(opt["currentValue"])
		if value == "" {
			continue
		}
		switch strVal(opt["category"]) {
		case "model":
			d.session.setModel(value)
		case "thought_level":
			d.session.setReasoningEffort(value)
		}
	}
}

func (d *acpDriver) handleToolUpdate(update map[string]any) {
	callID := firstNonEmpty(strVal(update["toolCallId"]), strVal(update["tool_call_id"]))
	if callID == "" {
		callID = fmt.Sprintf("acp-tool-%d", d.nextID+1)
		d.mu.Lock()
		d.nextID++
		d.mu.Unlock()
	}
	title := strVal(update["title"])
	name := firstNonEmpty(strVal(update["kind"]), strVal(update["toolName"]))
	status := ToolRunning
	switch strings.ToLower(strVal(update["status"])) {
	case "completed":
		status = ToolCompleted
	case "failed", "error", "cancelled", "canceled":
		status = ToolFailed
	case "pending", "in_progress", "running", "":
		status = ToolRunning
	}
	rawInput := update["rawInput"]
	rawOutput := strVal(update["rawOutput"])
	if content := acpToolContent(update["content"]); content != "" {
		rawOutput = content
	}
	d.mu.Lock()
	existing, existed := d.tools[callID]
	d.mu.Unlock()
	event := existing
	if !existed {
		event = Event{
			ID: "tool:" + callID, Kind: EventTool, Role: "assistant",
			ToolCallID: callID, ToolName: name,
			Title:     firstNonEmpty(title, summarizeToolCall(name, rawInput)),
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		}
	}
	if title != "" {
		event.Title = title
	}
	if name != "" {
		event.ToolName = name
	}
	if rawInput != nil {
		event.ToolInput = prettyJSON(rawInput)
	}
	if rawOutput != "" {
		event.ToolOutput = rawOutput
	}
	event.ToolStatus = status
	event.ToolDetail = BuildToolCallDetail(event.ToolName, rawInput, event.ToolOutput)
	d.mu.Lock()
	d.tools[callID] = event
	d.mu.Unlock()
	d.session.emitCoalesced(event)
}

func rawString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return strVal(value)
}

func acpToolContent(raw any) string {
	list, ok := raw.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strVal(entry["type"]) {
		case "content":
			if content, ok := entry["content"].(map[string]any); ok {
				text := firstNonEmpty(strVal(content["text"]), strVal(content["content"]))
				if text != "" {
					parts = append(parts, text)
				}
			} else if text := strVal(entry["content"]); text != "" {
				parts = append(parts, text)
			}
		case "diff":
			path := strVal(entry["path"])
			newText := strVal(entry["newText"])
			if path != "" {
				parts = append(parts, fmt.Sprintf("diff %s\n%s", path, newText))
			} else if newText != "" {
				parts = append(parts, newText)
			}
		case "terminal":
			if text := strVal(entry["terminalId"]); text != "" {
				parts = append(parts, "terminal "+text)
			}
		default:
			if text := firstNonEmpty(strVal(entry["text"]), strVal(entry["content"])); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func (d *acpDriver) applyConfig(cfg DriverConfig) {
	d.mu.Lock()
	ready := d.ready && !d.closed
	sessionID := d.sessionID
	options := d.options
	d.mu.Unlock()
	if !ready || sessionID == "" {
		return
	}
	// opencode-style selectable config options.
	if rawOptions, ok := options["configOptions"].([]any); ok {
		for _, raw := range rawOptions {
			opt, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id := strVal(opt["id"])
			category := strVal(opt["category"])
			if id == "" {
				continue
			}
			value := acpConfigChoice(opt, category, cfg)
			if value != "" && value != strVal(opt["currentValue"]) {
				d.sendConfigOption(sessionID, id, value)
			}
		}
	}
	// Antigravity-style models + modes object.
	if models, ok := options["models"].(map[string]any); ok && cfg.Model != "" {
		if available, ok := models["availableModels"].([]any); ok {
			for _, raw := range available {
				model, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if strings.EqualFold(strVal(model["modelId"]), cfg.Model) ||
					strings.EqualFold(strVal(model["name"]), cfg.Model) {
					go d.sendACPRequest("session/set_model", map[string]any{
						"sessionId": sessionID, "modelId": strVal(model["modelId"]),
					})
					break
				}
			}
		}
	}
	if modes, ok := options["modes"].(map[string]any); ok {
		modeID := mapPermissionToACPMode(cfg.PermissionMode)
		if modeID != "" {
			if available, ok := modes["availableModes"].([]any); ok {
				for _, raw := range available {
					mode, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					id := strVal(mode["id"])
					if id == "" {
						continue
					}
					if id == modeID || strings.EqualFold(id, modeID) {
						go d.sendACPRequest("session/set_mode", map[string]any{
							"sessionId": sessionID, "modeId": id,
						})
						break
					}
				}
			}
		}
	}
}

func acpConfigChoice(opt map[string]any, category string, cfg DriverConfig) string {
	wanted := map[string]string{
		"model": cfg.Model, "thought_level": cfg.ReasoningEffort,
		"thought": cfg.ReasoningEffort, "effort": cfg.ReasoningEffort,
		"mode": mapPermissionToACPMode(cfg.PermissionMode),
	}[category]
	if wanted == "" {
		return ""
	}
	if available, ok := opt["options"].([]any); ok {
		for _, raw := range available {
			choice, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			value := strVal(choice["value"])
			name := strVal(choice["name"])
			if strings.EqualFold(value, wanted) || strings.EqualFold(name, wanted) {
				return value
			}
			if category == "model" && strings.HasSuffix(strings.ToLower(value), "/"+strings.ToLower(wanted)) {
				return value
			}
			if category == "mode" && strings.EqualFold(name, wanted) {
				return value
			}
		}
	}
	return ""
}

func mapPermissionToACPMode(mode string) string {
	switch mode {
	case "acceptEdits":
		return "accept-edits"
	case "plan":
		return "plan"
	case "fullAccess":
		return "auto"
	default:
		return ""
	}
}

func (d *acpDriver) sendConfigOption(sessionID, configID, value string) {
	go d.sendACPRequest("session/set_config_option", map[string]any{
		"sessionId": sessionID, "configId": configID, "value": value,
	})
}

func (d *acpDriver) sendACPRequest(method string, params map[string]any) {
	_, ch, err := d.sendRequest(method, params)
	if err != nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
	}
}

func (d *acpDriver) failTurn(message string) {
	d.session.setError(message)
	d.session.emit(Event{Kind: EventError, Text: message})
	d.finishTurn()
}

func (d *acpDriver) finishTurn() {
	d.mu.Lock()
	if d.closed {
		d.active = false
		d.mu.Unlock()
		return
	}
	if len(d.queue) > 0 {
		next := d.queue[0]
		d.queue = d.queue[1:]
		queued := queuedTexts(d.queue)
		d.active = true
		d.interrupted = false
		d.turnSeq++
		d.resetTurnLocked()
		d.mu.Unlock()
		d.session.setQueuedPrompts(queued)
		d.session.setStatus(StatusRunning)
		go d.deliverPrompt(next)
		return
	}
	d.active = false
	d.interrupted = false
	d.mu.Unlock()
	d.session.setQueuedPrompts(nil)
	d.session.setStatus(StatusIdle)
}

func (d *acpDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	active := d.active
	ready := d.ready && d.sessionID != ""
	d.mu.Unlock()
	if !active {
		return nil
	}
	d.session.emit(Event{Kind: EventStatus, Text: "Interrupted by user."})
	d.mu.Lock()
	d.interrupted = true
	if !ready {
		d.active = false
	}
	sessionID := d.sessionID
	d.mu.Unlock()
	if !ready {
		d.session.setStatus(StatusIdle)
		return nil
	}
	_ = d.sendNotification("session/cancel", map[string]any{"sessionId": sessionID})
	go func() {
		time.Sleep(5 * time.Second)
		d.mu.Lock()
		stillActive := d.active && d.interrupted
		d.mu.Unlock()
		if stillActive {
			d.finalizeStreams()
			d.finishTurn()
		}
	}()
	return nil
}

func (d *acpDriver) Configure(cfg DriverConfig) error {
	if d.Busy() {
		return nil
	}
	d.mu.Lock()
	ready := d.ready && !d.closed
	d.mu.Unlock()
	if ready {
		go d.applyConfig(cfg)
	}
	return nil
}

func (d *acpDriver) handleExit(cmd *exec.Cmd, code int) {
	d.mu.Lock()
	if d.cmd != cmd {
		d.mu.Unlock()
		return
	}
	wasClosed := d.closed
	wasActive := d.active
	interrupted := d.interrupted
	stderr := trimSpace(d.lastStderr)
	for id, ch := range d.pending {
		delete(d.pending, id)
		select {
		case ch <- acpResponse{err: &acpError{Code: -1, Message: fmt.Sprintf("ACP process exited (code %d)", code)}}:
		default:
		}
	}
	d.cmd = nil
	d.stdin = nil
	d.ready = false
	d.active = false
	d.interrupted = false
	d.mu.Unlock()
	d.session.setPID(0, "")
	if wasClosed {
		return
	}
	if wasActive {
		if !interrupted {
			message := fmt.Sprintf("Agent process exited (code %d)", code)
			if stderr != "" {
				message += ": " + stderr
			}
			d.session.setError(message)
			d.session.emit(Event{Kind: EventError, Text: message})
		}
		d.session.setStatus(StatusIdle)
	}
}

func (d *acpDriver) Close(kill bool) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.ready = false
	d.active = false
	for id, ch := range d.pending {
		delete(d.pending, id)
		select {
		case ch <- acpResponse{err: &acpError{Code: -1, Message: "session closed"}}:
		default:
		}
	}
	stdin := d.stdin
	cmd := d.cmd
	d.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
		time.Sleep(150 * time.Millisecond)
		_ = cmd.Process.Kill()
	}
}

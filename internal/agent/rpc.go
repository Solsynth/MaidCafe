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

const rpcStartTimeout = 20 * time.Second

// rpcDriver keeps one long-lived `--mode rpc` process per session. It works
// for every agent exposing the omp/pi JSON-RPC protocol (currently omp and pi)
// and maps the catalog, state, steering, abort and live config commands onto
// the normalized session model.
type rpcDriver struct {
	session *Session
	mgr     *Manager
	spec    AgentSpec

	mu            sync.Mutex
	startMu       sync.Mutex
	writeMu       sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	readyCh       chan struct{}
	readyChClosed bool
	ready         bool
	startErr      error
	exited        bool
	closed        bool
	active        bool
	interrupted   bool
	seq           int
	lastStderr    string
	decoder       *Decoder
	lastModel     string
	lastEffort    string
}

func newRPCDriver(session *Session, mgr *Manager, spec AgentSpec) *rpcDriver {
	return &rpcDriver{
		session: session, mgr: mgr, spec: spec,
		decoder: NewDecoder(spec.ID),
	}
}

func (d *rpcDriver) Start(ctx context.Context) error {
	// RPC processes start lazily on the first turn so creating a session is
	// fast and a saved provider session id can be resumed when it does start.
	return nil
}

func (d *rpcDriver) Busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

func (d *rpcDriver) send(ctx context.Context, req InputRequest) error {
	mode := normalizeInputMode(req.Mode)
	if mode == "" {
		return NewError(400, "invalid input mode")
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return NewError(409, "session is closed")
	}
	active := d.active
	if mode == InputPrompt && active {
		d.mu.Unlock()
		return NewError(409, "a turn is already running in this session")
	}
	if mode != InputPrompt && !active {
		mode = InputPrompt
	}
	if mode == InputPrompt {
		d.seq++
		promptID := fmt.Sprintf("prompt-%d", d.seq)
		d.active = true
		d.interrupted = false
		d.mu.Unlock()
		go d.deliverPrompt(promptID, req.Text, req.Images)
		return nil
	}
	var commandType string
	switch mode {
	case InputSteer:
		commandType = "steer"
	case InputFollowUp:
		commandType = "follow_up"
	default:
		commandType = "prompt"
	}
	d.mu.Unlock()
	go d.deliverFollowUp(commandType, req.Text)
	return nil
}

// Send implements Driver.
func (d *rpcDriver) Send(ctx context.Context, req InputRequest) error {
	return d.send(ctx, req)
}

func (d *rpcDriver) deliverPrompt(promptID, text string, images []Image) {
	ctx, cancel := context.WithTimeout(context.Background(), rpcStartTimeout+10*time.Second)
	defer cancel()
	if err := d.ensureStarted(ctx); err != nil {
		d.mu.Lock()
		stillActive := d.active && !d.closed
		d.mu.Unlock()
		if stillActive {
			d.failTurn("Failed to start agent RPC: " + err.Error())
		}
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	if !d.active {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	payload := map[string]any{
		"type": "prompt", "message": text, "id": promptID,
	}
	if len(images) > 0 {
		encoded := make([]map[string]any, 0, len(images))
		for _, img := range images {
			if img.DataBase64 == "" {
				continue
			}
			encoded = append(encoded, map[string]any{
				"type":     "image",
				"data":     img.DataBase64,
				"mimeType": firstNonEmpty(img.MimeType, "image/png"),
			})
		}
		if len(encoded) > 0 {
			payload["images"] = encoded
		}
	}
	if err := d.writeMap(payload); err != nil {
		d.failTurn("Failed to send prompt: " + err.Error())
	}
}

func (d *rpcDriver) deliverFollowUp(commandType, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), rpcStartTimeout+10*time.Second)
	defer cancel()
	if err := d.ensureStarted(ctx); err != nil {
		d.session.emit(Event{Kind: EventError, Text: "Failed to send " + commandType + ": " + err.Error()})
		return
	}
	command := map[string]any{"type": commandType, "message": text}
	if commandType == "steer" {
		command["id"] = fmt.Sprintf("steer-%d", d.nextSeq())
	}
	if err := d.writeMap(command); err != nil {
		d.session.emit(Event{Kind: EventError, Text: "Failed to send " + commandType + ": " + err.Error()})
	}
}

func (d *rpcDriver) nextSeq() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seq++
	return d.seq
}

func (d *rpcDriver) ensureStarted(ctx context.Context) error {
	d.startMu.Lock()
	defer d.startMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("session is closed")
	}
	if d.cmd != nil && !d.exited {
		ch := d.readyCh
		d.mu.Unlock()
		return d.waitReady(ctx, ch)
	}
	d.mu.Unlock()

	binary, err := d.mgr.resolveBinary(d.spec)
	if err != nil {
		return err
	}
	cfg := d.session.configSnapshot()
	cwd := d.session.Cwd()
	args := []string{"--mode", "rpc"}
	if cfg.ProviderSessionID != "" {
		args = append(args, "--resume="+cfg.ProviderSessionID)
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.ReasoningEffort != "" {
		args = append(args, "--thinking", cfg.ReasoningEffort)
	}
	cmd := d.mgr.command(binary, args, cwd)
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
		return fmt.Errorf("start %s: %w", d.spec.ID, err)
	}

	ch := make(chan struct{})
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = cmd.Process.Kill()
		return errors.New("session is closed")
	}
	d.cmd = cmd
	d.stdin = stdin
	d.exited = false
	d.ready = false
	d.startErr = nil
	d.readyCh = ch
	d.readyChClosed = false
	d.lastModel = cfg.Model
	d.lastEffort = cfg.ReasoningEffort
	d.decoder = NewDecoder(d.spec.ID)
	d.mu.Unlock()
	d.session.setPID(cmd.Process.Pid, d.spec.ID+" --mode rpc")

	go d.readStderr(stderr)
	go d.readStdout(stdout)
	go func() {
		waitErr := cmd.Wait()
		code := exitCodeOf(waitErr)
		d.handleExit(cmd, code)
	}()

	if err := d.waitReady(ctx, ch); err != nil {
		d.failStart(err)
		return err
	}
	_ = d.writeMap(map[string]any{"type": "get_state", "id": fmt.Sprintf("state-%d", d.nextSeq())})
	_ = d.writeMap(map[string]any{"type": "get_available_commands", "id": fmt.Sprintf("commands-%d", d.nextSeq())})
	// A PATCH received while the process was starting may name a model or
	// thinking level newer than the argv it launched with; replay the latest.
	_ = d.Configure(d.session.configSnapshot())
	return nil
}

func (d *rpcDriver) waitReady(ctx context.Context, ch <-chan struct{}) error {
	timer := time.NewTimer(rpcStartTimeout)
	defer timer.Stop()
	select {
	case <-ch:
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.ready {
			return nil
		}
		if d.startErr != nil {
			return d.startErr
		}
		if d.closed {
			return errors.New("session is closed")
		}
		return errors.New("agent RPC closed before it was ready")
	case <-timer.C:
		return errors.New("timed out waiting for agent RPC readiness")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *rpcDriver) failStart(err error) {
	d.mu.Lock()
	if !d.readyChClosed {
		d.startErr = err
		d.readyChClosed = true
		if d.readyCh != nil {
			close(d.readyCh)
		}
	}
	cmd := d.cmd
	d.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (d *rpcDriver) markReady() {
	d.mu.Lock()
	if !d.readyChClosed {
		d.ready = true
		d.startErr = nil
		d.readyChClosed = true
		if d.readyCh != nil {
			close(d.readyCh)
		}
	}
	d.mu.Unlock()
}

func (d *rpcDriver) readStderr(reader io.Reader) {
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

func (d *rpcDriver) readStdout(reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		d.handleLine(scanner.Text())
	}
}

func (d *rpcDriver) writeMap(value map[string]any) error {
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
		return errors.New("agent RPC is not running")
	}
	_, err = stdin.Write(append(data, '\n'))
	return err
}

func (d *rpcDriver) requestState() {
	d.mu.Lock()
	ready := d.ready && d.cmd != nil && !d.closed
	d.mu.Unlock()
	if !ready {
		return
	}
	go func() {
		_ = d.writeMap(map[string]any{
			"type": "get_state", "id": fmt.Sprintf("state-%d", d.nextSeq()),
		})
	}()
}

func (d *rpcDriver) failTurn(message string) {
	d.session.setError(message)
	d.session.emit(Event{Kind: EventError, Text: message})
	d.finishTurn()
}

func (d *rpcDriver) finishTurn() {
	d.mu.Lock()
	wasActive := d.active
	d.active = false
	d.interrupted = false
	d.mu.Unlock()
	if wasActive {
		d.session.setStatus(StatusIdle)
	}
}

func (d *rpcDriver) handleLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" || !strings.HasPrefix(line, "{") {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return
	}
	switch strVal(m["type"]) {
	case "ready":
		d.markReady()
	case "response":
		d.handleResponse(m)
	case "prompt_result":
		if strVal(m["status"]) == "error" {
			message := "Agent turn failed."
			switch errValue := m["error"].(type) {
			case string:
				if trimSpace(errValue) != "" {
					message = errValue
				}
			case map[string]any:
				message = firstNonEmpty(strVal(errValue["message"]), strVal(errValue["code"]), message)
			}
			if detail := strVal(m["errorMessage"]); detail != "" {
				message = detail
			}
			d.session.setError(message)
			d.session.emit(Event{Kind: EventError, Text: message})
		}
		d.finishTurn()
		d.requestState()
	case "session_settled":
		d.finishTurn()
		d.requestState()
	case "agent_end", "turn_end":
		d.requestState()
	case "available_commands_update":
		d.session.setCommands(parseSlashCommands(m["commands"]))
	case "session_info_update":
		d.session.setTitle(firstNonEmpty(strVal(m["title"]), strVal(m["name"])))
	case "thinking_level_changed":
		if level := firstNonEmpty(strVal(m["level"]), strVal(m["thinkingLevel"])); level != "" {
			d.session.setReasoningEffort(level)
			d.mu.Lock()
			d.lastEffort = level
			d.mu.Unlock()
		}
	case "model_changed":
		if model := rpcModelID(m["model"]); model != "" {
			d.session.setModel(model)
			d.mu.Lock()
			d.lastModel = model
			d.mu.Unlock()
		}
	case "config_update":
		if model := rpcModelID(m["model"]); model != "" {
			d.session.setModel(model)
			d.mu.Lock()
			d.lastModel = model
			d.mu.Unlock()
		}
		if level := firstNonEmpty(strVal(m["thinkingLevel"]), strVal(m["level"])); level != "" {
			d.session.setReasoningEffort(level)
			d.mu.Lock()
			d.lastEffort = level
			d.mu.Unlock()
		}
	case "queue_update":
		queued := 0
		for _, key := range []string{"steering", "followUp"} {
			if list, ok := m[key].([]any); ok {
				queued += len(list)
			}
		}
		d.session.updateHUD(&hudUpdate{QueuedMessages: &queued})
	case "message_end", "tool_execution_start", "tool_execution_update", "tool_execution_end":
		delta := d.decoder.DecodeLine(line)
		if !delta.Empty() {
			d.session.applyDelta(delta, true)
		}
		if strVal(m["type"]) == "tool_execution_end" &&
			strings.Contains(strings.ToLower(strVal(m["toolName"])), "todo") {
			d.requestState()
		}
	}
}

func (d *rpcDriver) handleResponse(m map[string]any) {
	command := strVal(m["command"])
	success := boolVal(m["success"])
	data, _ := m["data"].(map[string]any)
	if !success {
		if command == "prompt" {
			message := firstNonEmpty(strVal(m["error"]), "Prompt rejected by agent.")
			d.session.setError(message)
			d.session.emit(Event{Kind: EventError, Text: message})
			d.finishTurn()
		}
		return
	}
	switch command {
	case "get_state":
		if data == nil {
			return
		}
		if hud := parseHUDState(data); hud != nil {
			d.session.updateHUD(hud)
		}
		if sid := strVal(data["sessionId"]); sid != "" {
			d.session.setProviderSessionID(sid)
		}
		d.mu.Lock()
		lastModel := d.lastModel
		lastEffort := d.lastEffort
		d.mu.Unlock()
		if model := rpcModelID(data["model"]); model != "" && (lastModel == "" || model == lastModel) {
			d.session.setModel(model)
			d.mu.Lock()
			d.lastModel = model
			d.mu.Unlock()
		}
		if effort := firstNonEmpty(strVal(data["configuredThinkingLevel"]), strVal(data["thinkingLevel"])); effort != "" && (lastEffort == "" || effort == lastEffort) {
			d.session.setReasoningEffort(effort)
			d.mu.Lock()
			d.lastEffort = effort
			d.mu.Unlock()
		}
		if name := firstNonEmpty(strVal(data["sessionName"]), strVal(data["title"])); name != "" {
			d.session.setTitle(name)
		}
	case "get_available_commands":
		if data != nil {
			d.session.setCommands(parseSlashCommands(data["commands"]))
		}
	case "prompt":
		if data != nil {
			if invoked, ok := data["agentInvoked"].(bool); ok && !invoked {
				d.finishTurn()
			}
		}
	}
}

func (d *rpcDriver) handleExit(cmd *exec.Cmd, code int) {
	d.mu.Lock()
	if d.cmd != cmd {
		d.mu.Unlock()
		return
	}
	wasClosed := d.closed
	wasReady := d.ready
	wasActive := d.active
	interrupted := d.interrupted
	stderr := trimSpace(d.lastStderr)
	if !d.readyChClosed {
		reason := fmt.Sprintf("agent process exited (code %d)", code)
		if stderr != "" {
			reason += ": " + stderr
		}
		d.startErr = errors.New(reason)
		d.readyChClosed = true
		if d.readyCh != nil {
			close(d.readyCh)
		}
	}
	d.cmd = nil
	d.stdin = nil
	d.exited = true
	d.ready = false
	d.active = false
	d.interrupted = false
	d.mu.Unlock()

	d.session.setPID(0, "")
	if wasClosed {
		return
	}
	if wasActive {
		if wasReady && !interrupted {
			reason := fmt.Sprintf("Agent process exited (code %d)", code)
			if stderr != "" {
				reason += ": " + stderr
			}
			d.session.setError(reason)
			d.session.emit(Event{Kind: EventError, Text: reason})
		}
		d.session.setStatus(StatusIdle)
	}
}

func (d *rpcDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	closed := d.closed
	active := d.active
	ready := d.ready && d.cmd != nil
	if active {
		d.interrupted = true
	}
	if active && !ready {
		// The process is still starting; prevent the queued prompt from being
		// written once readiness arrives.
		d.active = false
		d.interrupted = false
	}
	d.mu.Unlock()
	if closed || !active {
		return nil
	}
	d.session.emit(Event{Kind: EventStatus, Text: "Interrupted by user."})
	if !ready {
		d.session.setStatus(StatusIdle)
		return nil
	}
	go func() {
		_ = d.writeMap(map[string]any{"type": "abort", "id": fmt.Sprintf("abort-%d", d.nextSeq())})
		// Some agent versions settle the turn on prompt_result/session_settled;
		// if neither arrives, release the session so steering/input works again.
		time.Sleep(5 * time.Second)
		d.mu.Lock()
		stillActive := d.active && d.interrupted
		d.mu.Unlock()
		if stillActive {
			d.finishTurn()
		}
	}()
	return nil
}

func (d *rpcDriver) Configure(cfg DriverConfig) error {
	d.mu.Lock()
	ready := d.ready && d.cmd != nil
	closed := d.closed
	lastModel := d.lastModel
	lastEffort := d.lastEffort
	if !ready || closed {
		d.lastModel = cfg.Model
		d.lastEffort = cfg.ReasoningEffort
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	if cfg.Model != lastModel {
		d.mu.Lock()
		d.lastModel = cfg.Model
		d.mu.Unlock()
		if cfg.Model != "" && strings.Contains(cfg.Model, "/") {
			slash := strings.IndexByte(cfg.Model, '/')
			provider := cfg.Model[:slash]
			modelID := cfg.Model[slash+1:]
			if provider != "" && modelID != "" {
				_ = d.writeMap(map[string]any{
					"type": "set_model", "id": fmt.Sprintf("model-%d", d.nextSeq()),
					"provider": provider, "modelId": modelID,
				})
			}
		}
	}
	if cfg.ReasoningEffort != lastEffort {
		d.mu.Lock()
		d.lastEffort = cfg.ReasoningEffort
		d.mu.Unlock()
		level := cfg.ReasoningEffort
		if level == "" {
			level = "auto"
		}
		_ = d.writeMap(map[string]any{
			"type": "set_thinking_level", "id": fmt.Sprintf("thinking-%d", d.nextSeq()),
			"level": level,
		})
	}
	return nil
}

func (d *rpcDriver) Close(kill bool) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.active = false
	if !d.readyChClosed {
		d.startErr = errors.New("session closed")
		d.readyChClosed = true
		if d.readyCh != nil {
			close(d.readyCh)
		}
	}
	session := d.session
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
	_ = session
}

func rpcModelID(value any) string {
	if text, ok := value.(string); ok {
		return trimSpace(text)
	}
	m, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	id := strVal(m["id"])
	if id == "" {
		id = strVal(m["modelId"])
	}
	provider := strVal(m["provider"])
	if id == "" {
		return ""
	}
	if provider != "" && !strings.HasPrefix(id, provider+"/") {
		return provider + "/" + id
	}
	return id
}

func parseSlashCommands(raw any) []SlashCommand {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	commands := make([]SlashCommand, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := strVal(m["name"])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		description := strVal(m["description"])
		if input, ok := m["input"].(map[string]any); ok {
			hint := strVal(input["hint"])
			if hint != "" {
				if description != "" {
					description += " · " + hint
				} else {
					description = hint
				}
			}
		}
		var aliases []string
		if rawAliases, ok := m["aliases"].([]any); ok {
			for _, alias := range rawAliases {
				if value := strVal(alias); value != "" {
					aliases = append(aliases, value)
				}
			}
		}
		commands = append(commands, SlashCommand{
			Name: name, Description: description,
			Aliases: aliases, Source: strVal(m["source"]),
		})
	}
	return commands
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

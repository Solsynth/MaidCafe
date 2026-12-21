package agent

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// structuredDriver runs one streaming JSONL CLI process per turn. It covers
// claude, codex, opencode and the one-shot fallback for pi/omp. The daemon
// keeps the process pipes open for the duration of the turn and streams
// normalized events; a follow-up received mid-turn is queued and starts the
// next turn when this one completes.
type structuredDriver struct {
	session *Session
	mgr     *Manager
	spec    AgentSpec
	decoder *Decoder

	mu          sync.Mutex
	running     bool
	closed      bool
	interrupted bool
	cmd         *exec.Cmd
	queue       []string
}

func newStructuredDriver(session *Session, mgr *Manager, spec AgentSpec) *structuredDriver {
	return &structuredDriver{
		session: session, mgr: mgr, spec: spec,
		decoder: NewDecoder(spec.ID),
	}
}

func (d *structuredDriver) Start(ctx context.Context) error { return nil }

func (d *structuredDriver) Busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running
}

func (d *structuredDriver) Send(ctx context.Context, req InputRequest) error {
	mode := normalizeInputMode(req.Mode)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return NewError(409, "session is closed")
	}
	if d.running {
		if mode == InputFollowUp || mode == InputSteer {
			d.queue = append(d.queue, req.Text)
			queued := append([]string(nil), d.queue...)
			d.mu.Unlock()
			d.session.setQueuedPrompts(queued)
			return nil
		}
		d.mu.Unlock()
		return NewError(409, "a turn is already running in this session")
	}
	d.running = true
	d.interrupted = false
	d.mu.Unlock()
	go d.runTurn(req.Text)
	return nil
}

func (d *structuredDriver) ClearQueue() {
	d.mu.Lock()
	d.queue = nil
	d.mu.Unlock()
}

func (d *structuredDriver) runTurn(prompt string) {
	d.mu.Lock()
	if d.closed {
		d.running = false
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	binary, err := d.mgr.resolveBinary(d.spec)
	if err != nil {
		d.emitError("Failed to start agent: " + err.Error())
		d.finishTurn()
		return
	}
	cfg := d.session.configSnapshot()
	cwd := d.session.Cwd()
	args, err := buildStructuredArgs(d.spec.ID, prompt, cwd, cfg)
	if err != nil {
		d.emitError("Failed to start agent: " + err.Error())
		d.finishTurn()
		return
	}
	cmd := d.mgr.command(binary, args, cwd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		d.emitError("Failed to start agent: " + err.Error())
		d.finishTurn()
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		d.emitError("Failed to start agent: " + err.Error())
		d.finishTurn()
		return
	}
	if err := cmd.Start(); err != nil {
		d.emitError("Failed to start agent: " + err.Error())
		d.finishTurn()
		return
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = cmd.Process.Kill()
		return
	}
	d.cmd = cmd
	interruptedAtStart := d.interrupted
	d.mu.Unlock()
	d.session.setPID(cmd.Process.Pid, structuredCommandLabel(d.spec.ID, cfg))
	if interruptedAtStart && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
	}

	var stderrBuf strings.Builder
	var stderrMu sync.Mutex
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			delta := d.decoder.DecodeLine(line)
			if delta.Empty() {
				continue
			}
			d.session.applyDelta(delta, false)
		}
	}()
	go func() {
		defer readers.Done()
		buf := make([]byte, 4096)
		for {
			n, readErr := stderr.Read(buf)
			if n > 0 {
				stderrMu.Lock()
				if stderrBuf.Len() < 64*1024 {
					remaining := 64*1024 - stderrBuf.Len()
					if n > remaining {
						n = remaining
					}
					stderrBuf.Write(buf[:n])
				}
				stderrMu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}()

	readers.Wait()
	waitErr := cmd.Wait()
	exitCode := exitCodeOf(waitErr)
	stderrText := ""
	stderrMu.Lock()
	stderrText = trimSpace(stderrBuf.String())
	stderrMu.Unlock()

	d.mu.Lock()
	if d.cmd == cmd {
		d.cmd = nil
	}
	interrupted := d.interrupted
	closed := d.closed
	d.interrupted = false
	d.mu.Unlock()
	d.session.setPID(0, "")

	if !closed && !interrupted && exitCode != 0 {
		message := fmt.Sprintf("Agent process exited (code %d)", exitCode)
		if stderrText != "" {
			message += ": " + stderrText
		}
		d.emitError(message)
	}
	d.finishTurn()
}

func (d *structuredDriver) emitError(message string) {
	d.session.setError(message)
	d.session.emit(Event{Kind: EventError, Text: message})
}

func (d *structuredDriver) finishTurn() {
	d.mu.Lock()
	if d.closed {
		d.running = false
		d.mu.Unlock()
		return
	}
	if len(d.queue) > 0 {
		next := d.queue[0]
		d.queue = d.queue[1:]
		queued := append([]string(nil), d.queue...)
		d.running = true
		d.interrupted = false
		d.mu.Unlock()
		d.session.setQueuedPrompts(queued)
		d.session.setStatus(StatusRunning)
		go d.runTurn(next)
		return
	}
	d.running = false
	d.interrupted = false
	d.mu.Unlock()
	d.session.setQueuedPrompts(nil)
	d.session.setStatus(StatusIdle)
}

func (d *structuredDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	active := d.running
	if active {
		d.interrupted = true
		d.queue = nil
	}
	cmd := d.cmd
	d.mu.Unlock()
	if !active {
		return nil
	}
	d.session.setQueuedPrompts(nil)
	d.session.emit(Event{Kind: EventStatus, Text: "Interrupted by user."})
	if cmd != nil && cmd.Process != nil {
		proc := cmd.Process
		_ = proc.Signal(os.Interrupt)
		go func() {
			time.Sleep(2 * time.Second)
			_ = proc.Kill()
		}()
	}
	return nil
}

func (d *structuredDriver) Configure(cfg DriverConfig) error { return nil }

func (d *structuredDriver) Close(kill bool) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.running = false
	d.queue = nil
	cmd := d.cmd
	d.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
		time.Sleep(150 * time.Millisecond)
		_ = cmd.Process.Kill()
	}
}

func buildStructuredArgs(kind, prompt, cwd string, cfg DriverConfig) ([]string, error) {
	cleanSession := trimSpace(cfg.ProviderSessionID)
	cleanModel := trimSpace(cfg.Model)
	cleanEffort := trimSpace(cfg.ReasoningEffort)
	cleanSystem := trimSpace(cfg.SystemPrompt)
	switch kind {
	case "claude":
		args := []string{"-p", prompt, "--output-format", "stream-json", "--verbose"}
		if cleanSession != "" {
			args = append(args, "--resume", cleanSession)
		}
		if cleanModel != "" {
			args = append(args, "--model", cleanModel)
		}
		if cleanEffort != "" {
			args = append(args, "--effort", cleanEffort)
		}
		if cleanSystem != "" {
			args = append(args, "--append-system-prompt", cleanSystem)
		}
		switch cfg.PermissionMode {
		case "acceptEdits":
			args = append(args, "--permission-mode", "acceptEdits")
		case "plan":
			args = append(args, "--permission-mode", "plan")
		case "fullAccess":
			args = append(args, "--permission-mode", "bypassPermissions")
		}
		return args, nil
	case "codex":
		if cleanSession != "" {
			args := []string{"exec", "resume", "--json"}
			if cleanModel != "" {
				args = append(args, "--model", cleanModel)
			}
			if cleanEffort != "" {
				args = append(args, "-c", "model_reasoning_effort="+cleanEffort)
			}
			if cleanSystem != "" {
				args = append(args, "-c", "developer_instructions="+cleanSystem)
			}
			switch cfg.PermissionMode {
			case "acceptEdits":
				args = append(args, "--sandbox", "workspace-write")
			case "plan":
				args = append(args, "--sandbox", "read-only")
			case "fullAccess":
				args = append(args, "--sandbox", "danger-full-access")
			}
			args = append(args, cleanSession, prompt)
			return args, nil
		}
		args := []string{"exec", "--json", "--cd", cwd}
		if cleanModel != "" {
			args = append(args, "--model", cleanModel)
		}
		if cleanEffort != "" {
			args = append(args, "-c", "model_reasoning_effort="+cleanEffort)
		}
		if cleanSystem != "" {
			args = append(args, "-c", "developer_instructions="+cleanSystem)
		}
		switch cfg.PermissionMode {
		case "acceptEdits":
			args = append(args, "--sandbox", "workspace-write")
		case "plan":
			args = append(args, "--sandbox", "read-only")
		case "fullAccess":
			args = append(args, "--sandbox", "danger-full-access")
		}
		args = append(args, prompt)
		return args, nil
	case "opencode":
		args := []string{"run", "--format", "json"}
		if cleanSession != "" {
			args = append(args, "--session", cleanSession)
		}
		if cleanModel != "" {
			model := cleanModel
			if cleanEffort != "" && !strings.Contains(model, "#") {
				model += "#" + cleanEffort
			}
			args = append(args, "--model", model)
		}
		if cfg.PermissionMode == "acceptEdits" || cfg.PermissionMode == "fullAccess" {
			args = append(args, "--auto")
		}
		args = append(args, prompt)
		return args, nil
	case "pi", "omp":
		args := []string{"--mode", "json", "-p", prompt}
		if cleanModel != "" {
			args = append(args, "--model", cleanModel)
		}
		if cleanEffort != "" {
			args = append(args, "--thinking", cleanEffort)
		}
		return args, nil
	default:
		return nil, fmt.Errorf("structured streaming is not supported for %s", kind)
	}
}

func structuredCommandLabel(kind string, cfg DriverConfig) string {
	switch kind {
	case "claude":
		return "claude --output-format stream-json"
	case "codex":
		return "codex exec --json"
	case "opencode":
		return "opencode run --format json"
	case "pi", "omp":
		return kind + " --mode json"
	}
	return kind
}

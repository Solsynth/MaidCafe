package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const tmuxIdleAfter = 10 * time.Second

// tmuxDriver drives an interactive TUI agent inside a detached tmux session
// named maidagent-*. It is the fallback for agents without a structured
// protocol (antigravity) and for any session explicitly started with
// backend=tmux. Output is polled at daemon.agent.captureInterval and emitted
// as terminal snapshots; status is inferred from pane activity.
type tmuxDriver struct {
	session *Session
	mgr     *Manager
	spec    AgentSpec

	startNew  bool
	mu        sync.Mutex
	started   bool
	closed    bool
	stopCh    chan struct{}
	pane      string
	lastSnap  string
	seq       int
	lastTouch time.Time
}

func newTmuxDriver(session *Session, mgr *Manager, spec AgentSpec, startNew bool) *tmuxDriver {
	return &tmuxDriver{
		session: session, mgr: mgr, spec: spec, startNew: startNew,
		stopCh: make(chan struct{}),
	}
}

func (d *tmuxDriver) Start(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("session is closed")
	}
	if d.started {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	if !d.mgr.tmuxInstalled() {
		return NewError(501, "tmux is not installed on this host")
	}
	tmuxSession, _ := d.session.snapshotTmux()
	if tmuxSession == "" {
		return NewError(400, "session has no tmux name")
	}
	if d.startNew {
		binary, err := d.mgr.resolveBinary(d.spec)
		if err != nil {
			return NewError(400, "%s", err.Error())
		}
		cwd := d.session.Cwd()
		_, stderr, code := d.mgr.runTmux(ctx, "new-session", "-d", "-s", tmuxSession, "-c", cwd, "-e", "MAIDAGENT=1", binary)
		if code != 0 {
			message := trimSpace(stderr)
			if message == "" {
				message = "could not start " + d.spec.Name
			}
			return NewError(500, "%s", message)
		}
	} else {
		if !d.tmuxSessionExists(ctx, tmuxSession) {
			return NewError(404, "tmux session %q no longer exists", tmuxSession)
		}
	}
	paneOut, stderr, code := d.mgr.runTmux(ctx, "list-panes", "-t", "="+tmuxSession, "-F", "#{pane_id}")
	pane := firstLine(paneOut)
	if code != 0 || pane == "" {
		message := trimSpace(stderr)
		if message == "" {
			message = "could not resolve the tmux pane"
		}
		return NewError(500, "%s", message)
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("session is closed")
	}
	d.started = true
	d.pane = pane
	d.lastTouch = time.Now()
	d.mu.Unlock()
	d.session.setTmux(tmuxSession, pane)
	d.session.setStatus(StatusRunning)
	d.session.setPID(0, d.spec.ID)
	go d.captureLoop()
	return nil
}

func (s *Session) snapshotTmux() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tmuxSession, s.tmuxPane
}

func (d *tmuxDriver) tmuxSessionExists(ctx context.Context, name string) bool {
	_, _, code := d.mgr.runTmux(ctx, "has-session", "-t", "="+name)
	return code == 0
}

func (d *tmuxDriver) target() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pane != "" {
		return d.pane
	}
	session, pane := d.session.snapshotTmux()
	if pane != "" {
		return pane
	}
	if session != "" {
		return "=" + session
	}
	return ""
}

func (d *tmuxDriver) Busy() bool { return false }

func (d *tmuxDriver) touch() {
	d.mu.Lock()
	d.lastTouch = time.Now()
	d.mu.Unlock()
}

func (d *tmuxDriver) Send(ctx context.Context, req InputRequest) error {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return NewError(409, "session is closed")
	}
	submit := true
	if req.Submit != nil {
		submit = *req.Submit
	}
	if err := d.sendText(ctx, req.Text, submit); err != nil {
		return err
	}
	d.touch()
	return nil
}

func (d *tmuxDriver) sendText(ctx context.Context, text string, submit bool) error {
	pane := d.target()
	if pane == "" {
		return NewError(400, "session is not attached to a tmux pane")
	}
	d.mu.Lock()
	d.seq++
	buffer := fmt.Sprintf("maidagent-%d-%d", d.seq, time.Now().UnixNano()%1_000_000)
	d.mu.Unlock()
	if text != "" {
		if _, stderr, code := d.mgr.runTmuxInput(ctx, text, "load-buffer", "-b", buffer, "-"); code != 0 {
			message := trimSpace(stderr)
			if message == "" {
				message = "tmux load-buffer failed"
			}
			return NewError(500, "%s", message)
		}
		if _, stderr, code := d.mgr.runTmux(ctx, "paste-buffer", "-b", buffer, "-t", pane, "-d"); code != 0 {
			_, _, _ = d.mgr.runTmux(ctx, "delete-buffer", "-b", buffer)
			message := trimSpace(stderr)
			if message == "" {
				message = "tmux paste-buffer failed"
			}
			return NewError(500, "%s", message)
		}
	}
	if submit {
		if _, stderr, code := d.mgr.runTmux(ctx, "send-keys", "-t", pane, "Enter"); code != 0 {
			message := trimSpace(stderr)
			if message == "" {
				message = "tmux send-keys failed"
			}
			return NewError(500, "%s", message)
		}
	}
	return nil
}

func (d *tmuxDriver) sendKeys(ctx context.Context, keys []string) error {
	pane := d.target()
	if pane == "" {
		return NewError(400, "session is not attached to a tmux pane")
	}
	args := append([]string{"send-keys", "-t", pane}, keys...)
	_, stderr, code := d.mgr.runTmux(ctx, args...)
	if code != 0 {
		message := trimSpace(stderr)
		if message == "" {
			message = "tmux send-keys failed"
		}
		return NewError(500, "%s", message)
	}
	d.touch()
	return nil
}

func (d *tmuxDriver) Abort(ctx context.Context) error {
	if err := d.sendKeys(ctx, []string{"C-c"}); err != nil {
		return err
	}
	d.session.emit(Event{Kind: EventStatus, Text: "Interrupted by user."})
	return nil
}

func (d *tmuxDriver) Configure(cfg DriverConfig) error { return nil }

func (d *tmuxDriver) Close(kill bool) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	wasStarted := d.started
	d.started = false
	close(d.stopCh)
	d.mu.Unlock()
	if !wasStarted && !kill {
		return
	}
	if kill {
		tmuxSession, _ := d.session.snapshotTmux()
		if tmuxSession == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_, _, _ = d.mgr.runTmux(ctx, "kill-session", "-t", "="+tmuxSession)
		cancel()
	}
}

func (d *tmuxDriver) captureLoop() {
	interval := d.mgr.captureInterval()
	if interval <= 0 {
		interval = 300 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			if !d.captureOnce() {
				return
			}
		}
	}
}

// captureOnce refreshes pane status, title, pid and terminal snapshot. It
// returns false when the pane/session has exited and the loop can stop.
func (d *tmuxDriver) captureOnce() bool {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false
	}
	pane := d.pane
	lastTouch := d.lastTouch
	d.mu.Unlock()
	if pane == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, _, code := d.mgr.runTmux(ctx, "display-message", "-p", "-t", pane,
		"#{pane_dead}\t#{session_activity}\t#{session_attached}\t#{pane_title}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}")
	if code != 0 {
		d.session.setStatus(StatusExited)
		return false
	}
	fields := strings.Split(strings.TrimRight(firstLine(out), "\r"), "\t")
	if len(fields) >= 7 {
		dead := trimSpace(fields[0]) == "1"
		activity := parseInt64(fields[1])
		attached := trimSpace(fields[2]) != "0" && trimSpace(fields[2]) != ""
		title := trimSpace(fields[3])
		currentCommand := trimSpace(fields[4])
		currentPath := trimSpace(fields[5])
		pid := int(parseInt64(fields[6]))
		if currentCommand != "" {
			d.session.setPID(pid, currentCommand)
		}
		if currentPath != "" {
			d.session.setCwdIfEmpty(currentPath)
		}
		if title != "" {
			d.session.setTitle(title)
		}
		d.session.setAttached(attached)
		if dead {
			d.session.setStatus(StatusExited)
			return false
		}
		now := time.Now()
		running := now.Sub(lastTouch) <= tmuxIdleAfter
		if !running && activity > 0 {
			activityTime := time.Unix(activity, 0)
			running = now.Sub(activityTime) <= tmuxIdleAfter
		}
		if running {
			d.session.setStatus(StatusRunning)
		} else {
			d.session.setStatus(StatusIdle)
		}
	}
	raw, _, code := d.mgr.runTmux(ctx, "capture-pane", "-p", "-e", "-J", "-S", "-400", "-t", pane)
	if code != 0 {
		return true
	}
	d.mu.Lock()
	changed := raw != d.lastSnap
	if changed {
		d.lastSnap = raw
	}
	d.mu.Unlock()
	if changed {
		d.session.emit(Event{Kind: EventTerminal, Text: raw})
	}
	return true
}

func (s *Session) setCwdIfEmpty(cwd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cwd != "" {
		return
	}
	s.cwd = cwd
	s.touchLocked()
}

func firstLine(value string) string {
	if idx := strings.IndexByte(value, '\n'); idx >= 0 {
		return strings.TrimRight(value[:idx], "\r")
	}
	return strings.TrimRight(value, "\r")
}

func parseInt64(raw string) int64 {
	var value int64
	for _, r := range strings.TrimSpace(raw) {
		if r < '0' || r > '9' {
			break
		}
		value = value*10 + int64(r-'0')
	}
	return value
}

func (m *Manager) runTmux(ctx context.Context, args ...string) (string, string, int) {
	return m.runTmuxInput(ctx, "", args...)
}

func (m *Manager) runTmuxInput(ctx context.Context, stdin string, args ...string) (string, string, int) {
	cmd, err := m.tmuxCommand(args...)
	if err != nil {
		return "", err.Error(), 1
	}
	cmd = exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	cmd.Env = m.envList()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err = cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
			if stderr.Len() == 0 {
				stderr.WriteString(err.Error())
			}
		}
	}
	return stdout.String(), stderr.String(), code
}

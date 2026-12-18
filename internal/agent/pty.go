package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

const (
	ptyMaxBuffer   = 512 << 10
	ptyIdleAfter   = 10 * time.Second
	ptyDefaultCols = 120
	ptyDefaultRows = 40
)

// ptyDriver runs an interactive TUI agent directly on a PTY owned by the
// daemon — no tmux required. It captures the terminal buffer as a snapshot
// stream and forwards text/keys into the process. It is the fallback for
// unsupported or interactive-only agents.
type ptyDriver struct {
	session *Session
	mgr     *Manager
	spec    AgentSpec

	mu        sync.Mutex
	started   bool
	closed    bool
	exited    bool
	stopOnce  sync.Once
	stopCh    chan struct{}
	proc      *exec.Cmd
	ptmx      *os.File
	buffer    []byte
	lastSent  string
	lastInput time.Time
	keysSeq   int
}

func newPTYDriver(session *Session, mgr *Manager, spec AgentSpec) *ptyDriver {
	return &ptyDriver{session: session, mgr: mgr, spec: spec, stopCh: make(chan struct{})}
}

func (d *ptyDriver) Start(ctx context.Context) error {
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

	binary, err := d.mgr.resolveBinary(d.spec)
	if err != nil {
		return NewError(400, "%s", err.Error())
	}
	cwd := d.session.Cwd()
	cmd := d.mgr.command(binary, nil, cwd)
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = append(append([]string(nil), env...), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: ptyDefaultRows, Cols: ptyDefaultCols})
	if err != nil {
		return NewError(500, "start %s on PTY: %v", d.spec.Name, err)
	}
	now := time.Now()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = ptmx.Close()
		return errors.New("session is closed")
	}
	d.started = true
	d.proc = cmd
	d.ptmx = ptmx
	d.lastInput = now
	d.mu.Unlock()
	d.session.setPID(cmd.Process.Pid, d.spec.ID)
	d.session.setStatus(StatusRunning)
	go d.readLoop(ptmx)
	go func() {
		waitErr := cmd.Wait()
		code := exitCodeOf(waitErr)
		d.handleExit(cmd, code)
	}()
	go d.emitLoop()
	return nil
}

func (d *ptyDriver) readLoop(ptmx *os.File) {
	buf := make([]byte, 16*1024)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			d.mu.Lock()
			d.buffer = append(d.buffer, buf[:n]...)
			if len(d.buffer) > ptyMaxBuffer {
				trim := len(d.buffer) - ptyMaxBuffer
				if idx := strings.IndexByte(string(d.buffer[trim:]), '\n'); idx >= 0 && trim+idx+1 < len(d.buffer) {
					trim += idx + 1
				}
				d.buffer = append([]byte(nil), d.buffer[trim:]...)
			}
			d.lastInput = time.Now()
			exited := d.exited
			d.mu.Unlock()
			if !exited {
				d.session.setStatus(StatusRunning)
			}
		}
		if err != nil {
			return
		}
	}
}

func (d *ptyDriver) emitLoop() {
	interval := d.mgr.captureInterval()
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.mu.Lock()
			closed := d.closed
			exited := d.exited
			text := string(d.buffer)
			changed := text != d.lastSent
			if changed {
				d.lastSent = text
			}
			idle := time.Since(d.lastInput) > ptyIdleAfter
			d.mu.Unlock()
			if changed && text != "" {
				d.session.emit(Event{ID: "terminal", Kind: EventTerminal, Title: "Terminal", Text: text})
			}
			if !closed && !exited {
				if idle {
					d.session.setStatus(StatusIdle)
				} else {
					d.session.setStatus(StatusRunning)
				}
			}
			if closed || exited {
				if exited && !closed {
					// One last snapshot after the process exited.
					d.mu.Lock()
					finalText := string(d.buffer)
					finalChanged := finalText != d.lastSent
					d.lastSent = finalText
					d.mu.Unlock()
					if finalChanged && finalText != "" {
						d.session.emit(Event{ID: "terminal", Kind: EventTerminal, Title: "Terminal", Text: finalText})
					}
				}
				return
			}
		}
	}
}

func (d *ptyDriver) Busy() bool { return false }

func (d *ptyDriver) Send(ctx context.Context, req InputRequest) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return NewError(409, "session is closed")
	}
	if !d.started || d.proc == nil || d.exited {
		d.mu.Unlock()
		return NewError(409, "agent process is not running")
	}
	ptmx := d.ptmx
	d.mu.Unlock()
	submit := true
	if req.Submit != nil {
		submit = *req.Submit
	}
	text := req.Text
	if text != "" {
		if strings.Contains(text, "\n") {
			text = "\x1b[200~" + text + "\x1b[201~"
		}
		if err := d.writePTY(ptmx, []byte(text)); err != nil {
			return NewError(500, "write to PTY: %v", err)
		}
	}
	if submit {
		if err := d.writePTY(ptmx, []byte("\r")); err != nil {
			return NewError(500, "write to PTY: %v", err)
		}
	}
	return nil
}

func (d *ptyDriver) writePTY(ptmx *os.File, data []byte) error {
	if ptmx == nil {
		return errors.New("PTY is not open")
	}
	if _, err := ptmx.Write(data); err != nil {
		return err
	}
	d.mu.Lock()
	d.lastInput = time.Now()
	d.mu.Unlock()
	d.session.setStatus(StatusRunning)
	return nil
}

func (d *ptyDriver) sendKeys(ctx context.Context, keys []string) error {
	d.mu.Lock()
	ptmx := d.ptmx
	closed := d.closed
	exited := d.exited
	d.mu.Unlock()
	if closed || ptmx == nil || exited {
		return NewError(409, "agent process is not running")
	}
	var out strings.Builder
	for _, key := range keys {
		seq, ok := ptyKeySequence[key]
		if !ok {
			return NewError(400, "key %q is not allowed", key)
		}
		out.WriteString(seq)
	}
	return d.writePTY(ptmx, []byte(out.String()))
}

func (d *ptyDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	ptmx := d.ptmx
	closed := d.closed
	started := d.started && !d.exited
	d.mu.Unlock()
	if closed || !started || ptmx == nil {
		return nil
	}
	_ = d.writePTY(ptmx, []byte{0x03})
	d.session.emit(Event{Kind: EventStatus, Text: "Interrupted by user."})
	return nil
}

func (d *ptyDriver) Configure(cfg DriverConfig) error { return nil }

func (d *ptyDriver) handleExit(cmd *exec.Cmd, code int) {
	d.mu.Lock()
	if d.proc != cmd {
		d.mu.Unlock()
		return
	}
	closed := d.closed
	d.proc = nil
	d.exited = true
	d.stopOnce.Do(func() { close(d.stopCh) })
	d.mu.Unlock()
	d.session.setPID(0, d.spec.ID)
	if closed {
		return
	}
	d.session.setStatus(StatusExited)
	if code != 0 {
		message := fmt.Sprintf("Agent process exited (code %d)", code)
		d.session.setError(message)
		d.session.emit(Event{Kind: EventError, Text: message})
	} else {
		d.session.emit(Event{Kind: EventStatus, Text: "Agent exited."})
	}
}

func (d *ptyDriver) Close(kill bool) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.stopOnce.Do(func() { close(d.stopCh) })
	ptmx := d.ptmx
	cmd := d.proc
	d.ptmx = nil
	d.mu.Unlock()
	if ptmx != nil {
		_ = ptmx.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
		time.Sleep(100 * time.Millisecond)
		_ = cmd.Process.Kill()
	}
}

var ptyKeySequence = map[string]string{
	"Enter": "\r", "Escape": "\x1b", "Tab": "\t", "BTab": "\x1b[Z",
	"Space": " ", "BSpace": "\x7f", "C-c": "\x03", "C-d": "\x04",
	"C-z": "\x1a", "C-l": "\x0c", "C-a": "\x01", "C-e": "\x05",
	"C-u": "\x15", "Up": "\x1b[A", "Down": "\x1b[B", "Left": "\x1b[D",
	"Right": "\x1b[C", "PageUp": "\x1b[5~", "PageDown": "\x1b[6~",
	"Home": "\x1b[H", "End": "\x1b[F",
}

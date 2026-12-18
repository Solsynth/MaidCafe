package daemon

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

var (
	errAgentTmuxUnavailable = errors.New("tmux is not installed on this host")
	errAgentNoCwd           = errors.New("session has no working directory")
	errAgentPathOutside     = errors.New("path is outside the session working directory")
	errAgentNotInteractive  = errors.New("session is not interactive")
	errAgentNotManaged      = errors.New("only agent sessions started by maidagent can be closed")
	errAgentTooMany         = errors.New("too many managed agent sessions")
)

const (
	agentEventLimit      = 200
	agentCaptureLines    = 400
	agentCaptureMaxBytes = 512 << 10
	agentWatcherIdle     = 2 * time.Minute
	agentLongPollMax     = 30 * time.Second
	agentDiscoveryTTL    = time.Second
	agentHookMaxImages   = 4
	agentHookMaxImage    = 2 << 20
)

// agentImage is an inline picture attached to an event (for example one Oh My
// Pi emitted through a hook).
type agentImage struct {
	MimeType   string `json:"mime_type"`
	DataBase64 string `json:"data_base64"`
	Name       string `json:"name,omitempty"`
}

// agentEvent is one item in a session's timeline.
type agentEvent struct {
	ID        int64        `json:"id"`
	Kind      string       `json:"kind"`
	Role      string       `json:"role,omitempty"`
	Text      string       `json:"text,omitempty"`
	Title     string       `json:"title,omitempty"`
	Images    []agentImage `json:"images,omitempty"`
	Timestamp time.Time    `json:"timestamp"`
}

// agentSessionView is the wire shape of one discovered or hooked session.
type agentSessionView struct {
	ID             string    `json:"id"`
	Agent          string    `json:"agent"`
	Title          string    `json:"title"`
	Cwd            string    `json:"cwd,omitempty"`
	Source         string    `json:"source"`
	Status         string    `json:"status"`
	TmuxSession    string    `json:"tmux_session,omitempty"`
	TmuxPane       string    `json:"tmux_pane,omitempty"`
	Command        string    `json:"command,omitempty"`
	PID            int       `json:"pid,omitempty"`
	Attached       bool      `json:"attached"`
	Managed        bool      `json:"managed"`
	SupportsImages bool      `json:"supports_images"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type agentHookMeta struct {
	ID        string
	Agent     string
	Title     string
	Cwd       string
	UpdatedAt time.Time
}

type agentSessionState struct {
	mu          sync.Mutex
	events      []agentEvent
	nextID      int64
	waiters     map[chan struct{}]struct{}
	watcher     bool
	lastPoll    time.Time
	hasCapture  bool
	lastHash    [32]byte
	lastCapture string
	hook        *agentHookMeta
}

type agentManager struct {
	logger *slog.Logger
	policy func() config.AgentConfig
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	states    map[string]*agentSessionState
	hookMetas map[string]*agentHookMeta
	managed   map[string]bool

	cacheMu       sync.Mutex
	cacheAt       time.Time
	cacheSessions []agentSessionView
	cacheByID     map[string]agentSessionView
}

func newAgentManager(policy func() config.AgentConfig, logger *slog.Logger) *agentManager {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &agentManager{
		logger:    logger,
		policy:    policy,
		ctx:       ctx,
		cancel:    cancel,
		states:    make(map[string]*agentSessionState),
		hookMetas: make(map[string]*agentHookMeta),
		managed:   make(map[string]bool),
	}
}

func (m *agentManager) CloseAll() {
	if m == nil {
		return
	}
	m.cancel()
}

func (m *agentManager) stateFor(id string) *agentSessionState {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.states[id]
	if state == nil {
		state = &agentSessionState{waiters: make(map[chan struct{}]struct{})}
		m.states[id] = state
	}
	return state
}

func (m *agentManager) appendEvent(id string, event agentEvent) agentEvent {
	state := m.stateFor(id)
	state.mu.Lock()
	state.nextID++
	event.ID = state.nextID
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.Kind == "" {
		event.Kind = "message"
	}
	state.events = append(state.events, event)
	if len(state.events) > agentEventLimit {
		state.events = append([]agentEvent(nil), state.events[len(state.events)-agentEventLimit:]...)
	}
	waiters := make([]chan struct{}, 0, len(state.waiters))
	for ch := range state.waiters {
		waiters = append(waiters, ch)
		delete(state.waiters, ch)
	}
	state.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	return event
}

func (m *agentManager) latestCursor(id string) int64 {
	state := m.stateFor(id)
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.nextID
}

// events returns buffered events after since, optionally waiting up to wait
// for a new one. Long-polling keeps idle clients at one held request instead
// of a tight poll loop.
func (m *agentManager) events(ctx context.Context, id string, since int64, wait time.Duration) ([]agentEvent, int64) {
	state := m.stateFor(id)
	state.mu.Lock()
	state.lastPoll = time.Now()
	out := agentEventsAfter(state.events, since)
	cursor := state.nextID
	if len(out) > 0 || wait <= 0 {
		state.mu.Unlock()
		return out, cursor
	}
	waiter := make(chan struct{})
	state.waiters[waiter] = struct{}{}
	state.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-waiter:
	case <-timer.C:
	case <-ctx.Done():
	}
	state.mu.Lock()
	delete(state.waiters, waiter)
	state.lastPoll = time.Now()
	out = agentEventsAfter(state.events, since)
	cursor = state.nextID
	state.mu.Unlock()
	return out, cursor
}

func agentEventsAfter(events []agentEvent, since int64) []agentEvent {
	if len(events) == 0 {
		return nil
	}
	idx := sort.Search(len(events), func(i int) bool { return events[i].ID > since })
	if idx >= len(events) {
		return nil
	}
	out := make([]agentEvent, len(events)-idx)
	copy(out, events[idx:])
	return out
}

func (m *agentManager) cachedSession(id string) (agentSessionView, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.cacheByID == nil || time.Since(m.cacheAt) > agentDiscoveryTTL {
		return agentSessionView{}, false
	}
	view, ok := m.cacheByID[id]
	return view, ok
}

func (m *agentManager) discover(ctx context.Context, policy config.AgentConfig, force bool) ([]agentSessionView, bool) {
	m.cacheMu.Lock()
	if !force && m.cacheAt.After(time.Now().Add(-agentDiscoveryTTL)) && m.cacheSessions != nil {
		sessions := append([]agentSessionView(nil), m.cacheSessions...)
		m.cacheMu.Unlock()
		return sessions, true
	}
	m.cacheMu.Unlock()

	panes, tmuxInstalled := m.discoverTmuxPanes(ctx, policy)
	procs := readAgentProcessTable(ctx)
	now := time.Now().UTC()
	sessions := make([]agentSessionView, 0, len(panes)+4)
	byID := make(map[string]agentSessionView, len(panes)+4)
	panePIDs := make(map[int]bool, len(panes))

	for _, pane := range panes {
		panePIDs[pane.PID] = true
		spec, proc, ok := detectAgentForPane(pane, procs)
		id := tmuxSessionID(pane.Session, pane.PaneID)
		managed := strings.HasPrefix(pane.Session, "maidagent-")
		if !ok && pane.Dead && managed {
			// A dead pane loses its process tree and may lose its title, so
			// detection fails exactly when the agent exited. Keep only managed
			// sessions visible in that case — the module started them, so it
			// knows they were agents — instead of listing every dead shell.
			spec = agentSpec{ID: "unknown", Name: "Unknown"}
		} else if !ok {
			continue
		} else if !agentAllowed(policy, spec.ID) {
			continue
		}
		if managed {
			m.mu.Lock()
			m.managed[pane.Session] = true
			m.mu.Unlock()
		}
		title := strings.TrimSpace(pane.Title)
		if title == "" {
			title = spec.Name + " · " + pane.Session
		}
		cwd := pane.Path
		if cwd == "" {
			cwd = agentSessionCwd(proc.PID)
		}
		view := agentSessionView{
			ID:             id,
			Agent:          spec.ID,
			Title:          title,
			Cwd:            cwd,
			Source:         "tmux",
			Status:         agentPaneStatus(pane.Dead, pane.Activity, now),
			TmuxSession:    pane.Session,
			TmuxPane:       pane.PaneID,
			Command:        strings.TrimSpace(pane.CurrentCommand + " " + proc.Args),
			PID:            proc.PID,
			Attached:       pane.Attached > 0,
			Managed:        managed,
			SupportsImages: spec.SupportsImages,
			UpdatedAt:      now,
		}
		sessions = append(sessions, view)
		byID[id] = view
	}

	// Local processes that are not inside a tmux pane: list them read-only so
	// an agent started outside tmux is still visible.
	covered := make(map[int]bool)
	for _, pane := range panes {
		covered[pane.PID] = true
		for _, proc := range agentDescendants(procs, pane.PID) {
			covered[proc.PID] = true
		}
	}
	procByPID := make(map[int]agentProc, len(procs))
	for _, proc := range procs {
		procByPID[proc.PID] = proc
	}
	for _, proc := range procs {
		if covered[proc.PID] {
			continue
		}
		spec, ok := detectAgentInProc(proc)
		if !ok || !agentAllowed(policy, spec.ID) {
			continue
		}
		if parent, ok := procByPID[proc.PPID]; ok {
			if parentSpec, parentOK := detectAgentInProc(parent); parentOK && parentSpec.ID == spec.ID {
				continue
			}
		}
		id := fmt.Sprintf("proc:%d", proc.PID)
		view := agentSessionView{
			ID:             id,
			Agent:          spec.ID,
			Title:          spec.Name + " (pid " + strconv.Itoa(proc.PID) + ")",
			Cwd:            agentSessionCwd(proc.PID),
			Source:         "process",
			Status:         "running",
			Command:        strings.TrimSpace(proc.Comm + " " + proc.Args),
			PID:            proc.PID,
			SupportsImages: spec.SupportsImages,
			UpdatedAt:      now,
		}
		sessions = append(sessions, view)
		byID[id] = view
	}

	// Hook sessions: registered by external adapters or hook scripts. Their
	// status comes from the newest `status` event an adapter posted, so a
	// structured adapter can drive the client's notifications directly.
	m.mu.Lock()
	for id, meta := range m.hookMetas {
		spec, _ := agentSpecByID(meta.Agent)
		status := "running"
		if state := m.states[id]; state != nil {
			state.mu.Lock()
			status = agentHookStatus(state.events)
			state.mu.Unlock()
		}
		view := agentSessionView{
			ID:             id,
			Agent:          meta.Agent,
			Title:          meta.Title,
			Cwd:            meta.Cwd,
			Source:         "hook",
			Status:         status,
			SupportsImages: spec.SupportsImages || meta.Agent == "omp",
			UpdatedAt:      meta.UpdatedAt,
		}
		sessions = append(sessions, view)
		byID[id] = view
	}
	m.mu.Unlock()

	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].UpdatedAt.Equal(sessions[j].UpdatedAt) {
			return sessions[i].ID < sessions[j].ID
		}
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})

	m.cacheMu.Lock()
	m.cacheAt = time.Now()
	m.cacheSessions = sessions
	m.cacheByID = byID
	m.cacheMu.Unlock()
	return append([]agentSessionView(nil), sessions...), tmuxInstalled
}

func (m *agentManager) resolveSession(ctx context.Context, policy config.AgentConfig, id string) (agentSessionView, error) {
	if view, ok := m.cachedSession(id); ok {
		return view, nil
	}
	sessions, _ := m.discover(ctx, policy, true)
	for _, view := range sessions {
		if view.ID == id {
			return view, nil
		}
	}
	return agentSessionView{}, fmt.Errorf("no such agent session: %s", id)
}

func (m *agentManager) capturePane(ctx context.Context, policy config.AgentConfig, paneID string) (string, error) {
	if paneID == "" {
		return "", errAgentNotInteractive
	}
	stdout, stderr, err := m.runTmux(ctx, policy, nil,
		"capture-pane", "-p", "-e", "-J",
		"-S", "-"+strconv.Itoa(agentCaptureLines),
		"-t", paneID,
	)
	if err != nil {
		message := strings.TrimSpace(stderr)
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("capture pane: %s", message)
	}
	if len(stdout) > agentCaptureMaxBytes {
		stdout = stdout[len(stdout)-agentCaptureMaxBytes:]
	}
	return stdout, nil
}

func (m *agentManager) ensureCapture(ctx context.Context, policy config.AgentConfig, view agentSessionView) {
	if view.Source != "tmux" || view.TmuxPane == "" {
		return
	}
	state := m.stateFor(view.ID)
	state.mu.Lock()
	already := state.hasCapture
	state.mu.Unlock()
	if already {
		return
	}
	capture, err := m.capturePane(ctx, policy, view.TmuxPane)
	if err != nil {
		return
	}
	state.mu.Lock()
	if state.hasCapture {
		state.mu.Unlock()
		return
	}
	state.hasCapture = true
	state.lastHash = agentHash(capture)
	state.lastCapture = capture
	state.mu.Unlock()
	m.appendEvent(view.ID, agentEvent{
		Kind:  "terminal",
		Title: "Terminal snapshot",
		Text:  capture,
	})
}

func (m *agentManager) ensureWatcher(view agentSessionView) {
	if view.Source != "tmux" || view.TmuxPane == "" {
		return
	}
	state := m.stateFor(view.ID)
	state.mu.Lock()
	if state.watcher {
		state.mu.Unlock()
		return
	}
	state.watcher = true
	state.mu.Unlock()
	go m.watchSession(view)
}

func (m *agentManager) watchSession(view agentSessionView) {
	policy := m.policy()
	interval := policy.CaptureInterval
	if interval <= 0 {
		interval = config.AgentDefaultCapture
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	state := m.stateFor(view.ID)
	defer func() {
		state.mu.Lock()
		state.watcher = false
		state.mu.Unlock()
	}()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
		state.mu.Lock()
		lastPoll := state.lastPoll
		state.mu.Unlock()
		if time.Since(lastPoll) > agentWatcherIdle {
			return
		}
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		capture, err := m.capturePane(ctx, m.policy(), view.TmuxPane)
		cancel()
		if err != nil {
			continue
		}
		hash := agentHash(capture)
		state.mu.Lock()
		if state.hasCapture && state.lastHash == hash {
			state.mu.Unlock()
			continue
		}
		state.hasCapture = true
		state.lastHash = hash
		state.lastCapture = capture
		state.mu.Unlock()
		m.appendEvent(view.ID, agentEvent{
			Kind:  "terminal",
			Title: "Terminal snapshot",
			Text:  capture,
		})
	}
}

func (m *agentManager) sendInput(ctx context.Context, policy config.AgentConfig, view agentSessionView, text string, submit bool) error {
	if view.Source != "tmux" || view.TmuxPane == "" {
		return errAgentNotInteractive
	}
	if text != "" {
		buffer := "maidagent-" + randomAgentToken()
		if _, stderr, err := m.runTmux(ctx, policy, []byte(text), "load-buffer", "-b", buffer, "-"); err != nil {
			return fmt.Errorf("load tmux buffer: %s", strings.TrimSpace(stderr))
		}
		if _, stderr, err := m.runTmux(ctx, policy, nil, "paste-buffer", "-b", buffer, "-t", view.TmuxPane, "-d"); err != nil {
			return fmt.Errorf("paste into tmux pane: %s", strings.TrimSpace(stderr))
		}
	}
	if submit {
		if _, stderr, err := m.runTmux(ctx, policy, nil, "send-keys", "-t", view.TmuxPane, "Enter"); err != nil {
			return fmt.Errorf("send Enter: %s", strings.TrimSpace(stderr))
		}
	}
	return nil
}

var agentAllowedKeys = map[string]bool{
	"Enter": true, "Escape": true, "Tab": true, "BTab": true, "Space": true, "BSpace": true,
	"C-c": true, "C-d": true, "C-z": true, "C-l": true, "C-a": true, "C-e": true, "C-u": true,
	"Up": true, "Down": true, "Left": true, "Right": true,
	"PageUp": true, "PageDown": true, "Home": true, "End": true,
}

func (m *agentManager) sendKeys(ctx context.Context, policy config.AgentConfig, view agentSessionView, keys []string) error {
	if view.Source != "tmux" || view.TmuxPane == "" {
		return errAgentNotInteractive
	}
	if len(keys) == 0 {
		return nil
	}
	args := []string{"send-keys", "-t", view.TmuxPane}
	for _, key := range keys {
		if !agentAllowedKeys[key] {
			return fmt.Errorf("key %q is not allowed", key)
		}
		args = append(args, key)
	}
	if _, stderr, err := m.runTmux(ctx, policy, nil, args...); err != nil {
		return fmt.Errorf("send keys: %s", strings.TrimSpace(stderr))
	}
	return nil
}

func (m *agentManager) managedCount(ctx context.Context, policy config.AgentConfig) int {
	sessions, _ := m.discover(ctx, policy, true)
	count := 0
	for _, view := range sessions {
		if view.Managed {
			count++
		}
	}
	return count
}

func (m *agentManager) startSession(ctx context.Context, policy config.AgentConfig, agentID, cwd, title string) (agentSessionView, error) {
	spec, ok := agentSpecByID(agentID)
	if !ok {
		return agentSessionView{}, fmt.Errorf("unknown agent %q", agentID)
	}
	if !agentAllowed(policy, spec.ID) {
		return agentSessionView{}, fmt.Errorf("agent %q is not allowed by daemon.agent.allowedAgents", spec.ID)
	}
	resolvedCwd, err := agentValidateCwd(ctx, policy, cwd)
	if err != nil {
		return agentSessionView{}, err
	}
	limit := policy.MaxSessions
	if limit <= 0 {
		limit = config.AgentDefaultMaxSessions
	}
	if m.managedCount(ctx, policy) >= limit {
		return agentSessionView{}, errAgentTooMany
	}
	binary, err := agentResolveBinary(ctx, policy, spec)
	if err != nil {
		return agentSessionView{}, err
	}
	name := "maidagent-" + spec.ID + "-" + randomAgentToken()
	command := agentShellQuote(binary)
	if _, stderr, err := m.runTmux(ctx, policy, nil,
		"new-session", "-d", "-s", name, "-c", resolvedCwd,
		"-e", "MAIDAGENT=1", command,
	); err != nil {
		message := strings.TrimSpace(stderr)
		if message == "" {
			message = err.Error()
		}
		return agentSessionView{}, fmt.Errorf("start tmux session: %s", message)
	}
	m.mu.Lock()
	m.managed[name] = true
	m.mu.Unlock()
	// Give tmux a moment to publish the pane so the first listing finds it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		sessions, _ := m.discover(ctx, policy, true)
		for _, view := range sessions {
			if view.TmuxSession == name {
				if strings.TrimSpace(title) != "" {
					view.Title = strings.TrimSpace(title)
				}
				return view, nil
			}
		}
		if time.Now().After(deadline) {
			return agentSessionView{}, errors.New("agent started but its pane did not appear in tmux")
		}
		select {
		case <-ctx.Done():
			return agentSessionView{}, ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func (m *agentManager) deleteSession(ctx context.Context, policy config.AgentConfig, id string) error {
	if strings.HasPrefix(id, "hook:") {
		m.mu.Lock()
		delete(m.hookMetas, id)
		delete(m.states, id)
		m.mu.Unlock()
		m.cacheMu.Lock()
		m.cacheAt = time.Time{}
		m.cacheMu.Unlock()
		return nil
	}
	view, err := m.resolveSession(ctx, policy, id)
	if err != nil {
		return err
	}
	if view.Source != "tmux" || !view.Managed {
		return errAgentNotManaged
	}
	if _, stderr, err := m.runTmux(ctx, policy, nil, "kill-session", "-t", "="+view.TmuxSession); err != nil {
		return fmt.Errorf("kill tmux session: %s", strings.TrimSpace(stderr))
	}
	m.mu.Lock()
	delete(m.managed, view.TmuxSession)
	m.mu.Unlock()
	m.cacheMu.Lock()
	m.cacheAt = time.Time{}
	m.cacheMu.Unlock()
	return nil
}

// registerHookSession creates or returns a hook-backed session.
func (m *agentManager) registerHookSession(agent, title, cwd string) agentSessionView {
	spec, ok := agentSpecByID(agent)
	if !ok {
		spec = agentSpec{ID: agent, Name: agent}
	}
	id := "hook:" + uuid.NewString()
	meta := &agentHookMeta{
		ID:        id,
		Agent:     spec.ID,
		Title:     strings.TrimSpace(title),
		Cwd:       strings.TrimSpace(cwd),
		UpdatedAt: time.Now().UTC(),
	}
	if meta.Title == "" {
		meta.Title = spec.Name
	}
	m.mu.Lock()
	m.hookMetas[id] = meta
	m.mu.Unlock()
	m.cacheMu.Lock()
	m.cacheAt = time.Time{}
	m.cacheMu.Unlock()
	return agentSessionView{
		ID:             id,
		Agent:          spec.ID,
		Title:          meta.Title,
		Cwd:            meta.Cwd,
		Source:         "hook",
		Status:         "running",
		SupportsImages: spec.SupportsImages || spec.ID == "omp",
		UpdatedAt:      meta.UpdatedAt,
	}
}

func (m *agentManager) ensureHookMeta(id, agent, title, cwd string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta := m.hookMetas[id]
	if meta == nil {
		if agent == "" {
			agent = "unknown"
		}
		meta = &agentHookMeta{ID: id, Agent: agent, Title: title, Cwd: cwd}
		m.hookMetas[id] = meta
	}
	if title != "" {
		meta.Title = title
	}
	if cwd != "" {
		meta.Cwd = cwd
	}
	meta.UpdatedAt = time.Now().UTC()
}

func validateAgentImage(img agentImage) (agentImage, error) {
	mime := strings.ToLower(strings.TrimSpace(img.MimeType))
	if mime == "" {
		mime = "image/png"
	}
	if !strings.HasPrefix(mime, "image/") {
		return agentImage{}, fmt.Errorf("image mime_type must start with image/")
	}
	raw, err := base64.StdEncoding.DecodeString(img.DataBase64)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(img.DataBase64)
		if err != nil {
			return agentImage{}, fmt.Errorf("image data_base64 is not valid base64")
		}
	}
	if len(raw) > agentHookMaxImage {
		return agentImage{}, fmt.Errorf("image exceeds %d bytes", agentHookMaxImage)
	}
	return agentImage{
		MimeType:   mime,
		DataBase64: base64.StdEncoding.EncodeToString(raw),
		Name:       strings.TrimSpace(img.Name),
	}, nil
}

func (m *agentManager) hookEvents(ctx context.Context, policy config.AgentConfig, id string) ([]agentEvent, int64) {
	return m.events(ctx, id, 0, 0)
}

// agentFileEntry is one completion candidate.
type agentFileEntry struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

// agentFilePreview is one file preview response.
type agentFilePreview struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Kind       string `json:"kind"`
	MimeType   string `json:"mime_type,omitempty"`
	Text       string `json:"text,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// agentListDirectory lists one absolute directory for the agent file browser.
// The agent API already grants session-scoped filesystem access; this exposes
// folder browsing before a session exists without depending on daemon.files
// roots, which are for the general file manager.
func agentListDirectory(rawDir string, limit int) ([]agentFileEntry, error) {
	dir := strings.TrimSpace(rawDir)
	if dir == "" {
		return nil, errors.New("path is required")
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("path must be absolute")
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("directory %q does not exist", dir)
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	out := make([]agentFileEntry, 0, min(len(entries), limit))
	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if target, statErr := os.Stat(filepath.Join(dir, name)); statErr == nil {
				isDir = target.IsDir()
			}
		}
		out = append(out, agentFileEntry{
			Path:  filepath.ToSlash(filepath.Join(dir, name)),
			Name:  name,
			IsDir: isDir,
		})
	}
	agentSortEntries(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func agentComplete(root, query string, limit int) ([]agentFileEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	query = strings.TrimSpace(query)
	query = strings.TrimPrefix(query, "./")
	var dirPart, basePart string
	if query == "" || strings.HasSuffix(query, "/") {
		dirPart = strings.TrimSuffix(query, "/")
		basePart = ""
	} else {
		dirPart = filepath.Dir(query)
		if dirPart == "." {
			dirPart = ""
		}
		basePart = filepath.Base(query)
	}
	dir, err := resolveAgentPath(root, dirPart)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dirPart)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	rootReal, err := filepath.EvalSymlinks(filepath.Clean(root))
	if err != nil {
		rootReal = filepath.Clean(root)
	}
	lowerBase := strings.ToLower(basePart)
	out := make([]agentFileEntry, 0, 16)
	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		if lowerBase != "" && !strings.HasPrefix(strings.ToLower(name), lowerBase) {
			continue
		}
		full := filepath.Join(dir, name)
		rel, err := filepath.Rel(rootReal, full)
		if err != nil || !withinRoot(rootReal, full) {
			continue
		}
		out = append(out, agentFileEntry{
			Path:  filepath.ToSlash(rel),
			Name:  name,
			IsDir: entry.IsDir(),
		})
	}
	agentSortEntries(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func agentPreviewFile(root, rel string) (agentFilePreview, error) {
	target, err := resolveAgentPath(root, rel)
	if err != nil {
		return agentFilePreview{}, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return agentFilePreview{}, err
	}
	if info.IsDir() {
		return agentFilePreview{}, errors.New("path is a directory")
	}
	const maxPreview = 2 << 20
	size := info.Size()
	data, err := os.ReadFile(target)
	if err != nil {
		return agentFilePreview{}, err
	}
	truncated := false
	if len(data) > maxPreview {
		data = data[:maxPreview]
		truncated = true
	}
	preview := agentFilePreview{
		Path:      filepath.ToSlash(rel),
		Name:      filepath.Base(target),
		Size:      size,
		Truncated: truncated,
	}
	if mime := agentImageMime(target, data); mime != "" {
		preview.Kind = "image"
		preview.MimeType = mime
		preview.DataBase64 = base64.StdEncoding.EncodeToString(data)
		return preview, nil
	}
	if agentLooksLikeText(data) {
		preview.Kind = "text"
		preview.Text = string(data)
		return preview, nil
	}
	preview.Kind = "binary"
	return preview, nil
}

func agentImageMime(path string, data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return ""
}

func agentUploadFile(root, dir, name string, data []byte) (string, error) {
	rawName := strings.TrimSpace(name)
	if rawName == "" || strings.ContainsAny(rawName, `/\`) {
		return "", errors.New("a plain file name is required")
	}
	base := filepath.Base(rawName)
	if base == "" || base == "." || base == ".." {
		return "", errors.New("a plain file name is required")
	}
	dirPath, err := resolveAgentPath(root, dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dirPath)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("upload directory does not exist")
	}
	rootReal, err := filepath.EvalSymlinks(filepath.Clean(root))
	if err != nil {
		rootReal = filepath.Clean(root)
	}
	// Do not clobber an existing file: pick name-1, name-2, ... Resolve each
	// candidate through resolveAgentPath so an existing symlink inside the root
	// cannot redirect the write outside it.
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := range 100 {
		candidateName := base
		if i > 0 {
			candidateName = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		relCandidate := candidateName
		if strings.TrimSpace(dir) != "" {
			relCandidate = filepath.Join(dir, candidateName)
		}
		resolved, resolveErr := resolveAgentPath(root, relCandidate)
		if resolveErr != nil {
			return "", resolveErr
		}
		if _, statErr := os.Stat(resolved); statErr == nil {
			continue
		} else if !os.IsNotExist(statErr) {
			return "", statErr
		}
		if err := os.WriteFile(resolved, data, 0o644); err != nil {
			return "", err
		}
		rel, relErr := filepath.Rel(rootReal, resolved)
		if relErr != nil {
			return "", relErr
		}
		return filepath.ToSlash(rel), nil
	}
	return "", errors.New("could not choose a file name")
}

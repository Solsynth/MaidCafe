package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// DriverConfig is the snapshot handed to drivers for process startup and live
// reconfiguration.
type DriverConfig struct {
	Model             string
	ReasoningEffort   string
	PermissionMode    string
	ProviderSessionID string
	Title             string
}

// Driver adapts one execution backend to a Session. Sends are expected to
// return once the request is accepted (long-running work streams events in the
// background); tmux sends may do their short tmux calls inline.
type Driver interface {
	Start(ctx context.Context) error
	Send(ctx context.Context, req InputRequest) error
	Abort(ctx context.Context) error
	Configure(cfg DriverConfig) error
	Close(kill bool)
	Busy() bool
}

// StreamEntry is one event emission on the session's cursor stream. Updates
// to an existing event id are delivered as later entries with the same id.
type StreamEntry struct {
	Cursor uint64 `json:"cursor"`
	Event  Event  `json:"event"`
}

// persistedSession is the on-disk shape of a session under HistoryDir.
type persistedSession struct {
	View     SessionView    `json:"view"`
	Events   []Event        `json:"events"`
	Stream   []StreamEntry  `json:"stream"`
	Commands []SlashCommand `json:"commands,omitempty"`
}

// Session owns one coding-agent conversation, its normalized event timeline,
// long-poll waiters and driver.
type Session struct {
	mgr  *Manager
	spec AgentSpec
	id   string

	mu sync.Mutex
	// opMu serializes driver creation and input delivery for this session.
	opMu sync.Mutex

	agentID           string
	title             string
	cwd               string
	status            string
	backend           Backend
	model             string
	reasoningEffort   string
	permissionMode    string
	providerSessionID string
	tmuxSession       string
	tmuxPane          string
	command           string
	pid               int
	attached          bool
	managed           bool
	supportsImages    bool
	lastError         string
	hudUsed           *int
	hudWindow         *int
	hudTodos          []TodoItem
	hudQueued         *int
	hudTPS            *float64
	createdAt         time.Time
	updatedAt         time.Time

	cursor       uint64
	revision     uint64
	timeline     []Event
	stream       []StreamEntry
	commands     []SlashCommand
	waiters      []chan struct{}
	driver       Driver
	persistTimer *time.Timer
	closed       bool
	deleted      bool
}

func newSession(mgr *Manager, spec AgentSpec, id, title, cwd string, backend Backend) *Session {
	now := time.Now().UTC()
	return &Session{
		mgr: mgr, spec: spec, id: id,
		agentID: spec.ID, title: title, cwd: cwd,
		status: StatusIdle, backend: backend,
		permissionMode: "standard",
		managed:        true,
		supportsImages: spec.SupportsImages,
		createdAt:      now, updatedAt: now,
	}
}

// ID returns the session identifier.
func (s *Session) ID() string { return s.id }

// Agent returns the catalog agent id.
func (s *Session) Agent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agentID
}

// Cwd returns the session working directory.
func (s *Session) Cwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

func (s *Session) driverConfigLocked() DriverConfig {
	return DriverConfig{
		Model: s.model, ReasoningEffort: s.reasoningEffort,
		PermissionMode: s.permissionMode, ProviderSessionID: s.providerSessionID,
		Title: s.title,
	}
}

// notifyLocked releases every long-poll waiter. Waiter channels are replaced
// on every change, so a closed channel can never be closed twice.
func (s *Session) notifyLocked() {
	for _, ch := range s.waiters {
		close(ch)
	}
	s.waiters = nil
}

func (s *Session) touchLocked() {
	s.updatedAt = time.Now().UTC()
	s.revision++
	s.notifyLocked()
	s.schedulePersistLocked()
}

func (s *Session) removeWaiterLocked(target chan struct{}) {
	for i, ch := range s.waiters {
		if ch == target {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return
		}
	}
}

func (s *Session) schedulePersistLocked() {
	if s.mgr == nil || s.mgr.historyDir() == "" || s.deleted || s.closed {
		return
	}
	if s.persistTimer != nil {
		return
	}
	s.persistTimer = time.AfterFunc(150*time.Millisecond, func() {
		s.mu.Lock()
		if s.persistTimer != nil {
			s.persistTimer = nil
		}
		s.mu.Unlock()
		s.mgr.persistSession(s)
	})
}

func (s *Session) stopPersistTimerLocked() {
	if s.persistTimer != nil {
		s.persistTimer.Stop()
		s.persistTimer = nil
	}
}

// emit appends a new event or replaces the event carrying the same id. Every
// emission advances the session cursor and wakes long-poll waiters. It returns
// the event with its assigned id/cursor/timestamp for callers that echo it.
func (s *Session) emit(event Event) Event {
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return event
	}
	s.cursor++
	if event.ID == "" {
		event.ID = fmt.Sprintf("ev-%d", s.cursor)
	}
	if event.Kind == "" {
		event.Kind = EventMessage
	}
	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	event.Cursor = s.cursor
	replaced := false
	for i := range s.timeline {
		if s.timeline[i].ID == event.ID {
			s.timeline[i] = event
			replaced = true
			break
		}
	}
	if !replaced {
		s.timeline = append(s.timeline, event)
		if len(s.timeline) > 500 {
			s.timeline = append([]Event(nil), s.timeline[len(s.timeline)-500:]...)
		}
	}
	s.stream = append(s.stream, StreamEntry{Cursor: s.cursor, Event: event})
	if len(s.stream) > 4000 {
		s.stream = append([]StreamEntry(nil), s.stream[len(s.stream)-4000:]...)
	}
	s.touchLocked()
	s.mu.Unlock()
	return event
}

// applyDelta turns a decoder delta into emitted events and metadata updates.
func (s *Session) applyDelta(delta Delta, filterUser bool) {
	for _, update := range delta.Updates {
		s.emit(update)
	}
	for _, appendEvent := range delta.Append {
		if filterUser && appendEvent.Kind == EventMessage && appendEvent.Role == "user" {
			continue
		}
		s.emit(appendEvent)
	}
	if delta.ProviderSessionID != "" {
		s.setProviderSessionID(delta.ProviderSessionID)
	}
	if delta.Model != "" {
		s.setModel(delta.Model)
	}
	if delta.Title != "" {
		s.setTitle(delta.Title)
	}
	if delta.HUD != nil {
		s.updateHUD(delta.HUD)
	}
}

func (s *Session) setProviderSessionID(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.providerSessionID == id {
		return
	}
	s.providerSessionID = id
	s.touchLocked()
}

func (s *Session) setModel(model string) {
	if model == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.model == model {
		return
	}
	s.model = model
	s.touchLocked()
}

func (s *Session) setReasoningEffort(effort string) {
	if effort == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reasoningEffort == effort {
		return
	}
	s.reasoningEffort = effort
	s.touchLocked()
}

func (s *Session) setTitle(title string) {
	title = trimSpace(title)
	if title == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.title == title {
		return
	}
	s.title = title
	s.touchLocked()
}

func (s *Session) setStatus(status string) {
	if status == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == status {
		return
	}
	s.status = status
	s.touchLocked()
}

func (s *Session) setCommands(commands []SlashCommand) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slashCommandsEqual(s.commands, commands) {
		return
	}
	s.commands = cloneCommands(commands)
	s.touchLocked()
}

func (s *Session) setError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastError == message {
		return
	}
	s.lastError = message
	s.touchLocked()
}

func (s *Session) setPID(pid int, command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pid == pid && s.command == command {
		return
	}
	s.pid = pid
	s.command = command
	s.touchLocked()
}

func (s *Session) setTmux(session, pane string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tmuxSession == session && s.tmuxPane == pane {
		return
	}
	s.tmuxSession = session
	s.tmuxPane = pane
	s.touchLocked()
}

func (s *Session) setAttached(attached bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attached == attached {
		return
	}
	s.attached = attached
	s.touchLocked()
}

func (s *Session) setBackend(backend Backend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backend == backend {
		return
	}
	s.backend = backend
	s.touchLocked()
}

func (s *Session) configSnapshot() DriverConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.driverConfigLocked()
}

// patchConfig applies a PATCH /config request and returns the previous model
// and effort so the driver can emit live protocol updates.
func (s *Session) patchConfig(patch ConfigPatch) (DriverConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleted || s.closed {
		return DriverConfig{}, NewError(404, "session not found")
	}
	previous := s.driverConfigLocked()
	changed := false
	if patch.Title != nil {
		title := trimSpace(*patch.Title)
		if title != "" && title != s.title {
			s.title = title
			changed = true
		}
	}
	if patch.ClearModel {
		if s.model != "" {
			s.model = ""
			changed = true
		}
	} else if patch.Model != nil {
		model := trimSpace(*patch.Model)
		if model != "" && model != s.model {
			s.model = model
			changed = true
		}
	}
	if patch.ClearEffort {
		if s.reasoningEffort != "" {
			s.reasoningEffort = ""
			changed = true
		}
	} else if patch.ReasoningEffort != nil {
		effort := trimSpace(*patch.ReasoningEffort)
		if effort != "" && effort != s.reasoningEffort {
			s.reasoningEffort = effort
			changed = true
		}
	}
	if patch.PermissionMode != nil {
		mode := trimSpace(*patch.PermissionMode)
		if mode != "" {
			if !validPermissionMode(mode) {
				return previous, NewError(400, "invalid permission mode %q", mode)
			}
			if mode != s.permissionMode {
				s.permissionMode = mode
				changed = true
			}
		}
	}
	if changed {
		s.touchLocked()
	}
	return previous, nil
}

func validPermissionMode(mode string) bool {
	switch mode {
	case "standard", "acceptEdits", "plan", "fullAccess":
		return true
	}
	return false
}

func (s *Session) viewLocked(includeCommands bool) SessionView {
	view := SessionView{
		ID: s.id, Agent: s.agentID, Title: s.title, Cwd: s.cwd,
		Status: s.status, Backend: string(s.backend), Model: s.model,
		ReasoningEffort: s.reasoningEffort, PermissionMode: s.permissionMode,
		ProviderSessionID: s.providerSessionID,
		TmuxSession:       s.tmuxSession, TmuxPane: s.tmuxPane,
		Command: s.command, PID: s.pid, Attached: s.attached,
		Managed: s.managed, SupportsImages: s.supportsImages,
		HUD:    s.hudViewLocked(),
		Cursor: s.cursor, CreatedAt: formatTime(s.createdAt),
		UpdatedAt: formatTime(s.updatedAt), Error: s.lastError,
	}
	if includeCommands {
		view.Commands = cloneCommands(s.commands)
	}
	return view
}

// View returns a snapshot of the session.
func (s *Session) View() SessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(true)
}

func (s *Session) viewNoCommands() SessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(false)
}

func (s *Session) isDeleted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleted || s.closed
}

// Page serves GET /sessions/:id/events. It returns buffered entries after
// since, or waits up to wait for a change (including metadata/command changes).
func (s *Session) Page(ctx context.Context, since uint64, wait time.Duration) (EventPage, error) {
	if wait < 0 {
		wait = 0
	}
	const maxWait = 30 * time.Second
	if wait > maxWait {
		wait = maxWait
	}
	deadline := time.Now().Add(wait)
	for {
		s.mu.Lock()
		if s.deleted {
			s.mu.Unlock()
			return EventPage{}, NewError(404, "session not found")
		}
		start := sort.Search(len(s.stream), func(i int) bool {
			return s.stream[i].Cursor > since
		})
		if start < len(s.stream) {
			const maxEvents = 500
			end := len(s.stream)
			if end-start > maxEvents {
				end = start + maxEvents
			}
			events := make([]Event, 0, end-start)
			for _, entry := range s.stream[start:end] {
				events = append(events, entry.Event)
			}
			cursor := events[len(events)-1].Cursor
			if cursor < since {
				cursor = since
			}
			page := EventPage{
				Cursor: cursor, Events: events,
				State: s.viewLocked(true), Commands: cloneCommands(s.commands),
			}
			s.mu.Unlock()
			return page, nil
		}
		if wait == 0 {
			page := EventPage{
				Cursor: s.cursor, Events: []Event{},
				State: s.viewLocked(true), Commands: cloneCommands(s.commands),
			}
			s.mu.Unlock()
			return page, nil
		}
		// With no stream entries left after trimming, a stale cursor is
		// caught up to the current one so clients do not spin.
		if since < s.cursor {
			page := EventPage{
				Cursor: s.cursor, Events: []Event{},
				State: s.viewLocked(true), Commands: cloneCommands(s.commands),
			}
			s.mu.Unlock()
			return page, nil
		}
		initialRev := s.revision
		ch := make(chan struct{})
		s.waiters = append(s.waiters, ch)
		s.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			s.mu.Lock()
			page := EventPage{
				Cursor: s.cursor, Events: []Event{},
				State: s.viewLocked(true), Commands: cloneCommands(s.commands),
			}
			s.mu.Unlock()
			return page, nil
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
			s.mu.Lock()
			changed := s.revision != initialRev || s.cursor > since
			deleted := s.deleted
			if deleted {
				s.mu.Unlock()
				return EventPage{}, NewError(404, "session not found")
			}
			if changed && s.cursor == since {
				// Metadata or command change with no new events: return state
				// immediately so the client refreshes its session snapshot.
				page := EventPage{
					Cursor: s.cursor, Events: []Event{},
					State: s.viewLocked(true), Commands: cloneCommands(s.commands),
				}
				s.mu.Unlock()
				return page, nil
			}
			s.mu.Unlock()
			continue
		case <-timer.C:
			s.mu.Lock()
			s.removeWaiterLocked(ch)
			page := EventPage{
				Cursor: s.cursor, Events: []Event{},
				State: s.viewLocked(true), Commands: cloneCommands(s.commands),
			}
			s.mu.Unlock()
			return page, nil
		case <-ctx.Done():
			timer.Stop()
			s.mu.Lock()
			s.removeWaiterLocked(ch)
			s.mu.Unlock()
			return EventPage{}, ctx.Err()
		}
	}
}

// input applies validation and busy rules, emits the user message and routes
// the prompt to the session's driver.
func (s *Session) input(ctx context.Context, req InputRequest) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return NewError(404, "session not found")
	}
	spec := s.spec
	backend := s.backend
	s.mu.Unlock()

	if backend == BackendHook {
		return NewError(400, "hook sessions are read-only")
	}
	text := req.Text
	if trimSpace(text) == "" {
		return NewError(400, "text is required")
	}
	mode := normalizeInputMode(req.Mode)
	if mode == "" {
		return NewError(400, "mode must be prompt, steer, or followUp")
	}
	if backend == BackendTmux && mode != InputPrompt {
		// tmux has no turn boundary; paste behaves like prompt.
		mode = InputPrompt
	}

	driver, err := s.ensureDriverLocked(false)
	if err != nil {
		return err
	}
	busy := driver.Busy()
	switch {
	case busy && mode == InputPrompt:
		return NewError(409, "a turn is already running in this session")
	case busy && mode == InputSteer && !(spec.SupportsSteering && backend == BackendRPC):
		return NewError(409, "this session cannot be steered while running")
	}

	if backend == BackendRPC || backend == BackendStructured {
		s.emit(Event{Kind: EventMessage, Role: "user", Text: text})
		if !busy {
			s.setStatus(StatusRunning)
		}
	} else if backend == BackendTmux && !busy {
		// The terminal snapshot is the source of truth for tmux output; keep
		// status inference moving while the turn is active.
		s.setStatus(StatusRunning)
	}

	if err := driver.Send(ctx, InputRequest{Text: text, Submit: req.Submit, Mode: mode}); err != nil {
		if !busy {
			s.setStatus(StatusIdle)
		}
		return err
	}
	return nil
}

func normalizeInputMode(raw string) string {
	switch trimSpace(raw) {
	case "", "prompt":
		return InputPrompt
	case "steer":
		return InputSteer
	case "followUp", "follow_up", "follow-up", "followup":
		return InputFollowUp
	}
	return ""
}

// ensureDriver creates (and for tmux starts) the backend driver. startNew is
// true for sessions created by this manager; loaded sessions attach lazily.
func (s *Session) ensureDriver(startNew bool) (Driver, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.ensureDriverLocked(startNew)
}

func (s *Session) ensureDriverLocked(startNew bool) (Driver, error) {
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return nil, NewError(404, "session not found")
	}
	if s.driver != nil {
		driver := s.driver
		s.mu.Unlock()
		return driver, nil
	}
	spec := s.spec
	backend := s.backend
	cfg := s.driverConfigLocked()
	cwd := s.cwd
	id := s.id
	s.mu.Unlock()

	_ = cfg
	var driver Driver
	switch backend {
	case BackendRPC:
		driver = newRPCDriver(s, s.mgr, spec)
	case BackendStructured:
		driver = newStructuredDriver(s, s.mgr, spec)
	case BackendACP:
		driver = newACPDriver(s, s.mgr, spec)
	case BackendPTY:
		driver = newPTYDriver(s, s.mgr, spec)
	case BackendTmux:
		driver = newTmuxDriver(s, s.mgr, spec, startNew)
	default:
		return nil, NewError(400, "session has no interactive backend")
	}
	if err := driver.Start(context.Background()); err != nil {
		driver.Close(true)
		return nil, err
	}
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		driver.Close(true)
		return nil, NewError(404, "session not found")
	}
	if s.driver != nil {
		existing := s.driver
		s.mu.Unlock()
		driver.Close(false)
		return existing, nil
	}
	s.driver = driver
	s.mu.Unlock()
	_ = id
	_ = cwd
	return driver, nil
}

// Abort stops the current turn (or sends C-c to a tmux session).
func (s *Session) abort(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return NewError(404, "session not found")
	}
	driver := s.driver
	backend := s.backend
	s.mu.Unlock()
	if backend == BackendHook {
		return nil
	}
	if driver == nil {
		resolved, err := s.ensureDriverLocked(false)
		if err != nil {
			return err
		}
		driver = resolved
	}
	if driver == nil {
		return nil
	}
	return driver.Abort(ctx)
}

// sendKeys validates the whitelisted key deck and routes it. C-c/Escape
// aborts structured/RPC turns; tmux receives the literal keys.
func (s *Session) sendKeys(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		if !allowedAgentKeys[key] {
			return NewError(400, "key %q is not allowed", key)
		}
	}
	s.mu.Lock()
	backend := s.backend
	s.mu.Unlock()
	if backend == BackendRPC || backend == BackendStructured {
		for _, key := range keys {
			if key == "C-c" || key == "Escape" {
				return s.abort(ctx)
			}
		}
		return nil
	}
	if backend == BackendTmux {
		driver, err := s.ensureDriver(false)
		if err != nil {
			return err
		}
		tmux, ok := driver.(*tmuxDriver)
		if !ok {
			return NewError(400, "session is not attached to tmux")
		}
		return tmux.sendKeys(ctx, keys)
	}
	return NewError(400, "session is not interactive")
}

// configure applies PATCH /config to metadata and live driver state.
func (s *Session) configure(patch ConfigPatch) (SessionView, error) {
	previous, err := s.patchConfig(patch)
	if err != nil {
		return SessionView{}, err
	}
	next := s.configSnapshot()
	changed := previous.Model != next.Model || previous.ReasoningEffort != next.ReasoningEffort ||
		previous.PermissionMode != next.PermissionMode
	if changed {
		s.mu.Lock()
		driver := s.driver
		s.mu.Unlock()
		if driver != nil {
			_ = driver.Configure(next)
		}
	}
	return s.View(), nil
}

// close releases the driver and timers. kill also terminates backing tmux
// sessions; shutdown keeps tmux panes alive so the next daemon can attach.
func (s *Session) close(kill bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.stopPersistTimerLocked()
	driver := s.driver
	s.driver = nil
	s.notifyLocked()
	s.mu.Unlock()
	if driver != nil {
		driver.Close(kill)
	}
}

func (s *Session) markDeleted() {
	s.mu.Lock()
	s.deleted = true
	s.closed = true
	s.stopPersistTimerLocked()
	driver := s.driver
	s.driver = nil
	s.notifyLocked()
	s.mu.Unlock()
	if driver != nil {
		driver.Close(true)
	}
}

func (s *Session) persistedSnapshot() persistedSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.viewLocked(true)
	events := make([]Event, len(s.timeline))
	copy(events, s.timeline)
	stream := make([]StreamEntry, len(s.stream))
	copy(stream, s.stream)
	return persistedSession{
		View: view, Events: events, Stream: stream,
		Commands: cloneCommands(s.commands),
	}
}

func (s *Session) persistNow() {
	if s.mgr == nil || s.mgr.historyDir() == "" {
		return
	}
	snap := s.persistedSnapshot()
	s.mgr.writePersisted(snap)
}

func sessionFromPersisted(mgr *Manager, snap persistedSession, spec AgentSpec) *Session {
	view := snap.View
	createdAt, _ := time.Parse(time.RFC3339Nano, view.CreatedAt)
	updatedAt, _ := time.Parse(time.RFC3339Nano, view.UpdatedAt)
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	status := view.Status
	if status == StatusRunning {
		// A turn cannot survive the daemon process; report idle so it can be
		// resumed with the saved provider session id.
		status = StatusIdle
	}
	backend := Backend(view.Backend)
	if backend == "" {
		backend = spec.DefaultBackend
		if backend == "" {
			backend = BackendHook
		}
	}
	session := &Session{
		mgr: mgr, spec: spec, id: view.ID,
		agentID: firstNonEmpty(view.Agent, spec.ID), title: view.Title,
		cwd: view.Cwd, status: status, backend: backend,
		model: view.Model, reasoningEffort: view.ReasoningEffort,
		permissionMode:    firstNonEmpty(view.PermissionMode, "standard"),
		providerSessionID: view.ProviderSessionID,
		tmuxSession:       view.TmuxSession, tmuxPane: view.TmuxPane,
		command: view.Command, pid: 0, attached: view.Attached,
		managed: true, supportsImages: view.SupportsImages || spec.SupportsImages,
		lastError: view.Error, createdAt: createdAt, updatedAt: updatedAt,
		cursor: view.Cursor, revision: 0,
		timeline: append([]Event(nil), snap.Events...),
		stream:   append([]StreamEntry(nil), snap.Stream...),
		commands: cloneCommands(snap.Commands),
	}
	if len(session.commands) == 0 && len(view.Commands) > 0 {
		session.commands = cloneCommands(view.Commands)
	}
	if len(session.stream) == 0 && len(session.timeline) > 0 {
		var cursor uint64
		for _, event := range session.timeline {
			cursor++
			event.Cursor = cursor
			session.stream = append(session.stream, StreamEntry{Cursor: cursor, Event: event})
		}
		if cursor > session.cursor {
			session.cursor = cursor
		}
	}
	// Recompute the maximum cursor from stream entries so long-poll resume
	// works even if the saved view cursor lags behind a collapsed update.
	for _, entry := range session.stream {
		if entry.Cursor > session.cursor {
			session.cursor = entry.Cursor
		}
	}
	for i := range session.timeline {
		session.timeline[i].Cursor = 0
	}
	if hud := view.HUD; hud != nil {
		if hud.ContextUsed != nil {
			value := *hud.ContextUsed
			session.hudUsed = &value
		}
		if hud.ContextWindow != nil {
			value := *hud.ContextWindow
			session.hudWindow = &value
		}
		if hud.QueuedMessages != nil {
			value := *hud.QueuedMessages
			session.hudQueued = &value
		}
		if hud.TokensPerSecond != nil {
			value := *hud.TokensPerSecond
			session.hudTPS = &value
		}
		session.hudTodos = cloneTodoItems(hud.Todos)
	}
	if len(session.timeline) > 500 {
		session.timeline = append([]Event(nil), session.timeline[len(session.timeline)-500:]...)
	}
	if len(session.stream) > 4000 {
		session.stream = append([]StreamEntry(nil), session.stream[len(session.stream)-4000:]...)
	}
	return session
}

func slashCommandsEqual(a, b []SlashCommand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Description != b[i].Description ||
			a[i].Source != b[i].Source || !stringSlicesEqual(a[i].Aliases, b[i].Aliases) {
			return false
		}
	}
	return true
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func cloneCommands(commands []SlashCommand) []SlashCommand {
	if len(commands) == 0 {
		return nil
	}
	out := make([]SlashCommand, len(commands))
	for i, command := range commands {
		out[i] = command
		if len(command.Aliases) > 0 {
			out[i].Aliases = append([]string(nil), command.Aliases...)
		}
	}
	return out
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

var allowedAgentKeys = map[string]bool{
	"Enter": true, "Escape": true, "Tab": true, "BTab": true,
	"Space": true, "BSpace": true, "C-c": true, "C-d": true, "C-z": true,
	"C-l": true, "C-a": true, "C-e": true, "C-u": true,
	"Up": true, "Down": true, "Left": true, "Right": true,
	"PageUp": true, "PageDown": true, "Home": true, "End": true,
}

// parsePersistedFile reads one history JSON file.
func parsePersistedFile(path string) (persistedSession, error) {
	var snap persistedSession
	data, err := os.ReadFile(path)
	if err != nil {
		return snap, err
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return snap, fmt.Errorf("decode %s: %w", filepath.Base(path), err)
	}
	if snap.View.ID == "" {
		return snap, errors.New("persisted session has no id")
	}
	return snap, nil
}

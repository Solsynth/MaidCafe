package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

const (
	envStartMarker = "__MAIDCAFE_AGENT_ENV_START__"
	envEndMarker   = "__MAIDCAFE_AGENT_ENV_END__"
)

// Manager owns every agent session, their persistence and the host's
// capability catalog. It is safe for concurrent HTTP use.
type Manager struct {
	logger *slog.Logger

	cfgMu sync.RWMutex
	cfg   config.AgentConfig

	historyPath string

	mu       sync.RWMutex
	sessions map[string]*Session

	envOnce sync.Once
	envVars []string
	envPath string

	healthMu      sync.Mutex
	healthCache   *Health
	healthExpires time.Time

	persistMu   sync.Mutex
	historyWarn sync.Once

	capMu    sync.Mutex
	capCache map[string]capabilityCacheEntry
}

// NewManager constructs the agent manager and loads any persisted sessions.
// Persistence failures are logged but never prevent the daemon from starting;
// the module keeps working in memory.
func NewManager(cfg config.AgentConfig, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	manager := &Manager{
		logger:      logger,
		cfg:         cfg,
		historyPath: trimSpace(cfg.HistoryDir),
		sessions:    make(map[string]*Session),
	}
	if manager.historyPath != "" {
		manager.loadPersisted()
	}
	return manager
}

// UpdatePolicy swaps the reloadable policy slice (allowed agents, user,
// default cwd, session cap, capture interval). HistoryDir remains
// restart-required, matching the other on-disk stores.
func (m *Manager) UpdatePolicy(cfg config.AgentConfig) {
	m.cfgMu.Lock()
	m.cfg = cfg
	m.cfgMu.Unlock()
	m.healthMu.Lock()
	m.healthCache = nil
	m.healthMu.Unlock()
	m.capMu.Lock()
	m.capCache = nil
	m.capMu.Unlock()
}

func (m *Manager) policy() config.AgentConfig {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

func (m *Manager) historyDir() string { return m.historyPath }

func (m *Manager) maxSessions() int {
	cap := m.policy().MaxSessions
	if cap <= 0 {
		return config.AgentDefaultMaxSessions
	}
	return cap
}

func (m *Manager) captureInterval() time.Duration {
	interval := m.policy().CaptureInterval
	if interval <= 0 {
		return config.AgentDefaultCapture
	}
	return interval
}

func (m *Manager) allowedAgent(id string) bool {
	policy := m.policy()
	if len(policy.AllowedAgents) == 0 {
		return true
	}
	for _, raw := range policy.AllowedAgents {
		if strings.EqualFold(strings.TrimSpace(raw), id) {
			return true
		}
	}
	return false
}

func (m *Manager) ensureEnv() {
	m.envOnce.Do(func() {
		procEnv := os.Environ()
		loginEnv := probeLoginShellEnv()
		merged := make(map[string]string, len(procEnv)+len(loginEnv))
		for key, value := range loginEnv {
			merged[key] = value
		}
		for _, kv := range procEnv {
			if idx := strings.IndexByte(kv, '='); idx > 0 {
				merged[kv[:idx]] = kv[idx+1:]
			}
		}
		// Process PATH first keeps an explicitly configured/test PATH intact,
		// while appending the login PATH makes Homebrew and user shims visible
		// to a launchd/systemd daemon with a minimal inherited PATH.
		procPath := os.Getenv("PATH")
		loginPath := loginEnv["PATH"]
		merged["PATH"] = joinSearchPaths(procPath, loginPath)
		keys := make([]string, 0, len(merged))
		for key := range merged {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		vars := make([]string, 0, len(keys))
		for _, key := range keys {
			vars = append(vars, key+"="+merged[key])
		}
		m.envVars = vars
		m.envPath = merged["PATH"]
	})
}

func (m *Manager) envList() []string {
	m.ensureEnv()
	return m.envVars
}

func (m *Manager) pathEnv() string {
	m.ensureEnv()
	return m.envPath
}

func probeLoginShellEnv() map[string]string {
	shell := trimSpace(os.Getenv("SHELL"))
	if shell == "" {
		shell = "/bin/sh"
	}
	script := fmt.Sprintf(
		"_dump='printf \"%s\\n\"; env; printf \"%s\\n\"'; "+
			"_out=$(%s -ilc \"$_dump\" </dev/null 2>/dev/null || true); "+
			"case \"$_out\" in *%s*) printf \"%%s\\n\" \"$_out\" ;; "+
			"*) %s -lc \"$_dump\" </dev/null 2>/dev/null || true ;; esac",
		envStartMarker, envEndMarker, quoteShell(shell), envStartMarker, quoteShell(shell),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil && stdout.Len() == 0 {
		return nil
	}
	return parseEnvBlock(stdout.String())
}

func parseEnvBlock(output string) map[string]string {
	start := strings.LastIndex(output, envStartMarker)
	if start < 0 {
		return nil
	}
	bodyStart := start + len(envStartMarker)
	end := strings.Index(output[bodyStart:], envEndMarker)
	if end < 0 {
		return nil
	}
	body := output[bodyStart : bodyStart+end]
	env := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		if key == "" || strings.ContainsAny(key, " \t") {
			continue
		}
		env[key] = line[idx+1:]
	}
	return env
}

func joinSearchPaths(paths ...string) string {
	seen := map[string]bool{}
	var parts []string
	for _, raw := range paths {
		for _, part := range filepath.SplitList(raw) {
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func quoteShell(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func trimSpace(value string) string { return strings.TrimSpace(value) }

// shellQuote is the standard single-quote shell escaping helper.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func lookPathIn(name, pathEnv string) string {
	if strings.ContainsRune(name, os.PathSeparator) || strings.ContainsRune(name, '/') {
		if isExecutableFile(name) {
			return name
		}
		return ""
	}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = []string{".exe", ".cmd", ".bat", ".com", ""}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			candidate := filepath.Join(dir, name+ext)
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

func userBinPaths(username string) string {
	var dirs []string
	if username != "" {
		if u, err := user.Lookup(username); err == nil && trimSpace(u.HomeDir) != "" {
			home := u.HomeDir
			dirs = append(dirs,
				filepath.Join(home, ".local", "bin"),
				filepath.Join(home, ".bun", "bin"),
				filepath.Join(home, ".cargo", "bin"),
				filepath.Join(home, ".npm-global", "bin"),
				filepath.Join(home, "bin"),
				filepath.Join(home, "go", "bin"),
			)
		}
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	return joinSearchPaths(dirs...)
}

func userLoginShell(username string) string {
	if username != "" {
		if data, err := os.ReadFile("/etc/passwd"); err == nil {
			prefix := username + ":"
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(line, prefix) {
					continue
				}
				fields := strings.Split(line, ":")
				if len(fields) >= 7 {
					shell := trimSpace(fields[6])
					if shell != "" && !strings.HasSuffix(shell, "nologin") && !strings.HasSuffix(shell, "/false") {
						return shell
					}
				}
				break
			}
		}
	}
	if shell := trimSpace(os.Getenv("SHELL")); shell != "" {
		return shell
	}
	return "/bin/sh"
}

func (m *Manager) pathEnvForUser(username string) string {
	if username == "" {
		return m.pathEnv()
	}
	return joinSearchPaths(userBinPaths(username), m.pathEnv())
}

// resolveBinary locates one of the agent's executables on this host.
func (m *Manager) resolveBinary(spec AgentSpec) (string, error) {
	policy := m.policy()
	var userErr error
	if policy.User != "" {
		binary, err := m.resolveBinaryAsUser(spec, policy.User)
		if err == nil {
			return binary, nil
		}
		userErr = err
	}
	pathEnv := m.pathEnvForUser(policy.User)
	for _, candidate := range spec.Binaries {
		if binary := lookPathIn(candidate, pathEnv); binary != "" {
			return binary, nil
		}
	}
	if policy.User != "" {
		if userErr != nil && userErr.Error() != "not found" {
			return "", fmt.Errorf("none of %s is installed for user %s (%v)", strings.Join(spec.Binaries, ", "), policy.User, userErr)
		}
		return "", fmt.Errorf("none of %s is installed for user %s", strings.Join(spec.Binaries, ", "), policy.User)
	}
	return "", fmt.Errorf("none of %s is installed on this host", strings.Join(spec.Binaries, ", "))
}

func (m *Manager) resolveBinaryAsUser(spec AgentSpec, username string) (string, error) {
	shell := userLoginShell(username)
	extraPath := userBinPaths(username)
	var lastStderr string
	probes := [][2]string{
		{"/bin/sh", "-c"},
		{shell, "-lc"},
		{shell, "-ilc"},
	}
	for _, candidate := range spec.Binaries {
		script := fmt.Sprintf(
			"export PATH=%s:\"$PATH\"; command -v %s",
			shellQuote(extraPath),
			shellQuote(candidate),
		)
		for _, probe := range probes {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", username, probe[0], probe[1], script)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			cancel()
			if err != nil {
				if msg := trimSpace(stderr.String()); msg != "" {
					lastStderr = msg
				}
				continue
			}
			for _, line := range strings.Split(stdout.String(), "\n") {
				line = trimSpace(line)
				if line != "" && strings.HasPrefix(line, "/") {
					return line, nil
				}
			}
		}
	}
	if lastStderr != "" {
		return "", fmt.Errorf("sudo: %s", lastStderr)
	}
	return "", fmt.Errorf("not found")
}

// command builds an exec.Cmd for an agent process with the session's working
// directory, environment and optional sudo user wrapper.
func (m *Manager) command(binary string, args []string, cwd string) *exec.Cmd {
	policy := m.policy()
	var cmd *exec.Cmd
	if policy.User != "" {
		wrapped := []string{"-n", "-H", "-u", policy.User}
		extra := ""
		if filepath.IsAbs(binary) {
			extra = filepath.Dir(binary)
		}
		if path := joinSearchPaths(extra, m.pathEnvForUser(policy.User)); path != "" {
			wrapped = append(wrapped, "PATH="+path)
		}
		wrapped = append(wrapped, binary)
		wrapped = append(wrapped, args...)
		cmd = exec.Command("sudo", wrapped...)
	} else {
		cmd = exec.Command(binary, args...)
		cmd.Env = m.envList()
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	return cmd
}

// tmuxCommand builds a tmux client command for the policy account.
func (m *Manager) tmuxCommand(args ...string) (*exec.Cmd, error) {
	policy := m.policy()
	binary := lookPathIn("tmux", m.pathEnv())
	if binary == "" {
		if policy.User != "" {
			if resolved, err := m.resolveBinaryAsUser(AgentSpec{Binaries: []string{"tmux"}}, policy.User); err == nil {
				binary = resolved
			}
		}
	}
	if binary == "" {
		return nil, NewError(501, "tmux is not installed on this host")
	}
	if policy.User != "" {
		wrapped := []string{"-H", "-u", policy.User, binary}
		wrapped = append(wrapped, args...)
		return exec.Command("sudo", wrapped...), nil
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = m.envList()
	return cmd, nil
}

func (m *Manager) tmuxInstalled() bool {
	if lookPathIn("tmux", m.pathEnv()) != "" {
		return true
	}
	if m.policy().User != "" {
		if _, err := m.resolveBinaryAsUser(AgentSpec{Binaries: []string{"tmux"}}, m.policy().User); err == nil {
			return true
		}
	}
	return false
}

// Health reports module availability and the per-agent catalog. Results are
// cached briefly so periodic client scans do not spawn a lookup storm.
func (m *Manager) Health() Health {
	m.healthMu.Lock()
	if m.healthCache != nil && time.Now().Before(m.healthExpires) {
		cached := *m.healthCache
		m.healthMu.Unlock()
		return cached
	}
	m.healthMu.Unlock()

	agents := make([]AgentHealth, 0, len(Catalog))
	for _, spec := range Catalog {
		entry := AgentHealth{AgentSpec: spec}
		if binary, err := m.resolveBinary(spec); err != nil {
			entry.Error = err.Error()
		} else {
			entry.Available = true
			entry.Binary = binary
		}
		agents = append(agents, entry)
	}
	health := Health{
		OK: true, Version: ModuleVersion, Tmux: m.tmuxInstalled(),
		Backends: []string{
			string(BackendRPC), string(BackendStructured), string(BackendACP),
			string(BackendPTY), string(BackendTmux), string(BackendHook),
		},
		Agents: agents,
	}
	m.healthMu.Lock()
	m.healthCache = &health
	m.healthExpires = time.Now().Add(5 * time.Second)
	m.healthMu.Unlock()
	return health
}

// Start creates a managed session. Working directory and binaries are
// validated before the session is registered.
func (m *Manager) Start(ctx context.Context, req StartRequest) (SessionView, error) {
	policy := m.policy()
	if !policy.Enabled {
		return SessionView{}, NewError(403, "agent module disabled")
	}
	agentID := strings.ToLower(trimSpace(req.Agent))
	if agentID == "" {
		return SessionView{}, NewError(400, "agent is required")
	}
	spec, ok := Spec(agentID)
	if !ok {
		requested := strings.ToLower(trimSpace(req.Backend))
		if requested != string(BackendPTY) && requested != string(BackendTmux) {
			return SessionView{}, NewError(400, "unknown agent %q", req.Agent)
		}
		if !validSessionID(agentID) {
			return SessionView{}, NewError(400, "agent id must match [A-Za-z0-9][A-Za-z0-9_-]{0,127}")
		}
		spec = AgentSpec{
			ID: agentID, Name: agentID, Binaries: []string{agentID},
			Backends: []Backend{BackendPTY, BackendTmux}, DefaultBackend: BackendPTY,
			SupportsImages: true,
		}
	}
	if !m.allowedAgent(agentID) {
		return SessionView{}, NewError(403, "agent %q is not allowed by daemon.agent.allowedAgents", agentID)
	}
	backend, err := resolveBackend(spec, req.Backend)
	if err != nil {
		return SessionView{}, err
	}
	cwd, err := m.resolveCwd(req.Cwd, req.CreateDirectoryIfMissing)
	if err != nil {
		return SessionView{}, err
	}
	if _, err := m.resolveBinary(spec); err != nil {
		return SessionView{}, NewError(400, "%s", err.Error())
	}
	if backend == BackendTmux && !m.tmuxInstalled() {
		return SessionView{}, NewError(501, "tmux is not installed on this host")
	}
	permission := trimSpace(req.PermissionMode)
	if permission == "" {
		permission = "standard"
	}
	if !validPermissionMode(permission) {
		return SessionView{}, NewError(400, "invalid permission mode %q", req.PermissionMode)
	}
	var wt worktreeInfo
	if req.CreateWorktree {
		wt, err = m.createWorktree(ctx, cwd, req.WorktreeBranch, req.WorktreeBase)
		if err != nil {
			return SessionView{}, err
		}
		cwd = wt.Path
	}
	title := trimSpace(req.Title)
	if title == "" {
		if wt.Branch != "" {
			title = spec.Name + " · " + wt.Branch
		} else {
			title = spec.Name + " · " + baseName(cwd)
		}
	}
	model := trimSpace(req.Model)
	if model == "default" {
		model = ""
	}
	effort := trimSpace(req.ReasoningEffort)

	m.mu.Lock()
	activeCount := 0
	for _, existing := range m.sessions {
		if !existing.isArchived() && !existing.isDeleted() {
			activeCount++
		}
	}
	if activeCount >= m.maxSessions() {
		m.mu.Unlock()
		if wt.Path != "" {
			m.removeWorktree(context.Background(), wt.MainRepoRoot, wt.Path)
		}
		return SessionView{}, NewError(429, "too many agent sessions (max %d)", m.maxSessions())
	}
	id := newSessionID()
	session := newSession(m, spec, id, title, cwd, backend)
	session.model = model
	session.reasoningEffort = effort
	session.permissionMode = permission
	session.systemPrompt = trimSpace(req.SystemPrompt)
	if len(req.Labels) > 0 {
		session.labels = make(map[string]string, len(req.Labels))
		for k, v := range req.Labels {
			key := trimSpace(k)
			val := trimSpace(v)
			if key != "" && val != "" {
				session.labels[key] = val
			}
		}
	}
	if wt.Path != "" {
		session.worktreeBranch = wt.Branch
		session.mainRepoRoot = wt.MainRepoRoot
		session.ownedWorktree = true
	}
	if backend == BackendTmux {
		session.tmuxSession = "maidagent-" + spec.ID + "-" + id[:8]
		session.command = spec.Name
	}
	m.sessions[id] = session
	m.mu.Unlock()

	if _, err := session.ensureDriver(true); err != nil {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		if wt.Path != "" {
			m.removeWorktree(context.Background(), wt.MainRepoRoot, wt.Path)
		}
		return SessionView{}, err
	}
	session.persistNow()
	return session.View(), nil
}

func resolveBackend(spec AgentSpec, raw string) (Backend, error) {
	value := strings.ToLower(trimSpace(raw))
	if value == "" || value == "auto" || value == "default" {
		if spec.DefaultBackend == "" {
			return "", NewError(400, "agent %q has no supported backend", spec.ID)
		}
		return spec.DefaultBackend, nil
	}
	backend := Backend(value)
	for _, supported := range spec.Backends {
		if supported == backend {
			return backend, nil
		}
	}
	return "", NewError(400, "backend %q is not supported for %s (supported: %s)", raw, spec.ID, joinBackends(spec.Backends))
}

func joinBackends(backends []Backend) string {
	values := make([]string, 0, len(backends))
	for _, backend := range backends {
		values = append(values, string(backend))
	}
	return strings.Join(values, ", ")
}

func isScratchpadDir(cwd string) bool {
	clean := filepath.Clean(cwd)
	return strings.HasPrefix(clean, "/tmp/maidagent-") && !strings.Contains(clean[len("/tmp/"):], string(os.PathSeparator))
}

func (m *Manager) ensureDir(cwd string) error {
	policy := m.policy()
	if policy.User != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", policy.User, "mkdir", "-p", cwd)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if msg := trimSpace(stderr.String()); msg != "" {
				return fmt.Errorf("%s", msg)
			}
			return err
		}
		return nil
	}
	return os.MkdirAll(cwd, 0o755)
}

func (m *Manager) resolveCwd(raw string, createIfMissing bool) (string, error) {
	policy := m.policy()
	cwd := trimSpace(raw)
	if cwd == "" {
		cwd = trimSpace(policy.Cwd)
	}
	home := homeDirFor(policy.User)
	if cwd == "" {
		cwd = home
	}
	if cwd == "" {
		return "", NewError(400, "cwd is required")
	}
	if cwd == "~" && home != "" {
		cwd = home
	} else if strings.HasPrefix(cwd, "~/") && home != "" {
		cwd = filepath.Join(home, cwd[2:])
	}
	if !filepath.IsAbs(cwd) {
		return "", NewError(400, "cwd must be an absolute path")
	}
	cwd = filepath.Clean(cwd)
	info, err := os.Stat(cwd)
	if err != nil {
		if os.IsNotExist(err) && (createIfMissing || isScratchpadDir(cwd)) {
			if mkErr := m.ensureDir(cwd); mkErr != nil {
				return "", NewError(400, "could not create working directory %q: %v", cwd, mkErr)
			}
			return cwd, nil
		}
		return "", NewError(400, "working directory %q does not exist", cwd)
	}
	if !info.IsDir() {
		return "", NewError(400, "working directory %q is not a directory", cwd)
	}
	return cwd, nil
}

func homeDirFor(username string) string {
	if username != "" {
		if account, err := user.Lookup(username); err == nil {
			return account.HomeDir
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return ""
}

func baseName(path string) string {
	cleaned := strings.TrimRight(path, "/")
	if cleaned == "" {
		return "/"
	}
	base := filepath.Base(cleaned)
	if base == "." || base == string(filepath.Separator) {
		return cleaned
	}
	return base
}

func newSessionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("s-%d", time.Now().UnixNano())
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

func (m *Manager) session(id string) (*Session, error) {
	m.mu.RLock()
	session := m.sessions[id]
	m.mu.RUnlock()
	if session == nil || session.isDeleted() {
		return nil, NewError(404, "session not found")
	}
	return session, nil
}

// List returns active (non-archived) sessions sorted newest first.
func (m *Manager) List() []SessionView {
	return m.ListFiltered(false)
}

// ListFiltered returns sessions sorted newest first, optionally including
// archived sessions.
func (m *Manager) ListFiltered(includeArchived bool) []SessionView {
	m.mu.RLock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.RUnlock()
	views := make([]SessionView, 0, len(sessions))
	for _, session := range sessions {
		if session.isDeleted() {
			continue
		}
		if !includeArchived && session.isArchived() {
			continue
		}
		views = append(views, session.viewNoCommands())
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].UpdatedAt == views[j].UpdatedAt {
			return views[i].Title < views[j].Title
		}
		return views[i].UpdatedAt > views[j].UpdatedAt
	})
	return views
}

// Archive marks a session as archived and stops its active driver while
// preserving its conversation history on disk.
func (m *Manager) Archive(id string) (SessionView, error) {
	session, err := m.session(id)
	if err != nil {
		return SessionView{}, err
	}
	_ = session.abort(context.Background())
	view := session.setArchived(true)
	session.persistNow()
	return view, nil
}

// Unarchive restores an archived session back to the active list.
func (m *Manager) Unarchive(id string) (SessionView, error) {
	session, err := m.session(id)
	if err != nil {
		return SessionView{}, err
	}
	view := session.setArchived(false)
	session.persistNow()
	return view, nil
}

// AckAttention clears non-blocking attention flags (finished/error) once the
// user has viewed the session.
func (m *Manager) AckAttention(id string) (SessionView, error) {
	session, err := m.session(id)
	if err != nil {
		return SessionView{}, err
	}
	return session.ackAttention(), nil
}

// ClearQueue drops any buffered follow-up prompts waiting behind an active turn.
func (m *Manager) ClearQueue(id string) error {
	session, err := m.session(id)
	if err != nil {
		return err
	}
	return session.clearQueue()
}

// Get returns one session snapshot with its command catalog.
func (m *Manager) Get(id string) (SessionView, error) {
	session, err := m.session(id)
	if err != nil {
		return SessionView{}, err
	}
	return session.View(), nil
}

// Events serves the session's event long-poll.
func (m *Manager) Events(ctx context.Context, id string, since uint64, wait time.Duration) (EventPage, error) {
	session, err := m.session(id)
	if err != nil {
		return EventPage{}, err
	}
	return session.Page(ctx, since, wait)
}

// Input routes a prompt/steer/followUp to a session.
func (m *Manager) Input(ctx context.Context, id string, req InputRequest) error {
	session, err := m.session(id)
	if err != nil {
		return err
	}
	return session.input(ctx, req)
}

// Abort interrupts the active turn.
func (m *Manager) Abort(ctx context.Context, id string) error {
	session, err := m.session(id)
	if err != nil {
		return err
	}
	return session.abort(ctx)
}

// Keys sends whitelisted keys or maps C-c/Escape to abort.
func (m *Manager) Keys(ctx context.Context, id string, keys []string) error {
	session, err := m.session(id)
	if err != nil {
		return err
	}
	return session.sendKeys(ctx, keys)
}

// Configure patches model, effort, permission mode or title.
func (m *Manager) Configure(id string, patch ConfigPatch) (SessionView, error) {
	session, err := m.session(id)
	if err != nil {
		return SessionView{}, err
	}
	return session.configure(patch)
}

// Commands returns the latest slash-command catalog for a session.
func (m *Manager) Commands(id string) ([]SlashCommand, error) {
	session, err := m.session(id)
	if err != nil {
		return nil, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return cloneCommands(session.commands), nil
}

// Delete closes a session, terminating its process/tmux session, cleaning up
// any daemon-owned git worktree, and removing its persisted history.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	session := m.sessions[id]
	if session != nil {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if session == nil {
		return NewError(404, "session not found")
	}
	session.mu.Lock()
	ownedWorktree := session.ownedWorktree
	mainRoot := session.mainRepoRoot
	wtPath := session.cwd
	session.mu.Unlock()

	session.markDeleted()
	if ownedWorktree && mainRoot != "" && wtPath != "" {
		m.removeWorktree(context.Background(), mainRoot, wtPath)
	}
	if m.historyPath != "" {
		_ = os.Remove(filepath.Join(m.historyPath, id+".json"))
	}
	return nil
}

// Hooks creates a hook session or appends a structured event to an existing
// session (by id or tmux session name).
func (m *Manager) Hooks(req HookRequest) (SessionView, Event, error) {
	policy := m.policy()
	if !policy.Enabled {
		return SessionView{}, Event{}, NewError(403, "agent module disabled")
	}
	lookup := trimSpace(req.SessionID)
	if lookup == "" {
		lookup = trimSpace(req.ID)
	}
	var session *Session
	if lookup != "" {
		m.mu.RLock()
		if found := m.sessions[lookup]; found != nil && !found.isDeleted() {
			session = found
		} else {
			for _, candidate := range m.sessions {
				if candidate.isDeleted() {
					continue
				}
				candidate.mu.Lock()
				tmuxSession := candidate.tmuxSession
				candidate.mu.Unlock()
				if tmuxSession != "" && tmuxSession == lookup {
					session = candidate
					break
				}
			}
		}
		m.mu.RUnlock()
	}
	if session == nil {
		id := lookup
		if id == "" {
			id = newSessionID()
		}
		if !validSessionID(id) {
			return SessionView{}, Event{}, NewError(400, "session id must match [A-Za-z0-9][A-Za-z0-9_-]{0,127}")
		}
		agentID := strings.ToLower(trimSpace(req.Agent))
		spec, ok := Spec(agentID)
		if !ok {
			if agentID == "" {
				agentID = "unknown"
			}
			spec = AgentSpec{ID: agentID, Name: agentID, DefaultBackend: BackendHook}
		}
		cwd, err := m.resolveCwd(req.Cwd, false)
		if err != nil && trimSpace(req.Cwd) == "" && policy.Cwd == "" {
			cwd = ""
		} else if err != nil {
			return SessionView{}, Event{}, err
		}
		title := trimSpace(req.Title)
		if title == "" {
			title = spec.Name + " · hook"
		}
		session = newSession(m, spec, id, title, cwd, BackendHook)
		if spec.ID == "unknown" {
			session.supportsImages = true
		}
		session.agentID = agentID
		m.mu.Lock()
		if existing := m.sessions[id]; existing != nil && !existing.isDeleted() {
			m.mu.Unlock()
			return SessionView{}, Event{}, NewError(409, "session id already exists")
		}
		if len(m.sessions) >= m.maxSessions() {
			m.mu.Unlock()
			return SessionView{}, Event{}, NewError(429, "too many agent sessions (max %d)", m.maxSessions())
		}
		m.sessions[id] = session
		m.mu.Unlock()
	}

	hasEvent := req.Event != nil || req.Kind != "" || req.Role != "" || req.Text != "" ||
		req.EventTitle != "" || len(req.Images) > 0 || req.Streaming ||
		req.ToolCallID != "" || req.ToolName != "" || req.ToolInput != "" ||
		req.ToolOutput != "" || req.ToolStatus != "" || req.DurationMs != nil ||
		req.InputTokens != nil || req.OutputTokens != nil || req.CachedTokens != nil ||
		req.CostUSD != nil || req.Model != "" || req.Status != ""
	event := Event{}
	if req.Event != nil {
		event = *req.Event
	} else if hasEvent {
		event = Event{
			Kind: req.Kind, Role: req.Role, Text: req.Text, Title: req.EventTitle,
			Images: req.Images, Streaming: req.Streaming,
			ToolCallID: req.ToolCallID, ToolName: req.ToolName,
			ToolInput: req.ToolInput, ToolOutput: req.ToolOutput, ToolStatus: req.ToolStatus,
			DurationMs: req.DurationMs, InputTokens: req.InputTokens,
			OutputTokens: req.OutputTokens, CachedTokens: req.CachedTokens,
			CostUSD: req.CostUSD, Model: req.Model,
		}
	}
	if req.HUD != nil {
		session.updateHUD(&hudUpdate{
			ContextUsed: req.HUD.ContextUsed, ContextWindow: req.HUD.ContextWindow,
			TodosSet: true, Todos: req.HUD.Todos,
			QueuedMessages:  req.HUD.QueuedMessages,
			TokensPerSecond: req.HUD.TokensPerSecond,
		})
	}
	if hasEvent {
		if event.Kind == "" {
			event.Kind = EventMessage
		}
		if event.Kind == EventStatus {
			status := normalizeStatus(firstNonEmpty(req.Status, event.Text, event.Title))
			if status != "" {
				session.setStatus(status)
			}
		}
		event = session.emit(event)
	}
	return session.View(), event, nil
}

func normalizeStatus(raw string) string {
	switch strings.ToLower(trimSpace(raw)) {
	case StatusRunning:
		return StatusRunning
	case StatusIdle:
		return StatusIdle
	case StatusWaiting:
		return StatusWaiting
	case StatusExited:
		return StatusExited
	case StatusUnknown:
		return StatusUnknown
	}
	return ""
}

func validSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i, r := range id {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
				return false
			}
			continue
		}
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (m *Manager) loadPersisted() {
	entries, err := os.ReadDir(m.historyPath)
	if err != nil {
		if !os.IsNotExist(err) {
			m.logger.Warn("agent history directory unreadable", "dir", m.historyPath, "error", err)
		}
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(m.historyPath, entry.Name())
		snap, err := parsePersistedFile(path)
		if err != nil {
			m.logger.Warn("skipping unreadable agent session", "path", path, "error", err)
			continue
		}
		if !validSessionID(snap.View.ID) {
			continue
		}
		spec, ok := Spec(snap.View.Agent)
		if !ok {
			spec = AgentSpec{ID: firstNonEmpty(snap.View.Agent, "unknown"), Name: firstNonEmpty(snap.View.Agent, "Agent"), DefaultBackend: BackendHook}
		}
		session := sessionFromPersisted(m, snap, spec)
		if existing := m.sessions[session.id]; existing != nil {
			continue
		}
		m.sessions[session.id] = session
	}
	// Restore tmux drivers when the pane is still alive; dead panes are
	// reported as exited and otherwise stay as history.
	m.mu.RLock()
	loaded := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		loaded = append(loaded, session)
	}
	m.mu.RUnlock()
	for _, session := range loaded {
		if session.backend != BackendTmux || session.tmuxSession == "" || session.status == StatusExited {
			continue
		}
		driver := newTmuxDriver(session, m, session.spec, false)
		if err := driver.Start(context.Background()); err != nil {
			session.setStatus(StatusExited)
			continue
		}
		session.driver = driver
	}
}

func (m *Manager) persistSession(session *Session) {
	if m.historyPath == "" || session == nil {
		return
	}
	m.writePersisted(session.persistedSnapshot())
}

func (m *Manager) writePersisted(snap persistedSession) {
	if m.historyPath == "" || snap.View.ID == "" {
		return
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	if err := os.MkdirAll(m.historyPath, 0o700); err != nil {
		m.warnHistoryOnce(err)
		return
	}
	path := filepath.Join(m.historyPath, snap.View.ID+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		m.warnHistoryOnce(err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		m.warnHistoryOnce(err)
	}
}

func (m *Manager) warnHistoryOnce(err error) {
	m.historyWarn.Do(func() {
		m.logger.Warn("agent history could not be persisted; continuing in memory", "dir", m.historyPath, "error", err)
	})
}

// Close persists every session and terminates daemon-owned processes. tmux
// panes survive so the next daemon start can attach to them.
func (m *Manager) Close() {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.sessions = make(map[string]*Session)
	m.mu.Unlock()
	for _, session := range sessions {
		session.mu.Lock()
		session.stopPersistTimerLocked()
		session.mu.Unlock()
		session.persistNow()
		session.close(false)
	}
}

// SessionByID is a helper for tests and internal callers that need the live
// session object.
func (m *Manager) SessionByID(id string) (*Session, error) { return m.session(id) }

// ParseWaitQuery accepts Go duration strings ("8s", "500ms") and plain
// seconds ("8") for the events wait parameter.
func ParseWaitQuery(raw string) (time.Duration, error) {
	value := trimSpace(raw)
	if value == "" {
		return 0, nil
	}
	if duration, err := time.ParseDuration(value); err == nil {
		if duration < 0 {
			return 0, errors.New("wait must not be negative")
		}
		return duration, nil
	}
	return 0, fmt.Errorf("wait must be a duration such as 8s")
}

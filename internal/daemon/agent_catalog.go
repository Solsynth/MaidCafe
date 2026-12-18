package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

// agentSpec describes one coding agent CLI the module knows how to detect.
// Detection is terminal-first so it works with every TUI agent, including the
// ones that have no structured event protocol: the binary and process tree
// identify the agent, tmux supplies the output and input.
type agentSpec struct {
	ID             string
	Name           string
	Binaries       []string
	ArgHints       []string
	SupportsImages bool
}

var agentCatalog = []agentSpec{
	{ID: "codex", Name: "Codex", Binaries: []string{"codex"}, ArgHints: []string{"@openai/codex"}},
	{ID: "claude", Name: "Claude Code", Binaries: []string{"claude", "claude-code"}, ArgHints: []string{"claude-code", "@anthropic-ai/claude"}},
	{ID: "antigravity", Name: "Antigravity", Binaries: []string{"agy", "antigravity", "antigravity-cli"}, ArgHints: []string{"antigravity", "agy"}},
	{ID: "opencode", Name: "OpenCode", Binaries: []string{"opencode"}, ArgHints: []string{"opencode-ai", "opencode"}},
	{ID: "pi", Name: "Pi", Binaries: []string{"pi", "pi-coding-agent"}, ArgHints: []string{"pi-coding-agent", "@mariozechner/pi"}},
	{ID: "omp", Name: "Oh My Pi", Binaries: []string{"omp", "oh-my-pi"}, ArgHints: []string{"oh-my-pi", "@oh-my-pi", "/omp/"}, SupportsImages: true},
}

// agentCatalogView is the catalog as the API publishes it.
type agentCatalogView struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Binaries       []string `json:"binaries"`
	SupportsImages bool     `json:"supports_images"`
	Allowed        bool     `json:"allowed"`
}

func agentSpecByID(id string) (agentSpec, bool) {
	for _, spec := range agentCatalog {
		if spec.ID == id {
			return spec, true
		}
	}
	return agentSpec{}, false
}

// allowedAgentSpecs resolves the policy's allowlist against the catalog. An
// empty allowlist allows every known agent.
func allowedAgentSpecs(policy config.AgentConfig) []agentSpec {
	if len(policy.AllowedAgents) == 0 {
		return agentCatalog
	}
	allowed := make(map[string]struct{}, len(policy.AllowedAgents))
	for _, id := range policy.AllowedAgents {
		allowed[id] = struct{}{}
	}
	out := make([]agentSpec, 0, len(agentCatalog))
	for _, spec := range agentCatalog {
		if _, ok := allowed[spec.ID]; ok {
			out = append(out, spec)
		}
	}
	return out
}

func agentAllowed(policy config.AgentConfig, id string) bool {
	for _, spec := range allowedAgentSpecs(policy) {
		if spec.ID == id {
			return true
		}
	}
	return false
}

func agentCatalogViews(policy config.AgentConfig) []agentCatalogView {
	allowed := make(map[string]struct{})
	for _, spec := range allowedAgentSpecs(policy) {
		allowed[spec.ID] = struct{}{}
	}
	out := make([]agentCatalogView, 0, len(agentCatalog))
	for _, spec := range agentCatalog {
		_, ok := allowed[spec.ID]
		out = append(out, agentCatalogView{
			ID:             spec.ID,
			Name:           spec.Name,
			Binaries:       append([]string(nil), spec.Binaries...),
			SupportsImages: spec.SupportsImages,
			Allowed:        ok,
		})
	}
	return out
}

func normaliseCommandToken(raw string) string {
	token := strings.TrimSpace(raw)
	token = strings.Trim(token, `"'`)
	if token == "" {
		return ""
	}
	if i := strings.IndexAny(token, " \t"); i >= 0 {
		token = token[:i]
	}
	token = filepath.Base(token)
	token = strings.TrimSuffix(strings.ToLower(token), ".exe")
	return token
}

// detectAgentCommand matches a single executable name or argv token.
func detectAgentCommand(command, args string) (agentSpec, bool) {
	name := normaliseCommandToken(command)
	lowerArgs := strings.ToLower(args)
	for _, spec := range agentCatalog {
		for _, binary := range spec.Binaries {
			if name == binary {
				return spec, true
			}
		}
	}
	for _, spec := range agentCatalog {
		for _, hint := range spec.ArgHints {
			if hint != "" && strings.Contains(lowerArgs, strings.ToLower(hint)) {
				return spec, true
			}
		}
	}
	return agentSpec{}, false
}

var agentTitleWords = map[string]*regexp.Regexp{
	"codex":       regexp.MustCompile(`(?i)\bcodex\b`),
	"claude":      regexp.MustCompile(`(?i)\bclaude\b`),
	"antigravity": regexp.MustCompile(`(?i)\bantigravity\b`),
	"opencode":    regexp.MustCompile(`(?i)\bopencode\b`),
	"pi":          regexp.MustCompile(`(?i)(\bpi\b|pi-coding-agent)`),
	"omp":         regexp.MustCompile(`(?i)(\bomp\b|oh[- ]my[- ]pi)`),
}

func detectAgentTitle(title string) (agentSpec, bool) {
	if strings.TrimSpace(title) == "" {
		return agentSpec{}, false
	}
	// Oh My Pi before Pi: the omp title often also mentions pi.
	for _, id := range []string{"omp", "claude", "codex", "antigravity", "opencode", "pi"} {
		if pattern := agentTitleWords[id]; pattern != nil && pattern.MatchString(title) {
			if spec, ok := agentSpecByID(id); ok {
				return spec, true
			}
		}
	}
	return agentSpec{}, false
}

// agentProc is one row of the host process table.
type agentProc struct {
	PID  int
	PPID int
	Comm string
	Args string
}

var psRowPattern = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\S+)\s*(.*)$`)

func parseAgentProcRows(output string) []agentProc {
	rows := make([]agentProc, 0, 64)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		match := psRowPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		pid, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		ppid, err := strconv.Atoi(match[2])
		if err != nil {
			continue
		}
		rows = append(rows, agentProc{PID: pid, PPID: ppid, Comm: match[3], Args: match[4]})
	}
	return rows
}

func readAgentProcessTable(ctx context.Context) []agentProc {
	cmd := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,comm=,args=")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil
	}
	return parseAgentProcRows(stdout.String())
}

// tmuxPane is one pane row from tmux's list-panes format.
type tmuxPane struct {
	Session        string
	Window         int
	PaneIndex      int
	PaneID         string
	CurrentCommand string
	Path           string
	PID            int
	Active         bool
	Attached       int
	// Dead marks a pane whose command has exited (`pane_dead`); activity is
	// the session's last-output unix time (`session_activity`), 0 when the
	// legacy 10-field format answered.
	Dead     bool
	Activity int64
	Title    string
}

// The extended row adds pane_dead and session_activity so a session's status
// can be inferred without capturing the pane.
const agentTmuxPaneFormat = "#{session_name}\t#{window_index}\t#{pane_index}\t#{pane_id}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}\t#{pane_active}\t#{session_attached}\t#{pane_dead}\t#{session_activity}\t#{pane_title}"

// The format before dead/activity existed; an older tmux that rejects an
// unknown format variable falls back to it, losing status inference but not
// discovery.
const agentTmuxPaneLegacyFormat = "#{session_name}\t#{window_index}\t#{pane_index}\t#{pane_id}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}\t#{pane_active}\t#{session_attached}\t#{pane_title}"

func parseTmuxPaneRows(output string) []tmuxPane {
	panes := make([]tmuxPane, 0, 8)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 12)
		if len(fields) < 10 {
			continue
		}
		window, err1 := strconv.Atoi(fields[1])
		paneIndex, err2 := strconv.Atoi(fields[2])
		pid, err3 := strconv.Atoi(fields[6])
		attached, err4 := strconv.Atoi(fields[8])
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		pane := tmuxPane{
			Session:        fields[0],
			Window:         window,
			PaneIndex:      paneIndex,
			PaneID:         fields[3],
			CurrentCommand: fields[4],
			Path:           fields[5],
			PID:            pid,
			Active:         fields[7] == "1",
			Attached:       attached,
			Title:          strings.Join(fields[9:], "\t"),
		}
		if len(fields) >= 12 {
			pane.Dead = fields[9] == "1"
			pane.Activity, _ = strconv.ParseInt(fields[10], 10, 64)
			pane.Title = fields[11]
		}
		panes = append(panes, pane)
	}
	return panes
}

func agentTmuxInstalled() bool {
	_, err := exec.LookPath("tmux")
	return err == nil
}

func (m *agentManager) tmuxCommand(ctx context.Context, policy config.AgentConfig, args ...string) (*exec.Cmd, error) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return nil, errAgentTmuxUnavailable
	}
	argv := append([]string{bin}, args...)
	if policy.User != "" {
		argv = append([]string{"sudo", "-H", "-u", policy.User}, argv...)
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...), nil
}

func (m *agentManager) runTmux(ctx context.Context, policy config.AgentConfig, stdin []byte, args ...string) (string, string, error) {
	cmd, err := m.tmuxCommand(ctx, policy, args...)
	if err != nil {
		return "", "", err
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

func tmuxNoServer(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "no server running") ||
		strings.Contains(lower, "failed to connect to server") ||
		strings.Contains(lower, "no sessions")
}

// discoverTmuxPanes lists every tmux pane visible to the agent policy's user.
// A host with no tmux or no running server is an empty listing, not an error.
// An older tmux that rejects the extended format falls back to the legacy one.
func (m *agentManager) discoverTmuxPanes(ctx context.Context, policy config.AgentConfig) ([]tmuxPane, bool) {
	if !agentTmuxInstalled() {
		return nil, false
	}
	stdout, stderr, err := m.runTmux(ctx, policy, nil, "list-panes", "-a", "-F", agentTmuxPaneFormat)
	if err != nil {
		if tmuxNoServer(stderr) || tmuxNoServer(stdout) {
			return nil, true
		}
		if legacy, _, legacyErr := m.runTmux(ctx, policy, nil, "list-panes", "-a", "-F", agentTmuxPaneLegacyFormat); legacyErr == nil {
			return parseTmuxPaneRows(legacy), true
		}
		return nil, true
	}
	return parseTmuxPaneRows(stdout), true
}

// agentIdleAfter is how long a tmux session may stay silent before its agent
// counts as idle rather than running. An agent generating output ticks the
// session clock constantly; a quiet session is one waiting on the user.
const agentIdleAfter = 10 * time.Second

// agentPaneStatus infers a tmux session's status from the pane row: a dead
// pane has exited, a session silent past agentIdleAfter is idle, anything
// else is running. No activity timestamp (legacy tmux) stays running.
func agentPaneStatus(dead bool, activity int64, now time.Time) string {
	if dead {
		return "exited"
	}
	if activity > 0 && now.Sub(time.Unix(activity, 0)) > agentIdleAfter {
		return "idle"
	}
	return "running"
}

// agentHookStatus returns a hook session's status from its newest `status`
// event, defaulting to running while no adapter reported one.
func agentHookStatus(events []agentEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == "status" {
			if status := strings.TrimSpace(events[i].Text); status != "" {
				return status
			}
		}
	}
	return "running"
}

func tmuxSessionID(session, paneID string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(session + "\x00" + paneID))
	return "tmux:" + encoded
}

func decodeTmuxSessionID(id string) (session, paneID string, ok bool) {
	if !strings.HasPrefix(id, "tmux:") {
		return "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "tmux:"))
	if err != nil {
		return "", "", false
	}
	parts := strings.SplitN(string(raw), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func agentSessionCwd(pid int) string {
	if pid <= 0 {
		return ""
	}
	if target, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd")); err == nil {
		return target
	}
	return ""
}

func agentDescendants(procs []agentProc, rootPID int) []agentProc {
	children := make(map[int][]agentProc, len(procs))
	for _, proc := range procs {
		children[proc.PPID] = append(children[proc.PPID], proc)
	}
	out := make([]agentProc, 0, 8)
	queue := []int{rootPID}
	seen := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if seen[child.PID] {
				continue
			}
			seen[child.PID] = true
			out = append(out, child)
			queue = append(queue, child.PID)
		}
	}
	return out
}

func detectAgentInProc(proc agentProc) (agentSpec, bool) {
	if spec, ok := detectAgentCommand(proc.Comm, ""); ok {
		return spec, true
	}
	return detectAgentCommand("", proc.Args)
}

// detectAgentForPane looks at the pane's current command, its process tree,
// and finally its title. The process tree is what finds an agent started from
// an interactive shell, where pane_current_command is still the shell.
func detectAgentForPane(pane tmuxPane, procs []agentProc) (agentSpec, agentProc, bool) {
	if spec, ok := detectAgentCommand(pane.CurrentCommand, ""); ok {
		return spec, agentProc{PID: pane.PID, Comm: pane.CurrentCommand}, true
	}
	for _, proc := range agentDescendants(procs, pane.PID) {
		if spec, ok := detectAgentInProc(proc); ok {
			return spec, proc, true
		}
	}
	if spec, ok := detectAgentTitle(pane.Title); ok {
		return spec, agentProc{PID: pane.PID, Comm: pane.CurrentCommand}, true
	}
	return agentSpec{}, agentProc{}, false
}

func randomAgentToken() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(raw[:])
}

func agentHash(data string) [32]byte {
	return sha256.Sum256([]byte(data))
}

func withinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel))
}

func resolveAgentPath(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errAgentNoCwd
	}
	rootClean := filepath.Clean(root)
	rootReal, err := filepath.EvalSymlinks(rootClean)
	if err != nil {
		rootReal = rootClean
	}
	if rel == "" {
		return rootReal, nil
	}
	var candidate string
	if filepath.IsAbs(rel) {
		candidate = filepath.Clean(rel)
	} else {
		candidate = filepath.Clean(filepath.Join(rootReal, rel))
	}
	if !withinRoot(rootReal, candidate) {
		return "", errAgentPathOutside
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		if !withinRoot(rootReal, resolved) {
			return "", errAgentPathOutside
		}
		return resolved, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	parent := filepath.Dir(candidate)
	resolvedParent, parentErr := filepath.EvalSymlinks(parent)
	if parentErr != nil {
		return "", err
	}
	if !withinRoot(rootReal, resolvedParent) {
		return "", errAgentPathOutside
	}
	return filepath.Join(resolvedParent, filepath.Base(candidate)), nil
}

func agentUserHome(policy config.AgentConfig) string {
	if policy.User != "" {
		if u, err := user.Lookup(policy.User); err == nil && u.HomeDir != "" {
			return u.HomeDir
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return ""
}

func agentValidateCwd(ctx context.Context, policy config.AgentConfig, raw string) (string, error) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		cwd = strings.TrimSpace(policy.Cwd)
	}
	if cwd == "" {
		cwd = agentUserHome(policy)
	}
	if cwd == "" || !filepath.IsAbs(cwd) {
		return "", errors.New("cwd must be an absolute path")
	}
	cwd = filepath.Clean(cwd)
	if policy.User != "" {
		cmd := exec.CommandContext(ctx, "sudo", "-H", "-u", policy.User, "test", "-d", cwd)
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("cwd %q is not a directory accessible to %s", cwd, policy.User)
		}
		return cwd, nil
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("cwd %q is not usable: %w", cwd, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", cwd)
	}
	return cwd, nil
}

func agentResolveBinary(ctx context.Context, policy config.AgentConfig, spec agentSpec) (string, error) {
	if policy.User == "" {
		for _, binary := range spec.Binaries {
			if path, err := exec.LookPath(binary); err == nil {
				return path, nil
			}
		}
		return "", fmt.Errorf("none of %s is installed on this host", strings.Join(spec.Binaries, ", "))
	}
	for _, binary := range spec.Binaries {
		cmd := exec.CommandContext(ctx, "sudo", "-H", "-u", policy.User, "sh", "-c", `command -v "$1"`, "sh", binary)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		path := strings.TrimSpace(string(out))
		if path != "" {
			return path, nil
		}
	}
	return "", fmt.Errorf("none of %s is installed for %s", strings.Join(spec.Binaries, ", "), policy.User)
}

func agentShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

// agentLooksLikeText detects whether bytes look like UTF-8 text.
func agentLooksLikeText(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	return utf8.Valid(data)
}

func agentSortEntries(entries []agentFileEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

// agentLimitRead reads at most limit bytes from r.
func agentLimitRead(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}

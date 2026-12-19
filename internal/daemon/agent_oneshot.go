package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

const (
	agentOneShotMaxOutput  = 512 << 10
	agentOneShotMaxTimeout = 3600
)

// agentOneShotArgs maps a harness id to the arguments that run it
// non-interactively. The prompt is appended as the final argument. Harnesses
// without a known one-shot form are refused rather than guessed.
var agentOneShotArgs = map[string][]string{
	"opencode": {"run"},
	"codex":    {"exec"},
	"claude":   {"-p"},
}

type agentOnceResult struct {
	Output    string `json:"output"`
	Stderr    string `json:"stderr,omitempty"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
}

// agentResolveOperationCwd resolves a request cwd under the agent policy. When
// policy.Cwd is set it is the workspace jail: relative paths join it and
// absolute paths must stay inside it (symlinks are evaluated). When it is
// empty the legacy absolute-path behavior is preserved.
func agentResolveOperationCwd(ctx context.Context, policy config.AgentConfig, raw string) (string, error) {
	base := strings.TrimSpace(policy.Cwd)
	if base == "" {
		return agentValidateCwd(ctx, policy, raw)
	}
	base = filepath.Clean(base)
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		cwd = base
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(base, cwd)
	}
	cwd = filepath.Clean(cwd)
	if !withinRoot(base, cwd) {
		return "", errAgentPathOutside
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		realBase = base
	}
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", fmt.Errorf("cwd %q is not usable: %w", raw, err)
	}
	if !withinRoot(realBase, realCwd) {
		return "", errAgentPathOutside
	}
	info, err := os.Stat(realCwd)
	if err != nil {
		return "", fmt.Errorf("cwd %q is not usable: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", raw)
	}
	return realCwd, nil
}

// runAgentOnce runs one harness non-interactively and returns its bounded
// output. No tmux session is created and nothing is retained afterwards.
func (a *App) runAgentOnce(ctx context.Context, policy config.AgentConfig, agentID, prompt, cwdRaw string, timeoutSeconds int) (agentOnceResult, error) {
	spec, ok := agentSpecByID(strings.ToLower(strings.TrimSpace(agentID)))
	if !ok {
		return agentOnceResult{}, fmt.Errorf("unknown agent %q", agentID)
	}
	if !agentAllowed(policy, spec.ID) {
		return agentOnceResult{}, fmt.Errorf("agent %q is not allowed by daemon.agent.allowedAgents", spec.ID)
	}
	argsTemplate, ok := agentOneShotArgs[spec.ID]
	if !ok {
		return agentOnceResult{}, fmt.Errorf("agent %q does not support one-shot execution", spec.ID)
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return agentOnceResult{}, errors.New("prompt is required")
	}
	cwd, err := agentResolveOperationCwd(ctx, policy, cwdRaw)
	if err != nil {
		return agentOnceResult{}, err
	}
	binary, err := agentResolveBinary(ctx, policy, spec)
	if err != nil {
		return agentOnceResult{}, err
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 120
	}
	if timeoutSeconds > agentOneShotMaxTimeout {
		timeoutSeconds = agentOneShotMaxTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	args := append(append([]string(nil), argsTemplate...), prompt)
	var cmd *exec.Cmd
	if policy.User != "" {
		argv := append([]string{"sudo", "-H", "-u", policy.User, binary}, args...)
		cmd = exec.CommandContext(runCtx, argv[0], argv[1:]...)
	} else {
		cmd = exec.CommandContext(runCtx, binary, args...)
	}
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "MAIDAGENT=1", "PERSONA_AGENT=1")
	configureAgentProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second

	stdout := &limitedBuffer{limit: agentOneShotMaxOutput}
	stderr := &limitedBuffer{limit: agentOneShotMaxOutput}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	startErr := cmd.Start()
	if startErr != nil {
		return agentOnceResult{}, fmt.Errorf("start %s: %w", spec.ID, startErr)
	}
	waitErr := cmd.Wait()
	result := agentOnceResult{
		Output:    stdout.String(),
		Stderr:    stderr.String(),
		Truncated: len(stdout.String()) >= agentOneShotMaxOutput || len(stderr.String()) >= agentOneShotMaxOutput,
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		killAgentProcess(cmd)
		result.TimedOut = true
		return result, fmt.Errorf("agent %q timed out after %ds", spec.ID, timeoutSeconds)
	}
	if ctx.Err() != nil {
		killAgentProcess(cmd)
		return result, ctx.Err()
	}
	if waitErr != nil && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	return result, nil
}

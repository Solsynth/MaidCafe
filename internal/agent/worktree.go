package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var nonSlugPattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// worktreeInfo describes a git worktree provisioned by MaidAgent for session
// isolation, modeled after Paseo's worktree-core.ts.
type worktreeInfo struct {
	Path         string
	Branch       string
	MainRepoRoot string
}

func slugifyBranch(raw string) string {
	s := strings.ToLower(trimSpace(raw))
	s = strings.ReplaceAll(s, "/", "-")
	s = nonSlugPattern.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "-.")
	}
	if s == "" {
		return "session"
	}
	return s
}

// createWorktree provisions a dedicated git worktree for a session starting
// from repoCwd. If branch is empty, a unique `maidagent/<token>` branch is
// created from baseRef (or HEAD).
func (m *Manager) createWorktree(ctx context.Context, repoCwd, branch, baseRef string) (worktreeInfo, error) {
	topOut, _, code := m.runGit(ctx, repoCwd, "rev-parse", "--show-toplevel")
	if code != 0 || trimSpace(topOut) == "" {
		return worktreeInfo{}, NewError(400, "cannot create worktree: %q is not a git repository", repoCwd)
	}
	mainRoot := filepath.Clean(trimSpace(topOut))
	if commonOut, _, commonCode := m.runGit(ctx, repoCwd, "rev-parse", "--git-common-dir"); commonCode == 0 {
		commonDir := resolveGitDir(repoCwd, trimSpace(commonOut))
		if filepath.Base(commonDir) == ".git" {
			mainRoot = filepath.Dir(commonDir)
		}
	}

	token := newSessionID()[:8]
	branchName := trimSpace(branch)
	if branchName == "" {
		branchName = "maidagent/" + token
	}
	slug := slugifyBranch(branchName)
	worktreesRoot := filepath.Join(mainRoot, ".maidagent-worktrees")
	if err := m.ensureDir(worktreesRoot); err != nil {
		return worktreeInfo{}, NewError(500, "create worktrees directory: %v", err)
	}
	wtPath := filepath.Join(worktreesRoot, slug+"-"+token[:4])
	if _, err := os.Stat(wtPath); err == nil {
		wtPath = filepath.Join(worktreesRoot, slug+"-"+token)
	}

	base := trimSpace(baseRef)
	// Check if branch already exists; if so, check it out directly.
	_, _, branchExists := m.runGit(ctx, mainRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName)
	var args []string
	if branchExists == 0 {
		args = []string{"worktree", "add", wtPath, branchName}
	} else if base != "" {
		args = []string{"worktree", "add", "-b", branchName, wtPath, base}
	} else {
		args = []string{"worktree", "add", "-b", branchName, wtPath}
	}

	_, stderr, addCode := m.runGit(ctx, mainRoot, args...)
	if addCode != 0 {
		msg := trimSpace(stderr)
		if msg == "" {
			msg = fmt.Sprintf("git worktree add exited with code %d", addCode)
		}
		return worktreeInfo{}, NewError(400, "create git worktree failed: %s", msg)
	}
	return worktreeInfo{
		Path:         wtPath,
		Branch:       branchName,
		MainRepoRoot: mainRoot,
	}, nil
}

// removeWorktree removes a daemon-owned git worktree. Failures are non-fatal
// so session deletion never hangs on dirty/missing directories.
func (m *Manager) removeWorktree(ctx context.Context, mainRoot, wtPath string) {
	if trimSpace(mainRoot) == "" || trimSpace(wtPath) == "" {
		return
	}
	_, _, _ = m.runGit(ctx, mainRoot, "worktree", "remove", "--force", wtPath)
}

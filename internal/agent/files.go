package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	previewMaxBytes   = 2 << 20
	diffMaxBytes      = 512 << 10
	untrackedMaxBytes = 256 << 10
)

// FileEntry is one path completion candidate.
type FileEntry struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
}

// FilePreview is a bounded file preview.
type FilePreview struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Kind       string `json:"kind"`
	MimeType   string `json:"mime_type,omitempty"`
	Text       string `json:"text,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Truncated  bool   `json:"truncated"`
}

// GitFile is one changed path in a session's working tree.
type GitFile struct {
	Path           string `json:"path"`
	IndexStatus    string `json:"index_status"`
	WorkTreeStatus string `json:"work_tree_status"`
	Additions      int    `json:"additions"`
	Deletions      int    `json:"deletions"`
}

// GitStatus is the repository summary for a session working directory.
type GitStatus struct {
	IsGitRepo         bool      `json:"is_git_repo"`
	Branch            string    `json:"branch,omitempty"`
	Upstream          string    `json:"upstream,omitempty"`
	Ahead             int       `json:"ahead"`
	Behind            int       `json:"behind"`
	IsWorktree        bool      `json:"is_worktree"`
	Files             []GitFile `json:"files"`
	UnavailableReason string    `json:"unavailable_reason,omitempty"`
}

func (s *Session) cwdSnapshot() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleted || s.closed {
		return "", NewError(404, "session not found")
	}
	if trimSpace(s.cwd) == "" {
		return "", NewError(400, "session has no working directory")
	}
	return s.cwd, nil
}

func (m *Manager) sessionCwd(id string) (string, error) {
	session, err := m.session(id)
	if err != nil {
		return "", err
	}
	return session.cwdSnapshot()
}

// Complete lists path candidates inside the session working directory.
func (m *Manager) Complete(id, prefix string, limit int) ([]FileEntry, error) {
	cwd, err := m.sessionCwd(id)
	if err != nil {
		return nil, err
	}
	cwd = canonicalRoot(cwd)
	cleaned := trimSpace(prefix)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if strings.HasPrefix(cleaned, "/") || hasTraversalPart(cleaned) {
		return nil, NewError(400, "path must stay inside the session directory")
	}
	var dir, base string
	if cleaned == "" || strings.HasSuffix(cleaned, "/") {
		dir = strings.TrimSuffix(cleaned, "/")
		base = ""
	} else {
		slash := strings.LastIndex(cleaned, "/")
		if slash < 0 {
			dir = ""
			base = cleaned
		} else {
			dir = cleaned[:slash]
			base = cleaned[slash+1:]
		}
	}
	if dir != "" {
		cleanDir, err := safeRelative(dir, false)
		if err != nil {
			return nil, NewError(400, "path must stay inside the session directory")
		}
		dir = cleanDir
	}
	dirFull, ok := joinInside(cwd, dir)
	if !ok {
		return nil, NewError(400, "path must stay inside the session directory")
	}
	if resolved, err := filepath.EvalSymlinks(dirFull); err == nil {
		if _, inside := relInside(cwd, resolved); !inside {
			return nil, NewError(400, "path must stay inside the session directory")
		}
		dirFull = resolved
	}
	entries, err := os.ReadDir(dirFull)
	if err != nil {
		if os.IsNotExist(err) {
			return []FileEntry{}, nil
		}
		return nil, NewError(500, "read directory: %v", err)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	result := make([]FileEntry, 0, min(len(entries), limit))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base) {
			continue
		}
		if strings.HasPrefix(name, ".") && base != "" && !strings.HasPrefix(base, ".") {
			continue
		}
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if info, statErr := os.Stat(filepath.Join(dirFull, name)); statErr == nil {
				isDir = info.IsDir()
			}
		}
		relative := name
		if dir != "" {
			relative = path.Join(dir, name)
		}
		result = append(result, FileEntry{Path: relative, Name: name, IsDir: isDir})
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// Preview reads a bounded head of a file inside the session working directory.
func (m *Manager) Preview(id, rawPath string) (FilePreview, error) {
	cwd, err := m.sessionCwd(id)
	if err != nil {
		return FilePreview{}, err
	}
	cwd = canonicalRoot(cwd)
	rel, err := safeRelative(rawPath, false)
	if err != nil {
		return FilePreview{}, NewError(400, "path must stay inside the session directory")
	}
	full, ok := joinInside(cwd, rel)
	if !ok {
		return FilePreview{}, NewError(400, "path must stay inside the session directory")
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		if os.IsNotExist(err) {
			return FilePreview{}, NewError(404, "file not found: %s", rawPath)
		}
		return FilePreview{}, NewError(500, "resolve file: %v", err)
	}
	if _, inside := relInside(cwd, resolved); !inside {
		return FilePreview{}, NewError(400, "path must stay inside the session directory")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return FilePreview{}, NewError(404, "file not found: %s", rawPath)
	}
	if info.IsDir() {
		return FilePreview{}, NewError(400, "path is a directory")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return FilePreview{}, NewError(500, "open file: %v", err)
	}
	defer file.Close()
	limit := int64(previewMaxBytes)
	if info.Size() < limit {
		limit = info.Size()
	}
	data, readErr := io.ReadAll(io.LimitReader(file, limit))
	if readErr != nil {
		return FilePreview{}, NewError(500, "read file: %v", readErr)
	}
	truncated := info.Size() > int64(len(data))
	preview := FilePreview{
		Path: rel, Name: path.Base(rel), Size: info.Size(),
		Truncated: truncated,
	}
	if mime := imageMimeFor(rel, data); mime != "" {
		preview.Kind = "image"
		preview.MimeType = mime
		preview.DataBase64 = base64.StdEncoding.EncodeToString(data)
		return preview, nil
	}
	if !bytes.ContainsRune(data, 0) && utf8.Valid(data) {
		preview.Kind = "text"
		preview.Text = string(data)
		return preview, nil
	}
	preview.Kind = "binary"
	return preview, nil
}

// Upload writes an uploaded file into the session working directory,
// choosing a unique name when one already exists.
func (m *Manager) Upload(id, name, dir string, data []byte) (string, error) {
	cwd, err := m.sessionCwd(id)
	if err != nil {
		return "", err
	}
	cwd = canonicalRoot(cwd)
	cleanName := trimSpace(name)
	if cleanName == "" || cleanName == "." || cleanName == ".." ||
		strings.ContainsAny(cleanName, "/\\\x00") {
		return "", NewError(400, "invalid file name %q", name)
	}
	cleanDir := ""
	if trimSpace(dir) != "" {
		cleanDir, err = safeRelative(dir, true)
		if err != nil {
			return "", NewError(400, "dir must stay inside the session directory")
		}
	}
	dirFull, ok := joinInside(cwd, cleanDir)
	if !ok {
		return "", NewError(400, "dir must stay inside the session directory")
	}
	resolvedDir, err := filepath.EvalSymlinks(dirFull)
	if err != nil {
		if os.IsNotExist(err) {
			return "", NewError(400, "upload directory does not exist")
		}
		return "", NewError(500, "resolve upload directory: %v", err)
	}
	if _, inside := relInside(cwd, resolvedDir); !inside {
		return "", NewError(400, "dir must stay inside the session directory")
	}
	info, err := os.Stat(resolvedDir)
	if err != nil || !info.IsDir() {
		return "", NewError(400, "upload directory does not exist")
	}
	dest, chosen := uniquePath(resolvedDir, cleanName)
	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", NewError(500, "create file: %v", err)
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		_ = os.Remove(dest)
		return "", NewError(500, "write file: %v", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(dest)
		return "", NewError(500, "close file: %v", err)
	}
	relative, err := filepath.Rel(cwd, dest)
	if err != nil {
		return "", NewError(500, "resolve uploaded path: %v", err)
	}
	relative = filepath.ToSlash(relative)
	if cleanDir != "" {
		return path.Join(cleanDir, chosen), nil
	}
	return relative, nil
}

func uniquePath(dir, name string) (string, string) {
	dest := filepath.Join(dir, name)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		return dest, name
	}
	base, ext := name, ""
	if dot := strings.LastIndex(name, "."); dot > 0 {
		base, ext = name[:dot], name[dot:]
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d%s", base, i, ext)
		full := filepath.Join(dir, candidate)
		if _, err := os.Stat(full); os.IsNotExist(err) {
			return full, candidate
		}
	}
}

// GitStatus inspects the session working directory's repository state.
func (m *Manager) GitStatus(ctx context.Context, id string) (GitStatus, error) {
	cwd, err := m.sessionCwd(id)
	if err != nil {
		return GitStatus{}, err
	}
	empty := []GitFile{}
	insideOut, _, code := m.runGit(ctx, cwd, "rev-parse", "--is-inside-work-tree")
	if code != 0 || trimSpace(insideOut) != "true" {
		return GitStatus{IsGitRepo: false, Files: empty}, nil
	}
	dirsOut, _, dirsCode := m.runGit(ctx, cwd, "rev-parse", "--git-dir", "--git-common-dir")
	isWorktree := false
	if dirsCode == 0 {
		lines := strings.Split(strings.TrimSpace(dirsOut), "\n")
		if len(lines) >= 2 {
			first := resolveGitDir(cwd, trimSpace(lines[0]))
			second := resolveGitDir(cwd, trimSpace(lines[1]))
			isWorktree = first != second
		}
	}
	porcelainOut, _, porcelainCode := m.runGit(ctx, cwd, "status", "--porcelain=v1", "-b")
	if porcelainCode != 0 {
		return GitStatus{IsGitRepo: false, Files: empty}, nil
	}
	numstatOut, _, numstatCode := m.runGit(ctx, cwd, "diff", "--numstat", "HEAD")
	if numstatCode != 0 {
		numstatOut, _, _ = m.runGit(ctx, cwd, "diff", "--numstat")
	}
	status := parseGitStatus(porcelainOut, numstatOut, isWorktree)
	return status, nil
}

// GitDiff returns a bounded unified diff for the working tree or one path.
func (m *Manager) GitDiff(ctx context.Context, id, rawPath string, untracked bool) (string, error) {
	cwd, err := m.sessionCwd(id)
	if err != nil {
		return "", err
	}
	var cleanPath string
	if trimSpace(rawPath) != "" {
		cleanPath, err = safeRelative(rawPath, false)
		if err != nil {
			return "", NewError(400, "path must stay inside the session directory")
		}
	}
	var out string
	limit := diffMaxBytes
	if untracked && cleanPath != "" {
		limit = untrackedMaxBytes
		out, _, _ = m.runGitNoErrorCode(ctx, cwd, "diff", "--no-index", "--", "/dev/null", cleanPath)
		return truncateBytes(out, limit), nil
	}
	if cleanPath != "" {
		out, _, code := m.runGit(ctx, cwd, "diff", "HEAD", "--", cleanPath)
		if code != 0 {
			out, _, _ = m.runGit(ctx, cwd, "diff", "--", cleanPath)
		}
		return truncateBytes(out, limit), nil
	}
	out, _, code := m.runGit(ctx, cwd, "diff", "HEAD")
	if code != 0 {
		out, _, _ = m.runGit(ctx, cwd, "diff")
	}
	return truncateBytes(out, limit), nil
}

func (m *Manager) gitBinary() string {
	pathEnv := m.pathEnv()
	if binary := lookPathIn("git", pathEnv); binary != "" {
		return binary
	}
	if policy := m.policy(); policy.User != "" {
		if binary, err := m.resolveBinaryAsUser(AgentSpec{Binaries: []string{"git"}}, policy.User); err == nil {
			return binary
		}
	}
	return "git"
}

func (m *Manager) runGit(ctx context.Context, cwd string, args ...string) (string, string, int) {
	timeoutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := m.command(m.gitBinary(), args, cwd)
	cmd = exec.CommandContext(timeoutCtx, cmd.Path, cmd.Args[1:]...)
	cmd.Env = m.envList()
	cmd.Dir = cwd
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	}
	return stdout.String(), stderr.String(), code
}

// runGitNoErrorCode is like runGit but treats git diff's "differences found"
// exit status 1 as a successful run.
func (m *Manager) runGitNoErrorCode(ctx context.Context, cwd string, args ...string) (string, string, int) {
	return m.runGit(ctx, cwd, args...)
}

func parseGitStatus(porcelain, numstat string, isWorktree bool) GitStatus {
	type counts struct{ add, del int }
	stats := map[string]counts{}
	for _, line := range strings.Split(numstat, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		added, _ := strconv.Atoi(parts[0])
		deleted, _ := strconv.Atoi(parts[1])
		filePath := strings.TrimSpace(strings.Join(parts[2:], "\t"))
		if filePath == "" {
			continue
		}
		prev := stats[filePath]
		stats[filePath] = counts{prev.add + added, prev.del + deleted}
	}
	status := GitStatus{IsGitRepo: true, IsWorktree: isWorktree, Files: []GitFile{}}
	for _, rawLine := range strings.Split(porcelain, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			header := strings.TrimSpace(line[3:])
			branchPart := header
			trackPart := ""
			if idx := strings.Index(header, " ["); idx >= 0 {
				branchPart = header[:idx]
				trackPart = header[idx+2:]
			}
			switch {
			case strings.HasPrefix(branchPart, "No commits yet on "):
				status.Branch = strings.TrimSpace(strings.TrimPrefix(branchPart, "No commits yet on "))
			case strings.HasPrefix(branchPart, "HEAD ("):
				status.Branch = "HEAD"
			default:
				if dots := strings.Index(branchPart, "..."); dots >= 0 {
					status.Branch = strings.TrimSpace(branchPart[:dots])
					status.Upstream = strings.TrimSpace(branchPart[dots+3:])
				} else {
					status.Branch = strings.TrimSpace(branchPart)
				}
			}
			status.Ahead = parseAheadBehind(trackPart, "ahead ")
			status.Behind = parseAheadBehind(trackPart, "behind ")
			continue
		}
		if len(line) < 4 {
			continue
		}
		indexStatus := string(line[0])
		workTreeStatus := string(line[1])
		filePath := strings.TrimSpace(line[3:])
		if arrow := strings.Index(filePath, " -> "); arrow >= 0 {
			filePath = strings.TrimSpace(filePath[arrow+4:])
		}
		if strings.HasPrefix(filePath, "\"") && strings.HasSuffix(filePath, "\"") && len(filePath) >= 2 {
			filePath = filePath[1 : len(filePath)-1]
		}
		if filePath == "" {
			continue
		}
		count := stats[filePath]
		status.Files = append(status.Files, GitFile{
			Path: filePath, IndexStatus: indexStatus, WorkTreeStatus: workTreeStatus,
			Additions: count.add, Deletions: count.del,
		})
	}
	return status
}

func parseAheadBehind(text, prefix string) int {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return 0
	}
	rest := text[idx+len(prefix):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	value, _ := strconv.Atoi(rest[:end])
	return value
}

func resolveGitDir(cwd, raw string) string {
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	return filepath.Clean(filepath.Join(cwd, raw))
}

func truncateBytes(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return text[:max]
}

func safeRelative(raw string, allowEmpty bool) (string, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.ReplaceAll(cleaned, "\\", "/")
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" {
		if allowEmpty {
			return "", nil
		}
		return "", errors.New("empty path")
	}
	if strings.HasPrefix(cleaned, "/") {
		return "", errors.New("absolute path")
	}
	parts := make([]string, 0, 4)
	for _, part := range strings.Split(cleaned, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", errors.New("traversal")
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		if allowEmpty {
			return "", nil
		}
		return "", errors.New("empty path")
	}
	return strings.Join(parts, "/"), nil
}

func hasTraversalPart(value string) bool {
	normalized := strings.ReplaceAll(value, "\\", "/")
	for _, part := range strings.Split(normalized, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func joinInside(cwd, rel string) (string, bool) {
	full := filepath.Clean(filepath.Join(cwd, filepath.FromSlash(rel)))
	if _, inside := relInside(cwd, full); !inside {
		return "", false
	}
	return full, true
}

func canonicalRoot(cwd string) string {
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		return resolved
	}
	return cwd
}

func relInside(cwd, full string) (string, bool) {
	base := filepath.Clean(cwd)
	target := filepath.Clean(full)
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func imageMimeFor(name string, data []byte) string {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "image/gif"
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	switch strings.ToLower(filepath.Ext(name)) {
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

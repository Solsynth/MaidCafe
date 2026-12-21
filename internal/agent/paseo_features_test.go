package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStreamCoalescerLeadingAndTrailing(t *testing.T) {
	var mu sync.Mutex
	var flushed []Event
	c := NewStreamCoalescer(40*time.Millisecond, func(ev Event) {
		mu.Lock()
		flushed = append(flushed, ev)
		mu.Unlock()
	})
	defer c.Close()

	// Leading edge flushes immediately (0ms latency).
	c.Push(Event{ID: "msg-1", Kind: EventMessage, Text: "H", Streaming: true})
	mu.Lock()
	if len(flushed) != 1 || flushed[0].Text != "H" {
		mu.Unlock()
		t.Fatalf("expected immediate leading flush, got %#v", flushed)
	}
	mu.Unlock()

	// Burst within the 40ms window collapses into one latest snapshot.
	c.Push(Event{ID: "msg-1", Kind: EventMessage, Text: "He", Streaming: true})
	c.Push(Event{ID: "msg-1", Kind: EventMessage, Text: "Hel", Streaming: true})
	c.Push(Event{ID: "msg-1", Kind: EventMessage, Text: "Hello", Streaming: true})

	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	if len(flushed) != 2 || flushed[1].Text != "Hello" {
		mu.Unlock()
		t.Fatalf("expected collapsed trailing flush with Hello, got %#v", flushed)
	}
	mu.Unlock()

	// Terminal tool call flushes pending updates immediately.
	c.Push(Event{ID: "msg-2", Kind: EventMessage, Text: "pre", Streaming: true})
	c.Push(Event{ID: "tool-1", Kind: EventTool, ToolName: "bash", ToolStatus: ToolCompleted})
	mu.Lock()
	if len(flushed) < 4 || flushed[len(flushed)-1].ID != "tool-1" {
		mu.Unlock()
		t.Fatalf("expected terminal tool call to flush immediately, got %#v", flushed)
	}
	mu.Unlock()
}

func TestBuildToolCallDetail(t *testing.T) {
	shell := BuildToolCallDetail("Bash", map[string]any{"command": "go test ./...", "cwd": "/tmp"}, "ok")
	if shell == nil || shell.Type != "shell" || shell.Command != "go test ./..." || shell.Cwd != "/tmp" {
		t.Fatalf("unexpected shell detail: %#v", shell)
	}

	read := BuildToolCallDetail("read_file", map[string]any{"file_path": "main.go"}, "package main")
	if read == nil || read.Type != "read" || read.FilePath != "main.go" {
		t.Fatalf("unexpected read detail: %#v", read)
	}

	edit := BuildToolCallDetail("Edit", map[string]any{"file_path": "a.go", "old_string": "foo", "new_string": "bar"}, "")
	if edit == nil || edit.Type != "edit" || edit.FilePath != "a.go" || edit.OldString != "foo" || edit.NewString != "bar" {
		t.Fatalf("unexpected edit detail: %#v", edit)
	}

	search := BuildToolCallDetail("grep_search", map[string]any{"pattern": "TODO"}, "a.go:1")
	if search == nil || search.Type != "search" || search.ToolName != "grep" || search.Query != "TODO" {
		t.Fatalf("unexpected search detail: %#v", search)
	}
}

func TestInteractivePermissionLifecycle(t *testing.T) {
	mgr := testManager(t, nil)
	view, _, err := mgr.Hooks(HookRequest{Agent: "claude", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	session, err := mgr.SessionByID(view.ID)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan PermissionResponse, 1)
	go func() {
		resp, reqErr := session.requestPermission(context.Background(), PermissionRequest{
			ID:    "req-1",
			Kind:  PermissionKindTool,
			Name:  "bash",
			Title: "Run rm -rf /tmp/foo",
			Options: []PermissionOption{
				{ID: "allow_once", Label: "Allow once", Behavior: "allow"},
				{ID: "deny", Label: "Deny", Behavior: "deny"},
			},
		})
		if reqErr != nil {
			t.Errorf("requestPermission: %v", reqErr)
		}
		done <- resp
	}()

	// Wait for the permission request to register.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if perms := mgr.ListPendingPermissions(); len(perms) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	perms := mgr.ListPendingPermissions()
	if len(perms) != 1 || perms[0].ID != "req-1" || perms[0].SessionID != view.ID {
		t.Fatalf("pending permissions = %#v", perms)
	}

	gotView, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotView.Status != StatusWaiting || gotView.AttentionReason != AttentionPermission || len(gotView.PendingPermissions) != 1 {
		t.Fatalf("expected waiting/permission state, got %#v", gotView)
	}

	if err := mgr.RespondPermission(view.ID, "req-1", PermissionResponse{Behavior: "allow", OptionID: "allow_once"}); err != nil {
		t.Fatalf("RespondPermission: %v", err)
	}

	select {
	case resp := <-done:
		if resp.Behavior != "allow" || resp.OptionID != "allow_once" {
			t.Fatalf("unexpected permission response: %#v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for permission response")
	}

	if perms := mgr.ListPendingPermissions(); len(perms) != 0 {
		t.Fatalf("expected 0 pending permissions after resolve, got %#v", perms)
	}
}

func TestArchiveUnarchiveAndAttention(t *testing.T) {
	mgr := testManager(t, nil)
	view, _, err := mgr.Hooks(HookRequest{Agent: "claude", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	session, err := mgr.SessionByID(view.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate running -> idle transition setting attention_reason = finished.
	session.setStatus(StatusRunning)
	session.setStatus(StatusIdle)
	got, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AttentionReason != AttentionFinished {
		t.Fatalf("expected attention_reason=finished, got %q", got.AttentionReason)
	}

	acked, err := mgr.AckAttention(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if acked.AttentionReason != "" {
		t.Fatalf("expected empty attention_reason after ack, got %q", acked.AttentionReason)
	}

	archived, err := mgr.Archive(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !archived.Archived || archived.ArchivedAt == "" {
		t.Fatalf("expected archived session, got %#v", archived)
	}
	if active := mgr.List(); len(active) != 0 {
		t.Fatalf("archived session should be hidden from List(), got %#v", active)
	}
	if all := mgr.ListFiltered(true); len(all) != 1 {
		t.Fatalf("ListFiltered(true) should include archived session, got %#v", all)
	}

	restored, err := mgr.Unarchive(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Archived {
		t.Fatalf("expected unarchived session, got %#v", restored)
	}
	if active := mgr.List(); len(active) != 1 {
		t.Fatalf("unarchived session should reappear in List(), got %#v", active)
	}
}

func TestGitWorktreeProvisionAndCleanup(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	mgr := testManager(t, nil)
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("-c", "commit.gpgsign=false", "commit", "-m", "init")

	wt, err := mgr.createWorktree(context.Background(), repo, "feat/paseo-test", "")
	if err != nil {
		t.Fatalf("createWorktree: %v", err)
	}
	if wt.Branch != "feat/paseo-test" || wt.Path == "" || wt.MainRepoRoot == "" {
		t.Fatalf("unexpected worktreeInfo: %#v", wt)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "README.md")); err != nil {
		t.Fatalf("worktree missing README.md: %v", err)
	}

	mgr.removeWorktree(context.Background(), wt.MainRepoRoot, wt.Path)
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree path %s to be removed", wt.Path)
	}
}

package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func writeExecutable(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testManager(t *testing.T, mutate func(*config.AgentConfig)) *Manager {
	t.Helper()
	cfg := config.AgentConfig{
		Enabled:         true,
		MaxSessions:     8,
		CaptureInterval: 20 * time.Millisecond,
		HistoryDir:      t.TempDir(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	manager := NewManager(cfg, nil)
	t.Cleanup(manager.Close)
	return manager
}

func waitFor(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

func readEventsSince(t *testing.T, mgr *Manager, id string, since uint64) EventPage {
	t.Helper()
	page, err := mgr.Events(context.Background(), id, since, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	return page
}

func TestProtocolDecodesOpenCodeAndPiToolResults(t *testing.T) {
	decoder := NewDecoderWithToken("opencode", "tok")
	delta := decoder.DecodeLine(`{"type":"text","sessionID":"oc-1","part":{"id":"t1","text":"hello"}}`)
	if len(delta.Append) != 1 || delta.Append[0].Kind != EventMessage || delta.Append[0].Text != "hello" || delta.ProviderSessionID != "oc-1" {
		t.Fatalf("unexpected opencode text delta: %#v", delta)
	}
	delta = decoder.DecodeLine(`{"type":"tool_use","sessionID":"oc-1","part":{"callID":"call-1","tool":"Bash","state":{"status":"running","input":{"command":"ls"}}}}`)
	if len(delta.Append) != 1 || delta.Append[0].Kind != EventTool || delta.Append[0].Title != "Bash · ls" {
		t.Fatalf("unexpected opencode tool delta: %#v", delta)
	}
	delta = decoder.DecodeLine(`{"type":"tool_use","sessionID":"oc-1","part":{"callID":"call-1","tool":"Bash","state":{"status":"completed","input":{"command":"ls"},"output":"file.txt"}}}`)
	if len(delta.Updates) != 1 || delta.Updates[0].ID != "tool:call-1" || delta.Updates[0].ToolStatus != ToolCompleted || delta.Updates[0].ToolOutput != "file.txt" {
		t.Fatalf("unexpected opencode tool update: %#v", delta)
	}

	pi := NewDecoderWithToken("omp", "pi")
	pi.DecodeLine(`{"type":"tool_execution_start","toolCallId":"c1","toolName":"Read","args":{"file_path":"/srv/app/main.go"}}`)
	delta = pi.DecodeLine(`{"type":"message_end","message":{"role":"toolResult","toolCallId":"c1","content":[{"type":"text","text":"package main"}]}}`)
	if len(delta.Updates) != 1 || delta.Updates[0].ToolStatus != ToolCompleted || delta.Updates[0].ToolOutput != "package main" {
		t.Fatalf("unexpected pi toolResult delta: %#v", delta)
	}
	delta = pi.DecodeLine(`{"type":"message_end","message":{"role":"toolResult","toolCallId":"unknown","content":[{"type":"text","text":"ignored"}]}}`)
	if !delta.Empty() {
		t.Fatalf("toolResult must not become an assistant message: %#v", delta)
	}
}

func TestRPCSessionTurnsSteerConfigAndPersistence(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", logPath)
	script := `#!/bin/sh
printf '%s\n' '{"type":"ready"}'
printf '%s\n' '{"type":"available_commands_update","commands":[{"name":"custom","description":"Custom command","input":{"hint":"[arg]"},"aliases":["c"],"source":"extension"}]}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*) printf '%s\n' '{"type":"response","command":"get_state","success":true,"data":{"sessionId":"prov-123","model":{"id":"gpt","provider":"prov","contextWindow":100000},"configuredThinkingLevel":"high","sessionName":"Fake session","contextUsage":{"tokens":2500,"contextWindow":100000},"todoPhases":[{"name":"Work","tasks":[{"content":"Read","status":"completed"},{"content":"Edit","status":"in_progress"}]}],"queuedMessageCount":0}}' ;;
    *'"type":"get_available_commands"'*) printf '%s\n' '{"type":"response","command":"get_available_commands","success":true,"data":{"commands":[{"name":"custom","description":"Custom command","input":{"hint":"[arg]"},"aliases":["c"],"source":"extension"}]}}' ;;
    *'"type":"prompt"'*) printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"fake answer"}]}}'; sleep 0.3; printf '%s\n' '{"type":"prompt_result","status":"ok"}' ;;
    *'"type":"steer"'*) printf 'steer\n' >> "$FAKE_LOG"; printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"steered"}]}}' ;;
    *'"type":"abort"'*) printf 'abort\n' >> "$FAKE_LOG"; printf '%s\n' '{"type":"session_settled"}' ;;
    *'"type":"set_model"'*) printf 'set_model\n' >> "$FAKE_LOG"; printf '%s\n' '{"type":"model_changed","model":{"id":"gpt-2","provider":"prov"}}' ;;
    *'"type":"set_thinking_level"'*) printf 'set_thinking_level\n' >> "$FAKE_LOG"; printf '%s\n' '{"type":"thinking_level_changed","level":"low"}' ;;
  esac
done
`
	writeExecutable(t, binDir, "omp", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	historyDir := t.TempDir()
	mgr := testManager(t, func(cfg *config.AgentConfig) { cfg.HistoryDir = historyDir })
	cwd := t.TempDir()
	view, err := mgr.Start(context.Background(), StartRequest{Agent: "omp", Cwd: cwd})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if view.Backend != string(BackendRPC) || !view.Managed || view.Status != StatusIdle {
		t.Fatalf("unexpected started session: %#v", view)
	}

	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "hello"}); err != nil {
		t.Fatalf("input: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		hasMsg := false
		for _, event := range page.Events {
			if event.Kind == EventMessage && event.Text == "fake answer" {
				hasMsg = true
			}
		}
		return hasMsg && page.State.Status == StatusIdle
	})

	page := readEventsSince(t, mgr, view.ID, 0)
	kinds := map[string]bool{}
	for _, event := range page.Events {
		kinds[event.Kind] = true
	}
	if !kinds[EventMessage] {
		t.Fatalf("expected message event in %#v", page.Events)
	}
	sessionView, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sessionView.ProviderSessionID != "prov-123" {
		t.Fatalf("provider session id = %q", sessionView.ProviderSessionID)
	}
	if sessionView.Model != "prov/gpt" || sessionView.ReasoningEffort != "high" || sessionView.Title != "Fake session" {
		t.Fatalf("state was not captured: %#v", sessionView)
	}
	if len(sessionView.Commands) != 1 || sessionView.Commands[0].Name != "custom" ||
		sessionView.Commands[0].Description != "Custom command · [arg]" || sessionView.Commands[0].Aliases[0] != "c" {
		t.Fatalf("commands = %#v", sessionView.Commands)
	}
	if sessionView.HUD == nil || sessionView.HUD.ContextUsed == nil || *sessionView.HUD.ContextUsed != 2500 ||
		sessionView.HUD.ContextWindow == nil || *sessionView.HUD.ContextWindow != 100000 ||
		sessionView.HUD.ContextRatio == nil || *sessionView.HUD.ContextRatio != 0.025 ||
		len(sessionView.HUD.Todos) != 2 || sessionView.HUD.Todos[0].Status != "completed" ||
		sessionView.HUD.Todos[0].Phase != "Work" || sessionView.HUD.Todos[1].Status != "in_progress" {
		t.Fatalf("hud = %#v", sessionView.HUD)
	}
	todoSeen := false
	for _, event := range page.Events {
		if event.ID == "todo:hud" && event.Kind == EventTodo &&
			strings.Contains(event.Text, "[x] Work: Read") &&
			strings.Contains(event.Text, "[ ] Work: Edit") {
			todoSeen = true
		}
	}
	if !todoSeen {
		t.Fatalf("todo HUD event missing from %#v", page.Events)
	}

	// Live config changes send protocol commands.
	model := "prov/other"
	effort := "low"
	updated, err := mgr.Configure(view.ID, ConfigPatch{Model: &model, ReasoningEffort: &effort})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Model != model || updated.ReasoningEffort != effort {
		t.Fatalf("configure result = %#v", updated)
	}
	waitFor(t, 3*time.Second, func() bool {
		data, _ := os.ReadFile(logPath)
		return strings.Contains(string(data), "set_model") && strings.Contains(string(data), "set_thinking_level")
	})

	// A steer while a turn is active reaches the RPC process.
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "again"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		_, err := mgr.Get(view.ID)
		return err == nil
	})
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "change course", Mode: InputSteer}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(logPath)
		return strings.Contains(string(data), "steer")
	})
	// Wait for the turn to settle before persisting/reading history.
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		return err == nil && page.State.Status == StatusIdle
	})

	// Persisted history reloads the provider session id and command catalog.
	mgr.Close()
	reloaded := testManager(t, func(cfg *config.AgentConfig) { cfg.HistoryDir = historyDir })
	restored, err := reloaded.Get(view.ID)
	if err != nil {
		t.Fatalf("restored get: %v", err)
	}
	if restored.ProviderSessionID != "prov-123" || restored.Status != StatusIdle {
		t.Fatalf("restored session = %#v", restored)
	}
	if len(restored.Commands) != 1 || restored.Commands[0].Name != "custom" {
		t.Fatalf("restored commands = %#v", restored.Commands)
	}
	// Events survive too.
	restoredPage := readEventsSince(t, reloaded, view.ID, 0)
	if len(restoredPage.Events) == 0 || restoredPage.Cursor == 0 {
		t.Fatalf("restored events = %#v", restoredPage)
	}
}

func TestOpenCodeStructuredSessionOverSameAPI(t *testing.T) {
	binDir := t.TempDir()
	argsLog := filepath.Join(t.TempDir(), "opencode.args")
	t.Setenv("FAKE_ARGS_LOG", argsLog)
	script := `#!/bin/sh
printf '%s\n' "$@" >> "$FAKE_ARGS_LOG"
printf -- '---\n' >> "$FAKE_ARGS_LOG"
printf '%s\n' '{"type":"session.updated","sessionID":"oc-1","info":{"title":"OpenCode title"}}'
printf '%s\n' '{"type":"text","sessionID":"oc-1","part":{"id":"t1","text":"hello from opencode"}}'
printf '%s\n' '{"type":"tool_use","sessionID":"oc-1","part":{"callID":"call-1","id":"p1","tool":"Bash","state":{"status":"running","input":{"command":"ls"}}}}'
printf '%s\n' '{"type":"tool_use","sessionID":"oc-1","part":{"callID":"call-1","id":"p1","tool":"Bash","state":{"status":"completed","input":{"command":"ls"},"output":"file.txt"}}}'
printf '%s\n' '{"type":"reasoning","sessionID":"oc-1","part":{"id":"r1","text":"thinking..."}}'
printf '%s\n' '{"type":"tool_use","sessionID":"oc-1","part":{"callID":"todo-1","id":"p2","tool":"todowrite","state":{"status":"completed","input":{"todos":[{"content":"Plan","status":"completed"},{"content":"Build","status":"in_progress"}]}}}}'
printf '%s\n' '{"type":"step_finish","sessionID":"oc-1","part":{"tokens":{"input":1000,"output":50,"cache":{"read":200}},"cost":0.001}}'
`
	writeExecutable(t, binDir, "opencode", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	mgr := testManager(t, nil)
	cwd := t.TempDir()
	model := "vibesheep/group/primary-models"
	effort := "high"
	view, err := mgr.Start(context.Background(), StartRequest{
		Agent: "opencode", Cwd: cwd, Model: model, ReasoningEffort: effort,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if view.Backend != string(BackendStructured) {
		t.Fatalf("backend = %q", view.Backend)
	}
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "hi"}); err != nil {
		t.Fatalf("input: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		if page.State.Status != StatusIdle {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventMessage && event.Text == "hello from opencode" {
				return true
			}
		}
		return false
	})
	sessionView, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sessionView.ProviderSessionID != "oc-1" || sessionView.Title != "OpenCode title" {
		t.Fatalf("opencode session = %#v", sessionView)
	}
	if sessionView.HUD == nil || sessionView.HUD.ContextUsed == nil || *sessionView.HUD.ContextUsed != 1200 ||
		len(sessionView.HUD.Todos) != 2 || sessionView.HUD.Todos[0].Content != "Plan" ||
		sessionView.HUD.Todos[0].Status != "completed" || sessionView.HUD.Todos[1].Status != "in_progress" {
		t.Fatalf("opencode hud = %#v", sessionView.HUD)
	}
	page := readEventsSince(t, mgr, view.ID, 0)
	var tool Event
	var metrics bool
	for _, event := range page.Events {
		if event.ID == "tool:call-1" {
			tool = event
		}
		if event.Kind == EventMetrics {
			metrics = true
		}
	}
	if tool.ToolStatus != ToolCompleted || tool.ToolOutput != "file.txt" {
		t.Fatalf("tool update = %#v", tool)
	}
	if !metrics {
		t.Fatal("expected metrics event")
	}
	argsData, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	args := string(argsData)
	if !strings.Contains(args, "run\n--format\njson") ||
		!strings.Contains(args, "--model\n"+model+"#"+effort) ||
		!strings.Contains(args, "hi") {
		t.Fatalf("unexpected opencode args:\n%s", args)
	}
	// The next turn resumes the captured provider session id.
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		return err == nil && page.State.Status == StatusIdle &&
			strings.Contains(string(mustReadFile(t, argsLog)), "--session\noc-1")
	})
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHookSessionEventsAndFileAPI(t *testing.T) {
	mgr := testManager(t, nil)
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "lib", "main.dart"), []byte("void main() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "README.md"), []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	if err := os.WriteFile(filepath.Join(cwd, "pixel.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}

	view, event, err := mgr.Hooks(HookRequest{
		Agent: "omp", Cwd: cwd, Title: "Hooked",
		Event: &Event{Kind: EventMessage, Role: "assistant", Text: "first"},
	})
	if err != nil {
		t.Fatalf("hooks create: %v", err)
	}
	if view.Backend != string(BackendHook) || view.ID == "" || event.Text != "first" || event.Cursor == 0 {
		t.Fatalf("hook result = %#v %#v", view, event)
	}
	_, event, err = mgr.Hooks(HookRequest{
		SessionID: view.ID, Event: &Event{Kind: EventStatus, Text: "waiting"},
	})
	if err != nil {
		t.Fatalf("hooks append: %v", err)
	}
	if event.Kind != EventStatus {
		t.Fatalf("hook event = %#v", event)
	}
	updated, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != StatusWaiting {
		t.Fatalf("status = %q", updated.Status)
	}
	if status := StatusOf(&Error{Status: 404}); status != 404 {
		t.Fatalf("status mapping = %d", status)
	}

	entries, err := mgr.Complete(view.ID, "lib/ma", 50)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "lib/main.dart" || entries[0].Name != "main.dart" || entries[0].IsDir {
		t.Fatalf("entries = %#v", entries)
	}
	if _, err := mgr.Complete(view.ID, "../", 50); err == nil || StatusOf(err) != 400 {
		t.Fatalf("traversal completion err = %v", err)
	}

	preview, err := mgr.Preview(view.ID, "README.md")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Kind != "text" || preview.Text != "# hello\n" || preview.Size != 8 {
		t.Fatalf("preview = %#v", preview)
	}
	imagePreview, err := mgr.Preview(view.ID, "pixel.png")
	if err != nil {
		t.Fatal(err)
	}
	if imagePreview.Kind != "image" || imagePreview.MimeType != "image/png" ||
		imagePreview.DataBase64 != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("image preview = %#v", imagePreview)
	}

	uploaded, err := mgr.Upload(view.ID, "note.txt", "", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != "note.txt" {
		t.Fatalf("uploaded = %q", uploaded)
	}
	uploaded, err = mgr.Upload(view.ID, "note.txt", "", []byte("two"))
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != "note-1.txt" {
		t.Fatalf("unique upload = %q", uploaded)
	}
	if _, err := mgr.Upload(view.ID, "../evil", "", []byte("x")); err == nil {
		t.Fatal("path-like upload name should be refused")
	}
}

func TestGitStatusAndDiff(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	mgr := testManager(t, nil)
	cwd := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("-c", "commit.gpgsign=false", "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("one\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	view, _, err := mgr.Hooks(HookRequest{Agent: "omp", Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	status, err := mgr.GitStatus(context.Background(), view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !status.IsGitRepo || status.Branch != "main" || len(status.Files) != 2 {
		t.Fatalf("git status = %#v", status)
	}
	statusJSON, _ := json.Marshal(status)
	if !strings.Contains(string(statusJSON), `"is_git_repo":true`) {
		t.Fatalf("status json = %s", statusJSON)
	}
	diff, err := mgr.GitDiff(context.Background(), view.ID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "-two") || !strings.Contains(diff, "+three") {
		t.Fatalf("diff = %q", diff)
	}
	untracked, err := mgr.GitDiff(context.Background(), view.ID, "new.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(untracked, "+new") {
		t.Fatalf("untracked diff = %q", untracked)
	}
}

func TestStartRejectsDisallowedAgentAndBadCwd(t *testing.T) {
	binDir := t.TempDir()
	writeExecutable(t, binDir, "omp", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mgr := testManager(t, func(cfg *config.AgentConfig) {
		cfg.AllowedAgents = []string{"opencode"}
	})
	if _, err := mgr.Start(context.Background(), StartRequest{Agent: "omp", Cwd: t.TempDir()}); err == nil || StatusOf(err) != 403 {
		t.Fatalf("disallowed start err = %v", err)
	}
	mgr.UpdatePolicy(config.AgentConfig{Enabled: true, HistoryDir: mgr.historyDir()})
	if _, err := mgr.Start(context.Background(), StartRequest{Agent: "omp", Cwd: "/does/not/exist/maidkit"}); err == nil || StatusOf(err) != 400 {
		t.Fatalf("bad cwd err = %v", err)
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Agent: "omp", Cwd: t.TempDir(), Backend: "nope"}); err == nil || StatusOf(err) != 400 {
		t.Fatalf("bad backend err = %v", err)
	}
}

func TestLongPollReturnsWhenEventArrives(t *testing.T) {
	mgr := testManager(t, nil)
	cwd := t.TempDir()
	view, first, err := mgr.Hooks(HookRequest{Agent: "omp", Cwd: cwd, Event: &Event{Kind: EventMessage, Text: "one"}})
	if err != nil {
		t.Fatal(err)
	}
	// A manual hook ID lets us test both hook creation and existing append.
	done := make(chan EventPage, 1)
	go func() {
		page, err := mgr.Events(context.Background(), view.ID, first.Cursor, 2*time.Second)
		if err != nil {
			t.Errorf("long poll: %v", err)
			return
		}
		done <- page
	}()
	time.Sleep(60 * time.Millisecond)
	if _, _, err := mgr.Hooks(HookRequest{SessionID: view.ID, Event: &Event{Kind: EventMessage, Text: "two"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case page := <-done:
		if len(page.Events) != 1 || page.Events[0].Text != "two" {
			t.Fatalf("long poll page = %#v", page)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("long poll did not wake")
	}
	// A timeout with no events returns an empty page at the current cursor.
	empty, err := mgr.Events(context.Background(), view.ID, pageCursor(t, mgr, view.ID), 30*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Events) != 0 {
		t.Fatalf("timeout page = %#v", empty)
	}
}

func pageCursor(t *testing.T, mgr *Manager, id string) uint64 {
	t.Helper()
	view, err := mgr.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return view.Cursor
}

func ExampleHealth() {
	fmt.Println(ModuleVersion)
	// Output: 2
}

func TestCapabilitiesProbeOpenCodeModelsAndVariants(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configJSON := `{"model":"vibesheep/group/primary-models","provider":{"vibesheep":{"models":{"group/primary-models":{"variants":{"low":{},"high":{}}}}}}}`
	if err := os.WriteFile(filepath.Join(configDir, "opencode.json"), []byte(configJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf '%s\n' 'opencode/big-pickle'
  printf '%s\n' 'vibesheep/group/primary-models'
  printf '%s\n' 'INFO this line has spaces and is ignored'
fi
`
	writeExecutable(t, binDir, "opencode", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mgr := testManager(t, nil)
	caps, err := mgr.Capabilities(context.Background(), "opencode", "", true)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if !caps.Available || caps.BinaryPath == "" || len(caps.Models) != 2 {
		t.Fatalf("capabilities = %#v", caps)
	}
	if caps.DefaultModel != "vibesheep/group/primary-models" {
		t.Fatalf("default model = %q", caps.DefaultModel)
	}
	if len(caps.ReasoningEfforts) != 2 || caps.ReasoningEfforts[0] != "low" || caps.ReasoningEfforts[1] != "high" {
		t.Fatalf("efforts = %#v", caps.ReasoningEfforts)
	}
	if len(caps.Models[1].ReasoningEfforts) != 2 || !caps.Models[1].SupportsReasoning {
		t.Fatalf("model option = %#v", caps.Models[1])
	}
}

func TestACPSessionUpdatesHUDAndCommands(t *testing.T) {
	binDir := t.TempDir()
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"name":"Fake ACP","version":"1"}}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp-1"}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello "}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"acp"}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"Read file","kind":"read","status":"in_progress","rawInput":{"path":"a.txt"}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","rawOutput":"data"}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"plan","entries":[{"content":"Plan A","status":"completed"},{"content":"Plan B","status":"in_progress"}]}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"usage_update","used":4000,"size":100000}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"compact","description":"Compact context"}]}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1","update":{"sessionUpdate":"session_info_update","title":"ACP title"}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`
	writeExecutable(t, binDir, "agy", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mgr := testManager(t, nil)
	view, err := mgr.Start(context.Background(), StartRequest{Agent: "antigravity", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("start acp session: %v", err)
	}
	if view.Backend != string(BackendACP) {
		t.Fatalf("backend = %q, want acp", view.Backend)
	}
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "hi"}); err != nil {
		t.Fatalf("input acp: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil || page.State.Status != StatusIdle {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventMessage && event.Role == "assistant" &&
				event.Text == "hello acp" && !event.Streaming {
				return true
			}
		}
		return false
	})
	sessionView, err := mgr.Get(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sessionView.Title != "ACP title" || sessionView.ProviderSessionID != "acp-1" {
		t.Fatalf("acp session = %#v", sessionView)
	}
	if len(sessionView.Commands) != 1 || sessionView.Commands[0].Name != "compact" {
		t.Fatalf("acp commands = %#v", sessionView.Commands)
	}
	if sessionView.HUD == nil || sessionView.HUD.ContextUsed == nil || *sessionView.HUD.ContextUsed != 4000 ||
		sessionView.HUD.ContextWindow == nil || *sessionView.HUD.ContextWindow != 100000 ||
		len(sessionView.HUD.Todos) != 2 || sessionView.HUD.Todos[1].Status != "in_progress" {
		t.Fatalf("acp hud = %#v", sessionView.HUD)
	}
	page := readEventsSince(t, mgr, view.ID, 0)
	var tool Event
	for _, event := range page.Events {
		if event.ID == "tool:c1" {
			tool = event
		}
	}
	if tool.ToolStatus != ToolCompleted || tool.ToolOutput != "data" || tool.Title != "Read file" {
		t.Fatalf("acp tool = %#v", tool)
	}
}

func TestPTYBackendSessionIO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY is unavailable on Windows")
	}
	binDir := t.TempDir()
	script := `#!/bin/sh
printf 'pty-ready\n'
while IFS= read -r line; do
  printf 'pty-echo:%s\n' "$line"
done
`
	writeExecutable(t, binDir, "agy", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mgr := testManager(t, func(cfg *config.AgentConfig) {
		cfg.CaptureInterval = 50 * time.Millisecond
	})
	view, err := mgr.Start(context.Background(), StartRequest{Agent: "antigravity", Cwd: t.TempDir(), Backend: "pty"})
	if err != nil {
		t.Fatalf("start pty session: %v", err)
	}
	if view.Backend != string(BackendPTY) {
		t.Fatalf("backend = %q, want pty", view.Backend)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventTerminal && strings.Contains(event.Text, "pty-ready") {
				return true
			}
		}
		return false
	})
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "hello"}); err != nil {
		t.Fatalf("input pty: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventTerminal && strings.Contains(event.Text, "pty-echo:hello") {
				return true
			}
		}
		return false
	})
	if err := mgr.Delete(view.ID); err != nil {
		t.Fatalf("delete pty session: %v", err)
	}
}

func TestTmuxBackendSessionIO(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "mk-agent-tmux-")
	if err != nil {
		t.Skipf("short tmux socket dir unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("TMUX_TMPDIR", sockDir)
	binDir := t.TempDir()
	script := `#!/bin/sh
printf 'fake-agent-ready\n'
while IFS= read -r line; do
  printf 'echo:%s\n' "$line"
done
`
	writeExecutable(t, binDir, "agy", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	mgr := testManager(t, func(cfg *config.AgentConfig) {
		cfg.CaptureInterval = 30 * time.Millisecond
	})
	view, err := mgr.Start(context.Background(), StartRequest{Agent: "antigravity", Cwd: t.TempDir(), Backend: "tmux"})
	if err != nil {
		t.Fatalf("start tmux session: %v", err)
	}
	if view.Backend != string(BackendTmux) || view.TmuxSession == "" {
		t.Fatalf("unexpected tmux session: %#v", view)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventTerminal && strings.Contains(event.Text, "fake-agent-ready") {
				return true
			}
		}
		return false
	})
	if err := mgr.Input(context.Background(), view.ID, InputRequest{Text: "hello"}); err != nil {
		t.Fatalf("input tmux: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool {
		page, err := mgr.Events(context.Background(), view.ID, 0, 0)
		if err != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == EventTerminal && strings.Contains(event.Text, "echo:hello") {
				return true
			}
		}
		return false
	})
	if err := mgr.Delete(view.ID); err != nil {
		t.Fatalf("delete tmux session: %v", err)
	}
}

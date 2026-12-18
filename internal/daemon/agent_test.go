package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func TestDetectAgentCommandAndTitle(t *testing.T) {
	cases := []struct {
		command string
		args    string
		want    string
	}{
		{"/usr/local/bin/codex", "", "codex"},
		{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js", "claude"},
		{"claude", "--resume", "claude"},
		{"opencode", "", "opencode"},
		{"antigravity-cli", "", "antigravity"},
		{"node", "/opt/oh-my-pi/dist/cli.js", "omp"},
		{"omp", "", "omp"},
		{"pi", "", "pi"},
		{"bash", "-l", ""},
	}
	for _, tc := range cases {
		spec, ok := detectAgentCommand(tc.command, tc.args)
		got := ""
		if ok {
			got = spec.ID
		}
		if got != tc.want {
			t.Errorf("detectAgentCommand(%q, %q) = %q, want %q", tc.command, tc.args, got, tc.want)
		}
	}
	if spec, ok := detectAgentTitle("π Oh My Pi"); !ok || spec.ID != "omp" {
		t.Fatalf("title detection = %v %v, want omp", spec, ok)
	}
	if spec, ok := detectAgentTitle("Claude Code"); !ok || spec.ID != "claude" {
		t.Fatalf("title detection = %v %v, want claude", spec, ok)
	}
}

func TestParseTmuxPaneRowsAndProcesses(t *testing.T) {
	row := "work\t0\t1\t%3\tbash\t/srv/app\t1234\t1\t2\tclaude — session"
	panes := parseTmuxPaneRows(row + "\n")
	if len(panes) != 1 {
		t.Fatalf("panes = %d, want 1", len(panes))
	}
	pane := panes[0]
	if pane.Session != "work" || pane.PaneID != "%3" || pane.PID != 1234 || pane.Title != "claude — session" {
		t.Fatalf("unexpected pane: %+v", pane)
	}
	procs := parseAgentProcRows("  1234  1 bash /bin/bash\n  1250 1234 node /opt/omp/dist/cli.js\n")
	if len(procs) != 2 || procs[1].PPID != 1234 {
		t.Fatalf("unexpected processes: %+v", procs)
	}
	spec, _, ok := detectAgentForPane(pane, procs)
	if !ok || spec.ID != "omp" {
		t.Fatalf("detectAgentForPane = %v %v, want omp", spec, ok)
	}
}

func TestAgentPathSafety(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAgentPath(root, "sub/file.txt"); err != nil {
		t.Fatalf("inside path rejected: %v", err)
	}
	if _, err := resolveAgentPath(root, "../outside"); err == nil {
		t.Fatal("path outside root accepted")
	}
	if _, err := resolveAgentPath(root, "/etc/passwd"); err == nil {
		t.Fatal("absolute path outside root accepted")
	}
	// A symlink inside the root pointing out must be refused.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := resolveAgentPath(root, "link/secret"); err == nil {
		t.Fatal("symlink escape accepted")
	}
}

func TestAgentCompletePreviewUpload(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "readme.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := agentComplete(root, "re", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "readme.md" {
		t.Fatalf("complete entries = %+v", entries)
	}
	preview, err := agentPreviewFile(root, "readme.md")
	if err != nil || preview.Kind != "text" || preview.Text != "hello" {
		t.Fatalf("preview = %+v, err %v", preview, err)
	}
	path, err := agentUploadFile(root, "", "notes.txt", []byte("abc"))
	if err != nil || path != "notes.txt" {
		t.Fatalf("upload = %q, err %v", path, err)
	}
	path2, err := agentUploadFile(root, "", "notes.txt", []byte("def"))
	if err != nil || path2 != "notes-1.txt" {
		t.Fatalf("second upload = %q, err %v", path2, err)
	}
	if _, err := agentUploadFile(root, "", "../escape.txt", []byte("x")); err == nil {
		t.Fatal("unsafe upload name accepted")
	}
}

func TestAgentEventsLongPoll(t *testing.T) {
	manager := newAgentManager(func() config.AgentConfig { return config.AgentConfig{} }, nil)
	defer manager.CloseAll()
	event := manager.appendEvent("hook:test", agentEvent{Kind: "message", Text: "hi"})
	if event.ID != 1 {
		t.Fatalf("event id = %d, want 1", event.ID)
	}
	events, cursor := manager.events(context.Background(), "hook:test", 0, 0)
	if len(events) != 1 || events[0].Text != "hi" || cursor != 1 {
		t.Fatalf("events = %+v cursor=%d", events, cursor)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		manager.appendEvent("hook:test", agentEvent{Kind: "message", Text: "later"})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	events, cursor = manager.events(ctx, "hook:test", 1, time.Second)
	if len(events) != 1 || events[0].Text != "later" || cursor != 2 {
		t.Fatalf("long-poll events = %+v cursor=%d", events, cursor)
	}
}

func agentHTTPTestApp(t *testing.T, enabled bool) *App {
	t.Helper()
	cfg := config.DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:0",
		MetricsSecret:     "metrics-secret",
		RequestTimeout:    time.Second,
		MetricsInterval:   time.Hour,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java"},
		ProcessesLimit:    50,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1 << 20,
		MaxConcurrentRuns: 1,
		Agent:             config.AgentConfig{Enabled: enabled},
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	return app
}

func agentRequest(t *testing.T, method, url, secret string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var decoded map[string]any
	if len(data) > 0 {
		_ = json.Unmarshal(data, &decoded)
	}
	return resp.StatusCode, decoded
}

func TestAgentHTTPModule(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "readme.md"), []byte("hello agent"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := agentHTTPTestApp(t, true)
	base := "http://" + app.ListenAddr()

	if status, _ := agentRequest(t, http.MethodGet, base+"/api/v1/agent/health", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated health status = %d, want 401", status)
	}
	status, health := agentRequest(t, http.MethodGet, base+"/api/v1/agent/health", "metrics-secret", nil)
	if status != http.StatusOK || health["module"] != "maidagent" {
		t.Fatalf("health = %d %+v", status, health)
	}

	// Create a hook session for an Oh My Pi agent in the temp directory.
	status, created := agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"agent": "omp", "title": "hook session", "cwd": root,
	})
	if status != http.StatusOK {
		t.Fatalf("create hook session = %d %+v", status, created)
	}
	sessionID, _ := created["session_id"].(string)
	if sessionID == "" {
		t.Fatal("hook session id missing")
	}
	image := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	status, hooked := agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"session_id": sessionID,
		"event": map[string]any{
			"kind": "message", "role": "assistant", "text": "here is the image",
			"images": []map[string]any{{"mime_type": "image/png", "data_base64": image, "name": "shot.png"}},
		},
	})
	if status != http.StatusOK || hooked["event_id"] == nil {
		t.Fatalf("hook event = %d %+v", status, hooked)
	}
	encodedID := url.PathEscape(sessionID)
	status, page := agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+encodedID+"/events?since=0", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("events = %d %+v", status, page)
	}
	events, _ := page["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events = %+v", page["events"])
	}

	status, listed := agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("sessions = %d %+v", status, listed)
	}
	found := false
	if sessions, ok := listed["sessions"].([]any); ok {
		for _, raw := range sessions {
			if row, ok := raw.(map[string]any); ok && row["id"] == sessionID {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("hook session missing from listing: %+v", listed)
	}

	status, complete := agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+encodedID+"/complete?path=re", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("complete = %d %+v", status, complete)
	}
	status, preview := agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+encodedID+"/preview?path=readme.md", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("preview = %d %+v", status, preview)
	}
	status, uploaded := agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+encodedID+"/files", "metrics-secret", map[string]any{
		"name": "notes.txt", "content": "abc",
	})
	if status != http.StatusOK || uploaded["path"] != "notes.txt" {
		t.Fatalf("upload = %d %+v", status, uploaded)
	}
	status, _ = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+encodedID+"/preview?path=../escape", "metrics-secret", nil)
	if status == http.StatusOK {
		t.Fatal("preview outside the session directory accepted")
	}

	// Disabled module refuses with 403 after authenticating.
	disabled := agentHTTPTestApp(t, false)
	status, body := agentRequest(t, http.MethodGet, "http://"+disabled.ListenAddr()+"/api/v1/agent/sessions", "metrics-secret", nil)
	if status != http.StatusForbidden || body["error"] != "agent module disabled" {
		t.Fatalf("disabled module = %d %+v", status, body)
	}
}

func TestAgentStatusInference(t *testing.T) {
	now := time.Now()
	cases := []struct {
		dead     bool
		activity int64
		want     string
	}{
		{dead: true, activity: now.Unix(), want: "exited"},
		{dead: false, activity: now.Unix(), want: "running"},
		{dead: false, activity: now.Add(-time.Hour).Unix(), want: "idle"},
		{dead: false, activity: now.Add(-agentIdleAfter - time.Second).Unix(), want: "idle"},
		{dead: false, activity: now.Add(-agentIdleAfter + 2*time.Second).Unix(), want: "running"},
		{dead: false, activity: 0, want: "running"},
	}
	for _, tc := range cases {
		if got := agentPaneStatus(tc.dead, tc.activity, now); got != tc.want {
			t.Errorf("agentPaneStatus(dead=%v, activity=%d) = %q, want %q", tc.dead, tc.activity, got, tc.want)
		}
	}
}

func TestAgentHookStatusFromEvents(t *testing.T) {
	events := []agentEvent{
		{Kind: "message", Text: "hello"},
		{Kind: "status", Text: "waiting"},
		{Kind: "message", Text: "later"},
	}
	if got := agentHookStatus(events); got != "waiting" {
		t.Fatalf("agentHookStatus = %q, want waiting", got)
	}
	if got := agentHookStatus(events[:1]); got != "running" {
		t.Fatalf("agentHookStatus without status event = %q, want running", got)
	}
}

func TestParseTmuxPaneRowsExtended(t *testing.T) {
	now := time.Now().Unix()
	row := "work\t0\t1\t%3\tbash\t/srv/app\t1234\t1\t2\t0\t" + strconv.FormatInt(now, 10) + "\tclaude — session"
	panes := parseTmuxPaneRows(row + "\n")
	if len(panes) != 1 {
		t.Fatalf("panes = %d, want 1", len(panes))
	}
	pane := panes[0]
	if pane.Dead || pane.Activity != now || pane.Title != "claude — session" {
		t.Fatalf("unexpected extended pane: %+v", pane)
	}
	if status := agentPaneStatus(pane.Dead, pane.Activity, time.Now()); status != "running" {
		t.Fatalf("status = %q, want running", status)
	}
	// A legacy row (10 fields) still parses with dead=false, activity=0.
	legacy := "work\t0\t1\t%3\tbash\t/srv/app\t1234\t1\t2\ttitled pane"
	panes = parseTmuxPaneRows(legacy + "\n")
	if len(panes) != 1 || panes[0].Dead || panes[0].Activity != 0 || panes[0].Title != "titled pane" {
		t.Fatalf("unexpected legacy pane: %+v", panes)
	}
}

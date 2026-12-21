package daemon

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func agentDaemon(t *testing.T, mutate func(*config.DaemonConfig)) (*App, string) {
	t.Helper()
	historyDir := t.TempDir()
	cfg := config.DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:0",
		MetricsSecret:     "metrics-secret",
		RequestTimeout:    10 * time.Second,
		MetricsInterval:   time.Hour,
		StreamInterval:    time.Second,
		AuditPath:         filepath.Join(t.TempDir(), "audit.jsonl"),
		Runtimes:          []string{"java"},
		ProcessesLimit:    50,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      65536,
		MaxConcurrentRuns: 1,
		Agent: config.AgentConfig{
			Enabled:         true,
			HistoryDir:      historyDir,
			MaxSessions:     8,
			CaptureInterval: 100 * time.Millisecond,
		},
	}
	if mutate != nil {
		mutate(&cfg)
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
	return app, "http://" + app.ListenAddr()
}

func TestAgentHTTPAuthAndDisabled(t *testing.T) {
	_, base := agentDaemon(t, nil)
	status, body := agentRequest(t, http.MethodGet, base+"/api/v1/agent/health", "", nil)
	if status != http.StatusUnauthorized || body["error"] != "unauthorized" {
		t.Fatalf("anonymous health = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/health", "metrics-secret", nil)
	if status != http.StatusOK || body["ok"] != true || body["version"] != float64(2) {
		t.Fatalf("health = %d %v", status, body)
	}
	agents, _ := body["agents"].([]any)
	if len(agents) == 0 {
		t.Fatalf("health catalog = %v", body)
	}

	_, disabledBase := agentDaemon(t, func(cfg *config.DaemonConfig) {
		cfg.Agent.Enabled = false
	})
	status, body = agentRequest(t, http.MethodGet, disabledBase+"/api/v1/agent/health", "metrics-secret", nil)
	if status != http.StatusForbidden || body["error"] != "agent module disabled" {
		t.Fatalf("disabled health = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, disabledBase+"/api/v1/agent/health", "wrong", nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong secret health = %d %v", status, body)
	}
}

func TestAgentHTTPHookEventsFilesAndDelete(t *testing.T) {
	_, base := agentDaemon(t, nil)
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "src", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	status, body := agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"agent": "omp", "cwd": cwd, "title": "Hook test",
		"event": map[string]any{"kind": "message", "role": "assistant", "text": "hello"},
	})
	if status != http.StatusOK || body["ok"] != true {
		t.Fatalf("hooks create = %d %v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	id, _ := session["id"].(string)
	if id == "" || session["backend"] != "hook" {
		t.Fatalf("hook session = %v", session)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/events?since=0&wait=100ms", "metrics-secret", nil)
	if status != http.StatusOK || body["ok"] != true {
		t.Fatalf("events = %d %v", status, body)
	}
	events, _ := body["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events = %v", body)
	}
	cursor := int(body["cursor"].(float64))

	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"session_id": id, "kind": "status", "text": "waiting",
	})
	if status != http.StatusOK {
		t.Fatalf("hook append = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id, "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("session get = %d %v", status, body)
	}
	session, _ = body["session"].(map[string]any)
	if session["status"] != "waiting" {
		t.Fatalf("session status = %v", session)
	}

	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/events?since="+itoa(cursor)+"&wait=100ms", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("events after = %d %v", status, body)
	}
	events, _ = body["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("new event = %v", body)
	}

	// Completion, preview and upload are confined to the session directory.
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/complete?path=src/ma", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("complete = %d %v", status, body)
	}
	entries, _ := body["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %v", body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/fs/list?path="+urlQuery(cwd), "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("fs list = %d %v", status, body)
	}
	fsEntries, _ := body["entries"].([]any)
	if len(fsEntries) < 2 {
		t.Fatalf("fs entries = %v", body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/fs/complete?cwd="+urlQuery(cwd)+"&path=src/ma", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("fs complete = %d %v", status, body)
	}
	fsComplete, _ := body["entries"].([]any)
	if len(fsComplete) != 1 {
		t.Fatalf("fs complete entries = %v", body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/fs/list?path=relative", "metrics-secret", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("relative fs list = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/complete?path=../", "metrics-secret", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("traversal complete = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/preview?path=src%2Fmain.go", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("preview = %d %v", status, body)
	}
	file, _ := body["file"].(map[string]any)
	if file["kind"] != "text" || file["text"] != "package main\n" {
		t.Fatalf("preview file = %v", file)
	}
	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+id+"/files", "metrics-secret", map[string]any{
		"name": "upload.txt", "dir": "", "content_base64": base64.StdEncoding.EncodeToString([]byte("uploaded")),
	})
	if status != http.StatusOK || body["path"] != "upload.txt" {
		t.Fatalf("upload = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/git/status", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("git status = %d %v", status, body)
	}

	status, body = agentRequest(t, http.MethodDelete, base+"/api/v1/agent/sessions/"+id, "metrics-secret", nil)
	if status != http.StatusOK || body["ok"] != true {
		t.Fatalf("delete = %d %v", status, body)
	}
	status, _ = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id, "metrics-secret", nil)
	if status != http.StatusNotFound {
		t.Fatalf("get after delete = %d", status)
	}
}

func TestAgentHTTPEventsSSE(t *testing.T) {
	_, base := agentDaemon(t, nil)
	cwd := t.TempDir()
	status, body := agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"agent": "omp", "cwd": cwd, "title": "SSE test",
		"event": map[string]any{"kind": "message", "role": "assistant", "text": "hello"},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks create = %d %v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	id, _ := session["id"].(string)
	if id == "" {
		t.Fatalf("hook session = %v", session)
	}
	request, err := http.NewRequest(http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/stream?since=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer metrics-secret")
	request.Header.Set("Accept", "text/event-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", response.StatusCode)
	}
	if ct := response.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream Content-Type = %q", ct)
	}
	reader := bufio.NewReader(response.Body)
	event, data := readSSEFrame(t, reader, 2*time.Second)
	if event != "hello" {
		t.Fatalf("first frame = %q %s", event, data)
	}
	event, data = readSSEFrame(t, reader, 2*time.Second)
	if event != "events" {
		t.Fatalf("events frame = %q %s", event, data)
	}
	var page struct {
		Cursor uint64 `json:"cursor"`
		Events []struct {
			Text string `json:"text"`
		} `json:"events"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("events payload: %v (%s)", err, data)
	}
	if len(page.Events) != 1 || page.Events[0].Text != "hello" {
		t.Fatalf("events payload = %s", data)
	}
}

func TestAgentHTTPOpenCodeSessionLifecycle(t *testing.T) {
	binDir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' '{"type":"session.updated","sessionID":"oc-http","info":{"title":"HTTP OpenCode"}}'
printf '%s\n' '{"type":"text","sessionID":"oc-http","part":{"id":"t1","text":"done over http"}}'
`
	path := filepath.Join(binDir, "opencode")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, base := agentDaemon(t, nil)
	cwd := t.TempDir()
	status, body := agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions", "metrics-secret", map[string]any{
		"agent": "opencode", "cwd": cwd,
	})
	if status != http.StatusOK {
		t.Fatalf("start = %d %v", status, body)
	}
	session, _ := body["session"].(map[string]any)
	id, _ := session["id"].(string)
	if id == "" || session["backend"] != "structured" {
		t.Fatalf("session = %v", session)
	}
	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+id+"/input", "metrics-secret", map[string]any{
		"text": "run",
	})
	if status != http.StatusOK {
		t.Fatalf("input = %d %v", status, body)
	}
	cursor := 0
	found := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !found {
		status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/events?since="+itoa(cursor)+"&wait=1s", "metrics-secret", nil)
		if status != http.StatusOK {
			t.Fatalf("events = %d %v", status, body)
		}
		if c, ok := body["cursor"].(float64); ok {
			cursor = int(c)
		}
		events, _ := body["events"].([]any)
		for _, raw := range events {
			event, _ := raw.(map[string]any)
			if event["kind"] == "message" && event["text"] == "done over http" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("never saw opencode message; body = %v", body)
	}
	// Wait for status to settle to idle and provider session id to be captured.
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id, "metrics-secret", nil)
		session, _ = body["session"].(map[string]any)
		if session["status"] == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session never went idle: %v", session)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if session["provider_session_id"] != "oc-http" || session["title"] != "HTTP OpenCode" {
		t.Fatalf("session state = %v", session)
	}
	status, body = agentRequest(t, http.MethodPatch, base+"/api/v1/agent/sessions/"+id+"/config", "metrics-secret", map[string]any{
		"model": "provider/model", "reasoning_effort": "high",
	})
	if status != http.StatusOK {
		t.Fatalf("config = %d %v", status, body)
	}
	session, _ = body["session"].(map[string]any)
	if session["model"] != "provider/model" || session["reasoning_effort"] != "high" {
		t.Fatalf("configured session = %v", session)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions/"+id+"/commands", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("commands = %d %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/capabilities?agent=opencode&cwd="+cwd+"&refresh=1", "metrics-secret", nil)
	if status != http.StatusOK || body["ok"] != true {
		t.Fatalf("capabilities = %d %v", status, body)
	}
	caps, _ := body["capabilities"].([]any)
	if len(caps) != 1 {
		t.Fatalf("capabilities payload = %v", body)
	}
	firstCap, _ := caps[0].(map[string]any)
	if firstCap["agent"] != "opencode" || firstCap["available"] != true {
		t.Fatalf("capability = %v", firstCap)
	}
}

func TestAgentHTTPArchiveAckQueueAndPermissions(t *testing.T) {
	_, base := agentDaemon(t, nil)

	// Create a hook session.
	status, body := agentRequest(t, http.MethodPost, base+"/api/v1/agent/hooks", "metrics-secret", map[string]any{
		"agent": "claude",
		"title": "Paseo Parity Test",
		"cwd":   t.TempDir(),
	})
	if status != http.StatusOK {
		t.Fatalf("hooks status = %d body = %v", status, body)
	}
	id, _ := body["session_id"].(string)
	if id == "" {
		t.Fatalf("missing session_id: %v", body)
	}

	// List pending permissions (empty initially).
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/permissions", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("permissions status = %d body = %v", status, body)
	}
	perms, _ := body["permissions"].([]any)
	if len(perms) != 0 {
		t.Fatalf("expected 0 pending permissions, got %v", perms)
	}

	// Archive hides session from default list, but ?include_archived=true returns it.
	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+id+"/archive", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("archive status = %d body = %v", status, body)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("sessions status = %d body = %v", status, body)
	}
	hasSession := func(list []any, target string) bool {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok && m["id"] == target {
				return true
			}
		}
		return false
	}
	if list, _ := body["sessions"].([]any); hasSession(list, id) {
		t.Fatalf("archived session %s leaked into default list", id)
	}
	status, body = agentRequest(t, http.MethodGet, base+"/api/v1/agent/sessions?include_archived=true", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("sessions include_archived status = %d body = %v", status, body)
	}
	if list, _ := body["sessions"].([]any); !hasSession(list, id) {
		t.Fatalf("expected session %s with include_archived=true", id)
	}

	// Unarchive brings it back.
	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+id+"/unarchive", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("unarchive status = %d body = %v", status, body)
	}

	// Ack attention and clear queue succeed.
	status, body = agentRequest(t, http.MethodPost, base+"/api/v1/agent/sessions/"+id+"/ack", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("ack status = %d body = %v", status, body)
	}
	status, body = agentRequest(t, http.MethodDelete, base+"/api/v1/agent/sessions/"+id+"/queue", "metrics-secret", nil)
	if status != http.StatusOK {
		t.Fatalf("queue clear status = %d body = %v", status, body)
	}
}

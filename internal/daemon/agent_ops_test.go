package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/cloud"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	maidcafedb "src.solsynth.dev/solsynth/maidcafe/internal/database"
)

func testAgentApp(t *testing.T, workspace string, policy config.AgentConfig) *App {
	t.Helper()
	policy.Enabled = true
	policy.Cwd = workspace
	if len(policy.AllowedAgents) == 0 {
		policy.AllowedAgents = []string{"opencode", "codex", "claude", "pi", "omp"}
	}
	cfg := config.DaemonConfig{Agent: policy}
	app := &App{cfg: cfg, logger: slog.Default()}
	app.rt.Store(newReloadableConfig(cfg))
	app.agent = newAgentManager(func() config.AgentConfig { return app.rt.Load().agent }, nil)
	app.agentOps = make(map[string]context.CancelFunc)
	return app
}

func installFakeHarness(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestAgentOperationOnceRunsWithoutSession(t *testing.T) {
	workspace := t.TempDir()
	installFakeHarness(t, "opencode", `if [ "$1" = "run" ] && [ "$2" = "sleep" ]; then sleep 5; fi; printf 'one-shot-ok %s' "$*"`)
	app := testAgentApp(t, workspace, config.AgentConfig{})
	defer app.agent.CloseAll()

	outcome := app.executeAgentOperation(context.Background(), agentOperation{
		ID: "op-1", Kind: "once",
		Payload: json.RawMessage(`{"agent":"opencode","prompt":"investigate","cwd":"."}`),
	})
	if outcome.Status != "completed" {
		t.Fatalf("once outcome = %#v", outcome)
	}
	var result agentOnceResult
	if err := json.Unmarshal([]byte(outcome.ResultJSON), &result); err != nil {
		t.Fatalf("decode result %q: %v", outcome.ResultJSON, err)
	}
	if !strings.Contains(result.Output, "one-shot-ok") || !strings.Contains(result.Output, "investigate") {
		t.Fatalf("output = %q", result.Output)
	}
	if result.ExitCode != 0 || result.TimedOut {
		t.Fatalf("result = %#v", result)
	}

	// Relative cwd escapes are refused before any process starts.
	escape := app.executeAgentOperation(context.Background(), agentOperation{
		ID: "op-2", Kind: "once",
		Payload: json.RawMessage(`{"agent":"opencode","prompt":"x","cwd":"../outside"}`),
	})
	if escape.Status != "failed" || !strings.Contains(escape.Error, "outside") {
		t.Fatalf("escape outcome = %#v", escape)
	}

	// Harnesses without a one-shot template are refused.
	unsupported := app.executeAgentOperation(context.Background(), agentOperation{
		ID: "op-3", Kind: "once",
		Payload: json.RawMessage(`{"agent":"pi","prompt":"x"}`),
	})
	if unsupported.Status != "failed" || !strings.Contains(unsupported.Error, "one-shot") {
		t.Fatalf("unsupported outcome = %#v", unsupported)
	}

	// Timeout kills the process and reports failure with partial result.
	timedOut := app.executeAgentOperation(context.Background(), agentOperation{
		ID: "op-4", Kind: "once", TimeoutSeconds: 1,
		Payload: json.RawMessage(`{"agent":"opencode","prompt":"sleep","timeout_seconds":1}`),
	})
	if timedOut.Status != "failed" || !strings.Contains(timedOut.Error, "timed out") {
		t.Fatalf("timeout outcome = %#v", timedOut)
	}

	// List works with no sessions and reports tmux availability.
	list := app.executeAgentOperation(context.Background(), agentOperation{ID: "op-5", Kind: "list", Payload: json.RawMessage(`{}`)})
	if list.Status != "completed" || !strings.Contains(list.ResultJSON, `"sessions"`) {
		t.Fatalf("list outcome = %#v", list)
	}
}

func TestAgentOperationRequiresEnabledModule(t *testing.T) {
	workspace := t.TempDir()
	app := testAgentApp(t, workspace, config.AgentConfig{})
	app.rt.Store(newReloadableConfig(config.DaemonConfig{Agent: config.AgentConfig{Enabled: false, Cwd: workspace}}))
	outcome := app.executeAgentOperation(context.Background(), agentOperation{ID: "op-1", Kind: "list", Payload: json.RawMessage(`{}`)})
	if outcome.Status != "failed" || !strings.Contains(outcome.Error, "disabled") {
		t.Fatalf("disabled outcome = %#v", outcome)
	}
}

type testWorkspaceClient struct{}

func (testWorkspaceClient) IsMemberWithRole(context.Context, string, string, []int32) (bool, error) {
	return true, nil
}

func (testWorkspaceClient) GetPlanQuota(context.Context, string) (map[string]int64, error) {
	return map[string]int64{"max_daemons": 10}, nil
}

func TestAgentRelayGRPCRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := maidcafedb.NewSQLite()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	cloudSvc := cloud.NewService(db, nil, testWorkspaceClient{})
	go cloudSvc.RunAgentRelay(ctx)
	created, err := cloudSvc.CreateDaemon(ctx, "account-a", "ws-a", "workstation")
	if err != nil {
		t.Fatal(err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := cloud.NewPublicGRPCServer(cloudSvc)
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	workspace := t.TempDir()
	installFakeHarness(t, "opencode", `printf 'relay-ok %s' "$*"`)
	app := testAgentApp(t, workspace, config.AgentConfig{})
	defer app.agent.CloseAll()
	app.cfg.ID = created.ID
	app.cfg.CloudSecret = created.Secret
	app.cfg.CloudGRPCURL = lis.Addr().String()
	app.cfg.CloudGRPCTLS = false
	app.cfg.CloudTransport = "grpc"
	relay := newAgentRelay(app)
	if relay == nil {
		t.Fatal("agent relay was not constructed")
	}
	go relay.Run(ctx)

	op, err := cloudSvc.EnqueueAgentOperation(ctx, "account-a", "ws-a", created.ID, "once", []byte(`{"agent":"opencode","prompt":"probe"}`), 10)
	if err != nil {
		t.Fatal(err)
	}
	done, err := cloudSvc.WaitAgentOperation(ctx, "account-a", op.ID, 10*time.Second)
	if err != nil {
		t.Fatalf("wait operation: %v", err)
	}
	if done.Status != "completed" || !strings.Contains(string(done.Result), "relay-ok") {
		t.Fatalf("operation result = %#v", done)
	}
}

func TestAgentOperationDaemonCapabilities(t *testing.T) {
	rootDir := t.TempDir()
	sampleFile := filepath.Join(rootDir, "hello.txt")
	if err := os.WriteFile(sampleFile, []byte("hello maidcafe"), 0o644); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	cfg := config.DaemonConfig{
		ID:                "host-full",
		Transport:         "http",
		Listen:            "127.0.0.1:0",
		MetricsSecret:     "secret",
		RequestTimeout:    time.Second,
		MetricsInterval:   time.Hour,
		StreamInterval:    time.Second,
		AuditPath:         auditPath,
		Runtimes:          []string{"java"},
		ProcessesLimit:    10,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1024 * 1024,
		MaxConcurrentRuns: 2,
		Files: config.FilesConfig{
			Enabled:    true,
			AllowWrite: true,
			Roots:      []config.FilesRootConfig{{Path: rootDir}},
		},
	}
	app, err := NewApp(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// File roots & list & read work even when agent module is disabled.
	rootsOut := app.executeAgentOperation(ctx, agentOperation{ID: "op-roots", Kind: "files.roots", Payload: json.RawMessage(`{}`)})
	if rootsOut.Status != "completed" || !strings.Contains(rootsOut.ResultJSON, rootDir) {
		t.Fatalf("files.roots = %#v", rootsOut)
	}

	listOut := app.executeAgentOperation(ctx, agentOperation{
		ID: "op-list", Kind: "files.list",
		Payload: json.RawMessage(`{"path":` + mustJSON(t, rootDir) + `}`),
	})
	if listOut.Status != "completed" || !strings.Contains(listOut.ResultJSON, "hello.txt") {
		t.Fatalf("files.list = %#v", listOut)
	}

	// Metrics and health snapshots work via relay.
	metricsOut := app.executeAgentOperation(ctx, agentOperation{ID: "op-metrics", Kind: "metrics.snapshot", Payload: json.RawMessage(`{}`)})
	if metricsOut.Status != "completed" || !strings.Contains(metricsOut.ResultJSON, `"cpu_percent"`) {
		t.Fatalf("metrics.snapshot = %#v", metricsOut)
	}
	healthOut := app.executeAgentOperation(ctx, agentOperation{ID: "op-health", Kind: "health.snapshot", Payload: json.RawMessage(`{}`)})
	if healthOut.Status != "completed" || !strings.Contains(healthOut.ResultJSON, `"status"`) {
		t.Fatalf("health.snapshot = %#v", healthOut)
	}

	// Tasks list works via relay.
	tasksOut := app.executeAgentOperation(ctx, agentOperation{ID: "op-tasks", Kind: "tasks.list", Payload: json.RawMessage(`{"limit":5}`)})
	if tasksOut.Status != "completed" || !strings.Contains(tasksOut.ResultJSON, `"tasks"`) {
		t.Fatalf("tasks.list = %#v", tasksOut)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

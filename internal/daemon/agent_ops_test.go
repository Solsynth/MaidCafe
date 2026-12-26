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

func testAgentApp(t *testing.T, policy config.AgentConfig) *App {
	t.Helper()
	policy.Enabled = true
	cfg := config.DaemonConfig{Agent: policy}
	app := &App{
		cfg:         cfg,
		logger:      slog.Default(),
		paseoBridge: newPaseoBridge(slog.Default()),
		agentOps:    make(map[string]context.CancelFunc),
	}
	app.rt.Store(newReloadableConfig(cfg))
	return app
}

func TestAgentOperationRequiresEnabledModule(t *testing.T) {
	app := testAgentApp(t, config.AgentConfig{})
	app.rt.Store(newReloadableConfig(config.DaemonConfig{Agent: config.AgentConfig{Enabled: false}}))
	outcome := app.executeAgentOperation(context.Background(), agentOperation{ID: "op-1", Kind: "paseo.agents.list", Payload: json.RawMessage(`{}`)})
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

	app := testAgentApp(t, config.AgentConfig{})
	defer app.paseoBridge.CloseAll()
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

	op, err := cloudSvc.EnqueueAgentOperation(ctx, "account-a", "ws-a", created.ID, "paseo.bridge.status", []byte(`{}`), 10)
	if err != nil {
		t.Fatal(err)
	}
	done, err := cloudSvc.WaitAgentOperation(ctx, "account-a", op.ID, 10*time.Second)
	if err != nil {
		t.Fatalf("wait operation: %v", err)
	}
	if done.Status != "completed" || !strings.Contains(string(done.Result), `"connected":false`) {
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

package daemon

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func moduleTestConfig(modules config.ModulesConfig) config.DaemonConfig {
	return config.DaemonConfig{
		ID:                "host-modules",
		Transport:         "http",
		Listen:            "127.0.0.1:0",
		MetricsSecret:     "metrics-secret",
		RequestTimeout:    time.Second,
		MetricsInterval:   time.Hour,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java"},
		ProcessesLimit:    50,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1024,
		MaxConcurrentRuns: 1,
		Modules:           modules,
	}
}

func TestDaemonModuleSelectionGatesResourcesAndRoutes(t *testing.T) {
	cfg := moduleTestConfig(config.ModulesConfig{Enabled: []string{"metrics"}})
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if app.metrics == nil || app.containers != nil || app.agent != nil || app.agentMgr != nil ||
		app.terminal != nil || app.ops != nil || app.jobs != nil || app.priv != nil ||
		app.logs != nil || app.audit != nil || app.selfUpdate != nil || app.updateCheck != nil ||
		app.relay != nil || app.agentRelay != nil || app.hub != nil {
		t.Fatalf("unexpected components for metrics-only daemon: %+v", app)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)
	base := "http://" + app.ListenAddr()
	get := func(path string) int {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer metrics-secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := get("/health"); status != http.StatusOK {
		t.Fatalf("/health = %d, want 200", status)
	}
	if status := get("/api/v1/metrics"); status != http.StatusOK {
		t.Fatalf("/api/v1/metrics = %d, want 200", status)
	}
	for _, path := range []string{
		"/api/v1/stream",
		"/api/v1/containers",
		"/api/v1/systemd",
		"/api/v1/agent/health",
		"/api/v1/terminal/sessions",
		"/api/v1/files/roots",
		"/api/v1/audit",
		"/api/v1/self-update",
	} {
		if status := get(path); status != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404 for metrics-only daemon", path, status)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/actions/backup", strings.NewReader("{}"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled webhook action route = %d, want 404", resp.StatusCode)
	}
}

func TestDaemonModuleSelectionCanRunOnlyAgent(t *testing.T) {
	cfg := moduleTestConfig(config.ModulesConfig{Enabled: []string{"agent"}})
	cfg.Agent.Enabled = true
	// A disabled metrics collector must not try to open its history path.
	cfg.MetricsHistoryPath = "/dev/null/metrics"
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if app.metrics != nil || app.containers != nil || app.terminal != nil || app.ops != nil ||
		app.agent == nil || app.agentMgr == nil || app.hub != nil {
		t.Fatalf("unexpected components for agent-only daemon: %+v", app)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)
	base := "http://" + app.ListenAddr()
	req, err := http.NewRequest(http.MethodGet, base+"/api/v1/agent/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer metrics-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent health = %d, want 200", resp.StatusCode)
	}
	req, err = http.NewRequest(http.MethodGet, base+"/api/v1/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer metrics-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled metrics route = %d, want 404", resp.StatusCode)
	}
}

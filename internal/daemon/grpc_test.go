package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemonpb"
)

func grpcTestConfig(t *testing.T, dir, socket string) config.DaemonConfig {
	t.Helper()
	configPath := filepath.Join(dir, "config.toml")
	if err := writeTestConfigFile(t, configPath); err != nil {
		t.Fatal(err)
	}
	return config.DaemonConfig{
		ID:                "grpc-host",
		Version:           "v9.9.9",
		Transport:         "http",
		Listen:            "127.0.0.1:0",
		Socket:            socket,
		MetricsSecret:     "metrics-secret",
		MetricsInterval:   time.Hour,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java"},
		ProcessesLimit:    50,
		RequestTimeout:    5 * time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1 << 20,
		MaxConcurrentRuns: 1,
		AuditPath:         filepath.Join(dir, "audit.jsonl"),
		ActionsDir:        filepath.Join(dir, "actions"),
		AlarmsDir:         filepath.Join(dir, "alarms"),
		JobsDir:           filepath.Join(dir, "jobs"),
		LogAlertsDir:      filepath.Join(dir, "log-alerts"),
	}
}

func writeTestConfigFile(t *testing.T, path string) error {
	t.Helper()
	return os.WriteFile(path, []byte("[daemon]\nid = \"grpc-host\"\nversion = \"v9.9.9\"\nmetricsSecret = \"metrics-secret\"\n"), 0o600)
}

func dialUnixGRPC(t *testing.T, socket string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(
		"passthrough:///daemon",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestGRPCUnixSocketInfoHealthAndInvoke(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "daemon.sock")
	cfg := grpcTestConfig(t, dir, socket)
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.SetConfigPath(filepath.Join(dir, "config.toml"))
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)

	conn := dialUnixGRPC(t, socket)
	client := daemonpb.NewDaemonServiceClient(conn)

	// Unauthenticated calls are refused with Unauthenticated.
	if _, err := client.Health(ctx, &daemonpb.Empty{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated health error = %v, want Unauthenticated", err)
	}

	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer metrics-secret")
	health, err := client.Health(authCtx, &daemonpb.Empty{})
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if !health.GetOk() || health.GetId() != "grpc-host" || health.GetVersion() != "v9.9.9" {
		t.Fatalf("health = %+v", health)
	}

	info, err := client.Info(authCtx, &daemonpb.InfoRequest{})
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(info.GetJson(), &doc); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if doc["source"] != "daemon" || doc["socket"] != socket || doc["version"] != "v9.9.9" {
		t.Fatalf("info doc = %s", info.GetJson())
	}
	loaded, _ := doc["loaded"].(map[string]any)
	if loaded == nil || loaded["id"] != "grpc-host" {
		t.Fatalf("info loaded = %#v", doc["loaded"])
	}

	// Generic gateway reaches an existing HTTP route with the same auth.
	response, err := client.Invoke(authCtx, &daemonpb.ApiRequest{Method: "GET", Path: "/api/v1/runtimes"})
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if response.GetStatus() != 200 {
		t.Fatalf("invoke status = %d body=%s", response.GetStatus(), response.GetBody())
	}
	// Without auth the gateway preserves the HTTP 401 status for callers.
	unauthorized, err := client.Invoke(ctx, &daemonpb.ApiRequest{Method: "GET", Path: "/api/v1/runtimes"})
	if err != nil {
		t.Fatalf("invoke unauthorized: %v", err)
	}
	if unauthorized.GetStatus() != 401 {
		t.Fatalf("invoke unauthorized status = %d", unauthorized.GetStatus())
	}
}

func TestGRPCTCPMultiplexedOnHTTPListener(t *testing.T) {
	dir := t.TempDir()
	cfg := grpcTestConfig(t, dir, filepath.Join(dir, "daemon.sock"))
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)

	conn, err := grpc.NewClient(app.ListenAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := daemonpb.NewDaemonServiceClient(conn)
	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer metrics-secret")
	if _, err := client.Health(authCtx, &daemonpb.Empty{}); err != nil {
		t.Fatalf("health over TCP h2c: %v", err)
	}
}

func TestGRPCStreamEventsHelloAndBroadcast(t *testing.T) {
	dir := t.TempDir()
	cfg := grpcTestConfig(t, dir, filepath.Join(dir, "daemon.sock"))
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)

	conn := dialUnixGRPC(t, cfg.Socket)
	client := daemonpb.NewDaemonServiceClient(conn)
	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer metrics-secret")
	stream, err := client.StreamEvents(authCtx, &daemonpb.StreamEventsRequest{Events: []string{"metric"}})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if hello.GetEvent() != "hello" {
		t.Fatalf("first event = %q", hello.GetEvent())
	}
	deadline := time.Now().Add(2 * time.Second)
	for app.hub.Subscribers("metric") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	app.hub.Broadcast("metric", []byte(`{"cpu_percent":1}`))
	frame, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if frame.GetEvent() != "metric" || string(frame.GetData()) != `{"cpu_percent":1}` {
		t.Fatalf("frame = %q %s", frame.GetEvent(), frame.GetData())
	}
}

func TestGRPCTCPStreamSurvivesRequestTimeout(t *testing.T) {
	dir := t.TempDir()
	cfg := grpcTestConfig(t, dir, filepath.Join(dir, "daemon.sock"))
	cfg.RequestTimeout = 400 * time.Millisecond
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)

	conn, err := grpc.NewClient(app.ListenAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := daemonpb.NewDaemonServiceClient(conn)
	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer metrics-secret")
	stream, err := client.StreamEvents(authCtx, &daemonpb.StreamEventsRequest{Events: []string{"metric"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for app.hub.Subscribers("metric") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(700 * time.Millisecond)
	app.hub.Broadcast("metric", []byte(`{"cpu_percent":2}`))
	frame, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream broke after HTTP request timeout: %v", err)
	}
	if frame.GetEvent() != "metric" {
		t.Fatalf("frame = %q", frame.GetEvent())
	}
}

func TestGRPCTerminalInteractiveSession(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "daemon.sock")
	cfg := grpcTestConfig(t, dir, socket)
	cfg.Terminal = config.TerminalConfig{
		Enabled:     true,
		Shells:      []string{"/bin/sh"},
		MaxSessions: 1,
		IdleTimeout: time.Minute,
		MaxLifetime: time.Minute,
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer app.Shutdown(ctx)

	conn := dialUnixGRPC(t, socket)
	client := daemonpb.NewDaemonServiceClient(conn)
	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer metrics-secret")
	stream, err := client.Terminal(authCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&daemonpb.TerminalClientMessage{
		Frame: &daemonpb.TerminalClientMessage_Open{
			Open: &daemonpb.TerminalOpen{Shell: "/bin/sh", Cols: 80, Rows: 24},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	helloSeen := false
	for {
		message, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("terminal stream: %v (output %q)", err, output.String())
		}
		if text, ok := message.GetFrame().(*daemonpb.TerminalServerMessage_Text); ok {
			var frame struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(text.Text), &frame) == nil {
				if frame.Type == "hello" {
					helloSeen = true
					if err := stream.Send(&daemonpb.TerminalClientMessage{
						Frame: &daemonpb.TerminalClientMessage_Input{Input: []byte("echo grpc-hi\nexit\n")},
					}); err != nil {
						t.Fatal(err)
					}
				}
				if frame.Type == "exit" {
					break
				}
			}
		} else if chunk, ok := message.GetFrame().(*daemonpb.TerminalServerMessage_Output); ok {
			output.Write(chunk.Output)
		}
	}
	if !helloSeen {
		t.Fatal("no terminal hello frame")
	}
	if !strings.Contains(output.String(), "grpc-hi") {
		t.Fatalf("terminal output = %q, want grpc-hi", output.String())
	}
}

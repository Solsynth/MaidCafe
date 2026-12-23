package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemonpb"
)

const (
	defaultConfigPath = "/etc/maidcafe/config.toml"
	defaultSocketPath = "/run/maidcafe/daemon.sock"
)

// commonFlags are shared by every subcommand.
type commonFlags struct {
	config  string
	socket  string
	secret  string
	json    bool
	noColor bool
}

type connection struct {
	conn   *grpc.ClientConn
	client daemonpb.DaemonServiceClient
	secret string
}

func resolveConfigPath(flagValue string) string {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv("CONFIG_PATH")); value != "" {
		return value
	}
	return defaultConfigPath
}

// resolveConnection resolves socket/secret from flags, environment and the
// daemon config file. The config load is best-effort: a host where the file is
// unreadable can still use --socket/--secret, and a stopped daemon can still
// be reported by mcc info.
func resolveConnection(flags commonFlags) (socketPath, secret string, cfg *config.Config, configPath string) {
	configPath = resolveConfigPath(flags.config)
	if loaded, err := config.Load(configPath); err == nil {
		cfg = loaded
	}
	socketPath = strings.TrimSpace(flags.socket)
	if socketPath == "" {
		socketPath = strings.TrimSpace(os.Getenv("MAIDCAFE_SOCKET"))
	}
	if socketPath == "" && cfg != nil {
		socketPath = strings.TrimSpace(cfg.Daemon.Socket)
	}
	if socketPath == "" {
		socketPath = defaultSocketPath
	}
	secret = strings.TrimSpace(flags.secret)
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("MAIDCAFE_SECRET"))
	}
	if secret == "" && cfg != nil {
		secret = strings.TrimSpace(cfg.Daemon.MetricsSecret)
	}
	return socketPath, secret, cfg, configPath
}

func dial(socketPath string) (*connection, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil, fmt.Errorf("daemon socket path is empty")
	}
	conn, err := grpc.NewClient(
		"passthrough:///maidcafe",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", socketPath, err)
	}
	return &connection{
		conn:   conn,
		client: daemonpb.NewDaemonServiceClient(conn),
	}, nil
}

func (c *connection) close() {
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

func authContext(parent context.Context, secret string, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	if strings.TrimSpace(secret) != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+strings.TrimSpace(secret))
	}
	return ctx, cancel
}

func prettyJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func grpcErrorMessage(err error) string {
	message := err.Error()
	message = strings.TrimPrefix(message, "rpc error: code = ")
	// grpc formats errors as "rpc error: code = Code desc = message".
	if index := strings.Index(message, " desc = "); index >= 0 {
		message = message[index+len(" desc = "):]
	}
	if message == "" {
		return err.Error()
	}
	return message
}

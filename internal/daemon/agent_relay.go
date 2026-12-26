package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/relaypb"
)

const (
	agentRelayHTTPInterval = time.Second
	agentRelayHTTPWindow   = 15 * time.Second
	agentRelayMaxBackoff   = 30 * time.Second
)

type agentOperationWire struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"`
	Payload        json.RawMessage `json:"payload"`
	TimeoutSeconds int             `json:"timeout_seconds"`
}

type agentRelay struct {
	app    *App
	cfg    config.DaemonConfig
	logger *slog.Logger
}

func newAgentRelay(app *App) *agentRelay {
	if app == nil {
		return nil
	}
	cfg := app.cfg
	if strings.TrimSpace(cfg.CloudSecret) == "" {
		return nil
	}
	if strings.TrimSpace(cfg.CloudURL) == "" && strings.TrimSpace(cfg.CloudGRPCURL) == "" {
		return nil
	}
	return &agentRelay{app: app, cfg: cfg, logger: app.logger}
}

func (r *agentRelay) transport() string {
	transport := strings.ToLower(strings.TrimSpace(r.cfg.CloudTransport))
	if transport == "" {
		return "auto"
	}
	return transport
}

// Run keeps the cloud relay connected. In "auto" mode it prefers the gRPC
// stream and falls back to the legacy HTTPS polling transport when the stream
// cannot be established.
func (r *agentRelay) Run(ctx context.Context) {
	if r == nil {
		return
	}
	transport := r.transport()
	if transport == "http" {
		r.runHTTP(ctx)
		return
	}
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := r.runGRPC(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			r.logger.Warn("agent gRPC relay unavailable", "error", err, "transport", transport)
		}
		if transport == "auto" && r.app.publish() != nil {
			r.runHTTPWindow(ctx, agentRelayHTTPWindow)
			if ctx.Err() != nil {
				return
			}
			if time.Since(started) >= agentRelayMaxBackoff {
				backoff = time.Second
			}
			continue
		}
		if time.Since(started) >= agentRelayMaxBackoff {
			backoff = time.Second
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff *= 2
		if backoff > agentRelayMaxBackoff {
			backoff = agentRelayMaxBackoff
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *agentRelay) grpcTargetAndCredentials() (string, credentials.TransportCredentials, error) {
	target := strings.TrimSpace(r.cfg.CloudGRPCURL)
	useTLS := r.cfg.CloudGRPCTLS
	if target == "" {
		parsed, err := url.Parse(strings.TrimSpace(r.cfg.CloudURL))
		if err != nil || parsed.Host == "" {
			return "", nil, fmt.Errorf("cloud gRPC target is not configured")
		}
		host := parsed.Hostname()
		port := parsed.Port()
		if port == "" {
			if parsed.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		target = host + ":" + port
		useTLS = parsed.Scheme == "https"
	}
	if !useTLS {
		return target, insecure.NewCredentials(), nil
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(r.cfg.CloudGRPCServerName)}
	if caFile := strings.TrimSpace(r.cfg.CloudGRPCCAFile); caFile != "" {
		raw, err := os.ReadFile(caFile)
		if err != nil {
			return "", nil, fmt.Errorf("read cloudGrpcCaFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(raw) {
			return "", nil, fmt.Errorf("cloudGrpcCaFile contains no certificates")
		}
		tlsConfig.RootCAs = pool
	}
	return target, credentials.NewTLS(tlsConfig), nil
}

type agentStreamSender struct {
	mu     sync.Mutex
	stream relaypb.DaemonRelay_ConnectClient
}

func (s *agentStreamSender) send(msg *relaypb.DaemonMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream.Send(msg)
}

func (r *agentRelay) runGRPC(ctx context.Context) error {
	target, creds, err := r.grpcTargetAndCredentials()
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
	if err != nil {
		return err
	}
	defer conn.Close()

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	streamCtx = metadata.AppendToOutgoingContext(streamCtx,
		"x-daemon-id", strings.TrimSpace(r.cfg.ID),
		"authorization", "Bearer "+strings.TrimSpace(r.cfg.CloudSecret),
	)
	stream, err := relaypb.NewDaemonRelayClient(conn).Connect(streamCtx)
	if err != nil {
		return err
	}
	sender := &agentStreamSender{stream: stream}
	if err := sender.send(&relaypb.DaemonMessage{
		ProtocolVersion: 1,
		Message: &relaypb.DaemonMessage_Hello{Hello: &relaypb.DaemonHello{
			DaemonId:     strings.TrimSpace(r.cfg.ID),
			Capabilities: []string{"agent", "paseo"},
			Version:      strings.TrimSpace(r.cfg.Version),
		}},
	}); err != nil {
		return err
	}

	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case now := <-ticker.C:
				_ = sender.send(&relaypb.DaemonMessage{
					Message: &relaypb.DaemonMessage_Heartbeat{Heartbeat: &relaypb.DaemonHeartbeat{UnixMs: now.UnixMilli()}},
				})
			}
		}
	}()
	defer func() {
		cancel()
		<-heartbeatDone
	}()

	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch value := msg.GetMessage().(type) {
		case *relaypb.CloudMessage_Operation:
			req := value.Operation
			op := agentOperation{
				ID:             strings.TrimSpace(req.GetOperationId()),
				Kind:           strings.TrimSpace(req.GetKind()),
				Payload:        json.RawMessage(req.GetPayloadJson()),
				TimeoutSeconds: int(req.GetTimeoutSeconds()),
			}
			if op.ID == "" {
				continue
			}
			go r.runGRPCOperation(streamCtx, sender, op)
		case *relaypb.CloudMessage_Cancel:
			r.cancelOperation(strings.TrimSpace(value.Cancel.GetOperationId()))
		}
	}
}

func (r *agentRelay) runGRPCOperation(parent context.Context, sender *agentStreamSender, op agentOperation) {
	opCtx, cancel := context.WithCancel(parent)
	r.app.agentOpsMu.Lock()
	if r.app.agentOps == nil {
		r.app.agentOps = make(map[string]context.CancelFunc)
	}
	r.app.agentOps[op.ID] = cancel
	r.app.agentOpsMu.Unlock()
	defer func() {
		r.app.agentOpsMu.Lock()
		delete(r.app.agentOps, op.ID)
		r.app.agentOpsMu.Unlock()
		cancel()
	}()
	outcome := r.app.executeAgentOperation(opCtx, op)
	_ = sender.send(&relaypb.DaemonMessage{
		ProtocolVersion: 1,
		Message: &relaypb.DaemonMessage_Result{Result: &relaypb.OperationResult{
			OperationId: op.ID,
			Status:      outcome.Status,
			ResultJson:  outcome.ResultJSON,
			Error:       outcome.Error,
		}},
	})
}

func (r *agentRelay) cancelOperation(id string) {
	if id == "" {
		return
	}
	r.app.agentOpsMu.Lock()
	cancel := r.app.agentOps[id]
	r.app.agentOpsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *agentRelay) runHTTP(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		if r.app.publish() == nil {
			if !sleepContext(ctx, backoff) {
				return
			}
			continue
		}
		if err := r.pollHTTPOnce(ctx); err != nil {
			r.logger.Warn("agent HTTP relay poll failed", "error", err)
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff *= 2
			if backoff > agentRelayMaxBackoff {
				backoff = agentRelayMaxBackoff
			}
			continue
		}
		backoff = time.Second
		if !sleepContext(ctx, agentRelayHTTPInterval) {
			return
		}
	}
}

func (r *agentRelay) runHTTPWindow(ctx context.Context, window time.Duration) {
	windowCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	backoff := time.Second
	for windowCtx.Err() == nil {
		if r.app.publish() == nil {
			return
		}
		if err := r.pollHTTPOnce(windowCtx); err != nil {
			if !sleepContext(windowCtx, backoff) {
				return
			}
			backoff *= 2
			if backoff > agentRelayMaxBackoff {
				backoff = agentRelayMaxBackoff
			}
			continue
		}
		backoff = time.Second
		if !sleepContext(windowCtx, agentRelayHTTPInterval) {
			return
		}
	}
}

func (r *agentRelay) pollHTTPOnce(ctx context.Context) error {
	pub := r.app.publish()
	if pub == nil {
		return errors.New("cloud publisher is not configured")
	}
	var response struct {
		Operations []agentOperationWire `json:"operations"`
	}
	if err := pub.request(ctx, "GET", "/agent-operations/pending", nil, &response); err != nil {
		return err
	}
	for _, wire := range response.Operations {
		op := agentOperation{
			ID:             strings.TrimSpace(wire.ID),
			Kind:           strings.TrimSpace(wire.Kind),
			Payload:        wire.Payload,
			TimeoutSeconds: wire.TimeoutSeconds,
		}
		if op.ID == "" {
			continue
		}
		go r.runHTTPOperation(ctx, pub, op)
	}
	return nil
}

func (r *agentRelay) runHTTPOperation(parent context.Context, pub *CloudPublisher, op agentOperation) {
	opCtx, cancel := context.WithCancel(parent)
	r.app.agentOpsMu.Lock()
	if r.app.agentOps == nil {
		r.app.agentOps = make(map[string]context.CancelFunc)
	}
	r.app.agentOps[op.ID] = cancel
	r.app.agentOpsMu.Unlock()
	defer func() {
		r.app.agentOpsMu.Lock()
		delete(r.app.agentOps, op.ID)
		r.app.agentOpsMu.Unlock()
		cancel()
	}()
	outcome := r.app.executeAgentOperation(opCtx, op)
	payload := map[string]any{
		"status":      outcome.Status,
		"result_json": outcome.ResultJSON,
		"error":       outcome.Error,
	}
	if err := pub.request(parent, "POST", "/agent-operations/"+op.ID+"/result", payload, nil); err != nil {
		r.logger.Warn("agent HTTP relay result failed", "operation", op.ID, "error", err)
	}
}

package cloud

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/database"
	"src.solsynth.dev/solsynth/maidcafe/internal/relaypb"
)

const agentRelayPushInterval = 500 * time.Millisecond

type agentRelayStream struct {
	daemonID string
	sendFn   func(*relaypb.CloudMessage) error

	sendMu  sync.Mutex
	mu      sync.Mutex
	unacked map[string]bool
}

func newAgentRelayStream(daemonID string, send func(*relaypb.CloudMessage) error) *agentRelayStream {
	return &agentRelayStream{
		daemonID: daemonID,
		sendFn:   send,
		unacked:  make(map[string]bool),
	}
}

func (s *agentRelayStream) send(msg *relaypb.CloudMessage) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.sendFn(msg)
}

func (s *agentRelayStream) markUnacked(id string) {
	s.mu.Lock()
	s.unacked[id] = true
	s.mu.Unlock()
}

func (s *agentRelayStream) ack(id string) {
	s.mu.Lock()
	delete(s.unacked, id)
	s.mu.Unlock()
}

func (s *agentRelayStream) unackedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.unacked))
	for id := range s.unacked {
		out = append(out, id)
	}
	return out
}

// AgentRelayHub tracks connected daemon streams on this cloud instance and
// pushes pending operations to them. The database remains the durable queue;
// the hub is only a latency optimization.
type AgentRelayHub struct {
	svc     *Service
	mu      sync.Mutex
	streams map[string]*agentRelayStream
	wake    chan string
}

func newAgentRelayHub(svc *Service) *AgentRelayHub {
	return &AgentRelayHub{
		svc:     svc,
		streams: make(map[string]*agentRelayStream),
		wake:    make(chan string, 64),
	}
}

func (h *AgentRelayHub) Wake(daemonID string) {
	if h == nil {
		return
	}
	select {
	case h.wake <- daemonID:
	default:
	}
}

func (h *AgentRelayHub) Run(ctx context.Context) {
	if h == nil {
		return
	}
	ticker := time.NewTicker(agentRelayPushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-h.wake:
			h.pushOne(ctx, id)
		case <-ticker.C:
			h.pushAll(ctx)
		}
	}
}

func (h *AgentRelayHub) register(stream *agentRelayStream) {
	h.mu.Lock()
	h.streams[stream.daemonID] = stream
	h.mu.Unlock()
}

func (h *AgentRelayHub) unregister(stream *agentRelayStream) {
	h.mu.Lock()
	if h.streams[stream.daemonID] == stream {
		delete(h.streams, stream.daemonID)
	}
	h.mu.Unlock()
	ids := stream.unackedIDs()
	if len(ids) > 0 && h.svc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.svc.RequeueAgentOperations(ctx, stream.daemonID, ids)
		cancel()
	}
}

func (h *AgentRelayHub) stream(daemonID string) *agentRelayStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streams[daemonID]
}

func (h *AgentRelayHub) pushAll(ctx context.Context) {
	h.mu.Lock()
	ids := make([]string, 0, len(h.streams))
	for id := range h.streams {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.pushOne(ctx, id)
	}
}

func (h *AgentRelayHub) pushOne(ctx context.Context, daemonID string) {
	stream := h.stream(daemonID)
	if stream == nil || h.svc == nil {
		return
	}
	rows, err := h.svc.ClaimAgentOperationsForDaemon(ctx, daemonID, agentOpPendingLimit)
	if err != nil || len(rows) == 0 {
		return
	}
	for _, row := range rows {
		stream.markUnacked(row.ID)
		msg := &relaypb.CloudMessage{
			Message: &relaypb.CloudMessage_Operation{
				Operation: &relaypb.OperationRequest{
					OperationId:    row.ID,
					Kind:           row.Kind,
					PayloadJson:    string(row.Payload),
					TimeoutSeconds: int32(row.TimeoutSeconds),
					DeadlineUnixMs: row.DeadlineAt.UnixMilli(),
				},
			},
		}
		if err := stream.send(msg); err != nil {
			return
		}
	}
}

func (h *AgentRelayHub) Cancel(daemonID, operationID string) {
	stream := h.stream(daemonID)
	if stream == nil {
		return
	}
	_ = stream.send(&relaypb.CloudMessage{
		Message: &relaypb.CloudMessage_Cancel{
			Cancel: &relaypb.OperationCancel{OperationId: operationID},
		},
	})
}

// DaemonRelayServer implements the public daemon gRPC stream. It is mounted on
// the cloud's public HTTP listener/port alongside the Gin router.
type DaemonRelayServer struct {
	relaypb.UnimplementedDaemonRelayServer
	svc *Service
	hub *AgentRelayHub
}

func NewDaemonRelayServer(svc *Service) *DaemonRelayServer {
	return &DaemonRelayServer{svc: svc, hub: svc.relayHub}
}

func firstMetadataValue(md metadata.MD, key string) string {
	values := md.Get(key)
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func (s *DaemonRelayServer) Connect(stream relaypb.DaemonRelay_ConnectServer) error {
	ctx := stream.Context()
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "metadata is required")
	}
	daemonID := firstMetadataValue(md, "x-daemon-id")
	auth := firstMetadataValue(md, "authorization")
	secret := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if daemonID == "" || secret == "" || !strings.HasPrefix(auth, "Bearer ") {
		return status.Error(codes.Unauthenticated, "daemon credentials are required")
	}
	daemon, err := s.svc.AuthenticateDaemon(ctx, daemonID, secret)
	if err != nil {
		return status.Error(codes.Unauthenticated, "invalid daemon credentials")
	}

	relay := newAgentRelayStream(daemon.ID, stream.Send)
	if err := relay.send(&relaypb.CloudMessage{
		Message: &relaypb.CloudMessage_HelloAck{
			HelloAck: &relaypb.DaemonHelloAck{
				DaemonId:                 daemon.ID,
				HeartbeatIntervalSeconds: 20,
			},
		},
	}); err != nil {
		return err
	}
	s.hub.register(relay)
	defer s.hub.unregister(relay)
	s.hub.Wake(daemon.ID)

	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch value := msg.GetMessage().(type) {
		case *relaypb.DaemonMessage_Hello:
			if id := strings.TrimSpace(value.Hello.GetDaemonId()); id != "" && id != daemon.ID {
				return status.Error(codes.PermissionDenied, "hello daemon id does not match credentials")
			}
		case *relaypb.DaemonMessage_Heartbeat:
			now := time.Now().UTC()
			_ = s.svc.db.WithContext(ctx).Model(&database.Daemon{}).Where("id = ?", daemon.ID).Update("last_seen_at", now).Error
		case *relaypb.DaemonMessage_Ack:
			id := strings.TrimSpace(value.Ack.GetOperationId())
			relay.ack(id)
			if id != "" && !value.Ack.GetOk() {
				errMsg := strings.TrimSpace(value.Ack.GetError())
				if errMsg == "" {
					errMsg = "daemon rejected operation"
				}
				_ = s.svc.CompleteAgentOperation(ctx, daemon.ID, id, agentOpFailed, "", errMsg)
			}
		case *relaypb.DaemonMessage_Result:
			id := strings.TrimSpace(value.Result.GetOperationId())
			relay.ack(id)
			if id != "" {
				_ = s.svc.CompleteAgentOperation(ctx, daemon.ID, id, value.Result.GetStatus(), value.Result.GetResultJson(), value.Result.GetError())
			}
		}
	}
}

// RunAgentRelay runs the in-memory push loop that wakes connected daemon
// streams when operations are queued.
func (s *Service) RunAgentRelay(ctx context.Context) {
	if s == nil || s.relayHub == nil {
		return
	}
	s.relayHub.Run(ctx)
}

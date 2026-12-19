package cloud

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/relaypb"
	"src.solsynth.dev/sosys/lighthouse/shared/platform/grpctls"
)

const (
	relayMaxMessageBytes = 4 << 20
	relayMaxWaitSeconds  = 60
)

// PublicMultiplexHandler routes gRPC requests on the public HTTP listener/port
// to the public daemon gRPC server and everything else to the existing Gin
// handler. HTTP/2 is required for the gRPC branch; the server must be served
// with TLS ALPN h2 or h2c.
func PublicMultiplexHandler(grpcServer *grpc.Server, httpHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		httpHandler.ServeHTTP(w, r)
	})
}

// NewPublicGRPCServer builds the daemon-facing gRPC server. Authentication is
// performed inside Connect using the daemon id + cloud secret metadata.
func NewPublicGRPCServer(svc *Service) *grpc.Server {
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(relayMaxMessageBytes),
		grpc.MaxSendMsgSize(relayMaxMessageBytes),
	)
	relaypb.RegisterDaemonRelayServer(server, NewDaemonRelayServer(svc))
	return server
}

func peerServiceAllowed(ctx context.Context, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return status.Error(codes.Unauthenticated, "mTLS peer identity is required")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return status.Error(codes.Unauthenticated, "mTLS peer identity is required")
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		name = strings.TrimSpace(name)
		if name != "" {
			allowedSet[name] = true
		}
	}
	if len(allowedSet) == 0 {
		return nil
	}
	for _, chain := range tlsInfo.State.VerifiedChains {
		for _, cert := range chain {
			if allowedSet[strings.TrimSpace(cert.Subject.CommonName)] {
				return nil
			}
			for _, dns := range cert.DNSNames {
				if allowedSet[strings.TrimSpace(dns)] {
					return nil
				}
			}
		}
	}
	return status.Error(codes.PermissionDenied, "client service is not allowed")
}

func unaryServiceAuth(allowed []string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := peerServiceAllowed(ctx, allowed); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func streamServiceAuth(allowed []string) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := peerServiceAllowed(ss.Context(), allowed); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

// NewInternalGRPCServer builds the mTLS service-to-service gRPC server used by
// Persona. It requires a server certificate and a client CA; allowedServices
// optionally narrows which client certificate identities may connect.
func NewInternalGRPCServer(svc *Service, cfg config.GRPCServerConfig) (*grpc.Server, error) {
	creds, err := grpctls.Server(cfg.ServerCertFile, cfg.ServerKeyFile, cfg.ClientCAFile)
	if err != nil {
		return nil, err
	}
	server := grpc.NewServer(
		grpc.Creds(creds),
		grpc.MaxRecvMsgSize(relayMaxMessageBytes),
		grpc.MaxSendMsgSize(relayMaxMessageBytes),
		grpc.UnaryInterceptor(unaryServiceAuth(cfg.AllowedServices)),
		grpc.StreamInterceptor(streamServiceAuth(cfg.AllowedServices)),
	)
	relaypb.RegisterWorkstationServiceServer(server, &WorkstationServer{svc: svc})
	return server, nil
}

// WorkstationServer implements the internal mTLS WorkstationService.
type WorkstationServer struct {
	relaypb.UnimplementedWorkstationServiceServer
	svc *Service
}

func agentOperationProto(view AgentOperationView) *relaypb.AgentOperation {
	op := &relaypb.AgentOperation{
		Id:              view.ID,
		DaemonId:        view.DaemonID,
		WorkspaceId:     view.WorkspaceID,
		Kind:            view.Kind,
		Status:          view.Status,
		PayloadJson:     string(view.Payload),
		ResultJson:      string(view.Result),
		Error:           view.Error,
		CreatedAtUnixMs: view.CreatedAt.UnixMilli(),
		UpdatedAtUnixMs: view.UpdatedAt.UnixMilli(),
	}
	return op
}

func relayRPCError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, "operation not found")
	case errors.Is(err, ErrForbidden):
		return status.Error(codes.PermissionDenied, "forbidden")
	case errors.Is(err, ErrUnauthorized):
		return status.Error(codes.Unauthenticated, "unauthorized")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "deadline exceeded")
	default:
		return status.Error(codes.InvalidArgument, err.Error())
	}
}

func (s *WorkstationServer) EnqueueOperation(ctx context.Context, req *relaypb.EnqueueOperationRequest) (*relaypb.AgentOperation, error) {
	view, err := s.svc.EnqueueAgentOperation(ctx, req.GetAccountId(), req.GetWorkspaceId(), req.GetDaemonId(), req.GetKind(), []byte(req.GetPayloadJson()), int(req.GetTimeoutSeconds()))
	if err != nil {
		return nil, relayRPCError(err)
	}
	return agentOperationProto(view), nil
}

func (s *WorkstationServer) GetOperation(ctx context.Context, req *relaypb.GetOperationRequest) (*relaypb.AgentOperation, error) {
	view, err := s.svc.GetAgentOperation(ctx, req.GetAccountId(), req.GetOperationId())
	if err != nil {
		return nil, relayRPCError(err)
	}
	return agentOperationProto(view), nil
}

func (s *WorkstationServer) WaitOperation(ctx context.Context, req *relaypb.WaitOperationRequest) (*relaypb.AgentOperation, error) {
	wait := time.Duration(req.GetWaitSeconds()) * time.Second
	if wait > relayMaxWaitSeconds*time.Second {
		wait = relayMaxWaitSeconds * time.Second
	}
	view, err := s.svc.WaitAgentOperation(ctx, req.GetAccountId(), req.GetOperationId(), wait)
	if err != nil {
		return nil, relayRPCError(err)
	}
	return agentOperationProto(view), nil
}

func (s *WorkstationServer) CancelOperation(ctx context.Context, req *relaypb.CancelOperationRequest) (*relaypb.AgentOperation, error) {
	view, err := s.svc.CancelAgentOperation(ctx, req.GetAccountId(), req.GetOperationId())
	if err != nil {
		return nil, relayRPCError(err)
	}
	return agentOperationProto(view), nil
}

func (s *WorkstationServer) ListDaemons(ctx context.Context, req *relaypb.ListDaemonsRequest) (*relaypb.ListDaemonsResponse, error) {
	rows, err := s.svc.ListAgentDaemons(ctx, req.GetAccountId(), req.GetWorkspaceId())
	if err != nil {
		return nil, relayRPCError(err)
	}
	now := time.Now().UTC()
	out := &relaypb.ListDaemonsResponse{Daemons: make([]*relaypb.DaemonInfo, 0, len(rows))}
	for _, row := range rows {
		connected := false
		if s.svc.relayHub != nil && s.svc.relayHub.stream(row.ID) != nil {
			connected = true
		} else if row.LastSeenAt != nil && now.Sub(*row.LastSeenAt) < DefaultDaemonDisconnectAfter {
			connected = true
		}
		out.Daemons = append(out.Daemons, &relaypb.DaemonInfo{
			Id:          row.ID,
			Name:        row.Name,
			WorkspaceId: row.WorkspaceID,
			Enabled:     row.Enabled,
			Connected:   connected,
		})
	}
	return out, nil
}

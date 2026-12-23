package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/daemonpb"
)

// grpcTerminalConn adapts the daemon's terminalConn interface to the bidi
// Terminal gRPC stream so a terminal session runs the exact same v1 frame
// protocol (hello/exit/error/resize plus binary PTY output) over gRPC as it
// does over the WebSocket endpoint.
type grpcTerminalConn struct {
	stream daemonpb.DaemonService_TerminalServer
	recv   chan grpcTerminalInbound
	done   chan struct{}
	once   sync.Once
}

type grpcTerminalInbound struct {
	msg *daemonpb.TerminalClientMessage
	err error
}

func newGRPCTerminalConn(stream daemonpb.DaemonService_TerminalServer) *grpcTerminalConn {
	conn := &grpcTerminalConn{
		stream: stream,
		recv:   make(chan grpcTerminalInbound, 8),
		done:   make(chan struct{}),
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				select {
				case conn.recv <- grpcTerminalInbound{err: err}:
				case <-conn.done:
				}
				return
			}
			select {
			case conn.recv <- grpcTerminalInbound{msg: msg}:
			case <-conn.done:
				return
			}
		}
	}()
	return conn
}

func (c *grpcTerminalConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-c.done:
		return 0, nil, io.EOF
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case inbound := <-c.recv:
		if inbound.err != nil {
			return 0, nil, inbound.err
		}
		switch frame := inbound.msg.GetFrame().(type) {
		case *daemonpb.TerminalClientMessage_Input:
			if len(frame.Input) > terminalMaxInputFrame {
				return 0, nil, fmt.Errorf("terminal input frame too large")
			}
			return websocket.MessageBinary, frame.Input, nil
		case *daemonpb.TerminalClientMessage_Resize:
			cols := int(frame.Resize.GetCols())
			rows := int(frame.Resize.GetRows())
			payload, err := json.Marshal(terminalResizeFrame{
				Type: "resize", Cols: &cols, Rows: &rows,
			})
			if err != nil {
				return 0, nil, err
			}
			return websocket.MessageText, payload, nil
		case *daemonpb.TerminalClientMessage_Open:
			return 0, nil, fmt.Errorf("terminal already open")
		default:
			return 0, nil, fmt.Errorf("unsupported terminal frame")
		}
	}
}

func (c *grpcTerminalConn) Write(ctx context.Context, typ websocket.MessageType, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.done:
		return io.EOF
	default:
	}
	var message *daemonpb.TerminalServerMessage
	if typ == websocket.MessageBinary {
		message = &daemonpb.TerminalServerMessage{
			Frame: &daemonpb.TerminalServerMessage_Output{Output: append([]byte(nil), data...)},
		}
	} else {
		message = &daemonpb.TerminalServerMessage{
			Frame: &daemonpb.TerminalServerMessage_Text{Text: string(data)},
		}
	}
	return c.stream.Send(message)
}

func (c *grpcTerminalConn) Ping(ctx context.Context) error {
	return ctx.Err()
}

func (c *grpcTerminalConn) Close(websocket.StatusCode, string) error {
	c.once.Do(func() { close(c.done) })
	return nil
}

func (c *grpcTerminalConn) CloseNow() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

func (s *grpcDaemonService) Terminal(stream daemonpb.DaemonService_TerminalServer) error {
	ctx := stream.Context()
	policy := s.app.rt.Load().terminal
	expected := terminalExpectedSecret(policy, s.app.cfg.MetricsSecret)
	if err := s.requireSecret(ctx, expected); err != nil {
		return err
	}
	if !policy.Enabled {
		return status.Error(codes.PermissionDenied, "terminal disabled")
	}
	if !terminalSupported() {
		return status.Error(codes.Unimplemented, "terminal unsupported on this platform")
	}
	remote := terminalPeerAddress(ctx)
	if !terminalRemoteAllowed(policy, remote) {
		return status.Error(codes.PermissionDenied, "terminal remote access is disabled")
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return status.Error(codes.InvalidArgument, "the first terminal message must be open")
	}
	request, err := s.app.terminal.Resolve(policy, terminalRequest{
		Shell: open.GetShell(),
		User:  open.GetUser(),
		Tmux:  open.GetTmux(),
		Cols:  int(open.GetCols()),
		Rows:  int(open.GetRows()),
	})
	switch {
	case errors.Is(err, errTerminalShellNotAllowed):
		return status.Error(codes.PermissionDenied, "terminal shell not allowed")
	case errors.Is(err, errTerminalUserNotAllowed):
		return status.Error(codes.PermissionDenied, "terminal user not allowed")
	case errors.Is(err, errTerminalTmuxInvalid):
		return status.Error(codes.InvalidArgument, "terminal tmux name is invalid")
	case err != nil:
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if request.Tmux != "" && !terminalTmuxInstalled() {
		return status.Error(codes.Unimplemented, errTerminalTmuxUnavailable.Error())
	}
	if s.app.terminal.Count() >= terminalSessionCap(policy) {
		return status.Error(codes.ResourceExhausted, "too many terminal sessions")
	}
	conn := newGRPCTerminalConn(stream)
	session, err := s.app.terminal.Open(policy, request, remote)
	if err != nil {
		s.app.terminal.recordStartFailure(remote, err)
		_ = conn.Write(ctx, websocket.MessageText, grpcJSONBytes(terminalErrorFrame{Type: "error", Message: err.Error()}))
		return nil
	}
	runTerminalSession(ctx, session, conn, policy)
	return nil
}

func grpcJSONBytes(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

func terminalPeerAddress(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		if p.Addr.Network() == "unix" {
			return "127.0.0.1"
		}
		return p.Addr.String()
	}
	return "127.0.0.1"
}

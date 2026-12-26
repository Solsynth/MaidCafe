package cloud

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/relaypb"
	"src.solsynth.dev/sosys/lighthouse/shared/platform/grpctls"
)

func TestAgentOperationQueueAndLegacyHTTPRelay(t *testing.T) {
	svc, db, _, _ := testService(t)
	defer db.Close()
	ctx := context.Background()
	daemon, err := svc.CreateDaemon(ctx, "account-a", "ws-a", "host")
	if err != nil {
		t.Fatal(err)
	}
	op, err := svc.EnqueueAgentOperation(ctx, "account-a", "ws-a", daemon.ID, "paseo.agents.create", []byte(`{"provider":"codex/gpt-5.4","prompt":"hi"}`), 30)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if op.Status != "pending" {
		t.Fatalf("status = %q, want pending", op.Status)
	}
	if _, err := svc.EnqueueAgentOperation(ctx, "account-b", "ws-a", daemon.ID, "paseo.agents.create", nil, 30); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other account enqueue error = %v, want forbidden", err)
	}
	if _, err := svc.EnqueueAgentOperation(ctx, "account-a", "ws-a", daemon.ID, "bogus", nil, 30); err == nil {
		t.Fatal("unsupported kind accepted")
	}

	pending, err := svc.ListPendingAgentOperations(ctx, daemon.ID, daemon.Secret, 8)
	if err != nil || len(pending) != 1 || pending[0].ID != op.ID {
		t.Fatalf("pending = %#v, err %v", pending, err)
	}
	if again, err := svc.ListPendingAgentOperations(ctx, daemon.ID, daemon.Secret, 8); err != nil || len(again) != 0 {
		t.Fatalf("operation leased twice: %#v err=%v", again, err)
	}
	if err := svc.CompleteAgentOperationWithSecret(ctx, daemon.ID, daemon.Secret, op.ID, "completed", `{"output":"ok"}`, ""); err != nil {
		t.Fatalf("complete: %v", err)
	}
	done, err := svc.WaitAgentOperation(ctx, "account-a", op.ID, time.Second)
	if err != nil || done.Status != "completed" || string(done.Result) != `{"output":"ok"}` {
		t.Fatalf("wait = %#v, err %v", done, err)
	}
	// Late result after terminal completion is ignored.
	if err := svc.CompleteAgentOperationWithSecret(ctx, daemon.ID, daemon.Secret, op.ID, "failed", "", "late"); err != nil {
		t.Fatalf("late complete: %v", err)
	}
	after, _ := svc.GetAgentOperation(ctx, "account-a", op.ID)
	if after.Status != "completed" {
		t.Fatalf("late result overwrote terminal row: %#v", after)
	}

	cancelOp, err := svc.EnqueueAgentOperation(ctx, "account-a", "ws-a", daemon.ID, "paseo.events.poll", []byte(`{"since":0}`), 30)
	if err != nil {
		t.Fatal(err)
	}
	canceled, err := svc.CancelAgentOperation(ctx, "account-a", cancelOp.ID)
	if err != nil || canceled.Status != "canceled" {
		t.Fatalf("cancel = %#v, err %v", canceled, err)
	}
}

func TestPublicDaemonGRPCStream(t *testing.T) {
	svc, db, _, _ := testService(t)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.RunAgentRelay(ctx)

	daemon, err := svc.CreateDaemon(ctx, "account-a", "ws-a", "host")
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := NewPublicGRPCServer(svc)
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	streamCtx := metadata.AppendToOutgoingContext(ctx,
		"x-daemon-id", daemon.ID,
		"authorization", "Bearer "+daemon.Secret,
	)
	stream, err := relaypb.NewDaemonRelayClient(conn).Connect(streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&relaypb.DaemonMessage{
		ProtocolVersion: 1,
		Message: &relaypb.DaemonMessage_Hello{Hello: &relaypb.DaemonHello{
			DaemonId: daemon.ID, Capabilities: []string{"agent"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	first, err := stream.Recv()
	if err != nil || first.GetHelloAck().GetDaemonId() != daemon.ID {
		t.Fatalf("hello ack = %#v, err %v", first, err)
	}

	op, err := svc.EnqueueAgentOperation(ctx, "account-a", "ws-a", daemon.ID, "paseo.agents.create", []byte(`{"provider":"codex/gpt-5.4","prompt":"hi"}`), 30)
	if err != nil {
		t.Fatal(err)
	}
	var request *relaypb.OperationRequest
	deadline := time.Now().Add(3 * time.Second)
	for request == nil && time.Now().Before(deadline) {
		msg, recvErr := stream.Recv()
		if recvErr != nil {
			t.Fatalf("recv operation: %v", recvErr)
		}
		request = msg.GetOperation()
	}
	if request == nil || request.GetOperationId() != op.ID || request.GetKind() != "paseo.agents.create" {
		t.Fatalf("operation request = %#v", request)
	}
	if err := stream.Send(&relaypb.DaemonMessage{
		ProtocolVersion: 1,
		Message: &relaypb.DaemonMessage_Result{Result: &relaypb.OperationResult{
			OperationId: op.ID, Status: "completed", ResultJson: `{"output":"done"}`,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	done, err := svc.WaitAgentOperation(ctx, "account-a", op.ID, 3*time.Second)
	if err != nil || done.Status != "completed" || string(done.Result) != `{"output":"done"}` {
		t.Fatalf("operation result = %#v, err %v", done, err)
	}
}

func writeTestCert(t *testing.T, dir, name string, template, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (string, string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath, cert, key
}

func testCertificates(t *testing.T) (dir, caPath, serverCert, serverKey, clientCert, clientKey string) {
	t.Helper()
	dir = t.TempDir()
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "maidcafe-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPath = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverCert, serverKey, _, _ = writeTestCert(t, dir, "server", serverTemplate, caCert, caKey)
	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "persona"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientCert, clientKey, _, _ = writeTestCert(t, dir, "client", clientTemplate, caCert, caKey)
	return dir, caPath, serverCert, serverKey, clientCert, clientKey
}

func TestInternalWorkstationGRPCMTLS(t *testing.T) {
	svc, db, _, _ := testService(t)
	defer db.Close()
	ctx := context.Background()
	daemon, err := svc.CreateDaemon(ctx, "account-a", "ws-a", "host")
	if err != nil {
		t.Fatal(err)
	}
	_, caPath, serverCert, serverKey, clientCert, clientKey := testCertificates(t)
	server, err := NewInternalGRPCServer(svc, config.GRPCServerConfig{
		ServerCertFile:  serverCert,
		ServerKeyFile:   serverKey,
		ClientCAFile:    caPath,
		AllowedServices: []string{"persona"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()

	creds, err := grpctls.Client(grpctls.Files{
		CAFile:     caPath,
		CertFile:   clientCert,
		KeyFile:    clientKey,
		ServerName: "localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := relaypb.NewWorkstationServiceClient(conn)
	op, err := client.EnqueueOperation(ctx, &relaypb.EnqueueOperationRequest{
		AccountId: "account-a", WorkspaceId: "ws-a", DaemonId: daemon.ID,
		Kind: "paseo.agents.list", PayloadJson: `{}`, TimeoutSeconds: 30,
	})
	if err != nil {
		t.Fatalf("enqueue via mTLS: %v", err)
	}
	if op.GetId() == "" || op.GetStatus() != "pending" {
		t.Fatalf("operation = %#v", op)
	}
	daemons, err := client.ListDaemons(ctx, &relaypb.ListDaemonsRequest{AccountId: "account-a", WorkspaceId: "ws-a"})
	if err != nil || len(daemons.GetDaemons()) != 1 || daemons.GetDaemons()[0].GetId() != daemon.ID {
		t.Fatalf("list daemons = %#v, err %v", daemons, err)
	}
	if _, err := client.GetOperation(ctx, &relaypb.GetOperationRequest{AccountId: "account-b", OperationId: op.GetId()}); status.Code(err) == 0 {
		t.Fatal("other account read operation")
	}
}

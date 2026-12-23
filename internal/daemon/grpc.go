package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemoninfo"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemonpb"
)

const grpcMaxMessageBytes = 64 << 20

// newGRPCServer builds a daemon API gRPC server. A fresh server is needed per
// listener (the TCP h2c handler and the local Unix socket) because one
// grpc.Server cannot serve two transports at once.
func newGRPCServer(app *App) *grpc.Server {
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(grpcMaxMessageBytes),
		grpc.MaxSendMsgSize(grpcMaxMessageBytes),
	)
	daemonpb.RegisterDaemonServiceServer(server, &grpcDaemonService{app: app})
	return server
}

// multiplexGRPC routes gRPC requests on a shared HTTP listener to the gRPC
// server and everything else to the existing Gin handler. The listener must
// speak HTTP/2 (h2c on plaintext, ALPN h2 under TLS).
func multiplexGRPC(grpcServer *grpc.Server, httpHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		httpHandler.ServeHTTP(w, r)
	})
}

type grpcDaemonService struct {
	daemonpb.UnimplementedDaemonServiceServer
	app *App
}

// ---- metadata & authentication helpers ----

func metadataValue(ctx context.Context, key string) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		values := md.Get(key)
		if len(values) > 0 {
			return strings.TrimSpace(values[0])
		}
	}
	return ""
}

func grpcAuthorization(ctx context.Context) string {
	return metadataValue(ctx, "authorization")
}

func grpcBearer(ctx context.Context) (string, bool) {
	value := grpcAuthorization(ctx)
	if len(value) < 7 || !strings.EqualFold(value[:7], "Bearer ") {
		return "", false
	}
	secret := strings.TrimSpace(value[7:])
	return secret, secret != ""
}

func (s *grpcDaemonService) requireSecret(ctx context.Context, expected string) error {
	secret, ok := grpcBearer(ctx)
	if !ok || expected == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(expected)) != 1 {
		return status.Error(codes.Unauthenticated, "unauthorized")
	}
	return nil
}

// ---- HTTP bridge ----

type bridgeResponse struct {
	status  int
	body    []byte
	headers http.Header
}

func bodySignature(secret string, body []byte) string {
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// invokeHTTP runs one request through the daemon's existing Gin router so the
// gRPC surface and the HTTP surface share validation, module gating, audit and
// response shapes. Authentication comes from the caller's gRPC metadata; for
// authenticated mutations the server adds the body signature the HTTP routes
// require because the bearer credential is already bound to this request.
func (s *grpcDaemonService) invokeHTTP(
	ctx context.Context,
	method, path string,
	query map[string]string,
	body []byte,
	contentType string,
	headers map[string]string,
	invokedBy string,
) (bridgeResponse, error) {
	if s.app.router == nil {
		return bridgeResponse{}, status.Error(codes.Unavailable, "http surface unavailable")
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodGet
	}
	path = strings.TrimSpace(path)
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	target := "http://daemon" + path
	if len(query) > 0 {
		values := url.Values{}
		for key, value := range query {
			if value == "" {
				continue
			}
			values.Set(key, value)
		}
		if encoded := values.Encode(); encoded != "" {
			target += "?" + encoded
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return bridgeResponse{}, status.Errorf(codes.InvalidArgument, "build request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	} else if len(body) > 0 || method != http.MethodGet && method != http.MethodDelete {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth := grpcAuthorization(ctx); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if sig := metadataValue(ctx, "x-maidcafe-signature"); sig != "" {
		req.Header.Set("X-MaidCafe-Signature", sig)
	}
	if invoked := metadataValue(ctx, "x-maidcafe-invoked-by"); invoked != "" {
		req.Header.Set("X-MaidCafe-Invoked-By", invoked)
	}
	if invokedBy != "" {
		req.Header.Set("X-MaidCafe-Invoked-By", invokedBy)
	}
	for key, value := range headers {
		lower := strings.ToLower(strings.TrimSpace(key))
		if lower == "" || lower == "host" || lower == "content-length" || lower == "connection" {
			continue
		}
		req.Header.Set(key, value)
	}
	// The HTTP API binds mutating JSON bodies with an HMAC over the body. The
	// gRPC credential already authenticates this exact frame (h2 / Unix socket
	// integrity), so the server supplies the signature. Webhooks are the one
	// exception: their HMAC is keyed by the hook's own secret, which the daemon
	// must not know for the caller, so the caller presents it in metadata or
	// headers and it is passed through untouched.
	if method != http.MethodGet && method != http.MethodHead && len(body) >= 0 &&
		!strings.HasPrefix(path, "/api/v1/webhooks/") {
		if req.Header.Get("X-MaidCafe-Signature") == "" {
			if sig := bodySignature(s.app.cfg.MetricsSecret, body); sig != "" {
				req.Header.Set("X-MaidCafe-Signature", sig)
			}
		}
	}
	recorder := httptest.NewRecorder()
	s.app.router.ServeHTTP(recorder, req)
	result := recorder.Result()
	defer result.Body.Close()
	respBody, _ := io.ReadAll(result.Body)
	return bridgeResponse{
		status:  recorder.Code,
		body:    respBody,
		headers: result.Header.Clone(),
	}, nil
}

func grpcStatusFromHTTP(statusCode int, body []byte) error {
	message := strings.TrimSpace(string(body))
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		message = payload.Error
	} else if message == "" {
		message = http.StatusText(statusCode)
	}
	code := codes.Unknown
	switch statusCode {
	case http.StatusBadRequest:
		code = codes.InvalidArgument
	case http.StatusUnauthorized:
		code = codes.Unauthenticated
	case http.StatusForbidden:
		code = codes.PermissionDenied
	case http.StatusNotFound:
		code = codes.NotFound
	case http.StatusConflict:
		code = codes.FailedPrecondition
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		code = codes.ResourceExhausted
	case http.StatusNotImplemented:
		code = codes.Unimplemented
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		code = codes.Unavailable
	default:
		if statusCode >= 500 {
			code = codes.Internal
		}
	}
	return status.Error(code, message)
}

func headerMap(headers http.Header) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for key, values := range headers {
		if len(values) > 0 {
			out[key] = values[0]
		}
	}
	return out
}

func jsonBody(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return data
}

func (s *grpcDaemonService) callJSON(
	ctx context.Context,
	method, path string,
	query map[string]string,
	body []byte,
	contentType, invokedBy string,
) (*daemonpb.JsonResponse, error) {
	resp, err := s.invokeHTTP(ctx, method, path, query, body, contentType, nil, invokedBy)
	if err != nil {
		return nil, err
	}
	if resp.status >= http.StatusBadRequest {
		return nil, grpcStatusFromHTTP(resp.status, resp.body)
	}
	return &daemonpb.JsonResponse{
		Status:  int32(resp.status),
		Json:    resp.body,
		Headers: headerMap(resp.headers),
	}, nil
}

func queryParams(pairs ...string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if value := strings.TrimSpace(pairs[i+1]); value != "" {
			out[pairs[i]] = value
		}
	}
	return out
}

func pathEscape(value string) string { return url.PathEscape(value) }

// ---- gateway ----

func (s *grpcDaemonService) Invoke(ctx context.Context, req *daemonpb.ApiRequest) (*daemonpb.ApiResponse, error) {
	path := strings.TrimSpace(req.GetPath())
	if path == "/api/v1/stream" || strings.HasSuffix(path, "/stream") && strings.HasPrefix(path, "/api/v1/agent/") {
		return nil, status.Error(codes.InvalidArgument, "streaming routes use StreamEvents or AgentEventsStream")
	}
	if path == "/api/v1/terminal" {
		return nil, status.Error(codes.InvalidArgument, "the terminal uses the Terminal stream RPC")
	}
	resp, err := s.invokeHTTP(
		ctx,
		req.GetMethod(),
		path,
		req.GetQuery(),
		req.GetBody(),
		req.GetContentType(),
		req.GetHeaders(),
		req.GetInvokedBy(),
	)
	if err != nil {
		return nil, err
	}
	return &daemonpb.ApiResponse{
		Status:  int32(resp.status),
		Body:    resp.body,
		Headers: headerMap(resp.headers),
	}, nil
}

// ---- core ----

func (s *grpcDaemonService) Health(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.HealthResponse, error) {
	if err := s.requireSecret(ctx, s.app.cfg.MetricsSecret); err != nil {
		return nil, err
	}
	return &daemonpb.HealthResponse{
		Ok:        true,
		Mode:      "daemon",
		Id:        s.app.cfg.ID,
		Version:   s.app.effectiveVersion(s.app.cfg.Version),
		Transport: s.app.cfg.Transport,
	}, nil
}

func (s *grpcDaemonService) Info(ctx context.Context, _ *daemonpb.InfoRequest) (*daemonpb.InfoResponse, error) {
	if err := s.requireSecret(ctx, s.app.cfg.MetricsSecret); err != nil {
		return nil, err
	}
	effective := s.app.effectiveDaemonConfig()
	doc := daemoninfo.Build(
		s.app.configPath,
		effective,
		s.app.cfg.Modules.ActiveModules(),
		strings.TrimSpace(s.app.cfg.Socket),
	)
	doc.Source = "daemon"
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode info: %v", err)
	}
	return &daemonpb.InfoResponse{Json: data}, nil
}

func (s *grpcDaemonService) GetConfig(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/config", nil, nil, "", "")
}

func (s *grpcDaemonService) PatchConfig(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPatch, "/api/v1/config", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) Notify(ctx context.Context, req *daemonpb.NotifyRequest) (*daemonpb.JsonResponse, error) {
	payload := map[string]any{
		"kind":     req.GetKind(),
		"title":    req.GetTitle(),
		"subtitle": req.GetSubtitle(),
		"body":     req.GetBody(),
	}
	if len(req.GetMetadataJson()) > 0 {
		var metadata map[string]any
		if err := json.Unmarshal(req.GetMetadataJson(), &metadata); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "metadata must be a JSON object: %v", err)
		}
		payload["metadata"] = metadata
	}
	return s.callJSON(ctx, http.MethodPost, "/api/v1/notifications", nil, jsonBody(payload), "application/json", "")
}

func (s *grpcDaemonService) TestNotification(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/notifications/test", nil, nil, "application/json", "")
}

// ---- metrics & host ----

func (s *grpcDaemonService) Metrics(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/metrics", nil, nil, "", "")
}

func (s *grpcDaemonService) HealthReport(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/health", nil, nil, "", "")
}

func (s *grpcDaemonService) MetricsHistory(ctx context.Context, req *daemonpb.MetricsHistoryRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/metrics/history", queryParams(
		"from", req.GetFrom(), "to", req.GetTo(), "before", req.GetBefore(), "limit", req.GetLimit(),
	), nil, "", "")
}

func (s *grpcDaemonService) Containers(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/containers", nil, nil, "", "")
}

func (s *grpcDaemonService) ContainerInspect(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/containers/"+pathEscape(req.GetId())+"/inspect", nil, nil, "", "")
}

func (s *grpcDaemonService) ContainerStats(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/containers/"+pathEscape(req.GetId())+"/stats", nil, nil, "", "")
}

func (s *grpcDaemonService) ContainerLogs(ctx context.Context, req *daemonpb.ContainerLogsRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/containers/"+pathEscape(req.GetId())+"/logs", queryParams(
		"source", req.GetSource(), "lines", req.GetLines(),
	), nil, "", "")
}

func (s *grpcDaemonService) ContainerUpdateCheck(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/containers/"+pathEscape(req.GetId())+"/update-check", nil, nil, "", "")
}

func (s *grpcDaemonService) ContainerUpdates(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/updates", nil, nil, "", "")
}

func (s *grpcDaemonService) Images(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/images", nil, nil, "", "")
}

func (s *grpcDaemonService) Processes(ctx context.Context, req *daemonpb.ProcessesRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/processes", queryParams("limit", req.GetLimit()), nil, "", "")
}

func (s *grpcDaemonService) Systemd(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/systemd", nil, nil, "", "")
}

func (s *grpcDaemonService) DatabaseMetrics(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/database-metrics", nil, nil, "", "")
}

func (s *grpcDaemonService) Runtimes(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/runtimes", nil, nil, "", "")
}

func (s *grpcDaemonService) WatchedProcesses(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/watched-processes", nil, nil, "", "")
}

func (s *grpcDaemonService) AddWatchedProcess(ctx context.Context, req *daemonpb.WatchedProcessRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/watched-processes", nil, jsonBody(map[string]any{"name": req.GetName()}), "application/json", "")
}

func (s *grpcDaemonService) RemoveWatchedProcess(ctx context.Context, req *daemonpb.NameRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/watched-processes/"+pathEscape(req.GetName()), nil, nil, "", "")
}

func (s *grpcDaemonService) ProcessHistory(ctx context.Context, req *daemonpb.ProcessHistoryRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/process-history", queryParams(
		"name", req.GetName(), "from", req.GetFrom(), "to", req.GetTo(), "limit", req.GetLimit(),
	), nil, "", "")
}

func (s *grpcDaemonService) SelfUpdateStatus(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/self-update", nil, nil, "", "")
}

// ---- actions, operations & tasks ----

func (s *grpcDaemonService) InvokeAction(ctx context.Context, req *daemonpb.ActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/actions/"+pathEscape(req.GetName()), nil, req.GetBody(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) InvokeWebhook(ctx context.Context, req *daemonpb.ActionRequest) (*daemonpb.JsonResponse, error) {
	headers := map[string]string{}
	if signature := strings.TrimSpace(req.GetSignature()); signature != "" {
		headers["X-MaidCafe-Signature"] = signature
	}
	resp, err := s.invokeHTTP(
		ctx,
		http.MethodPost,
		"/api/v1/webhooks/"+pathEscape(req.GetName()),
		nil,
		req.GetBody(),
		"application/json",
		headers,
		req.GetInvokedBy(),
	)
	if err != nil {
		return nil, err
	}
	if resp.status >= http.StatusBadRequest {
		return nil, grpcStatusFromHTTP(resp.status, resp.body)
	}
	return &daemonpb.JsonResponse{
		Status:  int32(resp.status),
		Json:    resp.body,
		Headers: headerMap(resp.headers),
	}, nil
}

func (s *grpcDaemonService) ContainerAction(ctx context.Context, req *daemonpb.ContainerActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/containers/"+pathEscape(req.GetId())+"/"+pathEscape(req.GetAction()), nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) KillProcess(ctx context.Context, req *daemonpb.KillProcessRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/processes/"+strconv.Itoa(int(req.GetPid()))+"/kill", nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) SystemdAction(ctx context.Context, req *daemonpb.SystemdActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/systemd/"+pathEscape(req.GetUnit())+"/"+pathEscape(req.GetAction()), nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) PackageAction(ctx context.Context, req *daemonpb.PackageActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/packages/"+pathEscape(req.GetAction()), nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) FirewallAction(ctx context.Context, req *daemonpb.FirewallActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/firewall/"+pathEscape(req.GetAction()), nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) ComposeAction(ctx context.Context, req *daemonpb.ComposeActionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/compose/"+pathEscape(req.GetProject())+"/"+pathEscape(req.GetAction()), nil, req.GetJson(), "application/json", req.GetInvokedBy())
}

func (s *grpcDaemonService) ListTasks(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/tasks", nil, nil, "", "")
}

func (s *grpcDaemonService) GetTask(ctx context.Context, req *daemonpb.GetTaskRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/tasks/"+pathEscape(req.GetId()), queryParams("since", req.GetSince()), nil, "", "")
}

func (s *grpcDaemonService) CancelTask(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/tasks/"+pathEscape(req.GetId())+"/cancel", nil, nil, "application/json", "")
}

func (s *grpcDaemonService) ComposeStacks(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/compose/stacks", nil, nil, "", "")
}

func (s *grpcDaemonService) ScanComposeStacks(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/compose/stacks/scan", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) RemoveComposeStack(ctx context.Context, req *daemonpb.ProjectRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/compose/stacks/"+pathEscape(req.GetProject()), nil, nil, "", "")
}

func (s *grpcDaemonService) ListAudit(ctx context.Context, req *daemonpb.LimitRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/audit", queryParams("limit", req.GetLimit()), nil, "", "")
}

func (s *grpcDaemonService) ClearAudit(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/audit", nil, nil, "", "")
}

// ---- files ----

func (s *grpcDaemonService) FileRoots(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/files/roots", nil, nil, "", "")
}

func (s *grpcDaemonService) FileList(ctx context.Context, req *daemonpb.PathRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/files/list", queryParams("path", req.GetPath()), nil, "", "")
}

func (s *grpcDaemonService) FileStat(ctx context.Context, req *daemonpb.FileStatRequest) (*daemonpb.JsonResponse, error) {
	pairs := []string{"path", req.GetPath()}
	if req.Follow != nil {
		pairs = append(pairs, "follow", strconv.FormatBool(req.GetFollow()))
	}
	return s.callJSON(ctx, http.MethodGet, "/api/v1/files/stat", queryParams(pairs...), nil, "", "")
}

func (s *grpcDaemonService) FileRead(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/read", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) FileContent(ctx context.Context, req *daemonpb.FileContentRequest) (*daemonpb.FileContentResponse, error) {
	resp, err := s.invokeHTTP(ctx, http.MethodGet, "/api/v1/files/content", queryParams(
		"path", req.GetPath(), "offset", req.GetOffset(), "limit", req.GetLimit(),
	), nil, "", nil, "")
	if err != nil {
		return nil, err
	}
	if resp.status >= http.StatusBadRequest {
		return nil, grpcStatusFromHTTP(resp.status, resp.body)
	}
	size := int64(len(resp.body))
	if raw := resp.headers.Get("X-MaidCafe-File-Size"); raw != "" {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			size = parsed
		}
	}
	return &daemonpb.FileContentResponse{Content: resp.body, Size: size}, nil
}

func (s *grpcDaemonService) FileWriteContent(ctx context.Context, req *daemonpb.FileWriteContentRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPut, "/api/v1/files/content", queryParams("path", req.GetPath()), req.GetContent(), "application/octet-stream", "")
}

func (s *grpcDaemonService) FileWrite(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/write", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) FileMkdir(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/mkdir", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) FileMove(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/move", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) FileCopy(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/copy", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) FileDelete(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/files/delete", nil, req.GetJson(), "application/json", "")
}

// ---- terminal control (the pty stream lives in grpc_terminal.go) ----

func (s *grpcDaemonService) TerminalSessions(ctx context.Context, req *daemonpb.TerminalSessionsRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/terminal/sessions", queryParams("user", req.GetUser()), nil, "", "")
}

func (s *grpcDaemonService) KillTerminalSession(ctx context.Context, req *daemonpb.KillTerminalSessionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/terminal/sessions/"+pathEscape(req.GetName()), queryParams("user", req.GetUser()), nil, "", "")
}

// ---- agent ----

func (s *grpcDaemonService) AgentHealth(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/health", nil, nil, "", "")
}

func (s *grpcDaemonService) AgentCapabilities(ctx context.Context, req *daemonpb.AgentCapabilitiesRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/capabilities", queryParams(
		"agent", req.GetAgent(), "cwd", req.GetCwd(), "refresh", req.GetRefresh(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentPermissions(ctx context.Context, _ *daemonpb.Empty) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/permissions", nil, nil, "", "")
}

func (s *grpcDaemonService) AgentSessions(ctx context.Context, req *daemonpb.AgentSessionsRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions", queryParams("include_archived", req.GetIncludeArchived()), nil, "", "")
}

func (s *grpcDaemonService) AgentStart(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentSessionGet(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId()), nil, nil, "", "")
}

func (s *grpcDaemonService) AgentSessionDelete(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/agent/sessions/"+pathEscape(req.GetId()), nil, nil, "", "")
}

func (s *grpcDaemonService) AgentArchive(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/archive", nil, nil, "application/json", "")
}

func (s *grpcDaemonService) AgentUnarchive(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/unarchive", nil, nil, "application/json", "")
}

func (s *grpcDaemonService) AgentAck(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/ack", nil, nil, "application/json", "")
}

func (s *grpcDaemonService) AgentQueueClear(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodDelete, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/queue", nil, nil, "", "")
}

func (s *grpcDaemonService) AgentPermissionRespond(ctx context.Context, req *daemonpb.AgentPermissionRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/permissions/"+pathEscape(req.GetRequestId()), nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentEvents(ctx context.Context, req *daemonpb.AgentEventsRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/events", queryParams(
		"since", req.GetSince(), "wait", req.GetWait(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentInput(ctx context.Context, req *daemonpb.AgentBodyRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/input", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentKeys(ctx context.Context, req *daemonpb.AgentBodyRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/keys", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentAbort(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/abort", nil, nil, "application/json", "")
}

func (s *grpcDaemonService) AgentConfig(ctx context.Context, req *daemonpb.AgentBodyRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPatch, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/config", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentCommands(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/commands", nil, nil, "", "")
}

func (s *grpcDaemonService) AgentFsList(ctx context.Context, req *daemonpb.AgentFsListRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/fs/list", queryParams(
		"path", req.GetPath(), "limit", req.GetLimit(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentFsComplete(ctx context.Context, req *daemonpb.AgentFsCompleteRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/fs/complete", queryParams(
		"cwd", req.GetCwd(), "path", req.GetPath(), "limit", req.GetLimit(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentComplete(ctx context.Context, req *daemonpb.AgentCompleteRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/complete", queryParams(
		"path", req.GetPath(), "limit", req.GetLimit(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentPreview(ctx context.Context, req *daemonpb.AgentPreviewRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/preview", queryParams("path", req.GetPath()), nil, "", "")
}

func (s *grpcDaemonService) AgentUpload(ctx context.Context, req *daemonpb.AgentBodyRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/files", nil, req.GetJson(), "application/json", "")
}

func (s *grpcDaemonService) AgentGitStatus(ctx context.Context, req *daemonpb.IdRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/git/status", nil, nil, "", "")
}

func (s *grpcDaemonService) AgentGitDiff(ctx context.Context, req *daemonpb.AgentGitDiffRequest) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodGet, "/api/v1/agent/sessions/"+pathEscape(req.GetId())+"/git/diff", queryParams(
		"path", req.GetPath(), "untracked", req.GetUntracked(),
	), nil, "", "")
}

func (s *grpcDaemonService) AgentHooks(ctx context.Context, req *daemonpb.JsonBody) (*daemonpb.JsonResponse, error) {
	return s.callJSON(ctx, http.MethodPost, "/api/v1/agent/hooks", nil, req.GetJson(), "application/json", "")
}

// ---- streaming ----

func (s *grpcDaemonService) StreamEvents(req *daemonpb.StreamEventsRequest, stream daemonpb.DaemonService_StreamEventsServer) error {
	ctx := stream.Context()
	if err := s.requireSecret(ctx, s.app.cfg.MetricsSecret); err != nil {
		return err
	}
	if !s.app.hasModule(config.ModuleStream) || s.app.hub == nil {
		return status.Error(codes.NotFound, "stream module disabled")
	}
	types, err := parseEventsParam(strings.Join(req.GetEvents(), ","))
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if len(types) == 0 {
		types = append([]string(nil), streamEventTypes...)
	}
	rt := s.app.rt.Load()
	processesLimit, err := parseProcessesLimit(req.GetProcessesLimit(), rt.processesLimit)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	hello := ginH{
		"stream":  "v1",
		"version": rt.version,
		"intervals": ginH{
			"metric":          int(rt.intervals.stream.Seconds()),
			"containers":      int(rt.intervals.containers.Seconds()),
			"images":          int(rt.intervals.images.Seconds()),
			"processes":       int(rt.intervals.processes.Seconds()),
			"systemd":         int(rt.intervals.systemd.Seconds()),
			"runtimes":        int(rt.intervals.runtimes.Seconds()),
			"databaseMetrics": int(rt.intervals.database.Seconds()),
			"logs":            int(rt.intervals.logs.Seconds()),
		},
	}
	helloData, err := json.Marshal(hello)
	if err != nil {
		return status.Errorf(codes.Internal, "encode hello: %v", err)
	}
	if err := stream.Send(&daemonpb.StreamEvent{Event: "hello", Data: helloData}); err != nil {
		return err
	}
	sub := s.app.hub.Subscribe(types, WithProcessesLimit(processesLimit))
	defer s.app.hub.Unsubscribe(sub)
	for {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case frame, ok := <-sub.C:
			if !ok {
				return nil
			}
			event, data := parseSSEFrameBytes(frame)
			if event == "" {
				continue
			}
			if err := stream.Send(&daemonpb.StreamEvent{Event: event, Data: data}); err != nil {
				return err
			}
		}
	}
}

// ginH is a tiny alias so the hello payload matches the HTTP stream's shape.
type ginH map[string]any

func parseSSEFrameBytes(frame []byte) (string, []byte) {
	text := string(frame)
	var event string
	var data []byte
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			raw := strings.TrimPrefix(line, "data:")
			raw = strings.TrimPrefix(raw, " ")
			data = []byte(raw)
		}
	}
	return event, data
}

func (s *grpcDaemonService) AgentEventsStream(req *daemonpb.AgentEventsStreamRequest, stream daemonpb.DaemonService_AgentEventsStreamServer) error {
	ctx := stream.Context()
	rt := s.app.rt.Load()
	expected := agentExpectedSecret(rt.agent, rt.terminal, s.app.cfg.MetricsSecret)
	if err := s.requireSecret(ctx, expected); err != nil {
		return err
	}
	if !s.app.hasModule(config.ModuleAgent) || s.app.agent == nil {
		return status.Error(codes.NotFound, "agent module disabled")
	}
	if !rt.agent.Enabled {
		return status.Error(codes.PermissionDenied, "agent module disabled")
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return status.Error(codes.InvalidArgument, "session id is required")
	}
	var since uint64
	if raw := strings.TrimSpace(req.GetSince()); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return status.Error(codes.InvalidArgument, "since must be a non-negative integer")
		}
		since = parsed
	}
	own := false
	if _, found := s.app.ownSession(id); found {
		own = true
	} else {
		view, err := s.app.agent.resolveSession(ctx, rt.agent, id)
		if err != nil {
			return status.Error(codes.NotFound, err.Error())
		}
		s.app.agent.ensureCapture(ctx, rt.agent, view)
		s.app.agent.ensureWatcher(view)
	}
	if err := stream.Send(&daemonpb.StreamEvent{Event: "hello", Data: []byte(`{"stream":"agent-events","version":1}`)}); err != nil {
		return err
	}
	cursor := since
	const wait = 10 * time.Second
	for {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		var payload map[string]any
		if own {
			page, err := s.app.agentMgr.Events(ctx, id, cursor, wait)
			if err != nil {
				data, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
				_ = stream.Send(&daemonpb.StreamEvent{Event: "error", Data: data})
				return nil
			}
			cursor = page.Cursor
			payload = map[string]any{
				"ok": true, "cursor": page.Cursor, "events": page.Events,
				"state": page.State, "commands": page.Commands,
			}
		} else {
			events, next := s.app.agent.events(ctx, id, int64(cursor), wait)
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}
			if next > 0 {
				cursor = uint64(next)
			}
			if events == nil {
				events = []agentEvent{}
			}
			payload = map[string]any{"ok": true, "cursor": cursor, "events": events}
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return status.Errorf(codes.Internal, "encode events: %v", err)
		}
		if err := stream.Send(&daemonpb.StreamEvent{Event: "events", Data: data}); err != nil {
			return err
		}
	}
}

// effectiveDaemonConfig overlays the live reloadable snapshot on the startup
// config so Info reflects what is actually running (including hot reloads).
func (a *App) effectiveDaemonConfig() config.DaemonConfig {
	cfg := a.cfg
	rt := a.rt.Load()
	if rt == nil {
		cfg.Version = a.effectiveVersion(cfg.Version)
		return cfg
	}
	cfg.Actions = rt.actions
	cfg.Alarms = rt.alarms
	cfg.Jobs = rt.jobs
	cfg.LogAlerts = rt.logAlerts
	cfg.Runtimes = rt.runtimes
	cfg.WatchedProcesses = rt.watchedProcesses
	cfg.ProcessesLimit = rt.processesLimit
	cfg.ScriptTimeout = rt.scriptTimeout
	cfg.MaxBodyBytes = rt.maxBodyBytes
	cfg.MaxConcurrentRuns = rt.maxConcurrentRuns
	cfg.CloudURL = rt.cloudURL
	cfg.CloudSecret = rt.cloudSecret
	cfg.LogsUploadEnabled = rt.logsUploadEnabled
	cfg.LogsUploadInterval = rt.logsUploadInterval
	cfg.LogsUploadBatchLines = rt.logsUploadBatchLines
	cfg.LogsUploadMinLevel = rt.logsUploadMinLevel
	cfg.ManagedContainers = rt.managedContainers
	cfg.ManagedComposes = rt.managedComposes
	cfg.StatusUploadEnabled = rt.statusUploadEnabled
	cfg.Terminal = rt.terminal
	cfg.Files = rt.files
	cfg.Agent = rt.agent
	cfg.Compose = rt.compose
	cfg.Priv = rt.priv
	cfg.AutoUpdate = rt.autoUpdate
	cfg.MetricsInterval = rt.intervals.metrics
	cfg.StreamInterval = rt.intervals.stream
	cfg.ContainersInterval = rt.intervals.containers
	cfg.ImagesInterval = rt.intervals.images
	cfg.ProcessesInterval = rt.intervals.processes
	cfg.SystemdInterval = rt.intervals.systemd
	cfg.RuntimesInterval = rt.intervals.runtimes
	cfg.DatabaseMetricsInterval = rt.intervals.database
	cfg.LogsInterval = rt.intervals.logs
	cfg.UpdateCheckInterval = rt.intervals.updateCheck
	cfg.Version = a.effectiveVersion(cfg.Version)
	return cfg
}

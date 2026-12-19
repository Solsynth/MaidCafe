package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

type stdioRequest struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Action string          `json:"action"`
	Name   string          `json:"name"`
	Body   json.RawMessage `json:"body"`
}

type stdioResponse struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

type stdioEvent struct {
	Type  string `json:"type"`
	Event string `json:"event"`
	Data  any    `json:"data"`
}

type stdioActionResult struct {
	request stdioRequest
	result  executionResponse
	err     *requestError
	// fileResult carries a file API action's decoded result. It is a separate
	// field because file actions return their own shapes rather than an
	// execution response.
	fileResult any
}

func (a *App) runStdio(ctx context.Context) error {
	requests := make(chan []byte)
	scanErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		bufferSize := int(a.cfg.MaxBodyBytes) + 64*1024
		scanner.Buffer(make([]byte, 64*1024), bufferSize)
		for scanner.Scan() {
			requests <- append([]byte(nil), scanner.Bytes()...)
		}
		if err := scanner.Err(); err != nil {
			scanErr <- err
			return
		}
		close(requests)
	}()

	var writeMu syncWriter
	write := func(value any) error {
		writeMu.mu.Lock()
		defer writeMu.mu.Unlock()
		return json.NewEncoder(os.Stdout).Encode(value)
	}
	if err := write(stdioEvent{Type: "event", Event: "ready", Data: map[string]any{
		"id":        a.cfg.ID,
		"transport": "stdio",
	}}); err != nil {
		return err
	}

	results := make(chan stdioActionResult)
	var metricsC <-chan time.Time
	if a.metrics != nil {
		ticker := time.NewTicker(a.cfg.MetricsInterval)
		defer ticker.Stop()
		metricsC = ticker.C
		a.metrics.Record()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-scanErr:
			return err
		case raw, ok := <-requests:
			if !ok {
				return nil
			}
			var request stdioRequest
			if err := json.Unmarshal(raw, &request); err != nil {
				if err := write(stdioResponse{Type: "response", OK: false, Error: err.Error()}); err != nil {
					return err
				}
				continue
			}
			action := strings.ToLower(strings.TrimSpace(request.Action))
			// File API actions arrive as their slug (files.list, files.read,
			// files.write, ...) with the parameters in the body. Like actions
			// and native operations, no signature is needed: the SSH pipe is
			// the transport, and reaching it already required the account's
			// SSH credentials. The daemon's own [daemon.files] policy still
			// applies, so the pipe cannot reach outside the configured roots.
			if isFileActionSlug(action) {
				if !a.hasModule(config.ModuleFiles) {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "files module disabled"}); err != nil {
						return err
					}
					continue
				}
				body, err := stdioBody(request.Body)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				go func(request stdioRequest, body []byte) {
					result, requestErr := a.runStdioFileAction(ctx, action, body)
					results <- stdioActionResult{request: request, err: requestErr, fileResult: result}
				}(request, body)
				continue
			}
			// Native operations arrive as their slug (container.restart,
			// process.kill, systemd.restart, compose.up) with the identity in
			// the body; the transport is the SSH pipe, so no signature is
			// needed, mirroring configured actions.
			if isNativeOpSlug(action) {
				if !a.hasModule(config.ModuleOperations) || a.ops == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "operations module disabled"}); err != nil {
						return err
					}
					continue
				}
				body, err := stdioBody(request.Body)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				go func(request stdioRequest, body []byte) {
					var params opParams
					if len(body) > 0 {
						var values map[string]any
						if json.Unmarshal(body, &values) == nil {
							params = nativeParamsFromValues(action, values)
						}
					}
					result, _, requestErr := a.ops.dispatch(ctx, action, params, "stdio", "stdio")
					results <- stdioActionResult{request: request, result: result, err: requestErr}
				}(request, body)
				continue
			}
			switch action {
			case "health":
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: map[string]any{
					"id":        a.cfg.ID,
					"mode":      "daemon",
					"transport": "stdio",
				}}); err != nil {
					return err
				}
			case "metrics":
				if !a.hasModule(config.ModuleMetrics) || a.metrics == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "metrics module disabled"}); err != nil {
						return err
					}
					continue
				}
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: a.metrics.Collect()}); err != nil {
					return err
				}
			case "runtimes":
				if !a.hasModule(config.ModuleRuntimes) || a.runtimes == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "runtimes module disabled"}); err != nil {
						return err
					}
					continue
				}
				data, err := a.runtimes.collect(ctx)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: json.RawMessage(data)}); err != nil {
					return err
				}
			case "watched-processes":
				if !a.hasModule(config.ModuleRuntimes) || a.watched == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "runtimes module disabled"}); err != nil {
						return err
					}
					continue
				}
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: map[string]any{"processes": a.watched.List()}}); err != nil {
					return err
				}
			case "watched-process-add", "watched-process-remove":
				if !a.hasModule(config.ModuleRuntimes) || a.watched == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "runtimes module disabled"}); err != nil {
						return err
					}
					continue
				}
				body, err := stdioBody(request.Body)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				var req struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "invalid JSON body"}); err != nil {
						return err
					}
					continue
				}
				name := strings.TrimSpace(req.Name)
				if !config.ValidWatchedProcessName(name) {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "name must match [A-Za-z0-9][A-Za-z0-9._-]*"}); err != nil {
						return err
					}
					continue
				}
				var processes []string
				if strings.HasSuffix(request.Action, "add") {
					processes, err = a.watched.Add(name)
				} else {
					processes, err = a.watched.Remove(name)
				}
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: map[string]any{"processes": processes}}); err != nil {
					return err
				}
			case "process-history":
				if !a.hasModule(config.ModuleRuntimes) || a.runtimes == nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "runtimes module disabled"}); err != nil {
						return err
					}
					continue
				}
				body, err := stdioBody(request.Body)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				var req struct {
					Name  string `json:"name"`
					From  string `json:"from"`
					To    string `json:"to"`
					Limit int    `json:"limit"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "invalid JSON body"}); err != nil {
						return err
					}
					continue
				}
				name := strings.TrimSpace(req.Name)
				if !config.ValidWatchedProcessName(name) {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "name must match [A-Za-z0-9][A-Za-z0-9._-]*"}); err != nil {
						return err
					}
					continue
				}
				var from, to *time.Time
				if req.From != "" {
					parsed, parseErr := time.Parse(time.RFC3339, req.From)
					if parseErr != nil {
						if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "from must be RFC3339"}); err != nil {
							return err
						}
						continue
					}
					from = &parsed
				}
				if req.To != "" {
					parsed, parseErr := time.Parse(time.RFC3339, req.To)
					if parseErr != nil {
						if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "to must be RFC3339"}); err != nil {
							return err
						}
						continue
					}
					to = &parsed
				}
				samples := a.runtimes.history.Query(name, from, to, req.Limit)
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true, Result: map[string]any{"name": name, "samples": samples}}); err != nil {
					return err
				}
			case "action", "invoke":
				if !a.hasModule(config.ModuleWebhooks) {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "webhooks module disabled"}); err != nil {
						return err
					}
					continue
				}
				body, err := stdioBody(request.Body)
				if err != nil {
					if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: err.Error()}); err != nil {
						return err
					}
					continue
				}
				go func(request stdioRequest, body []byte) {
					result, requestErr := a.executor.RunAction(ctx, request.Name, body, "stdio", "stdio")
					results <- stdioActionResult{request: request, result: result, err: requestErr}
				}(request, body)
			case "shutdown":
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: true}); err != nil {
					return err
				}
				return nil
			default:
				if err := write(stdioResponse{Type: "response", ID: request.ID, OK: false, Error: "unsupported action"}); err != nil {
					return err
				}
			}
		case result := <-results:
			if result.err != nil {
				if err := write(stdioResponse{Type: "response", ID: result.request.ID, OK: false, Error: result.err.message}); err != nil {
					return err
				}
				continue
			}
			if result.fileResult != nil {
				if err := write(stdioResponse{Type: "response", ID: result.request.ID, OK: true, Result: result.fileResult}); err != nil {
					return err
				}
				continue
			}
			if err := write(stdioResponse{Type: "response", ID: result.request.ID, OK: result.result.OK, Result: result.result}); err != nil {
				return err
			}
		case <-metricsC:
			metrics := a.metrics.Record()
			if pub := a.publish(); pub != nil {
				pub.PublishMetrics(context.Background(), metrics)
				var report []config.WebhookConfig
				if a.hasModule(config.ModuleOperations) {
					report = append(report, nativeOpReport()...)
				}
				if a.hasModule(config.ModuleWebhooks) {
					report = append(report, a.rt.Load().actions...)
				}
				pub.PublishActions(context.Background(), report)
			}
			if err := write(stdioEvent{Type: "event", Event: "metrics", Data: metrics}); err != nil {
				return err
			}
		}
	}
}

func stdioBody(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []byte(text), nil
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("body must be valid JSON or a string")
	}
	return raw, nil
}

type syncWriter struct {
	mu sync.Mutex
}

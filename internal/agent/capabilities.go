package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ModelOption describes one model exposed by a coding-agent CLI on this host.
type ModelOption struct {
	ID                     string   `json:"id"`
	DisplayName            string   `json:"display_name,omitempty"`
	Provider               string   `json:"provider,omitempty"`
	SupportsReasoning      bool     `json:"supports_reasoning"`
	ReasoningEfforts       []string `json:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	ContextWindow          *int     `json:"context_window,omitempty"`
}

// Capabilities is the live model/config probe result for one agent on this
// host. The shape mirrors MaidKit's MaidAgentCapabilities so a daemon host can
// replace local CLI probing.
type Capabilities struct {
	Agent                  string        `json:"agent"`
	Available              bool          `json:"available"`
	BinaryPath             string        `json:"binary_path,omitempty"`
	Models                 []ModelOption `json:"models"`
	DefaultModel           string        `json:"default_model,omitempty"`
	DefaultReasoningEffort string        `json:"default_reasoning_effort,omitempty"`
	ReasoningEfforts       []string      `json:"reasoning_efforts,omitempty"`
	Error                  string        `json:"error,omitempty"`
	LoadedAt               string        `json:"loaded_at"`
}

type capabilityCacheEntry struct {
	capabilities Capabilities
	expires      time.Time
}

// Capabilities probes an agent's available models and default configuration,
// caching the result for five minutes unless refresh is requested.
func (m *Manager) Capabilities(ctx context.Context, agentID, cwd string, refresh bool) (Capabilities, error) {
	agentID = strings.ToLower(trimSpace(agentID))
	if agentID == "" {
		return Capabilities{}, NewError(400, "agent is required")
	}
	spec, ok := Spec(agentID)
	if !ok {
		return Capabilities{}, NewError(400, "unknown agent %q", agentID)
	}
	if !m.allowedAgent(agentID) {
		return Capabilities{
			Agent: agentID, Available: false, Models: []ModelOption{},
			Error:    "agent is disabled by daemon.agent.allowedAgents",
			LoadedAt: formatTime(time.Now()),
		}, nil
	}
	cwd = trimSpace(cwd)
	if cwd == "" {
		cwd = trimSpace(m.policy().Cwd)
	}
	if cwd == "" {
		cwd = homeDirFor(m.policy().User)
	}
	if cwd != "" && isScratchpadDir(cwd) {
		_ = m.ensureDir(cwd)
	}
	if cwd != "" {
		if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
			fallback := homeDirFor(m.policy().User)
			if fallback != "" {
				if info, err := os.Stat(fallback); err == nil && info.IsDir() {
					cwd = fallback
				} else {
					cwd = os.TempDir()
				}
			} else {
				cwd = os.TempDir()
			}
		}
	}
	cacheKey := agentID + "\x00" + cwd
	if !refresh {
		m.capMu.Lock()
		if entry, ok := m.capCache[cacheKey]; ok && time.Now().Before(entry.expires) {
			m.capMu.Unlock()
			return entry.capabilities, nil
		}
		m.capMu.Unlock()
	}
	result := m.probeCapabilities(ctx, spec, cwd)
	m.capMu.Lock()
	if m.capCache == nil {
		m.capCache = make(map[string]capabilityCacheEntry)
	}
	m.capCache[cacheKey] = capabilityCacheEntry{capabilities: result, expires: time.Now().Add(5 * time.Minute)}
	m.capMu.Unlock()
	return result, nil
}

func (m *Manager) probeCapabilities(ctx context.Context, spec AgentSpec, cwd string) Capabilities {
	now := formatTime(time.Now())
	binary, err := m.resolveBinary(spec)
	if err != nil {
		return Capabilities{
			Agent: spec.ID, Available: false, Models: []ModelOption{},
			Error: err.Error(), LoadedAt: now,
		}
	}
	base := Capabilities{Agent: spec.ID, Available: true, BinaryPath: binary, Models: []ModelOption{}, LoadedAt: now}
	switch spec.ID {
	case "omp", "pi":
		return m.probePiCapabilities(ctx, spec, binary, cwd, base)
	case "opencode":
		return m.probeOpenCodeCapabilities(ctx, binary, base)
	case "antigravity":
		return m.probeACPCapabilities(ctx, binary, cwd, base)
	case "codex":
		return m.probeCodexCapabilities(ctx, binary, base)
	case "claude":
		return m.probeClaudeCapabilities(ctx, binary, base)
	default:
		return base
	}
}

func (m *Manager) probePiCapabilities(ctx context.Context, spec AgentSpec, binary, cwd string, base Capabilities) Capabilities {
	if cwd == "" {
		cwd = homeDirFor(m.policy().User)
	}
	stdout, _, err := m.runCapture(ctx, binary, []string{"--mode", "rpc"},
		"{\"type\":\"get_available_models\"}\n{\"type\":\"get_state\"}\n", cwd, 12*time.Second, true)
	if err != nil && trimSpace(stdout) == "" {
		base.Error = err.Error()
		return base
	}
	models := []ModelOption{}
	seen := map[string]bool{}
	effortsSet := map[string]bool{}
	var defaultModel, defaultEffort string
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := trimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		switch strVal(m["type"]) {
		case "response":
			data, _ := m["data"].(map[string]any)
			switch strVal(m["command"]) {
			case "get_available_models":
				if data == nil {
					continue
				}
				rawModels, _ := data["models"].([]any)
				for _, rawModel := range rawModels {
					modelMap, ok := rawModel.(map[string]any)
					if !ok {
						continue
					}
					rawID := strVal(modelMap["id"])
					if rawID == "" {
						continue
					}
					providerID := strVal(modelMap["provider"])
					canonical := rawID
					if providerID != "" && !strings.HasPrefix(rawID, providerID+"/") {
						canonical = providerID + "/" + rawID
					}
					if seen[canonical] {
						continue
					}
					seen[canonical] = true
					reasoning := boolVal(modelMap["reasoning"])
					var efforts []string
					if thinking, ok := modelMap["thinking"].(map[string]any); ok {
						if rawEfforts, ok := thinking["efforts"].([]any); ok {
							for _, rawEffort := range rawEfforts {
								if effort := strVal(rawEffort); effort != "" && !containsString(efforts, effort) {
									efforts = append(efforts, effort)
									effortsSet[effort] = true
								}
							}
						}
					}
					if reasoning && len(efforts) == 0 {
						efforts = []string{"off", "minimal", "low", "medium", "high", "xhigh"}
					}
					var contextWindow *int
					if cw := intPtr(modelMap["contextWindow"]); cw != nil {
						value := *cw
						contextWindow = &value
					}
					models = append(models, ModelOption{
						ID: canonical, DisplayName: strVal(modelMap["name"]),
						Provider: providerID, SupportsReasoning: reasoning || len(efforts) > 0,
						ReasoningEfforts: efforts, ContextWindow: contextWindow,
					})
				}
			case "get_state":
				if data == nil {
					continue
				}
				if modelID := rpcModelID(data["model"]); modelID != "" {
					defaultModel = modelID
				}
				defaultEffort = firstNonEmpty(strVal(data["thinkingLevel"]), strVal(data["reasoningEffort"]), defaultEffort)
			}
		case "available_commands_update":
			if commands, ok := m["commands"].([]any); ok {
				for _, rawCommand := range commands {
					command, ok := rawCommand.(map[string]any)
					if !ok || strVal(command["name"]) != "effort" {
						continue
					}
					if subs, ok := command["subcommands"].([]any); ok {
						for _, rawSub := range subs {
							if sub, ok := rawSub.(map[string]any); ok {
								if name := strVal(sub["name"]); name != "" {
									effortsSet[name] = true
								}
							}
						}
					}
				}
			}
		}
	}
	base.Models = models
	if defaultModel == "" && len(models) > 0 {
		defaultModel = models[0].ID
	}
	base.DefaultModel = defaultModel
	base.DefaultReasoningEffort = defaultEffort
	base.ReasoningEfforts = sortedEfforts(effortsSet)
	return base
}

func (m *Manager) probeOpenCodeCapabilities(ctx context.Context, binary string, base Capabilities) Capabilities {
	stdout, _, modelsErr := m.runCapture(ctx, binary, []string{"models"}, "", "", 12*time.Second, false)
	if modelsErr != nil && trimSpace(stdout) == "" {
		base.Error = modelsErr.Error()
		return base
	}
	configRaw := m.readUserFile(ctx, filepath.Join(homeDirFor(m.policy().User), ".config", "opencode", "opencode.json"))
	var defaultModel string
	variantsByModel := map[string][]string{}
	effortsSet := map[string]bool{}
	if trimSpace(configRaw) != "" {
		var decoded map[string]any
		if json.Unmarshal([]byte(configRaw), &decoded) == nil {
			defaultModel = strVal(decoded["model"])
			if providers, ok := decoded["provider"].(map[string]any); ok {
				for providerID, rawProvider := range providers {
					provider, ok := rawProvider.(map[string]any)
					if !ok {
						continue
					}
					modelsMap, ok := provider["models"].(map[string]any)
					if !ok {
						continue
					}
					for modelID, rawModel := range modelsMap {
						model, ok := rawModel.(map[string]any)
						if !ok {
							continue
						}
						fullID := modelID
						if !strings.HasPrefix(fullID, providerID+"/") {
							fullID = providerID + "/" + fullID
						}
						if variants, ok := model["variants"].(map[string]any); ok {
							var list []string
							for key := range variants {
								if trimSpace(key) != "" {
									list = append(list, trimSpace(key))
								}
							}
							sort.Strings(list)
							if len(list) > 0 {
								variantsByModel[fullID] = list
								for _, variant := range list {
									effortsSet[variant] = true
								}
							}
						}
					}
				}
			}
		}
	}
	models := []ModelOption{}
	seen := map[string]bool{}
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := trimSpace(rawLine)
		if line == "" || strings.ContainsAny(line, " \t") ||
			strings.HasPrefix(line, "INFO") || strings.HasPrefix(line, "WARN") || strings.HasPrefix(line, "ERROR") {
			continue
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		provider := ""
		display := line
		if slash := strings.IndexByte(line, '/'); slash > 0 {
			provider = line[:slash]
			display = line[slash+1:]
		}
		variants := append([]string(nil), variantsByModel[line]...)
		models = append(models, ModelOption{
			ID: line, DisplayName: display, Provider: provider,
			SupportsReasoning: len(variants) > 0, ReasoningEfforts: variants,
		})
	}
	if defaultModel != "" && !seen[defaultModel] {
		provider := ""
		display := defaultModel
		if slash := strings.IndexByte(defaultModel, '/'); slash > 0 {
			provider = defaultModel[:slash]
			display = defaultModel[slash+1:]
		}
		variants := append([]string(nil), variantsByModel[defaultModel]...)
		models = append([]ModelOption{{
			ID: defaultModel, DisplayName: display, Provider: provider,
			SupportsReasoning: len(variants) > 0, ReasoningEfforts: variants,
		}}, models...)
	}
	base.Models = models
	if defaultModel != "" {
		base.DefaultModel = defaultModel
	} else if len(models) > 0 {
		base.DefaultModel = models[0].ID
	}
	base.ReasoningEfforts = sortedEfforts(effortsSet)
	return base
}

var (
	codexModelPattern  = regexp.MustCompile(`(?m)^\s*model\s*=\s*["']([^"']+)["']`)
	codexEffortPattern = regexp.MustCompile(`(?m)^\s*model_reasoning_effort\s*=\s*["']([^"']+)["']`)
)

func (m *Manager) probeCodexCapabilities(ctx context.Context, _ string, base Capabilities) Capabilities {
	home := homeDirFor(m.policy().User)
	modelsRaw := m.readUserFile(ctx, filepath.Join(home, ".codex", "models_cache.json"))
	configRaw := m.readUserFile(ctx, filepath.Join(home, ".codex", "config.toml"))
	defaultModel := ""
	defaultEffort := ""
	if configRaw != "" {
		if match := codexModelPattern.FindStringSubmatch(configRaw); len(match) > 1 {
			defaultModel = trimSpace(match[1])
		}
		if match := codexEffortPattern.FindStringSubmatch(configRaw); len(match) > 1 {
			defaultEffort = trimSpace(match[1])
		}
	}
	models := []ModelOption{}
	seen := map[string]bool{}
	effortsSet := map[string]bool{}
	if trimSpace(modelsRaw) != "" {
		var decoded any
		if json.Unmarshal([]byte(modelsRaw), &decoded) == nil {
			var rawList []any
			switch value := decoded.(type) {
			case map[string]any:
				rawList, _ = value["models"].([]any)
			case []any:
				rawList = value
			}
			for _, rawModel := range rawList {
				modelMap, ok := rawModel.(map[string]any)
				if !ok {
					continue
				}
				id := firstNonEmpty(strVal(modelMap["slug"]), strVal(modelMap["id"]), strVal(modelMap["model"]))
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				var efforts []string
				rawLevels, _ := modelMap["supported_reasoning_levels"].([]any)
				if rawLevels == nil {
					rawLevels, _ = modelMap["reasoning_efforts"].([]any)
				}
				for _, rawLevel := range rawLevels {
					effort := ""
					if levelMap, ok := rawLevel.(map[string]any); ok {
						effort = firstNonEmpty(strVal(levelMap["effort"]), strVal(levelMap["level"]))
					} else {
						effort = strVal(rawLevel)
					}
					if effort != "" && !containsString(efforts, effort) {
						efforts = append(efforts, effort)
						effortsSet[effort] = true
					}
				}
				modelDefault := firstNonEmpty(strVal(modelMap["default_reasoning_level"]), strVal(modelMap["default_reasoning_effort"]))
				var contextWindow *int
				if cw := intPtr(modelMap["context_window"]); cw != nil {
					value := *cw
					contextWindow = &value
				}
				models = append(models, ModelOption{
					ID: id, DisplayName: firstNonEmpty(strVal(modelMap["display_name"]), strVal(modelMap["name"])),
					Provider: "openai", SupportsReasoning: len(efforts) > 0,
					ReasoningEfforts: efforts, DefaultReasoningEffort: modelDefault,
					ContextWindow: contextWindow,
				})
			}
		}
	}
	if defaultModel != "" && !seen[defaultModel] {
		models = append([]ModelOption{{
			ID: defaultModel, DisplayName: defaultModel, Provider: "openai",
			SupportsReasoning: len(effortsSet) > 0 || defaultEffort != "",
			ReasoningEfforts:  sortedEfforts(effortsSet), DefaultReasoningEffort: defaultEffort,
		}}, models...)
	}
	base.Models = models
	if defaultModel == "" && len(models) > 0 {
		defaultModel = models[0].ID
	}
	base.DefaultModel = defaultModel
	base.DefaultReasoningEffort = defaultEffort
	base.ReasoningEfforts = sortedEfforts(effortsSet)
	return base
}

var claudeEffortPattern = regexp.MustCompile(`(?i)--effort[^\n]*?\(([^)]+)\)`)

func (m *Manager) probeClaudeCapabilities(ctx context.Context, binary string, base Capabilities) Capabilities {
	helpOut, _, helpErr := m.runCapture(ctx, binary, []string{"--help"}, "", "", 8*time.Second, false)
	_ = helpErr
	effortsSet := map[string]bool{}
	if strings.Contains(helpOut, "--effort") {
		if match := claudeEffortPattern.FindStringSubmatch(helpOut); len(match) > 1 {
			for _, part := range regexp.MustCompile(`[,|/]`).Split(match[1], -1) {
				cleaned := strings.ToLower(trimSpace(part))
				cleaned = regexp.MustCompile(`[^a-z0-9_-]`).ReplaceAllString(cleaned, "")
				if cleaned != "" && cleaned != "or" {
					effortsSet[cleaned] = true
				}
			}
		}
		if len(effortsSet) == 0 {
			for _, effort := range []string{"low", "medium", "high", "max"} {
				effortsSet[effort] = true
			}
		}
	}
	settingsRaw := m.readUserFile(ctx, filepath.Join(homeDirFor(m.policy().User), ".claude", "settings.json"))
	defaultModel := ""
	defaultEffort := ""
	models := []ModelOption{}
	seen := map[string]bool{}
	if trimSpace(settingsRaw) != "" {
		var decoded map[string]any
		if json.Unmarshal([]byte(settingsRaw), &decoded) == nil {
			defaultModel = strVal(decoded["model"])
			defaultEffort = firstNonEmpty(strVal(decoded["effortLevel"]), strVal(decoded["reasoningEffort"]))
			if rawAvailable, ok := decoded["availableModels"].([]any); ok {
				for _, rawItem := range rawAvailable {
					id := strVal(rawItem)
					if id == "" || seen[id] {
						continue
					}
					seen[id] = true
					models = append(models, ModelOption{
						ID: id, DisplayName: id, Provider: "anthropic",
						SupportsReasoning: len(effortsSet) > 0,
						ReasoningEfforts:  sortedEfforts(effortsSet),
					})
				}
			}
		}
	}
	if defaultModel != "" && !seen[defaultModel] {
		models = append([]ModelOption{{
			ID: defaultModel, DisplayName: defaultModel, Provider: "anthropic",
			SupportsReasoning:      len(effortsSet) > 0,
			ReasoningEfforts:       sortedEfforts(effortsSet),
			DefaultReasoningEffort: defaultEffort,
		}}, models...)
	}
	if defaultEffort != "" {
		effortsSet[defaultEffort] = true
	}
	base.Models = models
	base.DefaultModel = defaultModel
	base.DefaultReasoningEffort = defaultEffort
	base.ReasoningEfforts = sortedEfforts(effortsSet)
	return base
}

func (m *Manager) runCapture(ctx context.Context, binary string, args []string, stdin, cwd string, timeout time.Duration, returnOnTimeout bool) (string, string, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := m.command(binary, args, cwd)
	cmd := exec.CommandContext(timeoutCtx, base.Path, base.Args[1:]...)
	cmd.Env = m.envList()
	if cwd != "" {
		cmd.Dir = cwd
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr limitedBuffer
	stdout.limit = 8 << 20
	stderr.limit = 64 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && returnOnTimeout && stdout.Len() > 0 {
		// Some RPC probes answer and then keep running; keeping the captured
		// output when the deadline kills the process still yields capabilities.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) {
			return stdout.String(), stderr.String(), nil
		}
	}
	return stdout.String(), stderr.String(), err
}

func (m *Manager) readUserFile(ctx context.Context, path string) string {
	if path == "" {
		return ""
	}
	if policy := m.policy(); policy.User != "" {
		timeoutCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		cmd := exec.CommandContext(timeoutCtx, "sudo", "-H", "-u", policy.User, "cat", path)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			return ""
		}
		return stdout.String()
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > 8<<20 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

type limitedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buffer.Len()
	if remaining > 0 {
		if len(p) > remaining {
			b.buffer.Write(p[:remaining])
		} else {
			b.buffer.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buffer.String() }
func (b *limitedBuffer) Len() int       { return b.buffer.Len() }

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

var effortOrder = []string{
	"off", "none", "minimal", "low", "medium", "high", "xhigh", "max", "auto", "persistent",
}

func sortedEfforts(set map[string]bool) []string {
	values := make([]string, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	sort.SliceStable(values, func(i, j int) bool {
		ai, bi := effortIndex(values[i]), effortIndex(values[j])
		switch {
		case ai >= 0 && bi >= 0:
			return ai < bi
		case ai >= 0:
			return true
		case bi >= 0:
			return false
		default:
			return values[i] < values[j]
		}
	})
	return values
}

func effortIndex(value string) int {
	lower := strings.ToLower(value)
	for index, effort := range effortOrder {
		if effort == lower {
			return index
		}
	}
	return -1
}

func (m *Manager) probeACPCapabilities(ctx context.Context, binary, cwd string, base Capabilities) Capabilities {
	if cwd == "" {
		cwd = homeDirFor(m.policy().User)
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := m.command(binary, []string{"acp"}, cwd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		base.Error = err.Error()
		return base
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		base.Error = err.Error()
		return base
	}
	if err := cmd.Start(); err != nil {
		base.Error = err.Error()
		return base
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()
	lines := make(chan map[string]any, 16)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				select {
				case lines <- m:
				case <-timeoutCtx.Done():
					return
				}
			}
		}
	}()
	send := func(id int, method string, params map[string]any) error {
		data, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": method, "params": params,
		})
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(data, '\n'))
		return err
	}
	wait := func(id int) (map[string]any, error) {
		for {
			select {
			case <-timeoutCtx.Done():
				return nil, timeoutCtx.Err()
			case message, ok := <-lines:
				if !ok {
					return nil, errors.New("ACP probe closed")
				}
				rawID, exists := message["id"]
				if !exists || intPtrValue(rawID) != id {
					continue
				}
				if errMap, ok := message["error"].(map[string]any); ok {
					return nil, errors.New(firstNonEmpty(strVal(errMap["message"]), "ACP request failed"))
				}
				result, _ := message["result"].(map[string]any)
				if result == nil {
					result = map[string]any{}
				}
				return result, nil
			}
		}
	}
	if err := send(1, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false,
		},
		"clientInfo": map[string]any{"name": "MaidCafe", "version": "1"},
	}); err != nil {
		base.Error = err.Error()
		return base
	}
	if _, err := wait(1); err != nil {
		base.Error = err.Error()
		return base
	}
	if err := send(2, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}); err != nil {
		base.Error = err.Error()
		return base
	}
	result, err := wait(2)
	if err != nil {
		base.Error = err.Error()
		return base
	}
	models := []ModelOption{}
	seen := map[string]bool{}
	if modelsMap, ok := result["models"].(map[string]any); ok {
		if available, ok := modelsMap["availableModels"].([]any); ok {
			for _, raw := range available {
				model, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				id := firstNonEmpty(strVal(model["modelId"]), strVal(model["id"]))
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				provider := ""
				if slash := strings.IndexByte(id, '/'); slash > 0 {
					provider = id[:slash]
				}
				models = append(models, ModelOption{
					ID: id, DisplayName: firstNonEmpty(strVal(model["name"]), id), Provider: provider,
				})
			}
		}
		if current := strVal(modelsMap["currentModelId"]); current != "" {
			base.DefaultModel = current
		}
	}
	effortsSet := map[string]bool{}
	if rawOptions, ok := result["configOptions"].([]any); ok {
		for _, raw := range rawOptions {
			option, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			category := strVal(option["category"])
			switch category {
			case "model":
				if choices, ok := option["options"].([]any); ok {
					for _, rawChoice := range choices {
						choice, ok := rawChoice.(map[string]any)
						if !ok {
							continue
						}
						id := strVal(choice["value"])
						if id == "" || seen[id] {
							continue
						}
						seen[id] = true
						provider := ""
						if slash := strings.IndexByte(id, '/'); slash > 0 {
							provider = id[:slash]
						}
						models = append(models, ModelOption{
							ID: id, DisplayName: firstNonEmpty(strVal(choice["name"]), id), Provider: provider,
						})
					}
				}
				if current := strVal(option["currentValue"]); current != "" {
					base.DefaultModel = current
				}
			case "thought_level", "thought", "effort":
				var efforts []string
				if choices, ok := option["options"].([]any); ok {
					for _, rawChoice := range choices {
						if choice, ok := rawChoice.(map[string]any); ok {
							if value := strVal(choice["value"]); value != "" && value != "default" {
								efforts = append(efforts, value)
								effortsSet[value] = true
							}
						}
					}
				}
				if current := strVal(option["currentValue"]); current != "" && current != "default" {
					base.DefaultReasoningEffort = current
				}
				if len(efforts) > 0 {
					for i := range models {
						models[i].SupportsReasoning = true
						models[i].ReasoningEfforts = append([]string(nil), efforts...)
					}
				}
			}
		}
	}
	base.Models = models
	if base.DefaultModel == "" && len(models) > 0 {
		base.DefaultModel = models[0].ID
	}
	base.ReasoningEfforts = sortedEfforts(effortsSet)
	return base
}

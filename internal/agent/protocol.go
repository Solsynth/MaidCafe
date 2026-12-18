package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var decoderTokenSeq atomic.Uint64

// Delta describes the effect of one JSONL protocol line on a timeline.
type Delta struct {
	Append            []Event
	Updates           []Event
	ProviderSessionID string
	Model             string
	Cwd               string
	Title             string
	HUD               *hudUpdate
}

func (d Delta) Empty() bool {
	return len(d.Append) == 0 && len(d.Updates) == 0 &&
		d.ProviderSessionID == "" && d.Model == "" && d.Cwd == "" &&
		d.Title == "" && d.HUD == nil
}

// Decoder is a stateful JSONL decoder for claude, codex, opencode, pi/omp and
// generic structured agents. The same decoder handles live streamed turns and
// on-disk transcript replay, correlating tool calls with their results.
type Decoder struct {
	kind              string
	token             string
	tools             map[string]Event
	seq               int
	providerSessionID string
	model             string
	cwd               string
}

// NewDecoder builds a decoder for one agent kind. A per-instance token keeps
// generated event ids unique across daemon restarts and resumed sessions.
func NewDecoder(kind string) *Decoder {
	token := fmt.Sprintf("%x-%x", time.Now().UnixNano(), decoderTokenSeq.Add(1))
	return &Decoder{kind: kind, token: token, tools: map[string]Event{}}
}

// NewDecoderWithToken builds a decoder with an explicit id token (tests).
func NewDecoderWithToken(kind, token string) *Decoder {
	return &Decoder{kind: kind, token: token, tools: map[string]Event{}}
}

func (d *Decoder) newID(prefix string) string {
	d.seq++
	return fmt.Sprintf("%s-%s-%d", prefix, d.token, d.seq)
}

func (d *Decoder) decodeLine(rawLine string) Delta {
	line := strings.TrimSpace(rawLine)
	if line == "" || !strings.HasPrefix(line, "{") {
		return Delta{}
	}
	var mapValue map[string]any
	if err := json.Unmarshal([]byte(line), &mapValue); err != nil {
		return Delta{}
	}
	switch d.kind {
	case "claude":
		return d.decodeClaude(mapValue)
	case "codex":
		return d.decodeCodex(mapValue)
	case "opencode":
		return d.decodeOpenCode(mapValue)
	case "pi", "omp":
		return d.decodePi(mapValue)
	default:
		return d.decodeGeneric(mapValue)
	}
}

// DecodeLine is the exported entry point used by drivers and tests.
func (d *Decoder) DecodeLine(rawLine string) Delta { return d.decodeLine(rawLine) }

func (d *Decoder) decodeClaude(m map[string]any) Delta {
	typ := strVal(m["type"])
	var hud *hudUpdate
	ts := parseTimestampValue(m["timestamp"])
	sid := firstNonEmpty(strVal(m["session_id"]), strVal(m["sessionId"]))
	if sid != "" {
		d.providerSessionID = sid
	}
	foundCwd := strVal(m["cwd"])
	if foundCwd != "" {
		d.cwd = foundCwd
	}
	if typ == "summary" {
		summary := firstNonEmpty(strVal(m["summary"]), strVal(m["title"]))
		if summary != "" {
			return Delta{ProviderSessionID: sid, Title: summary}
		}
	}
	if typ == "system" {
		foundModel := strVal(m["model"])
		if foundModel != "" {
			d.model = foundModel
		}
		return Delta{ProviderSessionID: sid, Model: foundModel, Cwd: foundCwd}
	}
	if typ == "assistant" || typ == "user" {
		message, ok := m["message"].(map[string]any)
		if !ok {
			return Delta{ProviderSessionID: sid}
		}
		foundModel := strVal(message["model"])
		if foundModel != "" {
			d.model = foundModel
		}
		content := message["content"]
		var appendEvents, updates []Event
		if text, ok := content.(string); ok && strings.TrimSpace(text) != "" {
			appendEvents = append(appendEvents, Event{
				ID: firstNonEmpty(strVal(m["uuid"]), d.newID(typ)), Kind: EventMessage,
				Role: typ, Text: text, Timestamp: ts,
			})
		} else if blocks, ok := content.([]any); ok {
			for _, rawBlock := range blocks {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					continue
				}
				bType := strVal(block["type"])
				switch bType {
				case "text":
					text := strVal(block["text"])
					if strings.TrimSpace(text) == "" {
						continue
					}
					appendEvents = append(appendEvents, Event{
						ID: d.newID("msg"), Kind: EventMessage, Role: typ, Text: text, Timestamp: ts,
					})
				case "thinking":
					thinking := firstNonEmpty(strVal(block["thinking"]), strVal(block["text"]))
					if strings.TrimSpace(thinking) == "" {
						continue
					}
					appendEvents = append(appendEvents, Event{
						ID: d.newID("think"), Kind: EventThinking, Role: "assistant",
						Text: thinking, Timestamp: ts,
					})
				case "tool_use":
					callID := firstNonEmpty(strVal(block["id"]), d.newID("call"))
					name := firstNonEmpty(strVal(block["name"]), "tool")
					input := block["input"]
					event := Event{
						ID: "tool:" + callID, Kind: EventTool, Role: "assistant",
						Title: summarizeToolCall(name, input), ToolCallID: callID,
						ToolName: name, ToolInput: prettyJSON(input),
						ToolStatus: ToolRunning, Timestamp: ts,
					}
					d.tools[callID] = event
					appendEvents = append(appendEvents, event)
					hud = mergeHUD(hud, todoHUDUpdateFromToolInput(name, input))
				case "tool_result":
					callID := strVal(block["tool_use_id"])
					isError := boolVal(block["is_error"])
					output := extractToolResultText(block["content"])
					existing, found := d.tools[callID]
					if found && callID != "" {
						status := ToolCompleted
						if isError {
							status = ToolFailed
						}
						updated := existing
						updated.ToolOutput = output
						updated.ToolStatus = status
						d.tools[callID] = updated
						updates = append(updates, updated)
					} else if output != "" {
						title := "Tool result"
						status := ToolCompleted
						if isError {
							title = "Tool error"
							status = ToolFailed
						}
						appendEvents = append(appendEvents, Event{
							ID: d.newID("tool-res"), Kind: EventTool, Role: "tool",
							Title: title, ToolOutput: output, ToolStatus: status, Timestamp: ts,
						})
					}
				case "image":
					if image, ok := parseImageBlock(block); ok {
						appendEvents = append(appendEvents, Event{
							ID: d.newID("img"), Kind: EventImage, Role: typ,
							Images: []Image{image}, Timestamp: ts,
						})
					}
				}
			}
		}
		return Delta{
			Append: appendEvents, Updates: updates,
			ProviderSessionID: sid, Model: foundModel, Cwd: foundCwd, HUD: hud,
		}
	}
	if typ == "result" {
		isError := boolVal(m["is_error"])
		durationMs := int64Ptr(m["duration_ms"])
		costUSD := float64Ptr(m["total_cost_usd"])
		usage, _ := m["usage"].(map[string]any)
		inputTokens := intPtr(usage["input_tokens"])
		outputTokens := intPtr(usage["output_tokens"])
		cachedTokens := intPtr(usage["cache_read_input_tokens"])
		if cachedTokens == nil {
			cachedTokens = intPtr(usage["cache_creation_input_tokens"])
		}
		var appendEvents []Event
		if isError {
			errText := firstNonEmpty(strVal(m["result"]), "Agent turn failed.")
			appendEvents = append(appendEvents, Event{
				ID: d.newID("err"), Kind: EventError, Text: errText, Timestamp: ts,
			})
		}
		if inputTokens != nil {
			used := *inputTokens
			if cacheRead := intPtr(usage["cache_read_input_tokens"]); cacheRead != nil {
				used += *cacheRead
			}
			if cacheCreate := intPtr(usage["cache_creation_input_tokens"]); cacheCreate != nil {
				used += *cacheCreate
			}
			hud = mergeHUD(hud, &hudUpdate{ContextUsed: &used})
		}
		if durationMs != nil || inputTokens != nil || outputTokens != nil || costUSD != nil {
			model := d.model
			appendEvents = append(appendEvents, Event{
				ID: d.newID("metrics"), Kind: EventMetrics, Timestamp: ts,
				DurationMs: durationMs, InputTokens: inputTokens, OutputTokens: outputTokens,
				CachedTokens: cachedTokens, CostUSD: costUSD, Model: model,
			})
		}
		return Delta{Append: appendEvents, ProviderSessionID: sid, HUD: hud}
	}
	return Delta{ProviderSessionID: sid}
}

func (d *Decoder) decodeCodex(m map[string]any) Delta {
	typ := strVal(m["type"])
	var hud *hudUpdate
	ts := parseTimestampValue(m["timestamp"])
	if typ == "thread.started" {
		tid := strVal(m["thread_id"])
		if tid != "" {
			d.providerSessionID = tid
		}
		return Delta{ProviderSessionID: tid}
	}
	if typ == "item.started" || typ == "item.updated" || typ == "item.completed" {
		item, ok := m["item"].(map[string]any)
		if !ok {
			return Delta{}
		}
		itemType := strVal(item["type"])
		itemID := firstNonEmpty(strVal(item["id"]), d.newID("codex"))
		isDone := typ == "item.completed"
		switch itemType {
		case "agent_message":
			text := strVal(item["text"])
			if strings.TrimSpace(text) == "" {
				return Delta{}
			}
			event := Event{
				ID: "codex-msg:" + itemID, Kind: EventMessage, Role: "assistant",
				Text: text, Streaming: !isDone, Timestamp: ts,
			}
			if typ == "item.started" {
				return Delta{Append: []Event{event}}
			}
			return Delta{Updates: []Event{event}}
		case "reasoning":
			text := strVal(item["text"])
			if strings.TrimSpace(text) == "" {
				return Delta{}
			}
			event := Event{
				ID: "codex-think:" + itemID, Kind: EventThinking, Role: "assistant",
				Text: text, Streaming: !isDone, Timestamp: ts,
			}
			if typ == "item.started" {
				return Delta{Append: []Event{event}}
			}
			return Delta{Updates: []Event{event}}
		case "command_execution":
			cmd := firstNonEmpty(strVal(item["command"]), "command")
			output := strVal(item["aggregated_output"])
			exitCode := intPtr(item["exit_code"])
			status := ToolRunning
			if isDone {
				status = ToolCompleted
				if exitCode != nil && *exitCode != 0 {
					status = ToolFailed
				}
			}
			event := Event{
				ID: "tool:" + itemID, Kind: EventTool, Role: "assistant",
				Title: "Bash · " + truncate(cmd, 64), ToolCallID: itemID,
				ToolName: "Bash", ToolInput: cmd, ToolOutput: output,
				ToolStatus: status, Timestamp: ts,
			}
			_, existed := d.tools[itemID]
			d.tools[itemID] = event
			if existed {
				return Delta{Updates: []Event{event}}
			}
			return Delta{Append: []Event{event}}
		case "file_change":
			var summary []string
			if changes, ok := item["changes"].([]any); ok {
				for _, raw := range changes {
					change, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					path := strVal(change["path"])
					if path != "" {
						summary = append(summary, firstNonEmpty(strVal(change["kind"]), "update")+" "+path)
					}
				}
			}
			first := "file changes"
			if len(summary) > 0 {
				first = summary[0]
			}
			status := ToolRunning
			if isDone {
				status = ToolCompleted
			}
			event := Event{
				ID: "tool:" + itemID, Kind: EventTool, Role: "assistant",
				Title: "Edit · " + truncate(first, 60), ToolCallID: itemID,
				ToolName: "Edit", ToolOutput: strings.Join(summary, "\n"),
				ToolStatus: status, Timestamp: ts,
			}
			_, existed := d.tools[itemID]
			d.tools[itemID] = event
			if existed {
				return Delta{Updates: []Event{event}}
			}
			return Delta{Append: []Event{event}}
		case "mcp_tool_call":
			tool := firstNonEmpty(strVal(item["tool"]), "mcp_tool")
			server := strVal(item["server"])
			name := tool
			if server != "" {
				name = server + "/" + tool
			}
			errText := strVal(item["error"])
			output := errText
			if output == "" {
				output = prettyJSON(item["result"])
			}
			status := ToolRunning
			if isDone {
				status = ToolCompleted
				if errText != "" {
					status = ToolFailed
				}
			}
			event := Event{
				ID: "tool:" + itemID, Kind: EventTool, Role: "assistant",
				Title: summarizeToolCall(name, item["arguments"]), ToolCallID: itemID,
				ToolName: name, ToolInput: prettyJSON(item["arguments"]),
				ToolOutput: output, ToolStatus: status, Timestamp: ts,
			}
			_, existed := d.tools[itemID]
			d.tools[itemID] = event
			if existed {
				return Delta{Updates: []Event{event}}
			}
			return Delta{Append: []Event{event}}
		case "todo_list":
			var todos []TodoItem
			if items, ok := item["items"].([]any); ok {
				for _, raw := range items {
					entry, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					label := firstNonEmpty(strVal(entry["text"]), strVal(entry["content"]))
					if label == "" {
						continue
					}
					status := "pending"
					if boolVal(entry["completed"]) {
						status = "completed"
					}
					todos = append(todos, TodoItem{Content: label, Status: status})
				}
			}
			return Delta{HUD: &hudUpdate{TodosSet: true, Todos: todos}}
		}
		return Delta{}
	}
	if typ == "turn.completed" {
		usage, _ := m["usage"].(map[string]any)
		inputTokens := intPtr(usage["input_tokens"])
		cachedTokens := intPtr(usage["cached_input_tokens"])
		outputTokens := intPtr(usage["output_tokens"])
		if inputTokens != nil {
			hud = mergeHUD(hud, &hudUpdate{ContextUsed: inputTokens})
		}
		if inputTokens != nil || outputTokens != nil {
			return Delta{Append: []Event{{
				ID: d.newID("metrics"), Kind: EventMetrics, Timestamp: ts,
				InputTokens: inputTokens, CachedTokens: cachedTokens,
				OutputTokens: outputTokens, Model: d.model,
			}}, HUD: hud}
		}
		return Delta{HUD: hud}
	}
	if typ == "turn.failed" || typ == "error" {
		message := strVal(m["message"])
		if message == "" {
			if errMap, ok := m["error"].(map[string]any); ok {
				message = strVal(errMap["message"])
			}
		}
		if message == "" {
			message = "Codex turn failed."
		}
		return Delta{Append: []Event{{
			ID: d.newID("err"), Kind: EventError, Text: message, Timestamp: ts,
		}}}
	}
	if typ == "session_meta" {
		if payload, ok := m["payload"].(map[string]any); ok {
			sid := strVal(payload["id"])
			foundCwd := strVal(payload["cwd"])
			foundTitle := firstNonEmpty(strVal(payload["title"]), strVal(payload["name"]))
			if sid != "" {
				d.providerSessionID = sid
			}
			if foundCwd != "" {
				d.cwd = foundCwd
			}
			return Delta{ProviderSessionID: sid, Cwd: foundCwd, Title: foundTitle}
		}
	}
	if typ == "response_item" {
		payload, ok := m["payload"].(map[string]any)
		if !ok {
			return Delta{}
		}
		pType := strVal(payload["type"])
		switch pType {
		case "message":
			role := firstNonEmpty(strVal(payload["role"]), "assistant")
			text := extractCodexContent(payload["content"])
			if strings.TrimSpace(text) == "" {
				return Delta{}
			}
			return Delta{Append: []Event{{
				ID: d.newID("msg"), Kind: EventMessage, Role: role, Text: text, Timestamp: ts,
			}}}
		case "reasoning":
			var parts []string
			if summary, ok := payload["summary"].([]any); ok {
				for _, raw := range summary {
					if s, ok := raw.(map[string]any); ok && s["text"] != nil {
						parts = append(parts, fmt.Sprint(s["text"]))
					}
				}
			}
			text := strings.TrimSpace(strings.Join(parts, "\n"))
			if text == "" {
				return Delta{}
			}
			return Delta{Append: []Event{{
				ID: d.newID("think"), Kind: EventThinking, Role: "assistant", Text: text, Timestamp: ts,
			}}}
		case "function_call":
			callID := firstNonEmpty(strVal(payload["call_id"]), d.newID("call"))
			name := firstNonEmpty(strVal(payload["name"]), "tool")
			rawArgs := strVal(payload["arguments"])
			var parsedArgs any = rawArgs
			if strings.HasPrefix(strings.TrimSpace(rawArgs), "{") {
				var candidate any
				if json.Unmarshal([]byte(rawArgs), &candidate) == nil {
					parsedArgs = candidate
				}
			}
			event := Event{
				ID: "tool:" + callID, Kind: EventTool, Role: "assistant",
				Title: summarizeToolCall(name, parsedArgs), ToolCallID: callID,
				ToolName: name, ToolInput: prettyJSON(parsedArgs),
				ToolStatus: ToolRunning, Timestamp: ts,
			}
			d.tools[callID] = event
			return Delta{Append: []Event{event}}
		case "function_call_output":
			callID := strVal(payload["call_id"])
			output := strVal(payload["output"])
			if existing, found := d.tools[callID]; found {
				existing.ToolOutput = output
				existing.ToolStatus = ToolCompleted
				d.tools[callID] = existing
				return Delta{Updates: []Event{existing}}
			}
		}
	}
	if typ == "event_msg" {
		if payload, ok := m["payload"].(map[string]any); ok {
			if strVal(payload["type"]) == "agent_message" {
				text := strVal(payload["message"])
				if strings.TrimSpace(text) != "" {
					return Delta{Append: []Event{{
						ID: d.newID("msg"), Kind: EventMessage, Role: "assistant", Text: text, Timestamp: ts,
					}}}
				}
			}
		}
	}
	return Delta{}
}

func (d *Decoder) decodeOpenCode(m map[string]any) Delta {
	typ := strVal(m["type"])
	var hud *hudUpdate
	sid := firstNonEmpty(strVal(m["sessionID"]), strVal(m["session_id"]))
	if sid != "" {
		d.providerSessionID = sid
	}
	foundTitle := strVal(m["title"])
	if foundTitle == "" {
		if info, ok := m["info"].(map[string]any); ok {
			foundTitle = strVal(info["title"])
		}
	}
	if foundTitle == "" {
		if props, ok := m["properties"].(map[string]any); ok {
			if info, ok := props["info"].(map[string]any); ok {
				foundTitle = strVal(info["title"])
			}
		}
	}
	ts := parseTimestampValue(m["timestamp"])
	if foundTitle != "" && (typ == "session.updated" || typ == "session" || typ == "session_info") {
		return Delta{ProviderSessionID: sid, Title: foundTitle}
	}
	part, _ := m["part"].(map[string]any)
	switch typ {
	case "text":
		text := firstNonEmpty(strVal(part["text"]), strVal(m["text"]))
		if text == "" {
			return Delta{ProviderSessionID: sid}
		}
		id := firstNonEmpty(strVal(part["id"]), d.newID("msg"))
		return Delta{
			ProviderSessionID: sid,
			Append: []Event{{
				ID: id, Kind: EventMessage, Role: "assistant", Text: text, Timestamp: ts,
			}},
		}
	case "reasoning":
		text := strVal(part["text"])
		if text == "" {
			return Delta{ProviderSessionID: sid}
		}
		id := firstNonEmpty(strVal(part["id"]), d.newID("think"))
		return Delta{
			ProviderSessionID: sid,
			Append: []Event{{
				ID: id, Kind: EventThinking, Role: "assistant", Text: text, Timestamp: ts,
			}},
		}
	case "tool_use":
		callID := firstNonEmpty(strVal(part["callID"]), strVal(part["id"]), d.newID("call"))
		name := firstNonEmpty(strVal(part["tool"]), "tool")
		state, _ := part["state"].(map[string]any)
		status := ToolRunning
		switch strVal(state["status"]) {
		case "completed":
			status = ToolCompleted
		case "error":
			status = ToolFailed
		}
		output := firstNonEmpty(strVal(state["output"]), strVal(state["error"]))
		event := Event{
			ID: "tool:" + callID, Kind: EventTool, Role: "assistant",
			Title: summarizeToolCall(name, state["input"]), ToolCallID: callID,
			ToolName: name, ToolInput: prettyJSON(state["input"]),
			ToolOutput: output, ToolStatus: status, Timestamp: ts,
		}
		_, existed := d.tools[callID]
		d.tools[callID] = event
		hud = mergeHUD(hud, todoHUDUpdateFromToolInput(name, state["input"]))
		if existed {
			return Delta{Updates: []Event{event}, ProviderSessionID: sid, HUD: hud}
		}
		return Delta{Append: []Event{event}, ProviderSessionID: sid, HUD: hud}
	case "step_finish":
		tokens, _ := part["tokens"].(map[string]any)
		if used := contextUsedFromTokenMap(tokens); used != nil {
			hud = mergeHUD(hud, &hudUpdate{ContextUsed: used})
		}
		return Delta{
			ProviderSessionID: sid,
			Append: []Event{{
				ID: d.newID("metrics"), Kind: EventMetrics, Timestamp: ts,
				InputTokens: intPtr(tokens["input"]), OutputTokens: intPtr(tokens["output"]),
				CostUSD: float64Ptr(part["cost"]), Model: d.model,
			}},
			HUD: hud,
		}
	}
	return deltaFromGeneric(d.decodeGeneric(m), sid)
}

func deltaFromGeneric(delta Delta, sid string) Delta {
	if sid != "" && delta.ProviderSessionID == "" {
		delta.ProviderSessionID = sid
	}
	return delta
}

func (d *Decoder) decodePi(m map[string]any) Delta {
	typ := strVal(m["type"])
	var hud *hudUpdate
	ts := parseTimestampValue(m["timestamp"])
	if typ == "session_info" || typ == "session_name" || typ == "title_updated" {
		name := firstNonEmpty(strVal(m["name"]), strVal(m["title"]), strVal(m["sessionName"]))
		if name != "" {
			return Delta{Title: name}
		}
	}
	if typ == "message_end" || typ == "message_update" {
		msg, ok := m["message"].(map[string]any)
		if !ok {
			return Delta{}
		}
		role := firstNonEmpty(strVal(msg["role"]), "assistant")
		content := msg["content"]
		if role == "toolResult" || role == "tool_result" || role == "tool" {
			if typ == "message_end" {
				callID := firstNonEmpty(strVal(msg["toolCallId"]), strVal(msg["tool_call_id"]), strVal(msg["toolUseId"]))
				existing, found := d.tools[callID]
				if callID != "" && found {
					resultText := extractToolResultText(content)
					existing.ToolOutput = resultText
					status := ToolCompleted
					if boolVal(msg["isError"]) {
						status = ToolFailed
					}
					existing.ToolStatus = status
					d.tools[callID] = existing
					return Delta{Updates: []Event{existing}}
				}
			}
			return Delta{}
		}
		var appendEvents []Event
		if blocks, ok := content.([]any); ok {
			for _, raw := range blocks {
				block, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				switch strVal(block["type"]) {
				case "text":
					text := strVal(block["text"])
					if strings.TrimSpace(text) != "" && typ == "message_end" {
						appendEvents = append(appendEvents, Event{
							ID: d.newID("msg"), Kind: EventMessage, Role: role, Text: text, Timestamp: ts,
						})
					}
				case "thinking":
					text := firstNonEmpty(strVal(block["thinking"]), strVal(block["text"]))
					if strings.TrimSpace(text) != "" && typ == "message_end" {
						appendEvents = append(appendEvents, Event{
							ID: d.newID("think"), Kind: EventThinking, Role: role, Text: text, Timestamp: ts,
						})
					}
				case "image":
					if image, ok := parseImageBlock(block); ok {
						appendEvents = append(appendEvents, Event{
							ID: d.newID("img"), Kind: EventImage, Role: role,
							Images: []Image{image}, Timestamp: ts,
						})
					}
				}
			}
		}
		if usage, ok := msg["usage"].(map[string]any); ok {
			if used := contextUsedFromTokenMap(usage); used != nil {
				hud = mergeHUD(hud, &hudUpdate{ContextUsed: used})
			}
		} else if tokens, ok := msg["tokens"].(map[string]any); ok {
			if used := contextUsedFromTokenMap(tokens); used != nil {
				hud = mergeHUD(hud, &hudUpdate{ContextUsed: used})
			}
		}
		return Delta{Append: appendEvents, HUD: hud}
	}
	if typ == "tool_execution_start" || typ == "tool_execution_update" || typ == "tool_execution_end" {
		callID := firstNonEmpty(strVal(m["toolCallId"]), d.newID("call"))
		name := firstNonEmpty(strVal(m["toolName"]), "tool")
		isStart := typ == "tool_execution_start"
		isEnd := typ == "tool_execution_end"
		existing, existed := d.tools[callID]
		var rawOutput string
		if !isStart {
			if isEnd {
				rawOutput = extractPiToolResult(m["result"])
			} else {
				rawOutput = extractPiToolResult(m["partialResult"])
			}
		}
		if !existed {
			existing = Event{
				ID: "tool:" + callID, Kind: EventTool, Role: "assistant",
				Title: summarizeToolCall(name, m["args"]), ToolCallID: callID,
				ToolName: name, ToolInput: prettyJSON(m["args"]), Timestamp: ts,
			}
		}
		existing.ToolOutput = rawOutput
		switch {
		case !isEnd:
			existing.ToolStatus = ToolRunning
		case boolVal(m["isError"]):
			existing.ToolStatus = ToolFailed
		default:
			existing.ToolStatus = ToolCompleted
		}
		d.tools[callID] = existing
		if isEnd {
			hud = mergeHUD(hud, todoHUDUpdateFromToolResult(name, m["result"]))
		}
		if existed {
			return Delta{Updates: []Event{existing}, HUD: hud}
		}
		return Delta{Append: []Event{existing}, HUD: hud}
	}
	return d.decodeGeneric(m)
}

func (d *Decoder) decodeGeneric(m map[string]any) Delta {
	text := firstNonEmpty(strVal(m["text"]), strVal(m["content"]))
	if text == "" {
		return Delta{}
	}
	return Delta{Append: []Event{{
		ID: d.newID("msg"), Kind: EventMessage,
		Role: firstNonEmpty(strVal(m["role"]), "assistant"),
		Text: text, Timestamp: parseTimestampValue(m["timestamp"]),
	}}}
}

func extractPiToolResult(result any) string {
	if result == nil {
		return ""
	}
	switch value := result.(type) {
	case string:
		return value
	case map[string]any:
		if content, ok := value["content"]; ok {
			if text := extractToolResultText(content); strings.TrimSpace(text) != "" {
				return text
			}
		}
		return prettyJSON(value)
	case []any:
		if text := extractToolResultText(value); strings.TrimSpace(text) != "" {
			return text
		}
		return prettyJSON(value)
	default:
		return prettyJSON(value)
	}
}

func extractToolResultText(content any) string {
	if content == nil {
		return ""
	}
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, item := range value {
			switch entry := item.(type) {
			case string:
				parts = append(parts, entry)
			case map[string]any:
				if entry["text"] != nil {
					parts = append(parts, fmt.Sprint(entry["text"]))
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return prettyJSON(content)
	}
}

func extractCodexContent(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, item := range value {
			if entry, ok := item.(map[string]any); ok {
				if text := strVal(entry["text"]); text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func parseImageBlock(block map[string]any) (Image, bool) {
	if source, ok := block["source"].(map[string]any); ok {
		data := strVal(source["data"])
		if data != "" {
			return Image{
				MimeType:   firstNonEmpty(strVal(source["media_type"]), strVal(source["mime_type"])),
				DataBase64: data,
				Name:       strVal(block["name"]),
			}, true
		}
	}
	if data := firstNonEmpty(strVal(block["data"]), strVal(block["data_base64"])); data != "" {
		return Image{
			MimeType:   firstNonEmpty(strVal(block["mime_type"]), strVal(block["mimeType"])),
			DataBase64: data,
			Name:       strVal(block["name"]),
		}, true
	}
	if url := strVal(block["url"]); strings.HasPrefix(url, "data:") {
		if comma := strings.IndexByte(url, ','); comma > 5 {
			header := url[5:comma]
			mime := strings.SplitN(header, ";", 2)[0]
			if strings.HasPrefix(mime, "image/") {
				if _, err := base64.StdEncoding.DecodeString(url[comma+1:]); err == nil {
					return Image{MimeType: mime, DataBase64: url[comma+1:], Name: strVal(block["name"])}, true
				}
			}
		}
	}
	return Image{}, false
}

// summarizeToolCall builds a concise one-line title like "Read lib/app.go" or
// "Bash · flutter test".
func summarizeToolCall(name string, input any) string {
	if m, ok := input.(map[string]any); ok {
		path := firstNonEmpty(strVal(m["file_path"]), strVal(m["path"]), strVal(m["target_file"]), strVal(m["notebook_path"]))
		if path != "" {
			return name + " · " + shortFile(path)
		}
		command := firstNonEmpty(strVal(m["command"]), strVal(m["cmd"]))
		if command != "" {
			return name + " · " + truncate(command, 56)
		}
		pattern := firstNonEmpty(strVal(m["pattern"]), strVal(m["query"]), strVal(m["glob"]))
		if pattern != "" {
			return name + " · " + truncate(pattern, 48)
		}
		if url := strVal(m["url"]); url != "" {
			return name + " · " + truncate(url, 56)
		}
	}
	return name
}

func prettyJSON(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

func shortFile(path string) string {
	parts := make([]string, 0, 4)
	for _, part := range strings.Split(path, "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) <= 2 {
		return path
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

func truncate(value string, max int) string {
	single := strings.Join(strings.Fields(value), " ")
	runes := []rune(single)
	if len(runes) <= max {
		return single
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

func strVal(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func boolVal(value any) bool {
	b, ok := value.(bool)
	return ok && b
}

func intPtr(value any) *int {
	if value == nil {
		return nil
	}
	var result int
	switch v := value.(type) {
	case float64:
		result = int(v)
	case int:
		result = v
	case int64:
		result = int(v)
	default:
		parsed, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(value)))
		if err != nil {
			return nil
		}
		result = parsed
	}
	return &result
}

func int64Ptr(value any) *int64 {
	if value == nil {
		return nil
	}
	var result int64
	switch v := value.(type) {
	case float64:
		result = int64(v)
	case int64:
		result = v
	case int:
		result = int64(v)
	default:
		parsed, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(value)), 10, 64)
		if err != nil {
			return nil
		}
		result = parsed
	}
	return &result
}

func float64Ptr(value any) *float64 {
	if value == nil {
		return nil
	}
	var result float64
	switch v := value.(type) {
	case float64:
		result = v
	case int:
		result = float64(v)
	default:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(value)), 64)
		if err != nil {
			return nil
		}
		result = parsed
	}
	return &result
}

func parseTimestampValue(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return parsed.Local().Format(time.RFC3339Nano)
		}
		if parsed, err := time.Parse(time.RFC3339, text); err == nil {
			return parsed.Local().Format(time.RFC3339Nano)
		}
		return ""
	}
	if number, ok := value.(float64); ok && number > 0 {
		seconds := int64(number)
		nanos := int64((number - float64(seconds)) * 1e9)
		if number > 1e12 {
			return time.UnixMilli(int64(number)).Local().Format(time.RFC3339Nano)
		}
		if number > 1e9 {
			return time.Unix(seconds, nanos).Local().Format(time.RFC3339Nano)
		}
		return time.Unix(seconds, nanos).Local().Format(time.RFC3339Nano)
	}
	return ""
}

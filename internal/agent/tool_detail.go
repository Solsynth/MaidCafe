package agent

import (
	"encoding/json"
	"strings"
)

// BuildToolCallDetail normalizes raw tool call arguments and output into a
// Paseo-style typed ToolCallDetail for rich UI presentation.
func BuildToolCallDetail(toolName string, rawInput any, output string) *ToolCallDetail {
	lower := strings.ToLower(trimSpace(toolName))
	if lower == "" {
		return nil
	}
	inputMap := coerceToolInputMap(rawInput)

	switch {
	case isShellTool(lower):
		cmd := extractCommandString(inputMap)
		cwd := firstNonEmpty(strVal(inputMap["cwd"]), strVal(inputMap["workdir"]), strVal(inputMap["directory"]))
		detail := &ToolCallDetail{
			Type:    "shell",
			Command: cmd,
			Cwd:     cwd,
			Output:  truncateDetailText(output, 4096),
		}
		if code := intPtr(inputMap["exit_code"]); code != nil {
			detail.ExitCode = code
		}
		return detail

	case isReadTool(lower):
		filePath := extractFilePath(inputMap)
		return &ToolCallDetail{
			Type:     "read",
			FilePath: filePath,
			Output:   truncateDetailText(output, 4096),
		}

	case isEditTool(lower):
		filePath := extractFilePath(inputMap)
		oldStr := firstNonEmpty(strVal(inputMap["old_string"]), strVal(inputMap["oldString"]), strVal(inputMap["old_text"]), strVal(inputMap["search"]))
		newStr := firstNonEmpty(strVal(inputMap["new_string"]), strVal(inputMap["newString"]), strVal(inputMap["new_text"]), strVal(inputMap["replace"]))
		diff := firstNonEmpty(strVal(inputMap["patch"]), strVal(inputMap["diff"]), strVal(inputMap["unified_diff"]))
		return &ToolCallDetail{
			Type:        "edit",
			FilePath:    filePath,
			OldString:   truncateDetailText(oldStr, 4096),
			NewString:   truncateDetailText(newStr, 4096),
			UnifiedDiff: truncateDetailText(diff, 8192),
		}

	case isWriteTool(lower):
		filePath := extractFilePath(inputMap)
		content := firstNonEmpty(strVal(inputMap["content"]), strVal(inputMap["text"]), strVal(inputMap["file_text"]))
		return &ToolCallDetail{
			Type:     "write",
			FilePath: filePath,
			Text:     truncateDetailText(content, 4096),
		}

	case isSearchTool(lower):
		query := firstNonEmpty(
			strVal(inputMap["pattern"]),
			strVal(inputMap["query"]),
			strVal(inputMap["glob"]),
			strVal(inputMap["q"]),
			strVal(inputMap["regex"]),
		)
		kind := "search"
		switch {
		case strings.Contains(lower, "grep") || strings.Contains(lower, "ripgrep"):
			kind = "grep"
		case strings.Contains(lower, "glob") || strings.Contains(lower, "find"):
			kind = "glob"
		case strings.Contains(lower, "web"):
			kind = "web_search"
		}
		return &ToolCallDetail{
			Type:     "search",
			ToolName: kind,
			Query:    query,
			Output:   truncateDetailText(output, 4096),
		}

	case isFetchTool(lower):
		url := firstNonEmpty(strVal(inputMap["url"]), strVal(inputMap["uri"]), strVal(inputMap["href"]))
		return &ToolCallDetail{
			Type:   "fetch",
			URL:    url,
			Output: truncateDetailText(output, 4096),
		}

	case isSubAgentTool(lower):
		desc := firstNonEmpty(strVal(inputMap["description"]), strVal(inputMap["prompt"]), strVal(inputMap["task"]))
		return &ToolCallDetail{
			Type:        "sub_agent",
			Description: truncateDetailText(desc, 512),
			Output:      truncateDetailText(output, 4096),
		}

	case isPlanTool(lower):
		text := firstNonEmpty(strVal(inputMap["plan"]), strVal(inputMap["text"]), output)
		return &ToolCallDetail{
			Type: "plan",
			Text: truncateDetailText(text, 8192),
		}
	}

	return &ToolCallDetail{
		Type:     "unknown",
		ToolName: toolName,
		Output:   truncateDetailText(output, 4096),
	}
}

func coerceToolInputMap(raw any) map[string]any {
	if raw == nil {
		return nil
	}
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	if s, ok := raw.(string); ok {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "{") {
			var m map[string]any
			if json.Unmarshal([]byte(s), &m) == nil {
				return m
			}
		}
	}
	return nil
}

func extractCommandString(m map[string]any) string {
	if m == nil {
		return ""
	}
	for _, key := range []string{"command", "cmd", "script"} {
		switch v := m[key].(type) {
		case string:
			if trimSpace(v) != "" {
				return trimSpace(v)
			}
		case []any:
			parts := make([]string, 0, len(v))
			for _, item := range v {
				if s := strVal(item); s != "" {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, " ")
			}
		}
	}
	return ""
}

func extractFilePath(m map[string]any) string {
	if m == nil {
		return ""
	}
	return firstNonEmpty(
		strVal(m["file_path"]),
		strVal(m["filePath"]),
		strVal(m["path"]),
		strVal(m["target_file"]),
		strVal(m["filename"]),
		strVal(m["file"]),
	)
}

func truncateDetailText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}

func isShellTool(lower string) bool {
	switch lower {
	case "bash", "shell", "sh", "zsh", "exec", "command", "run_command", "run_shell_command", "execute", "terminal", "command_execution":
		return true
	}
	return strings.Contains(lower, "bash") || strings.Contains(lower, "shell") || strings.HasSuffix(lower, "_command")
}

func isReadTool(lower string) bool {
	switch lower {
	case "read", "read_file", "view_file", "cat", "read_text_file", "fs_read":
		return true
	}
	return strings.HasPrefix(lower, "read_")
}

func isEditTool(lower string) bool {
	switch lower {
	case "edit", "edit_file", "str_replace", "str_replace_editor", "replace_file_content", "multi_replace_file_content", "apply_patch", "patch", "file_change":
		return true
	}
	return strings.Contains(lower, "edit") || strings.Contains(lower, "patch") || strings.Contains(lower, "replace")
}

func isWriteTool(lower string) bool {
	switch lower {
	case "write", "write_file", "create_file", "write_to_file", "write_text_file", "fs_write":
		return true
	}
	return strings.HasPrefix(lower, "write_") || strings.HasPrefix(lower, "create_")
}

func isSearchTool(lower string) bool {
	switch lower {
	case "grep", "glob", "search", "find", "find_by_name", "grep_search", "ripgrep", "web_search", "search_web", "ls", "list_dir":
		return true
	}
	return strings.Contains(lower, "search") || strings.Contains(lower, "grep") || strings.Contains(lower, "glob")
}

func isFetchTool(lower string) bool {
	switch lower {
	case "fetch", "web_fetch", "webfetch", "http_get", "curl", "read_url_content":
		return true
	}
	return strings.Contains(lower, "fetch")
}

func isSubAgentTool(lower string) bool {
	switch lower {
	case "task", "agent", "subagent", "sub_agent", "invoke_subagent", "dispatch_agent":
		return true
	}
	return strings.Contains(lower, "subagent")
}

func isPlanTool(lower string) bool {
	switch lower {
	case "plan", "exitplanmode", "exit_plan_mode", "enter_plan_mode", "propose_plan":
		return true
	}
	return strings.Contains(lower, "plan_mode")
}

package agent

import (
	"strings"
)

// hudUpdate carries one partial HUD change. Pointer fields leave the current
// value untouched; TodosSet distinguishes "no todo update" from "list cleared".
type hudUpdate struct {
	ContextUsed     *int
	ContextWindow   *int
	TodosSet        bool
	Todos           []TodoItem
	QueuedMessages  *int
	TokensPerSecond *float64
}

func (s *Session) updateHUD(update *hudUpdate) {
	if update == nil {
		return
	}
	var todoEvent *Event
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return
	}
	changed := false
	if update.ContextUsed != nil {
		value := *update.ContextUsed
		if s.hudUsed == nil || *s.hudUsed != value {
			s.hudUsed = &value
			changed = true
		}
	}
	if update.ContextWindow != nil {
		value := *update.ContextWindow
		if value > 0 && (s.hudWindow == nil || *s.hudWindow != value) {
			s.hudWindow = &value
			changed = true
		}
	}
	if update.QueuedMessages != nil {
		value := *update.QueuedMessages
		if s.hudQueued == nil || *s.hudQueued != value {
			s.hudQueued = &value
			changed = true
		}
	}
	if update.TokensPerSecond != nil {
		value := *update.TokensPerSecond
		if s.hudTPS == nil || *s.hudTPS != value {
			s.hudTPS = &value
			changed = true
		}
	}
	if update.TodosSet {
		next := cloneTodoItems(update.Todos)
		if !todoItemsEqual(s.hudTodos, next) {
			s.hudTodos = next
			changed = true
			if len(next) > 0 {
				event := Event{
					ID: "todo:hud", Kind: EventTodo, Title: "Todos",
					Text: todoEventText(next),
				}
				todoEvent = &event
			}
		}
	}
	if changed {
		s.touchLocked()
	}
	s.mu.Unlock()
	if todoEvent != nil {
		s.emit(*todoEvent)
	}
}

func (s *Session) hudViewLocked() *HUDState {
	if s.hudUsed == nil && s.hudWindow == nil && len(s.hudTodos) == 0 &&
		s.hudQueued == nil && s.hudTPS == nil {
		return nil
	}
	hud := &HUDState{
		Todos: cloneTodoItems(s.hudTodos),
	}
	if s.hudUsed != nil {
		value := *s.hudUsed
		hud.ContextUsed = &value
	}
	if s.hudWindow != nil {
		value := *s.hudWindow
		hud.ContextWindow = &value
	}
	if s.hudUsed != nil && s.hudWindow != nil && *s.hudWindow > 0 {
		ratio := float64(*s.hudUsed) / float64(*s.hudWindow)
		hud.ContextRatio = &ratio
	}
	if s.hudQueued != nil {
		value := *s.hudQueued
		hud.QueuedMessages = &value
	}
	if s.hudTPS != nil {
		value := *s.hudTPS
		hud.TokensPerSecond = &value
	}
	return hud
}

func cloneTodoItems(items []TodoItem) []TodoItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]TodoItem, len(items))
	copy(out, items)
	return out
}

func todoItemsEqual(a, b []TodoItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func todoEventText(items []TodoItem) string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		mark := "[ ]"
		switch item.Status {
		case "completed":
			mark = "[x]"
		case "abandoned":
			mark = "[-]"
		}
		text := item.Content
		if item.Phase != "" {
			text = item.Phase + ": " + text
		}
		lines = append(lines, mark+" "+text)
	}
	return strings.Join(lines, "\n")
}

func normalizeTodoStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "completed", "complete", "done", "success":
		return "completed"
	case "in_progress", "in-progress", "inprogress", "active", "running":
		return "in_progress"
	case "abandoned", "dropped", "cancelled", "canceled", "failed":
		return "abandoned"
	default:
		return "pending"
	}
}

// parseTodoItems accepts either a flat task list ({content|text, status}) or
// omp's phased list ([{name, tasks:[...]}]). It returns (items, present).
func parseTodoItems(raw any) ([]TodoItem, bool) {
	list, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	items := make([]TodoItem, 0, len(list))
	phased := false
	for _, entry := range list {
		if m, ok := entry.(map[string]any); ok {
			if tasks, ok := m["tasks"].([]any); ok {
				phased = true
				phase := firstNonEmpty(strVal(m["name"]), strVal(m["title"]), strVal(m["phase"]))
				for _, rawTask := range tasks {
					task, ok := rawTask.(map[string]any)
					if !ok {
						continue
					}
					content := firstNonEmpty(strVal(task["content"]), strVal(task["text"]), strVal(task["title"]))
					if content == "" {
						continue
					}
					items = append(items, TodoItem{
						Content: content, Status: normalizeTodoStatus(strVal(task["status"])), Phase: phase,
					})
				}
				continue
			}
		}
	}
	if phased {
		return items, true
	}
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		content := firstNonEmpty(strVal(m["content"]), strVal(m["text"]), strVal(m["title"]), strVal(m["task"]))
		if content == "" {
			continue
		}
		status := normalizeTodoStatus(strVal(m["status"]))
		if boolVal(m["completed"]) {
			status = "completed"
		}
		items = append(items, TodoItem{
			Content: content, Status: status,
			Phase: firstNonEmpty(strVal(m["phase"]), strVal(m["group"])),
		})
	}
	return items, true
}

func todoHUDUpdateFromToolInput(name string, input any) *hudUpdate {
	lower := strings.ToLower(name)
	if !strings.Contains(lower, "todo") && !strings.Contains(lower, "plan") {
		return nil
	}
	inputMap, ok := input.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"todos", "items", "tasks", "phases"} {
		if raw, exists := inputMap[key]; exists {
			if items, present := parseTodoItems(raw); present {
				return &hudUpdate{TodosSet: true, Todos: items}
			}
		}
	}
	return nil
}

func intFromAny(value any) *int {
	return intPtr(value)
}

func floatFromAny(value any) *float64 {
	return float64Ptr(value)
}

func contextUsedFromTokenMap(tokens map[string]any) *int {
	if tokens == nil {
		return nil
	}
	input := intPtr(tokens["input"])
	if input == nil {
		input = intPtr(tokens["prompt_tokens"])
	}
	cacheRead := intPtr(tokens["cacheRead"])
	if cacheRead == nil {
		cacheRead = intPtr(tokens["cache_read"])
	}
	cacheWrite := intPtr(tokens["cacheWrite"])
	if cacheWrite == nil {
		cacheWrite = intPtr(tokens["cache_write"])
	}
	if cache, ok := tokens["cache"].(map[string]any); ok {
		if cacheRead == nil {
			cacheRead = intPtr(cache["read"])
		}
		if cacheWrite == nil {
			cacheWrite = intPtr(cache["write"])
		}
	}
	if input == nil && cacheRead == nil && cacheWrite == nil {
		if used := intPtr(tokens["used"]); used != nil {
			return used
		}
		if total := intPtr(tokens["total"]); total != nil {
			return total
		}
		return nil
	}
	used := 0
	if input != nil {
		used += *input
	}
	if cacheRead != nil {
		used += *cacheRead
	}
	if cacheWrite != nil {
		used += *cacheWrite
	}
	return &used
}

// parseHUDState extracts the HUD fields omp exposes in get_state (and, where
// present, in other agents' state/usage payloads).
func parseHUDState(data map[string]any) *hudUpdate {
	if data == nil {
		return nil
	}
	update := &hudUpdate{}
	if raw, ok := data["contextUsage"]; ok && raw != nil {
		if usage, ok := raw.(map[string]any); ok {
			update.ContextUsed = firstIntPtr(
				intPtr(usage["tokens"]), intPtr(usage["used"]), intPtr(usage["contextTokens"]),
			)
			update.ContextWindow = firstIntPtr(
				intPtr(usage["contextWindow"]), intPtr(usage["window"]), intPtr(usage["size"]),
			)
		} else if used := intPtr(raw); used != nil {
			update.ContextUsed = used
		}
	}
	if model, ok := data["model"].(map[string]any); ok {
		if window := intPtr(model["contextWindow"]); window != nil {
			update.ContextWindow = window
		}
	} else if window := intPtr(data["contextWindow"]); window != nil {
		update.ContextWindow = window
	}
	if raw, ok := data["todoPhases"]; ok {
		if items, present := parseTodoItems(raw); present {
			update.TodosSet = true
			update.Todos = items
		}
	}
	if raw, ok := data["todos"]; ok {
		if items, present := parseTodoItems(raw); present {
			if !update.TodosSet {
				update.TodosSet = true
				update.Todos = items
			}
		}
	}
	if queued := intPtr(data["queuedMessageCount"]); queued != nil {
		update.QueuedMessages = queued
	}
	if tps := floatFromAny(data["tokensPerSecond"]); tps != nil {
		update.TokensPerSecond = tps
	}
	if update.ContextUsed == nil && update.ContextWindow == nil && !update.TodosSet &&
		update.QueuedMessages == nil && update.TokensPerSecond == nil {
		return nil
	}
	return update
}

func firstIntPtr(values ...*int) *int {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func todoHUDUpdateFromToolResult(name string, result any) *hudUpdate {
	lower := strings.ToLower(name)
	if !strings.Contains(lower, "todo") && !strings.Contains(lower, "plan") {
		return nil
	}
	resultMap, ok := result.(map[string]any)
	if !ok {
		return nil
	}
	if details, ok := resultMap["details"].(map[string]any); ok {
		for _, key := range []string{"phases", "todos", "items", "tasks"} {
			if raw, exists := details[key]; exists {
				if items, present := parseTodoItems(raw); present {
					return &hudUpdate{TodosSet: true, Todos: items}
				}
			}
		}
	}
	return nil
}

func mergeHUD(a, b *hudUpdate) *hudUpdate {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.ContextUsed != nil {
		a.ContextUsed = b.ContextUsed
	}
	if b.ContextWindow != nil {
		a.ContextWindow = b.ContextWindow
	}
	if b.TodosSet {
		a.TodosSet = true
		a.Todos = b.Todos
	}
	if b.QueuedMessages != nil {
		a.QueuedMessages = b.QueuedMessages
	}
	if b.TokensPerSecond != nil {
		a.TokensPerSecond = b.TokensPerSecond
	}
	return a
}

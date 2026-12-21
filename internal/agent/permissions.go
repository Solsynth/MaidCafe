package agent

import (
	"context"
	"sort"
	"strings"
	"time"
)

type pendingPermission struct {
	request PermissionRequest
	reply   chan PermissionResponse
}

// requestPermission registers a pending interactive permission request on the
// session, transitions the session to StatusWaiting with AttentionPermission,
// emits an EventPermission timeline card, and blocks until a client resolves
// the request via RespondPermission or the context/session is cancelled.
func (s *Session) requestPermission(ctx context.Context, req PermissionRequest) (PermissionResponse, error) {
	if req.ID == "" {
		req.ID = "perm-" + newSessionID()[:8]
	}
	req.SessionID = s.id
	if req.Kind == "" {
		req.Kind = PermissionKindTool
	}
	if req.CreatedAt == "" {
		req.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	replyCh := make(chan PermissionResponse, 1)
	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return PermissionResponse{Behavior: "deny", Message: "session closed"}, NewError(404, "session not found")
	}
	if s.pendingPerms == nil {
		s.pendingPerms = make(map[string]*pendingPermission)
	}
	s.pendingPerms[req.ID] = &pendingPermission{request: req, reply: replyCh}
	s.status = StatusWaiting
	s.attentionReason = AttentionPermission
	s.touchLocked()
	s.mu.Unlock()

	s.emit(Event{
		ID:         "perm:" + req.ID,
		Kind:       EventPermission,
		Role:       "system",
		Title:      firstNonEmpty(req.Title, req.Name, "Permission requested"),
		Text:       req.Description,
		ToolName:   req.Name,
		ToolInput:  req.Input,
		ToolDetail: req.Detail,
		Permission: &req,
	})

	select {
	case resp := <-replyCh:
		return resp, nil
	case <-ctx.Done():
		s.cancelPermission(req.ID)
		return PermissionResponse{Behavior: "deny", Message: "cancelled", Interrupt: true}, ctx.Err()
	}
}

// respondPermission resolves one pending permission request and wakes the
// waiting driver goroutine.
func (s *Session) respondPermission(requestID string, resp PermissionResponse) error {
	behavior := strings.ToLower(trimSpace(resp.Behavior))
	if behavior != "allow" && behavior != "deny" {
		if resp.OptionID != "" {
			behavior = "allow"
		} else {
			return NewError(400, "behavior must be allow or deny")
		}
	}
	resp.Behavior = behavior

	s.mu.Lock()
	if s.deleted || s.closed {
		s.mu.Unlock()
		return NewError(404, "session not found")
	}
	entry := s.pendingPerms[requestID]
	if entry == nil {
		s.mu.Unlock()
		return NewError(404, "permission request not found")
	}
	delete(s.pendingPerms, requestID)
	if len(s.pendingPerms) == 0 {
		if s.status == StatusWaiting {
			s.status = StatusRunning
		}
		if s.attentionReason == AttentionPermission {
			s.attentionReason = ""
		}
	}
	s.touchLocked()
	s.mu.Unlock()

	select {
	case entry.reply <- resp:
	default:
	}

	label := "Approved"
	if behavior == "deny" {
		label = "Denied"
	}
	s.emit(Event{
		ID:       "perm:" + requestID,
		Kind:     EventStatus,
		Role:     "system",
		Title:    firstNonEmpty(entry.request.Title, entry.request.Name, "Permission"),
		Text:     label + ": " + firstNonEmpty(entry.request.Title, entry.request.Name),
		ToolName: entry.request.Name,
	})
	return nil
}

func (s *Session) cancelPermission(requestID string) {
	s.mu.Lock()
	entry := s.pendingPerms[requestID]
	if entry != nil {
		delete(s.pendingPerms, requestID)
		if len(s.pendingPerms) == 0 && s.attentionReason == AttentionPermission {
			s.attentionReason = ""
		}
		s.touchLocked()
	}
	s.mu.Unlock()
	if entry != nil {
		select {
		case entry.reply <- PermissionResponse{Behavior: "deny", Message: "cancelled", Interrupt: true}:
		default:
		}
	}
}

func (s *Session) cancelAllPermissionsLocked(reason string) {
	if len(s.pendingPerms) == 0 {
		return
	}
	for id, entry := range s.pendingPerms {
		delete(s.pendingPerms, id)
		select {
		case entry.reply <- PermissionResponse{Behavior: "deny", Message: reason, Interrupt: true}:
		default:
		}
	}
	if s.attentionReason == AttentionPermission {
		s.attentionReason = ""
	}
}

func (s *Session) pendingPermissionsLocked() []PermissionRequest {
	if len(s.pendingPerms) == 0 {
		return nil
	}
	out := make([]PermissionRequest, 0, len(s.pendingPerms))
	for _, entry := range s.pendingPerms {
		out = append(out, entry.request)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

// ListPendingPermissions returns every pending permission request across all
// active sessions (modeled after Paseo's list_pending_permissions).
func (m *Manager) ListPendingPermissions() []PermissionRequest {
	m.mu.RLock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.RUnlock()

	var all []PermissionRequest
	for _, session := range sessions {
		if session.isDeleted() {
			continue
		}
		session.mu.Lock()
		perms := session.pendingPermissionsLocked()
		session.mu.Unlock()
		all = append(all, perms...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].CreatedAt == all[j].CreatedAt {
			return all[i].ID < all[j].ID
		}
		return all[i].CreatedAt < all[j].CreatedAt
	})
	return all
}

// RespondPermission resolves a pending permission request on sessionID.
func (m *Manager) RespondPermission(sessionID, requestID string, resp PermissionResponse) error {
	session, err := m.session(sessionID)
	if err != nil {
		return err
	}
	return session.respondPermission(requestID, resp)
}

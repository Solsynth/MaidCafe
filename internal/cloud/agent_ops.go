package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"src.solsynth.dev/solsynth/maidcafe/internal/database"
)

const (
	agentOpPending   = "pending"
	agentOpRunning   = "running"
	agentOpCompleted = "completed"
	agentOpFailed    = "failed"
	agentOpCanceled  = "canceled"
	agentOpExpired   = "expired"

	agentOpDefaultTimeout = 120
	agentOpMaxTimeout     = 3600
	agentOpPendingLimit   = 8
)

var agentOperationKinds = map[string]bool{
	// Paseo subagent operations (bridged via PaseoMaid plugin)
	"paseo.bridge.status":       true,
	"paseo.status":              true,
	"paseo.providers":           true,
	"paseo.workspaces.list":     true,
	"paseo.workspaces.create":   true,
	"paseo.workspaces.archive":  true,
	"paseo.agents.list":         true,
	"paseo.agents.create":       true,
	"paseo.agents.send":         true,
	"paseo.agents.status":       true,
	"paseo.agents.activity":     true,
	"paseo.agents.cancel":       true,
	"paseo.agents.archive":      true,
	"paseo.permissions.list":    true,
	"paseo.permissions.respond": true,
	"paseo.events.poll":         true,

	// File operations (confined to configured daemon file roots)
	"files.roots":  true,
	"files.list":   true,
	"files.stat":   true,
	"files.read":   true,
	"files.write":  true,
	"files.mkdir":  true,
	"files.move":   true,
	"files.copy":   true,
	"files.delete": true,

	// Host inspection & telemetry operations
	"metrics.snapshot":   true,
	"health.snapshot":    true,
	"processes.list":     true,
	"systemd.list":       true,
	"runtimes.list":      true,
	"containers.list":    true,
	"containers.inspect": true,
	"containers.stats":   true,
	"containers.logs":    true,
	"images.list":        true,
	"compose.stacks":     true,
	"updates.list":       true,

	// Native host operations (validated by daemon native ops)
	"container.start":   true,
	"container.stop":    true,
	"container.restart": true,
	"container.pause":   true,
	"container.unpause": true,
	"container.kill":    true,
	"container.remove":  true,
	"container.pull":    true,
	"container.update":  true,
	"process.kill":      true,
	"systemd.start":     true,
	"systemd.stop":      true,
	"systemd.restart":   true,
	"systemd.reload":    true,
	"systemd.enable":    true,
	"systemd.disable":   true,
	"package.refresh":   true,
	"package.upgrade":   true,
	"package.install":   true,
	"package.remove":    true,
	"firewall.enable":   true,
	"firewall.disable":  true,
	"firewall.allow":    true,
	"firewall.deny":     true,
	"firewall.delete":   true,
	"compose.up":        true,
	"compose.stop":      true,
	"compose.restart":   true,
	"compose.pull":      true,
	"compose.recreate":  true,

	// Daemon actions, tasks, and terminal sessions
	"action.invoke":         true,
	"tasks.list":            true,
	"tasks.get":             true,
	"tasks.cancel":          true,
	"terminal.sessions":     true,
	"terminal.session.kill": true,
}

// AgentOperationView is the public wire view of one relayed workstation
// operation.
type AgentOperationView struct {
	ID             string          `json:"id"`
	DaemonID       string          `json:"daemon_id"`
	WorkspaceID    string          `json:"workspace_id"`
	Kind           string          `json:"kind"`
	Status         string          `json:"status"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          string          `json:"error,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

func viewAgentOperation(row database.AgentOperation) AgentOperationView {
	view := AgentOperationView{
		ID:             row.ID,
		DaemonID:       row.DaemonID,
		WorkspaceID:    row.WorkspaceID,
		Kind:           row.Kind,
		Status:         row.Status,
		Error:          row.Error,
		TimeoutSeconds: row.TimeoutSeconds,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
	if len(row.Payload) > 0 {
		view.Payload = json.RawMessage(row.Payload)
	}
	if len(row.Result) > 0 {
		view.Result = json.RawMessage(row.Result)
	}
	return view
}

func normalizeAgentOperationTimeout(seconds int) int {
	if seconds <= 0 {
		return agentOpDefaultTimeout
	}
	if seconds > agentOpMaxTimeout {
		return agentOpMaxTimeout
	}
	return seconds
}

// AuthenticateDaemon verifies a daemon id/secret pair. It is the shared auth
// path for the legacy HTTPS relay routes and the public gRPC stream.
func (s *Service) AuthenticateDaemon(ctx context.Context, id, secret string) (database.Daemon, error) {
	return s.authenticateDaemon(ctx, id, secret)
}

// EnqueueAgentOperation creates a durable workstation operation for a daemon
// the account may manage. The cloud owns delivery to the daemon.
func (s *Service) EnqueueAgentOperation(ctx context.Context, accountID, workspaceID, daemonID, kind string, payload []byte, timeoutSeconds int) (AgentOperationView, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if !agentOperationKinds[kind] {
		return AgentOperationView{}, fmt.Errorf("unsupported agent operation kind %q", kind)
	}
	if len(payload) == 0 || !json.Valid(payload) {
		payload = []byte("{}")
	}
	daemonID = strings.TrimSpace(daemonID)
	if daemonID == "" {
		return AgentOperationView{}, errors.New("daemon_id is required")
	}
	d, err := s.daemonForAccount(ctx, strings.TrimSpace(accountID), daemonID)
	if err != nil {
		return AgentOperationView{}, err
	}
	if !d.Enabled {
		return AgentOperationView{}, ErrForbidden
	}
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID != "" && workspaceID != d.WorkspaceID {
		return AgentOperationView{}, ErrForbidden
	}
	timeout := normalizeAgentOperationTimeout(timeoutSeconds)
	now := time.Now().UTC()
	row := database.AgentOperation{
		ID:             uuid.NewString(),
		DaemonID:       d.ID,
		AccountID:      strings.TrimSpace(accountID),
		WorkspaceID:    d.WorkspaceID,
		Kind:           kind,
		Payload:        datatypes.JSON(payload),
		Status:         agentOpPending,
		TimeoutSeconds: timeout,
		DeadlineAt:     now.Add(time.Duration(timeout+30) * time.Second),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return AgentOperationView{}, err
	}
	if s.relayHub != nil {
		s.relayHub.Wake(d.ID)
	}
	return viewAgentOperation(row), nil
}

func (s *Service) loadAgentOperation(ctx context.Context, accountID, operationID string) (database.AgentOperation, error) {
	var row database.AgentOperation
	if err := s.db.WithContext(ctx).Where("id = ?", strings.TrimSpace(operationID)).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return row, ErrNotFound
		}
		return row, err
	}
	if strings.TrimSpace(row.AccountID) != strings.TrimSpace(accountID) {
		return database.AgentOperation{}, ErrForbidden
	}
	return row, nil
}

// GetAgentOperation returns one operation owned by the account.
func (s *Service) GetAgentOperation(ctx context.Context, accountID, operationID string) (AgentOperationView, error) {
	row, err := s.loadAgentOperation(ctx, accountID, operationID)
	if err != nil {
		return AgentOperationView{}, err
	}
	return viewAgentOperation(row), nil
}

func agentOperationTerminal(status string) bool {
	switch status {
	case agentOpCompleted, agentOpFailed, agentOpCanceled, agentOpExpired:
		return true
	default:
		return false
	}
}

// WaitAgentOperation polls until the operation reaches a terminal state or
// the wait window elapses.
func (s *Service) WaitAgentOperation(ctx context.Context, accountID, operationID string, wait time.Duration) (AgentOperationView, error) {
	if wait <= 0 {
		return s.GetAgentOperation(ctx, accountID, operationID)
	}
	deadline := time.Now().Add(wait)
	for {
		view, err := s.GetAgentOperation(ctx, accountID, operationID)
		if err != nil {
			return view, err
		}
		if agentOperationTerminal(view.Status) || time.Now().After(deadline) {
			return view, nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return view, ctx.Err()
		case <-timer.C:
		}
	}
}

// CancelAgentOperation marks a pending/running operation canceled and asks a
// connected daemon to stop it.
func (s *Service) CancelAgentOperation(ctx context.Context, accountID, operationID string) (AgentOperationView, error) {
	row, err := s.loadAgentOperation(ctx, accountID, operationID)
	if err != nil {
		return AgentOperationView{}, err
	}
	if agentOperationTerminal(row.Status) {
		return viewAgentOperation(row), nil
	}
	now := time.Now().UTC()
	if err := s.db.WithContext(ctx).Model(&database.AgentOperation{}).
		Where("id = ? AND status IN ?", row.ID, []string{agentOpPending, agentOpRunning}).
		Updates(map[string]any{"status": agentOpCanceled, "error": "operation canceled", "lease_until": nil, "updated_at": now}).Error; err != nil {
		return AgentOperationView{}, err
	}
	if s.relayHub != nil {
		s.relayHub.Cancel(row.DaemonID, row.ID)
	}
	row.Status = agentOpCanceled
	row.Error = "operation canceled"
	row.UpdatedAt = now
	return viewAgentOperation(row), nil
}

// ExpireAgentOperations fails overdue operations and releases stale leases so
// another daemon delivery can pick them up.
func (s *Service) ExpireAgentOperations(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := s.db.WithContext(ctx).Model(&database.AgentOperation{}).
		Where("status IN ? AND deadline_at < ?", []string{agentOpPending, agentOpRunning}, now).
		Updates(map[string]any{"status": agentOpExpired, "error": "operation expired", "lease_until": nil, "updated_at": now}).Error; err != nil {
		return err
	}
	return s.db.WithContext(ctx).Model(&database.AgentOperation{}).
		Where("status = ? AND lease_until IS NOT NULL AND lease_until < ?", agentOpRunning, now).
		Updates(map[string]any{"status": agentOpPending, "lease_until": nil, "updated_at": now}).Error
}

// ClaimAgentOperationsForDaemon leases pending operations to an authenticated
// daemon. The caller has already authenticated the daemon.
func (s *Service) ClaimAgentOperationsForDaemon(ctx context.Context, daemonID string, limit int) ([]database.AgentOperation, error) {
	if limit <= 0 || limit > agentOpPendingLimit {
		limit = agentOpPendingLimit
	}
	now := time.Now().UTC()
	_ = s.ExpireAgentOperations(ctx, now)
	var rows []database.AgentOperation
	if err := s.db.WithContext(ctx).
		Where("daemon_id = ? AND status = ?", daemonID, agentOpPending).
		Order("created_at ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]database.AgentOperation, 0, len(rows))
	for _, row := range rows {
		lease := row.DeadlineAt
		res := s.db.WithContext(ctx).Model(&database.AgentOperation{}).
			Where("id = ? AND status = ?", row.ID, agentOpPending).
			Updates(map[string]any{"status": agentOpRunning, "lease_until": lease, "updated_at": now})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 0 {
			continue
		}
		row.Status = agentOpRunning
		row.LeaseUntil = &lease
		row.UpdatedAt = now
		out = append(out, row)
	}
	return out, nil
}

// ListPendingAgentOperations authenticates a daemon over the legacy HTTPS
// transport and leases pending operations to it.
func (s *Service) ListPendingAgentOperations(ctx context.Context, daemonID, secret string, limit int) ([]AgentOperationView, error) {
	if _, err := s.authenticateDaemon(ctx, daemonID, secret); err != nil {
		return nil, err
	}
	rows, err := s.ClaimAgentOperationsForDaemon(ctx, daemonID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]AgentOperationView, 0, len(rows))
	for _, row := range rows {
		out = append(out, viewAgentOperation(row))
	}
	return out, nil
}

// CompleteAgentOperation stores a daemon result. The caller has authenticated
// the daemon. Terminal rows are left untouched so late results after cancel
// cannot overwrite the cancellation.
func (s *Service) CompleteAgentOperation(ctx context.Context, daemonID, operationID, status, resultJSON, errMsg string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case agentOpCompleted, agentOpFailed, agentOpCanceled:
	default:
		status = agentOpFailed
	}
	if len(errMsg) > 2048 {
		errMsg = errMsg[:2048]
	}
	var result datatypes.JSON
	if strings.TrimSpace(resultJSON) != "" {
		if json.Valid([]byte(resultJSON)) {
			result = datatypes.JSON([]byte(resultJSON))
		} else {
			encoded, _ := json.Marshal(map[string]any{"raw": resultJSON})
			result = datatypes.JSON(encoded)
		}
	}
	now := time.Now().UTC()
	res := s.db.WithContext(ctx).Model(&database.AgentOperation{}).
		Where("id = ? AND daemon_id = ? AND status IN ?", strings.TrimSpace(operationID), strings.TrimSpace(daemonID), []string{agentOpPending, agentOpRunning}).
		Updates(map[string]any{
			"status":      status,
			"result":      result,
			"error":       errMsg,
			"lease_until": nil,
			"updated_at":  now,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// A late result for an already-terminal row is harmless; verify the
		// row exists for this daemon so callers still learn about typos.
		var count int64
		if err := s.db.WithContext(ctx).Model(&database.AgentOperation{}).Where("id = ? AND daemon_id = ?", strings.TrimSpace(operationID), strings.TrimSpace(daemonID)).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return ErrNotFound
		}
	}
	return nil
}

// CompleteAgentOperationWithSecret authenticates a daemon over HTTPS and
// stores the result.
func (s *Service) CompleteAgentOperationWithSecret(ctx context.Context, daemonID, secret, operationID, status, resultJSON, errMsg string) error {
	if _, err := s.authenticateDaemon(ctx, daemonID, secret); err != nil {
		return err
	}
	return s.CompleteAgentOperation(ctx, daemonID, operationID, status, resultJSON, errMsg)
}

// RequeueAgentOperations releases unacknowledged operations after a stream
// disconnect so they can be delivered again.
func (s *Service) RequeueAgentOperations(ctx context.Context, daemonID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Model(&database.AgentOperation{}).
		Where("daemon_id = ? AND id IN ? AND status = ?", daemonID, ids, agentOpRunning).
		Updates(map[string]any{"status": agentOpPending, "lease_until": nil, "updated_at": time.Now().UTC()}).Error
}

// ListAgentDaemons returns daemons the account can target. When workspaceID is
// empty it falls back to daemons the account owns, so a service caller that
// only knows the account can still discover its machines.
func (s *Service) ListAgentDaemons(ctx context.Context, accountID, workspaceID string) ([]DaemonView, error) {
	accountID = strings.TrimSpace(accountID)
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID != "" {
		return s.ListDaemons(ctx, accountID, workspaceID)
	}
	if catalog, ok := s.workspaces.(WorkspaceCatalog); ok {
		ids, err := catalog.UserWorkspaces(ctx, accountID)
		if err == nil {
			seen := make(map[string]bool)
			out := make([]DaemonView, 0, len(ids))
			for _, id := range ids {
				rows, listErr := s.ListDaemons(ctx, accountID, id)
				if listErr != nil {
					continue
				}
				for _, row := range rows {
					if !seen[row.ID] {
						seen[row.ID] = true
						out = append(out, row)
					}
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	var rows []database.Daemon
	if err := s.db.WithContext(ctx).Where("account_id = ?", accountID).Order("created_at desc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DaemonView, len(rows))
	for i := range rows {
		out[i] = viewDaemon(rows[i])
	}
	return out, nil
}

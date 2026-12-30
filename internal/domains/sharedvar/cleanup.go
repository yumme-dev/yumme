package sharedvar

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// lockUpdate is the FOR UPDATE row lock used by the cleanup paths; rows are
// always locked in ascending ID order.
var lockUpdate = clause.Locking{Strength: "UPDATE"}

// revisionExpr bumps the optimistic lock revision in place.
var revisionExpr = gorm.Expr("revision + 1")

// allowlistWithout removes one target ID from a JSONB allowlist copy.
func allowlistWithout(values []string, remove map[string]bool) ([]string, bool) {
	remaining := make([]string, 0, len(values))
	changed := false
	for _, value := range values {
		if remove[value] {
			changed = true
			continue
		}
		remaining = append(remaining, value)
	}
	if !changed {
		return values, false
	}
	return remaining, true
}

// CleanupArchivedWorkspaceInTx removes every shared-variable fact of an
// archived workspace inside the caller's transaction: the workspace's own
// WORKSPACE scope rows are deleted, and the workspace plus ALL of its
// application IDs (including already archived or deleted applications) are
// removed from INSTANCE SELECTED_WORKSPACES / SELECTED_APPS allowlists.
// Affected rows are locked in ascending ID order; the consumer scope mode is
// preserved even when the allowlist becomes empty, and revision bumps so
// cached views re-read. Callers hold the workspaces row lock first, matching
// the strict workspaces → shared_variables write order.
func (s *Service) CleanupArchivedWorkspaceInTx(tx *gorm.DB, workspaceID string) error {
	if tx == nil {
		return errors.New("sharedvar: CleanupArchivedWorkspaceInTx 需要数据库事务")
	}
	if !store.ValidID(workspaceID) {
		return invalid("工作空间 ID 无效")
	}
	scopeID, err := strconv.ParseInt(workspaceID, 10, 64)
	if err != nil {
		return invalid("工作空间 ID 无效")
	}
	// All application IDs of the workspace, including already archived or
	// deleted ones (their stale allowlist entries must go too).
	var appIDs []string
	if err := tx.Model(&applicationRef{}).Select("id").
		Where("workspace_id = ?", workspaceID).Order("id ASC").Pluck("id", &appIDs).Error; err != nil {
		return err
	}
	// The workspace's own variables die with the archive.
	if err := tx.Where("scope_type = ? AND scope_id = ?", ScopeWorkspace, scopeID).
		Delete(&variableRecord{}).Error; err != nil {
		return err
	}
	// Lock every INSTANCE row that can reference this workspace or its
	// applications, in ascending ID order, without touching the encrypted
	// value column (only allowlist and revision change).
	var rows []variableRecord
	if err := tx.Model(&variableRecord{}).Select(recordColumns).
		Clauses(lockUpdate).
		Where("scope_type = ? AND consumer_scope_mode IN ?", ScopeInstance, []string{ConsumerSelectedWorkspaces, ConsumerSelectedApps}).
		Order("id ASC").Find(&rows).Error; err != nil {
		return err
	}
	removeApps := make(map[string]bool, len(appIDs))
	for _, id := range appIDs {
		removeApps[id] = true
	}
	for _, row := range rows {
		var targets []string
		var changed bool
		switch row.ConsumerScopeMode {
		case ConsumerSelectedWorkspaces:
			targets, changed = allowlistWithout(row.AllowedTargetIDs, map[string]bool{workspaceID: true})
		case ConsumerSelectedApps:
			targets, changed = allowlistWithout(row.AllowedTargetIDs, removeApps)
		default:
			continue
		}
		if !changed {
			continue
		}
		if targets == nil {
			targets = []string{}
		}
		result := tx.Model(&variableRecord{}).Where("id = ?", row.ID).Updates(map[string]any{
			// The mode never flips automatically: SELECTED_* stays even when
			// the list becomes empty.
			"allowed_target_ids": mustJSON(targets),
			"revision":           revisionExpr,
		})
		if result.Error != nil {
			return result.Error
		}
	}
	return nil
}

// RemoveApplicationAuthorizationsInTx removes one application from every
// INSTANCE and WORKSPACE (of its own workspace) SELECTED_APPS allowlist,
// inside the caller's transaction. Affected rows are locked in ascending ID
// order; SELECTED_APPS is preserved even when the list becomes empty and
// revision bumps so cached views re-read. Callers already hold the
// applications row lock, matching the strict lock order.
func (s *Service) RemoveApplicationAuthorizationsInTx(tx *gorm.DB, workspaceID, applicationID string) error {
	if tx == nil {
		return errors.New("sharedvar: RemoveApplicationAuthorizationsInTx 需要数据库事务")
	}
	if !store.ValidID(workspaceID) || !store.ValidID(applicationID) {
		return invalid("应用 ID 无效")
	}
	scopeID, err := strconv.ParseInt(workspaceID, 10, 64)
	if err != nil {
		return invalid("工作空间 ID 无效")
	}
	var rows []variableRecord
	if err := tx.Model(&variableRecord{}).Select(recordColumns).
		Clauses(lockUpdate).
		Where("consumer_scope_mode = ? AND (scope_type = ? OR (scope_type = ? AND scope_id = ?))", ConsumerSelectedApps, ScopeInstance, ScopeWorkspace, scopeID).
		Order("id ASC").Find(&rows).Error; err != nil {
		return err
	}
	remove := map[string]bool{applicationID: true}
	for _, row := range rows {
		targets, changed := allowlistWithout(row.AllowedTargetIDs, remove)
		if !changed {
			continue
		}
		if targets == nil {
			targets = []string{}
		}
		result := tx.Model(&variableRecord{}).Where("id = ?", row.ID).Updates(map[string]any{
			"allowed_target_ids": mustJSON(targets),
			"revision":           revisionExpr,
		})
		if result.Error != nil {
			return result.Error
		}
	}
	return nil
}

// mustJSON marshals a small in-memory value that cannot fail.
func mustJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "[]"
	}
	return string(data)
}

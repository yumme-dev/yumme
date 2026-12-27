package store

import (
	"fmt"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

const (
	DefaultAuditRetentionDays  = 90
	MaxAuditRetentionDays      = 36500
	DefaultOAuthEnabled        = true
	DefaultOAuthOfflineMaxDays = 30
	MaxOAuthOfflineDays        = 30
)

// SettingSource reports which layer supplied a resolved setting's effective value.
type SettingSource string

const (
	SettingSourceDefault   SettingSource = "DEFAULT"
	SettingSourceInstance  SettingSource = "INSTANCE"
	SettingSourceWorkspace SettingSource = "WORKSPACE"
)

// SettingMergeRule controls how a WORKSPACE row combines with the INSTANCE row.
type SettingMergeRule string

const (
	// SettingMergeInstanceOnly ignores workspace overrides; only INSTANCE applies.
	SettingMergeInstanceOnly SettingMergeRule = "INSTANCE_ONLY"
	// SettingMergeWorkspaceOverride lets a workspace row replace the instance value.
	SettingMergeWorkspaceOverride SettingMergeRule = "WORKSPACE_OVERRIDE"
	// SettingMergeClampMax caps an integer value at min(instance, workspace) so
	// workspaces may tighten but never exceed the instance ceiling.
	SettingMergeClampMax SettingMergeRule = "CLAMP_MAX"
)

// SettingSpec declares the default value and inheritance rule for one setting key.
type SettingSpec struct {
	Key          string
	DefaultValue string
	MergeRule    SettingMergeRule
}

// ResolvedSetting is the effective value returned after merging defaults,
// INSTANCE rows, and optional WORKSPACE overrides.
type ResolvedSetting struct {
	Key      string
	Value    string
	Source   SettingSource
	Revision int64
}

// InstancePolicyKeys lists every administrator-managed instance policy key in
// ascending order so row locks are acquired deterministically across replicas.
var InstancePolicyKeys = []string{
	model.SettingKeyAuditRetentionDays,
	model.SettingKeyOAuthEnabled,
	model.SettingKeyOAuthOfflineMaxDays,
}

// InstancePolicy is the typed view assembled from INSTANCE rows in settings.
type InstancePolicy struct {
	AuditRetentionDays  int32
	OAuthEnabled        bool
	OAuthOfflineMaxDays int32
	Revision            int64
	UpdatedAt           time.Time
}

// ReadInstancePolicy reads the committed INSTANCE policy rows in the caller's
// transaction. Never cache it per replica. Only absent rows fall back to
// defaults; database errors or corrupted values fail closed so authentication
// is never silently re-enabled.
func ReadInstancePolicy(tx *gorm.DB) (InstancePolicy, error) {
	var rows []model.Setting
	if err := tx.Where("scope_type = ? AND scope_id = 0 AND setting_key IN ?", model.SettingScopeInstance, InstancePolicyKeys).Find(&rows).Error; err != nil {
		return InstancePolicy{}, err
	}
	return ParseInstancePolicy(rows)
}

// ParseInstancePolicy validates and merges per-key INSTANCE rows with built-in
// defaults for absent keys. Non-INSTANCE rows are rejected so callers cannot
// accidentally feed workspace overrides into instance-only policies.
func ParseInstancePolicy(rows []model.Setting) (InstancePolicy, error) {
	policy := InstancePolicy{
		AuditRetentionDays:  DefaultAuditRetentionDays,
		OAuthEnabled:        DefaultOAuthEnabled,
		OAuthOfflineMaxDays: DefaultOAuthOfflineMaxDays,
	}
	for _, row := range rows {
		if row.ScopeType != "" && (row.ScopeType != model.SettingScopeInstance || row.ScopeID != 0) {
			return InstancePolicy{}, fmt.Errorf("unexpected non-instance setting scope %s/%d for %s", row.ScopeType, row.ScopeID, row.SettingKey)
		}
		if row.Revision > policy.Revision {
			policy.Revision = row.Revision
		}
		if row.UpdatedAt.After(policy.UpdatedAt) {
			policy.UpdatedAt = row.UpdatedAt
		}
		switch row.SettingKey {
		case model.SettingKeyAuditRetentionDays:
			days, err := strconv.ParseInt(row.Value, 10, 32)
			if err != nil || days < 1 || days > MaxAuditRetentionDays {
				return InstancePolicy{}, fmt.Errorf("invalid instance setting %s", row.SettingKey)
			}
			policy.AuditRetentionDays = int32(days)
		case model.SettingKeyOAuthEnabled:
			switch row.Value {
			case "true":
				policy.OAuthEnabled = true
			case "false":
				policy.OAuthEnabled = false
			default:
				return InstancePolicy{}, fmt.Errorf("invalid instance setting %s", row.SettingKey)
			}
		case model.SettingKeyOAuthOfflineMaxDays:
			days, err := strconv.ParseInt(row.Value, 10, 32)
			if err != nil || days < 1 || days > MaxOAuthOfflineDays {
				return InstancePolicy{}, fmt.Errorf("invalid instance setting %s", row.SettingKey)
			}
			policy.OAuthOfflineMaxDays = int32(days)
		}
	}
	return policy, nil
}

// ResolveScopedSettings fetches INSTANCE and optional WORKSPACE rows in one
// portable query and merges them per spec. Pass workspaceID = 0 to resolve at
// instance scope only.
func ResolveScopedSettings(tx *gorm.DB, workspaceID int64, specs []SettingSpec) (map[string]ResolvedSetting, error) {
	if workspaceID < 0 {
		return nil, fmt.Errorf("invalid workspace scope id %d", workspaceID)
	}
	result := make(map[string]ResolvedSetting, len(specs))
	if len(specs) == 0 {
		return result, nil
	}
	keys := make([]string, 0, len(specs))
	for _, spec := range specs {
		keys = append(keys, spec.Key)
	}
	var rows []model.Setting
	query := tx.Where("scope_type = ? AND scope_id = 0 AND setting_key IN ?", model.SettingScopeInstance, keys)
	if workspaceID > 0 {
		query = tx.Where(
			"((scope_type = ? AND scope_id = 0) OR (scope_type = ? AND scope_id = ?)) AND setting_key IN ?",
			model.SettingScopeInstance, model.SettingScopeWorkspace, workspaceID, keys,
		)
	}
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	instanceRows := make(map[string]model.Setting, len(rows))
	workspaceRows := make(map[string]model.Setting, len(rows))
	for _, row := range rows {
		switch row.ScopeType {
		case model.SettingScopeInstance:
			instanceRows[row.SettingKey] = row
		case model.SettingScopeWorkspace:
			workspaceRows[row.SettingKey] = row
		}
	}
	for _, spec := range specs {
		resolved := ResolvedSetting{Key: spec.Key, Value: spec.DefaultValue, Source: SettingSourceDefault}
		if inst, ok := instanceRows[spec.Key]; ok {
			resolved.Value = inst.Value
			resolved.Source = SettingSourceInstance
			resolved.Revision = inst.Revision
		}
		ws, hasWS := workspaceRows[spec.Key]
		if !hasWS || workspaceID == 0 {
			result[spec.Key] = resolved
			continue
		}
		switch spec.MergeRule {
		case SettingMergeInstanceOnly:
			// Ignore workspace overrides for instance-only settings.
		case SettingMergeWorkspaceOverride:
			resolved.Value = ws.Value
			resolved.Source = SettingSourceWorkspace
			resolved.Revision = ws.Revision
		case SettingMergeClampMax:
			baseVal, err := strconv.ParseInt(resolved.Value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid base integer setting %s", spec.Key)
			}
			wsVal, err := strconv.ParseInt(ws.Value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid workspace integer setting %s", spec.Key)
			}
			if wsVal < baseVal {
				resolved.Value = strconv.FormatInt(wsVal, 10)
				resolved.Source = SettingSourceWorkspace
				resolved.Revision = ws.Revision
			}
		default:
			return nil, fmt.Errorf("unsupported merge rule %q for setting %s", spec.MergeRule, spec.Key)
		}
		result[spec.Key] = resolved
	}
	return result, nil
}

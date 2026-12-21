package inventory

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Instance setting groups beyond the shared model constants. All groups are
// runtime-editable and hot-reloaded without a server restart; plaintext
// secrets are forbidden inside Value and live in EncryptedSecrets instead.
const (
	SettingGroupObjectStore   = "object_store"
	SettingGroupNotifications = "notifications"
)

// settingGroups lists every readable group; the generic write path rejects
// execution_policy because SavePolicy is its single writer and owns the
// revision linkage that build/deployment freeze into execution records.
var settingGroups = map[string]bool{
	model.SettingGroupExecutionPolicy: true,
	model.SettingGroupSecurity:        true,
	model.SettingGroupRetention:       true,
	model.SettingGroupGeneral:         true,
	SettingGroupObjectStore:           true,
	SettingGroupNotifications:         true,
}

var updatableSettingGroups = map[string]bool{
	model.SettingGroupSecurity:  true,
	model.SettingGroupRetention: true,
	model.SettingGroupGeneral:   true,
	SettingGroupObjectStore:     true,
	SettingGroupNotifications:   true,
}

// LoadExecutionPolicy reads the current execution policy group inside the
// caller's transaction and returns the spec with its optimistic revision, so
// build and deployment services share one parser instead of duplicating the
// JSON decoding. authorization.ErrNotFound means the platform has not been
// configured yet (no execution_policy row).
func LoadExecutionPolicy(tx *gorm.DB) (ExecutionPolicySpec, int64, error) {
	var row model.InstanceSetting
	err := tx.First(&row, "group_key = ?", model.SettingGroupExecutionPolicy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ExecutionPolicySpec{}, 0, authorization.ErrNotFound
	}
	if err != nil {
		return ExecutionPolicySpec{}, 0, err
	}
	spec, err := decodePolicyValue(row.Value)
	if err != nil {
		return ExecutionPolicySpec{}, 0, err
	}
	return spec, row.Revision, nil
}

// lockSettingRow locks (but does not create) the row for groupKey under the
// shared settings advisory lock; exists reports whether the row is present.
func lockSettingRow(tx *gorm.DB, groupKey string) (row model.InstanceSetting, exists bool, err error) {
	if err := lockSettings(tx); err != nil {
		return model.InstanceSetting{}, false, err
	}
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "group_key = ?", groupKey).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.InstanceSetting{}, false, nil
	}
	if err != nil {
		return model.InstanceSetting{}, false, err
	}
	return row, true, nil
}

// policyValue marshals the spec into the JSONB object stored in value.
func policyValue(spec ExecutionPolicySpec) (map[string]any, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func decodePolicyValue(value map[string]any) (ExecutionPolicySpec, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return ExecutionPolicySpec{}, err
	}
	var spec ExecutionPolicySpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return ExecutionPolicySpec{}, err
	}
	return spec, nil
}

func settingView(row model.InstanceSetting) SettingView {
	value := row.Value
	if value == nil {
		value = map[string]any{}
	}
	return SettingView{GroupKey: row.GroupKey, Value: value, HasSecrets: row.EncryptedSecrets != "", Revision: row.Revision, UpdatedAt: row.UpdatedAt}
}

// GetSetting returns one runtime setting group. Groups never configured store
// no row: the view then reports an empty value with revision 0, which is also
// the expectedRevision a client passes to create the row. Encrypted secrets
// are never returned. Instance administrators only.
func (s *Service) GetSetting(ctx context.Context, p authorization.Principal, groupKey string) (SettingView, error) {
	if !settingGroups[groupKey] {
		return SettingView{}, authorization.ErrInvalid
	}
	var result SettingView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var row model.InstanceSetting
		if err := tx.First(&row, "group_key = ?", groupKey).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = SettingView{GroupKey: groupKey, Value: map[string]any{}}
				return nil
			}
			return err
		}
		result = settingView(row)
		return nil
	})
	return result, err
}

// UpdateSetting replaces one runtime setting group's public value and secret
// map. value==nil keeps the current value (secret-only rotation); secrets
// encrypt into encrypted_secrets under the group identity; clearSecrets wipes
// the secret map and conflicts with providing new secrets. expectedRevision
// is the optimistic lock: 0 creates the row, any other value must match the
// current revision. Instance administrators only.
func (s *Service) UpdateSetting(ctx context.Context, p authorization.Principal, groupKey string, value map[string]any, secrets map[string]string, clearSecrets bool, expectedRevision int64) (SettingView, error) {
	if !updatableSettingGroups[groupKey] || expectedRevision < 0 || (clearSecrets && secrets != nil) {
		return SettingView{}, authorization.ErrInvalid
	}
	var result SettingView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		row, exists, err := lockSettingRow(tx, groupKey)
		if err != nil {
			return err
		}
		if exists {
			if row.Revision != expectedRevision {
				return authorization.ErrConflict
			}
		} else {
			if expectedRevision != 0 {
				return authorization.ErrConflict
			}
			row = model.InstanceSetting{GroupKey: groupKey}
		}
		if value != nil {
			row.Value = value
		}
		switch {
		case clearSecrets:
			row.EncryptedSecrets = ""
		case secrets != nil:
			raw, err := json.Marshal(secrets)
			if err != nil {
				return err
			}
			encrypted, err := s.box.EncryptField(raw, settingSecretsIdentity(groupKey))
			if err != nil {
				return err
			}
			row.EncryptedSecrets = encrypted
		}
		if exists {
			// An emptied secret column must become SQL NULL; the format CHECK
			// rejects a bare empty string on UPDATE.
			secretsColumn := any(row.EncryptedSecrets)
			if row.EncryptedSecrets == "" {
				secretsColumn = nil
			}
			updated := tx.Model(&model.InstanceSetting{}).Where("group_key = ? AND revision = ?", groupKey, row.Revision).Updates(map[string]any{"value": row.Value, "encrypted_secrets": secretsColumn, "revision": gorm.Expr("revision + 1")})
			if updated.Error != nil {
				return conflicting(updated.Error)
			}
			if updated.RowsAffected != 1 {
				return authorization.ErrConflict
			}
		} else if err := tx.Create(&row).Error; err != nil {
			return conflicting(err)
		}
		if err := tx.First(&row, "group_key = ?", groupKey).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.setting.update", "instance_setting", groupKey, nil, nil, map[string]any{"group_key": groupKey, "revision": row.Revision}); err != nil {
			return err
		}
		result = settingView(row)
		return nil
	})
	return result, err
}

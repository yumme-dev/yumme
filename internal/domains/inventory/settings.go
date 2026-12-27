package inventory

import (
	"context"
	"strconv"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func ReadSetting(tx *gorm.DB) (SettingView, error) {
	policy, err := store.ReadInstancePolicy(tx)
	if err != nil {
		return SettingView{}, err
	}
	return SettingView{
		AuditRetentionDays:  policy.AuditRetentionDays,
		OAuthEnabled:        policy.OAuthEnabled,
		OAuthOfflineMaxDays: policy.OAuthOfflineMaxDays,
		Revision:            policy.Revision,
		UpdatedAt:           policy.UpdatedAt,
	}, nil
}

func (s *Service) GetSetting(ctx context.Context, p authorization.Principal) (SettingView, error) {
	var result SettingView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var err error
		result, err = ReadSetting(tx)
		return err
	})
	return result, err
}

func (s *Service) UpdateSetting(ctx context.Context, p authorization.Principal, input SettingInput, expectedRevision int64) (SettingView, error) {
	days := input.AuditRetentionDays
	if input.OAuthEnabled == nil || input.OAuthOfflineMaxDays < 1 || input.OAuthOfflineMaxDays > store.MaxOAuthOfflineDays || expectedRevision < 0 || days < 1 || days > store.MaxAuditRetentionDays {
		return SettingView{}, authorization.ErrInvalid
	}
	values := map[string]string{
		model.SettingKeyAuditRetentionDays:  strconv.FormatInt(int64(days), 10),
		model.SettingKeyOAuthEnabled:        strconv.FormatBool(*input.OAuthEnabled),
		model.SettingKeyOAuthOfflineMaxDays: strconv.FormatInt(int64(input.OAuthOfflineMaxDays), 10),
	}
	var result SettingView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Lock existing INSTANCE rows in deterministic key order so concurrent editors
		// cannot deadlock or overwrite each other across PostgreSQL and MySQL.
		var existing []model.Setting
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("scope_type = ? AND scope_id = 0 AND setting_key IN ?", model.SettingScopeInstance, store.InstancePolicyKeys).
			Order("setting_key ASC").
			Find(&existing).Error; err != nil {
			return err
		}
		byKey := make(map[string]model.Setting, len(existing))
		var currentRevision int64
		for _, row := range existing {
			byKey[row.SettingKey] = row
			if row.Revision > currentRevision {
				currentRevision = row.Revision
			}
		}
		if currentRevision != expectedRevision {
			return authorization.ErrConflict
		}
		nextRevision := expectedRevision + 1
		// Keep model-based Updates/Create so store hooks populate updated_by/created_by.
		for _, key := range store.InstancePolicyKeys {
			if row, ok := byKey[key]; ok {
				updated := tx.Model(&model.Setting{}).
					Where("id = ? AND scope_type = ? AND scope_id = 0 AND revision = ?", row.ID, model.SettingScopeInstance, row.Revision).
					Updates(map[string]any{"value": values[key], "revision": nextRevision})
				if updated.Error != nil {
					return updated.Error
				}
				if updated.RowsAffected != 1 {
					return authorization.ErrConflict
				}
			} else {
				if err := tx.Create(&model.Setting{
					ScopeType:  model.SettingScopeInstance,
					ScopeID:    0,
					SettingKey: key,
					Value:      values[key],
					Revision:   nextRevision,
				}).Error; err != nil {
					return conflicting(err)
				}
			}
		}
		var err error
		result, err = ReadSetting(tx)
		if err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.setting.update", "instance_setting", "instance", nil, nil, map[string]any{
			"revision":               result.Revision,
			"audit_retention_days":   result.AuditRetentionDays,
			"oauth_enabled":          result.OAuthEnabled,
			"oauth_offline_max_days": result.OAuthOfflineMaxDays,
		}); err != nil {
			return err
		}
		return nil
	})
	return result, err
}

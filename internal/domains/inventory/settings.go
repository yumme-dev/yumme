package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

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

func settingView(row model.InstanceSetting) SettingView {
	value := row.Value
	if value == nil {
		value = map[string]any{}
	}
	return SettingView{GroupKey: row.GroupKey, Value: value, Revision: row.Revision, UpdatedAt: row.UpdatedAt}
}

// GetSetting returns the retention policy to instance administrators.
// A missing policy has revision zero for the initial write.
func (s *Service) GetSetting(ctx context.Context, p authorization.Principal, groupKey string) (SettingView, error) {
	if groupKey != model.SettingGroupRetention {
		return SettingView{}, authorization.ErrInvalid
	}
	var result SettingView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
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

func (s *Service) UpdateSetting(ctx context.Context, p authorization.Principal, groupKey string, value map[string]any, expectedRevision int64) (SettingView, error) {
	if groupKey != model.SettingGroupRetention || expectedRevision < 0 {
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
		days, ok := value["days"].(float64)
		if !ok || len(value) != 1 || days < 1 || days > 36500 || math.Trunc(days) != days {
			return authorization.ErrInvalid
		}
		row.Value = value
		if exists {
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			updated := tx.Model(&model.InstanceSetting{}).Where("group_key = ? AND revision = ?", groupKey, row.Revision).Updates(map[string]any{"value": string(raw), "revision": gorm.Expr("revision + 1")})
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

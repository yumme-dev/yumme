package inventory

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func registryView(value registryRecord) RegistryView {
	return RegistryView{ID: value.ID, Name: value.Name, URL: value.URL, RepositoryPrefix: value.RepositoryPrefix, Status: value.Status, CredentialConfigured: value.Username != "", Revision: value.Revision, VerifiedAt: value.VerifiedAt}
}
func (s *Service) CreateRegistry(ctx context.Context, p authorization.Principal, input RegistryInput) (RegistryView, error) {
	input, err := validateRegistry(input)
	if err != nil {
		return RegistryView{}, err
	}
	var result RegistryView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		id, err := store.NextID(tx, "registries")
		if err != nil {
			return err
		}
		value := registryRecord{ID: id, Name: input.Name, URL: input.URL, RepositoryPrefix: input.RepositoryPrefix, Username: input.Username, Status: "ACTIVE", Revision: 1}
		// An empty password stays as the zero value so the default:null tag
		// stores SQL NULL for registries without credentials.
		if input.Password != "" {
			encrypted, err := s.box.EncryptField([]byte(input.Password), registryCredentialIdentity(id))
			if err != nil {
				return err
			}
			value.EncryptedPassword = encrypted
		}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "instance.registry.create", "registry", id, nil, nil); err != nil {
			return err
		}
		result = registryView(value)
		return nil
	})
	return result, err
}
func (s *Service) UpdateRegistry(ctx context.Context, p authorization.Principal, id string, input UpdateRegistryInput) (RegistryView, error) {
	if input.ExpectedRevision < 1 || (input.Status != "ACTIVE" && input.Status != "DISABLED") || (input.Username == nil) != (input.Password == nil) {
		return RegistryView{}, authorization.ErrInvalid
	}
	base := RegistryInput{Name: input.Name, URL: input.URL, RepositoryPrefix: input.RepositoryPrefix}
	if input.Password != nil {
		base.Username = *input.Username
		base.Password = *input.Password
	}
	base, err := validateRegistry(base)
	if err != nil {
		return RegistryView{}, err
	}
	var result RegistryView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var value registryRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if value.Revision != input.ExpectedRevision {
			return authorization.ErrConflict
		}
		// Changing the target must never silently send an old password to a
		// new origin: credentials must be replaced explicitly in the same call.
		if input.Password == nil && (base.URL != value.URL || base.RepositoryPrefix != value.RepositoryPrefix) {
			return invalid("修改仓库目标时必须显式替换凭据，不能将旧凭据自动发送到新目标")
		}
		updates := map[string]any{"name": base.Name, "url": base.URL, "repository_prefix": base.RepositoryPrefix, "status": input.Status, "revision": gorm.Expr("revision + 1"), "verified_at": nil, "verified_revision": nil}
		if input.Password != nil {
			// A replacement always overwrites the single password column; the
			// empty string maps back to SQL NULL.
			encrypted := ""
			if base.Password != "" {
				var err error
				encrypted, err = s.box.EncryptField([]byte(base.Password), registryCredentialIdentity(id))
				if err != nil {
					return err
				}
			}
			updates["username"] = base.Username
			updates["encrypted_password"] = encrypted
		}
		updated := tx.Model(&registryRecord{}).Where("id = ? AND revision = ?", id, input.ExpectedRevision).Updates(updates)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := audit.Record(tx, current.UserID, "instance.registry.update", "registry", id, nil, nil); err != nil {
			return err
		}
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return err
		}
		result = registryView(value)
		return nil
	})
	return result, err
}
func (s *Service) GetRegistry(ctx context.Context, p authorization.Principal, id string) (RegistryView, error) {
	var result RegistryView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var value registryRecord
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		result = registryView(value)
		return nil
	})
	return result, err
}
func (s *Service) ListRegistries(ctx context.Context, p authorization.Principal, limit int, cursor string) (RegistryPage, error) {
	result := RegistryPage{Items: make([]RegistryView, 0)}
	scope := "instance-registries:" + p.UserID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		query := tx.Model(&registryRecord{})
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var values []registryRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&values).Error; err != nil {
			return err
		}
		if len(values) > limit {
			result.NextCursor = store.NextCursor(scope, values[limit-1].ID)
			values = values[:limit]
		}
		for _, value := range values {
			result.Items = append(result.Items, registryView(value))
		}
		return nil
	})
	return result, err
}

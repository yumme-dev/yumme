package buildsecret

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const MaxValueBytes = 64 << 10

var namePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,62}$`)

type Service struct {
	db     *gorm.DB
	access *authorization.Access
	box    *security.SecretBox
}

func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox) *Service {
	return &Service{db: db, access: access, box: box}
}

func view(value secretRecord) View {
	return View{ID: value.ID, Name: value.Name, Purpose: value.Purpose, Status: value.Status, Configured: true, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt}
}

func validateValue(value string) error {
	if len(value) < 1 || len(value) > MaxValueBytes || !utf8.ValidString(value) {
		return fmt.Errorf("%w: 密钥需要1～65536字节UTF-8文本", authorization.ErrInvalid)
	}
	return nil
}

func (s *Service) authorized(tx *gorm.DB, p authorization.Principal, space, app string) error {
	_, _, err := s.access.Application(tx, p, space, app, authorization.SecretWrite)
	return err
}

func mapError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return fmt.Errorf("%w: 应用内已存在同名构建密钥", authorization.ErrConflict)
	}
	return err
}

// Create stores one application_build_secrets row. The row id must be known
// before the INSERT because encrypted_value is NOT NULL and its ENC(v1.…)
// envelope AAD binds the id; NextID reserves it so a single INSERT satisfies
// both the NOT NULL constraint and the format CHECK.
func (s *Service) Create(ctx context.Context, p authorization.Principal, space, app string, input CreateInput) (View, error) {
	if !namePattern.MatchString(input.Name) || input.Name != strings.TrimSpace(input.Name) || !utf8.ValidString(input.Purpose) || utf8.RuneCountInString(input.Purpose) > 500 {
		return View{}, authorization.ErrInvalid
	}
	if err := validateValue(input.Value); err != nil {
		return View{}, err
	}
	var result View
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorized(tx, current, space, app); err != nil {
			return err
		}
		id, err := store.NextID(tx, "application_build_secrets")
		if err != nil {
			return err
		}
		encrypted, err := s.box.EncryptField([]byte(input.Value), aad(space, app, id))
		if err != nil {
			return err
		}
		value := secretRecord{ID: id, WorkspaceID: space, ApplicationID: app, Name: input.Name, Purpose: strings.TrimSpace(input.Purpose), EncryptedValue: encrypted, Status: "ACTIVE"}
		if err := tx.Create(&value).Error; err != nil {
			return mapError(err)
		}
		if err := audit.Record(tx, current.UserID, "application.build-secret.create", "build-secret", value.ID, &space, &app); err != nil {
			return err
		}
		result = view(value)
		return nil
	})
	return result, err
}

// Replace re-encrypts the new plaintext and updates encrypted_value in place
// on the single row; the secret stays ACTIVE throughout the swap.
func (s *Service) Replace(ctx context.Context, p authorization.Principal, space, app, id string, input ReplaceInput) (View, error) {
	if err := validateValue(input.Value); err != nil {
		return View{}, err
	}
	var result View
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorized(tx, current, space, app); err != nil {
			return err
		}
		var value secretRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&value, "workspace_id = ? AND application_id = ? AND id = ?", space, app, id).Error; err != nil {
			return mapError(err)
		}
		if value.Status != "ACTIVE" {
			return authorization.ErrConflict
		}
		encrypted, err := s.box.EncryptField([]byte(input.Value), aad(space, app, id))
		if err != nil {
			return err
		}
		if err := tx.Model(&value).Updates(map[string]any{"encrypted_value": encrypted}).Error; err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "application.build-secret.replace", "build-secret", id, &space, &app); err != nil {
			return err
		}
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return err
		}
		result = view(value)
		return nil
	})
	return result, err
}

func (s *Service) Get(ctx context.Context, p authorization.Principal, space, app, id string) (View, error) {
	var result View
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorized(tx, current, space, app); err != nil {
			return err
		}
		var value secretRecord
		if err := tx.First(&value, "workspace_id = ? AND application_id = ? AND id = ?", space, app, id).Error; err != nil {
			return mapError(err)
		}
		result = view(value)
		return nil
	})
	return result, err
}

func (s *Service) List(ctx context.Context, p authorization.Principal, space, app string, limit int, cursor string) (Page, error) {
	result := Page{Items: make([]View, 0)}
	scope := "build-secrets:" + space + ":" + app + ":" + p.UserID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorized(tx, current, space, app); err != nil {
			return err
		}
		query := tx.Model(&secretRecord{}).Where("workspace_id = ? AND application_id = ?", space, app)
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var values []secretRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&values).Error; err != nil {
			return err
		}
		if len(values) > limit {
			result.NextCursor = store.NextCursor(scope, values[limit-1].ID)
			values = values[:limit]
		}
		for _, value := range values {
			result.Items = append(result.Items, view(value))
		}
		return nil
	})
	return result, err
}

// Deactivate disables the secret so new builds can no longer freeze it as
// input; already-frozen builds keep their recorded references. Disabling an
// already disabled secret is idempotent.
func (s *Service) Deactivate(ctx context.Context, p authorization.Principal, space, app, id string) error {
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorized(tx, current, space, app); err != nil {
			return err
		}
		var value secretRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&value, "workspace_id = ? AND application_id = ? AND id = ?", space, app, id).Error; err != nil {
			return mapError(err)
		}
		if value.Status == "DISABLED" {
			return nil
		}
		if err := tx.Model(&value).Update("status", "DISABLED").Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "application.build-secret.deactivate", "build-secret", id, &space, &app)
	})
}

// Materialize decrypts the current encrypted_value for the given refs inside
// the caller's transaction. It is restricted materialization for an already
// authorized build dispatch, not a general user read path: refs must belong
// to (workspace, application). ACTIVE is deliberately not required — disabling
// or rotating a secret after acceptance must not erase an already-started
// build's input. The map is keyed by secret id; names come from the Ref entries.
func (s *Service) Materialize(tx *gorm.DB, ws, app string, refs []Ref) (map[string]string, error) {
	values := make(map[string]string, len(refs))
	for _, ref := range refs {
		if ref.SecretID == "" {
			return nil, authorization.ErrInvalid
		}
		if _, duplicated := values[ref.SecretID]; duplicated {
			return nil, authorization.ErrInvalid
		}
		var value secretRecord
		if err := tx.First(&value, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, ref.SecretID).Error; err != nil {
			return nil, mapError(err)
		}
		if ref.Name != "" && ref.Name != value.Name {
			return nil, authorization.ErrInvalid
		}
		plaintext, err := s.box.DecryptField(value.EncryptedValue, aad(ws, app, value.ID))
		if err != nil {
			return nil, err
		}
		values[value.ID] = string(plaintext)
	}
	return values, nil
}

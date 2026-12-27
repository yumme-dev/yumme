package catalog

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"sigs.k8s.io/yaml"
)

// Service manages the catalog_templates table: idempotent builtin seeding on
// startup, authenticated reads and instance-admin CRUD with optimistic
// revision locking and audit records. Every persisted spec passes
// catalog.ValidateTemplate (including the deployability check), so templates
// listed by this service deploy as-is.
type Service struct {
	db     *gorm.DB
	access *authorization.Access
}

func NewService(db *gorm.DB, access *authorization.Access) *Service {
	return &Service{db: db, access: access}
}

// mapError folds driver-level outcomes into the shared authorization errors:
// missing rows become ErrNotFound and unique-slug violations become
// ErrConflict for the optimistic UI flow.
func mapError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return fmt.Errorf("%w: 模板 ID 已存在", authorization.ErrConflict)
	}
	return err
}

// SeedBuiltins inserts all built-in templates in their stable display order.
// The insert conflicts on slug only, so seeding is idempotent: a repeat call
// after operator edits, disabling or resets never overwrites the stored row.
// Startup seeding is a machine write without an actor; audit columns stay
// NULL for the seeded rows.
func (s *Service) SeedBuiltins(ctx context.Context) error {
	builtins := catalog.Builtins()
	records := make([]templateRecord, 0, len(builtins))
	for i, builtin := range builtins {
		spec, err := catalog.MarshalSpecJSON(builtin)
		if err != nil {
			return err
		}
		records = append(records, templateRecord{
			Slug: builtin.ID, Source: SourceBuiltin, Category: builtin.Category,
			Enabled:   true,
			SortOrder: int32((i + 1) * 10), Spec: spec, Revision: 1,
		})
	}
	if len(records) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "slug"}}, DoNothing: true}).Create(&records).Error
}

// ParseSpecText converts a declarative template spec (YAML or JSON) into the
// validated template plus its canonical compact JSON encoding. Oversized or
// empty input and structurally invalid or undeployable specs are rejected.
func ParseSpecText(raw string) (catalog.Template, []byte, error) {
	if len(raw) == 0 || len(raw) > MaxSpecTextBytes {
		return catalog.Template{}, nil, fmt.Errorf("%w: 模板声明必须为1～%d字节的 YAML 或 JSON 文本", authorization.ErrInvalid, MaxSpecTextBytes)
	}
	jsonBytes, err := yaml.YAMLToJSON([]byte(raw))
	if err != nil {
		return catalog.Template{}, nil, fmt.Errorf("%w: 模板声明解析失败: %v", authorization.ErrInvalid, err)
	}
	template, err := catalog.UnmarshalSpecJSON(jsonBytes)
	if err != nil {
		return catalog.Template{}, nil, fmt.Errorf("%w: %v", authorization.ErrInvalid, err)
	}
	canonical, err := catalog.MarshalSpecJSON(template)
	if err != nil {
		return catalog.Template{}, nil, err
	}
	return template, canonical, nil
}

// validCategory reports whether category is a list filter the API accepts.
func validCategory(category string) bool {
	switch category {
	case "", catalog.CategoryDatabase, catalog.CategoryMQ, catalog.CategoryStorage, catalog.CategoryApp:
		return true
	}
	return false
}

// List returns the catalog entries ordered by sort_order then id. Category is
// an optional filter; non-admin principals always see only enabled entries
// (includeDisabled is ignored for them).
func (s *Service) List(ctx context.Context, p authorization.Principal, category string, includeDisabled bool) ([]Entry, error) {
	if !validCategory(category) {
		return nil, fmt.Errorf("%w: 分类只支持 DATABASE、MQ、STORAGE 或 APP", authorization.ErrInvalid)
	}
	var result []Entry
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if !current.HasAnyScope(authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopePlatformRead) {
			return authorization.ScopeDeniedError{Required: authscope.ScopeAppRead}
		}
		query := tx.Model(&templateRecord{})
		if category != "" {
			query = query.Where("category = ?", category)
		}
		if !current.InstanceAdmin || !current.HasScope(authscope.ScopePlatformRead) || !includeDisabled {
			query = query.Where("enabled = ?", true)
		}
		var records []templateRecord
		if err := query.Order("sort_order ASC, id ASC").Find(&records).Error; err != nil {
			return err
		}
		result = make([]Entry, 0, len(records))
		for _, record := range records {
			item, err := entry(record)
			if err != nil {
				return err
			}
			result = append(result, item)
		}
		return nil
	})
	return result, err
}

// Get returns one entry by slug. Disabled entries stay hidden from
// non-admin principals exactly like the list filter.
func (s *Service) Get(ctx context.Context, p authorization.Principal, slug string) (Entry, error) {
	var result Entry
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if !current.HasAnyScope(authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopePlatformRead) {
			return authorization.ScopeDeniedError{Required: authscope.ScopeAppRead}
		}
		var record templateRecord
		if err := tx.First(&record, "slug = ?", slug).Error; err != nil {
			return mapError(err)
		}
		if !record.Enabled && (!current.InstanceAdmin || !current.HasScope(authscope.ScopePlatformRead)) {
			return authorization.ErrNotFound
		}
		item, err := entry(record)
		if err != nil {
			return err
		}
		result = item
		return nil
	})
	return result, err
}

// Lookup resolves one entry by slug without authentication or enabled
// filtering: rendering the connection card of an already-deployed application
// must keep working after its template is later disabled. Returns found=false
// for unknown slugs.
func (s *Service) Lookup(ctx context.Context, slug string) (Entry, bool, error) {
	var record templateRecord
	if err := s.db.WithContext(ctx).First(&record, "slug = ?", slug).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Entry{}, false, nil
		}
		return Entry{}, false, err
	}
	item, err := entry(record)
	if err != nil {
		return Entry{}, false, err
	}
	return item, true, nil
}

// actorID converts a numeric principal UserID string into a nullable BIGINT
// pointer for created_by / updated_by audit columns.
func actorID(userID string) *int64 {
	if userID == "" {
		return nil
	}
	v, err := strconv.ParseInt(userID, 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// Create inserts one custom template row from a validated declarative spec.
// sortOrder falls back to 100; duplicate slugs conflict.
func (s *Service) Create(ctx context.Context, p authorization.Principal, specText string, enabled bool, sortOrder int32) (Entry, error) {
	if sortOrder <= 0 {
		sortOrder = 100
	}
	template, canonical, err := ParseSpecText(specText)
	if err != nil {
		return Entry{}, err
	}
	var result Entry
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		actor := actorID(current.UserID)
		record := templateRecord{
			Slug: template.ID, Source: SourceCustom, Category: template.Category,
			Enabled:   enabled,
			SortOrder: sortOrder, Spec: canonical, Revision: 1,
			CreatedBy: actor, UpdatedBy: actor,
		}
		if err := tx.Create(&record).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "catalog.template.create", "catalog_template", record.Slug, nil, nil, nil); err != nil {
			return err
		}
		item, err := entry(record)
		if err != nil {
			return err
		}
		result = item
		return nil
	})
	return result, err
}

// Update replaces the display fields and declarative spec of one row under an
// optimistic revision lock. The template ID inside the spec must equal the
// row slug: slugs are immutable after creation and referenced by deployed
// applications.
func (s *Service) Update(ctx context.Context, p authorization.Principal, slug, specText string, sortOrder int32, expectedRevision int64) (Entry, error) {
	if expectedRevision < 1 {
		return Entry{}, fmt.Errorf("%w: expectedRevision 必须 >= 1", authorization.ErrInvalid)
	}
	template, canonical, err := ParseSpecText(specText)
	if err != nil {
		return Entry{}, err
	}
	if template.ID != slug {
		return Entry{}, fmt.Errorf("%w: 模板 ID %q 与目标 %q 不一致，模板 ID 创建后不可修改", authorization.ErrInvalid, template.ID, slug)
	}
	var result Entry
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		record, err := lockRow(tx, slug)
		if err != nil {
			return err
		}
		if record.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		updates := map[string]any{
			"category": template.Category,
			"spec":     canonical, "revision": record.Revision + 1, "updated_by": actorID(current.UserID),
		}
		if sortOrder > 0 {
			updates["sort_order"] = sortOrder
		}
		if err := tx.Model(record).Updates(updates).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "catalog.template.update", "catalog_template", record.Slug, nil, nil, nil); err != nil {
			return err
		}
		return reloadEntry(tx, slug, &result)
	})
	return result, err
}

// SetEnabled toggles one row under an optimistic revision lock so disabling a
// template immediately hides it from new deploys without touching deployed
// applications.
func (s *Service) SetEnabled(ctx context.Context, p authorization.Principal, slug string, enabled bool, expectedRevision int64) (Entry, error) {
	if expectedRevision < 1 {
		return Entry{}, fmt.Errorf("%w: expectedRevision 必须 >= 1", authorization.ErrInvalid)
	}
	var result Entry
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		record, err := lockRow(tx, slug)
		if err != nil {
			return err
		}
		if record.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		action := "catalog.template.disable"
		if enabled {
			action = "catalog.template.enable"
		}
		if err := tx.Model(record).Updates(map[string]any{"enabled": enabled, "revision": record.Revision + 1, "updated_by": actorID(current.UserID)}).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, action, "catalog_template", record.Slug, nil, nil, nil); err != nil {
			return err
		}
		return reloadEntry(tx, slug, &result)
	})
	return result, err
}

// Delete removes one custom template row under an optimistic revision lock.
// Built-in templates are registry-backed and can only be disabled or reset,
// never deleted.
func (s *Service) Delete(ctx context.Context, p authorization.Principal, slug string, expectedRevision int64) error {
	if expectedRevision < 1 {
		return fmt.Errorf("%w: expectedRevision 必须 >= 1", authorization.ErrInvalid)
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		record, err := lockRow(tx, slug)
		if err != nil {
			return err
		}
		if record.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		if record.Source == SourceBuiltin {
			return fmt.Errorf("%w: 内置模板不可删除，请停用或重置", authorization.ErrInvalid)
		}
		var used int64
		if err := tx.Table("applications").Where("template_slug = ? AND status <> 'DELETED'", slug).Count(&used).Error; err != nil {
			return err
		}
		if used > 0 {
			return fmt.Errorf("%w: 模板仍被应用引用", authorization.ErrConflict)
		}
		if err := tx.Delete(record).Error; err != nil {
			return mapError(err)
		}
		return audit.RecordWithMetadata(tx, current.UserID, "catalog.template.delete", "catalog_template", record.Slug, nil, nil, nil)
	})
}

// ResetBuiltin restores one built-in template to its canonical registry
// definition: original category, name, summary and spec, re-enabled, with the
// revision bumped so concurrent editors conflict cleanly.
func (s *Service) ResetBuiltin(ctx context.Context, p authorization.Principal, slug string) (Entry, error) {
	builtin, ok := catalog.BuiltinByID(slug)
	if !ok {
		return Entry{}, authorization.ErrNotFound
	}
	canonical, err := catalog.MarshalSpecJSON(builtin)
	if err != nil {
		return Entry{}, err
	}
	var result Entry
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		record, err := lockRow(tx, slug)
		if errors.Is(err, authorization.ErrNotFound) {
			// The registry entry exists but no row was seeded yet (e.g. the
			// seed transaction raced with this reset): insert it canonically.
			actor := actorID(current.UserID)
			record = &templateRecord{
				Slug: slug, Source: SourceBuiltin, Category: builtin.Category,
				Enabled:   true,
				SortOrder: 100, Spec: canonical, Revision: 1,
				CreatedBy: actor, UpdatedBy: actor,
			}
			if err := tx.Create(record).Error; err != nil {
				return mapError(err)
			}
			if err := audit.RecordWithMetadata(tx, current.UserID, "catalog.template.reset", "catalog_template", slug, nil, nil, nil); err != nil {
				return err
			}
			return reloadEntry(tx, slug, &result)
		}
		if err != nil {
			return err
		}
		updates := map[string]any{
			"category": builtin.Category,
			"spec":     canonical, "enabled": true, "revision": record.Revision + 1, "updated_by": actorID(current.UserID),
		}
		if err := tx.Model(record).Updates(updates).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "catalog.template.reset", "catalog_template", slug, nil, nil, nil); err != nil {
			return err
		}
		return reloadEntry(tx, slug, &result)
	})
	return result, err
}

// lockRow fetches one row FOR UPDATE inside the caller's transaction so the
// revision check and the following write serialize against concurrent editors.
func lockRow(tx *gorm.DB, slug string) (*templateRecord, error) {
	var record templateRecord
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&record, "slug = ?", slug).Error; err != nil {
		return nil, mapError(err)
	}
	return &record, nil
}

// reloadEntry re-reads a just-written row (returning defaults and GORM-managed
// timestamps included) and projects it onto the public entry view.
func reloadEntry(tx *gorm.DB, slug string, result *Entry) error {
	var record templateRecord
	if err := tx.First(&record, "slug = ?", slug).Error; err != nil {
		return mapError(err)
	}
	item, err := entry(record)
	if err != nil {
		return err
	}
	*result = item
	return nil
}

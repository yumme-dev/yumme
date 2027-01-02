// Package application 实现应用业务边界；应用不能覆盖平台集群、仓库与架构。
package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 统一命名规范（internal/lib/naming）：应用名与空间名同一规范。
var namePattern = regexp.MustCompile(`^[a-z](-?[a-z0-9])*$`)

// RuntimeGuard 是部署域导出的运行事实接口（消费方声明）：归档边界用它校验
// 应用已停止且无在途部署，应用域不直查运行状态表。
type RuntimeGuard interface {
	StoppedForArchive(tx *gorm.DB, workspaceID, applicationID string) (bool, error)
	CleanupPlacements(tx *gorm.DB, workspaceID, applicationID string) (map[string]string, error)
}

type BuildHistory interface {
	CleanupBuildClusters(tx *gorm.DB, workspaceID, applicationID string) ([]string, error)
}

// ConfigCloner copies a source deployment's latest runtime config revision
// into a newly created deployment inside the caller's transaction.
type ConfigCloner interface {
	CloneLatestToDeployment(tx *gorm.DB, workspaceID, applicationID, envID, fromDeployment, toDeployment, actorID string) (int64, error)
}

type Service struct {
	DB       *gorm.DB
	Access   *authorization.Access
	Runtimes RuntimeGuard
	Builds   BuildHistory
	Configs  ConfigCloner
	// SharedVariableCleanup removes the deleted application's entries from
	// shared-variable consumer allowlists inside the deletion transaction
	// (wired by the server assembly).
	SharedVariableCleanup interface {
		RemoveApplicationAuthorizationsInTx(tx *gorm.DB, workspaceID, applicationID string) error
	}
}

func NewService(db *gorm.DB, access *authorization.Access, runtimes RuntimeGuard, builds BuildHistory) *Service {
	return &Service{DB: db, Access: access, Runtimes: runtimes, Builds: builds}
}

// WithConfigCloner attaches the runtimeconfig service used to clone config
// revisions when creating new deployment slots.
func (s *Service) WithConfigCloner(c ConfigCloner) *Service {
	s.Configs = c
	return s
}

func normalizeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len(name) > naming.NameMaxLen || !namePattern.MatchString(name) {
		return "", fmt.Errorf("%w: 应用名称为小写字母开头、最长30位的小写字母数字中划线（无连续--、不以-结尾）", authorization.ErrInvalid)
	}
	return name, nil
}

// normalizeDeployMode validates the requested deployment mode and template
// pairing: empty mode defaults to SOURCE; only TEMPLATE applications may
// reference a catalog template, and that template must exist.
func normalizeDeployMode(mode, templateID string) (string, error) {
	switch mode = strings.TrimSpace(mode); mode {
	case "", model.DeployModeSource:
		if templateID != "" {
			return "", fmt.Errorf("%w: 仅模板部署可以指定模板", authorization.ErrInvalid)
		}
		return model.DeployModeSource, nil
	case model.DeployModeImage:
		if templateID != "" {
			return "", fmt.Errorf("%w: 仅模板部署可以指定模板", authorization.ErrInvalid)
		}
		return model.DeployModeImage, nil
	case model.DeployModeTemplate:
		if templateID == "" {
			return "", fmt.Errorf("%w: 模板部署必须指定模板", authorization.ErrInvalid)
		}
		return model.DeployModeTemplate, nil
	default:
		return "", fmt.Errorf("%w: 部署方式必须为SOURCE、IMAGE或TEMPLATE", authorization.ErrInvalid)
	}
}
func (s *Service) view(value model.Application, role string, p authorization.Principal) View {
	return View{ID: value.ID, WorkspaceID: value.WorkspaceID, Name: value.Name, Description: value.Description, Status: value.Status, DeployMode: value.DeployMode, TemplateID: value.TemplateID, Revision: value.Revision, Capabilities: s.Access.Policy.Capabilities(role, p, value.ID), CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt}
}

// ErrNameExists wraps ErrConflict so callers checking errors.Is(err, authorization.ErrConflict)
// keep working while transport handlers can map duplicate application names to CodeAlreadyExists.
var ErrNameExists = fmt.Errorf("%w: 当前空间已有同名应用", authorization.ErrConflict)

func conflict(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return ErrNameExists
	}
	return err
}

func (s *Service) List(ctx context.Context, p authorization.Principal, workspaceID string, limit int, cursor string) (Page, error) {
	result := Page{Items: make([]View, 0)}
	scope := "applications:" + workspaceID + ":" + p.UserID + ":" + p.TokenID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if !current.HasScope(authscope.ScopeAppRead) {
			return authorization.ScopeDeniedError{Required: authscope.ScopeAppRead}
		}
		query, err := s.Access.ApplicationQuery(tx, current, workspaceID)
		if err != nil {
			return err
		}
		if after != "" {
			query = query.Where("applications.id > ?", after)
		}
		var values []model.Application
		if err := query.Order("applications.id ASC").Limit(limit + 1).Find(&values).Error; err != nil {
			return err
		}
		if len(values) > limit {
			result.NextCursor = store.NextCursor(scope, values[limit-1].ID)
			values = values[:limit]
		}
		for _, value := range values {
			_, role, err := s.Access.Application(tx, current, workspaceID, value.ID, authorization.ApplicationRead)
			if err != nil {
				return err
			}
			result.Items = append(result.Items, s.view(value, role, current))
		}
		views := make([]*View, len(result.Items))
		for i := range result.Items {
			views[i] = &result.Items[i]
		}
		return loadDefaultAddresses(tx, views...)
	})
	return result, err
}

// Get 按不可变资源 ID 或唯一应用名（name）定位应用：URL 等面向用户的场景用
// 应用名（与空间名同一命名规范、创建后不可修改），内部引用与 CLI 用 ID；
// 两者都提供时以 ID 为准。授权检查始终按资源 ID 执行。
func (s *Service) Get(ctx context.Context, p authorization.Principal, workspaceID, id, name string) (View, error) {
	if (id == "") == (name == "") {
		return View{}, fmt.Errorf("%w: 应用 ID 与应用名必须二选一", authorization.ErrInvalid)
	}
	var result View
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		locator := id
		if id == "" {
			var value model.Application
			if err := tx.First(&value, "workspace_id = ? AND name = ? AND status = ?", workspaceID, name, model.ResourceActive).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return authorization.ErrNotFound
				}
				return err
			}
			locator = value.ID
		}
		value, role, err := s.Access.Application(tx, current, workspaceID, locator, authorization.ApplicationRead)
		if err != nil {
			return err
		}
		result = s.view(value, role, current)
		return loadDefaultAddresses(tx, &result)
	})
	return result, err
}

func (s *Service) Create(ctx context.Context, p authorization.Principal, workspaceID string, input CreateInput) (View, error) {
	name, err := normalizeName(input.Name)
	if err != nil {
		return View{}, err
	}
	deployMode, err := normalizeDeployMode(input.DeployMode, strings.TrimSpace(input.TemplateID))
	if err != nil {
		return View{}, err
	}
	templateID := strings.TrimSpace(input.TemplateID)
	if !store.ValidIdempotencyKey(input.IdempotencyKey) {
		return View{}, fmt.Errorf("%w: 必须提供1～128字节的幂等键", authorization.ErrInvalid)
	}
	payload, _ := json.Marshal(struct {
		Name       string `json:"name"`
		DeployMode string `json:"deployMode"`
		TemplateID string `json:"templateId,omitempty"`
	}{name, deployMode, templateID})
	hash := sha256.Sum256(payload)
	fingerprint := hex.EncodeToString(hash[:])
	var result View
	err = s.Access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.Access.RequireWorkspaceAdminScope(tx, current, workspaceID, authscope.ScopeAppManage); err != nil {
			return err
		}
		// 锁同一空间保证并发首次插入幂等键无需跨事务占位，未来再按测量细化粒度。
		var workspace model.Workspace
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&workspace, "id = ?", workspaceID).Error; err != nil {
			return err
		}
		const action = "application.create"
		// Idempotency keys are owned by the shared store helpers: lookup and
		// record enforce the 24h TTL and delete expired rows in-transaction so
		// a key can be reused after its TTL without waiting for the prune job.
		storedResultID, hit, err := store.LookupIdempotencyKey(tx, workspaceID, current.UserID, action, input.IdempotencyKey, fingerprint)
		if err != nil {
			if errors.Is(err, store.ErrIdempotencyConflict) {
				return fmt.Errorf("%w: 相同幂等键对应不同创建请求", authorization.ErrConflict)
			}
			return err
		}
		if hit {
			var value model.Application
			if err := tx.First(&value, "workspace_id = ? AND id = ?", workspaceID, storedResultID).Error; err != nil {
				return err
			}
			role, err := s.Access.WorkspaceRole(tx, current, workspaceID)
			if err != nil {
				return err
			}
			result = s.view(value, role, current)
			result.WorkspaceSlug = workspace.Slug
			return loadDefaultAddresses(tx, &result)
		}
		if templateID != "" {
			var slug string
			err := tx.Table("catalog_templates").Clauses(clause.Locking{Strength: "SHARE"}).Select("slug").Where("slug = ? AND enabled", templateID).Take(&slug).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: 模板不存在或已停用", authorization.ErrInvalid)
			}
			if err != nil {
				return err
			}
		}
		value := model.Application{WorkspaceID: workspaceID, Name: name, Status: model.ResourceActive, DeployMode: deployMode, TemplateID: templateID, Revision: 1}
		if err := tx.Create(&value).Error; err != nil {
			return conflict(err)
		}
		// Automatically bind the application to the default deployment
		// environment when one has already been configured.
		defaultEnv, envFound, err := inventory.ResolveEnvironment(tx, "")
		if err != nil {
			return err
		}
		if envFound && defaultEnv.DefaultClusterID != "" {
			binding := appEnvironmentRecord{
				WorkspaceID:   workspaceID,
				ApplicationID: value.ID,
				EnvironmentID: defaultEnv.ID,
				Status:        AppEnvironmentActive,
			}
			if err := tx.Create(&binding).Error; err != nil {
				return err
			}
			if _, err := ensureDefaultDeployment(tx, workspaceID, value.ID, defaultEnv.ID, defaultEnv.DefaultClusterID, current.UserID); err != nil {
				return err
			}
		}
		if err := store.RecordIdempotencyKey(tx, workspaceID, current.UserID, action, input.IdempotencyKey, fingerprint, value.ID, store.DefaultIdempotencyTTL); err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, action, "application", value.ID, &workspaceID, &value.ID); err != nil {
			return err
		}
		role, err := s.Access.WorkspaceRole(tx, current, workspaceID)
		if err != nil {
			return err
		}
		result = s.view(value, role, current)
		result.WorkspaceSlug = workspace.Slug
		return loadDefaultAddresses(tx, &result)
	})
	return result, err
}

func (s *Service) Update(ctx context.Context, p authorization.Principal, workspaceID, id string, input UpdateInput) (View, error) {
	// 应用名创建后不可修改（与空间名同一约束）：应用名派生默认地址与访问
	// URL，改名造成地址漂移；Update 只接受说明变更。空名称视为"未提供，
	// 保持现状"，只改说明的客户端不必回传现有名称。
	description := strings.TrimSpace(input.Description)
	if input.ExpectedRevision < 1 || !utf8.ValidString(description) || utf8.RuneCountInString(description) > 2000 {
		return View{}, authorization.ErrInvalid
	}
	var result View
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		value, role, err := s.Access.Application(tx, current, workspaceID, id, authorization.ConfigWrite)
		if err != nil {
			return err
		}
		if name := strings.TrimSpace(input.Name); name != "" && name != value.Name {
			return fmt.Errorf("%w: 应用名创建后不可修改", authorization.ErrInvalid)
		}
		updated := tx.Model(&model.Application{}).Where("workspace_id = ? AND id = ? AND revision = ? AND status = ?", workspaceID, id, input.ExpectedRevision, model.ResourceActive).Updates(map[string]any{"description": description, "revision": gorm.Expr("revision + 1")})
		if updated.Error != nil {
			return conflict(updated.Error)
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := audit.Record(tx, current.UserID, "application.update", "application", id, &workspaceID, &id); err != nil {
			return err
		}
		if err := tx.First(&value, "workspace_id = ? AND id = ?", workspaceID, id).Error; err != nil {
			return err
		}
		result = s.view(value, role, current)
		return loadDefaultAddresses(tx, &result)
	})
	return result, err
}

func (s *Service) Archive(ctx context.Context, p authorization.Principal, workspaceID, id string, expectedRevision int64) error {
	if expectedRevision < 1 {
		return authorization.ErrInvalid
	}
	return s.Access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.Access.RequireWorkspaceAdminScope(tx, current, workspaceID, authscope.ScopeAppManage); err != nil {
			return err
		}
		if _, _, err := s.Access.Application(tx, current, workspaceID, id, authorization.ApplicationWrite); err != nil {
			return err
		}
		// 先锁应用行再读运行事实：与部署受理（部署域 lockApplication 同行锁）
		// 串行化，保证运行检查与归档 CAS 之间不会插入新的部署操作。
		var appRow model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&appRow, "workspace_id = ? AND id = ? AND status = ?", workspaceID, id, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrConflict
			}
			return err
		}
		// 归档前置运行校验（经部署域显式接口，不直查运行状态表）：仍在运行
		// 或有在途部署时拒绝——归档后停止接口因活跃状态校验拒绝，工作负载
		// 将失控运行。
		var pending int64
		if err := tx.Model(&cleanupJob{}).Where("application_id = ? AND deployment_id IS NOT NULL", id).Count(&pending).Error; err != nil {
			return err
		}
		if pending > 0 {
			return fmt.Errorf("%w: 部署清理尚未完成", authorization.ErrConflict)
		}
		if err := checkDatabaseTasks(tx, id, ""); err != nil {
			return err
		}
		if err := checkBackupRecords(tx, id, ""); err != nil {
			return err
		}
		stopped, err := s.Runtimes.StoppedForArchive(tx, workspaceID, id)
		if err != nil {
			return err
		}
		if !stopped {
			return fmt.Errorf("%w: 应用仍在运行或有在途部署，停止后才能归档", authorization.ErrConflict)
		}
		updated := tx.Model(&model.Application{}).Where("workspace_id = ? AND id = ? AND revision = ? AND status = ?", workspaceID, id, expectedRevision, model.ResourceActive).Updates(map[string]any{"status": model.ResourceArchived, "revision": gorm.Expr("revision + 1")})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		return audit.Record(tx, current.UserID, "application.archive", "application", id, &workspaceID, &id)
	})
}

func loadDefaultAddresses(tx *gorm.DB, views ...*View) error {
	if len(views) == 0 {
		return nil
	}
	ids := make([]string, 0, len(views))
	byID := make(map[string]*View, len(views))
	for _, v := range views {
		ids = append(ids, v.ID)
		byID[v.ID] = v
	}
	var rows []struct{ ApplicationID, AddressSuffix, DefaultDomain, EnvironmentSlug string }
	if err := tx.Table("application_deployments d").
		Select("d.application_id,d.address_suffix,COALESCE(s.default_domain, '') AS default_domain,e.slug AS environment_slug").
		Joins("JOIN environments e ON e.id=d.environment_id AND e.is_default").
		Joins("LEFT JOIN application_runtime_states s ON s.deployment_id=d.id").
		Where("d.application_id IN ? AND d.slug = ?", ids, naming.DefaultDeploymentSlug).Find(&rows).Error; err != nil {
		return err
	}
	for _, r := range rows {
		v := byID[r.ApplicationID]
		v.AddressSuffix = r.AddressSuffix
		v.DefaultDomain = r.DefaultDomain
		v.EnvironmentSlug = r.EnvironmentSlug
	}
	return nil
}

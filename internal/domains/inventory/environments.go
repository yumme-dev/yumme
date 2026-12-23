package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultEnvName             = "生产环境"
	defaultEnvSortOrder        = int32(10)
	defaultCustomEnvSortOrder  = int32(100)
	defaultResourceCPUMillis   = int64(250)
	defaultResourceMemoryMiB   = int64(256)
	defaultLimitCPUMillis      = int64(2000)
	defaultLimitMemoryMiB      = int64(2048)
	environmentNameMaxRunes    = 64
	environmentDescMaxRunes    = 2000
	defaultEnvironmentSentinel = "0"
)

// environmentBackfillTables lists the 8 runtime/backup tables whose
// environment_id defaults to 0 before the default environment row exists.
var environmentBackfillTables = []string{
	"runtime_config_revisions",
	"application_releases",
	"application_domain_claims",
	"deployment_operations",
	"application_runtime_states",
	"database_backup_policies",
	"database_backups",
	"database_restores",
}

func validateEnvironmentName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > environmentNameMaxRunes {
		return "", invalid("环境名称需要1～64字符")
	}
	return name, nil
}

func validateEnvironmentDescription(description string) (string, error) {
	description = strings.TrimSpace(description)
	if !utf8.ValidString(description) || utf8.RuneCountInString(description) > environmentDescMaxRunes {
		return "", invalid("环境说明最长2000字符")
	}
	return description, nil
}

func environmentView(row environmentRecord, clusterNodeName string) EnvironmentView {
	buildNodeID := ""
	if row.BuildNodeID != nil {
		buildNodeID = *row.BuildNodeID
	}
	return EnvironmentView{
		ID:                  row.ID,
		Slug:                row.Slug,
		Name:                row.Name,
		Description:         row.Description,
		ClusterNodeID:       row.ClusterNodeID,
		ClusterNodeName:     clusterNodeName,
		BuildNodeID:         buildNodeID,
		RegistryID:          row.RegistryID,
		RepositoryPrefix:    row.RepositoryPrefix,
		BaseDomain:          row.BaseDomain,
		ResourceDefault:     Resources{CPUMillis: row.ResourceDefaultCPUMillis, MemoryMiB: row.ResourceDefaultMemoryMiB},
		ResourceLimits:      Resources{CPUMillis: row.ResourceLimitCPUMillis, MemoryMiB: row.ResourceLimitMemoryMiB},
		AutoRecoveryEnabled: row.AutoRecoveryEnabled,
		SortOrder:           row.SortOrder,
		IsDefault:           row.IsDefault,
		Revision:            row.Revision,
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

func loadClusterNodeName(tx *gorm.DB, nodeID string) (string, error) {
	if !store.ValidID(nodeID) {
		return "", nil
	}
	var node struct {
		Name string `gorm:"column:name"`
	}
	err := tx.Table("execution_nodes").Select("name").Where("id = ?", nodeID).Take(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return node.Name, nil
}

func loadEnvironmentView(tx *gorm.DB, row environmentRecord) (EnvironmentView, error) {
	clusterName, err := loadClusterNodeName(tx, row.ClusterNodeID)
	if err != nil {
		return EnvironmentView{}, err
	}
	return environmentView(row, clusterName), nil
}

func lookupEnvironmentByIDOrSlug(tx *gorm.DB, idOrSlug string, forUpdate bool) (environmentRecord, error) {
	var row environmentRecord
	query := tx
	if forUpdate {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if store.ValidID(idOrSlug) {
		if err := query.First(&row, "id = ?", idOrSlug).Error; err != nil {
			return environmentRecord{}, missing(err)
		}
		return row, nil
	}
	if err := query.First(&row, "slug = ?", idOrSlug).Error; err != nil {
		return environmentRecord{}, missing(err)
	}
	return row, nil
}

// ResolveEnvironment looks up an environment inside the caller's transaction.
// When envIDOrSlug is non-empty, it matches by numeric ID (if valid) or slug
// and returns authorization.ErrNotFound if absent. When envIDOrSlug is empty,
// it resolves the current default environment (is_default = TRUE); if no
// environment row exists yet, it returns the synthetic default sentinel
// (ID = "0", Slug = "prod") with found = false.
func ResolveEnvironment(tx *gorm.DB, envIDOrSlug string) (EnvironmentView, bool, error) {
	idOrSlug := strings.TrimSpace(envIDOrSlug)
	if idOrSlug != "" {
		row, err := lookupEnvironmentByIDOrSlug(tx, idOrSlug, false)
		if err != nil {
			return EnvironmentView{}, false, err
		}
		view, err := loadEnvironmentView(tx, row)
		if err != nil {
			return EnvironmentView{}, false, err
		}
		return view, true, nil
	}
	var row environmentRecord
	err := tx.First(&row, "is_default = ?", true).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return EnvironmentView{
			ID:        defaultEnvironmentSentinel,
			Slug:      naming.DefaultEnvironmentSlug,
			Name:      defaultEnvName,
			IsDefault: true,
		}, false, nil
	}
	if err != nil {
		return EnvironmentView{}, false, err
	}
	view, err := loadEnvironmentView(tx, row)
	if err != nil {
		return EnvironmentView{}, false, err
	}
	return view, true, nil
}

// DefaultDomainForEnv computes the application's default HTTP domain in env.
// The default environment (or slug "prod") keeps the historical
// <app>-<suffix>.<baseDomain> format; non-default environments include the
// environment slug: <app>-<envSlug>-<suffix>.<baseDomain>.
func DefaultDomainForEnv(appName, addressSuffix string, env EnvironmentView) string {
	if env.BaseDomain == "" || appName == "" || addressSuffix == "" {
		return ""
	}
	if env.IsDefault || env.Slug == "" || env.Slug == naming.DefaultEnvironmentSlug {
		return appName + "-" + addressSuffix + "." + env.BaseDomain
	}
	return appName + "-" + env.Slug + "-" + addressSuffix + "." + env.BaseDomain
}

// backfillDefaultEnvironment attaches any pre-policy rows carrying the
// environment_id = 0 sentinel to the newly created default environment row.
func backfillDefaultEnvironment(tx *gorm.DB, envID string) error {
	for _, tbl := range environmentBackfillTables {
		if err := tx.Exec("UPDATE "+tbl+" SET environment_id = ? WHERE environment_id = 0", envID).Error; err != nil {
			return err
		}
	}
	return nil
}

// syncDefaultEnvironmentFromPolicy idempotently upserts the default environment
// inside SavePolicy's transaction. On initial creation of that row, it also
// backfills environment_id = 0 rows across all 8 environment-scoped tables.
func syncDefaultEnvironmentFromPolicy(tx *gorm.DB, spec ExecutionPolicySpec) error {
	var buildNodeID *string
	if spec.BuildNodeID != "" {
		v := spec.BuildNodeID
		buildNodeID = &v
	}
	var existing environmentRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "is_default = ?", true).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "slug = ?", naming.DefaultEnvironmentSlug).Error
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil {
		buildCol := any(nil)
		if buildNodeID != nil {
			buildCol = *buildNodeID
		}
		updated := tx.Model(&environmentRecord{}).Where("id = ?", existing.ID).Updates(map[string]any{
			"cluster_node_id":             spec.RuntimeNodeID,
			"build_node_id":               buildCol,
			"registry_id":                 spec.RegistryID,
			"repository_prefix":           spec.RepositoryPrefix,
			"base_domain":                 spec.BaseDomain,
			"resource_default_cpu_millis": spec.ResourceDefault.CPUMillis,
			"resource_default_memory_mib": spec.ResourceDefault.MemoryMiB,
			"resource_limit_cpu_millis":   spec.ResourceLimits.CPUMillis,
			"resource_limit_memory_mib":   spec.ResourceLimits.MemoryMiB,
			"auto_recovery_enabled":       spec.AutoRecoveryEnabled,
			"is_default":                  true,
			"revision":                    gorm.Expr("revision + 1"),
		})
		if updated.Error != nil {
			return conflicting(updated.Error)
		}
		return nil
	}
	row := environmentRecord{
		Slug:                     naming.DefaultEnvironmentSlug,
		Name:                     defaultEnvName,
		Description:              "",
		ClusterNodeID:            spec.RuntimeNodeID,
		BuildNodeID:              buildNodeID,
		RegistryID:               spec.RegistryID,
		RepositoryPrefix:         spec.RepositoryPrefix,
		BaseDomain:               spec.BaseDomain,
		ResourceDefaultCPUMillis: spec.ResourceDefault.CPUMillis,
		ResourceDefaultMemoryMiB: spec.ResourceDefault.MemoryMiB,
		ResourceLimitCPUMillis:   spec.ResourceLimits.CPUMillis,
		ResourceLimitMemoryMiB:   spec.ResourceLimits.MemoryMiB,
		AutoRecoveryEnabled:      spec.AutoRecoveryEnabled,
		SortOrder:                defaultEnvSortOrder,
		IsDefault:                true,
		Revision:                 1,
	}
	if err := tx.Create(&row).Error; err != nil {
		return conflicting(err)
	}
	return backfillDefaultEnvironment(tx, row.ID)
}

func checkEnvironmentAssociations(tx *gorm.DB, clusterNodeID, buildNodeID, registryID string) error {
	var clusterNode nodeRecord
	if err := tx.First(&clusterNode, "id = ?", clusterNodeID).Error; err != nil {
		return missing(err)
	}
	if buildNodeID != "" && buildNodeID != clusterNodeID {
		var buildNode nodeRecord
		if err := tx.First(&buildNode, "id = ?", buildNodeID).Error; err != nil {
			return missing(err)
		}
	}
	var registry registryRecord
	if err := tx.First(&registry, "id = ?", registryID).Error; err != nil {
		return missing(err)
	}
	return nil
}

// ListEnvironments returns all configured deployment environments ordered by
// sort_order ASC, id ASC. Any authenticated user may call this to discover
// available deployment targets.
func (s *Service) ListEnvironments(ctx context.Context, p authorization.Principal) ([]EnvironmentView, error) {
	result := make([]EnvironmentView, 0)
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, _ authorization.Principal) error {
		var rows []environmentRecord
		if err := tx.Order("sort_order ASC, id ASC").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		nodeIDs := make([]string, 0, len(rows))
		seen := make(map[string]bool, len(rows))
		for _, row := range rows {
			if row.ClusterNodeID != "" && !seen[row.ClusterNodeID] {
				seen[row.ClusterNodeID] = true
				nodeIDs = append(nodeIDs, row.ClusterNodeID)
			}
		}
		nodeNames := make(map[string]string, len(nodeIDs))
		if len(nodeIDs) > 0 {
			var nodes []struct {
				ID   string `gorm:"column:id"`
				Name string `gorm:"column:name"`
			}
			if err := tx.Table("execution_nodes").Select("id, name").Where("id IN ?", nodeIDs).Find(&nodes).Error; err != nil {
				return err
			}
			for _, node := range nodes {
				nodeNames[node.ID] = node.Name
			}
		}
		for _, row := range rows {
			result = append(result, environmentView(row, nodeNames[row.ClusterNodeID]))
		}
		return nil
	})
	return result, err
}

// GetEnvironment returns one deployment environment by numeric ID or slug.
// Any authenticated user may call this.
func (s *Service) GetEnvironment(ctx context.Context, p authorization.Principal, idOrSlug string) (EnvironmentView, error) {
	idOrSlug = strings.TrimSpace(idOrSlug)
	if idOrSlug == "" {
		return EnvironmentView{}, authorization.ErrInvalid
	}
	var result EnvironmentView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, _ authorization.Principal) error {
		view, _, err := ResolveEnvironment(tx, idOrSlug)
		if err != nil {
			return err
		}
		result = view
		return nil
	})
	return result, err
}

// CreateEnvironment registers one named deployment environment. Global
// administrators only; writes an instance.environment.create audit event.
func (s *Service) CreateEnvironment(ctx context.Context, p authorization.Principal, input CreateEnvironmentInput) (EnvironmentView, error) {
	slug := strings.TrimSpace(input.Slug)
	if !naming.ValidEnvironmentSlug(slug) {
		return EnvironmentView{}, invalid("环境标识须为小写字母开头、最长20位的小写字母数字中划线且不能使用保留词")
	}
	name, err := validateEnvironmentName(input.Name)
	if err != nil {
		return EnvironmentView{}, err
	}
	description, err := validateEnvironmentDescription(input.Description)
	if err != nil {
		return EnvironmentView{}, err
	}
	clusterNodeID := strings.TrimSpace(input.ClusterNodeID)
	buildNodeID := strings.TrimSpace(input.BuildNodeID)
	registryID := strings.TrimSpace(input.RegistryID)
	if !store.ValidID(clusterNodeID) || !store.ValidID(registryID) || (buildNodeID != "" && !store.ValidID(buildNodeID)) {
		return EnvironmentView{}, invalid("集群节点、构建节点或仓库标识无效")
	}
	if err := validatePrefix(input.RepositoryPrefix); err != nil {
		return EnvironmentView{}, err
	}
	domain, err := normalizeDomain(input.BaseDomain)
	if err != nil {
		return EnvironmentView{}, err
	}
	resDefault := input.ResourceDefault
	resLimits := input.ResourceLimits
	if resDefault == (Resources{}) && resLimits == (Resources{}) {
		resDefault = Resources{CPUMillis: defaultResourceCPUMillis, MemoryMiB: defaultResourceMemoryMiB}
		resLimits = Resources{CPUMillis: defaultLimitCPUMillis, MemoryMiB: defaultLimitMemoryMiB}
	}
	if !validResources(resDefault, resLimits) {
		return EnvironmentView{}, invalid("资源默认值或上限无效")
	}
	sortOrder := input.SortOrder
	if sortOrder <= 0 {
		sortOrder = defaultCustomEnvSortOrder
	}

	var result EnvironmentView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := lockSettings(tx); err != nil {
			return err
		}
		if err := checkEnvironmentAssociations(tx, clusterNodeID, buildNodeID, registryID); err != nil {
			return err
		}
		var hadDefault bool
		if input.IsDefault {
			var existingDefaults []environmentRecord
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("is_default = ?", true).Find(&existingDefaults).Error; err != nil {
				return err
			}
			hadDefault = len(existingDefaults) > 0
			if hadDefault {
				if err := tx.Model(&environmentRecord{}).Where("is_default = ?", true).Updates(map[string]any{
					"is_default": false,
					"revision":   gorm.Expr("revision + 1"),
				}).Error; err != nil {
					return err
				}
			}
		}
		var buildNodePtr *string
		if buildNodeID != "" {
			v := buildNodeID
			buildNodePtr = &v
		}
		row := environmentRecord{
			Slug:                     slug,
			Name:                     name,
			Description:              description,
			ClusterNodeID:            clusterNodeID,
			BuildNodeID:              buildNodePtr,
			RegistryID:               registryID,
			RepositoryPrefix:         input.RepositoryPrefix,
			BaseDomain:               domain,
			ResourceDefaultCPUMillis: resDefault.CPUMillis,
			ResourceDefaultMemoryMiB: resDefault.MemoryMiB,
			ResourceLimitCPUMillis:   resLimits.CPUMillis,
			ResourceLimitMemoryMiB:   resLimits.MemoryMiB,
			AutoRecoveryEnabled:      input.AutoRecoveryEnabled,
			SortOrder:                sortOrder,
			IsDefault:                input.IsDefault,
			Revision:                 1,
		}
		if err := tx.Create(&row).Error; err != nil {
			return conflicting(err)
		}
		if input.IsDefault && !hadDefault {
			if err := backfillDefaultEnvironment(tx, row.ID); err != nil {
				return err
			}
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.environment.create", "environment", row.ID, nil, nil, map[string]any{
			"slug":       row.Slug,
			"is_default": row.IsDefault,
		}); err != nil {
			return err
		}
		view, err := loadEnvironmentView(tx, row)
		if err != nil {
			return err
		}
		result = view
		return nil
	})
	return result, err
}

// UpdateEnvironment modifies an existing deployment environment under
// ExpectedRevision optimistic locking. Global administrators only; writes an
// instance.environment.update audit event.
func (s *Service) UpdateEnvironment(ctx context.Context, p authorization.Principal, id string, input UpdateEnvironmentInput) (EnvironmentView, error) {
	id = strings.TrimSpace(id)
	if id == "" || input.ExpectedRevision < 1 {
		return EnvironmentView{}, authorization.ErrInvalid
	}
	name, err := validateEnvironmentName(input.Name)
	if err != nil {
		return EnvironmentView{}, err
	}
	description, err := validateEnvironmentDescription(input.Description)
	if err != nil {
		return EnvironmentView{}, err
	}
	clusterNodeID := strings.TrimSpace(input.ClusterNodeID)
	buildNodeID := strings.TrimSpace(input.BuildNodeID)
	registryID := strings.TrimSpace(input.RegistryID)
	if !store.ValidID(clusterNodeID) || !store.ValidID(registryID) || (buildNodeID != "" && !store.ValidID(buildNodeID)) {
		return EnvironmentView{}, invalid("集群节点、构建节点或仓库标识无效")
	}
	if err := validatePrefix(input.RepositoryPrefix); err != nil {
		return EnvironmentView{}, err
	}
	domain, err := normalizeDomain(input.BaseDomain)
	if err != nil {
		return EnvironmentView{}, err
	}
	resourcesProvided := input.ResourceDefault != (Resources{}) || input.ResourceLimits != (Resources{})
	if resourcesProvided && !validResources(input.ResourceDefault, input.ResourceLimits) {
		return EnvironmentView{}, invalid("资源默认值或上限无效")
	}

	var result EnvironmentView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := lockSettings(tx); err != nil {
			return err
		}
		row, err := lookupEnvironmentByIDOrSlug(tx, id, true)
		if err != nil {
			return err
		}
		if row.Revision != input.ExpectedRevision {
			return authorization.ErrConflict
		}
		if err := checkEnvironmentAssociations(tx, clusterNodeID, buildNodeID, registryID); err != nil {
			return err
		}
		resDefault := Resources{CPUMillis: row.ResourceDefaultCPUMillis, MemoryMiB: row.ResourceDefaultMemoryMiB}
		resLimits := Resources{CPUMillis: row.ResourceLimitCPUMillis, MemoryMiB: row.ResourceLimitMemoryMiB}
		if resourcesProvided {
			resDefault = input.ResourceDefault
			resLimits = input.ResourceLimits
		}
		sortOrder := row.SortOrder
		if input.SortOrder > 0 {
			sortOrder = input.SortOrder
		}
		buildCol := any(nil)
		if buildNodeID != "" {
			buildCol = buildNodeID
		}
		updated := tx.Model(&environmentRecord{}).Where("id = ? AND revision = ?", row.ID, input.ExpectedRevision).Updates(map[string]any{
			"name":                        name,
			"description":                 description,
			"cluster_node_id":             clusterNodeID,
			"build_node_id":               buildCol,
			"registry_id":                 registryID,
			"repository_prefix":           input.RepositoryPrefix,
			"base_domain":                 domain,
			"resource_default_cpu_millis": resDefault.CPUMillis,
			"resource_default_memory_mib": resDefault.MemoryMiB,
			"resource_limit_cpu_millis":   resLimits.CPUMillis,
			"resource_limit_memory_mib":   resLimits.MemoryMiB,
			"auto_recovery_enabled":       input.AutoRecoveryEnabled,
			"sort_order":                  sortOrder,
			"revision":                    gorm.Expr("revision + 1"),
		})
		if updated.Error != nil {
			return conflicting(updated.Error)
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := tx.First(&row, "id = ?", row.ID).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.environment.update", "environment", row.ID, nil, nil, map[string]any{
			"slug":     row.Slug,
			"revision": row.Revision,
		}); err != nil {
			return err
		}
		view, err := loadEnvironmentView(tx, row)
		if err != nil {
			return err
		}
		result = view
		return nil
	})
	return result, err
}

// DeleteEnvironment deletes a non-default environment once no application
// runtime instances or application_environments rows still reference it.
// Global administrators only; writes an instance.environment.delete audit event.
func (s *Service) DeleteEnvironment(ctx context.Context, p authorization.Principal, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := lockSettings(tx); err != nil {
			return err
		}
		row, err := lookupEnvironmentByIDOrSlug(tx, id, true)
		if err != nil {
			return err
		}
		if row.IsDefault {
			return invalid("不能删除默认环境，请先将其他环境设为默认")
		}
		var activeRuntimeCount int64
		if err := tx.Table("application_runtime_states").
			Where("environment_id = ? AND observed_state <> 'NOT_DEPLOYED'", row.ID).
			Count(&activeRuntimeCount).Error; err != nil {
			return err
		}
		if activeRuntimeCount > 0 {
			return fmt.Errorf("%w: 该环境仍有未下线的应用运行实例，请先停止并清理后再删除", authorization.ErrConflict)
		}
		var bindingCount int64
		if err := tx.Table("application_environments").
			Where("environment_id = ?", row.ID).
			Count(&bindingCount).Error; err != nil {
			return err
		}
		if bindingCount > 0 {
			return fmt.Errorf("%w: 该环境仍被应用关联，请先在相关应用中解除关联后再删除", authorization.ErrConflict)
		}
		if err := tx.Delete(&environmentRecord{}, "id = ?", row.ID).Error; err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "instance.environment.delete", "environment", row.ID, nil, nil, map[string]any{
			"slug": row.Slug,
		})
	})
}

// SetDefaultEnvironment switches the instance default environment in a single
// transaction by clearing the previous default, setting is_default = TRUE on
// the target, bumping revision, and recording an audit event. Global
// administrators only.
func (s *Service) SetDefaultEnvironment(ctx context.Context, p authorization.Principal, id string) (EnvironmentView, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return EnvironmentView{}, authorization.ErrInvalid
	}
	var result EnvironmentView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := lockSettings(tx); err != nil {
			return err
		}
		row, err := lookupEnvironmentByIDOrSlug(tx, id, true)
		if err != nil {
			return err
		}
		var currentDefaults []environmentRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("is_default = ? AND id <> ?", true, row.ID).Find(&currentDefaults).Error; err != nil {
			return err
		}
		if len(currentDefaults) > 0 {
			if err := tx.Model(&environmentRecord{}).Where("is_default = ? AND id <> ?", true, row.ID).Updates(map[string]any{
				"is_default": false,
				"revision":   gorm.Expr("revision + 1"),
			}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&environmentRecord{}).Where("id = ?", row.ID).Updates(map[string]any{
			"is_default": true,
			"revision":   gorm.Expr("revision + 1"),
		}).Error; err != nil {
			return conflicting(err)
		}
		if err := tx.First(&row, "id = ?", row.ID).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.environment.set_default", "environment", row.ID, nil, nil, map[string]any{
			"slug":     row.Slug,
			"revision": row.Revision,
		}); err != nil {
			return err
		}
		view, err := loadEnvironmentView(tx, row)
		if err != nil {
			return err
		}
		result = view
		return nil
	})
	return result, err
}

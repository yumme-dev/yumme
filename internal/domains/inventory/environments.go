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

// normalizeClusterIDs deduplicates non-empty cluster IDs preserving first-seen
// order and falls back to the default cluster alone when the list is empty.
// The default cluster must be non-empty and stay inside the normalized list.
func normalizeClusterIDs(clusterIDs []string, defaultClusterID string) ([]string, error) {
	defaultClusterID = strings.TrimSpace(defaultClusterID)
	normalized := make([]string, 0, len(clusterIDs)+1)
	seen := make(map[string]bool, len(clusterIDs)+1)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		normalized = append(normalized, id)
	}
	for _, id := range clusterIDs {
		add(id)
	}
	if len(normalized) == 0 && defaultClusterID != "" {
		add(defaultClusterID)
	}
	if len(normalized) == 0 || defaultClusterID == "" || !seen[defaultClusterID] {
		return nil, invalid("至少关联一个集群且默认集群必须在关联列表中")
	}
	return normalized, nil
}

func environmentView(row environmentRecord, clusters []EnvironmentClusterView) EnvironmentView {
	buildClusterID := ""
	if row.BuildClusterID != nil {
		buildClusterID = *row.BuildClusterID
	}
	if clusters == nil {
		clusters = []EnvironmentClusterView{}
	}
	defaultClusterID, defaultClusterName := "", ""
	for _, item := range clusters {
		if item.IsDefault {
			defaultClusterID, defaultClusterName = item.ClusterID, item.ClusterName
			break
		}
	}
	return EnvironmentView{
		ID:                  row.ID,
		Slug:                row.Slug,
		Name:                row.Name,
		Description:         row.Description,
		DefaultClusterID:    defaultClusterID,
		DefaultClusterName:  defaultClusterName,
		BuildClusterID:      buildClusterID,
		Clusters:            clusters,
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

func loadClusterNames(tx *gorm.DB, clusterIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(clusterIDs))
	if len(clusterIDs) == 0 {
		return names, nil
	}
	var rows []struct {
		ID   string `gorm:"column:id"`
		Name string `gorm:"column:name"`
	}
	if err := tx.Table("clusters").Select("id, name").Where("id IN ?", clusterIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names, nil
}

// loadEnvironmentClusterViews reads the environment_clusters association rows
// (default cluster first) and resolves cluster names for the view.
func loadEnvironmentClusterViews(tx *gorm.DB, environmentID string) ([]EnvironmentClusterView, error) {
	var pairs []environmentClusterRecord
	if err := tx.Where("environment_id = ?", environmentID).Order("is_default DESC, id ASC").Find(&pairs).Error; err != nil {
		return nil, err
	}
	clusterIDs := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		clusterIDs = append(clusterIDs, pair.ClusterID)
	}
	names, err := loadClusterNames(tx, clusterIDs)
	if err != nil {
		return nil, err
	}
	clusters := make([]EnvironmentClusterView, 0, len(pairs))
	for _, pair := range pairs {
		clusters = append(clusters, EnvironmentClusterView{ClusterID: pair.ClusterID, ClusterName: names[pair.ClusterID], IsDefault: pair.IsDefault})
	}
	return clusters, nil
}

func loadEnvironmentView(tx *gorm.DB, row environmentRecord) (EnvironmentView, error) {
	clusters, err := loadEnvironmentClusterViews(tx, row.ID)
	if err != nil {
		return EnvironmentView{}, err
	}
	return environmentView(row, clusters), nil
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
			Clusters:  []EnvironmentClusterView{},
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

// EnvironmentHasCluster reports whether environmentID is associated with
// clusterID through the environment_clusters join inside the caller's
// transaction; deployment acceptance uses it to validate placement targets.
func EnvironmentHasCluster(tx *gorm.DB, environmentID, clusterID string) (bool, error) {
	var count int64
	if err := tx.Model(&environmentClusterRecord{}).Where("environment_id = ? AND cluster_id = ?", environmentID, clusterID).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// bindDefaultEnvironmentCluster marks (environmentID, clusterID) as the
// environment's default association: the previous default flag on the
// environment is cleared first so the partial unique index
// uk_environment_clusters_default never conflicts, then the pair is upserted
// with is_default = TRUE. The caller must have verified the cluster exists.
func bindDefaultEnvironmentCluster(tx *gorm.DB, environmentID, clusterID string) error {
	if err := tx.Model(&environmentClusterRecord{}).Where("environment_id = ? AND is_default = ?", environmentID, true).Update("is_default", false).Error; err != nil {
		return err
	}
	updated := tx.Model(&environmentClusterRecord{}).Where("environment_id = ? AND cluster_id = ?", environmentID, clusterID).Update("is_default", true)
	if updated.Error != nil {
		return conflicting(updated.Error)
	}
	if updated.RowsAffected == 1 {
		return nil
	}
	pair := environmentClusterRecord{EnvironmentID: environmentID, ClusterID: clusterID, IsDefault: true}
	if err := tx.Create(&pair).Error; err != nil {
		return conflicting(err)
	}
	return nil
}

// syncDefaultEnvironmentFromPolicy idempotently upserts the default 'prod'
// environment inside SavePolicy's transaction and binds the policy's runtime
// cluster as its default cluster row in environment_clusters.
func syncDefaultEnvironmentFromPolicy(tx *gorm.DB, spec ExecutionPolicySpec) error {
	var buildClusterID *string
	if spec.BuildClusterID != "" {
		v := spec.BuildClusterID
		buildClusterID = &v
	}
	var existing environmentRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "is_default = ?", true).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "slug = ?", naming.DefaultEnvironmentSlug).Error
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	envID := existing.ID
	if err == nil {
		buildCol := any(nil)
		if buildClusterID != nil {
			buildCol = *buildClusterID
		}
		updated := tx.Model(&environmentRecord{}).Where("id = ?", existing.ID).Updates(map[string]any{
			"build_cluster_id":            buildCol,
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
	} else {
		row := environmentRecord{
			Slug:                     naming.DefaultEnvironmentSlug,
			Name:                     defaultEnvName,
			Description:              "",
			BuildClusterID:           buildClusterID,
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
		envID = row.ID
	}
	return bindDefaultEnvironmentCluster(tx, envID, spec.RuntimeClusterID)
}

// checkEnvironmentAssociations verifies that every bound cluster, the
// optional dedicated build cluster, and the registry exist before any write
// (no database foreign keys; association integrity is application-enforced).
func checkEnvironmentAssociations(tx *gorm.DB, clusterIDs []string, buildClusterID, registryID string) error {
	for _, clusterID := range clusterIDs {
		var cluster clusterRecord
		if err := tx.First(&cluster, "id = ?", clusterID).Error; err != nil {
			return missing(err)
		}
	}
	if buildClusterID != "" {
		var buildCluster clusterRecord
		if err := tx.First(&buildCluster, "id = ?", buildClusterID).Error; err != nil {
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
		environmentIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			environmentIDs = append(environmentIDs, row.ID)
		}
		var pairs []environmentClusterRecord
		if err := tx.Where("environment_id IN ?", environmentIDs).Order("is_default DESC, id ASC").Find(&pairs).Error; err != nil {
			return err
		}
		clusterIDs := make([]string, 0, len(pairs))
		seen := make(map[string]bool, len(pairs))
		for _, pair := range pairs {
			if !seen[pair.ClusterID] {
				seen[pair.ClusterID] = true
				clusterIDs = append(clusterIDs, pair.ClusterID)
			}
		}
		names, err := loadClusterNames(tx, clusterIDs)
		if err != nil {
			return err
		}
		for _, row := range rows {
			clusters := make([]EnvironmentClusterView, 0)
			for _, pair := range pairs {
				if pair.EnvironmentID != row.ID {
					continue
				}
				clusters = append(clusters, EnvironmentClusterView{ClusterID: pair.ClusterID, ClusterName: names[pair.ClusterID], IsDefault: pair.IsDefault})
			}
			result = append(result, environmentView(row, clusters))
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

// CreateEnvironment registers one named deployment environment with its
// environment_clusters associations. Global administrators only; writes an
// instance.environment.create audit event.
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
	clusterIDs, err := normalizeClusterIDs(input.ClusterIDs, input.DefaultClusterID)
	if err != nil {
		return EnvironmentView{}, err
	}
	buildClusterID := strings.TrimSpace(input.BuildClusterID)
	registryID := strings.TrimSpace(input.RegistryID)
	for _, id := range clusterIDs {
		if !store.ValidID(id) {
			return EnvironmentView{}, invalid("集群或仓库标识无效")
		}
	}
	if !store.ValidID(registryID) || (buildClusterID != "" && !store.ValidID(buildClusterID)) {
		return EnvironmentView{}, invalid("集群、构建集群或仓库标识无效")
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
		if err := checkEnvironmentAssociations(tx, clusterIDs, buildClusterID, registryID); err != nil {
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
		var buildClusterPtr *string
		if buildClusterID != "" {
			v := buildClusterID
			buildClusterPtr = &v
		}
		row := environmentRecord{
			Slug:                     slug,
			Name:                     name,
			Description:              description,
			BuildClusterID:           buildClusterPtr,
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
		for _, clusterID := range clusterIDs {
			pair := environmentClusterRecord{EnvironmentID: row.ID, ClusterID: clusterID, IsDefault: clusterID == input.DefaultClusterID}
			if err := tx.Create(&pair).Error; err != nil {
				return conflicting(err)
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

// guardEnvironmentClusterUnbind rejects unbinding a cluster that any active
// application runtime state still targets: a state row counts as active when
// it serves a release or its desired state is not STOP (STOPPED is the
// observed-state vocabulary; desired_state only knows RUN/STOP). It also
// rejects unbinding while an application deployment still binds
// (environment_id, cluster_id) — that binding is immutable and must be
// removed by deleting the deployment first.
func guardEnvironmentClusterUnbind(tx *gorm.DB, environmentID string, previous []environmentClusterRecord, keptClusterIDs map[string]bool) error {
	for _, pair := range previous {
		if keptClusterIDs[pair.ClusterID] {
			continue
		}
		var active int64
		if err := tx.Table("application_runtime_states").
			Where("environment_id = ? AND cluster_id = ? AND (serving_release_id IS NOT NULL OR desired_state <> 'STOP')", environmentID, pair.ClusterID).
			Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return fmt.Errorf("%w: 该环境下仍有应用运行在此集群，不能解绑", authorization.ErrConflict)
		}
		var deployments int64
		if err := tx.Table("application_deployments").
			Where("environment_id = ? AND cluster_id = ?", environmentID, pair.ClusterID).
			Count(&deployments).Error; err != nil {
			return err
		}
		if deployments > 0 {
			return fmt.Errorf("%w: 该环境下仍有应用部署绑定在此集群，请先删除对应部署后再解绑", authorization.ErrConflict)
		}
	}
	return nil
}

// replaceEnvironmentClusters persists the full bound cluster set for one
// environment: existing pairs are removed and the new pairs are written with
// is_default = (clusterID == defaultClusterID). The unbind guard must have
// passed before this runs.
func replaceEnvironmentClusters(tx *gorm.DB, environmentID string, clusterIDs []string, defaultClusterID string) error {
	if err := tx.Where("environment_id = ?", environmentID).Delete(&environmentClusterRecord{}).Error; err != nil {
		return err
	}
	for _, clusterID := range clusterIDs {
		pair := environmentClusterRecord{EnvironmentID: environmentID, ClusterID: clusterID, IsDefault: clusterID == defaultClusterID}
		if err := tx.Create(&pair).Error; err != nil {
			return conflicting(err)
		}
	}
	return nil
}

// UpdateEnvironment modifies an existing deployment environment under
// ExpectedRevision optimistic locking, including its environment_clusters
// associations. Unbinding a cluster is rejected while an active application
// runtime state still targets it. Global administrators only; writes an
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
	clusterIDs, err := normalizeClusterIDs(input.ClusterIDs, input.DefaultClusterID)
	if err != nil {
		return EnvironmentView{}, err
	}
	defaultClusterID := strings.TrimSpace(input.DefaultClusterID)
	buildClusterID := strings.TrimSpace(input.BuildClusterID)
	registryID := strings.TrimSpace(input.RegistryID)
	for _, clusterID := range clusterIDs {
		if !store.ValidID(clusterID) {
			return EnvironmentView{}, invalid("集群或仓库标识无效")
		}
	}
	if !store.ValidID(registryID) || (buildClusterID != "" && !store.ValidID(buildClusterID)) {
		return EnvironmentView{}, invalid("集群、构建集群或仓库标识无效")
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
		if err := checkEnvironmentAssociations(tx, clusterIDs, buildClusterID, registryID); err != nil {
			return err
		}
		var previous []environmentClusterRecord
		if err := tx.Where("environment_id = ?", row.ID).Find(&previous).Error; err != nil {
			return err
		}
		kept := make(map[string]bool, len(clusterIDs))
		for _, clusterID := range clusterIDs {
			kept[clusterID] = true
		}
		if err := guardEnvironmentClusterUnbind(tx, row.ID, previous, kept); err != nil {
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
		if buildClusterID != "" {
			buildCol = buildClusterID
		}
		updated := tx.Model(&environmentRecord{}).Where("id = ? AND revision = ?", row.ID, input.ExpectedRevision).Updates(map[string]any{
			"name":                        name,
			"description":                 description,
			"build_cluster_id":            buildCol,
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
		if err := replaceEnvironmentClusters(tx, row.ID, clusterIDs, defaultClusterID); err != nil {
			return err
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
// runtime instances or application_environments rows still reference it,
// clearing its environment_clusters associations in the same transaction.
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
		var deploymentCount int64
		if err := tx.Table("application_deployments").
			Where("environment_id = ?", row.ID).
			Count(&deploymentCount).Error; err != nil {
			return err
		}
		if deploymentCount > 0 {
			return fmt.Errorf("%w: 该环境仍有应用部署绑定，请先删除对应部署后再删除环境", authorization.ErrConflict)
		}
		if err := tx.Where("environment_id = ?", row.ID).Delete(&environmentClusterRecord{}).Error; err != nil {
			return err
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

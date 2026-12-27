package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ConfigFacts supplies the latest runtime revision and confirmation status for automatic deployment.
type ConfigFacts interface {
	LatestRevision(tx *gorm.DB, workspaceID, applicationID string) (revision int64, confirmed bool, err error)
}

type Service struct {
	db       *gorm.DB
	access   *authorization.Access
	resolver BuildResolver
	secrets  SecretResolver
	configs  ConfigFacts
	logs     victoria.LogStore
}

// SetSecretResolver 只在装配阶段调用，不得在处理请求时更换依赖。
func (s *Service) SetSecretResolver(resolver SecretResolver) { s.secrets = resolver }

// WithLogStore sets the VictoriaLogs-backed observability store for build
// events and build log chunks. When omitted, NewService falls back to a
// bounded in-process victoria.MemoryStore so existing callers and tests work
// out of the box.
func (s *Service) WithLogStore(logs victoria.LogStore) *Service {
	if logs != nil {
		s.logs = logs
	}
	return s
}

func NewService(db *gorm.DB, access *authorization.Access, resolver BuildResolver, configs ConfigFacts) *Service {
	return &Service{db: db, access: access, resolver: resolver, configs: configs, logs: victoria.NewMemoryStore(0)}
}
func hash(data []byte) string { v := sha256.Sum256(data); return hex.EncodeToString(v[:]) }
func missing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}
func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }

var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

func validPath(value string, dot bool) bool {
	return value != "" && len(value) <= 512 && utf8.ValidString(value) && !strings.ContainsAny(value, "\\\x00\r\n") && !path.IsAbs(value) && path.Clean(value) == value && value != ".." && !strings.HasPrefix(value, "../") && (dot || value != ".")
}
func validateConfig(c Config) (Config, error) {
	// Dockerfile 路径可以为空：受理时按上下文根目录自动选择 Dockerfile 或 Railpack。
	if c.Context == "" {
		c.Context = "."
	}
	if (c.Dockerfile != "" && !validPath(c.Dockerfile, false)) || !validPath(c.Context, true) || (c.Target != "" && !nameRE.MatchString(c.Target)) {
		return c, invalid("构建路径或目标非法")
	}
	if len(c.Args) > 64 {
		return c, invalid("构建参数过多")
	}
	for k, v := range c.Args {
		if !nameRE.MatchString(k) || len(v) > 4096 || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return c, invalid("非敏感构建参数非法")
		}
	}
	if len(c.SecretRefs) > 32 {
		return c, invalid("构建密钥过多")
	}
	for _, ref := range c.SecretRefs {
		if ref.SecretID == "" || len(ref.SecretID) > 128 || !utf8.ValidString(ref.SecretID) || strings.ContainsRune(ref.SecretID, 0) || (ref.Name != "" && !nameRE.MatchString(ref.Name)) {
			return c, invalid("构建密钥引用非法")
		}
	}
	return c, nil
}
func applyOverrides(c Config, o Overrides) (Config, error) {
	if o.Dockerfile != nil {
		c.Dockerfile = *o.Dockerfile
	}
	if o.Context != nil {
		c.Context = *o.Context
	}
	if o.Target != nil {
		c.Target = *o.Target
	}
	if o.Args != nil {
		c.Args = o.Args
	}
	if o.SecretRefs != nil {
		c.SecretRefs = o.SecretRefs
	}
	return validateConfig(c)
}
func configAt(tx *gorm.DB, ws, app string, expected int64) (Config, error) {
	var record configRecord
	err := tx.Where("workspace_id = ? AND application_id = ?", ws, app).Order("revision DESC").Take(&record).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return Config{}, err
	}
	if record.Revision != expected {
		return Config{}, authorization.ErrConflict
	}
	if record.Revision == 0 {
		return Config{Context: "."}, nil
	}
	return record.Spec, nil
}

// SaveConfig 使用应用行锁做 revision CAS；不允许把平台目的地作为业务配置保存。
func (s *Service) SaveConfig(ctx context.Context, p authorization.Principal, ws, app string, expected int64, c Config) (int64, error) {
	// 构建方式只由受理时的源码快照决定，客户端回传的值不保存。
	c.Method = ""
	c, err := validateConfig(c)
	if err != nil {
		return 0, err
	}
	var revision int64
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.ConfigWrite); err != nil {
			return err
		}
		var application model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&application, "workspace_id = ? AND id = ?", ws, app).Error; err != nil {
			return err
		}
		if _, err := configAt(tx, ws, app, expected); err != nil {
			return err
		}
		c.SecretRefs, err = s.resolveSecrets(tx, ws, app, c.SecretRefs)
		if err != nil {
			return err
		}
		revision = expected + 1
		if err := tx.Create(&configRecord{WorkspaceID: ws, ApplicationID: app, Revision: revision, Spec: c, CreatedBy: current.UserID}).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "build.config.save", "application", app, &ws, &app)
	})
	return revision, err
}
func clusterIDOf(id *string) string {
	if id == nil {
		return ""
	}
	return *id
}

func (s *Service) authorizeInput(tx *gorm.DB, p authorization.Principal, ws, app string, in CreateInput) error {
	actions := []authorization.Action{authorization.BuildWrite, authorization.SourceRead}
	if in.AutoDeploy {
		actions = append(actions, authorization.DeploymentWrite, authorization.ConfigRead)
	}
	for _, action := range actions {
		if _, _, err := s.access.Application(tx, p, ws, app, action); err != nil {
			return err
		}
	}
	return nil
}

// Automatic deployment requires a configured runtime service.
func (s *Service) latestRevision(tx *gorm.DB, ws, app string) (int64, bool, error) {
	if s.configs == nil {
		return 0, false, invalid("运行配置域依赖未装配")
	}
	return s.configs.LatestRevision(tx, ws, app)
}
func (s *Service) prepare(tx *gorm.DB, ws, app string, in CreateInput) (Preview, int64, registryRecord, error) {
	var out Preview
	fail := func(err error) (Preview, int64, registryRecord, error) {
		return out, 0, registryRecord{}, err
	}
	if in.ExpectedPolicyRevision < 1 || in.ConfigRevision < 0 || (!in.AutoDeploy && (in.RuntimeConfigRevision != 0 || in.ExpectedServingRelease != "")) || len(in.SourceSnapshotID) > 128 || strings.ContainsRune(in.SourceSnapshotID, 0) || !utf8.ValidString(in.SourceSnapshotID) || (in.ExpectedServingRelease != "" && !store.ValidID(in.ExpectedServingRelease)) {
		return fail(authorization.ErrInvalid)
	}
	if in.ExpectedRuntimeGeneration != nil && (!in.AutoDeploy || *in.ExpectedRuntimeGeneration < 0) {
		return fail(authorization.ErrInvalid)
	}
	if err := validateOptionalGitProvenance(in.GitBranch, in.GitCommitSHA); err != nil {
		return fail(err)
	}
	if !store.ValidID(in.SourceSnapshotID) {
		return fail(authorization.ErrNotFound)
	}
	config, err := configAt(tx, ws, app, in.ConfigRevision)
	if err != nil {
		return fail(err)
	}
	config, err = applyOverrides(config, in.Overrides)
	if err != nil {
		return fail(err)
	}
	config.SecretRefs, err = s.resolveSecrets(tx, ws, app, config.SecretRefs)
	if err != nil {
		return fail(err)
	}
	var src sourceRecord
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&src, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, in.SourceSnapshotID).Error; err != nil {
		return fail(missing(err))
	}
	if src.State != "READY" {
		return fail(ErrSourceInvalid)
	}
	if !src.ExpiresAt.After(time.Now()) {
		return fail(ErrSourceExpired)
	}
	// 构建方式在这里按已验证快照自动选择并冻结，预览与受理共用同一结论。
	config, err = resolveMethod(config, src.Entries)
	if err != nil {
		return fail(err)
	}
	out = Preview{SourceSnapshotID: src.ID, SourceSHA256: src.SHA256, ConfigRevision: in.ConfigRevision, Config: config, AutoDeploy: in.AutoDeploy}
	if in.AutoDeploy {
		if in.RuntimeConfigRevision < 1 {
			return fail(invalid("自动部署必须绑定已保存且确认的运行配置"))
		}
		revision, confirmed, err := s.latestRevision(tx, ws, app)
		if err != nil {
			return fail(err)
		}
		if revision == 0 {
			// 应用尚无任何运行配置版本：保持与直查时 ErrRecordNotFound 同义。
			return fail(authorization.ErrNotFound)
		}
		if revision != in.RuntimeConfigRevision {
			return fail(authorization.ErrConflict)
		}
		if !confirmed {
			return fail(invalid("运行配置尚未确认"))
		}
		out.RuntimeConfigRevision = &revision
	}
	policyRevision, registry, execution, err := s.prepareExecution(tx, app, in.ExpectedPolicyRevision)
	if err != nil {
		return fail(err)
	}
	out.Execution = execution
	return out, policyRevision, registry, nil
}

// prepareExecution re-reads and re-verifies the frozen execution facts shared
// by snapshot and Git build acceptance: the default environment via
// inventory.ResolveDefaultEnvironment, registry verification, and build node
// eligibility. expectedPolicyRevision keeps the caller's revision CAS against
// the current default environment; any mismatch is a conflict, never a silent
// fallback.
func (s *Service) prepareExecution(tx *gorm.DB, app string, expectedPolicyRevision int64) (int64, registryRecord, inventory.ExecutionSummary, error) {
	var registry registryRecord
	fail := func(err error) (int64, registryRecord, inventory.ExecutionSummary, error) {
		return 0, registry, inventory.ExecutionSummary{}, err
	}
	env, err := inventory.ResolveDefaultEnvironment(tx)
	if err != nil {
		return fail(err)
	}
	revision := env.Revision
	if revision != expectedPolicyRevision {
		return fail(authorization.ErrConflict)
	}
	buildClusterID := env.BuildClusterID
	if buildClusterID == "" {
		buildClusterID = env.DefaultClusterID
	}
	var cluster clusterRecord
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&cluster, "id = ?", buildClusterID).Error; err != nil {
		return fail(err)
	}
	now := time.Now()
	if !clusterReady(cluster, now) {
		// Multi-worker pool resilience: the environment's build cluster is only a
		// display hint while queued. When it is not ready, any other ACTIVE,
		// build-ready linux (amd64 or arm64) cluster in the pool can host the
		// build; the cluster is bound for real when a worker claims the shared
		// queue and the platform follows the claiming cluster.
		var pool []clusterRecord
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("id <> ? AND status = ? AND build_ready = ? AND os = ? AND arch IN (?)", buildClusterID, "ACTIVE", true, "linux", []string{"amd64", "arm64"}).Order("id").Find(&pool).Error; err != nil {
			return fail(err)
		}
		fallback := clusterRecord{}
		for _, candidate := range pool {
			if clusterReady(candidate, now) {
				fallback = candidate
				break
			}
		}
		if fallback.ID == "" {
			return fail(fmt.Errorf("%w: 构建集群资格未通过 (%s/%s, %s, buildReady=%t)", inventory.ErrNotReady, cluster.OS, cluster.Arch, cluster.Status, cluster.BuildReady))
		}
		cluster = fallback
	}
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&registry, "id = ?", env.RegistryID).Error; err != nil {
		return fail(err)
	}
	if registry.Status != "ACTIVE" || registry.VerifiedAt == nil || registry.VerifiedRevision == nil || *registry.VerifiedRevision != registry.Revision {
		return fail(fmt.Errorf("%w: 输出仓库当前版本尚未验证", inventory.ErrNotReady))
	}
	prefix := strings.Trim(strings.Join([]string{registry.RepositoryPrefix, env.RepositoryPrefix}, "/"), "/")
	repo := strings.TrimPrefix(registry.URL, "https://") + "/"
	if prefix != "" {
		repo += prefix + "/"
	}
	repo += app
	// The frozen platform follows the cluster that will actually host the
	// build: an arm64 build cluster freezes linux/arm64 instead of the amd64
	// default.
	resolvedPlatform, _ := platform.FromOSArch(cluster.OS, cluster.Arch)
	execution := inventory.ExecutionSummary{PolicyRevision: revision, Platform: resolvedPlatform, ClusterID: cluster.ID, ClusterName: cluster.Name, ImageRepository: repo, ResourceDefault: env.ResourceDefault, ResourceLimits: env.ResourceLimits, AutoRecoveryEnabled: env.AutoRecoveryEnabled, Ready: true}
	return revision, registry, execution, nil
}
func clusterReady(cluster clusterRecord, now time.Time) bool {
	_, platformOK := platform.FromOSArch(cluster.OS, cluster.Arch)
	return cluster.Status == "ACTIVE" && cluster.BuildReady && platformOK && cluster.ClusterUID != "" && cluster.LastSeen != nil && now.Sub(*cluster.LastSeen) <= 90*time.Second && !cluster.LastSeen.After(now.Add(30*time.Second))
}
func (s *Service) CreatePreview(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput) (Preview, error) {
	var out Preview
	// 复用库存的公开解析契约，随后在同一授权事务里重新验证全部冻结事实。
	if s.resolver != nil {
		if _, err := s.resolver.ResolveBuild(ctx, p, ws, app, in.ExpectedPolicyRevision); err != nil {
			return out, err
		}
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorizeInput(tx, current, ws, app, in); err != nil {
			return err
		}
		var err error
		out, _, _, err = s.prepare(tx, ws, app, in)
		return err
	})
	return out, err
}
func (s *Service) CreateBuild(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput) (View, error) {
	return s.create(ctx, p, ws, app, in, nil)
}
func (s *Service) create(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput, retry *string) (View, error) {
	var out View
	if !store.ValidIdempotencyKey(in.IdempotencyKey) {
		return out, authorization.ErrInvalid
	}
	raw, _ := json.Marshal(struct {
		App   string
		Input CreateInput
		Retry *string
	}{app, in, retry})
	fingerprint := hash(raw)
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.authorizeInput(tx, current, ws, app, in); err != nil {
			return err
		}
		// 同一 actor/key 的跨应用请求也必须串行，不能仅锁应用。
		key, _ := json.Marshal([]string{ws, current.UserID, in.IdempotencyKey})
		if err := lockIdempotencyKey(tx, string(key)); err != nil {
			return err
		}
		// Unified idempotency_keys lookup inside the acceptance transaction:
		// an identical recorded payload replays the stored build, a different
		// payload under the same key is rejected as a conflict.
		resultID, replayed, err := store.LookupIdempotencyKey(tx, ws, current.UserID, idempotencyActionCreate, in.IdempotencyKey, fingerprint)
		if err != nil {
			if errors.Is(err, store.ErrIdempotencyConflict) {
				return authorization.ErrConflict
			}
			return err
		}
		if replayed {
			var previous buildRecord
			if err := tx.First(&previous, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, resultID).Error; err != nil {
				return missing(err)
			}
			out, err = s.view(tx, previous)
			return err
		}
		var application model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&application, "workspace_id = ? AND id = ? AND status = ?", ws, app, model.ResourceActive).Error; err != nil {
			return missing(err)
		}
		if in.AutoDeploy {
			if err := lockDefaultEnvironment(tx); err != nil {
				return err
			}
		}
		preview, policyRevision, registry, err := s.prepare(tx, ws, app, in)
		if err != nil {
			return err
		}
		// Queue collapse happens only after full acceptance succeeded: older
		// QUEUED builds of the same application are superseded by the newer
		// request; STARTING/RUNNING builds are never touched. The applications
		// row lock above serializes concurrent creations of this application.
		if err := supersedeQueuedBuilds(tx, ws, app, current.UserID); err != nil {
			return err
		}
		id, err := store.NextID(tx, "builds")
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		// ClusterID stays NULL while QUEUED: late binding assigns the cluster
		// when a ready worker claims the shared queue. The frozen platform is
		// the one resolved from the execution snapshot's cluster (linux/amd64
		// default).
		buildPlatform, _ := platform.Effective(preview.Execution.Platform)
		record := buildRecord{ID: id, WorkspaceID: ws, ApplicationID: app, ActorID: current.UserID, ActorAuthVersion: current.AuthVersion, SourceType: SourceTypeSnapshot, SourceSnapshotID: &preview.SourceSnapshotID, SourceSHA256: preview.SourceSHA256, GitBranch: in.GitBranch, GitCommitSHA: in.GitCommitSHA, ConfigRevision: in.ConfigRevision, ConfigSnapshot: preview.Config, PolicyRevision: policyRevision, ClusterID: nil, RegistryID: registry.ID, Repository: preview.Execution.ImageRepository, Platform: buildPlatform, RuntimeConfigRevision: preview.RuntimeConfigRevision, RetryOf: retry, State: Queued, DesiredState: "RUN", Version: 1, CreatedAt: now, UpdatedAt: now, DeadlineAt: now.Add(time.Hour)}
		if in.ExpectedServingRelease != "" {
			record.ExpectedServingRelease = &in.ExpectedServingRelease
		}
		record.ExpectedRuntimeGeneration = in.ExpectedRuntimeGeneration
		if record.RuntimeConfigRevision != nil {
			if err := freezeAutoDeployment(tx, &record); err != nil {
				return err
			}
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		if err := store.RecordIdempotencyKey(tx, ws, current.UserID, idempotencyActionCreate, in.IdempotencyKey, fingerprint, id, store.DefaultIdempotencyTTL); err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "build.create", "build", id, &ws, &app); err != nil {
			return err
		}
		out, err = s.view(tx, record)
		return err
	})
	return out, err
}

// supersedeQueuedBuilds collapses the application's build queue: every
// still-QUEUED build of the same application is canceled as SUPERSEDED while
// running (occupied) builds are left untouched. The caller holds the
// applications row lock inside the acceptance transaction, so concurrent
// creations of the same application are serialized here.
func supersedeQueuedBuilds(tx *gorm.DB, ws, app, actorID string) error {
	var queued []buildRecord
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("workspace_id = ? AND application_id = ? AND state = ?", ws, app, Queued).Order("created_at, id").Find(&queued).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range queued {
		b := &queued[i]
		b.State = Canceled
		b.DesiredState = "CANCEL"
		b.StopReason = "SUPERSEDED"
		b.QueueReason = ""
		b.FinishedAt = &now
		if err := saveBuild(tx, b); err != nil {
			return err
		}
		if err := audit.Record(tx, actorID, "build.superseded", "build", b.ID, &ws, &app); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) view(tx *gorm.DB, b buildRecord) (View, error) {
	out := View{ID: b.ID, WorkspaceID: b.WorkspaceID, ApplicationID: b.ApplicationID, ActorID: b.ActorID, SourceType: b.SourceType, GitRepoURL: b.GitRepoURL, GitBranch: b.GitBranch, GitCommitSHA: b.GitCommitSHA, ConfigRevision: b.ConfigRevision, Config: b.ConfigSnapshot, PolicyRevision: b.PolicyRevision, ClusterID: clusterIDOf(b.ClusterID), Repository: b.Repository, Platform: b.Platform, State: b.State, Stage: b.Stage, DesiredState: b.DesiredState, ErrorCode: b.ErrorCode, StopReason: b.StopReason, QueueReason: b.QueueReason, Version: b.Version, AutoDeploy: b.RuntimeConfigRevision != nil, RuntimeConfigRevision: b.RuntimeConfigRevision, RetryOf: b.RetryOf, CreatedAt: b.CreatedAt, FinishedAt: b.FinishedAt}
	if b.SourceSnapshotID != nil {
		out.SourceSnapshotID = *b.SourceSnapshotID
	}
	if b.ExpectedServingRelease != nil {
		out.ExpectedServingRelease = *b.ExpectedServingRelease
	}
	if b.ArtifactState != "" || b.ArtifactDigest != "" {
		out.Artifact = &Artifact{ID: b.ID, RegistryID: b.RegistryID, Repository: b.Repository, Tag: naming.ArtifactTag(b.ID, b.GitBranch, b.GitCommitSHA), Digest: b.ArtifactDigest, Platform: b.Platform, State: b.ArtifactState, VerifiedAt: b.ArtifactVerifiedAt}
	}
	return out, nil
}

// Hold the default stable while reading the revision, placement and serving release.
func lockDefaultEnvironment(tx *gorm.DB) error {
	var id string
	return missing(tx.Table("environments").Select("id").Clauses(clause.Locking{Strength: "SHARE"}).Where("is_default").Take(&id).Error)
}

// Pin the deployment and serving state even if the default environment changes later.
func freezeAutoDeployment(tx *gorm.DB, b *buildRecord) error {
	env, err := inventory.ResolveDefaultEnvironment(tx)
	if err != nil {
		return err
	}
	slot, err := inventory.ResolveDeployment(tx, b.WorkspaceID, b.ApplicationID, env.ID, "", true)
	if err != nil {
		return err
	}
	var state struct {
		Generation       int64
		ServingReleaseID *string
	}
	if err := tx.Table("application_runtime_states").Select("generation,serving_release_id").Where("deployment_id = ?", slot.ID).Take(&state).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	b.DeploymentID = &slot.ID
	if b.ExpectedRuntimeGeneration == nil {
		b.ExpectedRuntimeGeneration = &state.Generation
	}
	if b.ExpectedServingRelease == nil {
		b.ExpectedServingRelease = state.ServingReleaseID
	}
	return nil
}

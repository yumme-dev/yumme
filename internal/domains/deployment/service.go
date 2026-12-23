package deployment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db       *gorm.DB
	access   *authorization.Access
	configs  RuntimeConfigs
	builds   BuildFacts
	verifier Verifier
	// logs/metrics 是 VictoriaLogs/VictoriaMetrics 门面：运行容器日志与运行
	// 观察事件走 logs，CPU/内存采样走 metrics。运行观察、日志块、采样不再落
	// 关系表，旧 runtime_observations/runtime_log_chunks/runtime_metric_samples
	// 表已从 30 表基线移除。
	logs    victoria.LogStore
	metrics victoria.MetricStore
	// resumeMu/resumeBackoff 保护观察恢复命令的合成退避（进程内状态）：同一
	// 节点同一发布在退避窗口内只合成一次，恢复窗口内的重复轮询不重复下发。
	// 进程重启后清零重新合成，幂等无害。
	resumeMu      sync.Mutex
	resumeBackoff map[string]time.Time
	// publishMu/publishBackoff 保护自动发布暂态失败的内存退避（进程内状态）：
	// 仓库暂不可用的候选在退避窗口内跳过扫描处理，重启即清零重新重试，幂等无害。
	// redis 非空时两类退避改写共享 Redis 键，多控制面副本互见；Redis 短暂不可用
	// 时按退避键逐条回退本进程映射（与单副本行为一致）。
	publishMu      sync.Mutex
	publishBackoff map[string]time.Time
	redis          *goredis.Client
	// logStripes/metricStripes are the bounded in-process ingestion caches for
	// the out-of-transaction observability path: striped per-stream locks let
	// chunks of the same stream serialize on the tail facts while unrelated
	// applications keep ingesting in parallel. Entries are derived facts only
	// (they re-seed from the victoria store), so the process stays stateless.
	logStripes    [observabilityCacheStripes]logStreamStripe
	metricStripes [observabilityCacheStripes]metricSampleStripe
}

const (
	// observabilityCacheStripes is the stripe count for the ingestion caches:
	// the stream key hashes onto one stripe whose mutex serializes that
	// stripe's streams, so concurrent chunks of one pod/container stream never
	// race on the cached tail seq while unrelated streams stay lock-free.
	observabilityCacheStripes = 64
	// observabilityCacheEntries bounds the total number of cached stream and
	// metric facts across all stripes; memory can never grow unbounded no
	// matter how many distinct pods report.
	observabilityCacheEntries = 4096
	// runtimeLogReplayWindow bounds the recent-chunk ring cached per stream:
	// replays of seqs inside this window are decided from memory, older
	// replays fall back to a bounded victoria tail query on the rare path.
	runtimeLogReplayWindow = 64
)

// logStreamKey identifies one runtime log chunk stream: the exact tuple the
// victoria store uses for stream identity.
type logStreamKey struct {
	WorkspaceID, ApplicationID, EnvironmentID, PodUID, Container string
	RestartCount                                                 int32
}

// logChunkFacts are the cached per-chunk contiguity facts of one stored
// runtime log chunk.
type logChunkFacts struct {
	seq             int64
	hash, releaseID string
	truncated       bool
}

// logStreamState caches one stream's tail facts (highest stored seq) plus a
// bounded ring of recent chunks so idempotent replays are answered from
// memory. Derived facts only: a cold cache re-seeds from LatestRuntimeLog.
type logStreamState struct {
	lastSeq             int64
	lastHash, releaseID string
	lastTruncated       bool
	replay              []logChunkFacts
}

// logStreamStripe owns the map segment and mutex of one cache stripe.
type logStreamStripe struct {
	mu      sync.Mutex
	streams map[logStreamKey]*logStreamState
}

// runtimeMetricKey is the metric idempotency key: one pod's sample at one
// millisecond collection instant within an environment.
type runtimeMetricKey struct {
	WorkspaceID, ApplicationID, EnvironmentID, PodUID string
	CollectedAtMillis                                 int64
}

// runtimeMetricFacts are the comparable sample facts of one stored metric
// sample: identical facts replay as a duplicate, drifted facts conflict.
type runtimeMetricFacts struct {
	ReleaseID             string
	Generation            int64
	CPUNanoCores          int64
	CPUWindowMillis       int64
	MemoryWorkingSetBytes int64
}

// metricSampleStripe owns the map segment and mutex of one cache stripe.
type metricSampleStripe struct {
	mu      sync.Mutex
	samples map[runtimeMetricKey]runtimeMetricFacts
}

// observabilityStripeIndex maps a cache key onto its stripe with FNV-1a: a
// stable, allocation-free hash whose only job is even distribution.
func observabilityStripeIndex(seed string, index uint32) int {
	h := uint32(2166136261)
	for i := 0; i < len(seed); i++ {
		h ^= uint32(seed[i])
		h *= 16777619
	}
	return int((h ^ index) % observabilityCacheStripes)
}

// contentFingerprint hashes one log chunk body for cached duplicate
// comparison; raw content never stays in the cache.
func contentFingerprint(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// logStreamStateFor returns the cached state for one stream, seeding the tail
// facts from LatestRuntimeLog (a single-tail query) on a cold cache. Runs
// under the stripe mutex: the seeding HTTP call serializes only streams of
// the same stripe, and every later chunk of the stream reuses the cached
// tail. When the stripe is full it resets wholesale (simple eviction): the
// cache only accelerates the contiguity decision, so a cold re-seed is always
// safe and memory stays bounded.
func (s *Service) logStreamStateFor(ctx context.Context, stripe *logStreamStripe, key logStreamKey) (*logStreamState, error) {
	if state, ok := stripe.streams[key]; ok {
		return state, nil
	}
	var (
		tail *victoria.RuntimeLogEntry
		err  error
	)
	if key.EnvironmentID != "" {
		if envLogs, ok := s.logs.(envLatestRuntimeLogStore); ok {
			tail, err = envLogs.LatestRuntimeLogForEnv(ctx, key.WorkspaceID, key.ApplicationID, key.EnvironmentID, key.PodUID, key.Container, key.RestartCount)
		} else {
			tail, err = s.logs.LatestRuntimeLog(ctx, key.WorkspaceID, key.ApplicationID, key.PodUID, key.Container, key.RestartCount)
		}
	} else {
		tail, err = s.logs.LatestRuntimeLog(ctx, key.WorkspaceID, key.ApplicationID, key.PodUID, key.Container, key.RestartCount)
	}
	if err != nil {
		return nil, err
	}
	state := &logStreamState{}
	if tail != nil {
		state.lastSeq = tail.Seq
		state.lastHash = contentFingerprint([]byte(tail.Content))
		state.lastTruncated = tail.Truncated
		state.releaseID = tail.ReleaseID
		state.replay = append(state.replay, logChunkFacts{seq: tail.Seq, hash: state.lastHash, releaseID: tail.ReleaseID, truncated: tail.Truncated})
	}
	if stripe.streams == nil || len(stripe.streams) >= observabilityCacheEntries/observabilityCacheStripes {
		stripe.streams = make(map[logStreamKey]*logStreamState)
	}
	stripe.streams[key] = state
	return state, nil
}

// metricSampleLoad returns the cached facts for one sample key under the
// stripe mutex; a miss is decided against the victoria store by the caller.
func metricSampleLoad(stripe *metricSampleStripe, key runtimeMetricKey) (runtimeMetricFacts, bool) {
	facts, ok := stripe.samples[key]
	return facts, ok
}

// metricSampleStore caches one sample key's decided facts under the stripe
// mutex. A new key into a full stripe resets the stripe wholesale (simple
// eviction): the cache only accelerates the dedup decision, so a cold
// re-check against the store is always safe and memory stays bounded.
func metricSampleStore(stripe *metricSampleStripe, key runtimeMetricKey, facts runtimeMetricFacts) {
	if stripe.samples == nil {
		stripe.samples = make(map[runtimeMetricKey]runtimeMetricFacts)
	}
	if _, exists := stripe.samples[key]; !exists && len(stripe.samples) >= observabilityCacheEntries/observabilityCacheStripes {
		stripe.samples = make(map[runtimeMetricKey]runtimeMetricFacts)
	}
	stripe.samples[key] = facts
}

func NewService(db *gorm.DB, access *authorization.Access, configs RuntimeConfigs, builds BuildFacts, verifier Verifier) *Service {
	return &Service{db: db, access: access, configs: configs, builds: builds, verifier: verifier, logs: victoria.NewMemoryStore(0), metrics: victoria.NewMemoryStore(0)}
}

// WithObservability sets the VictoriaLogs/VictoriaMetrics-backed observability
// stores for runtime container logs, runtime observation events and CPU/memory
// samples. Assembly-only: never swap dependencies while requests are in
// flight. A nil argument keeps the current store; without this call the
// service falls back to a bounded in-process victoria.MemoryStore so existing
// callers and tests work out of the box.
func (s *Service) WithObservability(logs victoria.LogStore, metrics victoria.MetricStore) *Service {
	if logs != nil {
		s.logs = logs
	}
	if metrics != nil {
		s.metrics = metrics
	}
	return s
}

// WithRedis injects a shared Redis client so publishBackoff and
// resumeBackoff coordinate across multiple control-plane replicas: a build
// deferred on one replica is skipped by the scans of every replica, and the
// resume claim is a SETNX race so two replicas never double-dispatch resume
// commands for the same stale application. A nil client keeps the existing
// in-process maps for single-replica/test use. Assembly-only: never swap
// dependencies while requests are in flight.
func (s *Service) WithRedis(client *goredis.Client) *Service {
	if client != nil {
		s.redis = client
	}
	return s
}
func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }
func missing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}
func fingerprint(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func validateChange(expected Expected, key string) error {
	if expected.Generation < 0 || expected.ConfigRevision < 0 || len(key) == 0 || len(key) > 128 || strings.TrimSpace(key) != key || strings.ContainsAny(key, "\x00\r\n") {
		return authorization.ErrInvalid
	}
	return nil
}
func lockApplication(tx *gorm.DB, ws, app string) error {
	var value model.Application
	return missing(tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&value, "workspace_id = ? AND id = ? AND status = ?", ws, app, model.ResourceActive).Error)
}
func readState(tx *gorm.DB, ws, app, envID string) (stateRecord, error) {
	envID = normalizeEnvID(envID)
	v := stateRecord{WorkspaceID: ws, ApplicationID: app, EnvironmentID: envID, DesiredState: Run, ObservedState: "NOT_DEPLOYED"}
	err := tx.First(&v, "workspace_id = ? AND application_id = ? AND environment_id = ?", ws, app, envID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return v, nil
	}
	return v, err
}

// checkExpected 经运行配置域接口核对最新版本（含未确认草稿，语义与原直查一致），
// 与运行意图、当前服务版本共同构成受理的乐观并发守卫。
func (s *Service) checkExpected(tx *gorm.DB, ws, app, envID string, state stateRecord, e Expected) error {
	revision, _, err := s.latestConfigRevision(tx, ws, app, envID)
	if err != nil {
		return err
	}
	if state.Generation != e.Generation || text(state.ServingReleaseID) != e.ServingReleaseID || revision != e.ConfigRevision {
		return authorization.ErrConflict
	}
	return nil
}
func readRelease(tx *gorm.DB, ws, app, id string) (releaseRecord, error) {
	var v releaseRecord
	err := tx.First(&v, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, id).Error
	return v, missing(err)
}
func readReleaseInEnv(tx *gorm.DB, ws, app, envID, id string) (releaseRecord, error) {
	var v releaseRecord
	err := tx.First(&v, "workspace_id = ? AND application_id = ? AND environment_id = ? AND id = ?", ws, app, normalizeEnvID(envID), id).Error
	return v, missing(err)
}

// idempotencyAction scopes the shared idempotency_keys business key
// (workspace, actor, action, key) to one application and deployment action,
// mirroring the per-application key columns this domain used before the
// unified table.
func idempotencyAction(action, applicationID string) string {
	return "deployment." + strings.ToLower(action) + ":" + applicationID
}

// idempotencyActionForEnv preserves the legacy action key for the default
// environment and appends ":<envID>" for non-default environments so identical
// idempotency keys across different environments never collide.
func idempotencyActionForEnv(action, applicationID string, env envSpec) string {
	if env.IsDefault || env.ID == "" || env.ID == "0" {
		return idempotencyAction(action, applicationID)
	}
	return idempotencyAction(action, applicationID) + ":" + env.ID
}

// deploymentFingerprint freezes the request payload (action, input, rollback
// target) into the idempotency fingerprint; the input may be a CreateInput
// (deploy/rollback/auto-publish), a PromoteInput, or a ChangeInput
// (start/stop/restart) because the idempotency action already scopes the key
// to one action per application and environment.
// AutoPublish pre-checks reuse it so scan-time lookups match acceptance-time
// records exactly.
func deploymentFingerprint(action string, in any, target string) string {
	return fingerprint([]any{action, in, target})
}

// existing resolves an idempotency key through the shared idempotency_keys
// store inside the caller's transaction: the same payload replays the stored
// operation, a different payload is a conflict.
func existing(tx *gorm.DB, ws, app, actor, idempAction, key, hash string) (Result, bool, error) {
	resultID, found, err := store.LookupIdempotencyKey(tx, ws, actor, idempAction, key, hash)
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			return Result{}, true, authorization.ErrConflict
		}
		return Result{}, false, err
	}
	if !found {
		return Result{}, false, nil
	}
	var op operationRecord
	if err := tx.First(&op, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, resultID).Error; err != nil {
		return Result{}, false, missing(err)
	}
	release, err := readRelease(tx, ws, app, op.ReleaseID)
	if err != nil {
		return Result{}, false, err
	}
	slug := envSlugByID(tx, op.EnvironmentID)
	return Result{Release: releaseViewWithSlug(release, slug), Operation: operationViewWithSlug(op, slug)}, true, nil
}

// resolveIdempotentConflict 复查共享幂等键，避免把并发重复提交误判为状态冲突。
func resolveIdempotentConflict(tx *gorm.DB, ws, app, actor, idempAction, key, hash string, conflictErr error) (Result, bool, error) {
	if !errors.Is(conflictErr, authorization.ErrConflict) {
		return Result{}, false, conflictErr
	}
	// READ COMMITTED 下同幂等键的并发请求可能在 existing 与状态校验之间提交，
	// 复查一次幂等记录，避免将并发重复提交误判为状态冲突。
	if dupResult, found, dupErr := existing(tx, ws, app, actor, idempAction, key, hash); dupErr != nil {
		return Result{}, false, dupErr
	} else if found {
		return dupResult, true, nil
	}
	return Result{}, false, conflictErr
}
func (s *Service) latestConfigRevision(tx *gorm.DB, ws, app, envID string) (int64, bool, error) {
	if s.configs == nil {
		return 0, false, ErrNotReady
	}
	if envID != "" && envID != "0" {
		if ec, ok := s.configs.(envRuntimeConfigs); ok {
			return ec.LatestRevisionForEnv(tx, ws, app, envID)
		}
	}
	return s.configs.LatestRevision(tx, ws, app)
}
func (s *Service) materializeForEnv(tx *gorm.DB, ws, app, envID string, revision int64) (runtimeconfig.Materialized, error) {
	if s.configs == nil {
		return runtimeconfig.Materialized{}, ErrNotReady
	}
	if envID != "" && envID != "0" {
		if ec, ok := s.configs.(envRuntimeConfigs); ok {
			return ec.MaterializeForDeploymentEnv(tx, ws, app, envID, revision)
		}
	}
	return s.configs.MaterializeForDeployment(tx, ws, app, revision)
}

// CreateDeployment 先读取已授权快照、事务外独立验证镜像（直接镜像发布跳过核实，
// 不产生控制面到镜像仓库的网络依赖），再锁应用重验全部期望条件。
func (s *Service) CreateDeployment(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput) (Result, error) {
	return s.create(ctx, p, ws, app, in, "", Deploy)
}
func (s *Service) Rollback(ctx context.Context, p authorization.Principal, ws, app string, in RollbackInput) (Result, error) {
	if in.TargetReleaseID == "" {
		return Result{}, authorization.ErrInvalid
	}
	return s.create(ctx, p, ws, app, CreateInput{EnvironmentID: in.EnvironmentID, ExpectedPolicyRevision: in.ExpectedPolicyRevision, Expected: in.Expected, IdempotencyKey: in.IdempotencyKey}, in.TargetReleaseID, Rollback)
}
func (s *Service) create(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput, target, action string) (Result, error) {
	if err := validateChange(in.Expected, in.IdempotencyKey); err != nil {
		return Result{}, err
	}
	// Deploy 必须二选一：构建产物 ID 或直接镜像引用；回滚从目标发布推导，不受此约束。
	if in.ExpectedPolicyRevision < 1 || (action == Deploy && (in.RuntimeConfigRevision < 1 || in.RuntimeConfigRevision != in.Expected.ConfigRevision || (in.ArtifactID == "") == (strings.TrimSpace(in.ImageRef) == ""))) {
		return Result{}, authorization.ErrInvalid
	}
	hash := deploymentFingerprint(action, in, target)
	var result Result
	var snapshot ArtifactSnapshot
	var selected releaseRecord
	var duplicate bool
	read := func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentWrite); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, in.EnvironmentID)
		if err != nil {
			return err
		}
		idempAction := idempotencyActionForEnv(action, app, env)
		result, duplicate, err = existing(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash)
		if err != nil || duplicate {
			return err
		}
		selected, snapshot, _, err = s.prepareRelease(tx, ws, app, env, &in, target)
		if err != nil {
			result, duplicate, err = resolveIdempotentConflict(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash, err)
		}
		return err
	}
	if err := s.access.Do(ctx, p, false, read); err != nil {
		return Result{}, err
	}
	if duplicate {
		return result, nil
	}
	if err := s.verifySnapshot(ctx, snapshot); err != nil {
		return Result{}, err
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentWrite); err != nil {
			return err
		}
		if err := lockApplication(tx, ws, app); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, in.EnvironmentID)
		if err != nil {
			return err
		}
		idempAction := idempotencyActionForEnv(action, app, env)
		result, duplicate, err = existing(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash)
		if err != nil || duplicate {
			return err
		}
		state, err := readState(tx, ws, app, env.ID)
		if err != nil {
			return err
		}
		if err = s.checkExpected(tx, ws, app, env.ID, state, in.Expected); err != nil {
			return err
		}
		if state.ActiveOperationID != nil {
			return authorization.ErrConflict
		}
		// 构建产物在锁内重验当前事实；直接镜像重验目标仓库仍可用且已验证
		// （已停用或未验证的仓库按不可受理处理）。
		if snapshot.ImageRef == "" {
			artifact, err := s.builds.VerifiedArtifact(tx, ws, app, snapshot.ID)
			if err != nil {
				return err
			}
			if verifiedArtifactSnapshot(artifact) != snapshot {
				return authorization.ErrConflict
			}
		} else if snapshot.RegistryID != "" {
			if _, err := resolveDirectImageRegistry(tx, snapshot.RegistryID, snapshot.Repository); err != nil {
				return err
			}
		}
		material, err := s.materializeForEnv(tx, ws, app, env.ID, in.RuntimeConfigRevision)
		if err != nil {
			return err
		}
		placement, autoRecovery, fresh, nodePlatform, err := s.placement(tx, ws, app, env, state, in.ExpectedPolicyRevision, material.View)
		if err != nil {
			return err
		}
		if action == Rollback && !samePlacement(selected.PlacementSnapshot, placement) {
			return invalid("历史发布运行位置与已固定位置不一致")
		}
		// The runtime node's own platform is the acceptance gate: an artifact
		// frozen for another architecture can never run here, and a direct
		// image release freezes the node's platform instead of a hardcoded one.
		if snapshot.ImageRef == "" {
			if snapshot.Platform != nodePlatform {
				return fmt.Errorf("%w: 产物平台 %s 与运行节点平台 %s 不一致", ErrArtifactInvalid, snapshot.Platform, nodePlatform)
			}
		} else {
			snapshot.Platform = nodePlatform
		}
		if fresh {
			// 首次发布：六个冻结位置列原子写入运行状态行（连同下面的 Save
			// 一起落库），满足 application_runtime_states_placement_check。
			state.NodeID = optional(placement.NodeID)
			state.WorkerID = placement.WorkerID
			state.ClusterNodeUID = placement.ClusterNodeUID
			state.PolicyRevision = &placement.PolicyRevision
			state.RuntimeType = placement.RuntimeType
			state.DefaultDomain = placement.DefaultDomain
		}
		domains := releaseDomains(material.View, placement)
		if err = claimDomains(tx, ws, app, env.ID, placement.DefaultDomain, domains); err != nil {
			return err
		}
		// Rollback copies the target release's frozen replica count; deploy
		// derives it from the materialized runtime config (omitted 0 -> 1).
		releaseReplicas := runtimeconfig.EffectiveReplicas(material.View.Replicas)
		if action == Rollback {
			releaseReplicas = runtimeconfig.EffectiveReplicas(selected.Replicas)
		}
		release := releaseRecord{WorkspaceID: ws, ApplicationID: app, EnvironmentID: env.ID, BuildID: optional(snapshot.ID), RuntimeConfigRevision: in.RuntimeConfigRevision, RegistryID: optional(snapshot.RegistryID), Repository: snapshot.Repository, Digest: snapshot.Digest, Platform: snapshot.Platform, ImageRef: snapshot.ImageRef, Replicas: releaseReplicas, PlacementSnapshot: placement, Domains: domains, PreviousServingID: state.ServingReleaseID, RollbackOf: optional(target), Source: action, AutoRecoveryEnabled: autoRecovery, CreatedBy: current.UserID}
		if err = tx.Create(&release).Error; err != nil {
			return err
		}
		op, err := newOperation(tx, &state, release, current.UserID, action, idempAction, in.IdempotencyKey, hash, nil)
		if err != nil {
			return err
		}
		if err = audit.Record(tx, current.UserID, "application.deployment."+strings.ToLower(action), "deployment_operation", op.ID, &ws, &app); err != nil {
			return err
		}
		result = Result{Release: releaseViewWithSlug(release, env.Slug), Operation: operationViewWithSlug(op, env.Slug)}
		return nil
	})
	return result, err
}

func (s *Service) placement(tx *gorm.DB, ws, app string, env envSpec, state stateRecord, expectedPolicy int64, config runtimeconfig.View) (Placement, bool, bool, string, error) {
	var out Placement
	fail := func(err error) (Placement, bool, bool, string, error) {
		return out, false, false, "", err
	}
	var (
		revision       int64
		clusterNodeID  string
		baseDomain     string
		resourceLimits inventory.Resources
		autoRecovery   bool
	)
	if env.HasRow {
		revision = env.Revision
		clusterNodeID = env.ClusterNodeID
		baseDomain = env.BaseDomain
		resourceLimits = env.ResourceLimits
		autoRecovery = env.AutoRecoveryEnabled
		if env.IsDefault {
			// Legacy callers/tests may toggle autoRecoveryEnabled directly on
			// instance_settings.execution_policy while the default environment
			// row stays at the same revision; honor it when revisions match.
			if spec, policyRev, err := inventory.LoadExecutionPolicy(tx); err == nil && policyRev == env.Revision {
				autoRecovery = autoRecovery || spec.AutoRecoveryEnabled
			}
		}
	} else {
		// Legacy fallback when no explicit environments row exists yet: load
		// the global execution policy via inventory.LoadExecutionPolicy.
		spec, policyRev, err := inventory.LoadExecutionPolicy(tx)
		if err != nil {
			return fail(err)
		}
		revision = policyRev
		clusterNodeID = spec.RuntimeNodeID
		baseDomain = spec.BaseDomain
		resourceLimits = spec.ResourceLimits
		autoRecovery = spec.AutoRecoveryEnabled
	}
	if expectedPolicy > 0 && revision != expectedPolicy {
		return fail(authorization.ErrConflict)
	}
	frozen := placementFrozen(state)
	nodeID := clusterNodeID
	if frozen {
		// 位置已冻结：资格校验针对冻结节点，策略换节点不迁移既有应用。
		nodeID = text(state.NodeID)
	}
	var node nodeRecord
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&node, "id = ?", nodeID).Error; err != nil {
		return fail(err)
	}
	if !runtimeNodeReady(node, config.Type == runtimeconfig.TypeHTTP) {
		return fail(ErrNotReady)
	}
	// The node's OS/arch decides the execution platform (linux/amd64 or
	// linux/arm64); callers freeze it into the release snapshot.
	nodePlatform, _ := platform.FromOSArch(node.OS, node.Arch)
	if config.Resources.CPULimitMilli > resourceLimits.CPUMillis || config.Resources.MemoryLimitMiB > resourceLimits.MemoryMiB {
		return fail(invalid("运行资源超过实例配额"))
	}
	if frozen {
		if state.WorkerID != node.WorkerID || state.ClusterNodeUID != node.ClusterNodeUID || state.RuntimeType != config.Type {
			return fail(invalid("运行位置和类型已固定，不能隐式迁移"))
		}
		out = Placement{WorkspaceID: ws, ApplicationID: app, NodeID: node.ID, WorkerID: state.WorkerID, ClusterNodeUID: state.ClusterNodeUID, PolicyRevision: *state.PolicyRevision, RuntimeType: state.RuntimeType, DefaultDomain: state.DefaultDomain}
		return out, autoRecovery, false, nodePlatform, nil
	}
	out = Placement{WorkspaceID: ws, ApplicationID: app, NodeID: node.ID, WorkerID: node.WorkerID, ClusterNodeUID: node.ClusterNodeUID, PolicyRevision: revision, RuntimeType: config.Type}
	if config.Type == runtimeconfig.TypeHTTP {
		// 默认地址：默认环境为 <应用名>-<地址后缀>.<根域名>；非默认环境为
		// <应用名>-<环境标识>-<地址后缀>.<根域名>（优先使用 application_environments
		// 的 address_suffix，否则回退应用级后缀）。
		var appRow struct{ Name, AddressSuffix string }
		if err := tx.Model(&model.Application{}).Select("name", "address_suffix").Where("id = ?", app).Take(&appRow).Error; err != nil {
			return fail(err)
		}
		suffix, err := resolveAppEnvSuffix(tx, app, env.ID, appRow.AddressSuffix)
		if err != nil {
			return fail(err)
		}
		host := appRow.Name + "-" + suffix
		if !env.IsDefault {
			host = appRow.Name + "-" + env.Slug + "-" + suffix
		}
		domain, err := runtimeconfig.CanonicalDomain(host + "." + baseDomain)
		if err != nil {
			return fail(ErrNotReady)
		}
		out.DefaultDomain = domain
	}
	return out, autoRecovery, true, nodePlatform, nil
}
func runtimeNodeReady(v nodeRecord, http bool) bool {
	now := time.Now()
	_, platformOK := platform.FromOSArch(v.OS, v.Arch)
	return v.Status == "ACTIVE" && platformOK && v.ClusterNodeUID != "" && v.RuntimeReady && v.MetricsReady && (!http || v.IngressReady) && v.LastSeen != nil && now.Sub(*v.LastSeen) <= 90*time.Second && !v.LastSeen.After(now.Add(30*time.Second))
}
func releaseDomains(config runtimeconfig.View, placement Placement) []string {
	// 空域名必须序列化为 JSON 数组，后台进程无域名。
	domains := append([]string{}, config.Domains...)
	if config.Type == runtimeconfig.TypeHTTP {
		domains = append(domains, placement.DefaultDomain)
	}
	slices.Sort(domains)
	return slices.Compact(domains)
}

func claimDomains(tx *gorm.DB, ws, app, envID, defaultDomain string, domains []string) error {
	envID = normalizeEnvID(envID)
	for _, domain := range domains {
		canonical, err := runtimeconfig.CanonicalDomain(domain)
		if err != nil || canonical != domain {
			return invalid("发布域名不是规范DNS名称")
		}
		v := domainRecord{Domain: domain, WorkspaceID: ws, ApplicationID: app, EnvironmentID: envID, IsDefault: domain == defaultDomain}
		if err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&v).Error; err != nil {
			return err
		}
		// 用全新实例查询：复用 Create 后的实例会带上回调已填充的 id 主键，
		// gorm 会把非零主键并入条件，同域名的第二次占用将查不到已存在行。
		var occupied domainRecord
		if err = tx.First(&occupied, "domain = ?", domain).Error; err != nil {
			return err
		}
		if occupied.WorkspaceID != ws || occupied.ApplicationID != app || occupied.EnvironmentID != envID {
			return fmt.Errorf("%w: 域名已被其他应用占用", authorization.ErrConflict)
		}
	}
	return nil
}
func newOperation(tx *gorm.DB, state *stateRecord, release releaseRecord, actor, action, idempAction, key, hash string, recoveryOf *string) (operationRecord, error) {
	// next_dispatch_at 用数据库时钟写入：领取侧以 NOW() 比较，混合宿主机时钟会在
	// 时钟偏差（如 Docker Desktop 虚拟机漂移）下让到期任务永远不可领取。
	envID := normalizeEnvID(release.EnvironmentID)
	op := operationRecord{WorkspaceID: release.WorkspaceID, ApplicationID: release.ApplicationID, EnvironmentID: envID, ReleaseID: release.ID, Generation: state.Generation + 1, Action: action, State: Queued, Active: true, RecoveryOf: recoveryOf, CreatedBy: actor}
	if err := tx.Create(&op).Error; err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return op, authorization.ErrConflict
		}
		return op, err
	}
	// 幂等键与业务变更同事务落库：键在 DefaultIdempotencyTTL 内重放存储结果。
	if err := store.RecordIdempotencyKey(tx, release.WorkspaceID, actor, idempAction, key, hash, op.ID, store.DefaultIdempotencyTTL); err != nil {
		return op, err
	}
	if err := tx.Model(&op).Updates(map[string]any{"next_dispatch_at": gorm.Expr("NOW()"), "next_observation_at": gorm.Expr("NOW()")}).Error; err != nil {
		return op, err
	}
	state.EnvironmentID = envID
	state.Generation = op.Generation
	state.DesiredReleaseID = &release.ID
	state.ActiveOperationID = &op.ID
	state.DesiredState = Run
	// The desired replica count tracks the frozen release: stop drains to zero
	// and every other action restores the release's replica count.
	if action == Stop {
		state.DesiredState = DesiredStop
		state.DesiredReplicas = 0
		state.ObservedState = "STOPPING"
	} else {
		state.DesiredReplicas = runtimeconfig.EffectiveReplicas(release.Replicas)
		if state.ServingReleaseID == nil {
			state.ObservedState = "PENDING"
		}
	}
	return op, tx.Save(state).Error
}

var safeCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// RuntimeSummary 是提供给控制面 BFF 批量聚合的只读运行摘要，仅含状态与版本事实。
type RuntimeSummary struct {
	ObservedState         string
	DesiredState          string
	ServingReleaseID      string
	ServingConfigRevision int64
	Generation            int64
	ObservedGeneration    int64
	LastObservedAt        *time.Time
}

// BatchRuntimeStatuses 批量查询工作空间下多个应用的当前运行观察摘要（无 N+1）。
// 调用方（控制面 BFF）必须按应用 runtime:read 能力裁剪后返回。
func (s *Service) BatchRuntimeStatuses(ctx context.Context, workspaceID string, appIDs []string) (map[string]RuntimeSummary, error) {
	result := make(map[string]RuntimeSummary, len(appIDs))
	if workspaceID == "" || len(appIDs) == 0 {
		return result, nil
	}
	db := s.db.WithContext(ctx)
	defaultEnv, err := resolveEnvironment(db, "")
	if err != nil {
		return nil, err
	}
	var states []stateRecord
	if err := db.Where("workspace_id = ? AND application_id IN ? AND environment_id = ?", workspaceID, appIDs, defaultEnv.ID).Find(&states).Error; err != nil {
		return nil, err
	}
	releaseIDs := make([]string, 0, len(states))
	for _, st := range states {
		if st.ServingReleaseID != nil && *st.ServingReleaseID != "" {
			releaseIDs = append(releaseIDs, *st.ServingReleaseID)
		}
	}
	configByRelease := make(map[string]int64, len(releaseIDs))
	if len(releaseIDs) > 0 {
		var releases []struct {
			ID                    string `gorm:"column:id"`
			RuntimeConfigRevision int64  `gorm:"column:runtime_config_revision"`
		}
		if err := s.db.WithContext(ctx).Table("application_releases").
			Select("id, runtime_config_revision").
			Where("workspace_id = ? AND id IN ?", workspaceID, releaseIDs).
			Find(&releases).Error; err != nil {
			return nil, err
		}
		for _, rel := range releases {
			configByRelease[rel.ID] = rel.RuntimeConfigRevision
		}
	}
	for _, st := range states {
		servingID := text(st.ServingReleaseID)
		result[st.ApplicationID] = RuntimeSummary{
			ObservedState:         st.ObservedState,
			DesiredState:          st.DesiredState,
			ServingReleaseID:      servingID,
			ServingConfigRevision: configByRelease[servingID],
			Generation:            st.Generation,
			ObservedGeneration:    st.ObservedGeneration,
			LastObservedAt:        st.LastObservedAt,
		}
	}
	return result, nil
}

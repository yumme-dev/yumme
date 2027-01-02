// Package deployment 实现控制面持久化发布状态机；逻辑测试不构成真实 k3s/HTTPS 验收。
package deployment

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

const (
	Deploy   = "DEPLOY"
	Rollback = "ROLLBACK"
	Recovery = "RECOVERY"
	Promote  = "PROMOTE"
	Restart  = "RESTART"
	Stop     = "STOP"
	Start    = "START"
	// Reconcile 是控制面合成的观察恢复命令：worker 重启丢失内存中的运行采集器
	// （运行日志/指标）后，按观察停更的 serving release 下发；worker 不动集群
	// 资源，只重建观察循环与采集器（见 workerexec.Deploy 与 Service.claimResume）。
	Reconcile    = "RECONCILE"
	Queued       = "QUEUED"
	Applying     = "APPLYING"
	WaitingReady = "WAITING_READY"
	Reconciling  = "RECONCILING"
	Succeeded    = "SUCCEEDED"
	Failed       = "FAILED"
	Superseded   = "SUPERSEDED"
	Run          = "RUN"
	// DesiredStop 是运行状态行的期望停止意图（与动作 Stop 的取值同名同义）：
	// 操作受理时写入，停止操作成功收尾需要副本归零证据，是“应用已停止”
	// 的充分条件；归档前置校验据此判断（见 StoppedForArchive）。
	DesiredStop = "STOP"
	Stopped     = "STOPPED"
	Unknown     = "UNKNOWN"
	Observe     = "OBSERVE"

	HookStateNone      = ""
	HookStateArmed     = "ARMED"
	HookStateRunning   = "RUNNING"
	HookStateSucceeded = "SUCCEEDED"
	HookStateFailed    = "FAILED"

	HookPhasePrepared  = "PREPARED"
	HookPhaseRunning   = "RUNNING"
	HookPhaseSucceeded = "SUCCEEDED"
	HookPhaseFailed    = "FAILED"

	HookErrorCodeFailed         = "PRE_DEPLOY_HOOK_FAILED"
	HookErrorCodeTimeout        = "PRE_DEPLOY_HOOK_TIMEOUT"
	HookErrorCodeOutcomeUnknown = "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN"
)

var (
	ErrNotReady     = errors.New("部署所需平台资源尚未就绪")
	ErrVerification = errors.New("发布镜像或历史凭据不可用")
	// ErrArtifactInvalid 表示产物或其冻结凭据已永久不可用（manifest/摘要/平台
	// 不符、目标被拒、凭据版本不存在），与暂态的 ErrVerification（仓库暂不可用
	// 等网络错误）区分：自动发布据此把候选记成终态关停，手动发布统一按不可
	// 受理呈现（transport 与 ErrVerification 同映射）。
	ErrArtifactInvalid    = errors.New("发布产物或其冻结凭据已永久不可用")
	ErrStaleObservation   = errors.New("运行观察已被新操作取代")
	ErrSequence           = errors.New("运行观察序号不连续或内容冲突")
	ErrNoPending          = errors.New("没有可领取的运行操作")
	ErrPostCommitLogWrite = errors.New("部署观察状态已提交但日志写入失败")
)

// SequenceConflictError wraps ErrSequence with the next sequence expected by
// the control plane so stateless workers can resync their journal after a
// restart instead of guessing. errors.Is(err, ErrSequence) stays true for
// every existing caller.
type SequenceConflictError struct {
	ExpectedNextSeq int64
}

func (e *SequenceConflictError) Error() string {
	return ErrSequence.Error()
}

func (e *SequenceConflictError) Unwrap() error {
	return ErrSequence
}

// Expected 同时保护运行意图、当前服务版本和最新草稿，空 serving 表示从未成功发布。
type Expected struct {
	Generation       int64  `json:"generation"`
	ServingReleaseID string `json:"servingReleaseId"`
	ConfigRevision   int64  `json:"configRevision"`
}

type CreateInput struct {
	DeploymentID  string `json:"deploymentId,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
	// DeploymentName selects the deployment slot (normalized slug, "default"
	// for the built-in slot); empty resolves to "default".
	DeploymentName string `json:"deploymentName,omitempty"`
	ArtifactID     string `json:"artifactId"`
	// ImageRef accepts a user-supplied OCI image reference (e.g. nginx:alpine,
	// ghcr.io/org/app:v1.2.3) for direct image deployment; mutually exclusive
	// with ArtifactID.
	ImageRef string `json:"imageRef"`
	// RegistryID optionally selects a Yumme-managed registry credential for
	// pulling the ImageRef; ignored for build-artifact deployments.
	RegistryID             string   `json:"registryId"`
	RuntimeConfigRevision  int64    `json:"runtimeConfigRevision"`
	ExpectedPolicyRevision int64    `json:"expectedPolicyRevision"`
	Expected               Expected `json:"expected"`
	IdempotencyKey         string   `json:"idempotencyKey"`
}

type ChangeInput struct {
	EnvironmentID  string   `json:"environmentId,omitempty"`
	DeploymentName string   `json:"deploymentName,omitempty"`
	Expected       Expected `json:"expected"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// ControlInput aliases ChangeInput for callers using the control-action name.
type ControlInput = ChangeInput

type RollbackInput struct {
	EnvironmentID          string   `json:"environmentId,omitempty"`
	DeploymentName         string   `json:"deploymentName,omitempty"`
	TargetReleaseID        string   `json:"targetReleaseId"`
	ExpectedPolicyRevision int64    `json:"expectedPolicyRevision"`
	Expected               Expected `json:"expected"`
	IdempotencyKey         string   `json:"idempotencyKey"`
}

// PromoteInput specifies a zero-rebuild one-click promotion of an immutable
// release from (SourceEnvironmentID, SourceDeploymentName) into
// (TargetEnvironmentID, TargetDeploymentName). Same-environment cross-slot
// promotion is supported; empty slugs resolve to "default".
type PromoteInput struct {
	SourceEnvironmentID    string   `json:"sourceEnvironmentId"`
	TargetEnvironmentID    string   `json:"targetEnvironmentId"`
	SourceDeploymentName   string   `json:"sourceDeploymentName,omitempty"`
	TargetDeploymentName   string   `json:"targetDeploymentName,omitempty"`
	SourceReleaseID        string   `json:"sourceReleaseId,omitempty"`
	RuntimeConfigRevision  int64    `json:"runtimeConfigRevision,omitempty"`
	ExpectedPolicyRevision int64    `json:"expectedPolicyRevision"`
	Expected               Expected `json:"expected"`
	IdempotencyKey         string   `json:"idempotencyKey"`
}

// Placement 是冻结运行位置的 JSON 快照：持久化在
// application_releases.placement_snapshot 并经 ReleaseView 暴露。同一组事实
// 的权威副本在 application_runtime_states 行上，首次发布时冻结且此后不再漂移。
type Placement struct {
	WorkspaceID    string `json:"workspaceId"`
	ApplicationID  string `json:"applicationId"`
	ClusterID      string `json:"clusterId"`
	WorkerID       string `json:"workerId,omitempty"`
	ClusterUID     string `json:"clusterUid,omitempty"`
	PolicyRevision int64  `json:"policyRevision"`
	RuntimeType    string `json:"runtimeType"`
	DefaultDomain  string `json:"defaultDomain"`
}

// samePlacement 比较两份冻结运行位置的业务身份字段；只比较六个冻结事实，
// 快照序列化不携带时间戳，因此不存在 PostgreSQL timestamptz 截断纳秒或 JSON
// 反序列化时区差异导致回滚首版误判的问题。
func samePlacement(a, b Placement) bool {
	return a.WorkspaceID == b.WorkspaceID &&
		a.ApplicationID == b.ApplicationID &&
		a.ClusterID == b.ClusterID &&
		a.WorkerID == b.WorkerID &&
		a.ClusterUID == b.ClusterUID &&
		a.PolicyRevision == b.PolicyRevision &&
		a.RuntimeType == b.RuntimeType &&
		a.DefaultDomain == b.DefaultDomain
}

type ArtifactSnapshot struct {
	ID            string `json:"id"`
	WorkspaceID   string `json:"workspaceId"`
	ApplicationID string `json:"applicationId"`
	RegistryID    string `json:"registryId"`
	Repository    string `json:"repository"`
	Tag           string `json:"tag,omitempty"`
	GitBranch     string `json:"gitBranch,omitempty"`
	GitCommitSHA  string `json:"gitCommitSha,omitempty"`
	Digest        string `json:"digest"`
	Platform      string `json:"platform"`
	// ImageRef is the normalized user-supplied reference for direct image
	// releases; empty for build-artifact releases. Pull credentials are
	// materialized at dispatch time against the registry row, so no frozen
	// credential version travels with the snapshot.
	ImageRef string `json:"imageRef"`
}

// Verifier 独立检查仓库 manifest/config 和冻结凭据可读性，调用始终在业务事务外。
// 返回 ErrArtifactInvalid 表示产物永久失效、ErrVerification 表示暂态不可用；
// nil 校验器失败关闭；fake 仅用于状态机测试，不证明真实镜像存在。
type Verifier interface {
	Verify(context.Context, ArtifactSnapshot) error
}

// RuntimeConfigs 是运行配置域的消费者声明接口：部署槽位感知的两个 *ForSlot
// 方法由 runtimeconfig.Service 直接实现（默认槽位以 "default" 表示，空串归一），
// 部署域不通过类型断言探测可选扩展，也不直查 runtime_config_revisions。
type RuntimeConfigs interface {
	// MaterializeForDeploymentSlot 在指定环境与部署槽位（deploymentSlug 空串
	// 归一为 "default"）材料化已确认的冻结版本，供发布受理与 worker 派发使用。
	MaterializeForDeploymentSlot(tx *gorm.DB, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error)
	// LatestRevisionForSlot 是指定环境与部署槽位的运行配置版本事实（含未确认
	// 草稿）：受理期望校验与自动发布过期判定共用。
	LatestRevisionForSlot(tx *gorm.DB, workspaceID, applicationID, envID, deploymentSlug string) (revision int64, confirmed bool, err error)
}

// FrozenConfigService freezes resolved runtime configuration (including shared
// variables and cross-application references) inside release creation
// transactions and restores frozen snapshots at dispatch time.
type FrozenConfigService interface {
	ResolveAndFreezeWithPrincipal(tx *gorm.DB, p authorization.Principal, releaseID string, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error)
	ResolveAndFreeze(tx *gorm.DB, releaseID string, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error)
	ReadFrozenReleaseEnv(tx *gorm.DB, releaseID int64) (runtimeconfig.Materialized, error)
}

type FrozenEnvCopier interface {
	CopyFrozenReleaseEnv(tx *gorm.DB, sourceReleaseID, targetReleaseID string) error
}

// FrozenEnvPreviewer performs read-only resolution, decryption, and budget
// validation of release environments without writing database rows.
type FrozenEnvPreviewer interface {
	PreviewResolvedReleaseEnv(tx *gorm.DB, p authorization.Principal, workspaceID, applicationID, envID, deploymentSlug string, revision int64, domains []string) (runtimeconfig.Materialized, error)
	PreviewCopiedReleaseEnv(tx *gorm.DB, sourceReleaseID string, targetDomains []string) (runtimeconfig.Materialized, error)
}

// CronTriggerRequest carries the resolved cluster and workload identity for
// triggering one CRONJOB slot on demand.
type CronTriggerRequest struct {
	DeploymentName  string
	ReleaseID       string
	Generation      int64
	ClusterID       string
	OperationID     string
	WorkspaceID     string
	ApplicationID   string
	EnvironmentSlug string
	SpaceSlug       string
	AppName         string
	CronJobName     string
}

// CronTriggerResult reports the created Kubernetes Job identity returned by
// the connected worker.
type CronTriggerResult struct {
	JobName   string
	JobUID    string
	ErrorCode string
	Message   string
}

// CronTriggerDispatcher dispatches an on-demand CronJob trigger to the
// cluster's connected worker.
type CronTriggerDispatcher interface {
	TriggerCronJob(ctx context.Context, req CronTriggerRequest) (CronTriggerResult, error)
}

// CronObservation carries CronJob-specific structural evidence emitted by
// worker observations for CRONJOB deployments.
type CronObservation struct {
	CronJobName        string `json:"cronjobName,omitempty"`
	Suspended          bool   `json:"suspended,omitempty"`
	ActiveJobs         int32  `json:"activeJobs,omitempty"`
	LastScheduleTime   string `json:"lastScheduleTime,omitempty"`
	LastSuccessfulTime string `json:"lastSuccessfulTime,omitempty"`
	ErrorCode          string `json:"errorCode,omitempty"`
}

// BuildFacts 是构建域的产物事实（消费方声明）：发布受理所需的已验证产物、
// 自动发布候选与候选消费标记只经此依赖，部署域不直查 builds/build_artifacts；
// 发布事实（是否已产生 release）与最终一致性校验仍归部署域。
type BuildFacts interface {
	AutoDeployCandidates(ctx context.Context, limit int) ([]build.AutoDeployCandidate, error)
	VerifiedArtifact(tx *gorm.DB, workspaceID, applicationID, artifactID string) (build.VerifiedArtifact, error)
	// MarkAutoDeployHandled flags one auto-deploy build as consumed so
	// AutoDeployCandidates stops returning it: successful publishes, idempotent
	// replays and already-published artifacts leave the scan immediately
	// instead of filling every fetch window (starvation guard under the
	// candidate limit).
	MarkAutoDeployHandled(ctx context.Context, buildID string) error
}

type ReleaseView struct {
	ID                    string           `json:"id"`
	WorkspaceID           string           `json:"workspaceId"`
	ApplicationID         string           `json:"applicationId"`
	EnvironmentID         string           `json:"environmentId,omitempty"`
	EnvironmentSlug       string           `json:"environmentSlug,omitempty"`
	DeploymentName        string           `json:"deploymentName,omitempty"`
	Artifact              ArtifactSnapshot `json:"artifact"`
	RuntimeConfigRevision int64            `json:"runtimeConfigRevision"`
	Replicas              int32            `json:"replicas"`
	Placement             Placement        `json:"placement"`
	Domains               []string         `json:"domains"`
	PreviousServingID     string           `json:"previousServingId"`
	RollbackOf            string           `json:"rollbackOf"`
	Source                string           `json:"source"`
	ActorID               string           `json:"actorId"`
	CreatedAt             time.Time        `json:"createdAt"`
}

type Operation struct {
	ID              string     `json:"id"`
	WorkspaceID     string     `json:"workspaceId"`
	ApplicationID   string     `json:"applicationId"`
	EnvironmentID   string     `json:"environmentId,omitempty"`
	EnvironmentSlug string     `json:"environmentSlug,omitempty"`
	DeploymentName  string     `json:"deploymentName,omitempty"`
	ReleaseID       string     `json:"releaseId"`
	Generation      int64      `json:"generation"`
	Action          string     `json:"action"`
	State           string     `json:"state"`
	Active          bool       `json:"active"`
	ActorID         string     `json:"actorId"`
	ErrorCode       string     `json:"errorCode"`
	RecoveryOf      string     `json:"recoveryOf"`
	HookState       string     `json:"hookState,omitempty"`
	HookJobUID      string     `json:"hookJobUid,omitempty"`
	HookJobName     string     `json:"hookJobName,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
}

type Result struct {
	Release   ReleaseView `json:"release"`
	Operation Operation   `json:"operation"`
	Replayed  bool        `json:"replayed,omitempty"`
}

// DeployResult aliases Result for callers referring to deployment/promote results.
type DeployResult = Result

type Status struct {
	WorkspaceID           string     `json:"workspaceId"`
	ApplicationID         string     `json:"applicationId"`
	EnvironmentID         string     `json:"environmentId,omitempty"`
	EnvironmentSlug       string     `json:"environmentSlug,omitempty"`
	DeploymentName        string     `json:"deploymentName,omitempty"`
	Generation            int64      `json:"generation"`
	DesiredState          string     `json:"desiredState"`
	DesiredReleaseID      string     `json:"desiredReleaseId"`
	ServingReleaseID      string     `json:"servingReleaseId"`
	ServingGeneration     int64      `json:"servingGeneration"`
	ServingConfigRevision int64      `json:"servingConfigRevision"`
	ObservedGeneration    int64      `json:"observedGeneration"`
	ObservedState         string     `json:"observedState"`
	DesiredReplicas       int32      `json:"desiredReplicas"`
	ReadyReplicas         int32      `json:"readyReplicas"`
	ActiveOperationID     string     `json:"activeOperationId"`
	LastObservedAt        *time.Time `json:"lastObservedAt,omitempty"`
}

type Page struct {
	Items      []Result `json:"items"`
	NextCursor string   `json:"nextCursor"`
}

type ReleasePage struct {
	Items      []ReleaseView `json:"items"`
	NextCursor string        `json:"nextCursor"`
}

type OperationPage struct {
	Items      []Operation `json:"items"`
	NextCursor string      `json:"nextCursor"`
}

// WorkerIdentity 只由已验证 mTLS 的内部网关构造，事件正文不得自行指定。
type WorkerIdentity struct{ ClusterID, WorkerID, CertificateSerial, CertificateSHA256 string }

// DispatchTLS 是发布领取时刻汇聚的入口 TLS 事实：绑定属实例级运行设施，
// 只在下发命令时取 application_domain_claims 的当前值，不冻结进 release。
// HTTPS=true 且 SecretName 非空仅当全部域名绑定同一非空 Secret；存在未绑定
// 或绑定不一致时为 nil，入口探测将因缺少 TLS 证据无法收敛（失败关闭，不猜证书）。
type DispatchTLS struct {
	HTTPS      bool
	SecretName string
}

// Dispatch 含解密运行配置，只允许发送给冻结节点的认证 worker，不能作为公共 DTO。
type Dispatch struct {
	WorkspaceID, ApplicationID, OperationID, ReleaseID string
	EnvironmentID, EnvironmentSlug                     string
	// DeploymentName 是本次派发目标的部署槽位（归一化 slug，内置槽位为
	// "default"）：worker 据此区分同一环境内 default/worker 等并行部署，
	// 工作负载名为 <应用名>-<deployment_name>。
	DeploymentName string
	// DeploymentID is the stable slot identifier for generation-keyed
	// journaling and hook/cron correlation.
	DeploymentID string
	// SkipPreDeployHook is true on retries after hook_state == SUCCEEDED.
	SkipPreDeployHook bool
	// AuthorizedHookJobUID carries the single suspended hook Job UID the
	// worker is authorized to unsuspend while hook_state is ARMED or RUNNING.
	AuthorizedHookJobUID string
	// SpaceSlug/AppName 空间标识与应用名（统一命名规范）：worker 据此派生
	// 运行命名空间 <env_slug>-<space_slug> 与 Deployment/Service 名称 <应用名>-default。
	SpaceSlug, AppName string
	Action             string
	Generation         int64
	NextEventSeq       int64
	RestartMarker      string
	Placement          Placement
	Artifact           ArtifactSnapshot
	Config             runtimeconfig.Materialized
	Domains            []string
	TLS                *DispatchTLS
}

// Observation 只记录 Kubernetes 证据，不接收任意日志、错误详情或探测 URL。
// PodUID/DeploymentUID 为空时不能证明成功；LOST 只是 UNKNOWN，绝非 STOPPED。
type Observation struct {
	WorkspaceID       string           `json:"workspaceId"`
	ApplicationID     string           `json:"applicationId"`
	EnvironmentID     string           `json:"environmentId,omitempty"`
	DeploymentID      string           `json:"deploymentId,omitempty"`
	DeploymentName    string           `json:"deploymentName,omitempty"`
	OperationID       string           `json:"operationId"`
	ReleaseID         string           `json:"releaseId"`
	Generation        int64            `json:"generation"`
	Seq               int64            `json:"seq"`
	ClusterUID        string           `json:"clusterUid"`
	DeploymentUID     string           `json:"deploymentUid"`
	PodUID            string           `json:"podUid"`
	Digest            string           `json:"digest"`
	CorrectGeneration bool             `json:"correctGeneration"`
	ReadyReplicas     int32            `json:"readyReplicas"`
	Replicas          int32            `json:"replicas"`
	OldPodsGone       bool             `json:"oldPodsGone"`
	ServiceEndpoints  bool             `json:"serviceEndpoints"`
	Kind              string           `json:"kind"`
	ErrorCode         string           `json:"errorCode"`
	HookPhase         string           `json:"hookPhase,omitempty"`
	HookJobUID        string           `json:"hookJobUid,omitempty"`
	CronObservation   *CronObservation `json:"cronObservation,omitempty"`
	CollectedAt       time.Time        `json:"collectedAt"`
}

type Ack struct {
	Seq       int64
	Duplicate bool
	State     string
}

// RuntimeMetricInput is one CPU/memory sample reported by a worker; freshness
// is validated against the database clock and the metric idempotency key is
// scoped by (deployment_id, pod_uid, collected_at).
type RuntimeMetricInput struct {
	WorkspaceID, ApplicationID, EnvironmentID, ReleaseID string
	// DeploymentName labels the pod's deployment slot and is checked against
	// the release's frozen slot on ingestion.
	DeploymentName                string
	Generation                    int64
	PodUID                        string
	CPUNanoCores, CPUWindowMillis int64
	MemoryWorkingSetBytes         int64
	// Optional network and disk I/O rates in bytes/sec; nil means not collected.
	NetworkRxBytesPerSec *int64
	NetworkTxBytesPerSec *int64
	DiskReadBytesPerSec  *int64
	DiskWriteBytesPerSec *int64
	CollectedAt          time.Time
}

// RuntimeLogTarget identifies the cluster, namespace, and workload name used
// to fetch runtime container logs on demand from a connected worker.
type RuntimeLogTarget struct {
	WorkspaceID     string
	ApplicationID   string
	EnvironmentID   string
	EnvironmentSlug string
	DeploymentName  string
	ClusterID       string
	// ClusterName is the display name resolved from the clusters row; empty
	// when the row is missing (best-effort, never blocks resolution).
	ClusterName  string
	Namespace    string
	WorkloadName string
	// ServingReleaseID/DesiredReleaseID mirror the runtime state's release
	// pointers so pod listings can mark which pods run the current release.
	ServingReleaseID string
	DesiredReleaseID string
	// RuntimeType is the frozen runtime type (e.g. HTTP) from the runtime state.
	RuntimeType string
	NotDeployed bool
}

// HookLogTarget identifies the cluster, namespace, and deterministic pre-deploy
// hook Job metadata used to read hook pod logs on demand.
type HookLogTarget struct {
	WorkspaceID     string
	ApplicationID   string
	EnvironmentID   string
	EnvironmentSlug string
	DeploymentName  string
	OperationID     string
	Generation      int64
	HookState       string
	HookJobUID      string
	HookJobName     string
	ClusterID       string
	Namespace       string
}

// RuntimeMetricSample 是基础监控采样点的对外只读投影；存储与查询经
// victoria.MetricStore 完成。
type RuntimeMetricSample struct {
	WorkspaceID, ApplicationID, EnvironmentID, DeploymentName, ReleaseID, PodUID string
	Generation                                                                   int64
	CPUNanoCores, CPUWindowMillis, MemoryWorkingSetBytes                         int64
	// Optional network and disk I/O rates in bytes/sec; nil means not collected.
	NetworkRxBytesPerSec *int64 `json:"networkRxBytesPerSec,omitempty"`
	NetworkTxBytesPerSec *int64 `json:"networkTxBytesPerSec,omitempty"`
	DiskReadBytesPerSec  *int64 `json:"diskReadBytesPerSec,omitempty"`
	DiskWriteBytesPerSec *int64 `json:"diskWriteBytesPerSec,omitempty"`
	CollectedAt          time.Time
}

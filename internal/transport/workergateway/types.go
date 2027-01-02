// Package workergateway 只装配认证worker流和类型化业务适配，不创建集群或执行宿主Shell。
package workergateway

import (
	"context"
	"crypto/x509"
	"time"

	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"gorm.io/gorm"
)

type PeerVerifier interface {
	VerifyPeer(context.Context, *x509.Certificate) (enrollment.Identity, error)
}
type BuildBackend interface {
	Claim(context.Context, build.WorkerIdentity) (build.Dispatch, error)
	PendingDispatch(context.Context, build.WorkerIdentity, int) ([]build.Dispatch, error)
	ApplyEvent(context.Context, build.WorkerIdentity, build.Event) (build.Ack, error)
	ApplyLog(context.Context, build.WorkerIdentity, build.LogInput) (build.Ack, error)
}
type DeploymentBackend interface {
	ClaimPending(context.Context, deployment.WorkerIdentity) (deployment.Dispatch, error)
	ApplyObservation(context.Context, deployment.WorkerIdentity, deployment.Observation) (deployment.Ack, error)
	ApplyRuntimeMetric(context.Context, deployment.WorkerIdentity, deployment.RuntimeMetricInput) (deployment.Ack, error)
	FailOversizeDispatch(context.Context, deployment.WorkerIdentity, string, int64) error
}
type GenerationCheck struct {
	WorkspaceID, ApplicationID, DeploymentID, OperationID, ReleaseID, ClusterUID string
	Generation                                                                   int64
}
type GenerationChecker interface {
	Check(context.Context, deployment.WorkerIdentity, GenerationCheck) error
}

// BackupBackend claims queued database backup/restore tasks for one cluster
// and accepts the worker's terminal completions; *backup.Service implements it.
type BackupBackend interface {
	ClaimPending(ctx context.Context, clusterID string, limit int) ([]backup.WorkerDispatch, error)
	CompleteTask(ctx context.Context, clusterID string, completion backup.TaskCompletion) error
}
type ApplicationCleanupBackend interface {
	ClaimCleanup(context.Context, application.CleanupWorker) (application.CleanupDispatch, error)
	CheckCleanup(context.Context, application.CleanupWorker, application.CleanupLease) error
	CompleteCleanup(context.Context, application.CleanupWorker, application.CleanupLease, application.CleanupResult) error
}
type BuildMaterial struct {
	Source *platformv1.WorkerSourceGrant
	// GitSource carries the decrypted repository credentials for GIT builds;
	// it replaces Source (source_build_grants) which only exists for snapshots.
	GitSource *platformv1.WorkerGitSource
	Registry  *platformv1.WorkerRegistryCredential
	Secrets   []*platformv1.WorkerBuildSecret
}
type BuildMaterializer interface {
	MaterializeBuild(context.Context, enrollment.Identity, build.Dispatch) (BuildMaterial, error)
}
type DeploymentMaterializer interface {
	MaterializeDeployment(context.Context, enrollment.Identity, *x509.Certificate, deployment.Dispatch) (*platformv1.WorkerRegistryCredential, error)
}

type Config struct {
	DB                 *gorm.DB
	Peers              PeerVerifier
	Builds             BuildBackend
	Deployments        DeploymentBackend
	Guard              GenerationChecker
	ApplicationCleanup ApplicationCleanupBackend
	Backups            BackupBackend
	// PublicBaseURL is the instance root URL rendered into every backup
	// dispatch's transfer_url; the worker POSTs/GETs payloads there under a
	// short-lived transfer grant. Used only when Backups is set.
	PublicBaseURL      string
	BuildMaterial      BuildMaterializer
	DeploymentMaterial DeploymentMaterializer
	// OnExecOutput routes container web terminal output frames from the
	// worker stream to the terminal broker; nil disables the terminal.
	OnExecOutput func(*platformv1.WorkerExecOutput) error
	// OnDisconnect fires (outside the gateway lock) when a cluster's only live
	// stream is removed from the session table; the terminal broker uses it
	// to end browser sessions bound to that cluster instead of idling until the
	// idle watchdog fires. Nil disables the callback.
	OnDisconnect func(clusterID string)
	// Redis enables cross-replica worker gateway coordination (shared heartbeat
	// snapshots, RPC/terminal relay, and revocation broadcast). Nil keeps the
	// gateway purely in-process (single-replica / unit-test mode).
	Redis *goredis.Client
	// NodeMetrics 持久化已认证 worker 上报的集群节点指标样本
	// （WorkerNodeMetricBatch）；nil 时节点指标摄入退化为无操作。
	NodeMetrics      victoria.NodeMetricStore
	ServerID         string
	MaxSessions      int
	QueueSize        int
	ScheduleInterval time.Duration
	OnError          func(error)
}

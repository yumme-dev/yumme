// Package mcp 把受授权的平台业务服务适配为统一实例级远程 MCP 工具，不启动独立服务。
package mcp

import (
	"context"
	"io"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/domains/platformops"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// Authenticate 验证 Bearer 凭证（PAT 或 OAuth）与目标资源受众。
// 远程 MCP 入口接受 PAT 与 OAuth，拒绝浏览器 Cookie 会话。
type Authenticate func(context.Context, string, string) (authorization.Principal, error)

type Config struct {
	// PublicBaseURL 为公开实例根地址，不使用 Host 或转发头拼接。
	PublicBaseURL string
	// AuthenticatePAT 验证 ym_pat_ 前缀的个人访问令牌。
	AuthenticatePAT Authenticate
	// AuthenticateOAuth 验证 OAuth 访问令牌（实例未启用 OAuth 时可为 nil）。
	AuthenticateOAuth Authenticate
	OAuthEnabled      func(context.Context) (bool, error)
	// 仅供显式指定本机 HTTP 的开发环境；生产地址必须使用 HTTPS。
	AllowInsecureLoopback bool
	// 请求和工具都有独立超时；超时不隐式取消已经持久化受理的任务。
	RequestTimeout time.Duration
}

type Identity interface {
	Current(context.Context, authorization.Principal) (identity.UserView, error)
	ListUsers(context.Context, authorization.Principal) ([]identity.UserView, error)
	SetUserStatus(context.Context, authorization.Principal, string, string) error
	SetUserInstanceAdmin(context.Context, authorization.Principal, string, bool) error
	CreatePasswordReset(context.Context, authorization.Principal, string) (string, error)
	// CreateUser provisions a passwordless account and returns the one-time
	// activation token; instance administrators only.
	CreateUser(context.Context, authorization.Principal, string, bool) (identity.CreatedUser, error)
}

type Workspaces interface {
	List(context.Context, authorization.Principal, int, string) (workspace.Page, error)
	Get(context.Context, authorization.Principal, string, string) (workspace.View, error)
	Slug(context.Context, authorization.Principal, string) (string, error)
	Create(context.Context, authorization.Principal, workspace.CreateInput) (workspace.View, error)
	Update(context.Context, authorization.Principal, string, workspace.UpdateInput) (workspace.View, error)
	Archive(context.Context, authorization.Principal, string, int64) error
	ListMembers(context.Context, authorization.Principal, string, int, string) (workspace.MemberPage, error)
	// AddMember directly attaches an existing ACTIVE user (by username or
	// user ID) to the workspace with the given role.
	AddMember(context.Context, authorization.Principal, string, string, string) (workspace.MemberView, error)
	ChangeMemberRole(context.Context, authorization.Principal, string, string, string) error
	RemoveMember(context.Context, authorization.Principal, string, string) error
}

type Applications interface {
	List(context.Context, authorization.Principal, string, int, string) (application.Page, error)
	ListArchived(context.Context, authorization.Principal, string, int, string) (application.Page, error)
	Get(context.Context, authorization.Principal, string, string, string) (application.View, error)
	Create(context.Context, authorization.Principal, string, application.CreateInput) (application.View, error)
	Update(context.Context, authorization.Principal, string, string, application.UpdateInput) (application.View, error)
	Archive(context.Context, authorization.Principal, string, string, int64) error
	Delete(context.Context, authorization.Principal, string, string, int64) (string, error)
	DeleteVolumes(context.Context, authorization.Principal, string, string, int64, string) (string, error)
	ListMembers(context.Context, authorization.Principal, string, string, int, string) (application.MemberPage, error)
	SetMember(context.Context, authorization.Principal, string, string, string, string) error
	RemoveMember(context.Context, authorization.Principal, string, string, string) error
	ListEnvironments(context.Context, authorization.Principal, string, string) ([]application.AppEnvironmentView, error)
	EnableEnvironment(context.Context, authorization.Principal, string, string, string) (application.AppEnvironmentView, error)
	// DisableEnvironment marks a non-default environment binding DISABLED; it
	// refuses the default environment, extra deployments, and live runtime.
	DisableEnvironment(context.Context, authorization.Principal, string, string, string) error
	// Deployment slot management on the immutable (environment, deployment)
	// binding; blank env resolves to the default environment.
	ListDeployments(context.Context, authorization.Principal, string, string, string) ([]application.AppDeploymentView, error)
	CreateDeployment(context.Context, authorization.Principal, string, string, application.CreateDeploymentInput) (application.AppDeploymentView, error)
	UpdateDeployment(context.Context, authorization.Principal, string, string, application.UpdateDeploymentInput) (application.AppDeploymentView, error)
	DeleteDeployment(context.Context, authorization.Principal, string, string, string, string, bool) (string, error)
}

type BuildSecrets interface {
	List(context.Context, authorization.Principal, string, string, int, string) (buildsecret.Page, error)
	Create(context.Context, authorization.Principal, string, string, buildsecret.CreateInput) (buildsecret.View, error)
	Replace(context.Context, authorization.Principal, string, string, string, buildsecret.ReplaceInput) (buildsecret.View, error)
	// Deactivate flips the single current-value row to INACTIVE; no version
	// argument exists in the schema.
	Deactivate(context.Context, authorization.Principal, string, string, string) error
}

type RuntimeConfigs interface {
	Get(context.Context, authorization.Principal, string, string) (runtimeconfig.View, error)
	Save(context.Context, authorization.Principal, string, string, runtimeconfig.Input) (runtimeconfig.View, error)
	// Slot-scoped variants; blank env resolves to the default environment and
	// blank deployment slug resolves to the built-in "default" slot.
	GetForSlot(context.Context, authorization.Principal, string, string, string, string) (runtimeconfig.View, string, error)
	GetRevisionForSlot(context.Context, authorization.Principal, string, string, string, string, int64) (runtimeconfig.View, string, error)
	SaveForSlot(context.Context, authorization.Principal, string, string, string, string, runtimeconfig.Input) (runtimeconfig.View, string, error)
	RestoreRevisionForSlot(context.Context, authorization.Principal, string, string, string, string, int64, int64, string) (runtimeconfig.View, string, error)
	CompareForSlot(context.Context, authorization.Principal, string, string, string, string, int64, int64) ([]runtimeconfigdomain.Change, error)
}

type Sources interface {
	CreateUpload(context.Context, authorization.Principal, string, string, source.CreateInput) (source.Upload, error)
	PutUpload(context.Context, authorization.Principal, string, string, string, io.Reader) (source.Upload, error)
	CompleteUpload(context.Context, authorization.Principal, string, string, string) (source.Snapshot, error)
	GetSnapshot(context.Context, authorization.Principal, string, string, string) (source.Snapshot, error)
	// ListSnapshots pages one application's source snapshots (newest first);
	// readyOnly filters to READY rows only.
	ListSnapshots(context.Context, authorization.Principal, string, string, int, string, bool) (source.SnapshotPage, error)
}

type Builds interface {
	GetConfig(context.Context, authorization.Principal, string, string) (build.ConfigView, error)
	GetConfigRevision(context.Context, authorization.Principal, string, string, int64) (build.ConfigView, error)
	SaveConfig(context.Context, authorization.Principal, string, string, int64, build.Config) (int64, error)
	CreatePreview(context.Context, authorization.Principal, string, string, build.CreateInput) (build.Preview, error)
	CreateBuild(context.Context, authorization.Principal, string, string, build.CreateInput) (build.View, error)
	CreateGitBuild(context.Context, authorization.Principal, string, string, build.GitBuildInput) (build.View, error)
	Get(context.Context, authorization.Principal, string, string, string) (build.View, error)
	List(context.Context, authorization.Principal, string, string, int, string) (build.Page, error)
	ReadLogs(context.Context, authorization.Principal, string, string, string, int64, int) (build.Logs, error)
	Cancel(context.Context, authorization.Principal, string, string, string) (build.View, error)
	Retry(context.Context, authorization.Principal, string, string, string, build.CreateInput) (build.View, error)
}

type Deployments interface {
	TriggerCronJob(context.Context, authorization.Principal, string, string, string, string, string) (deployment.Operation, error)
	Preview(context.Context, authorization.Principal, string, string, deployment.CreateInput, string) (deployment.PreviewResult, error)
	GetStatus(context.Context, authorization.Principal, string, string) (deployment.Status, error)
	// Slot-scoped observation; blank env resolves to the default environment
	// and blank deployment slug resolves to the built-in "default" slot.
	GetStatusForSlot(context.Context, authorization.Principal, string, string, string, string) (deployment.Status, error)
	ResolveRuntimeLogTarget(context.Context, authorization.Principal, string, string, string, string) (deployment.RuntimeLogTarget, error)
	ResolveDeploymentHookLogTarget(context.Context, authorization.Principal, string, string, string) (deployment.HookLogTarget, error)
	ResolveRuntimePodTarget(context.Context, authorization.Principal, string, string, string, string) (deployment.RuntimeLogTarget, error)
	ResolveRuntimePodRestartTarget(context.Context, authorization.Principal, string, string, string, string) (deployment.RuntimeLogTarget, error)
	RecordRuntimePodRestartAudit(context.Context, authorization.Principal, deployment.RuntimeLogTarget, string, string) error
	ListRuntimeMetrics(context.Context, authorization.Principal, string, string, time.Time, time.Time) ([]deployment.RuntimeMetricSample, error)
	ListRuntimeMetricsForSlot(context.Context, authorization.Principal, string, string, string, string, time.Time, time.Time) ([]deployment.RuntimeMetricSample, error)
	ListRuntimeMetricsForPod(context.Context, authorization.Principal, string, string, string, string, string, time.Time, time.Time) ([]deployment.RuntimeMetricSample, error)
	CreateDeployment(context.Context, authorization.Principal, string, string, deployment.CreateInput) (deployment.Result, error)
	PromoteDeployment(context.Context, authorization.Principal, string, string, deployment.PromoteInput) (deployment.DeployResult, error)
	Get(context.Context, authorization.Principal, string, string, string) (deployment.Result, error)
	List(context.Context, authorization.Principal, string, string, int, string) (deployment.Page, error)
	ListForSlot(context.Context, authorization.Principal, string, string, string, string, int, string) (deployment.Page, error)
	Rollback(context.Context, authorization.Principal, string, string, deployment.RollbackInput) (deployment.Result, error)
	Start(context.Context, authorization.Principal, string, string, deployment.ChangeInput) (deployment.Result, error)
	Stop(context.Context, authorization.Principal, string, string, deployment.ChangeInput) (deployment.Result, error)
	Restart(context.Context, authorization.Principal, string, string, deployment.ChangeInput) (deployment.Result, error)
}

// GitSources exposes the saved Git repository configuration plus trigger
// bookkeeping; the token and webhook secret never round-trip through MCP.
type GitSources interface {
	Get(context.Context, authorization.Principal, string, string) (*gitsource.GitSource, error)
	Save(context.Context, authorization.Principal, string, string, gitsource.SaveInput) (gitsource.GitSource, string, error)
	Delete(context.Context, authorization.Principal, string, string) error
	RotateWebhookSecret(context.Context, authorization.Principal, string, string) (gitsource.GitSource, string, error)
	RecordTrigger(context.Context, string, string, string) error
}

type Inventory interface {
	DeleteRegistry(context.Context, authorization.Principal, string, int64) error
	QueryClusterNodeMetrics(context.Context, authorization.Principal, victoria.NodeMetricStore, string, string, string) ([]victoria.NodeMetricSample, error)
	ResolveBuild(context.Context, authorization.Principal, string, string, int64) (inventory.ExecutionSummary, error)
	ResolveBuildForEnv(context.Context, authorization.Principal, string, string, string, int64) (inventory.ExecutionSummary, error)
	ResolveRuntime(context.Context, authorization.Principal, string, string, int64) (inventory.ExecutionSummary, error)
	ResolveRuntimeForSlot(context.Context, authorization.Principal, string, string, string, string, int64) (inventory.ExecutionSummary, error)
	ListEnvironments(context.Context, authorization.Principal) ([]inventory.EnvironmentView, error)
	// Environment management is instance-admin only; Create/Update replace the
	// cluster binding wholesale and Delete refuses referenced environments.
	CreateEnvironment(context.Context, authorization.Principal, inventory.CreateEnvironmentInput) (inventory.EnvironmentView, error)
	UpdateEnvironment(context.Context, authorization.Principal, string, inventory.UpdateEnvironmentInput) (inventory.EnvironmentView, error)
	DeleteEnvironment(context.Context, authorization.Principal, string) error
	SetDefaultEnvironment(context.Context, authorization.Principal, string) (inventory.EnvironmentView, error)
	// CurrentBaseDomain exposes the platform default domain so template
	// deploys can derive public HTTP addresses without direct policy reads.
	CurrentBaseDomain(context.Context) (string, error)
	ListClusters(context.Context, authorization.Principal, int, string) (inventory.ClusterPage, error)
	GetCluster(context.Context, authorization.Principal, string) (inventory.ClusterView, error)
	CreateCluster(context.Context, authorization.Principal, inventory.ClusterInput) (inventory.ClusterView, error)
	UpdateCluster(context.Context, authorization.Principal, string, inventory.UpdateClusterInput) (inventory.ClusterView, error)
	ListRegistries(context.Context, authorization.Principal, int, string) (inventory.RegistryPage, error)
	GetRegistry(context.Context, authorization.Principal, string) (inventory.RegistryView, error)
	CreateRegistry(context.Context, authorization.Principal, inventory.RegistryInput) (inventory.RegistryView, error)
	UpdateRegistry(context.Context, authorization.Principal, string, inventory.UpdateRegistryInput) (inventory.RegistryView, error)
	VerifyRegistry(context.Context, authorization.Principal, string, int64, string) (inventory.RegistryView, inventory.RegistryProbeView, bool, error)
	GetSetting(context.Context, authorization.Principal) (inventory.SettingView, error)
	UpdateSetting(context.Context, authorization.Principal, inventory.SettingInput, int64) (inventory.SettingView, error)
	GetDomainTLSSecret(context.Context, authorization.Principal, string) (inventory.DomainTLSView, error)
	SetDomainTLSSecret(context.Context, authorization.Principal, string, string) (inventory.DomainTLSView, error)
}

type Enrollment interface {
	CreateClusterRegistration(context.Context, authorization.Principal, string) (enrollment.RegistrationView, error)
	RevokeCertificate(context.Context, authorization.Principal, string) error
	DisableCluster(context.Context, authorization.Principal, string) error
	EnableCluster(context.Context, authorization.Principal, string) error
}

type Audit interface {
	List(context.Context, authorization.Principal, string, int, string) (audit.Page, error)
}

type OAuthAdmin interface {
	ListClients(context.Context, authorization.Principal, int, string) (oauth.ClientPage, error)
	RegisterClientView(context.Context, authorization.Principal, oauth.ClientInput) (oauth.ClientView, error)
	SetClientActiveView(context.Context, authorization.Principal, string, bool) (oauth.ClientView, error)
	// BindExternalIdentity attaches an OIDC provider subject to an existing
	// user; instance admins only, no provisioning, no silent rebind.
	BindExternalIdentity(context.Context, authorization.Principal, string, string, string) error
}

// OIDCProviders manages runtime-editable OIDC identity providers backed by
// the oidc_providers table; edits hot-reload without a server restart.
type OIDCProviders interface {
	List(context.Context, authorization.Principal) ([]oauth.OIDCProviderView, error)
	Create(context.Context, authorization.Principal, oauth.OIDCProviderInput) (oauth.OIDCProviderView, error)
	Update(context.Context, authorization.Principal, string, oauth.OIDCProviderUpdateInput) (oauth.OIDCProviderView, error)
	Delete(context.Context, authorization.Principal, string) error
}

// RuntimeLogReader fetches on-demand pod logs, pod listings, Kubernetes pod
// events, and single-pod restarts over a cluster's active worker stream.
type RuntimeLogReader interface {
	ReadRuntimeLogs(context.Context, string, *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error)
	ListRuntimePods(context.Context, string, *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error)
	ListRuntimePodEvents(context.Context, string, *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error)
	RestartRuntimePod(context.Context, string, *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error)
}

// Notifications manages the notification center channels and the delivery
// outbox history; instance administrators only. The channel config is
// write-only — reads return masked summaries and never round-trip secrets.
type Notifications interface {
	ListChannels(context.Context, authorization.Principal) ([]notification.ChannelView, error)
	GetChannel(context.Context, authorization.Principal, string) (notification.ChannelView, error)
	CreateChannel(context.Context, authorization.Principal, notification.CreateChannelInput) (notification.ChannelView, error)
	UpdateChannel(context.Context, authorization.Principal, string, notification.UpdateChannelInput) (notification.ChannelView, error)
	DeleteChannel(context.Context, authorization.Principal, string) error
	TestChannel(context.Context, authorization.Principal, string, string, string, int64) (notification.TestResult, error)
	ListDeliveries(context.Context, authorization.Principal, string, int, string) (notification.DeliveryPage, error)
}

// PlatformOps exposes the shared platform-operations orchestration (the same
// *platformops.Service the ConnectRPC transport uses) so MCP tools and RPC
// keep identical multi-cluster resolution, worker relay validation and audit
// rules.
type PlatformOps interface {
	ListClusterMachines(context.Context, authorization.Principal, string) (*platformv1.ListClusterMachinesResponse, error)
	ConfigureClusterMachineBuild(context.Context, authorization.Principal, *platformv1.ConfigureClusterMachineBuildRequest) (*platformv1.ConfigureClusterMachineBuildResponse, error)
	PruneBuildCache(context.Context, authorization.Principal, *platformv1.PruneBuildCacheRequest) (*platformv1.PruneBuildCacheResponse, error)
	ListSystemComponents(context.Context, authorization.Principal, string) (*platformv1.ListSystemComponentsResponse, error)
	ReadSystemComponentLogs(context.Context, authorization.Principal, *platformv1.ReadSystemComponentLogsRequest) (*platformv1.ReadSystemComponentLogsResponse, error)
	CheckPlatformUpgrade(context.Context, authorization.Principal, bool) (*platformv1.CheckPlatformUpgradeResponse, error)
	TriggerPlatformUpgrade(context.Context, authorization.Principal, string) (*platformv1.TriggerPlatformUpgradeResponse, error)
}

type StorageTargets interface {
	List(context.Context, authorization.Principal) ([]storage.Target, error)
	Get(context.Context, authorization.Principal, string) (storage.Target, error)
	Create(context.Context, authorization.Principal, storage.CreateInput) (storage.Target, error)
	Update(context.Context, authorization.Principal, string, storage.UpdateInput) (storage.Target, error)
	Delete(context.Context, authorization.Principal, string, int64) error
	Test(context.Context, authorization.Principal, storage.TestInput) (storage.TestResult, error)
}
type SharedVariables interface {
	List(context.Context, authorization.Principal, string, string, string) ([]sharedvar.VariableView, error)
	Upsert(context.Context, authorization.Principal, sharedvar.UpsertInput) (sharedvar.VariableView, error)
	Delete(context.Context, authorization.Principal, string, string, string, int64) error
	PreviewResolvedVariables(context.Context, authorization.Principal, string, string, string, string) (sharedvar.PreviewView, error)
}

// Services wires the domain services; each operation re-checks live permissions.
// Unwired services are not registered as fake tools. Catalog and Backups tools
// are skipped when their pointers are nil.
type Services struct {
	StorageTargets  StorageTargets
	SharedVariables SharedVariables
	NodeMetrics     victoria.NodeMetricStore
	Identity        Identity
	Workspaces      Workspaces
	Applications    Applications
	BuildSecrets    BuildSecrets
	RuntimeConfigs  RuntimeConfigs
	Sources         Sources
	Builds          Builds
	Deployments     Deployments
	RuntimeLogs     RuntimeLogReader
	GitSources      GitSources
	Inventory       Inventory
	Enrollment      Enrollment
	Audit           Audit
	OAuthAdmin      OAuthAdmin
	OIDCProviders   OIDCProviders
	Notifications   Notifications
	PlatformOps     PlatformOps
	Catalog         *catalogdomain.Service
	Backups         *backup.Service
}

// Compile-time checks guarantee MCP interfaces stay aligned with concrete domain services.
var (
	_ StorageTargets  = (*storage.Service)(nil)
	_ SharedVariables = (*sharedvar.Service)(nil)
	_ Applications    = (*application.Service)(nil)
	_ RuntimeConfigs  = (*runtimeconfigdomain.Service)(nil)
	_ Sources         = (*source.Service)(nil)
	_ Deployments     = (*deployment.Service)(nil)
	_ Inventory       = (*inventory.Service)(nil)
	_ OAuthAdmin      = (*oauth.Service)(nil)
	_ Notifications   = (*notification.Service)(nil)
	_ PlatformOps     = (*platformops.Service)(nil)
)

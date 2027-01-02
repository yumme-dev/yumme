package transport

import (
	"context"

	"errors"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/platformops"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"go.uber.org/zap"
)

// ClusterObserver 聚合控制面从 worker 网关只读获取的集群机器、系统组件与系统容器日志能力，
// 以及 BuildKit 缓存清理与平台自升级的中继入口；Upgrade* 字段来自启动配置，运行期不可变。
type ClusterObserver struct {
	ReadClusterMachines          func(string) (*platformv1.ClusterMachinesReport, time.Time)
	ReadSystemComponents         func(string) (*platformv1.SystemComponentsReport, time.Time)
	ReadSystemComponentLogs      func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error)
	ConfigureClusterMachineBuild func(context.Context, string, *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error)
	PruneBuildCache              func(context.Context, string, *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error)
	TriggerPlatformUpgrade       func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error)
	SystemStatusEnabled          bool
	// UpgradeImagePrefix 是平台自升级镜像仓库前缀；留空回退 buildinfo.DefaultPlatformImagePrefix。
	UpgradeImagePrefix string
	// UpgradeCheckDisabled 关闭在线新版本检查（离线部署）；不影响手动触发的升级。
	UpgradeCheckDisabled bool
	// UpgradeReleasesURL 覆盖 GitHub Releases API 地址（测试/镜像）；留空回退默认地址。
	UpgradeReleasesURL string
	// UpgradeHTTPClient 覆盖发布检查 HTTP 客户端（测试注入）；nil 时内置 5 秒超时客户端。
	UpgradeHTTPClient *http.Client
	// NodeMetrics 承载 GetClusterNodeMetrics 的节点指标存储（VictoriaMetrics
	// 客户端或内存回退）；nil 降级为空趋势（节点指标存储未启用）。
	NodeMetrics victoria.NodeMetricStore
	// PlatformOps 是装配层共享的 platformops.Service；非 nil 时 ConnectRPC 与
	// MCP 共用同一实例（多集群解析与发布缓存同源）。nil 时 PlatformOps() 按
	// 旧行为在 handler 上即时构建。
	PlatformOps *platformops.Service
}

type InventoryHandler struct {
	Service  *inventory.Service
	Log      *zap.Logger
	Observer ClusterObserver
	// upgradeMu 保护 latestRelease 的 10 分钟内存缓存；InventoryHandler 是单例，
	// 串行化网络抓取避免并发请求重复打发布源。
	upgradeMu    sync.Mutex
	upgradeCache *releaseSnapshot
}

// releaseSnapshot 是最近一次成功解析的发布源快照。
type releaseSnapshot struct {
	tag         string
	url         string
	publishedAt string
	fetchedAt   time.Time
}

func NewInventoryHandler(service *inventory.Service, log *zap.Logger, observer ClusterObserver, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewInventoryServiceHandler(&InventoryHandler{Service: service, Log: log, Observer: observer}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(256<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}
func inventoryError(log *zap.Logger, err error) error {
	if errors.Is(err, inventory.ErrNotReady) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return RPCError(log, err)
}
func clusterMessage(v inventory.ClusterView) *platformv1.Cluster {
	return &platformv1.Cluster{Id: v.ID, Name: v.Name, WorkerId: v.WorkerID, Status: v.Status, ClusterUid: v.ClusterUID, Os: v.OS, Arch: v.Arch, ConnectedAt: optionalTimestamp(v.ConnectedAt), LastSeen: optionalTimestamp(v.LastSeen), BuildReady: v.BuildReady, RuntimeReady: v.RuntimeReady, IngressReady: v.IngressReady, MetricsReady: v.MetricsReady, ReadinessReason: v.ReadinessReason, Capacity: int32(v.Capacity), ConcurrencyMode: v.ConcurrencyMode, AutoCapacity: int32(v.AutoCapacity), EffectiveCapacity: int32(v.EffectiveCapacity), Revision: v.Revision, HasActiveCertificate: v.HasActiveCertificate, HasUnrevokedCertificate: v.HasUnrevokedCertificate, CertificateExpired: v.CertificateExpired, CertificateNotYetValid: v.CertificateNotYetValid}
}
func registryMessage(v inventory.RegistryView) *platformv1.RegistryConnection {
	return &platformv1.RegistryConnection{Id: v.ID, Name: v.Name, Url: v.URL, RepositoryPrefix: v.RepositoryPrefix, Provider: v.Provider, IsBuiltin: v.IsBuiltin, CacheMode: v.CacheMode, Status: v.Status, CredentialConfigured: v.CredentialConfigured, Revision: v.Revision, VerifiedAt: optionalTimestamp(v.VerifiedAt)}
}
func executionResources(v inventory.Resources) *platformv1.ExecutionResources {
	return &platformv1.ExecutionResources{CpuMillis: v.CPUMillis, MemoryMib: v.MemoryMiB}
}
func summaryMessage(v inventory.ExecutionSummary) *platformv1.ExecutionSummary {
	return &platformv1.ExecutionSummary{PolicyRevision: v.PolicyRevision, Platform: v.Platform, ClusterId: v.ClusterID, ClusterName: v.ClusterName, ImageRepository: v.ImageRepository, DefaultDomain: v.DefaultDomain, ResourceDefault: executionResources(v.ResourceDefault), ResourceLimits: executionResources(v.ResourceLimits), AutoRecoveryEnabled: v.AutoRecoveryEnabled, Ready: v.Ready, Reason: v.Reason, EnvironmentId: v.EnvironmentID, EnvironmentSlug: v.EnvironmentSlug, DeploymentName: v.DeploymentName}
}
func environmentMessage(v inventory.EnvironmentView) *platformv1.Environment {
	e := &platformv1.Environment{
		Id:                  v.ID,
		Slug:                v.Slug,
		Name:                v.Name,
		Description:         v.Description,
		DefaultClusterId:    v.DefaultClusterID,
		DefaultClusterName:  v.DefaultClusterName,
		BuildClusterId:      v.BuildClusterID,
		RegistryId:          v.RegistryID,
		RepositoryPrefix:    v.RepositoryPrefix,
		BaseDomain:          v.BaseDomain,
		ResourceDefault:     executionResources(v.ResourceDefault),
		ResourceLimits:      executionResources(v.ResourceLimits),
		AutoRecoveryEnabled: v.AutoRecoveryEnabled,
		SortOrder:           v.SortOrder,
		IsDefault:           v.IsDefault,
		Revision:            v.Revision,
		CreatedAt:           timestamp(v.CreatedAt),
		UpdatedAt:           timestamp(v.UpdatedAt),
		Clusters:            make([]*platformv1.EnvironmentCluster, 0, len(v.Clusters)),
	}
	for _, c := range v.Clusters {
		e.Clusters = append(e.Clusters, &platformv1.EnvironmentCluster{ClusterId: c.ClusterID, ClusterName: c.ClusterName, IsDefault: c.IsDefault})
	}
	return e
}
func domainTLSSecretMessage(v inventory.DomainTLSView) *platformv1.DomainTLSSecret {
	return &platformv1.DomainTLSSecret{Domain: v.Domain, SecretName: v.SecretName}
}

// ListClusterMachines and the other machine/system surfaces delegate to the
// shared platformops.Service (ConnectRPC and MCP share one authorized
// implementation); soft reasons stay successful responses and typed failures
// map through platformOpsError.
func (h *InventoryHandler) ListClusterMachines(ctx context.Context, r *connect.Request[platformv1.ListClusterMachinesRequest]) (*connect.Response[platformv1.ListClusterMachinesResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().ListClusterMachines(ctx, principal, r.Msg.ClusterId)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}
func (h *InventoryHandler) ListClusters(ctx context.Context, r *connect.Request[platformv1.ListClustersRequest]) (*connect.Response[platformv1.ListClustersResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.ListClusters(ctx, p, int(r.Msg.Limit), r.Msg.Cursor)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	o := &platformv1.ListClustersResponse{NextCursor: v.NextCursor}
	for _, x := range v.Clusters {
		o.Clusters = append(o.Clusters, clusterMessage(x))
	}
	return connect.NewResponse(o), nil
}
func (h *InventoryHandler) GetCluster(ctx context.Context, r *connect.Request[platformv1.GetClusterRequest]) (*connect.Response[platformv1.GetClusterResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetCluster(ctx, p, r.Msg.ClusterId)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.GetClusterResponse{Cluster: clusterMessage(v)}), nil
}
func (h *InventoryHandler) CreateCluster(ctx context.Context, r *connect.Request[platformv1.CreateClusterRequest]) (*connect.Response[platformv1.CreateClusterResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.CreateCluster(ctx, p, inventory.ClusterInput{Name: r.Msg.Name, WorkerID: r.Msg.WorkerId, Capacity: int(r.Msg.Capacity), ConcurrencyMode: r.Msg.ConcurrencyMode})
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.CreateClusterResponse{Cluster: clusterMessage(v)}), nil
}
func (h *InventoryHandler) UpdateCluster(ctx context.Context, r *connect.Request[platformv1.UpdateClusterRequest]) (*connect.Response[platformv1.UpdateClusterResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.UpdateCluster(ctx, p, r.Msg.ClusterId, inventory.UpdateClusterInput{Name: r.Msg.Name, Status: r.Msg.Status, Capacity: int(r.Msg.Capacity), ConcurrencyMode: r.Msg.ConcurrencyMode, ExpectedRevision: r.Msg.ExpectedRevision})
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.UpdateClusterResponse{Cluster: clusterMessage(v)}), nil
}
func (h *InventoryHandler) ListRegistries(ctx context.Context, r *connect.Request[platformv1.ListRegistriesRequest]) (*connect.Response[platformv1.ListRegistriesResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.ListRegistries(ctx, p, int(r.Msg.Limit), r.Msg.Cursor)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	o := &platformv1.ListRegistriesResponse{NextCursor: v.NextCursor}
	for _, x := range v.Items {
		o.Registries = append(o.Registries, registryMessage(x))
	}
	return connect.NewResponse(o), nil
}
func (h *InventoryHandler) GetRegistry(ctx context.Context, r *connect.Request[platformv1.GetRegistryRequest]) (*connect.Response[platformv1.GetRegistryResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetRegistry(ctx, p, r.Msg.RegistryId)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.GetRegistryResponse{Registry: registryMessage(v)}), nil
}
func (h *InventoryHandler) CreateRegistry(ctx context.Context, r *connect.Request[platformv1.CreateRegistryRequest]) (*connect.Response[platformv1.CreateRegistryResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.CreateRegistry(ctx, p, inventory.RegistryInput{Name: r.Msg.Name, URL: r.Msg.Url, RepositoryPrefix: r.Msg.RepositoryPrefix, Username: r.Msg.Username, Password: r.Msg.Password, Provider: r.Msg.Provider, CacheMode: r.Msg.CacheMode})
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.CreateRegistryResponse{Registry: registryMessage(v)}), nil
}
func (h *InventoryHandler) UpdateRegistry(ctx context.Context, r *connect.Request[platformv1.UpdateRegistryRequest]) (*connect.Response[platformv1.UpdateRegistryResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.UpdateRegistry(ctx, p, r.Msg.RegistryId, inventory.UpdateRegistryInput{Name: r.Msg.Name, URL: r.Msg.Url, RepositoryPrefix: r.Msg.RepositoryPrefix, Status: r.Msg.Status, ExpectedRevision: r.Msg.ExpectedRevision, Username: r.Msg.Username, Password: r.Msg.Password, Provider: r.Msg.Provider, CacheMode: r.Msg.CacheMode})
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.UpdateRegistryResponse{Registry: registryMessage(v)}), nil
}
func (h *InventoryHandler) ResolveExecution(ctx context.Context, r *connect.Request[platformv1.ResolveExecutionRequest]) (*connect.Response[platformv1.ResolveExecutionResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	var v inventory.ExecutionSummary
	if r.Msg.Runtime {
		v, e = h.Service.ResolveRuntimeForSlot(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName, r.Msg.ExpectedPolicyRevision)
	} else {
		v, e = h.Service.ResolveBuildForEnv(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.ExpectedPolicyRevision)
	}
	if errors.Is(e, inventory.ErrNotReady) {
		if v.Reason == "" {
			v.Reason = e.Error()
		}
		return connect.NewResponse(&platformv1.ResolveExecutionResponse{Summary: summaryMessage(v)}), nil
	}
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.ResolveExecutionResponse{Summary: summaryMessage(v)}), nil
}

func (h *InventoryHandler) ListEnvironments(ctx context.Context, _ *connect.Request[platformv1.ListEnvironmentsRequest]) (*connect.Response[platformv1.ListEnvironmentsResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	items, e := h.Service.ListEnvironments(ctx, p)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	resp := &platformv1.ListEnvironmentsResponse{Environments: make([]*platformv1.Environment, 0, len(items))}
	for _, item := range items {
		resp.Environments = append(resp.Environments, environmentMessage(item))
	}
	return connect.NewResponse(resp), nil
}

func (h *InventoryHandler) CreateEnvironment(ctx context.Context, r *connect.Request[platformv1.CreateEnvironmentRequest]) (*connect.Response[platformv1.CreateEnvironmentResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	m := r.Msg
	input := inventory.CreateEnvironmentInput{
		Slug:                m.Slug,
		Name:                m.Name,
		Description:         m.Description,
		ClusterIDs:          m.ClusterIds,
		DefaultClusterID:    m.DefaultClusterId,
		BuildClusterID:      m.BuildClusterId,
		RegistryID:          m.RegistryId,
		RepositoryPrefix:    m.RepositoryPrefix,
		BaseDomain:          m.BaseDomain,
		AutoRecoveryEnabled: m.AutoRecoveryEnabled,
		SortOrder:           m.SortOrder,
		IsDefault:           m.IsDefault,
	}
	if m.ResourceDefault != nil {
		input.ResourceDefault = inventory.Resources{CPUMillis: m.ResourceDefault.CpuMillis, MemoryMiB: m.ResourceDefault.MemoryMib}
	}
	if m.ResourceLimits != nil {
		input.ResourceLimits = inventory.Resources{CPUMillis: m.ResourceLimits.CpuMillis, MemoryMiB: m.ResourceLimits.MemoryMib}
	}
	v, e := h.Service.CreateEnvironment(ctx, p, input)
	if e != nil {
		if errors.Is(e, authorization.ErrConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("环境标识已存在"))
		}
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.CreateEnvironmentResponse{Environment: environmentMessage(v)}), nil
}

func (h *InventoryHandler) UpdateEnvironment(ctx context.Context, r *connect.Request[platformv1.UpdateEnvironmentRequest]) (*connect.Response[platformv1.UpdateEnvironmentResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	m := r.Msg
	input := inventory.UpdateEnvironmentInput{
		Name:                m.Name,
		Description:         m.Description,
		ClusterIDs:          m.ClusterIds,
		DefaultClusterID:    m.DefaultClusterId,
		BuildClusterID:      m.BuildClusterId,
		RegistryID:          m.RegistryId,
		RepositoryPrefix:    m.RepositoryPrefix,
		BaseDomain:          m.BaseDomain,
		AutoRecoveryEnabled: m.AutoRecoveryEnabled,
		SortOrder:           m.SortOrder,
		ExpectedRevision:    m.ExpectedRevision,
	}
	if m.ResourceDefault != nil {
		input.ResourceDefault = inventory.Resources{CPUMillis: m.ResourceDefault.CpuMillis, MemoryMiB: m.ResourceDefault.MemoryMib}
	}
	if m.ResourceLimits != nil {
		input.ResourceLimits = inventory.Resources{CPUMillis: m.ResourceLimits.CpuMillis, MemoryMiB: m.ResourceLimits.MemoryMib}
	}
	v, e := h.Service.UpdateEnvironment(ctx, p, m.EnvironmentId, input)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.UpdateEnvironmentResponse{Environment: environmentMessage(v)}), nil
}

func (h *InventoryHandler) DeleteEnvironment(ctx context.Context, r *connect.Request[platformv1.DeleteEnvironmentRequest]) (*connect.Response[platformv1.DeleteEnvironmentResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	if e := h.Service.DeleteEnvironment(ctx, p, r.Msg.EnvironmentId); e != nil {
		if errors.Is(e, authorization.ErrConflict) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, e)
		}
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.DeleteEnvironmentResponse{}), nil
}

func (h *InventoryHandler) SetDefaultEnvironment(ctx context.Context, r *connect.Request[platformv1.SetDefaultEnvironmentRequest]) (*connect.Response[platformv1.SetDefaultEnvironmentResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.SetDefaultEnvironment(ctx, p, r.Msg.EnvironmentId)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.SetDefaultEnvironmentResponse{Environment: environmentMessage(v)}), nil
}

func (h *InventoryHandler) SetDomainTLSSecret(ctx context.Context, r *connect.Request[platformv1.SetDomainTLSSecretRequest]) (*connect.Response[platformv1.SetDomainTLSSecretResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.SetDomainTLSSecret(ctx, p, r.Msg.Domain, r.Msg.SecretName)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.SetDomainTLSSecretResponse{Binding: domainTLSSecretMessage(v)}), nil
}

func (h *InventoryHandler) GetDomainTLSSecret(ctx context.Context, r *connect.Request[platformv1.GetDomainTLSSecretRequest]) (*connect.Response[platformv1.GetDomainTLSSecretResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetDomainTLSSecret(ctx, p, r.Msg.Domain)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.GetDomainTLSSecretResponse{Binding: domainTLSSecretMessage(v)}), nil
}

func (h *InventoryHandler) VerifyRegistry(ctx context.Context, r *connect.Request[platformv1.VerifyRegistryRequest]) (*connect.Response[platformv1.VerifyRegistryResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	registry, probe, ok, e := h.Service.VerifyRegistry(ctx, p, r.Msg.RegistryId, r.Msg.ExpectedRevision, r.Msg.ReadReference)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	response := &platformv1.VerifyRegistryResponse{Ok: ok, Message: probe.Message, NetworkReachable: probe.NetworkReachable, AuthenticationAccepted: probe.AuthenticationAccepted, ReadVerified: probe.ReadVerified, CheckedAt: timestamp(probe.CheckedAt)}
	if ok {
		response.Registry = registryMessage(registry)
	}
	return connect.NewResponse(response), nil
}

func runtimeSettingMessage(v inventory.SettingView) *platformv1.RuntimeSetting {
	return &platformv1.RuntimeSetting{AuditRetentionDays: v.AuditRetentionDays, OauthEnabled: v.OAuthEnabled, OauthOfflineMaxDays: v.OAuthOfflineMaxDays, Revision: v.Revision, UpdatedAt: timestamp(v.UpdatedAt)}
}

func (h *InventoryHandler) GetRuntimeSetting(ctx context.Context, r *connect.Request[platformv1.GetRuntimeSettingRequest]) (*connect.Response[platformv1.GetRuntimeSettingResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetSetting(ctx, p)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	setting := runtimeSettingMessage(v)
	return connect.NewResponse(&platformv1.GetRuntimeSettingResponse{Setting: setting}), nil
}

func (h *InventoryHandler) UpdateRuntimeSetting(ctx context.Context, r *connect.Request[platformv1.UpdateRuntimeSettingRequest]) (*connect.Response[platformv1.UpdateRuntimeSettingResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.UpdateSetting(ctx, p, inventory.SettingInput{AuditRetentionDays: r.Msg.AuditRetentionDays, OAuthEnabled: r.Msg.OauthEnabled, OAuthOfflineMaxDays: r.Msg.OauthOfflineMaxDays}, r.Msg.ExpectedRevision)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	setting := runtimeSettingMessage(v)
	return connect.NewResponse(&platformv1.UpdateRuntimeSettingResponse{Setting: setting}), nil
}

func (h *InventoryHandler) ListSystemComponents(ctx context.Context, r *connect.Request[platformv1.ListSystemComponentsRequest]) (*connect.Response[platformv1.ListSystemComponentsResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().ListSystemComponents(ctx, principal, "")
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

func (h *InventoryHandler) ReadSystemComponentLogs(ctx context.Context, r *connect.Request[platformv1.ReadSystemComponentLogsRequest]) (*connect.Response[platformv1.ReadSystemComponentLogsResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().ReadSystemComponentLogs(ctx, principal, r.Msg)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

// ConfigureClusterMachineBuild delegates to the shared platformops.Service:
// the full request (machine identity, build role, concurrency and the
// explicit cluster_id / expected_node_uid guards) is forwarded verbatim and
// worker-reported failures map through platformOpsError.
func (h *InventoryHandler) ConfigureClusterMachineBuild(ctx context.Context, r *connect.Request[platformv1.ConfigureClusterMachineBuildRequest]) (*connect.Response[platformv1.ConfigureClusterMachineBuildResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().ConfigureClusterMachineBuild(ctx, p, r.Msg)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

// DeleteRegistry removes one registry connection guarded by its expected
// revision; stale revisions surface as conflict so the console can refresh.
func (h *InventoryHandler) DeleteRegistry(ctx context.Context, req *connect.Request[platformv1.DeleteRegistryRequest]) (*connect.Response[platformv1.DeleteRegistryResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if err := h.Service.DeleteRegistry(ctx, p, req.Msg.RegistryId, req.Msg.ExpectedRevision); err != nil {
		return nil, inventoryError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteRegistryResponse{}), nil
}

// GetClusterNodeMetrics returns the persisted node metric trend of one
// cluster machine; a nil NodeMetrics store (storage disabled) degrades to an
// empty trend instead of an error.
func (h *InventoryHandler) GetClusterNodeMetrics(ctx context.Context, req *connect.Request[platformv1.GetClusterNodeMetricsRequest]) (*connect.Response[platformv1.GetClusterNodeMetricsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	samples, err := h.Service.QueryClusterNodeMetrics(ctx, p, h.Observer.NodeMetrics, req.Msg.ClusterId, req.Msg.MachineName, req.Msg.Window)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	points := make([]*platformv1.ClusterMachineUsage, 0, len(samples))
	for _, sample := range samples {
		points = append(points, &platformv1.ClusterMachineUsage{
			CpuUtilization:       sample.CPUUtilization,
			MemoryUsedBytes:      sample.MemoryUsedBytes,
			MemoryCapacityBytes:  sample.MemoryCapacityBytes,
			DiskUsedBytes:        sample.DiskUsedBytes,
			DiskCapacityBytes:    sample.DiskCapacityBytes,
			NetworkRxBytesPerSec: sample.NetworkRxBytesPerSec,
			NetworkTxBytesPerSec: sample.NetworkTxBytesPerSec,
			SampledAt:            sample.SampledAt.UTC().Format(time.RFC3339),
		})
	}
	return connect.NewResponse(&platformv1.GetClusterNodeMetricsResponse{Points: points}), nil
}

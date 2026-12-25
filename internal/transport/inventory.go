package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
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
	return &platformv1.Cluster{Id: v.ID, Name: v.Name, WorkerId: v.WorkerID, Status: v.Status, ClusterUid: v.ClusterUID, Os: v.OS, Arch: v.Arch, ConnectedAt: optionalTimestamp(v.ConnectedAt), LastSeen: optionalTimestamp(v.LastSeen), BuildReady: v.BuildReady, RuntimeReady: v.RuntimeReady, IngressReady: v.IngressReady, MetricsReady: v.MetricsReady, ReadinessReason: v.ReadinessReason, Capacity: int32(v.Capacity), ConcurrencyMode: v.ConcurrencyMode, AutoCapacity: int32(v.AutoCapacity), EffectiveCapacity: int32(v.EffectiveCapacity), Revision: v.Revision}
}
func registryMessage(v inventory.RegistryView) *platformv1.RegistryConnection {
	return &platformv1.RegistryConnection{Id: v.ID, Name: v.Name, Url: v.URL, RepositoryPrefix: v.RepositoryPrefix, Status: v.Status, CredentialConfigured: v.CredentialConfigured, Revision: v.Revision, VerifiedAt: optionalTimestamp(v.VerifiedAt)}
}
func executionResources(v inventory.Resources) *platformv1.ExecutionResources {
	return &platformv1.ExecutionResources{CpuMillis: v.CPUMillis, MemoryMib: v.MemoryMiB}
}
func policyMessage(v inventory.PolicyView) *platformv1.ExecutionPolicy {
	return &platformv1.ExecutionPolicy{Revision: v.Revision, BuildClusterId: v.BuildClusterID, RuntimeClusterId: v.RuntimeClusterID, RegistryId: v.RegistryID, RepositoryPrefix: v.RepositoryPrefix, BaseDomain: v.BaseDomain, ResourceDefault: executionResources(v.ResourceDefault), ResourceLimits: executionResources(v.ResourceLimits), AutoRecoveryEnabled: v.AutoRecoveryEnabled, CreatedAt: timestamp(v.CreatedAt)}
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
func (h *InventoryHandler) ListClusterMachines(ctx context.Context, _ *connect.Request[platformv1.ListClusterMachinesRequest]) (*connect.Response[platformv1.ListClusterMachinesResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	policy, err := h.Service.GetPolicy(ctx, principal, 0)
	result := &platformv1.ListClusterMachinesResponse{}
	if errors.Is(err, authorization.ErrNotFound) {
		result.Reason = "请先配置平台运行节点。"
		return connect.NewResponse(result), nil
	}
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if h.Observer.ReadClusterMachines == nil {
		result.Reason = "控制面尚未启用 worker 网关。"
		return connect.NewResponse(result), nil
	}
	report, observed := h.Observer.ReadClusterMachines(policy.RuntimeClusterID)
	switch {
	case report == nil:
		result.Reason = "等待策略运行节点的 worker 上报集群机器。"
	case report.ErrorCode == "FORBIDDEN":
		result.Reason = "worker 缺少 Kubernetes 节点列表的只读权限。"
	case report.ErrorCode == "UNAVAILABLE":
		result.Reason = "worker 暂时无法读取 Kubernetes 节点列表。"
	default:
		result.Machines, result.Truncated = report.Machines, report.Truncated
		result.ObservedAt = timestamp(observed)
	}
	return connect.NewResponse(result), nil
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
	v, e := h.Service.CreateRegistry(ctx, p, inventory.RegistryInput{Name: r.Msg.Name, URL: r.Msg.Url, RepositoryPrefix: r.Msg.RepositoryPrefix, Username: r.Msg.Username, Password: r.Msg.Password})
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
	v, e := h.Service.UpdateRegistry(ctx, p, r.Msg.RegistryId, inventory.UpdateRegistryInput{Name: r.Msg.Name, URL: r.Msg.Url, RepositoryPrefix: r.Msg.RepositoryPrefix, Status: r.Msg.Status, ExpectedRevision: r.Msg.ExpectedRevision, Username: r.Msg.Username, Password: r.Msg.Password})
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.UpdateRegistryResponse{Registry: registryMessage(v)}), nil
}
func (h *InventoryHandler) GetExecutionPolicy(ctx context.Context, r *connect.Request[platformv1.GetExecutionPolicyRequest]) (*connect.Response[platformv1.GetExecutionPolicyResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetPolicy(ctx, p, r.Msg.Revision)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.GetExecutionPolicyResponse{Policy: policyMessage(v)}), nil
}
func (h *InventoryHandler) SaveExecutionPolicy(ctx context.Context, r *connect.Request[platformv1.SaveExecutionPolicyRequest]) (*connect.Response[platformv1.SaveExecutionPolicyResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	m := r.Msg
	i := inventory.PolicyInput{BuildClusterID: m.BuildClusterId, RuntimeClusterID: m.RuntimeClusterId, RegistryID: m.RegistryId, RepositoryPrefix: m.RepositoryPrefix, BaseDomain: m.BaseDomain, ExpectedRevision: m.ExpectedRevision, AutoRecoveryEnabled: m.AutoRecoveryEnabled}
	if m.ResourceDefault != nil {
		i.ResourceDefault = inventory.Resources{CPUMillis: m.ResourceDefault.CpuMillis, MemoryMiB: m.ResourceDefault.MemoryMib}
	}
	if m.ResourceLimits != nil {
		i.ResourceLimits = inventory.Resources{CPUMillis: m.ResourceLimits.CpuMillis, MemoryMiB: m.ResourceLimits.MemoryMib}
	}
	v, e := h.Service.SavePolicy(ctx, p, i)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.SaveExecutionPolicyResponse{Policy: policyMessage(v)}), nil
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

// runtimeSettingMessage projects one grouped runtime setting; value_json is
// the JSON object form of the domain's map value.
func runtimeSettingMessage(v inventory.SettingView) (*platformv1.RuntimeSetting, error) {
	raw, err := json.Marshal(v.Value)
	if err != nil {
		return nil, err
	}
	return &platformv1.RuntimeSetting{GroupKey: v.GroupKey, ValueJson: string(raw), HasSecrets: v.HasSecrets, Revision: v.Revision, UpdatedAt: timestamp(v.UpdatedAt)}, nil
}

func (h *InventoryHandler) GetRuntimeSetting(ctx context.Context, r *connect.Request[platformv1.GetRuntimeSettingRequest]) (*connect.Response[platformv1.GetRuntimeSettingResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	v, e := h.Service.GetSetting(ctx, p, r.Msg.GroupKey)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	setting, e := runtimeSettingMessage(v)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.GetRuntimeSettingResponse{Setting: setting}), nil
}

func (h *InventoryHandler) UpdateRuntimeSetting(ctx context.Context, r *connect.Request[platformv1.UpdateRuntimeSettingRequest]) (*connect.Response[platformv1.UpdateRuntimeSettingResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	var value map[string]any
	if r.Msg.ValueJson != "" {
		decoder := json.NewDecoder(strings.NewReader(r.Msg.ValueJson))
		decoder.UseNumber()
		if e := decoder.Decode(&value); e != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("value_json 必须是 JSON 对象"))
		}
		if decoder.More() || value == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("value_json 必须是 JSON 对象"))
		}
	}
	v, e := h.Service.UpdateSetting(ctx, p, r.Msg.GroupKey, value, r.Msg.Secrets, r.Msg.ClearSecrets, r.Msg.ExpectedRevision)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	setting, e := runtimeSettingMessage(v)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.UpdateRuntimeSettingResponse{Setting: setting}), nil
}

func (h *InventoryHandler) ListSystemComponents(ctx context.Context, _ *connect.Request[platformv1.ListSystemComponentsRequest]) (*connect.Response[platformv1.ListSystemComponentsResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	policy, err := h.Service.GetPolicy(ctx, principal, 0)
	result := &platformv1.ListSystemComponentsResponse{}
	if !h.Observer.SystemStatusEnabled && (err == nil || errors.Is(err, authorization.ErrNotFound)) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前实例已关闭系统组件观测"))
	}
	if errors.Is(err, authorization.ErrNotFound) {
		result.Reason = "请先配置平台运行节点。"
		return connect.NewResponse(result), nil
	}
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if h.Observer.ReadSystemComponents == nil {
		result.Reason = "控制面尚未启用 worker 网关。"
		return connect.NewResponse(result), nil
	}
	report, observed := h.Observer.ReadSystemComponents(policy.RuntimeClusterID)
	switch {
	case report == nil:
		result.Reason = "等待策略运行节点的 worker 上报系统组件状态。"
	case report.ErrorCode == "FORBIDDEN":
		result.Reason = "worker 缺少读取系统组件 Pod 列表的只读权限。"
	case report.ErrorCode == "UNAVAILABLE":
		result.Reason = "worker 暂时无法读取系统组件 Pod 列表。"
	default:
		result.Components, result.Truncated = report.Components, report.Truncated
		result.ObservedAt = timestamp(observed)
	}
	return connect.NewResponse(result), nil
}

func (h *InventoryHandler) ReadSystemComponentLogs(ctx context.Context, r *connect.Request[platformv1.ReadSystemComponentLogsRequest]) (*connect.Response[platformv1.ReadSystemComponentLogsResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	policy, err := h.Service.GetPolicy(ctx, principal, 0)
	if !h.Observer.SystemStatusEnabled && (err == nil || errors.Is(err, authorization.ErrNotFound)) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前实例已关闭系统组件观测"))
	}
	if errors.Is(err, authorization.ErrNotFound) {
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "请先配置平台运行节点。"}), nil
	}
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if !workerprotocol.AllowedSystemNamespace(r.Msg.Namespace) || !workerprotocol.ValidKubeObjectName(r.Msg.PodName) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("仅允许查看平台白名单系统组件的日志"))
	}
	if r.Msg.Container != "" && !workerprotocol.ValidKubeObjectName(r.Msg.Container) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("容器名格式无效"))
	}
	if h.Observer.ReadSystemComponentLogs == nil {
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "控制面尚未启用 worker 网关。"}), nil
	}
	resp, err := h.Observer.ReadSystemComponentLogs(ctx, policy.RuntimeClusterID, &platformv1.WorkerSystemLogRequest{
		Namespace: r.Msg.Namespace,
		PodName:   r.Msg.PodName,
		Container: r.Msg.Container,
		TailLines: r.Msg.TailLines,
		Previous:  r.Msg.Previous,
	})
	if err != nil {
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "当前运行节点的 worker 尚未在线或读取超时，请稍后重试。"}), nil
	}
	switch resp.GetErrorCode() {
	case "FORBIDDEN":
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "目标组件不在只读日志白名单内，或 worker 缺少 pods/log 只读权限。"}), nil
	case "NOT_FOUND":
		if r.Msg.Previous {
			return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "该容器尚无上次退出的历史日志。"}), nil
		}
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "目标 Pod 或容器不存在（可能已重建，请刷新组件列表）。"}), nil
	case "UNAVAILABLE":
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{Reason: "暂时无法读取该组件日志，请稍后重试。"}), nil
	default:
		return connect.NewResponse(&platformv1.ReadSystemComponentLogsResponse{
			Content:   string(resp.GetContent()),
			Truncated: resp.GetTruncated(),
		}), nil
	}
}

// ConfigureClusterMachineBuild relays a global admin's build role and
// concurrency configuration for one cluster machine onto the policy runtime
// cluster's live worker mTLS stream, maps worker-reported failures onto Connect
// error codes, and audits the change after the worker confirmed it.
func (h *InventoryHandler) ConfigureClusterMachineBuild(ctx context.Context, r *connect.Request[platformv1.ConfigureClusterMachineBuildRequest]) (*connect.Response[platformv1.ConfigureClusterMachineBuildResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, inventoryError(h.Log, e)
	}
	m := r.Msg
	machineName := strings.TrimSpace(m.MachineName)
	if machineName == "" || len(machineName) > 253 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("machine_name 不能为空且长度不能超过 253 字符"))
	}
	if !buildconcurrency.ValidBuildRole(m.BuildRole) || !buildconcurrency.ValidConcurrencyMode(m.ConcurrencyMode) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("build_role 必须是 NONE/SHARED/DEDICATED，concurrency_mode 必须是 AUTO/MANUAL"))
	}
	manual := int(m.ManualConcurrency)
	if manual < 0 || manual > buildconcurrency.MaxManualConcurrency {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("manual_concurrency 必须在 0..32 之间"))
	}
	if m.BuildRole != buildconcurrency.RoleNone && m.ConcurrencyMode == buildconcurrency.ModeManual && manual < 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("MANUAL 模式必须提供 1..32 的 manual_concurrency"))
	}
	runtimeClusterID, err := h.Service.RequireAdminForMachineBuildConfig(ctx, p)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if h.Observer.ConfigureClusterMachineBuild == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("控制面尚未启用 worker 网关。"))
	}
	resp, err := h.Observer.ConfigureClusterMachineBuild(ctx, runtimeClusterID, &platformv1.WorkerMachineBuildConfigRequest{MachineName: machineName, BuildRole: m.BuildRole, ConcurrencyMode: m.ConcurrencyMode, ManualConcurrency: m.ManualConcurrency})
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return nil, connect.NewError(connect.CodeCanceled, err)
		case errors.Is(err, context.DeadlineExceeded):
			return nil, connect.NewError(connect.CodeDeadlineExceeded, err)
		default:
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("运行节点的 worker 尚未在线或响应超时，请稍后重试。"))
		}
	}
	switch resp.GetErrorCode() {
	case "FORBIDDEN":
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝修改该机器的构建配置："+resp.GetMessage()))
	case "NOT_FOUND":
		return nil, connect.NewError(connect.CodeNotFound, errors.New("目标机器不存在或已从集群移除："+resp.GetMessage()))
	case "INVALID_ARGUMENT":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("worker 拒绝无效的构建配置："+resp.GetMessage()))
	case "UNAVAILABLE":
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("worker 暂时无法应用构建配置，请稍后重试。"))
	}
	if resp.GetMachine() == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("worker 未返回应用后的机器快照，请稍后重试。"))
	}
	if err := h.Service.RecordMachineBuildConfigAudit(ctx, p, machineName, m.BuildRole, m.ConcurrencyMode, manual); err != nil {
		return nil, inventoryError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ConfigureClusterMachineBuildResponse{Machine: resp.GetMachine()}), nil
}

package mcp

import (
	"context"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/lib/naming"
)

type executionResolveInput struct {
	appTarget
	EnvironmentID          string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	ExpectedPolicyRevision int64  `json:"expectedPolicyRevision,omitempty" jsonschema:"可选，0 或省略返回当前最新平台策略版本"`
	Runtime                bool   `json:"runtime,omitempty" jsonschema:"false 解析构建策略，true 解析运行策略"`
}

type auditListInput struct {
	WorkspaceID string `json:"workspaceId,omitempty" jsonschema:"留空查看全局审计（仅全局管理员），传入工作空间 ID 查看空间审计"`
	pageInput
}

type userStatusInput struct {
	UserID string `json:"userId" jsonschema:"目标用户 ID"`
	Status string `json:"status" jsonschema:"用户状态：ACTIVE 或 DISABLED"`
}

type userInstanceAdminInput struct {
	UserID        string `json:"userId" jsonschema:"目标用户 ID"`
	InstanceAdmin bool   `json:"instanceAdmin" jsonschema:"是否授予全局管理员身份"`
}

type userIDInput struct {
	UserID string `json:"userId" jsonschema:"目标用户 ID"`
}

// userCreateInput provisions a passwordless account; the one-time activation
// token returned by the domain is the only way to set the initial password.
type userCreateInput struct {
	Username      string `json:"username" jsonschema:"新用户用户名（小写字母开头，仅小写字母/数字/下划线/连字符）"`
	InstanceAdmin bool   `json:"instanceAdmin,omitempty" jsonschema:"是否同时授予全局管理员身份"`
}

type clusterIDInput struct {
	ClusterID string `json:"clusterId" jsonschema:"执行集群 ID"`
}

type clusterCreateInput struct {
	Name            string `json:"name"`
	WorkerID        string `json:"workerId"`
	Capacity        int    `json:"capacity"`
	ConcurrencyMode string `json:"concurrencyMode,omitempty" jsonschema:"并发模式：留空为 AUTO，或 MANUAL"`
}

type clusterUpdateInput struct {
	ClusterID        string `json:"clusterId"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	Capacity         int    `json:"capacity"`
	ConcurrencyMode  string `json:"concurrencyMode,omitempty" jsonschema:"留空保持当前并发模式，否则为 AUTO 或 MANUAL"`
	ExpectedRevision int64  `json:"expectedRevision"`
}

type workerCertRevokeInput struct {
	Serial string `json:"serial" jsonschema:"Worker 证书序列号"`
}

type nodeMetricsInput struct {
	ClusterID   string `json:"clusterId"`
	MachineName string `json:"machineName,omitempty"`
	Window      string `json:"window,omitempty"`
}

type registryIDInput struct {
	RegistryID string `json:"registryId"`
}

type registryCreateInput struct {
	Provider         string `json:"provider,omitempty"`
	CacheMode        string `json:"cacheMode,omitempty"`
	Name             string `json:"name"`
	URL              string `json:"url"`
	RepositoryPrefix string `json:"repositoryPrefix,omitempty"`
	Username         string `json:"username,omitempty"`
	Password         string `json:"password,omitempty"`
}

type registryUpdateInput struct {
	Provider         string  `json:"provider,omitempty"`
	CacheMode        string  `json:"cacheMode,omitempty"`
	RegistryID       string  `json:"registryId"`
	Name             string  `json:"name"`
	URL              string  `json:"url"`
	RepositoryPrefix string  `json:"repositoryPrefix,omitempty"`
	Status           string  `json:"status"`
	ExpectedRevision int64   `json:"expectedRevision"`
	Username         *string `json:"username,omitempty"`
	Password         *string `json:"password,omitempty"`
}

type registryDeleteInput struct {
	RegistryID       string `json:"registryId"`
	ExpectedRevision int64  `json:"expectedRevision"`
}

type registryVerifyInput struct {
	RegistryID       string `json:"registryId"`
	ExpectedRevision int64  `json:"expectedRevision"`
	ReadReference    string `json:"readReference,omitempty"`
}

type settingUpdateInput struct {
	OAuthEnabled        *bool `json:"oauthEnabled" jsonschema:"是否允许 OAuth 授权与 OIDC 登录"`
	OAuthOfflineMaxDays int32 `json:"oauthOfflineMaxDays" jsonschema:"新建离线授权天数上限（1～30）"`
	AuditRetentionDays  int32 `json:"auditRetentionDays" jsonschema:"审计保留天数，取值 1 到 36500"`
	ExpectedRevision    int64 `json:"expectedRevision" jsonschema:"乐观锁版本号，首建传 0"`
}

type domainTLSGetInput struct {
	Domain string `json:"domain"`
}

type domainTLSSetInput struct {
	Domain        string `json:"domain"`
	TLSSecretName string `json:"tlsSecretName"`
}

type oauthClientRegisterInput struct {
	ClientID     string   `json:"clientId"`
	Name         string   `json:"name"`
	RedirectURIs []string `json:"redirectUris"`
	Scopes       []string `json:"scopes,omitempty"`
	Resources    []string `json:"resources"`
}

type oauthClientActiveInput struct {
	ClientID string `json:"clientId"`
	Active   bool   `json:"active"`
}

// environmentResourcesInput carries one resource default/limit pair; zero
// values mean "let the domain apply its defaults".
type environmentResourcesInput struct {
	CPUMillis int64 `json:"cpuMillis" jsonschema:"CPU 毫核"`
	MemoryMiB int64 `json:"memoryMiB" jsonschema:"内存 MiB"`
}

func (r environmentResourcesInput) resources() inventory.Resources {
	return inventory.Resources{CPUMillis: r.CPUMillis, MemoryMiB: r.MemoryMiB}
}

type environmentCreateInput struct {
	Slug                string                    `json:"slug" jsonschema:"环境标识（slug），小写字母开头、最长 20 位，创建后不可修改"`
	Name                string                    `json:"name" jsonschema:"环境显示名称"`
	Description         string                    `json:"description,omitempty" jsonschema:"可选环境说明"`
	ClusterIDs          []string                  `json:"clusterIds" jsonschema:"绑定的运行集群 ID 列表（至少一个，去重）"`
	DefaultClusterID    string                    `json:"defaultClusterId" jsonschema:"默认运行集群 ID，必须是 clusterIds 之一"`
	BuildClusterID      string                    `json:"buildClusterId,omitempty" jsonschema:"可选构建集群 ID；留空使用默认集群构建"`
	RegistryID          string                    `json:"registryId" jsonschema:"构建推送的目标镜像仓库 ID（由全局管理员统一指定）"`
	RepositoryPrefix    string                    `json:"repositoryPrefix,omitempty" jsonschema:"可选镜像路径前缀"`
	BaseDomain          string                    `json:"baseDomain,omitempty" jsonschema:"可选环境基础域名；留空使用实例默认域名"`
	ResourceDefault     environmentResourcesInput `json:"resourceDefault,omitempty" jsonschema:"可选资源默认值；默认/上限均省略时使用平台默认"`
	ResourceLimits      environmentResourcesInput `json:"resourceLimits,omitempty" jsonschema:"可选资源上限"`
	AutoRecoveryEnabled bool                      `json:"autoRecoveryEnabled,omitempty" jsonschema:"是否启用运行时自动恢复"`
	SortOrder           int32                     `json:"sortOrder,omitempty" jsonschema:"可选显示排序（正整数，缺省排最后）"`
	IsDefault           bool                      `json:"isDefault,omitempty" jsonschema:"是否同时设为默认环境"`
}

type environmentUpdateInput struct {
	EnvironmentID       string                    `json:"environmentId" jsonschema:"目标环境 ID 或标识（slug）"`
	Name                string                    `json:"name" jsonschema:"环境显示名称"`
	Description         string                    `json:"description,omitempty" jsonschema:"环境说明"`
	ClusterIDs          []string                  `json:"clusterIds" jsonschema:"绑定的运行集群 ID 列表（整体替换，至少一个；解绑仍有运行状态的集群会被拒绝）"`
	DefaultClusterID    string                    `json:"defaultClusterId" jsonschema:"默认运行集群 ID，必须是 clusterIds 之一"`
	BuildClusterID      string                    `json:"buildClusterId,omitempty" jsonschema:"可选构建集群 ID；留空使用默认集群构建"`
	RegistryID          string                    `json:"registryId" jsonschema:"构建推送的目标镜像仓库 ID"`
	RepositoryPrefix    string                    `json:"repositoryPrefix,omitempty" jsonschema:"镜像路径前缀"`
	BaseDomain          string                    `json:"baseDomain,omitempty" jsonschema:"环境基础域名；留空使用实例默认域名"`
	ResourceDefault     environmentResourcesInput `json:"resourceDefault,omitempty" jsonschema:"资源默认值"`
	ResourceLimits      environmentResourcesInput `json:"resourceLimits,omitempty" jsonschema:"资源上限"`
	AutoRecoveryEnabled bool                      `json:"autoRecoveryEnabled,omitempty" jsonschema:"是否启用运行时自动恢复"`
	SortOrder           int32                     `json:"sortOrder,omitempty" jsonschema:"显示排序（正整数）"`
	ExpectedRevision    int64                     `json:"expectedRevision" jsonschema:"乐观锁：当前 revision"`
}

type environmentIDInput struct {
	EnvironmentID string `json:"environmentId" jsonschema:"目标环境 ID 或标识（slug）"`
}

type externalIdentityBindInput struct {
	ProviderName string `json:"providerName" jsonschema:"OIDC 提供商协议名（oidc_provider_list 中的 name）"`
	Subject      string `json:"subject" jsonschema:"IdP 签发的稳定主体标识（sub）"`
	UserID       string `json:"userId" jsonschema:"要绑定的本实例用户 ID"`
}

type oidcProviderCreateInput struct {
	Name          string   `json:"name" jsonschema:"协议标识名，创建后不可修改，用于登录路由"`
	DisplayName   string   `json:"displayName,omitempty" jsonschema:"登录页展示名"`
	Issuer        string   `json:"issuer" jsonschema:"IdP 发现地址（https）"`
	ClientID      string   `json:"clientId" jsonschema:"IdP 签发的客户端 ID"`
	ClientSecret  string   `json:"clientSecret,omitempty" jsonschema:"IdP 客户端密钥，服务端加密落库且不再返回"`
	Scopes        []string `json:"scopes,omitempty" jsonschema:"授权 scope 列表，留空使用 IdP 默认"`
	Enabled       bool     `json:"enabled,omitempty" jsonschema:"是否立即启用该登录方式"`
	AutoProvision bool     `json:"autoProvision,omitempty" jsonschema:"首次 OIDC 登录是否自动建号"`
}

// oidcProviderUpdateInput maps the domain's partial update: omitted fields
// keep the stored value, and the protocol name is immutable.
type oidcProviderUpdateInput struct {
	ProviderID    string   `json:"providerId" jsonschema:"OIDC 提供商行 ID"`
	DisplayName   *string  `json:"displayName,omitempty" jsonschema:"留空保持当前值"`
	Issuer        *string  `json:"issuer,omitempty" jsonschema:"留空保持当前值"`
	ClientID      *string  `json:"clientId,omitempty" jsonschema:"留空保持当前值"`
	ClientSecret  *string  `json:"clientSecret,omitempty" jsonschema:"新的客户端密钥，留空保持当前值"`
	Scopes        []string `json:"scopes,omitempty" jsonschema:"整体替换授权 scope；留空保持当前值"`
	Enabled       *bool    `json:"enabled,omitempty" jsonschema:"留空保持当前值"`
	AutoProvision *bool    `json:"autoProvision,omitempty" jsonschema:"留空保持当前值"`
}

type oidcProviderIDInput struct {
	ProviderID string `json:"providerId" jsonschema:"OIDC 提供商行 ID"`
}

// oidcProviderView is the MCP projection of one OIDC provider row; the client
// secret never appears here, not even as a configured flag.
type oidcProviderView struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	DisplayName   string   `json:"displayName"`
	Issuer        string   `json:"issuer"`
	ClientID      string   `json:"clientId"`
	Scopes        []string `json:"scopes"`
	Enabled       bool     `json:"enabled"`
	AutoProvision bool     `json:"autoProvision"`
	CreatedAt     string   `json:"createdAt"`
	UpdatedAt     string   `json:"updatedAt"`
}

func toOIDCProviderView(v oauth.OIDCProviderView) oidcProviderView {
	scopes := v.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	return oidcProviderView{
		ID: v.ID, Name: v.Name, DisplayName: v.DisplayName, Issuer: v.Issuer, ClientID: v.ClientID,
		Scopes: scopes, Enabled: v.Enabled, AutoProvision: v.AutoProvision,
		CreatedAt: v.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: v.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func registerPlatformTools(server *sdk.Server, s scope) {
	if s.services.Inventory != nil {
		typedTool(server, "environment_list", "列出实例已配置的全部部署环境（按排序号与 ID 排序，只读）。", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
			envs, err := s.services.Inventory.ListEnvironments(ctx, s.caller(ctx))
			if err != nil {
				return nil, failure(err)
			}
			if envs == nil {
				envs = []inventory.EnvironmentView{}
			}
			return map[string]any{"environments": envs}, nil
		})
		typedTool(server, "platform_environment_create", "创建部署环境（仅全局管理员）：绑定运行集群、默认集群、可选构建集群与镜像仓库；由全局管理员统一决定各环境构建推送的仓库。", annotations(false, false, false, false), func(ctx context.Context, in environmentCreateInput) (any, *sdk.CallToolResult) {
			if in.Slug == "" || in.Name == "" || len(in.ClusterIDs) == 0 || in.DefaultClusterID == "" || in.RegistryID == "" {
				return nil, toolError("INVALID_ARGUMENT", "环境标识、名称、集群列表、默认集群或镜像仓库 ID 无效")
			}
			out, err := s.services.Inventory.CreateEnvironment(ctx, s.caller(ctx), inventory.CreateEnvironmentInput{
				Slug: in.Slug, Name: in.Name, Description: in.Description,
				ClusterIDs: in.ClusterIDs, DefaultClusterID: in.DefaultClusterID, BuildClusterID: in.BuildClusterID,
				RegistryID: in.RegistryID, RepositoryPrefix: in.RepositoryPrefix, BaseDomain: in.BaseDomain,
				ResourceDefault: in.ResourceDefault.resources(), ResourceLimits: in.ResourceLimits.resources(),
				AutoRecoveryEnabled: in.AutoRecoveryEnabled, SortOrder: in.SortOrder, IsDefault: in.IsDefault,
			})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_environment_update", "修改部署环境（仅全局管理员）：整体替换集群绑定与配置，需携带 expectedRevision 乐观锁。", annotations(false, true, true, false), func(ctx context.Context, in environmentUpdateInput) (any, *sdk.CallToolResult) {
			if !validID(in.EnvironmentID) || in.ExpectedRevision < 1 || in.Name == "" || len(in.ClusterIDs) == 0 || in.DefaultClusterID == "" || in.RegistryID == "" {
				return nil, toolError("INVALID_ARGUMENT", "环境 ID、版本号、名称、集群列表、默认集群或镜像仓库 ID 无效")
			}
			out, err := s.services.Inventory.UpdateEnvironment(ctx, s.caller(ctx), in.EnvironmentID, inventory.UpdateEnvironmentInput{
				Name: in.Name, Description: in.Description,
				ClusterIDs: in.ClusterIDs, DefaultClusterID: in.DefaultClusterID, BuildClusterID: in.BuildClusterID,
				RegistryID: in.RegistryID, RepositoryPrefix: in.RepositoryPrefix, BaseDomain: in.BaseDomain,
				ResourceDefault: in.ResourceDefault.resources(), ResourceLimits: in.ResourceLimits.resources(),
				AutoRecoveryEnabled: in.AutoRecoveryEnabled, SortOrder: in.SortOrder, ExpectedRevision: in.ExpectedRevision,
			})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_environment_delete", "删除部署环境（仅全局管理员）：默认环境以及仍被运行状态或共享变量引用的环境会被拒绝。", annotations(false, true, true, false), func(ctx context.Context, in environmentIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.EnvironmentID) {
				return nil, toolError("INVALID_ARGUMENT", "环境 ID 无效")
			}
			if err := s.services.Inventory.DeleteEnvironment(ctx, s.caller(ctx), in.EnvironmentID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deleted": true, "environmentId": in.EnvironmentID}, nil
		})
		typedTool(server, "platform_environment_set_default", "把指定环境设为实例默认环境（仅全局管理员），原默认环境自动让出。", annotations(false, true, true, false), func(ctx context.Context, in environmentIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.EnvironmentID) {
				return nil, toolError("INVALID_ARGUMENT", "环境 ID 无效")
			}
			out, err := s.services.Inventory.SetDefaultEnvironment(ctx, s.caller(ctx), in.EnvironmentID)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "execution_resolve", "解析应用当前平台执行策略、默认地址、镜像路径与最新 policyRevision。", annotations(true, false, true, false), func(ctx context.Context, in executionResolveInput) (any, *sdk.CallToolResult) {
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.ExpectedPolicyRevision < 0 {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或策略版本无效")
			}
			var (
				out inventory.ExecutionSummary
				err error
			)
			if in.Runtime {
				out, err = s.services.Inventory.ResolveRuntimeForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, naming.DefaultDeploymentSlug, in.ExpectedPolicyRevision)
			} else {
				out, err = s.services.Inventory.ResolveBuildForEnv(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.ExpectedPolicyRevision)
			}
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "runtime_setting_get", "读取实例审计和授权策略（仅全局管理员）", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.GetSetting(ctx, s.caller(ctx))
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "runtime_setting_update", "设置实例审计和授权策略（仅全局管理员）", annotations(false, true, true, false), func(ctx context.Context, in settingUpdateInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.UpdateSetting(ctx, s.caller(ctx), inventory.SettingInput{AuditRetentionDays: in.AuditRetentionDays, OAuthEnabled: in.OAuthEnabled, OAuthOfflineMaxDays: in.OAuthOfflineMaxDays}, in.ExpectedRevision)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_cluster_list", "分页列出实例已登记的执行集群（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in pageInput) (any, *sdk.CallToolResult) {
			if !validPage(in) {
				return nil, toolError("INVALID_ARGUMENT", "分页参数无效")
			}
			out, err := s.services.Inventory.ListClusters(ctx, s.caller(ctx), in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_cluster_get", "读取执行集群详情（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in clusterIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) {
				return nil, toolError("INVALID_ARGUMENT", "集群 ID 无效")
			}
			out, err := s.services.Inventory.GetCluster(ctx, s.caller(ctx), in.ClusterID)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_cluster_create", "登记新的执行集群（仅全局管理员）。", annotations(false, false, false, false), func(ctx context.Context, in clusterCreateInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.CreateCluster(ctx, s.caller(ctx), inventory.ClusterInput{Name: in.Name, WorkerID: in.WorkerID, Capacity: in.Capacity, ConcurrencyMode: in.ConcurrencyMode})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_cluster_update", "修改执行集群配置或状态（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in clusterUpdateInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "集群 ID 或版本号无效")
			}
			out, err := s.services.Inventory.UpdateCluster(ctx, s.caller(ctx), in.ClusterID, inventory.UpdateClusterInput{Name: in.Name, Status: in.Status, Capacity: in.Capacity, ConcurrencyMode: in.ConcurrencyMode, ExpectedRevision: in.ExpectedRevision})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_list", "分页列出输出镜像仓库（仅全局管理员，不含凭据明文）。", annotations(true, false, true, false), func(ctx context.Context, in pageInput) (any, *sdk.CallToolResult) {
			if !validPage(in) {
				return nil, toolError("INVALID_ARGUMENT", "分页参数无效")
			}
			out, err := s.services.Inventory.ListRegistries(ctx, s.caller(ctx), in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_get", "读取输出镜像仓库详情（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in registryIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.RegistryID) {
				return nil, toolError("INVALID_ARGUMENT", "仓库 ID 无效")
			}
			out, err := s.services.Inventory.GetRegistry(ctx, s.caller(ctx), in.RegistryID)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_create", "创建输出镜像仓库配置（仅全局管理员）。", annotations(false, false, false, false), func(ctx context.Context, in registryCreateInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.CreateRegistry(ctx, s.caller(ctx), inventory.RegistryInput{
				Name: in.Name, URL: in.URL, RepositoryPrefix: in.RepositoryPrefix, Username: in.Username, Password: in.Password, Provider: in.Provider, CacheMode: in.CacheMode,
			})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_update", "更新输出镜像仓库配置与凭据（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in registryUpdateInput) (any, *sdk.CallToolResult) {
			if !validID(in.RegistryID) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "仓库 ID 或版本号无效")
			}
			out, err := s.services.Inventory.UpdateRegistry(ctx, s.caller(ctx), in.RegistryID, inventory.UpdateRegistryInput{
				Name: in.Name, URL: in.URL, RepositoryPrefix: in.RepositoryPrefix, Status: in.Status, Provider: in.Provider, CacheMode: in.CacheMode,
				ExpectedRevision: in.ExpectedRevision, Username: in.Username, Password: in.Password,
			})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_delete", "Delete a registry.", annotations(false, true, true, false), func(ctx context.Context, in registryDeleteInput) (any, *sdk.CallToolResult) {
			if !validID(in.RegistryID) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "Invalid registry ID or revision")
			}
			if err := s.services.Inventory.DeleteRegistry(ctx, s.caller(ctx), in.RegistryID, in.ExpectedRevision); err != nil {
				return nil, failure(err)
			}
			return map[string]bool{"deleted": true}, nil
		})
		typedTool(server, "platform_cluster_node_metrics", "Query cluster node metrics.", annotations(true, false, true, false), func(ctx context.Context, in nodeMetricsInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) {
				return nil, toolError("INVALID_ARGUMENT", "Invalid cluster ID")
			}
			if s.services.NodeMetrics == nil {
				return nil, toolError("UNAVAILABLE", "Node metrics unavailable")
			}
			out, err := s.services.Inventory.QueryClusterNodeMetrics(ctx, s.caller(ctx), s.services.NodeMetrics, in.ClusterID, in.MachineName, in.Window)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_registry_verify", "验证输出镜像仓库的连通与读写权限（仅全局管理员）。", annotations(false, false, true, true), func(ctx context.Context, in registryVerifyInput) (any, *sdk.CallToolResult) {
			if !validID(in.RegistryID) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "仓库 ID 或版本号无效")
			}
			reg, probe, ok, err := s.services.Inventory.VerifyRegistry(ctx, s.caller(ctx), in.RegistryID, in.ExpectedRevision, in.ReadReference)
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"registry": reg, "probe": probe, "verified": ok}, nil
		})
		typedTool(server, "platform_domain_tls_get", "读取域名的预置 TLS Secret 绑定状态（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in domainTLSGetInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.GetDomainTLSSecret(ctx, s.caller(ctx), in.Domain)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_domain_tls_set", "为自定义域名绑定运行命名空间内预置的 TLS Secret（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in domainTLSSetInput) (any, *sdk.CallToolResult) {
			out, err := s.services.Inventory.SetDomainTLSSecret(ctx, s.caller(ctx), in.Domain, in.TLSSecretName)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
	}
	if s.services.Enrollment != nil {
		typedTool(server, "platform_cluster_registration_create", "为执行集群生成一次性 worker 注册码（仅全局管理员）。", annotations(false, false, false, false), func(ctx context.Context, in clusterIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) {
				return nil, toolError("INVALID_ARGUMENT", "集群 ID 无效")
			}
			out, err := s.services.Enrollment.CreateClusterRegistration(ctx, s.caller(ctx), in.ClusterID)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_worker_cert_revoke", "吊销指定序列号的 worker mTLS 证书（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in workerCertRevokeInput) (any, *sdk.CallToolResult) {
			if err := s.services.Enrollment.RevokeCertificate(ctx, s.caller(ctx), in.Serial); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"revoked": true, "serial": in.Serial}, nil
		})
		typedTool(server, "platform_cluster_disable", "停用执行集群并断开调度（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in clusterIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) {
				return nil, toolError("INVALID_ARGUMENT", "集群 ID 无效")
			}
			if err := s.services.Enrollment.DisableCluster(ctx, s.caller(ctx), in.ClusterID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"disabled": true, "clusterId": in.ClusterID}, nil
		})
		typedTool(server, "platform_cluster_enable", "重新启用执行集群（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in clusterIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.ClusterID) {
				return nil, toolError("INVALID_ARGUMENT", "集群 ID 无效")
			}
			if err := s.services.Enrollment.EnableCluster(ctx, s.caller(ctx), in.ClusterID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"enabled": true, "clusterId": in.ClusterID}, nil
		})
	}
	if s.services.Identity != nil {
		typedTool(server, "user_create", "由全局管理员直接创建新用户账号（无密码），返回一次性激活令牌与过期时间；用户首次凭它设置初始密码。", annotations(false, false, false, false), func(ctx context.Context, in userCreateInput) (any, *sdk.CallToolResult) {
			if strings.TrimSpace(in.Username) == "" || len(in.Username) > 64 {
				return nil, toolError("INVALID_ARGUMENT", "用户名无效")
			}
			out, err := s.services.Identity.CreateUser(ctx, s.caller(ctx), strings.TrimSpace(in.Username), in.InstanceAdmin)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_user_list", "列出实例内全部用户账号（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
			users, err := s.services.Identity.ListUsers(ctx, s.caller(ctx))
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"users": users}, nil
		})
		typedTool(server, "platform_user_set_status", "启用或停用指定用户账号（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in userStatusInput) (any, *sdk.CallToolResult) {
			if !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "用户 ID 无效")
			}
			if err := s.services.Identity.SetUserStatus(ctx, s.caller(ctx), in.UserID, in.Status); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"updated": true, "userId": in.UserID, "status": in.Status}, nil
		})
		typedTool(server, "platform_user_set_admin", "授予或取消指定用户的全局管理员身份（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in userInstanceAdminInput) (any, *sdk.CallToolResult) {
			if !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "用户 ID 无效")
			}
			if err := s.services.Identity.SetUserInstanceAdmin(ctx, s.caller(ctx), in.UserID, in.InstanceAdmin); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"updated": true, "userId": in.UserID, "instanceAdmin": in.InstanceAdmin}, nil
		})
		typedTool(server, "platform_user_password_reset", "为指定用户生成一次性密码重置令牌（仅全局管理员）。", annotations(false, true, false, false), func(ctx context.Context, in userIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "用户 ID 无效")
			}
			token, err := s.services.Identity.CreatePasswordReset(ctx, s.caller(ctx), in.UserID)
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"userId": in.UserID, "token": token}, nil
		})
	}
	if s.services.Audit != nil {
		typedTool(server, "audit_list", "分页查询审计日志（workspaceId 留空为全局审计，传入为空间审计）。", annotations(true, false, true, false), func(ctx context.Context, in auditListInput) (any, *sdk.CallToolResult) {
			if (in.WorkspaceID != "" && !validID(in.WorkspaceID)) || !validPage(in.pageInput) {
				return nil, toolError("INVALID_ARGUMENT", "工作空间 ID 或分页参数无效")
			}
			out, err := s.services.Audit.List(ctx, s.caller(ctx), in.WorkspaceID, in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
	}
	if s.services.OIDCProviders != nil {
		typedTool(server, "oidc_provider_list", "列出实例全部 OIDC 登录提供商（不含客户端密钥，仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
			items, err := s.services.OIDCProviders.List(ctx, s.caller(ctx))
			if err != nil {
				return nil, failure(err)
			}
			views := make([]oidcProviderView, 0, len(items))
			for _, item := range items {
				views = append(views, toOIDCProviderView(item))
			}
			return map[string]any{"providers": views}, nil
		})
		typedTool(server, "oidc_provider_create", "登记新的 OIDC 登录提供商；行编辑即时热生效，无需重启（仅全局管理员）。", annotations(false, false, false, false), func(ctx context.Context, in oidcProviderCreateInput) (any, *sdk.CallToolResult) {
			if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Issuer) == "" || strings.TrimSpace(in.ClientID) == "" {
				return nil, toolError("INVALID_ARGUMENT", "名称、Issuer 或 ClientID 无效")
			}
			out, err := s.services.OIDCProviders.Create(ctx, s.caller(ctx), oauth.OIDCProviderInput{
				Name: strings.TrimSpace(in.Name), DisplayName: in.DisplayName, Issuer: strings.TrimSpace(in.Issuer),
				ClientID: strings.TrimSpace(in.ClientID), ClientSecret: in.ClientSecret,
				Scopes: in.Scopes, Enabled: in.Enabled, AutoProvision: in.AutoProvision,
			})
			if err != nil {
				return nil, failure(err)
			}
			return toOIDCProviderView(out), nil
		})
		typedTool(server, "oidc_provider_update", "按行 ID 部分更新 OIDC 提供商；留空字段保持当前值，协议名不可修改（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in oidcProviderUpdateInput) (any, *sdk.CallToolResult) {
			if !validID(in.ProviderID) {
				return nil, toolError("INVALID_ARGUMENT", "提供商 ID 无效")
			}
			out, err := s.services.OIDCProviders.Update(ctx, s.caller(ctx), in.ProviderID, oauth.OIDCProviderUpdateInput{
				DisplayName: in.DisplayName, Issuer: in.Issuer, ClientID: in.ClientID, ClientSecret: in.ClientSecret,
				Scopes: in.Scopes, Enabled: in.Enabled, AutoProvision: in.AutoProvision,
			})
			if err != nil {
				return nil, failure(err)
			}
			return toOIDCProviderView(out), nil
		})
		typedTool(server, "oidc_provider_delete", "删除指定 OIDC 登录提供商，立即收回该登录入口（仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in oidcProviderIDInput) (any, *sdk.CallToolResult) {
			if !validID(in.ProviderID) {
				return nil, toolError("INVALID_ARGUMENT", "提供商 ID 无效")
			}
			if err := s.services.OIDCProviders.Delete(ctx, s.caller(ctx), in.ProviderID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deleted": true, "providerId": in.ProviderID}, nil
		})
	}
	if s.services.OAuthAdmin != nil {
		typedTool(server, "platform_oauth_client_list", "分页列出实例已登记的 OAuth 公共客户端（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in pageInput) (any, *sdk.CallToolResult) {
			if !validPage(in) {
				return nil, toolError("INVALID_ARGUMENT", "分页参数无效")
			}
			out, err := s.services.OAuthAdmin.ListClients(ctx, s.caller(ctx), in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_oauth_client_register", "登记预注册的 OAuth 公共客户端（仅全局管理员）。", annotations(false, false, false, false), func(ctx context.Context, in oauthClientRegisterInput) (any, *sdk.CallToolResult) {
			out, err := s.services.OAuthAdmin.RegisterClientView(ctx, s.caller(ctx), oauth.ClientInput{
				ID: in.ClientID, Name: in.Name, RedirectURIs: in.RedirectURIs, Scopes: in.Scopes, Resources: in.Resources,
			})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_oauth_client_set_active", "启用或停用 OAuth 客户端（停用即撤销其既有授权，仅全局管理员）。", annotations(false, true, true, false), func(ctx context.Context, in oauthClientActiveInput) (any, *sdk.CallToolResult) {
			out, err := s.services.OAuthAdmin.SetClientActiveView(ctx, s.caller(ctx), in.ClientID, in.Active)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "platform_external_identity_bind", "把外部 OIDC 身份（提供商 + subject）绑定到既有用户账号（仅全局管理员）；不创建用户、不授予任何工作空间，已绑定的 subject 不能静默改绑他人。", annotations(false, true, true, false), func(ctx context.Context, in externalIdentityBindInput) (any, *sdk.CallToolResult) {
			providerName := strings.TrimSpace(in.ProviderName)
			subject := strings.TrimSpace(in.Subject)
			if providerName == "" || subject == "" || !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "提供商名、subject 或用户 ID 无效")
			}
			if err := s.services.OAuthAdmin.BindExternalIdentity(ctx, s.caller(ctx), providerName, subject, in.UserID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"bound": true, "providerName": providerName, "userId": in.UserID}, nil
		})
	}
}

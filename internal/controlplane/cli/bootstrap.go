package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// BootstrapClusterInput describes the idempotent parameters of the single-host
// / cluster all-in-one bootstrap. Qualifications, workspace allocations and
// instance IDs are gone in the baseline schema: cluster readiness is self-probed
// by the worker, and the execution policy is instance-global.
type BootstrapClusterInput struct {
	OutboundAllowPrivateCIDRs []string
	OutboundAllowHosts        []string
	DatabaseURL               string
	MasterKey                 string
	WorkerCACert              string
	WorkerCAKey               string
	AdminUsername             string
	ClusterUID                string
	WorkerID                  string
	ClusterName               string
	AppDomain                 string
	RegistryName              string
	RegistryURL               string
	RegistryPrefix            string
	RegistryUsername          string
	RegistryPassword          string
	VerifyRegistry            bool
	WorkspaceSlug             string
	WorkspaceName             string
}

// BootstrapClusterResult is the structured result printed for install scripts.
type BootstrapClusterResult struct {
	ClusterID         string `json:"clusterId"`
	WorkerID          string `json:"workerId"`
	RegistrationToken string `json:"registrationToken,omitempty"`
	RegistryID        string `json:"registryId,omitempty"`
	RegistryVerified  bool   `json:"registryVerified"`
	PolicyRevision    int64  `json:"policyRevision"`
	WorkspaceID       string `json:"workspaceId,omitempty"`
	WorkspaceSlug     string `json:"workspaceSlug,omitempty"`
}

// RunBootstrapCluster idempotently bootstraps the default cluster,
// registration token, output registry, platform policy and default workspace.
// Every action runs through the real domain services with the real global
// admin principal, preserving encryption and audit invariants.
func RunBootstrapCluster(ctx context.Context, in BootstrapClusterInput) (BootstrapClusterResult, error) {
	db, err := store.Open(ctx, in.DatabaseURL)
	if err != nil {
		return BootstrapClusterResult{}, err
	}
	defer store.Close(db)
	return runBootstrapClusterWithDB(ctx, db, in)
}

func runBootstrapClusterWithDB(ctx context.Context, db *gorm.DB, in BootstrapClusterInput) (BootstrapClusterResult, error) {
	if strings.TrimSpace(in.MasterKey) == "" {
		return BootstrapClusterResult{}, errors.New("缺少主密钥 MASTER_KEY / --master-key")
	}
	if strings.TrimSpace(in.WorkerCACert) == "" || strings.TrimSpace(in.WorkerCAKey) == "" {
		return BootstrapClusterResult{}, errors.New("缺少 worker CA 证书或私钥路径（--worker-ca-cert / --worker-ca-key）")
	}
	if in.AdminUsername == "" {
		in.AdminUsername = "admin"
	}
	if in.WorkerID == "" {
		in.WorkerID = "cluster-default"
	}
	if in.ClusterName == "" {
		in.ClusterName = "默认集群"
	}
	if in.RegistryName == "" {
		in.RegistryName = "内置私有仓库"
	}
	if in.RegistryPrefix == "" {
		in.RegistryPrefix = "yumme"
	}

	box, err := security.NewSecretBox(in.MasterKey)
	if err != nil {
		return BootstrapClusterResult{}, fmt.Errorf("主密钥无效: %w", err)
	}

	access, err := authorization.NewAccess(db)
	if err != nil {
		return BootstrapClusterResult{}, err
	}
	idSvc, err := identity.NewService(db, access)
	if err != nil {
		return BootstrapClusterResult{}, err
	}
	principal, err := idSvc.ResolveAdminPrincipal(ctx, in.AdminUsername)
	if err != nil {
		return BootstrapClusterResult{}, fmt.Errorf("解析管理员 %q 失败: %w", in.AdminUsername, err)
	}
	policy, err := buildBootstrapOutboundNetPolicy(in.OutboundAllowPrivateCIDRs, in.OutboundAllowHosts)
	if err != nil {
		return BootstrapClusterResult{}, err
	}
	invSvc := inventory.NewService(db, access, box)
	invSvc.EnableNetguard(policy)
	enrollSvc, err := enrollment.NewService(db, access, enrollment.Config{
		CACertificatePath: in.WorkerCACert,
		CAPrivateKeyPath:  in.WorkerCAKey,
	})
	if err != nil {
		return BootstrapClusterResult{}, fmt.Errorf("初始化 worker 登记服务失败: %w", err)
	}
	wsSvc := workspace.NewService(db, access)

	result := BootstrapClusterResult{
		WorkerID: in.WorkerID,
	}

	// 1. Idempotently ensure the cluster row exists. Cluster readiness facts
	//    (build/runtime/ingress/metrics) are self-probed by the worker after
	//    it connects; bootstrap never fabricates them.
	cluster, found, err := findClusterByWorkerID(ctx, invSvc, principal, in.WorkerID)
	if err != nil {
		return BootstrapClusterResult{}, err
	}
	if !found {
		// AUTO concurrency with Capacity 1: the true slot count arrives with the
		// first worker heartbeat (reported_build_capacity syncs auto_capacity),
		// so a small machine never over-commits before the worker reports its
		// real resources.
		cluster, err = invSvc.CreateCluster(ctx, principal, inventory.ClusterInput{
			Name:            in.ClusterName,
			WorkerID:        in.WorkerID,
			Capacity:        1,
			ConcurrencyMode: buildconcurrency.ModeAuto,
		})
		if err != nil {
			return BootstrapClusterResult{}, fmt.Errorf("创建集群失败: %w", err)
		}
	}
	result.ClusterID = cluster.ID

	// 2. Issue a one-time registration token only while the cluster has no
	//    active certificate; an existing active certificate fails with
	//    ErrConflict and is skipped idempotently.
	reg, err := enrollSvc.CreateClusterRegistration(ctx, principal, cluster.ID)
	if err == nil {
		result.RegistrationToken = reg.Token
	} else if !errors.Is(err, authorization.ErrConflict) {
		return BootstrapClusterResult{}, fmt.Errorf("签发 worker 注册码失败: %w", err)
	}

	// 3. Idempotently create and optionally verify the output registry.
	if strings.TrimSpace(in.RegistryURL) != "" {
		regView, regFound, err := findRegistryByURL(ctx, invSvc, principal, in.RegistryURL)
		if err != nil {
			return BootstrapClusterResult{}, err
		}
		if !regFound {
			// 内置私有仓库：Provider=BUILTIN 固化 is_builtin（不可删除），
			// BuildKit 注册表缓存默认关闭（off）。
			regView, err = invSvc.CreateRegistry(ctx, principal, inventory.RegistryInput{
				Name:             in.RegistryName,
				URL:              in.RegistryURL,
				RepositoryPrefix: in.RegistryPrefix,
				Username:         in.RegistryUsername,
				Password:         in.RegistryPassword,
				Provider:         "BUILTIN",
				CacheMode:        "off",
			})
			if err != nil {
				return BootstrapClusterResult{}, fmt.Errorf("创建输出镜像仓库失败: %w", err)
			}
		}
		result.RegistryID = regView.ID
		result.RegistryVerified = regView.VerifiedAt != nil
		if in.VerifyRegistry && !result.RegistryVerified {
			verified, probe, ok, err := invSvc.VerifyRegistry(ctx, principal, regView.ID, regView.Revision, "")
			if err != nil {
				return BootstrapClusterResult{}, fmt.Errorf("校验输出镜像仓库失败: %w", err)
			}
			if !ok {
				return BootstrapClusterResult{}, fmt.Errorf("输出镜像仓库校验未通过: %s", probe.Message)
			}
			result.RegistryVerified = verified.VerifiedAt != nil
		}
	}

	// 4. Idempotently ensure the default prod environment exists. It binds the
	//    single-node cluster (build & runtime), registry, and base domain.
	envs, err := invSvc.ListEnvironments(ctx, principal)
	if err != nil {
		return BootstrapClusterResult{}, fmt.Errorf("读取部署环境列表失败: %w", err)
	}
	var defaultEnv *inventory.EnvironmentView
	for i := range envs {
		if envs[i].IsDefault || envs[i].Slug == naming.DefaultEnvironmentSlug {
			defaultEnv = &envs[i]
			break
		}
	}
	if defaultEnv != nil {
		result.PolicyRevision = defaultEnv.Revision
	} else if result.RegistryID != "" && strings.TrimSpace(in.AppDomain) != "" {
		created, err := invSvc.CreateEnvironment(ctx, principal, inventory.CreateEnvironmentInput{
			Slug:                naming.DefaultEnvironmentSlug,
			Name:                "生产环境",
			ClusterIDs:          []string{cluster.ID},
			DefaultClusterID:    cluster.ID,
			BuildClusterID:      cluster.ID,
			RegistryID:          result.RegistryID,
			RepositoryPrefix:    in.RegistryPrefix,
			BaseDomain:          in.AppDomain,
			ResourceDefault:     inventory.Resources{CPUMillis: 100, MemoryMiB: 128},
			ResourceLimits:      inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024},
			AutoRecoveryEnabled: true,
			SortOrder:           10,
			IsDefault:           true,
		})
		if err != nil {
			return BootstrapClusterResult{}, fmt.Errorf("创建默认部署环境失败: %w", err)
		}
		result.PolicyRevision = created.Revision
	}

	// 5. Idempotently create the default workspace. Members are added directly
	//    through the workspace service; quotas and allocations no longer exist.
	if slug := strings.TrimSpace(in.WorkspaceSlug); slug != "" {
		wsName := strings.TrimSpace(in.WorkspaceName)
		if wsName == "" {
			wsName = "默认工作空间"
		}
		ws, err := wsSvc.Get(ctx, principal, "", slug)
		if errors.Is(err, authorization.ErrNotFound) {
			ws, err = wsSvc.Create(ctx, principal, workspace.CreateInput{
				Name:        wsName,
				Slug:        slug,
				Description: "由单机 All-in-One 安装器自动创建的默认工作空间",
			})
		}
		if err != nil {
			return BootstrapClusterResult{}, fmt.Errorf("初始化默认工作空间失败: %w", err)
		}
		result.WorkspaceID = ws.ID
		result.WorkspaceSlug = ws.Slug
	}

	return result, nil
}

func findClusterByWorkerID(ctx context.Context, svc *inventory.Service, p authorization.Principal, workerID string) (inventory.ClusterView, bool, error) {
	cursor := ""
	for {
		page, err := svc.ListClusters(ctx, p, 100, cursor)
		if err != nil {
			return inventory.ClusterView{}, false, err
		}
		for _, item := range page.Clusters {
			if item.WorkerID == workerID {
				return item, true, nil
			}
		}
		if page.NextCursor == "" {
			return inventory.ClusterView{}, false, nil
		}
		cursor = page.NextCursor
	}
}

func findRegistryByURL(ctx context.Context, svc *inventory.Service, p authorization.Principal, targetURL string) (inventory.RegistryView, bool, error) {
	normalized := strings.TrimRight(strings.TrimSpace(targetURL), "/")
	cursor := ""
	for {
		page, err := svc.ListRegistries(ctx, p, 100, cursor)
		if err != nil {
			return inventory.RegistryView{}, false, err
		}
		for _, item := range page.Items {
			if strings.TrimRight(strings.TrimSpace(item.URL), "/") == normalized {
				return item, true, nil
			}
		}
		if page.NextCursor == "" {
			return inventory.RegistryView{}, false, nil
		}
		cursor = page.NextCursor
	}
}

func newBootstrapClusterCommand(config *viper.Viper) *cobra.Command {
	var in BootstrapClusterInput
	cmd := &cobra.Command{
		Use:   "bootstrap-cluster",
		Short: "幂等引导集群级执行节点、注册码、输出仓库、平台策略与默认工作空间",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in.DatabaseURL = config.GetString("database-url")
			in.OutboundAllowPrivateCIDRs = config.GetStringSlice("outbound-allow-private-cidrs")
			in.OutboundAllowHosts = config.GetStringSlice("outbound-allow-hosts")
			if cmd.Flags().Changed("outbound-allow-private-cidrs") {
				in.OutboundAllowPrivateCIDRs, _ = cmd.Flags().GetStringSlice("outbound-allow-private-cidrs")
			}
			if cmd.Flags().Changed("outbound-allow-hosts") {
				in.OutboundAllowHosts, _ = cmd.Flags().GetStringSlice("outbound-allow-hosts")
			}
			if in.MasterKey == "" {
				in.MasterKey = config.GetString("master-key")
			}
			if in.MasterKey == "" {
				in.MasterKey = os.Getenv("MASTER_KEY")
			}
			if in.WorkerCACert == "" {
				in.WorkerCACert = config.GetString("worker-ca-cert")
			}
			if in.WorkerCACert == "" {
				in.WorkerCACert = os.Getenv("WORKER_CA_CERT")
			}
			if in.WorkerCAKey == "" {
				in.WorkerCAKey = config.GetString("worker-ca-key")
			}
			if in.WorkerCAKey == "" {
				in.WorkerCAKey = os.Getenv("WORKER_CA_KEY")
			}
			if in.RegistryPassword == "" {
				in.RegistryPassword = os.Getenv("REGISTRY_PASSWORD")
			}
			result, err := RunBootstrapCluster(cmd.Context(), in)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringSlice("outbound-allow-private-cidrs", nil, "出口私网网段例外")
	cmd.Flags().StringSlice("outbound-allow-hosts", nil, "出口私网主机例外")
	cmd.Flags().StringVar(&in.MasterKey, "master-key", "", "主密钥（缺省读取配置文件或 MASTER_KEY 环境变量）")
	cmd.Flags().StringVar(&in.WorkerCACert, "worker-ca-cert", "", "worker CA 证书路径（缺省读取配置文件或环境变量）")
	cmd.Flags().StringVar(&in.WorkerCAKey, "worker-ca-key", "", "worker CA 私钥路径（缺省读取配置文件或环境变量）")
	cmd.Flags().StringVar(&in.AdminUsername, "admin-username", "admin", "已初始化的全局管理员用户名")
	// Kept as an accepted no-op for existing install scripts; the cluster
	// UID is now self-reported by the worker after its first mTLS connect and
	// never recorded by bootstrap.
	cmd.Flags().StringVar(&in.ClusterUID, "cluster-uid", "", "兼容保留：k3s 集群命名空间 UID，引导不再使用（worker 连接后自报）")
	cmd.Flags().StringVar(&in.WorkerID, "worker-id", "cluster-default", "集群级 worker 标识")
	cmd.Flags().StringVar(&in.ClusterName, "cluster-name", "默认集群", "集群显示名称")
	cmd.Flags().StringVar(&in.AppDomain, "app-domain", "", "默认应用根域名（用于自动保存初始平台策略）")
	cmd.Flags().StringVar(&in.RegistryName, "registry-name", "内置私有仓库", "输出镜像仓库显示名称")
	cmd.Flags().StringVar(&in.RegistryURL, "registry-url", "", "可选输出镜像仓库 HTTPS 地址")
	cmd.Flags().StringVar(&in.RegistryPrefix, "registry-prefix", "yumme", "输出镜像仓库前缀")
	cmd.Flags().StringVar(&in.RegistryUsername, "registry-username", "", "输出镜像仓库用户名")
	cmd.Flags().StringVar(&in.RegistryPassword, "registry-password", "", "输出镜像仓库密码（推荐通过环境变量传入或仅在本机引导使用）")
	cmd.Flags().BoolVar(&in.VerifyRegistry, "verify-registry", true, "是否真实网络探测并验证输出镜像仓库")
	cmd.Flags().StringVar(&in.WorkspaceSlug, "workspace-slug", "default", "默认工作空间标识（留空跳过创建）")
	cmd.Flags().StringVar(&in.WorkspaceName, "workspace-name", "默认工作空间", "默认工作空间显示名称")
	return cmd
}

func buildBootstrapOutboundNetPolicy(cidrs, hosts []string) (*netguard.Policy, error) {
	if len(cidrs) == 0 && len(hosts) == 0 {
		return netguard.NewPolicy(nil), nil
	}
	parsePurpose := func(raw string) (netguard.Purpose, error) {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "storage":
			return netguard.PurposeStorage, nil
		case "notification":
			return netguard.PurposeNotification, nil
		case "smtp":
			return netguard.PurposeSMTP, nil
		case "registry":
			return netguard.PurposeRegistry, nil
		default:
			return 0, errors.New("出口私网例外用途无效（仅支持 storage/notification/smtp/registry）")
		}
	}
	allowlists := map[netguard.Purpose]netguard.Allowlist{}
	apply := func(entries []string, into func(*netguard.Allowlist, string) error) error {
		for _, entry := range entries {
			purposeRaw, value, found := strings.Cut(entry, "=")
			if !found {
				return errors.New("出口私网例外缺少 purpose= 前缀（格式 <purpose>=<value>）")
			}
			value = strings.TrimSpace(value)
			if value == "" {
				return errors.New("出口私网例外值不能为空")
			}
			purpose, err := parsePurpose(purposeRaw)
			if err != nil {
				return err
			}
			allowlist := allowlists[purpose]
			if err := into(&allowlist, value); err != nil {
				return err
			}
			allowlists[purpose] = allowlist
		}
		return nil
	}
	if err := apply(cidrs, func(allowlist *netguard.Allowlist, value string) error {
		prefixes, err := netguard.ParseCIDRs([]string{value})
		if err != nil {
			return errors.New("出口私网网段例外 CIDR 无效: " + err.Error())
		}
		allowlist.PrivateCIDRs = append(allowlist.PrivateCIDRs, prefixes...)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := apply(hosts, func(allowlist *netguard.Allowlist, value string) error {
		// '*.suffix' is accepted as the documented spelling of '.suffix'.
		allowlist.PrivateHosts = append(allowlist.PrivateHosts, strings.TrimPrefix(strings.ToLower(value), "*"))
		return nil
	}); err != nil {
		return nil, err
	}
	return netguard.NewPolicy(&netguard.Config{Allowlists: allowlists}), nil
}

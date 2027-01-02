// Package server 装配正式产品控制面模块；业务服务不依赖具体 HTTP 框架。
package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	bffconsole "github.com/yumme-dev/yumme/internal/bff/console"
	"github.com/yumme-dev/yumme/internal/bff/mcp"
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
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"github.com/yumme-dev/yumme/internal/lib/clientip"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/observability"
	"github.com/yumme-dev/yumme/internal/lib/openapi"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/transport"
	"github.com/yumme-dev/yumme/internal/transport/terminal"
	"github.com/yumme-dev/yumme/internal/transport/tunnel"
	"github.com/yumme-dev/yumme/internal/transport/workergateway"
	"go.uber.org/zap"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gorm.io/gorm"
)

type Config struct {
	DatabaseURL             string
	RedisAddress            string
	PublicBaseURL           string
	MasterKey               string
	WorkerCACertificatePath string
	WorkerCAPrivateKeyPath  string
	RegistryAuthHosts       map[string][]string
	RegistryDeniedHosts     []string
	AllowLocalHTTP          bool
	BehindTLSProxy          bool
	// DisableSystemStatus 为 true 时关闭「全局管理 → 系统状态」预设只读观测与组件日志入口
	// （用于控制面与客户集群分离的托管控制面形态；开源自部署默认为 false 即开启）。
	DisableSystemStatus bool
	// UpgradeImagePrefix 平台自升级镜像仓库前缀；留空回退 buildinfo.DefaultPlatformImagePrefix。
	// 非空但非法时启动即失败（openWithDatabase 快速失败），避免运行期升级流程才发现配置错误。
	UpgradeImagePrefix string
	// UpgradeCheckDisabled 关闭平台新版本在线检查（离线部署适用）；不影响手动触发的升级。
	UpgradeCheckDisabled bool
	// UpgradeReleasesURL 覆盖 GitHub Releases API 地址（测试/镜像）；留空回退默认地址。
	UpgradeReleasesURL string
	// TrustedProxyCIDRs 声明可信反向代理网段；命中时登录与匿名端点频控按
	// X-Forwarded-For 右起第一个不可信地址计数（docs/operations.md §4、§5）。
	TrustedProxyCIDRs []string
	// OutboundAllowPrivateCIDRs / OutboundAllowHosts 是按用途隔离的出口私网
	// 例外（<purpose>=<cidr|host>，purpose 取 storage/notification/smtp/
	// registry）。默认全部拒绝私网目标（公网 HTTPS + 强制 SMTP TLS）；登记条目
	// 只解封对应用途的私网地址或主机。启动即解析，非法条目快速失败。
	OutboundAllowPrivateCIDRs []string
	OutboundAllowHosts        []string
	// NetPolicy 直接注入编译好的出口网络策略（测试覆盖用）；nil 时按上面两个
	// Allow 列表构建。
	NetPolicy *netguard.Policy
	// Obs 三信号运行时（logger/tracer/meter），由装配层注入；测试等未注入时
	// 进程内自建一套（无 OTLP push、无 pull），保证 logger 永不为 nil。
	Obs *observability.Runtime
	// 源码归档保存在 S3 兼容对象存储（默认 RustFS），控制面不使用本地磁盘。桶由安装方
	// 预先创建；凭据推荐经环境变量传入。端点必须是 HTTPS，AllowLocalHTTP 只放行回环地址
	// （docs/operations.md §2）。
	ObjectStoreEndpoint  string
	ObjectStoreBucket    string
	ObjectStoreRegion    string // 留空为 us-east-1，RustFS 不校验区域
	ObjectStoreAccessKey string
	ObjectStoreSecretKey string
	// SourceStore 非 nil 时直接使用并忽略 ObjectStore* 字段，生命周期由调用方负责；
	// 供测试注入内存实现。
	SourceStore objectstore.Store
	// VictoriaLogsURL/VictoriaMetricsURL 指向 VictoriaLogs / VictoriaMetrics 的
	// HTTP 根地址；BearerToken 为两者的可选项共享令牌。任一地址配置后构建与运行时
	// 日志、运行时指标、事件流写入对应外部存储；两者均未配置时回退进程内有界内存
	// 存储（重启即失，仅满足开发与测试）。地址本身来自启动配置，运行期不可变。
	VictoriaLogsURL    string
	VictoriaMetricsURL string
	VictoriaToken      string
}

type Server struct {
	Handler        http.Handler // 公共业务入口：页面、API、OAuth、MCP 与 /transfer 大文件传输
	AdminHandler   http.Handler // 管理入口：/healthz 与 /metrics，默认只绑回环，不与业务同端口
	WorkerHandler  http.Handler
	WorkerGateway  *workergateway.Gateway
	lifecycle      *lifecycle
	Sources        *source.Service
	Backups        *backup.Service
	Inventory      *inventory.Service
	Builds         *build.Service
	BuildSecrets   *buildsecret.Service
	RuntimeConfigs *runtimeconfig.Service
	Catalog        *catalogdomain.Service
	Deployments    *deployment.Service
	GitSources     *gitsource.Service
	Enrollment     *enrollment.Service
	OAuth          *oauth.Service
	// Notifications / StorageTargets / SharedVariables / PlatformOps 是 Wave 1C
	// 装配的领域服务引用：lifecycle 的 notification.dispatch 循环读取实例 ID 与
	// 通知服务，OpenAPI 文档与测试需要平台运维服务的同源实例。
	Notifications    *notification.Service
	StorageTargets   *storage.Service
	SharedVariables  *sharedvar.Service
	PlatformOps      *platformops.Service
	instanceID       string
	artifactVerifier buildArtifactVerifier

	artifactDeleter build.ArtifactDeleter
	DB              *gorm.DB
	Identity        *identity.Service
	Access          *authorization.Access
	Sessions        *session.Manager
	Log             *zap.Logger
	obs             *observability.Runtime
	ownObs          bool // 未注入 Obs 而由本包自建时，Close 负责回收
	// ownedStore 是按 ObjectStore* 配置自建的对象存储客户端，Close 负责释放；注入的 SourceStore 不在此列。
	ownedStore *objectstore.S3
	// ownedRedis is the shared go-redis client built unconditionally from
	// RedisAddress; it backs OAuth/OIDC ephemeral state, the worker gateway
	// relay, deployment backoff, webhook rate limiting, lifecycle leases,
	// and the /readyz probe. Server.Close releases it; the session manager
	// keeps its own Redis connection.
	ownedRedis *goredis.Client
	// draining flips true on MarkDraining (start of graceful shutdown) so
	// /readyz immediately reports 503 and load balancers stop routing new
	// traffic while in-flight requests finish.
	draining atomic.Bool
	// terminalBroker 是容器 Web 终端的会话中枢；Close 时先终结全部会话再关网关。
	terminalBroker *terminal.Broker
	tunnelBroker   *tunnel.Broker
}

func Open(ctx context.Context, config Config, assets fs.FS) (*Server, error) {
	db, err := store.Open(ctx, config.DatabaseURL)
	if err != nil {
		return nil, err
	}
	return openWithDatabase(ctx, db, config, assets)
}

// openWithDatabase 与正式入口共享完整装配，测试只替换随机隔离schema，不替换业务服务。
func openWithDatabase(ctx context.Context, db *gorm.DB, config Config, assets fs.FS) (*Server, error) {
	// 平台自升级镜像前缀启动即校验，非法配置快速失败，避免运行期升级流程才发现。
	if prefix := strings.TrimSpace(config.UpgradeImagePrefix); prefix != "" && !buildinfo.ValidImagePrefix(prefix) {
		_ = store.Close(db)
		return nil, errors.New("平台自升级镜像前缀配置无效")
	}
	// 出口网络策略启动即编译：按用途隔离的私网例外只解封 storage/notification/
	// smtp/registry 四个用途，任何非法条目（缺 =、未知用途、非法 CIDR）快速失败。
	// 测试可用 NetPolicy 直接注入编译好的策略。
	netPolicy := config.NetPolicy
	if netPolicy == nil {
		var policyErr error
		if netPolicy, policyErr = buildOutboundNetPolicy(config.OutboundAllowPrivateCIDRs, config.OutboundAllowHosts); policyErr != nil {
			_ = store.Close(db)
			return nil, policyErr
		}
	}
	obs := config.Obs
	ownObs := obs == nil
	if ownObs {
		var err error
		if obs, err = observability.Start(ctx, observability.Options{ServiceName: "yumme-control-plane"}); err != nil {
			_ = store.Close(db)
			return nil, err
		}
	}
	log := obs.Logger
	// 实例级稳定 ID：notification.dispatch 等后台循环的租约与投递记录以此标识
	// 本副本，重启后新生成（租约随之转移，历史投递仍可追溯来源副本 ID）。
	instanceID, instanceIDErr := security.NewID("srv")
	if instanceIDErr != nil {
		_ = store.Close(db)
		return nil, instanceIDErr
	}
	// Shared Redis client for every cross-replica coordination point (OAuth
	// ephemeral state, worker gateway relay, deployment backoff, webhook
	// rate limiting, lifecycle leases, /readyz). Built whenever a Redis
	// address is configured — which the session manager already requires —
	// instead of only alongside OAuth, so multi-replica deployments share
	// one pooled client. The deferred close releases it on every startup
	// failure path; on success ownership moves to Server.ownedRedis.
	var sharedRedis *goredis.Client
	startupOK := false
	defer func() {
		if sharedRedis != nil && !startupOK {
			_ = sharedRedis.Close()
		}
	}()
	if strings.TrimSpace(config.RedisAddress) != "" {
		redisAddress := config.RedisAddress
		if !strings.Contains(redisAddress, "://") {
			redisAddress = "redis://" + redisAddress
		}
		redisOptions, parseErr := goredis.ParseURL(redisAddress)
		if parseErr != nil {
			_ = store.Close(db)
			return nil, errors.New("Redis configuration invalid")
		}
		sharedRedis = goredis.NewClient(redisOptions)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	// Seed built-in declarative templates idempotently (ON CONFLICT (slug) DO NOTHING)
	// so operator edits or disabled states are never overwritten on restart.
	catalogService := catalogdomain.NewService(db, access)
	if err := catalogService.SeedBuiltins(ctx); err != nil {
		_ = store.Close(db)
		return nil, err
	}
	box, err := security.NewSecretBox(config.MasterKey)
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	authKeys, err := box.DeriveAuthKeys()
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	identityService, err := identity.NewService(db, access)
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	// Derive the accounts key before accepting requests.
	instanceKeys := store.NewInstanceKeyring(box)
	if err := instanceKeys.EnsureInstanceKey(ctx, model.InstanceKeyAccounts); err != nil {
		_ = store.Close(db)
		return nil, err
	}
	identityService.EnableContacts(instanceKeys)
	// TOTP 事件与密钥加密共用实例密钥箱：启用后登录可要求两步验证，管理端可重置。
	identityService.EnableTOTP(box)
	// VictoriaLogs/VictoriaMetrics 抽象：各侧独立回退。仅配置一侧外部地址时，
	// 另一侧回退进程内有界内存存储，避免返回 ErrNotConfigured。
	var logStore victoria.LogStore
	var metricStore victoria.MetricStore
	// nodeMetricStore 承载集群节点指标（GetClusterNodeMetrics 与 worker 上报）。
	// *victoria.Client 与 *victoria.MemoryStore 都实现 NodeMetricStore。
	var nodeMetricStore victoria.NodeMetricStore
	if config.VictoriaLogsURL != "" || config.VictoriaMetricsURL != "" {
		client, clientErr := victoria.NewClient(victoria.Config{LogsURL: config.VictoriaLogsURL, MetricsURL: config.VictoriaMetricsURL, BearerToken: config.VictoriaToken})
		if clientErr != nil {
			_ = store.Close(db)
			return nil, clientErr
		}
		var memory *victoria.MemoryStore
		if config.VictoriaLogsURL == "" || config.VictoriaMetricsURL == "" {
			memory = victoria.NewMemoryStore(0)
		}
		if config.VictoriaLogsURL != "" {
			logStore = client
		} else {
			logStore = memory
		}
		if config.VictoriaMetricsURL != "" {
			metricStore, nodeMetricStore = client, client
		} else {
			metricStore, nodeMetricStore = memory, memory
		}
	} else {
		memory := victoria.NewMemoryStore(0)
		logStore, metricStore, nodeMetricStore = memory, memory, memory
	}
	// OAuth 资源登记校验依赖应用域存在性查询；先把不依赖会话与源码存储的领域
	// 服务构造完成（均为 db+access+box 的纯构造），oauth.NewService 才能拿到
	// 完整的 ApplicationLookup 实现。
	inventoryService := inventory.NewService(db, access, box)
	// 出口网络护栏供库存域登记仓库校验（VerifyRegistry 的 webhook/仓库探测）与
	// 后续注册表重定向使用；策略启动即固化，运行期不可变。
	inventoryService.EnableNetguard(netPolicy)
	configService := runtimeconfig.NewService(db, access, box)
	// 共享变量域与运行配置槽位互相接线：冻结发布环境快照解析共享变量层，
	// 共享变量跨应用引用解析应用槽位已确认变量。
	sharedvarService := sharedvar.NewService(db, access, box)
	configService.WithSharedVariables(sharedvarService)
	sharedvarService.WithSlotVariables(configService)
	notificationService := notification.NewService(db, access, box, netPolicy)
	secretService := buildsecret.NewService(db, access, box)
	buildService := build.NewService(db, access, configService).WithLogStore(logStore)
	buildService.SetSecretResolver(secretService)
	reader := &artifactReader{db: db, inventory: inventoryService, authHosts: config.RegistryAuthHosts, deniedHosts: config.RegistryDeniedHosts, netPolicy: netPolicy}
	buildVerifier := buildArtifactVerifier{reader: reader}
	buildDeleter := buildArtifactDeleter{reader: reader}
	deploymentService := deployment.NewService(db, access, configService, buildService, deploymentArtifactVerifier{reader: reader}).WithObservability(logStore, metricStore).WithRedis(sharedRedis).WithFrozenConfig(configService)
	// WithConfigCloner 让 CreateApplicationDeployment(clone_from_deployment)
	// 从源槽位复制最新配置草稿到新槽位（runtimeconfig.Service 实现克隆接口）。
	applicationService := application.NewService(db, access, deploymentService, buildService).WithConfigCloner(configService)
	// Git 源域：db+access+box 纯构造，webhook URL 以 PUBLIC_BASE_URL 渲染。
	gitSourceService := gitsource.NewService(db, access, box, strings.TrimRight(config.PublicBaseURL, "/"))
	oauthService, err := oauth.NewService(db, access, identityService, oauth.Config{PublicBaseURL: config.PublicBaseURL, HMACSecret: authKeys.OAuth, AllowInsecureLoopback: config.AllowLocalHTTP, Redis: sharedRedis, Box: box})
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	access.SetOAuthVerifier(oauthService.VerifyPrincipal)
	sessions, err := session.New(session.Config{RedisAddress: config.RedisAddress, PublicBaseURL: config.PublicBaseURL, CookieKey: authKeys.Session, CSRFKey: authKeys.CSRF, AllowLocalHTTP: config.AllowLocalHTTP, BehindTLSProxy: config.BehindTLSProxy, TrustedProxyCIDRs: config.TrustedProxyCIDRs, OAuth: oauthService.Authenticate}, identityService, access)
	if err != nil {
		_ = store.Close(db)
		return nil, err
	}
	sourceStore, ownedStore, err := openSourceStore(config)
	if err != nil {
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, err
	}
	// 自建的 S3 客户端持有空闲连接，装配失败的每条路径与 Close 都要释放
	//（共享 Redis 客户端由 openWithDatabase 顶部的 defer 统一释放）。
	closeOwnedStore := func() {
		if ownedStore != nil {
			ownedStore.Close()
		}
	}
	sources, err := source.NewService(db, access, source.Config{Store: sourceStore})
	if err != nil {
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, err
	}
	// 内置存储目标服务与源码归档共用同一对象存储客户端与密钥箱；BuiltinInfo
	// 只携带非敏感展示元数据（端点/区域/桶来自启动配置，凭据绝不入内）。
	storageService := storage.NewService(db, access, box, netPolicy, sourceStore, storage.BuiltinInfo{Name: "内置对象存储", Provider: "BUILTIN", Endpoint: config.ObjectStoreEndpoint, Region: config.ObjectStoreRegion, Bucket: config.ObjectStoreBucket})
	// 数据库备份域：与源码归档共用对象存储与密钥箱；存储目标解析走存储目标域
	//（内置目标兜底），冻结发布环境快照走共享变量接线的运行配置域（缺席即
	// fail-closed），日志用于备份循环观测。Catalog 缺席时领域内自回退内置模板。
	backupService, err := backup.NewService(backup.Config{DB: db, Access: access, Catalog: catalogService, RuntimeConfigs: configService, Store: sourceStore, Box: box, StorageTargets: storageService, FrozenReleaseEnvs: configService, Log: log})
	if err != nil {
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, err
	}
	materials := &workerMaterials{db: db, box: box, source: sources, secrets: secretService, inventory: inventoryService, gitsource: gitSourceService, baseURL: strings.TrimRight(config.PublicBaseURL, "/")}
	var enrollmentService *enrollment.Service
	var gateway *workergateway.Gateway
	var workerHTTP http.Handler
	var terminalBroker *terminal.Broker
	var tunnelBroker *tunnel.Broker
	var tunnelHandler *tunnel.Handler
	var terminalHandler *terminal.Handler
	if config.WorkerCACertificatePath != "" || config.WorkerCAPrivateKeyPath != "" {
		enrollmentService, err = enrollment.NewService(db, access, enrollment.Config{CACertificatePath: config.WorkerCACertificatePath, CAPrivateKeyPath: config.WorkerCAPrivateKeyPath, OnRevoke: func(identity enrollment.Identity) {
			if gateway != nil {
				gateway.Revoke(identity.ClusterID, identity.Serial)
			}
		}})
		if err != nil {
			_ = sources.Close()
			closeOwnedStore()
			_ = sessions.Close()
			_ = store.Close(db)
			return nil, err
		}
		// OnExecOutput 先注册占位闭包，终端 Broker 在网关构造完成后回填；
		// 终端未装配时（不可能出现在本分支）静默丢弃输出帧。OnDisconnect 同理：
		// 节点唯一连接从会话表移除时立即终结该节点的全部浏览器终端会话。
		gateway, err = newWorkerGateway(workergateway.Config{DB: db, Peers: enrollmentService, Builds: buildService, BuildMaterial: materials, Deployments: deploymentService, DeploymentMaterial: materials, Guard: workerGenerationGuard{service: deploymentService}, ApplicationCleanup: applicationService, Backups: backupService, PublicBaseURL: config.PublicBaseURL, Redis: sharedRedis, NodeMetrics: nodeMetricStore, OnExecOutput: func(out *platformv1.WorkerExecOutput) error {
			if terminalBroker == nil {
				return nil
			}
			return terminalBroker.HandleWorkerOutput(out)
		}, OnDisconnect: func(clusterID string) {
			if terminalBroker != nil {
				terminalBroker.CloseNodeSessions(clusterID)
			}
			if tunnelBroker != nil {
				tunnelBroker.HandleClusterDisconnect(clusterID)
			}
		}, OnError: func(error) { log.Error("worker 网关调度或状态更新失败") }})
		if err != nil {
			_ = sources.Close()
			closeOwnedStore()
			_ = sessions.Close()
			_ = store.Close(db)
			return nil, err
		}
		terminalTargets := terminalTargets{db: db, access: access}
		var handlerErr error
		terminalHandler, handlerErr = terminal.NewHandler(terminal.Config{PublicBaseURL: config.PublicBaseURL, Resolver: terminalTargets, Transport: gateway, Auditor: terminalAuditor{db: db}})
		if handlerErr != nil {
			gateway.Close()
			gateway.Wait()
			_ = sources.Close()
			closeOwnedStore()
			_ = sessions.Close()
			_ = store.Close(db)
			return nil, handlerErr
		}
		deploymentService.WithCronTrigger(gateway)
		terminalBroker = terminalHandler.Broker()
		gateway.SetTunnelKeyProtector(workergateway.SecretBoxKeyProtector(box))
		tunnelHandler, handlerErr = tunnel.NewHandler(tunnel.Config{PublicBaseURL: config.PublicBaseURL, Resolver: tunnelTargets{db: db, access: access}, Transport: gateway.TunnelTransport(), Auditor: tunnelAuditor{db: db}})
		if handlerErr != nil {
			gateway.Close()
			gateway.Wait()
			_ = sources.Close()
			closeOwnedStore()
			_ = sessions.Close()
			_ = store.Close(db)
			return nil, handlerErr
		}
		tunnelBroker = tunnelHandler.Broker()
		gateway.SetTunnelOutputHandler(tunnelBroker.DeliverOutput)
		workerHTTP = workerHandler(enrollmentService, gateway)
	}
	router := gin.New()
	// Gin 的默认异常输出会转储 Cookie 和查询串，统一使用结构化日志。
	router.Use(gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, _ any) {
		log.Error("控制面请求发生异常")
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "internal", "message": "控制面内部错误"})
	}))
	// otelconnect 拦截器只建一次，全部 Connect handler 与远端 MCP 共用。
	rpcOptions := obs.ConnectOptions()
	// 不启用默认访问日志，防止token查询串、Cookie或请求正文意外写入日志。
	mount := func(path string, handler http.Handler) {
		router.Any("/api"+path+"*method", gin.WrapH(http.StripPrefix("/api", handler)))
	}
	mount(transport.NewIdentityHandlerWithSystemStatus(identityService, sessions, log, config.DisableSystemStatus, rpcOptions...))
	// 工作空间服务共用前面创建的数据密钥环：按空间加载数据密钥并缓存派生加密器，
	// 供空间内可搜索加密字段与等值查询使用。
	workspaceService := workspace.NewService(db, access)
	// Wave 1C 生命周期清理钩子启动即断言：应用删除、共享变量回收与通知退订的
	// 协作服务必须在装配期就位，任何一环缺席都拒绝启动（清理半途的归档空间
	// 没有安全的降级路径）。
	if workspaceService == nil || applicationService == nil || sharedvarService == nil || notificationService == nil {
		if gateway != nil {
			gateway.Close()
			gateway.Wait()
		}
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, errors.New("生命周期清理钩子装配不完整：应用/共享变量/通知服务缺席")
	}
	workspaceService.ApplicationCleanup = applicationService
	workspaceService.SharedVariableCleanup = sharedvarService
	workspaceService.NotificationCleanup = notificationService
	applicationService.SharedVariableCleanup = sharedvarService
	appSummaries := bffconsole.NewAppSummaryProvider(configService, deploymentService, inventoryService, workspaceSlugReader{db: db}).WithCatalog(catalogService)
	mount(transport.NewWorkspaceHandler(workspaceService, log, rpcOptions...))
	mount(transport.NewApplicationHandler(applicationService, appSummaries, log, rpcOptions...))
	auditService := audit.NewService(access)
	mount(transport.NewAuditHandler(auditService, identityService, log, rpcOptions...))
	mount(transport.NewRuntimeConfigHandler(configService, log, rpcOptions...))
	mount(transport.NewSourceHandler(sources, log, rpcOptions...))
	observer := transport.ClusterObserver{
		SystemStatusEnabled:  !config.DisableSystemStatus,
		UpgradeImagePrefix:   strings.TrimSpace(config.UpgradeImagePrefix),
		UpgradeCheckDisabled: config.UpgradeCheckDisabled,
		UpgradeReleasesURL:   strings.TrimSpace(config.UpgradeReleasesURL),
		NodeMetrics:          nodeMetricStore,
	}
	if gateway != nil {
		observer.ReadClusterMachines = gateway.ClusterMachines
		observer.ReadSystemComponents = gateway.SystemComponents
		observer.ReadSystemComponentLogs = gateway.ReadSystemComponentLogs
		observer.ConfigureClusterMachineBuild = gateway.ConfigureClusterMachineBuild
		observer.PruneBuildCache = gateway.PruneBuildCache
		observer.TriggerPlatformUpgrade = gateway.TriggerPlatformUpgrade
	}
	// Wave 1C：装配期构建唯一的共享 platformops 服务——ConnectRPC 与 MCP 用同
	// 一实例，多集群解析（inventory.ResolveAdminCluster，读写分流）与发布源
	// 10 分钟 TTL 缓存（互斥锁保护，force 越过缓存）完全同源。
	var releaseMu sync.Mutex
	var releaseCache *platformops.ReleaseSnapshot
	fetchLatestRelease := func(ctx context.Context, releasesURL string, force bool) platformops.ReleaseSnapshot {
		releaseMu.Lock()
		defer releaseMu.Unlock()
		if !force && releaseCache != nil && time.Since(releaseCache.FetchedAt) < platformops.UpgradeCacheTTL {
			return *releaseCache
		}
		snap, fetchErr := platformops.FetchRelease(ctx, observer.UpgradeHTTPClient, releasesURL)
		if fetchErr == nil {
			releaseCache = &snap
		}
		return snap
	}
	platformOpsService, err := platformops.NewService(platformops.Config{
		Access: inventoryService,
		Audit:  inventoryService,
		Observer: platformops.Observer{
			ReadClusterMachines:          observer.ReadClusterMachines,
			ReadSystemComponents:         observer.ReadSystemComponents,
			ReadSystemComponentLogs:      observer.ReadSystemComponentLogs,
			ConfigureClusterMachineBuild: observer.ConfigureClusterMachineBuild,
			PruneBuildCache:              observer.PruneBuildCache,
			TriggerPlatformUpgrade:       observer.TriggerPlatformUpgrade,
			SystemStatusEnabled:          observer.SystemStatusEnabled,
			UpgradeImagePrefix:           observer.UpgradeImagePrefix,
			UpgradeCheckDisabled:         observer.UpgradeCheckDisabled,
			UpgradeReleasesURL:           observer.UpgradeReleasesURL,
			UpgradeHTTPClient:            observer.UpgradeHTTPClient,
		},
		ResolveAdminCluster: inventoryService.ResolveAdminCluster,
		FetchLatestRelease:  fetchLatestRelease,
	})
	if err != nil {
		if gateway != nil {
			gateway.Close()
			gateway.Wait()
		}
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, err
	}
	observer.PlatformOps = platformOpsService
	mount(transport.NewInventoryHandler(inventoryService, log, observer, rpcOptions...))
	mount(transport.NewBuildHandler(buildService, log, rpcOptions...))
	mount(transport.NewBuildSecretHandler(secretService, log, rpcOptions...))
	var runtimeLogs transport.RuntimeLogReader
	if gateway != nil {
		runtimeLogs = gateway
	}
	mount(transport.NewDeploymentHandler(deploymentService, runtimeLogs, log, rpcOptions...))
	mount(transport.NewGitSourceHandler(gitSourceService, buildService, log, rpcOptions...))
	mount(transport.NewBackupHandler(backupService, log, rpcOptions...))
	mount(transport.NewCatalogHandler(transport.CatalogDeps{Workspaces: workspaceService, Applications: applicationService, RuntimeConfigs: configService, Deployments: deploymentService, Inventory: inventoryService, Catalog: catalogService}, log, rpcOptions...))
	mount(transport.NewEnrollmentHandler(enrollmentService, log, rpcOptions...))
	// Management and revocation stay available while new sign-ins are suspended.
	mount(transport.NewOAuthAdminHandler(oauthService, log, rpcOptions...))
	// Wave 1C：通知中心 / 存储目标 / 共享变量三组 ConnectRPC。
	mount(transport.NewNotificationHandler(notificationService, log, rpcOptions...))
	mount(transport.NewStorageTargetHandler(storageService, log, rpcOptions...))
	mount(transport.NewSharedVariableHandler(sharedvarService, log, rpcOptions...))
	// OpenAPI 3.1.0 文档：显式白名单列举全部公开 platform.v1 ConnectRPC 服务
	//（WorkerGateway 明确排除），非 Connect 的 HTTP/WS 关键端点以 ExtraRoutes
	// 补充。文档在装配期构建一次并强 ETag 缓存，GET/HEAD 双路由。
	openspecServices := make([]protoreflect.ServiceDescriptor, 0, 24)
	for _, file := range []protoreflect.FileDescriptor{
		platformv1.File_platform_v1_audit_proto,
		platformv1.File_platform_v1_backup_proto,
		platformv1.File_platform_v1_build_proto,
		platformv1.File_platform_v1_build_secret_proto,
		platformv1.File_platform_v1_catalog_proto,
		platformv1.File_platform_v1_deployment_proto,
		platformv1.File_platform_v1_enrollment_proto,
		platformv1.File_platform_v1_gitsource_proto,
		platformv1.File_platform_v1_identity_proto,
		platformv1.File_platform_v1_inventory_proto,
		platformv1.File_platform_v1_notification_proto,
		platformv1.File_platform_v1_oauth_admin_proto,
		platformv1.File_platform_v1_resources_proto,
		platformv1.File_platform_v1_runtime_config_proto,
		platformv1.File_platform_v1_shared_variable_proto,
		platformv1.File_platform_v1_source_proto,
		platformv1.File_platform_v1_storage_target_proto,
	} {
		for i := range file.Services().Len() {
			openspecServices = append(openspecServices, file.Services().Get(i))
		}
	}
	openspecExtras := []openapi.ExtraRoute{
		{Method: http.MethodGet, Path: "/api/openapi.json", Summary: "本文档（OpenAPI 3.1.0 JSON，强 ETag 缓存）", Tag: "平台"},
		{Method: http.MethodPost, Path: mcp.ResourcePath, Summary: "远程 MCP（模型上下文协议）入口；Bearer PAT/OAuth 鉴权", Tag: "平台", RequestContentType: "application/json", Security: []string{openapi.SecuritySchemeBearer}},
		{Method: http.MethodGet, Path: mcp.MetadataPath, Summary: "MCP OAuth 受保护资源元数据", Tag: "平台"},
		{Method: http.MethodGet, Path: "/.well-known/oauth-authorization-server", Summary: "OAuth 2.0 授权服务器元数据", Tag: "平台"},
		{Method: http.MethodGet, Path: "/auth/csrf", Summary: "读取当前 CSRF 令牌（会话 Cookie 同源）", Tag: "平台"},
		{Method: http.MethodGet, Path: "/auth/oidc/status", Summary: "外部 OIDC 登录可用状态", Tag: "平台"},
		{Method: http.MethodPost, Path: "/auth/oidc/start", Summary: "发起外部 OIDC 登录", Tag: "平台", RequestContentType: "application/json"},
		{Method: http.MethodGet, Path: transport.OIDCCallbackPath, Summary: "外部 OIDC 登录回调", Tag: "平台"},
		{Method: http.MethodPost, Path: "/webhooks/git/{token}", Summary: "Git 提供商 webhook 回调（token+HMAC 鉴权）", Tag: "平台", Parameters: []openapi.Parameter{{Name: "token", In: "path"}}, RequestContentType: "application/json"},
		{Method: http.MethodPut, Path: "/transfer/w/{workspace}/apps/{app}/uploads/{upload}", Summary: "源码归档大文件上传（会话或 Bearer 鉴权，10 分钟截止）", Tag: "平台", Parameters: []openapi.Parameter{{Name: "workspace", In: "path"}, {Name: "app", In: "path"}, {Name: "upload", In: "path"}}, RequestContentType: "application/gzip", Security: []string{openapi.SecuritySchemeSessionCookie, openapi.SecuritySchemeBearer}},
		{Method: http.MethodGet, Path: "/transfer/w/{workspace}/apps/{app}/deployments/{deployment}/backups/{backup}", Summary: "数据库备份下载（会话或 Bearer 鉴权）", Tag: "平台", Parameters: []openapi.Parameter{{Name: "workspace", In: "path"}, {Name: "app", In: "path"}, {Name: "deployment", In: "path"}, {Name: "backup", In: "path"}}, Security: []string{openapi.SecuritySchemeSessionCookie, openapi.SecuritySchemeBearer}},
		{Method: http.MethodGet, Path: "/ws/workspaces/{workspace}/apps/{app}/terminal", Summary: "容器 Web 终端 WebSocket（会话或 Bearer 鉴权）", Tag: "平台", Parameters: []openapi.Parameter{{Name: "workspace", In: "path"}, {Name: "app", In: "path"}}, Security: []string{openapi.SecuritySchemeSessionCookie, openapi.SecuritySchemeBearer}},
		{Method: http.MethodGet, Path: "/ws/workspaces/{workspace}/apps/{app}/tunnel", Summary: "应用隧道 WebSocket", Tag: "平台", Parameters: []openapi.Parameter{{Name: "workspace", In: "path"}, {Name: "app", In: "path"}, {Name: "port", In: "query", Required: true}, {Name: "deployment", In: "query"}, {Name: "env", In: "query"}, {Name: "environment_id", In: "query"}}, Security: []string{openapi.SecuritySchemeSessionCookie, openapi.SecuritySchemeBearer}},
	}
	openspec, openspecErr := openapi.Handler(openapi.SpecOptions{
		Title:             "Yumme Platform API",
		Version:           buildinfo.String(),
		ServerURL:         strings.TrimRight(config.PublicBaseURL, "/"),
		Services:          openspecServices,
		ExtraRoutes:       openspecExtras,
		ConnectPathPrefix: "/api",
		MethodSecurity: map[string][]string{
			"/platform.v1.OAuthAdminService/ListPublicOIDCProviders": {},
			"/platform.v1.IdentityService/GetSession":                {openapi.SecuritySchemeAnonymous, openapi.SecuritySchemeBearer, openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/Login":                     {},
			"/platform.v1.IdentityService/CompletePasswordReset":     {},
			"/platform.v1.IdentityService/VerifyLoginTOTP":           {},
			"/platform.v1.IdentityService/BeginTOTPSetup":            {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/ConfirmTOTPSetup":          {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/DisableTOTP":               {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/ResetUserTOTP":             {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/CreateAccessToken":         {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/ListAccessTokens":          {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/RevokeAccessToken":         {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/ChangePassword":            {openapi.SecuritySchemeSessionCookie},
			"/platform.v1.IdentityService/Logout":                    {openapi.SecuritySchemeSessionCookie},
		},
	})
	if openspecErr != nil {
		if gateway != nil {
			gateway.Close()
			gateway.Wait()
		}
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, openspecErr
	}
	router.GET("/api/openapi.json", gin.WrapH(openspec))
	router.HEAD("/api/openapi.json", gin.WrapH(openspec))
	oidcLogin := transport.NewOIDCLogin(oauthService, sessions, strings.HasPrefix(config.PublicBaseURL, "https://"))
	// Git webhook 公共入口：token+HMAC 即凭证，运行在 Cookie 会话与 CSRF 之外，
	// 由入口分流器在受保护路由之前直接接住（见下方 entry handler）。频控来源
	// 地址与登录端点共用同一可信代理网段配置，代理后面的提供商不会全部挤在代理 IP。
	webhookClientIPs, webhookIPsErr := clientip.NewResolver(config.TrustedProxyCIDRs)
	if webhookIPsErr != nil {
		if gateway != nil {
			gateway.Close()
			gateway.Wait()
		}
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, webhookIPsErr
	}
	gitWebhook := transport.NewGitWebhookHandler(gitSourceService, buildService, db, log, webhookClientIPs).WithRedis(sharedRedis)
	router.GET("/auth/oidc/status", gin.WrapF(oidcLogin.Status))
	// Bind routes once. Check the database before each login or grant request.
	requireOAuth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			enabled, err := oauthService.Enabled(r.Context())
			if err != nil {
				http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
				return
			}
			if !enabled {
				http.NotFound(w, r)
				return
			}
			next(w, r)
		}
	}
	tokenHandler := requireOAuth(oauthService.Token)
	router.POST("/auth/oidc/start", gin.WrapF(requireOAuth(oidcLogin.Start)))
	router.GET(transport.OIDCCallbackPath, gin.WrapF(requireOAuth(oidcLogin.Callback)))
	router.GET("/.well-known/oauth-authorization-server", gin.WrapF(requireOAuth(oauthService.Metadata)))
	router.GET("/oauth/authorize", gin.WrapF(requireOAuth(authorizeEntrypoint(oauthService, sessions))))
	router.GET("/oauth/consent", gin.WrapF(requireOAuth(oauthService.Consent)))
	router.POST("/oauth/consent", gin.WrapF(requireOAuth(consentHandler(oauthService))))
	router.GET("/oauth/connections", gin.WrapF(connectionsHandler(oauthService)))
	router.POST("/oauth/connections/revoke", gin.WrapF(connectionsHandler(oauthService)))
	mcpServices := mcp.Services{
		StorageTargets:  storageService,
		SharedVariables: sharedvarService,
		NodeMetrics:     nodeMetricStore,
		Identity:        identityService,
		Workspaces:      workspaceService,
		Applications:    applicationService,
		BuildSecrets:    secretService,
		RuntimeConfigs:  configService,
		Sources:         sources,
		Builds:          buildService,
		Deployments:     deploymentService,
		RuntimeLogs:     runtimeLogs,
		GitSources:      gitSourceService,
		Inventory:       inventoryService,
		Audit:           auditService,
		Catalog:         catalogService,
		Backups:         backupService,
		Notifications:   notificationService,
		PlatformOps:     platformOpsService,
	}
	if enrollmentService != nil {
		mcpServices.Enrollment = enrollmentService
	}
	mcpServices.OAuthAdmin = oauthService
	mcpServices.OIDCProviders = oidcProviderAdmin{service: oauthService}
	remoteMCP, err := mcp.NewHTTPHandler(mcp.Config{
		PublicBaseURL:         config.PublicBaseURL,
		AuthenticatePAT:       identityService.AuthenticatePAT,
		AuthenticateOAuth:     oauthService.Authenticate,
		OAuthEnabled:          oauthService.Enabled,
		AllowInsecureLoopback: config.AllowLocalHTTP,
	}, mcpServices)
	if err != nil {
		if gateway != nil {
			gateway.Close()
			gateway.Wait()
		}
		_ = sources.Close()
		closeOwnedStore()
		_ = sessions.Close()
		_ = store.Close(db)
		return nil, err
	}
	if assets != nil {
		files := http.FileServer(http.FS(assets))
		router.NoRoute(func(c *gin.Context) {
			if c.Request.Method != http.MethodGet || strings.HasPrefix(c.Request.URL.Path, "/api/") {
				c.Status(http.StatusNotFound)
				return
			}
			path := strings.TrimPrefix(c.Request.URL.Path, "/")
			if path != "" && path != "placeholder.txt" {
				if info, err := fs.Stat(assets, path); err == nil && !info.IsDir() {
					files.ServeHTTP(c.Writer, c.Request)
					return
				}
			}
			index, err := fs.ReadFile(assets, "index.html")
			if err != nil {
				c.Status(http.StatusNotFound)
				return
			}
			c.Data(http.StatusOK, "text/html; charset=utf-8", index)
		})
	}
	protected := sessions.Middleware(router)
	// token/revoke are cookie-less OAuth protocol endpoints; MCP is the instance-level Bearer endpoint.
	// 同意页仍通过会话、同源与 CSRF 中间件，不允许协议端点借用浏览器身份。
	publicHost := strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(config.PublicBaseURL, "/"), "https://"), "http://")
	entry := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Git webhook 先于会话/CSRF 中间件分流：POST /webhooks/git/:token 只凭
		// token+HMAC 鉴权，浏览器会话与 CSRF 不适用于提供商服务器调用。
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, gitsource.WebhookURLPath) {
			gitWebhook.ServeHTTP(w, r)
			return
		}
		if r.Host == publicHost {
			switch r.URL.Path {
			case "/oauth/token":
				tokenHandler(w, r)
				return
			case "/oauth/revoke":
				oauthService.Revoke(w, r)
				return
			}
			if r.URL.Path == mcp.ResourcePath || r.URL.Path == mcp.MetadataPath {
				remoteMCP.ServeHTTP(w, r)
				return
			}
		}
		protected.ServeHTTP(w, r)
	})
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 排障标识统一为 W3C trace_id：入口 otelhttp 已解析/生成并写入上下文，
		// 响应头 X-Trace-Id 由 TraceResponseHeader 输出，日志与审计同源取值；
		// 原 X-Request-ID 请求编号体系已废除。
		w.Header().Set("Cache-Control", "no-store")
		// 保持严格 script-src 'self'，仅对 Radix UI 弹层定位、Recharts 与 Sonner 提示条放行内联样式。
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; base-uri 'none'; object-src 'none'; frame-ancestors 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		entry.ServeHTTP(w, r)
	})
	handler = observability.TraceResponseHeader(handler)
	userTransfer := sessions.TransferMiddleware(transport.TransferHandler(sources, log))
	// 无状态构建源码授权下载：Bearer 令牌自校验，无浏览器会话；与 /transfer 的大
	// 文件传输共用同一入口前缀分流。
	buildTransfer := transport.NewBuildGrantHandler(sources, box)
	// 数据库备份：worker 负载授权路由同样自校验 Bearer，与浏览器会话无关；
	// 登录用户的备份下载与源码快照同走 TransferMiddleware 会话适配，资源归属
	// 由领域服务按 runtime:read 复查。路由常量与 worker 派发路径共用，worker
	// 只依赖派发里的 transfer_url。
	backupGrants := transport.NewBackupGrantHandler(backupService)
	backupUserTransfer := sessions.TransferMiddleware(transport.UserBackupDownloadHandler(backupService, log))
	transfer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == transport.BuildSourceGrantDownloadPath {
			buildTransfer.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == transport.BackupGrantUploadPath || r.URL.Path == transport.BackupGrantDownloadPath {
			backupGrants.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/transfer/w/") && strings.Contains(r.URL.Path, "/backups/") {
			backupUserTransfer.ServeHTTP(w, r)
			return
		}
		userTransfer.ServeHTTP(w, r)
	})
	// completeSourceUploadPath 是 CompleteSourceUpload 的 Connect 过程路径；
	// 该请求在服务端解包并校验整个源码归档，耗时贴近 UploadLifetime（10 分钟）
	// 预算，256 MiB / 1 GiB 量级的合法归档不能被 30s 业务超时截断，在公共入口
	// 上单独挂载 10 分钟超时预算（与 UploadLifetime 对齐）。
	const (
		completeSourceUploadPath   = "/api/platform.v1.SourceService/CompleteSourceUpload"
		pruneBuildCachePath        = "/api/platform.v1.InventoryService/PruneBuildCache"
		triggerPlatformUpgradePath = "/api/platform.v1.InventoryService/TriggerPlatformUpgrade"
	)
	// 公共入口按前缀分流：/transfer 是源码与构建产物的大文件传输（内部已用
	// ResponseController 自设 10 分钟绝对截止），不套整体超时；其余业务路由套
	// 30s 超时预算，等价于原先服务器级 Read/WriteTimeout，二者合一端口后大文件
	// 传输不再被业务超时截断，业务请求也保留慢速请求防护。
	public := http.NewServeMux()
	public.Handle("/transfer/", transfer)
	public.Handle(completeSourceUploadPath, http.TimeoutHandler(handler, 10*time.Minute, "请求处理超时"))
	// PruneBuildCache (90s worker budget) and TriggerPlatformUpgrade (120s
	// migration Job + Deployment rollout budget) exceed the default 30s route cap.
	public.Handle(pruneBuildCachePath, http.TimeoutHandler(handler, 2*time.Minute, "请求处理超时"))
	public.Handle(triggerPlatformUpgradePath, http.TimeoutHandler(handler, 3*time.Minute, "请求处理超时"))
	if terminalHandler != nil {
		// Mount WebSocket terminal outside http.TimeoutHandler so gorilla/websocket
		// can hijack the underlying connection; idle limits are enforced by terminal.Broker.
		wsMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/tunnel") {
				tunnelHandler.ServeHTTP(w, r)
			} else {
				terminalHandler.ServeHTTP(w, r)
			}
		})
		public.Handle("/ws/", observability.TraceResponseHeader(sessions.Middleware(wsMux)))
	}
	public.Handle("/", http.TimeoutHandler(handler, 30*time.Second, "请求处理超时"))
	// 管理入口与业务分离：healthz、readyz 与 /metrics 只在管理监听暴露，公网不可达；
	// Prometheus 抓取走管理端口或由运维侧代理并做访问控制。
	admin := http.NewServeMux()
	var product *Server
	admin.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		// Liveness only: cheap and dependency-free so a restarting or
		// draining replica still counts as alive; routing decisions belong
		// to /readyz below.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	admin.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		// Readiness gates load-balancer routing: a draining replica answers
		// 503 first, then PostgreSQL and the shared Redis client must answer
		// within a 2s probe budget. Content-Type is always set before any
		// branch returns.
		w.Header().Set("Content-Type", "application/json")
		if product.draining.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"draining"}`))
			return
		}
		probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		sqlDB, err := product.DB.DB()
		if err != nil || sqlDB.PingContext(probeCtx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"database unavailable"}`))
			return
		}
		if product.ownedRedis != nil && product.ownedRedis.Ping(probeCtx).Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"redis unavailable"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	if obs.MetricsHandler != nil {
		admin.Handle("/metrics", obs.MetricsHandler)
	}
	product = &Server{Handler: public, AdminHandler: admin, WorkerHandler: workerHTTP, WorkerGateway: gateway, Sources: sources, Backups: backupService, Inventory: inventoryService, Builds: buildService, BuildSecrets: secretService, RuntimeConfigs: configService, Catalog: catalogService, Deployments: deploymentService, GitSources: gitSourceService, Enrollment: enrollmentService, OAuth: oauthService, Notifications: notificationService, StorageTargets: storageService, SharedVariables: sharedvarService, PlatformOps: platformOpsService, instanceID: instanceID, artifactVerifier: buildVerifier, artifactDeleter: buildDeleter, DB: db, Identity: identityService, Access: access, Sessions: sessions, Log: log, obs: obs, ownObs: ownObs, ownedStore: ownedStore, ownedRedis: sharedRedis, terminalBroker: terminalBroker, tunnelBroker: tunnelBroker}
	// 请求外后台循环与 Server 同生命周期；Close 时先停循环再释放数据库与会话。
	product.lifecycle = product.startLifecycle()
	// Assembly fully succeeded: disarm the deferred shared-Redis close.
	startupOK = true
	return product, nil
}

// workspaceSlugReader backs the BFF application summary with the immutable
// workspace slug; the workspace domain service has no principal-free lookup,
// so the assembly layer resolves the column directly (read-only, by ID).
type workspaceSlugReader struct{ db *gorm.DB }

func (r workspaceSlugReader) WorkspaceSlug(ctx context.Context, workspaceID string) (string, error) {
	if workspaceID == "" {
		return "", nil
	}
	var value model.Workspace
	if err := r.db.WithContext(ctx).Select("id", "slug").First(&value, "id = ?", workspaceID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	return value.Slug, nil
}

// oidcProviderAdmin adapts the oauth.Service provider CRUD (methods named
// ...OIDCProvider) onto the mcp.OIDCProviders interface (List/Create/Update/
// Delete); every call re-checks global-admin authorization inside the domain
// service, and edits hot-reload without a server restart.
type oidcProviderAdmin struct{ service *oauth.Service }

func (a oidcProviderAdmin) List(ctx context.Context, p authorization.Principal) ([]oauth.OIDCProviderView, error) {
	return a.service.ListOIDCProviders(ctx, p)
}

func (a oidcProviderAdmin) Create(ctx context.Context, p authorization.Principal, input oauth.OIDCProviderInput) (oauth.OIDCProviderView, error) {
	return a.service.CreateOIDCProvider(ctx, p, input)
}

func (a oidcProviderAdmin) Update(ctx context.Context, p authorization.Principal, id string, input oauth.OIDCProviderUpdateInput) (oauth.OIDCProviderView, error) {
	return a.service.UpdateOIDCProvider(ctx, p, id, input)
}

func (a oidcProviderAdmin) Delete(ctx context.Context, p authorization.Principal, id string) error {
	return a.service.DeleteOIDCProvider(ctx, p, id)
}

var _ mcp.OIDCProviders = oidcProviderAdmin{}

// SweepTransient purges expired or consumed intermediate rows that no consumer
// can use anymore: one-time activation/reset tokens, shared idempotency keys
// past their TTL, expired OAuth sessions (consumed authorize codes / expired
// grants), and audit events past the instance retention window. Run from the
// background lifecycle alongside the other cleanup loops; failures are
// reported and retried on the next tick.
func (s *Server) SweepTransient(ctx context.Context) error {
	now := time.Now().UTC()
	var errs []error
	if _, err := s.Identity.PruneExpiredTokens(ctx, now); err != nil {
		errs = append(errs, err)
	}
	if _, err := store.PruneExpiredIdempotencyKeys(ctx, s.DB, now); err != nil {
		errs = append(errs, err)
	}
	if s.OAuth != nil {
		if _, err := s.OAuth.PruneExpiredSessions(ctx, now); err != nil {
			errs = append(errs, err)
		}
	}
	// 审计事件按实例 retention 设置的保留天数过期清理；未配置时按默认 90 天。
	// 保留窗口读取失败只记录并跳过本轮审计清理，不影响其他瞬态清理。
	cutoff, retentionErr := auditRetentionCutoff(ctx, s.DB, now)
	if retentionErr != nil {
		errs = append(errs, retentionErr)
	} else if removed, pruneErr := audit.PruneExpired(ctx, s.DB, cutoff); pruneErr != nil {
		errs = append(errs, pruneErr)
	} else if removed > 0 {
		s.Log.Info("audit events pruned", zap.Int64("removed", removed), zap.Time("cutoff", cutoff))
	}
	return errors.Join(errs...)
}

func auditRetentionCutoff(ctx context.Context, db *gorm.DB, now time.Time) (time.Time, error) {
	setting, err := inventory.ReadSetting(db.WithContext(ctx))
	if err != nil {
		return time.Time{}, err
	}
	return now.AddDate(0, 0, -int(setting.AuditRetentionDays)), nil
}

// buildOutboundNetPolicy compiles the per-purpose maintainer allowlists into
// an immutable netguard policy. Every entry must read <purpose>=<value> with
// purpose ∈ {storage, notification, smtp, registry} (case-insensitive,
// trimmed): a missing '=', an empty value or an unknown purpose is a startup
// configuration error, as is any CIDR netguard.ParseCIDRs rejects. Hosts
// accept exact names and '.suffix' / '*.suffix' entries. AllowHTTP stays
// false: the default posture is public HTTPS only (and mandatory SMTP TLS);
// the entries merely un-block allowlisted private targets for their specific
// purpose and never widen the definition of a public address.
func buildOutboundNetPolicy(cidrs, hosts []string) (*netguard.Policy, error) {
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

// openSourceStore 返回源码归档使用的对象存储。注入的 SourceStore 原样使用；否则按
// ObjectStore* 配置自建 S3 客户端，并作为第二个返回值交给调用方负责关闭。
// 控制面不使用本地磁盘，所以没有“未配置就退回本地目录”的默认路径。
func openSourceStore(config Config) (objectstore.Store, *objectstore.S3, error) {
	if config.SourceStore != nil {
		return config.SourceStore, nil, nil
	}
	if config.ObjectStoreEndpoint == "" || config.ObjectStoreBucket == "" || config.ObjectStoreAccessKey == "" || config.ObjectStoreSecretKey == "" {
		return nil, nil, errors.New("必须配置对象存储（源码归档不使用本地磁盘）：端点、桶、访问密钥 ID 和访问密钥")
	}
	client, err := objectstore.NewS3(objectstore.Config{
		Endpoint: config.ObjectStoreEndpoint, Region: config.ObjectStoreRegion, Bucket: config.ObjectStoreBucket,
		AccessKey: config.ObjectStoreAccessKey, SecretKey: config.ObjectStoreSecretKey, AllowLocalHTTP: config.AllowLocalHTTP,
	})
	if err != nil {
		return nil, nil, err
	}
	return client, client, nil
}

// CloseTerminals ends every live container web terminal session: browser
// WebSockets close and each session's CLOSE command is relayed over the
// still-live worker mTLS streams. Graceful shutdown must call this BEFORE
// WorkerGateway.Close so the CLOSE frames actually reach the workers; Close()
// below follows that order, and the broker's CloseAll is idempotent.
func (s *Server) CloseTerminals() {
	if s.tunnelBroker != nil {
		s.tunnelBroker.CloseAll()
	}
	if s.terminalBroker != nil {
		s.terminalBroker.CloseAll()
	}
}

// MarkDraining flips the readiness probe to 503 so load balancers stop
// routing new traffic while graceful shutdown finishes in-flight work. The
// CLI shutdown path calls it before closing any listener, and Close calls
// it first so direct callers drain too.
func (s *Server) MarkDraining() {
	s.draining.Store(true)
}

func (s *Server) Close() error {
	// Readiness flips before anything is torn down, mirroring the CLI's
	// drain-first shutdown order for direct callers of Close.
	s.MarkDraining()
	s.lifecycle.Close()
	// 先终结终端会话再关网关：会话拆除要经网关给 worker 发 CLOSE。
	s.CloseTerminals()
	if s.WorkerGateway != nil {
		s.WorkerGateway.Close()
		s.WorkerGateway.Wait()
	}
	_ = s.Sources.Close()
	if s.ownedStore != nil {
		s.ownedStore.Close()
	}
	if s.ownedRedis != nil {
		_ = s.ownedRedis.Close()
	}
	err := s.Sessions.Close()
	dbErr := store.Close(s.DB)
	_ = s.Log.Sync()
	if s.ownObs && s.obs != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.obs.Shutdown(shutdownCtx)
	}
	if err != nil {
		return err
	}
	return dbErr
}

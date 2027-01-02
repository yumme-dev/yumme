// Package workercli 装配执行宿主机上的登记和运行命令。
package workercli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/kubeexec"
	"github.com/yumme-dev/yumme/internal/infra/kubetunnel"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"github.com/yumme-dev/yumme/internal/lib/observability"
	"github.com/yumme-dev/yumme/internal/lib/startupconfig"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// workerAgentVersion 生成 worker 连接控制面时上报的版本串。
func workerAgentVersion() string {
	return "yumme-worker/" + buildinfo.Current().Version
}

// applyBuildOnlyCapabilities pins a worker to the build role: only the Build
// capability stays true; runtime/ingress/metrics report false so the run
// assembly skips the web terminal manager and kubelet metrics collector.
func applyBuildOnlyCapabilities(capabilities *kube.InstalledCapabilities) {
	capabilities.Runtime = false
	capabilities.Ingress = false
	capabilities.Metrics = false
}

func Execute(ctx context.Context, args []string) error {
	settings, err := startupconfig.Load(args)
	if err != nil {
		return err
	}
	command := newRoot(settings)
	command.SetArgs(args)
	return command.ExecuteContext(ctx)
}

// generationClientHolder 让执行器在写入 Kubernetes 前复用 worker 客户端的
// mTLS 连接检查 generation。run 命令完成客户端装配后回填引用。
type generationClientHolder struct {
	mu     sync.Mutex
	client workerexec.GenerationClient
}

func (h *generationClientHolder) CheckGeneration(ctx context.Context, request *platformv1.WorkerGenerationRequest) error {
	h.mu.Lock()
	client := h.client
	h.mu.Unlock()
	if client == nil {
		return errors.New("worker客户端尚未装配完成")
	}
	return client.CheckGeneration(ctx, request)
}

func newRoot(settings map[string]any) *cobra.Command {
	worker, config := startupconfig.NewCommand("yumme-worker", "注册并运行本节点 worker 进程", settings)
	worker.Version = buildinfo.String()
	var registerServer, registerToken, registerStateDir, registerCAFile string
	register := &cobra.Command{Use: "register", Short: "用一次性注册码向控制面登记worker身份", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var serverCA []byte
		if registerCAFile != "" {
			data, err := os.ReadFile(registerCAFile)
			if err != nil {
				return err
			}
			serverCA = data
		}
		state, err := workerexec.Register(cmd.Context(), workerexec.RegisterOptions{Server: registerServer, Token: registerToken, StateDir: registerStateDir, ServerCA: serverCA})
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(state)
	}}
	register.Flags().StringVar(&registerServer, "server", "", "控制面 worker 专用HTTPS入口地址")
	register.Flags().StringVar(&registerToken, "token", "", "全局管理员签发的一次性注册码")
	register.Flags().StringVar(&registerStateDir, "state-dir", "", "worker状态目录（0700，保存私钥/证书/CA/身份）")
	register.Flags().StringVar(&registerCAFile, "server-ca-file", "", "可选控制面CA证书PEM路径（自签部署）")
	for _, name := range []string{"server", "token", "state-dir"} {
		_ = register.MarkFlagRequired(name)
	}

	var (
		runServer, runStateDir, runStateSecret, kubeAPIServer, kubeCAFile, kubeTokenFile string
		runServerCAFile, runRegisterToken, runRegisterTokenFile                          string
		buildNamespace, runtimeNamespace                                                 string
		storageClass, ingressClass, ingressCertResolver                                  string
		ingressNamespace, ingressPodSelector                                             string
		disableNetworkPolicy, buildOnly                                                  bool
		qualificationFile, journalDir                                                    string
		observeInterval, rotationCheckInterval                                           time.Duration
		buildKitAddr, hostBuildCtl                                                       string
		kubeletPort                                                                      int
		railpackFrontendImage, railpackPath                                              string
		buildConcurrency                                                                 int
	)
	run := &cobra.Command{Use: "run", Short: "以已登记身份运行集群级 worker 执行内核", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		obs, err := observability.Start(cmd.Context(), observability.Options{ServiceName: "yumme-worker", OTLPEndpoint: config.GetString("otel-endpoint"), LogLevel: config.GetString("log-level")})
		if err != nil {
			return err
		}
		// 与 serve 同理：冲刷用的超时 ctx 在退出时创建，不能提前建好放到 defer。
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = obs.Shutdown(shutdownCtx)
		}()
		var runServerCA []byte
		if runServerCAFile != "" {
			data, err := os.ReadFile(runServerCAFile)
			if err != nil {
				return err
			}
			runServerCA = data
		}
		if kubeAPIServer == "" && kubeCAFile == "" && kubeTokenFile == "" {
			if api, ca, tok, ok := workerexec.InClusterKubeDefaults(); ok {
				kubeAPIServer, kubeCAFile, kubeTokenFile = api, ca, tok
			}
		}
		restConfig, err := workerexec.NodeRESTConfig(kubeAPIServer, kubeCAFile, kubeTokenFile)
		if err != nil {
			return err
		}
		client, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			return err
		}
		var stateSecretNS, stateSecretName string
		if strings.TrimSpace(runStateSecret) != "" {
			stateSecretNS, stateSecretName, err = workerexec.ParseStateSecretRef(runStateSecret)
			if err != nil {
				return err
			}
		}
		// 容器化无状态模式：优先从 Kubernetes Secret 恢复 mTLS 证书到本地临时目录（0 PVC）。
		if stateSecretName != "" {
			if _, statErr := os.Stat(filepath.Join(runStateDir, workerexec.StateIdentityFile)); errors.Is(statErr, os.ErrNotExist) {
				if _, err := workerexec.RestoreStateFromSecret(cmd.Context(), client, stateSecretNS, stateSecretName, runStateDir); err != nil {
					return err
				}
			}
		}
		// 支持容器化自动引导：状态目录尚无身份文件且提供一次性注册码时，启动前自动完成登记，
		// 并在启用 --state-secret 时立即同步持久化到 Kubernetes Secret。
		if _, statErr := os.Stat(filepath.Join(runStateDir, workerexec.StateIdentityFile)); errors.Is(statErr, os.ErrNotExist) {
			token := strings.TrimSpace(runRegisterToken)
			if token == "" && runRegisterTokenFile != "" {
				raw, err := os.ReadFile(runRegisterTokenFile)
				if err != nil {
					return err
				}
				token = strings.TrimSpace(string(raw))
			}
			if token != "" {
				if runServer == "" {
					return errors.New("worker自动登记必须显式提供 --server")
				}
				if _, err := workerexec.Register(cmd.Context(), workerexec.RegisterOptions{
					Server: runServer, Token: token, StateDir: runStateDir, ServerCA: runServerCA,
				}); err != nil {
					return err
				}
				if stateSecretName != "" {
					if err := workerexec.SyncStateToSecret(cmd.Context(), client, stateSecretNS, stateSecretName, runStateDir); err != nil {
						return err
					}
				}
			}
		}
		keyPEM, certPEM, caPEM, identity, err := workerexec.LoadNodeState(runStateDir)
		if err != nil {
			return err
		}
		// TLS 证书经 holder 回调读取：证书轮换成功后回填 holder，已 Clone 的
		// 网关客户端无需重建即可在新握手使用新证书。
		holder, err := workerexec.NewCertificateHolder(certPEM, keyPEM)
		if err != nil {
			return err
		}
		if runServer == "" {
			runServer = identity.Server
		}
		facts, err := workerexec.InspectCluster(cmd.Context(), client)
		if err != nil {
			return err
		}
		node := kube.NodeTarget{Name: "cluster", UID: types.UID(facts.UID)}
		capabilities, err := workerexec.LoadInstalledCapabilities(qualificationFile, railpackFrontendImage)
		if err != nil {
			return err
		}
		// Real kubelet :10250 capability probe (skipped for --build-only): an
		// unreachable or unauthorized kubelet degrades Metrics to false instead of
		// reporting a capability the worker cannot exercise.
		var metricsProbe *bool
		if !buildOnly {
			probe := workerexec.ProbeKubeletMetrics(cmd.Context(), client, restConfig, kubeletPort)
			metricsProbe = &probe
		}
		// Self-probe readiness from the effective configuration (installation
		// file plus CLI flags); no offline qualification record or ID exists.
		capabilities = workerexec.ProbeCapabilities(workerexec.CapabilityProbe{Installed: capabilities, BuildKitAddr: buildKitAddr, HostBuildCtl: hostBuildCtl, MetricsProbe: metricsProbe})
		// --build-only pins the worker to the build role: runtime/ingress/metrics
		// report false and their subsystems (web terminal manager, kubelet
		// metrics collector) below stay off because assembly gates on these
		// capabilities; only Build remains true (fail-closed when the node
		// cannot actually build).
		if !buildOnly && !capabilities.Metrics {
			obs.Logger.Warn("kubelet :10250 metrics 探测失败（不可达/未授权），本次运行停用节点指标采集")
		}
		if buildOnly {
			applyBuildOnlyCapabilities(&capabilities)
		}
		adapter, err := kube.NewFromRESTConfig(restConfig, kube.Config{Node: node, BuildNamespace: buildNamespace, RuntimeNamespace: runtimeNamespace, Installed: capabilities, StorageClass: storageClass, IngressClass: ingressClass, IngressCertResolver: ingressCertResolver, IngressNamespace: ingressNamespace, IngressPodSelector: ingressPodSelector, DisableNetworkPolicy: disableNetworkPolicy})
		if err != nil {
			return err
		}
		guard := &generationClientHolder{}
		runOptions := workerexec.Options{Adapter: adapter, Client: client, Node: node, BuildNamespace: buildNamespace, RuntimeNamespace: runtimeNamespace, Generation: workerexec.GenerationGuard(guard), ObserveInterval: observeInterval, Installed: capabilities, BuildKitAddr: buildKitAddr, HostBuildCtl: hostBuildCtl, RailpackPath: railpackPath, BuildConcurrency: buildConcurrency}
		// The container web terminal operates inside prod-<slug> namespaces;
		// the runtime capability is always self-probed ready for a running worker.
		var execManager *kubeexec.Manager
		var tunnelManager *kubetunnel.Manager
		if capabilities.Runtime {
			execManager, err = kubeexec.NewManager(kubeexec.Options{Client: client, RESTConfig: restConfig})
			if err != nil {
				return err
			}
			runOptions.Exec = execManager
			tunnelManager, err = kubetunnel.NewManager(kubetunnel.Options{Client: client, RestConfig: restConfig})
			if err != nil {
				return err
			}
			defer tunnelManager.CloseAll()
		}
		// Metrics stay fail-closed: ProbeCapabilities only reports metrics with a
		// collector path (cluster-wide scraping in cluster mode, or an explicit
		// kubelet endpoint on single nodes).
		if capabilities.Metrics {
			caData, err := os.ReadFile(kubeCAFile)
			if err != nil {
				return err
			}
			// The SA token is projected as a file and rotates hourly: pass the
			// path (existence-checked, never read once into a static string) so
			// the metrics collector hot-reloads it after a 401.
			if _, err := os.Stat(kubeTokenFile); err != nil {
				return err
			}
			runOptions.MetricsEnabled = true
			runOptions.KubeletMetrics = &kube.MetricsConfig{KubeletPort: kubeletPort, CAData: caData, BearerTokenFile: kubeTokenFile}
		}
		executor, err := workerexec.NewExecutor(runOptions)
		if err != nil {
			return err
		}
		// Bind persistent collectors to the worker process lifecycle so shutdown
		// tears them down deterministically via StopAllCollectors.
		executor.SetLifecycleContext(cmd.Context())
		executor.PrimeMetrics()
		if journalDir == "" {
			journalDir = filepath.Join(runStateDir, "journal")
		}
		journal, err := workerclient.OpenJournal(journalDir, 0)
		if err != nil {
			return err
		}
		defer journal.Close()
		rootCAs, err := workerRootCAs(caPEM, runServerCA)
		if err != nil {
			return err
		}
		var tunnelHandler workerclient.TunnelCommandHandler
		if tunnelManager != nil {
			tunnelHandler = tunnelManager
		}
		workerClient, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{
			URL: runServer, NodeID: identity.NodeID, WorkerID: identity.WorkerID, Version: workerAgentVersion(),
			TLS:     &tls.Config{MinVersion: tls.VersionTLS12, GetClientCertificate: holder.GetClientCertificate, RootCAs: rootCAs},
			Journal: journal, Executor: executor,
			Tunnel: tunnelHandler, TriggerCronJob: executor.TriggerCronJob,
			NodeMetrics: func(ctx context.Context) *platformv1.WorkerNodeMetricBatch {
				if !capabilities.Metrics {
					return nil
				}
				return executor.CollectNodeMetricBatch(ctx, facts.UID)
			},
			Cleanup: func(ctx context.Context, request *platformv1.WorkerCleanupCommand, check func(context.Context) error) (bool, bool, string) {
				return cleanupApplication(ctx, adapter, node, request, check)
			},
			SystemLogs: func(ctx context.Context, request *platformv1.WorkerSystemLogRequest) *platformv1.WorkerSystemLogResponse {
				return workerexec.ReadSystemComponentLogs(ctx, client, request)
			},
			ReadRuntimeLogs: func(ctx context.Context, request *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse {
				return executor.ReadRuntimeLogs(ctx, request)
			},
			ListRuntimePods: func(ctx context.Context, request *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
				return executor.ListRuntimePods(ctx, request)
			},
			ListRuntimePodEvents: func(ctx context.Context, request *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse {
				return executor.ListRuntimePodEvents(ctx, request)
			},
			RestartRuntimePod: func(ctx context.Context, request *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse {
				return executor.RestartRuntimePod(ctx, request)
			},
			ConfigureMachineBuild: func(ctx context.Context, request *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
				return workerexec.ConfigureClusterMachineBuild(ctx, client, executor.BuildPool(), request)
			},
			// BuildKit 缓存清理与受控自升级：直接落到本 worker 的 BuildPool 与
			// 集群客户端；错误码由 workerexec 层结构化返回，不中断流。
			PruneBuildCache: func(ctx context.Context, request *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
				return workerexec.PruneBuildCache(ctx, executor.BuildPool(), workerexec.BuildCachePruneOptions{BuildctlPath: hostBuildCtl}, request)
			},
			UpgradePlatform: func(ctx context.Context, request *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
				return workerexec.UpgradePlatform(ctx, client, workerexec.PlatformUpgradeOptions{}, request)
			},
			// 数据库备份/恢复：落到本 worker 的集群客户端创建目标空间命名空间内的
			// 一次性备份Job；helper镜像自动取自本 worker 自身Deployment，错误码由
			// workerexec/kube 层结构化返回，不中断流。
			Backup: func(ctx context.Context, request *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
				return workerexec.RunBackupTask(ctx, client, workerexec.BackupOptions{}, request)
			},
			Heartbeat: func() *platformv1.WorkerHeartbeat {
				probeContext, cancel := context.WithTimeout(cmd.Context(), 2*time.Second)
				defer cancel()
				executor.RefreshBuildPool(probeContext)
				report := executor.ReadClusterMachines(probeContext)
				systemReport := executor.ReadSystemComponents(probeContext)
				return &platformv1.WorkerHeartbeat{ClusterNodeUid: facts.UID, Os: facts.OS, Arch: facts.Arch, ClusterMachines: report, SystemComponents: systemReport, ReportedBuildCapacity: int32(executor.ReportedBuildCapacity())}
			},
			Qualification: func(nonce string) *platformv1.WorkerQualification {
				// Self-reported capabilities travel directly on this
				// certificate-authenticated stream; the gateway verifies the
				// welcome nonce before persisting the readiness booleans.
				return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: facts.UID, Os: facts.OS, Arch: facts.Arch, Build: capabilities.Build, Runtime: capabilities.Runtime, Ingress: capabilities.Ingress, Metrics: capabilities.Metrics}
			},
			Instrumentation: obs.ConnectClientOptions(),
			OnError:         func(err error) { obs.Logger.Error("worker错误", zap.Error(err)) },
		})
		if err != nil {
			return err
		}
		guard.mu.Lock()
		guard.client = workerClient
		guard.mu.Unlock()
		// 自动证书轮换：到达身份文件的 RotateAfter 即向控制面换发新证书并
		// 回填 holder；失败只记录并按检查间隔重试（服务端7天窗口兜底），
		// 不影响窗口内旧证书的现有连接。
		rotationCfg := workerexec.RotationManagerConfig{
			Server: runServer, StateDir: runStateDir, ServerCA: runServerCA, RotationCheckInterval: rotationCheckInterval,
			OnRotationError: func(err error) {
				fmt.Fprintln(cmd.ErrOrStderr(), "worker轮换错误:", err)
			},
		}
		if stateSecretName != "" {
			rotationCfg.OnRotated = func(syncCtx context.Context) error {
				return workerexec.SyncStateToSecret(syncCtx, client, stateSecretNS, stateSecretName, runStateDir)
			}
		}
		rotation, err := workerexec.NewRotationManager(rotationCfg, holder)
		if err != nil {
			return err
		}
		rotationContext, cancelRotation := context.WithCancel(cmd.Context())
		defer cancelRotation()
		go func() { _ = rotation.Run(rotationContext) }()
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "worker %s/%s 连接 %s（节点UID %s）\n", identity.NodeID, identity.WorkerID, runServer, facts.UID)
		// ctx由进程信号控制；流断开由WorkerClient自动重连，Kubernetes长执行独立于流连接。
		err = workerClient.Run(cmd.Context())
		// 进程退出/断开时终止全部终端会话。
		if execManager != nil {
			execManager.CloseAll()
		}
		// 进程退出时停止全部持久运行采集器并等待退出。
		executor.StopAllCollectors()
		return err
	}}
	run.Flags().StringVar(&runServer, "server", "", "控制面 worker 专用HTTPS入口地址（缺省用身份文件记录值）")
	run.Flags().StringVar(&runStateDir, "state-dir", "", "worker状态目录（0700；启用 --state-secret 时可使用 emptyDir）")
	run.Flags().StringVar(&runStateSecret, "state-secret", "", "可选将 worker mTLS 证书持久化到 Kubernetes Secret（<namespace>/<name>，实现 0 PVC 真无状态）")
	run.Flags().StringVar(&runServerCAFile, "server-ca-file", "", "可选控制面CA证书PEM路径（自签部署，与 register 同义）")
	run.Flags().StringVar(&runRegisterToken, "register-token", "", "可选一次性注册码（状态目录尚无证书时自动完成登记）")
	run.Flags().StringVar(&runRegisterTokenFile, "register-token-file", "", "可选一次性注册码文件路径（状态目录尚无证书时自动完成登记）")
	run.Flags().DurationVar(&rotationCheckInterval, "rotation-check-interval", time.Hour, "证书轮换检查间隔（默认1小时）")
	run.Flags().StringVar(&kubeAPIServer, "kube-apiserver", "", "Kubernetes HTTPS API server地址（容器内留空时自动读取 In-Cluster 服务地址，绝不读取 kubeconfig）")
	run.Flags().StringVar(&kubeCAFile, "kube-ca-file", "", "集群CA证书PEM路径（容器内留空时自动读取 ServiceAccount CA）")
	run.Flags().StringVar(&kubeTokenFile, "kube-token-file", "", "受限服务账户令牌文件路径（容器内留空时自动读取 ServiceAccount Token）")
	run.Flags().StringVar(&buildNamespace, "build-namespace", "yumme-build", "兼容回退用构建Job命名空间（默认 yumme-build）")
	run.Flags().StringVar(&runtimeNamespace, "runtime-namespace", "yumme-runtime", "兼容回退用应用运行时命名空间（默认 yumme-runtime）")
	run.Flags().StringVar(&storageClass, "storage-class", "", "可选持久卷StorageClass")
	run.Flags().StringVar(&ingressClass, "ingress-class", "", "可选IngressClass")
	run.Flags().StringVar(&ingressNamespace, "ingress-namespace", kube.DefaultIngressNamespace, "应用命名空间入站隔离 NetworkPolicy 放行的 Ingress 控制器所在命名空间")
	run.Flags().StringVar(&ingressPodSelector, "ingress-pod-selector", kube.DefaultIngressPodSelector, "放行的 Ingress 控制器 Pod 标签选择器（逗号分隔 k=v）")
	run.Flags().BoolVar(&disableNetworkPolicy, "disable-network-policy", false, "不创建应用命名空间的入站隔离 NetworkPolicy")
	run.Flags().StringVar(&ingressCertResolver, "ingress-cert-resolver", "", "可选Traefik ACME certResolver 名称（如 letsencrypt），用于未绑定预置 Secret 的应用自动签发 HTTPS 证书")
	run.Flags().StringVar(&qualificationFile, "qualification-file", "", "可选安装配置JSON文件（railpack_frontend_image 等；能力就绪由 worker 自探后自报）")
	run.Flags().StringVar(&journalDir, "journal-dir", "", "可选事件journal目录（缺省为state-dir/journal）")
	run.Flags().StringVar(&buildKitAddr, "buildkit-addr", "", "构建服务地址：支持容器内 tcp://yumme-buildkit:1234 或宿主机 unix://...（启用构建能力时必填）")
	run.Flags().StringVar(&hostBuildCtl, "buildctl-path", "", "buildctl 固定二进制路径（启用构建能力时必填）")
	run.Flags().StringVar(&railpackFrontendImage, "railpack-frontend-image", "", "可选 Railpack BuildKit 前端镜像（digest 钉住，覆盖资格文件）；与所用 Railpack 版本配套。未配置时本节点拒绝没有 Dockerfile 的构建")
	run.Flags().StringVar(&railpackPath, "railpack-path", "", "Railpack 固定二进制路径（与 --railpack-frontend-image 同时配置才接受没有 Dockerfile 的构建）")
	run.Flags().IntVar(&kubeletPort, "kubelet-port", 10250, "抓取集群各节点 kubelet /metrics/resource 使用的 HTTPS 端口")
	run.Flags().IntVar(&buildConcurrency, "build-concurrency", 0, "并发构建槽位上限（0=自动：多节点按 BuildKit DaemonSet 容量，单端点按本节点资源推导；最大 32）")
	run.Flags().BoolVar(&buildOnly, "build-only", false, "只承担构建角色：runtime/ingress/metrics 能力与相应子系统全部关闭，只上报构建能力")
	run.Flags().DurationVar(&observeInterval, "observe-interval", 0, "可选部署观察间隔（默认5秒）")
	_ = run.MarkFlagRequired("state-dir")
	versionCmd := &cobra.Command{Use: "version", Short: "输出 worker 版本信息", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), buildinfo.String())
		return err
	}}
	worker.AddCommand(register, run, versionCmd, newBackupTransferCommand())
	return worker
}

// workerRootCAs 构造 worker 长连接校验控制面服务端证书时使用的根证书池：
// 显式指定 --server-ca-file 时仅信任状态目录 CA 与该文件，未指定时在系统根证书池上追加状态目录 CA。
func workerRootCAs(stateCAPEM, serverCAPEM []byte) (*x509.CertPool, error) {
	check := x509.NewCertPool()
	if !check.AppendCertsFromPEM(stateCAPEM) {
		return nil, errors.New("worker状态目录CA无效，请重新执行 yumme-worker register")
	}
	if len(serverCAPEM) > 0 {
		if !check.AppendCertsFromPEM(serverCAPEM) {
			return nil, errors.New("--server-ca-file 内容不是有效的 PEM 证书")
		}
		return check, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(stateCAPEM)
	return pool, nil
}

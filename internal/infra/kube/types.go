// Package kube 是 worker 内的类型化 Kubernetes 适配器，不读取 kubeconfig，不访问宿主 Shell/SSH/socket。
// 控制面负责授权、不可变快照、操作串行化和结果持久化；本包只返回执行证据。
package kube

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

const (
	Platform           = "linux/amd64"
	LabelManaged       = "yumme.dev/managed-by"
	LabelWorkspace     = "yumme.dev/workspace"
	LabelApplication   = "yumme.dev/application"
	LabelDeployment    = "yumme.dev/deployment"
	LabelAttempt       = "yumme.dev/attempt"
	LabelNodeUID       = "yumme.dev/node-uid"
	LabelRelease       = "yumme.dev/release"
	LabelGeneration    = "yumme.dev/generation"
	LabelOperation     = "yumme.dev/operation"
	annotationSnapshot = "yumme.dev/snapshot-sha256"
)

var (
	ErrInvalid          = errors.New("Kubernetes执行参数无效")
	ErrOwnership        = errors.New("Kubernetes资源身份不匹配，拒绝接管")
	ErrNotReady         = errors.New("节点未启用所需能力")
	ErrGeneration       = errors.New("操作已被新的期望generation替代")
	ErrJobLost          = errors.New("已确认的Job消失，禁止在同一attempt补跑")
	digestPattern       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	certResolverPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
)

type NodeTarget struct {
	Name string
	UID  types.UID
}

// InstalledCapabilities 来自节点本机的安装配置（--qualification-file 或等价 CLI 参数），
// 不能由API连通或fake测试自动产生。放宽LSM和no-process-sandbox的开关仅允许显式
// 安装决策；默认不放宽。能力就绪布尔改由 worker 自探有效配置后经 mTLS 网关直接
// 自报（见 workerexec.ProbeCapabilities），控制面不再持有独立资格审批记录。
type InstalledCapabilities struct {
	Build, Runtime, Ingress, Metrics                        bool
	RunnerImage, BuildKitImage                              string
	SeccompUnconfined, AppArmorUnconfined, NoProcessSandbox bool
	// AllowPrivilegeEscalation 允许构建容器 exec setuid 助手（如 rootlesskit 的 newuidmap），
	// 解除 no_new_privs。实机验收发现：嵌套 rootless userns 需要它，由资格记录显式授权。
	AllowPrivilegeEscalation bool
	// HostBuild 构建改由 worker 进程在宿主机直接驱动节点级 rootless BuildKit
	// 守护（实机验收发现：k8s pod 内嵌套 rootless 被 containerd 锁定挂载与
	// 默认 seccomp 双重封锁，privileged 方案违背安全不变量）。仅作为构建
	// 执行路径开关；部署仍走 Kubernetes pod 且不随此开关放宽。
	HostBuild bool
	// RailpackFrontendImage 是 Railpack 的 BuildKit 前端镜像，必须以 digest 钉住并与固定的
	// Railpack 版本配套。空值表示本节点不接受没有 Dockerfile 的构建（失败关闭）。
	// 只来自安装配置，控制面与构建请求都不能下发：前端镜像等同于在 BuildKit 内执行的代码。
	RailpackFrontendImage string
}

type Config struct {
	Node NodeTarget
	// ClusterMode 为真时表示集群级 worker（一个 k3s 集群仅需一个 worker）：
	// Node.UID 为 kube-system 命名空间 UID，应用与构建 Pod 不再硬编码 NodeName，
	// 交由 kube-scheduler 在集群内所有就绪的 linux/amd64 节点间自动调度。
	ClusterMode                      bool
	BuildNamespace, RuntimeNamespace string
	Installed                        InstalledCapabilities
	BuildDeadline                    time.Duration
	StorageClass                     string
	IngressClass                     string
	// IngressCertResolver 为可选的 Traefik ACME certResolver 名称（如 letsencrypt）。
	// 启用后，未显式绑定预置 TLS Secret 的 HTTP 应用 Ingress 自动注入 Traefik ACME 注解以签发公网 HTTPS 证书。
	IngressCertResolver string
}

type Adapter struct {
	client       kubernetes.Interface
	streamClient kubernetes.Interface
	config       Config
}

// New 不创建默认fake，也不隐式读取环境或本机认证材料。
func New(client kubernetes.Interface, config Config) (*Adapter, error) {
	if client == nil || config.Node.Name == "" || config.Node.UID == "" {
		return nil, fmt.Errorf("%w: client与节点身份必填", ErrInvalid)
	}
	for _, ns := range []string{config.BuildNamespace, config.RuntimeNamespace} {
		if len(validation.IsDNS1123Label(ns)) != 0 {
			return nil, fmt.Errorf("%w: namespace", ErrInvalid)
		}
	}
	if config.BuildNamespace == config.RuntimeNamespace {
		return nil, fmt.Errorf("%w: 构建与运行namespace必须分离", ErrInvalid)
	}
	if config.BuildDeadline == 0 {
		config.BuildDeadline = 30 * time.Minute
	}
	if config.BuildDeadline < time.Second || config.BuildDeadline > 2*time.Hour {
		return nil, fmt.Errorf("%w: 构建deadline必须为1秒至2小时", ErrInvalid)
	}
	if config.IngressCertResolver != "" && !certResolverPattern.MatchString(config.IngressCertResolver) {
		return nil, fmt.Errorf("%w: IngressCertResolver 名称不合法", ErrInvalid)
	}
	return &Adapter{client: client, config: config}, nil
}

func ptr[T any](v T) *T { return &v }
func shortHash(value string) string {
	s := sha256.Sum256([]byte(value))
	return hex.EncodeToString(s[:])[:32]
}
func JobName(attemptID string) string     { return "yb-" + shortHash(attemptID) }
func AppName(applicationID string) string { return "ya-" + shortHash(applicationID) }

// Namespace and workload naming: runtime namespaces follow <env>-<space>
// (defaulting empty env to prod), build namespaces follow build-<space>, and
// Deployment/Service names follow <app>-<deployment> (default deployment slug
// "default"). The worker bootstraps missing namespaces with platform ownership
// labels (see BootstrapBuild/RuntimeNamespace*).
const EnvProd = naming.DefaultEnvironmentSlug

var forbiddenRuntimeNamespaces = map[string]bool{
	"default":         true,
	"kube-system":     true,
	"kube-public":     true,
	"kube-node-lease": true,
	"yumme-system":    true,
	"yumme-build":     true,
	"yumme-runtime":   true,
}

func BuildNamespaceFor(spaceSlug string) string { return "build-" + spaceSlug }

// RuntimeNamespaceForEnv derives the runtime namespace <env>-<space> for an
// environment and workspace slug, defaulting an empty envSlug to prod.
func RuntimeNamespaceForEnv(envSlug, spaceSlug string) string {
	return naming.RuntimeNamespace(envSlug, spaceSlug)
}

func RuntimeNamespaceFor(spaceSlug string) string { return RuntimeNamespaceForEnv("", spaceSlug) }

// DeployedNameFor derives the canonical Deployment/Service/Ingress name
// <app>-<deployment> for one deployment slot of an application. An empty
// deploymentSlug normalizes to the built-in "default" slot, so
// DeployedNameFor(app, "default") == DeployedName(app).
func DeployedNameFor(appName, deploymentSlug string) string {
	return appName + "-" + naming.NormalizeDeploymentSlug(deploymentSlug)
}
func DeployedName(appName string) string {
	return DeployedNameFor(appName, naming.DefaultDeploymentSlug)
}

func isForbiddenRuntimeNamespace(namespace string) bool {
	return forbiddenRuntimeNamespaces[namespace] || strings.HasPrefix(namespace, "build-")
}

// ValidRuntimeNamespace reports whether namespace is a valid environment-scoped
// runtime namespace (<env_slug>-<space_slug>) outside system and build
// namespaces.
func ValidRuntimeNamespace(namespace string) bool {
	if namespace == "" || len(validation.IsDNS1123Label(namespace)) != 0 {
		return false
	}
	if isForbiddenRuntimeNamespace(namespace) {
		return false
	}
	for i := 1; i < len(namespace)-1; i++ {
		if namespace[i] == '-' && naming.ValidEnvironmentSlug(namespace[:i]) && naming.ValidWorkspaceSlug(namespace[i+1:]) {
			return true
		}
	}
	return false
}
func validIdentity(value string) bool {
	return value != "" && len(validation.IsValidLabelValue(value)) == 0
}
func pinnedImage(image string) bool {
	parts := strings.Split(image, "@")
	return len(parts) == 2 && parts[0] != "" && !strings.ContainsAny(parts[0], " \t\r\n,;") && !strings.HasSuffix(parts[0], ":latest") && digestPattern.MatchString(parts[1])
}
func labelsFor(workspace, app string, node types.UID) map[string]string {
	return map[string]string{LabelManaged: "worker", LabelWorkspace: workspace, LabelApplication: app, LabelNodeUID: string(node)}
}

// labelsForDeployment extends the platform ownership labels with the
// deployment slot label. Runtime resources of different deployments of the
// same application in the same namespace never share ownership: every owned
// runtime object (Deployment, Pod, ReplicaSet, Service, Ingress, ConfigMap,
// Secret, PVC) must carry LabelDeployment matching its release exactly.
func labelsForDeployment(workspace, app string, node types.UID, deploymentSlug string) map[string]string {
	l := labelsFor(workspace, app, node)
	l[LabelDeployment] = naming.NormalizeDeploymentSlug(deploymentSlug)
	return l
}
func copyLabels(source map[string]string) map[string]string {
	result := map[string]string{}
	for k, v := range source {
		result[k] = v
	}
	return result
}
func owns(meta metav1.Object, expected map[string]string, uid types.UID) error {
	if uid != "" && meta.GetUID() != uid {
		return ErrOwnership
	}
	for k, v := range expected {
		if meta.GetLabels()[k] != v {
			return ErrOwnership
		}
	}
	return nil
}
func (a *Adapter) checkNodeIdentity(ctx context.Context, target NodeTarget) error {
	if a.config.ClusterMode {
		if target.UID != a.config.Node.UID {
			return fmt.Errorf("%w: 不允许迁移到其他集群", ErrOwnership)
		}
		ns, err := a.client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if ns.UID != target.UID {
			return ErrOwnership
		}
		return nil
	}
	if target != a.config.Node {
		return fmt.Errorf("%w: 不允许迁移到其他节点", ErrOwnership)
	}
	node, err := a.client.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if node.UID != target.UID {
		return ErrOwnership
	}
	return nil
}

func nodeReadyLinuxAMD64(node *corev1.Node) bool {
	if node == nil || node.Status.NodeInfo.OperatingSystem != "linux" || node.Status.NodeInfo.Architecture != "amd64" || node.Spec.Unschedulable {
		return false
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (a *Adapter) checkNode(ctx context.Context, target NodeTarget) error {
	if a.config.ClusterMode {
		if err := a.checkNodeIdentity(ctx, target); err != nil {
			return err
		}
		nodes, err := a.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for i := range nodes.Items {
			if nodeReadyLinuxAMD64(&nodes.Items[i]) {
				return nil
			}
		}
		return fmt.Errorf("%w: 集群内没有就绪且可调度的 linux/amd64 节点", ErrNotReady)
	}
	if target != a.config.Node {
		return fmt.Errorf("%w: 不允许迁移到其他节点", ErrOwnership)
	}
	node, err := a.client.CoreV1().Nodes().Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if node.UID != target.UID {
		return ErrOwnership
	}
	if node.Status.NodeInfo.OperatingSystem != "linux" || node.Status.NodeInfo.Architecture != "amd64" {
		return fmt.Errorf("%w: 仅认证原生linux/amd64", ErrNotReady)
	}
	ready := false
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if !ready || node.Spec.Unschedulable {
		return fmt.Errorf("%w: 节点不可调度或未就绪", ErrNotReady)
	}
	return nil
}
func (a *Adapter) capability(name string) error {
	c := a.config.Installed
	ready := false
	switch name {
	case "build":
		ready = c.Build && pinnedImage(c.RunnerImage) && pinnedImage(c.BuildKitImage)
	case "runtime":
		ready = c.Runtime
	case "ingress":
		ready = c.Ingress
	case "metrics":
		ready = c.Metrics
	}
	if !ready {
		return fmt.Errorf("%w: %s", ErrNotReady, name)
	}
	return nil
}
func podSecurity() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000)), RunAsGroup: ptr(int64(1000)), FSGroup: ptr(int64(1000)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
}
func containerSecurity(installed InstalledCapabilities) *corev1.SecurityContext {
	security := &corev1.SecurityContext{Privileged: ptr(false), AllowPrivilegeEscalation: ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}}
	// 仅在资格记录显式授权时解除 no_new_privs 并补 SETUID/SETGID：
	// 嵌套 rootless userns 的 newuidmap 是 setuid 二进制，Drop ALL 清空 bounding
	// 集后即使 setuid 提权也拿不到这两个能力；其余硬化保持不变。
	if installed.AllowPrivilegeEscalation {
		security.AllowPrivilegeEscalation = ptr(true)
		security.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"SETUID", "SETGID"}}
	}
	return security
}

// CapabilityEvidence 分开报告能力，不把API可达误当作全部ready。
type CapabilityEvidence struct {
	APIReachable                     bool
	NodeUID                          types.UID
	Build, Runtime, Ingress, Metrics bool
	Reasons                          map[string]string
}

func (a *Adapter) Qualify(ctx context.Context) (CapabilityEvidence, error) {
	e := CapabilityEvidence{Reasons: map[string]string{}}
	if err := a.checkNode(ctx, a.config.Node); err != nil {
		return e, err
	}
	e.APIReachable = true
	e.NodeUID = a.config.Node.UID
	for _, name := range []string{"build", "runtime", "ingress", "metrics"} {
		err := a.capability(name)
		if err != nil {
			e.Reasons[name] = err.Error()
			continue
		}
		switch name {
		case "build":
			e.Build = true
		case "runtime":
			e.Runtime = true
		case "ingress":
			e.Ingress = true
		case "metrics":
			e.Metrics = true
		}
	}
	return e, nil
}

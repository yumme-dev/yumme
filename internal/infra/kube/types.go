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
	"github.com/yumme-dev/yumme/internal/lib/platform"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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
	LabelWorkloadRole  = "yumme.dev/workload-role"
	annotationSnapshot = "yumme.dev/snapshot-sha256"
)

// Workload roles distinguish the long-running application workload from its
// auxiliary workloads inside the same runtime namespace. The role label keeps
// exec, restart, log listing, and Observe away from hook/cron pods.
const (
	WorkloadRoleApp  = "app"
	WorkloadRoleHook = "pre-deploy-hook"
	WorkloadRoleCron = "cronjob"
)

const (
	// DefaultIngressNamespace 与 DefaultIngressPodSelector 是应用命名空间入站
	// 隔离 NetworkPolicy 的向后兼容默认值（k3s 内置 Traefik）；留空配置时生效。
	DefaultIngressNamespace   = "kube-system"
	DefaultIngressPodSelector = "app.kubernetes.io/name=traefik"
)

var (
	ErrInvalid    = errors.New("Kubernetes执行参数无效")
	ErrOwnership  = errors.New("Kubernetes资源身份不匹配，拒绝接管")
	ErrNotReady   = errors.New("节点未启用所需能力")
	ErrGeneration = errors.New("操作已被新的期望generation替代")
	// ErrHookOutcomeUnknown reports that the pre-deploy hook job cannot be
	// observed at all (absent or no longer owned): the caller must never
	// recreate or guess the outcome from this state.
	ErrHookOutcomeUnknown = errors.New("PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN")
	digestPattern         = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	certResolverPattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
)

type NodeTarget struct {
	Name string
	UID  types.UID
}

// InstalledCapabilities holds the effective cluster worker capabilities
// reported to the control plane over mTLS after self-probing local config.
// Pod-mode build and single-node switches have been removed: builds always run
// via BuildKit DaemonSet + buildctl, and deployments always run in cluster mode.
type InstalledCapabilities struct {
	Build, Runtime, Ingress, Metrics bool
	// RailpackFrontendImage is the digest-pinned Railpack BuildKit frontend
	// image. Empty disables builds without a Dockerfile (fail closed).
	RailpackFrontendImage string
}

type Config struct {
	Node                             NodeTarget
	BuildNamespace, RuntimeNamespace string
	Installed                        InstalledCapabilities
	BuildDeadline                    time.Duration
	StorageClass                     string
	IngressClass                     string
	// IngressCertResolver 为可选的 Traefik ACME certResolver 名称（如 letsencrypt）。
	// 启用后，未显式绑定预置 TLS Secret 的 HTTP 应用 Ingress 自动注入 Traefik ACME 注解以签发公网 HTTPS 证书。
	IngressCertResolver string
	// IngressNamespace 是应用命名空间入站隔离 NetworkPolicy 放行的 Ingress
	// 控制器所在命名空间；留空时 New 默认为 DefaultIngressNamespace。
	IngressNamespace string
	// IngressPodSelector 是放行的 Ingress 控制器 Pod 标签选择器（逗号分隔
	// k=v）；留空时 New 默认为 DefaultIngressPodSelector。New 解析并以
	// Kubernetes 标签校验规则拒绝畸形选择器。
	IngressPodSelector string
	// DisableNetworkPolicy 为 true 时跳过应用命名空间入站隔离 NetworkPolicy
	// 的创建与更新；命名空间引导与平台归属标签照常执行。
	DisableNetworkPolicy bool
	// ingressPodSelector 是 New 解析后的 IngressPodSelector（含默认值）。
	ingressPodSelector map[string]string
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
	if config.IngressNamespace == "" {
		config.IngressNamespace = DefaultIngressNamespace
	}
	if len(validation.IsDNS1123Label(config.IngressNamespace)) != 0 {
		return nil, fmt.Errorf("%w: IngressNamespace %q 必须是合法的DNS1123标签", ErrInvalid, config.IngressNamespace)
	}
	if config.IngressPodSelector == "" {
		config.IngressPodSelector = DefaultIngressPodSelector
	}
	selector, err := ParseIngressPodSelector(config.IngressPodSelector)
	if err != nil {
		return nil, err
	}
	config.ingressPodSelector = selector
	return &Adapter{client: client, config: config}, nil
}

// ParseIngressPodSelector 解析逗号分隔的 k=v Ingress 控制器 Pod 标签选择器：
// 键与值分别经 Kubernetes IsQualifiedName/IsValidLabelValue 校验，整体再用
// labels.Parse 复核。空输入返回 nil（调用方套用默认选择器）；畸形选择器
// 一律拒绝。
func ParseIngressPodSelector(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	pairs := strings.Split(raw, ",")
	selector := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		key, value, found := strings.Cut(pair, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !found || key == "" || value == "" {
			return nil, fmt.Errorf("%w: IngressPodSelector %q 必须是逗号分隔的k=v标签选择器", ErrInvalid, raw)
		}
		if len(validation.IsQualifiedName(key)) != 0 {
			return nil, fmt.Errorf("%w: IngressPodSelector 标签键 %q 不合法", ErrInvalid, key)
		}
		if len(validation.IsValidLabelValue(value)) != 0 {
			return nil, fmt.Errorf("%w: IngressPodSelector 标签值 %q 不合法", ErrInvalid, value)
		}
		if _, dup := selector[key]; dup {
			return nil, fmt.Errorf("%w: IngressPodSelector 标签键 %q 重复", ErrInvalid, key)
		}
		selector[key] = value
	}
	if _, err := labels.Parse(raw); err != nil {
		return nil, fmt.Errorf("%w: IngressPodSelector %q 不是合法的标签选择器", ErrInvalid, raw)
	}
	return selector, nil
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

// labelsForWorkload extends the deployment ownership labels with the
// workload role (app / pre-deploy-hook / cronjob). It is the single source
// of truth for LabelWorkloadRole on pod template selectors and workloads.
func labelsForWorkload(ws, app string, node types.UID, deployment, role string) map[string]string {
	l := labelsForDeployment(ws, app, node, deployment)
	l[LabelWorkloadRole] = role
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

func nodeReadySupportedPlatform(node *corev1.Node) bool {
	if node == nil || node.Spec.Unschedulable {
		return false
	}
	if _, ok := platform.FromOSArch(node.Status.NodeInfo.OperatingSystem, node.Status.NodeInfo.Architecture); !ok {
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
	if err := a.checkNodeIdentity(ctx, target); err != nil {
		return err
	}
	nodes, err := a.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range nodes.Items {
		if nodeReadySupportedPlatform(&nodes.Items[i]) {
			return nil
		}
	}
	return fmt.Errorf("%w: 集群内没有就绪且可调度的 linux/amd64 或 linux/arm64 节点", ErrNotReady)
}
func (a *Adapter) capability(name string) error {
	c := a.config.Installed
	ready := false
	switch name {
	case "build":
		ready = c.Build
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
func containerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{Privileged: ptr(false), AllowPrivilegeEscalation: ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}}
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

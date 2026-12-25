package kube

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

type PodEvidence struct {
	UID                             types.UID
	Name, ReleaseID, Phase, ImageID string
	Ready                           bool
	Restarts                        int32
	Deleting                        bool
	Reasons                         []string
}
type RuntimeEvidence struct {
	CollectedAt                                                                       time.Time
	DeploymentUID                                                                     types.UID
	Generation, ObservedGeneration                                                    int64
	DesiredGeneration                                                                 int64
	CorrectGeneration, CorrectDigest, Ready, OldPodsExited, ServiceEndpoints, Stopped bool
	KubernetesReady                                                                   bool
	// HTTP应用必须由控制面另行验证已登记入口/TLS，不能仅凭KubernetesReady最终成功。
	RequiresIngressProbe bool
	Pods                 []PodEvidence
	Reasons              []string
}

func deploymentOwnsRS(d *appsv1.Deployment, refs []metav1.OwnerReference) bool {
	for _, o := range refs {
		if o.Kind == "Deployment" && o.UID == d.UID && o.Name == d.Name && o.Controller != nil && *o.Controller {
			return true
		}
	}
	return false
}
func podOwnerRS(p *corev1.Pod, rs map[types.UID]bool) bool {
	for _, o := range p.OwnerReferences {
		if o.Kind == "ReplicaSet" && rs[o.UID] && o.Controller != nil && *o.Controller {
			return true
		}
	}
	return false
}
func podReady(p *corev1.Pod) bool {
	for _, condition := range p.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
func terminalPod(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// Observe 仅读资源证据，不更改控制面DB，不宣告真实访问URL。
// runtimeType 必须是 runtimeconfig.TypeHTTP/TypeTCP/TypeWorker 之一，且与已部署
// 快照的容器端口形态一致（http→HTTP、tcp→TCP、无端口→WORKER）；类型不符即
// 拒绝，绝不猜测已部署资源的意图。HTTP 与 TCP 都必须核对 Service 端点唯一
// 匹配当前发布 Pod；只有 HTTP 继续读取 Ingress 证据。
func (r *Runtime) Observe(ctx context.Context, c RuntimeChange, runtimeType string) (RuntimeEvidence, error) {
	e := RuntimeEvidence{CollectedAt: time.Now().UTC(), DesiredGeneration: c.ExpectedGeneration, RequiresIngressProbe: runtimeType == runtimeconfig.TypeHTTP}
	if err := c.validate(); err != nil {
		return e, err
	}
	if err := r.adapter.checkNodeIdentity(ctx, c.Release.Placement); err != nil {
		return e, err
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	d, err := a.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return e, err
	}
	if err := runtimeOwned(d, c); err != nil {
		// 归属/代际拒绝必须带资源上下文，否则操作者无从判断是哪个对象冲突。
		return e, fmt.Errorf("%w: deployment %s", err, name)
	}
	actualType := runtimeconfig.TypeWorker
	for _, container := range d.Spec.Template.Spec.Containers {
		for _, port := range container.Ports {
			switch {
			case port.Name == "http":
				actualType = runtimeconfig.TypeHTTP
			case port.Name == "tcp" && actualType == runtimeconfig.TypeWorker:
				actualType = runtimeconfig.TypeTCP
			}
		}
	}
	if actualType != runtimeType {
		return e, fmt.Errorf("%w: Observe类型必须与已部署快照匹配", ErrInvalid)
	}
	e.DeploymentUID = d.UID
	e.Generation = d.Generation
	e.ObservedGeneration = d.Status.ObservedGeneration
	generation := strconv.FormatInt(c.ExpectedGeneration, 10)
	e.CorrectGeneration = d.Labels[LabelGeneration] == generation && d.Labels[LabelOperation] == c.OperationID && d.Labels[LabelRelease] == c.Release.ID && d.Status.ObservedGeneration >= d.Generation
	e.CorrectDigest = len(d.Spec.Template.Spec.Containers) == 1 && d.Spec.Template.Spec.Containers[0].Image == c.Release.Image && d.Spec.Template.Annotations[annotationSnapshot] == fingerprint(c.Release)
	// 可运维性：digest 证据缺失时区分具体子条件（镜像引用/快照指纹），便于节点侧定位。
	if !e.CorrectDigest && len(d.Spec.Template.Spec.Containers) == 1 {
		if d.Spec.Template.Spec.Containers[0].Image != c.Release.Image {
			e.Reasons = append(e.Reasons, "deployment镜像引用与命令不一致")
		}
		if d.Spec.Template.Annotations[annotationSnapshot] != fingerprint(c.Release) {
			e.Reasons = append(e.Reasons, "deployment快照指纹与命令不一致: 部署注解="+d.Spec.Template.Annotations[annotationSnapshot]+" 计算="+fingerprint(c.Release))
		}
	}
	selector := metav1.ListOptions{LabelSelector: labels.SelectorFromSet(labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName)).String()}
	replicasets, err := a.client.AppsV1().ReplicaSets(ns).List(ctx, selector)
	if err != nil {
		return e, err
	}
	rs := map[types.UID]bool{}
	for i := range replicasets.Items {
		item := &replicasets.Items[i]
		if err := owns(item, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), ""); err != nil {
			return e, fmt.Errorf("%w: replicaset %s", err, item.Name)
		}
		if !deploymentOwnsRS(d, item.OwnerReferences) {
			return e, fmt.Errorf("%w: replicaset %s 不属于deployment %s", ErrOwnership, item.Name, d.Name)
		}
		rs[item.UID] = true
	}
	pods, err := a.client.CoreV1().Pods(ns).List(ctx, selector)
	if err != nil {
		return e, err
	}
	currentReady := 0
	e.OldPodsExited = true
	live := map[types.UID]bool{}
	activeCount := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if err := owns(p, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), ""); err != nil {
			return e, fmt.Errorf("%w: pod %s", err, p.Name)
		}
		// Deployment控制器先建ReplicaSet再建Pod；两次List之间出现新Pod是正常
		// 中间态，跳过本轮流数等待收敛，不构成归属冲突。孤儿Pod使本轮无法就绪
		// （OldPodsExited=false），绝不把不受控Pod计入副本或就绪证据。
		if !podOwnerRS(p, rs) {
			e.OldPodsExited = false
			e.Reasons = append(e.Reasons, "pod "+p.Name+" 的ReplicaSet本轮未观察到，等待控制器收敛")
			continue
		}
		if !a.config.ClusterMode && p.Spec.NodeName != c.Release.Placement.Name {
			return e, fmt.Errorf("%w: pod %s 不属于本节点受管ReplicaSet", ErrOwnership, p.Name)
		}
		pe := PodEvidence{UID: p.UID, Name: p.Name, ReleaseID: p.Labels[LabelRelease], Phase: string(p.Status.Phase), Ready: podReady(p), Deleting: p.DeletionTimestamp != nil}
		for _, status := range p.Status.ContainerStatuses {
			pe.Restarts += status.RestartCount
			if status.Name == "app" {
				pe.ImageID = status.ImageID
			}
			if status.State.Waiting != nil {
				pe.Reasons = append(pe.Reasons, status.State.Waiting.Reason)
			}
			if status.State.Terminated != nil {
				pe.Reasons = append(pe.Reasons, status.State.Terminated.Reason)
			}
		}
		e.Pods = append(e.Pods, pe)
		if terminalPod(p) {
			continue
		}
		activeCount++
		current := p.Labels[LabelRelease] == c.Release.ID && p.Labels[LabelGeneration] == generation && p.Labels[LabelOperation] == c.OperationID && p.Annotations[annotationSnapshot] == fingerprint(c.Release)
		if !current {
			e.OldPodsExited = false
			continue
		}
		if len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Image != c.Release.Image || !releaseImageIDMatches(c.Release, pe.ImageID) {
			// 可运维性：pod 级证据失败时输出三个子条件的事实值（引用/ID 均为公开形态）。
			if p.Spec.Containers[0].Image != c.Release.Image {
				e.Reasons = append(e.Reasons, "pod镜像与命令不一致: pod="+p.Spec.Containers[0].Image+" 命令="+c.Release.Image)
			}
			if !releaseImageIDMatches(c.Release, pe.ImageID) {
				e.Reasons = append(e.Reasons, "pod imageID证据不足: id="+pe.ImageID+" 命令="+c.Release.Image)
			}
			if p.Annotations[annotationSnapshot] != fingerprint(c.Release) {
				e.Reasons = append(e.Reasons, "pod快照指纹不一致: pod="+p.Annotations[annotationSnapshot]+" 计算="+fingerprint(c.Release))
			}
			e.CorrectDigest = false
			continue
		}
		if pe.Ready && !pe.Deleting {
			currentReady++
			live[p.UID] = true
		}
	}
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	e.Stopped = desired == 0 && activeCount == 0 && e.CorrectGeneration && d.Status.Replicas == 0
	e.Ready = desired >= 1 && int32(currentReady) == desired && int32(activeCount) == desired && d.Status.ReadyReplicas == desired && d.Status.UpdatedReplicas == desired && d.Status.AvailableReplicas == desired
	// 可运维性：副本未就绪时输出各计数子条件。
	if !e.Ready {
		e.Reasons = append(e.Reasons, fmt.Sprintf("副本计数: desired=%d currentReady=%d active=%d statusReady=%d updated=%d available=%d", desired, currentReady, activeCount, d.Status.ReadyReplicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas))
	}
	// WORKER 没有 Service：端点证据默认成立；HTTP 与 TCP 都要求端点唯一匹配
	// 当前发布 Pod，TCP 不读取 Ingress（TCP 服务不创建入口）。
	e.ServiceEndpoints = runtimeType == runtimeconfig.TypeWorker
	if runtimeType != runtimeconfig.TypeWorker && desired > 0 {
		service, err := a.client.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return e, err
		}
		if err := owns(service, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), ""); err != nil {
			return e, fmt.Errorf("%w: service %s", err, name)
		}
		endpointSlices, err := a.client.DiscoveryV1().EndpointSlices(ns).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(map[string]string{"kubernetes.io/service-name": name}).String()})
		if err != nil {
			return e, err
		}
		matched := map[types.UID]bool{}
		unexpected := false
		for _, slice := range endpointSlices.Items {
			owned := false
			for _, o := range slice.OwnerReferences {
				if o.Kind == "Service" && o.UID == service.UID {
					owned = true
				}
			}
			if !owned {
				return e, fmt.Errorf("%w: endpointslice %s 不属于service %s", ErrOwnership, slice.Name, name)
			}
			for _, endpoint := range slice.Endpoints {
				if endpoint.Conditions.Ready == nil || !*endpoint.Conditions.Ready || endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating {
					continue
				}
				ref := endpoint.TargetRef
				if ref == nil || ref.Kind != "Pod" || ref.Namespace != ns || !live[ref.UID] || len(endpoint.Addresses) == 0 {
					unexpected = true
					continue
				}
				matched[ref.UID] = true
			}
		}
		e.ServiceEndpoints = len(matched) == int(desired) && !unexpected
	}
	if runtimeType == runtimeconfig.TypeHTTP && desired > 0 {
		ingress, err := a.client.NetworkingV1().Ingresses(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return e, err
		}
		if err := owns(ingress, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), ""); err != nil {
			return e, fmt.Errorf("%w: ingress %s", err, name)
		}
	}
	e.KubernetesReady = e.CorrectGeneration && e.CorrectDigest && e.Ready && e.OldPodsExited && e.ServiceEndpoints
	if !e.CorrectGeneration {
		e.Reasons = append(e.Reasons, "目标generation尚未被Deployment控制器观察")
	}
	if !e.CorrectDigest {
		e.Reasons = append(e.Reasons, "目标镜像digest证据不足或不匹配")
	}
	if !e.Ready {
		e.Reasons = append(e.Reasons, "目标副本尚未全部就绪")
	}
	if !e.OldPodsExited {
		e.Reasons = append(e.Reasons, "旧操作Pod尚未退出")
	}
	if !e.ServiceEndpoints {
		e.Reasons = append(e.Reasons, "Service端点尚未唯一匹配目标Pod")
	}
	return e, nil
}

type LogRequest struct {
	PodReleaseID       string
	Namespace, PodName string
	PodUID             types.UID
	Container          string
	RestartCount       int32
	Previous           bool
	SinceTime          *metav1.Time
	TailLines          int64
}

// LogStream 必须由调用者Close；PodUID/container/restart是持久日志去重身份的一部分。
type LogStream struct {
	PodReleaseID string
	io.ReadCloser
	PodUID       types.UID
	Container    string
	RestartCount int32
	Previous     bool
}

func podLogOptions(request LogRequest) *corev1.PodLogOptions {
	options := &corev1.PodLogOptions{Container: request.Container, Follow: true, Previous: request.Previous, Timestamps: true, SinceTime: request.SinceTime}
	// TailLines==0 表示不限制历史行数；若显式传入 &0，Kubernetes API 会跳过建流前已写入的全部日志（含容器启动日志）。
	if request.TailLines > 0 {
		options.TailLines = ptr(request.TailLines)
	}
	return options
}

func (a *Adapter) followPodLogs(ctx context.Context, p *corev1.Pod, request LogRequest) (*LogStream, error) {
	if p.UID != request.PodUID || p.UID == "" || request.TailLines < 0 || request.TailLines > 10000 {
		return nil, ErrOwnership
	}
	statusIndex := slices.IndexFunc(p.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool { return s.Name == request.Container })
	if statusIndex < 0 {
		return nil, fmt.Errorf("%w: 容器尚无日志身份", ErrInvalid)
	}
	status := p.Status.ContainerStatuses[statusIndex]
	if status.RestartCount != request.RestartCount || request.Previous && status.RestartCount < 1 {
		return nil, ErrOwnership
	}
	logClient := a.streamClient
	if logClient == nil {
		logClient = a.client
	}
	stream, err := logClient.CoreV1().Pods(p.Namespace).GetLogs(p.Name, podLogOptions(request)).Stream(ctx)
	if err != nil {
		return nil, err
	}
	// 日志请求不能携带UID前置条件，流打开后再次核对，防止同名Pod替换污染日志。
	after, err := a.client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
	validRestart := false
	if err == nil {
		for _, s := range after.Status.ContainerStatuses {
			if s.Name == request.Container && s.RestartCount == request.RestartCount {
				validRestart = true
			}
		}
	}
	if err != nil || after.UID != p.UID || after.Labels[LabelRelease] != p.Labels[LabelRelease] || !validRestart {
		_ = stream.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrOwnership
	}
	count := request.RestartCount
	if request.Previous {
		count--
	}
	return &LogStream{ReadCloser: stream, PodUID: p.UID, PodReleaseID: p.Labels[LabelRelease], Container: request.Container, RestartCount: count, Previous: request.Previous}, nil
}
func (a *Adapter) FollowLogs(ctx context.Context, t BuildTask, request LogRequest) (*LogStream, error) {
	if err := t.validate(); err != nil {
		return nil, err
	}
	if request.Namespace != a.buildNamespace(t) || request.Container != "build" {
		return nil, ErrOwnership
	}
	j, err := a.client.BatchV1().Jobs(request.Namespace).Get(ctx, t.JobName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err := owns(j, buildLabels(t), t.JobUID); err != nil {
		return nil, err
	}
	p, err := a.client.CoreV1().Pods(request.Namespace).Get(ctx, request.PodName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err := jobPod(p, t, j.UID); err != nil {
		return nil, err
	}
	return a.followPodLogs(ctx, p, request)
}
func (r *Runtime) FollowLogs(ctx context.Context, c RuntimeChange, request LogRequest) (*LogStream, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	if request.Namespace != ns || request.Container != "app" {
		return nil, ErrOwnership
	}
	// Reject system/build namespaces explicitly and require space-scoped
	// releases to target a valid <env>-<space> runtime namespace.
	if isForbiddenRuntimeNamespace(request.Namespace) || (c.Release.SpaceSlug != "" && !ValidRuntimeNamespace(request.Namespace)) {
		return nil, ErrOwnership
	}
	p, err := a.client.CoreV1().Pods(request.Namespace).Get(ctx, request.PodName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err := owns(p, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), request.PodUID); err != nil {
		return nil, err
	}
	expectedRelease := request.PodReleaseID
	if expectedRelease == "" {
		expectedRelease = c.Release.ID
	}
	if p.Labels[LabelRelease] != expectedRelease || (!a.config.ClusterMode && p.Spec.NodeName != c.Release.Placement.Name) {
		return nil, ErrOwnership
	}
	return a.followPodLogs(ctx, p, request)
}

// buildNamespace 返回构建任务的命名空间：命令携带空间标识时按统一命名规范
// 派生 build-<space_slug>，否则回退到安装配置的固定命名空间（旧控制面兼容）。
func (a *Adapter) buildNamespace(t BuildTask) string {
	if t.SpaceSlug != "" {
		return BuildNamespaceFor(t.SpaceSlug)
	}
	return a.config.BuildNamespace
}

// runtimeNamespace returns <env>-<space> when SpaceSlug is set (defaulting an
// empty EnvironmentSlug to prod), or falls back to the configured legacy fixed
// RuntimeNamespace.
func (a *Adapter) runtimeNamespace(c RuntimeChange) string {
	if c.Release.SpaceSlug != "" {
		return RuntimeNamespaceForEnv(c.Release.EnvironmentSlug, c.Release.SpaceSlug)
	}
	return a.config.RuntimeNamespace
}

// deployedName 已被 DeployedNameForRelease 取代（runtime.go）：规范名称
// <应用名>-<deployment>，default 部署与历史名称经 DeployedNameFor 对齐。

// BootstrapBuildNamespace 确保 build-<space_slug> 存在并打平台归属标签
// （2026-10-26 设计 §5：构建命名空间归属 workspace_id，不加网络策略）。
func (a *Adapter) BootstrapBuildNamespace(ctx context.Context, spaceSlug, workspaceID string) error {
	name := BuildNamespaceFor(spaceSlug)
	labels := map[string]string{
		LabelManaged:     "worker",
		LabelWorkspace:   workspaceID,
		"yumme.dev/role": "build",
	}
	return a.ensureNamespace(ctx, name, labels)
}

// BootstrapRuntimeNamespace ensures prod-<space_slug> exists with platform
// ownership labels and the workspace isolation NetworkPolicy.
func (a *Adapter) BootstrapRuntimeNamespace(ctx context.Context, spaceSlug, workspaceID string) error {
	return a.BootstrapRuntimeNamespaceForEnv(ctx, "", spaceSlug, workspaceID)
}

// BootstrapRuntimeNamespaceForEnv ensures <env>-<space_slug> (defaulting an
// empty envSlug to prod) exists with platform ownership labels and the
// workspace isolation NetworkPolicy.
func (a *Adapter) BootstrapRuntimeNamespaceForEnv(ctx context.Context, envSlug, spaceSlug, workspaceID string) error {
	env := envSlug
	if env == "" {
		env = naming.DefaultEnvironmentSlug
	}
	if !naming.ValidEnvironmentSlug(env) {
		return fmt.Errorf("%w: environment_slug %q", ErrInvalid, envSlug)
	}
	if spaceSlug != "" && !naming.ValidWorkspaceSlug(spaceSlug) {
		return fmt.Errorf("%w: space_slug %q", ErrInvalid, spaceSlug)
	}
	name := RuntimeNamespaceForEnv(env, spaceSlug)
	if spaceSlug != "" && !ValidRuntimeNamespace(name) {
		return fmt.Errorf("%w: runtime namespace %q", ErrInvalid, name)
	}
	labels := map[string]string{
		LabelManaged:     "worker",
		LabelWorkspace:   workspaceID,
		"yumme.dev/env":  env,
		"yumme.dev/role": "runtime",
	}
	if err := a.ensureNamespace(ctx, name, labels); err != nil {
		return err
	}
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name:      "yumme-workspace-isolation",
		Namespace: name,
		Labels:    map[string]string{LabelManaged: "worker", LabelWorkspace: workspaceID},
	}}
	// 期望 Spec 在 Get 之前构造完整：Update 必须下发同一份完整规则——用空 Spec
	// 的对象 Update 会把已存在的放行规则抹成"拒绝全部入站"（实机 2026-11-17：
	// 第二次部署起 Traefik 全部 502，正是此缺陷）。
	policy.Spec = networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{
			From: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
				{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
					PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "traefik"}}},
			},
		}},
	}
	policies := a.client.NetworkingV1().NetworkPolicies(name)
	existing, err := policies.Get(ctx, policy.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := policies.Create(ctx, policy, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing.Spec, policy.Spec) {
		// Spec already matches: skip the update so bootstrap stays a no-op for
		// resourceVersion-based watches.
		return nil
	}
	// Update must carry the observed ResourceVersion or the API server rejects
	// the write as a conflict.
	policy.ResourceVersion = existing.ResourceVersion
	_, err = policies.Update(ctx, policy, metav1.UpdateOptions{})
	return err
}

// ensureNamespace 幂等创建命名空间并设置平台归属标签；同名但归属不符的对象
// 一律报错不接管（2026-10-26 设计 §5 归属核对）。
func (a *Adapter) ensureNamespace(ctx context.Context, name string, labels map[string]string) error {
	ns, err := a.client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		for key, value := range labels {
			if ns.Labels[key] != value {
				return fmt.Errorf("%w: 命名空间 %s 的平台标签 %s 归属不符", ErrOwnership, name, key)
			}
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	created := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	_, err = a.client.CoreV1().Namespaces().Create(ctx, created, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

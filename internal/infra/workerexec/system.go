package workerexec

import (
	"context"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

var systemComponentOrder = map[string]int{
	"yumme-server":   1,
	"yumme-worker":   2,
	"yumme-postgres": 3,
	"yumme-redis":    4,
	"yumme-rustfs":   5,
	"yumme-registry": 6,
	"yumme-buildkit": 7,
	"traefik":        8,
}

type deploymentEntry struct {
	obj      appsv1.Deployment
	selector labels.Selector
}

type workloadIndex struct {
	deployments        []deploymentEntry
	daemonSetsByUID    map[types.UID]appsv1.DaemonSet
	daemonSetsByName   map[string]appsv1.DaemonSet
	statefulSetsByUID  map[types.UID]appsv1.StatefulSet
	statefulSetsByName map[string]appsv1.StatefulSet
}

func newWorkloadIndex() workloadIndex {
	return workloadIndex{
		daemonSetsByUID:    map[types.UID]appsv1.DaemonSet{},
		daemonSetsByName:   map[string]appsv1.DaemonSet{},
		statefulSetsByUID:  map[types.UID]appsv1.StatefulSet{},
		statefulSetsByName: map[string]appsv1.StatefulSet{},
	}
}

func (idx *workloadIndex) addDeployments(items []appsv1.Deployment) {
	for _, dep := range items {
		if dep.Spec.Selector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
		if err != nil {
			continue
		}
		idx.deployments = append(idx.deployments, deploymentEntry{obj: dep, selector: sel})
	}
}

func (idx *workloadIndex) addDaemonSets(items []appsv1.DaemonSet) {
	for _, ds := range items {
		if ds.UID != "" {
			idx.daemonSetsByUID[ds.UID] = ds
		}
		idx.daemonSetsByName[ds.Name] = ds
	}
}

func (idx *workloadIndex) addStatefulSets(items []appsv1.StatefulSet) {
	for _, sts := range items {
		if sts.UID != "" {
			idx.statefulSetsByUID[sts.UID] = sts
		}
		idx.statefulSetsByName[sts.Name] = sts
	}
}

func desiredReplicasOrDefault(spec *int32) int32 {
	if spec == nil {
		return 1
	}
	return *spec
}

func selectControllerOwner(refs []metav1.OwnerReference) (metav1.OwnerReference, bool) {
	// Prefer an explicit Controller: true owner (aligned with metav1.GetControllerOf);
	// fall back to Controller == nil only when no explicit controller exists (legacy fixtures).
	for _, owner := range refs {
		if owner.Controller != nil && *owner.Controller {
			return owner, true
		}
	}
	for _, owner := range refs {
		if owner.Controller == nil {
			return owner, true
		}
	}
	return metav1.OwnerReference{}, false
}

func attachWorkloadMetadata(comp *platformv1.SystemComponent, pod corev1.Pod, idx workloadIndex) {
	owner, hasOwner := selectControllerOwner(pod.OwnerReferences)
	if !hasOwner {
		return
	}
	switch owner.Kind {
	case "Job":
		comp.WorkloadKind = "Job"
		if workerprotocol.ValidKubeObjectName(owner.Name) {
			comp.WorkloadName = owner.Name
		}
		return
	case "DaemonSet":
		comp.WorkloadKind = "DaemonSet"
		if workerprotocol.ValidKubeObjectName(owner.Name) {
			comp.WorkloadName = owner.Name
		}
		ds, ok := idx.daemonSetsByUID[owner.UID]
		if !ok {
			if candidate, nameOK := idx.daemonSetsByName[owner.Name]; nameOK {
				// If the pod carries a controller UID and the same-name DaemonSet was recreated
				// with a different UID, never attach the new object's replica counts.
				if owner.UID == "" || candidate.UID == owner.UID {
					ds, ok = candidate, true
				}
			}
		}
		if ok {
			ready := ds.Status.NumberReady
			desired := ds.Status.DesiredNumberScheduled
			comp.ReadyReplicas = &ready
			comp.DesiredReplicas = &desired
		}
		return
	case "StatefulSet":
		comp.WorkloadKind = "StatefulSet"
		if workerprotocol.ValidKubeObjectName(owner.Name) {
			comp.WorkloadName = owner.Name
		}
		sts, ok := idx.statefulSetsByUID[owner.UID]
		if !ok {
			if candidate, nameOK := idx.statefulSetsByName[owner.Name]; nameOK {
				if owner.UID == "" || candidate.UID == owner.UID {
					sts, ok = candidate, true
				}
			}
		}
		if ok {
			ready := sts.Status.ReadyReplicas
			desired := desiredReplicasOrDefault(sts.Spec.Replicas)
			comp.ReadyReplicas = &ready
			comp.DesiredReplicas = &desired
		}
		return
	case "ReplicaSet":
		comp.WorkloadKind = "Deployment"
		podLabels := labels.Set(pod.Labels)
		lastDash := strings.LastIndexByte(owner.Name, '-')
		if lastDash <= 0 {
			return
		}
		rsBaseName := owner.Name[:lastDash]
		var matched *appsv1.Deployment
		for i := range idx.deployments {
			entry := &idx.deployments[i]
			if entry.obj.Name != rsBaseName {
				continue
			}
			if !entry.selector.Empty() && !entry.selector.Matches(podLabels) {
				continue
			}
			matched = &entry.obj
			break
		}
		if matched != nil {
			if workerprotocol.ValidKubeObjectName(matched.Name) {
				comp.WorkloadName = matched.Name
			}
			ready := matched.Status.ReadyReplicas
			desired := desiredReplicasOrDefault(matched.Spec.Replicas)
			comp.ReadyReplicas = &ready
			comp.DesiredReplicas = &desired
		}
		return
	}
}

func cpuCoresToMilli(cores *float64) *int64 {
	if cores == nil || math.IsNaN(*cores) || math.IsInf(*cores, 0) || *cores < 0 {
		return nil
	}
	milli := math.Round(*cores * 1000)
	if math.IsNaN(milli) || math.IsInf(milli, 0) || milli < 0 || milli > float64(math.MaxInt64) {
		return nil
	}
	v := int64(milli)
	return &v
}

func cloneNonNegativeInt64(v *int64) *int64 {
	if v == nil || *v < 0 {
		return nil
	}
	cp := *v
	return &cp
}

func attachSystemPodMetrics(comp *platformv1.SystemComponent, pod corev1.Pod, snapshot map[types.UID]kube.SystemPodMetricSample, observedAt time.Time) {
	if len(snapshot) == 0 || pod.UID == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return
	}
	sample, ok := snapshot[pod.UID]
	if !ok {
		return
	}
	comp.CpuUsageMilli = cpuCoresToMilli(sample.CPUCores)
	comp.MemoryWorkingSetBytes = cloneNonNegativeInt64(sample.MemoryWorkingSetBytes)
	comp.NetworkRxBytesPerSec = cloneNonNegativeInt64(sample.NetworkRxBytesPerSec)
	comp.NetworkTxBytesPerSec = cloneNonNegativeInt64(sample.NetworkTxBytesPerSec)
	comp.DiskReadBytesPerSec = cloneNonNegativeInt64(sample.DiskReadBytesPerSec)
	comp.DiskWriteBytesPerSec = cloneNonNegativeInt64(sample.DiskWriteBytesPerSec)
	if comp.CpuUsageMilli != nil || comp.MemoryWorkingSetBytes != nil ||
		comp.NetworkRxBytesPerSec != nil || comp.NetworkTxBytesPerSec != nil ||
		comp.DiskReadBytesPerSec != nil || comp.DiskWriteBytesPerSec != nil {
		ts := sample.CollectedAt
		if ts.IsZero() {
			ts = observedAt
		}
		if !ts.IsZero() {
			comp.MetricsCollectedAt = ts.UTC().Format(time.RFC3339)
		}
	}
}

// ReadSystemComponents 只读采集当前集群中 yumme-system 与 kube-system/traefik 的核心系统组件状态。
// 不读取 Secret、环境变量或命令行参数，仅暴露 Pod 级只读观测元数据。
func ReadSystemComponents(ctx context.Context, client kubernetes.Interface) *platformv1.SystemComponentsReport {
	return ReadSystemComponentsWithMetrics(ctx, client, nil)
}

// ReadSystemComponentsWithMetrics reads system component pod metadata, owning
// workload replica counts (gracefully degrading on 403/errors for DaemonSets
// and StatefulSets), and cached real-time load from hub without blocking the
// caller on kubelet scrapes.
func ReadSystemComponentsWithMetrics(ctx context.Context, client kubernetes.Interface, hub *metricsHub) *platformv1.SystemComponentsReport {
	if client == nil {
		return &platformv1.SystemComponentsReport{ErrorCode: "UNAVAILABLE"}
	}
	sysPods, err := client.CoreV1().Pods(workerprotocol.SystemNamespace).List(ctx, metav1.ListOptions{
		Limit: workerprotocol.SystemComponentLimit,
	})
	if apierrors.IsForbidden(err) {
		return &platformv1.SystemComponentsReport{ErrorCode: "FORBIDDEN"}
	}
	if err != nil {
		return &platformv1.SystemComponentsReport{ErrorCode: "UNAVAILABLE"}
	}

	sysIdx := newWorkloadIndex()
	if deps, dErr := client.AppsV1().Deployments(workerprotocol.SystemNamespace).List(ctx, metav1.ListOptions{}); dErr == nil {
		sysIdx.addDeployments(deps.Items)
	}
	if ds, dsErr := client.AppsV1().DaemonSets(workerprotocol.SystemNamespace).List(ctx, metav1.ListOptions{}); dsErr == nil {
		sysIdx.addDaemonSets(ds.Items)
	}
	if sts, stsErr := client.AppsV1().StatefulSets(workerprotocol.SystemNamespace).List(ctx, metav1.ListOptions{}); stsErr == nil {
		sysIdx.addStatefulSets(sts.Items)
	}

	sysSnapshot, observedAt := hub.CachedSystemSnapshot()

	report := &platformv1.SystemComponentsReport{
		Truncated: sysPods.Continue != "" || len(sysPods.Items) > workerprotocol.SystemComponentLimit,
	}
	for _, pod := range sysPods.Items[:min(len(sysPods.Items), workerprotocol.SystemComponentLimit)] {
		comp := podToSystemComponent(pod)
		attachWorkloadMetadata(comp, pod, sysIdx)
		attachSystemPodMetrics(comp, pod, sysSnapshot, observedAt)
		report.Components = append(report.Components, comp)
	}

	// 顺带观察 kube-system 中的 Traefik 入口网关（无权限或不存在时静默忽略，不影响主列表）。
	if len(report.Components) < workerprotocol.SystemComponentLimit {
		traefikPods, tErr := client.CoreV1().Pods(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: workerprotocol.TraefikLabelSelector,
			Limit:         16,
		})
		if tErr == nil {
			if traefikPods.Continue != "" {
				report.Truncated = true
			}
		}
		if tErr == nil && len(traefikPods.Items) > 0 {
			kubeIdx := newWorkloadIndex()
			if deps, dErr := client.AppsV1().Deployments(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: workerprotocol.TraefikLabelSelector,
			}); dErr == nil {
				kubeIdx.addDeployments(deps.Items)
			}
			needsDaemonSet := false
			for _, pod := range traefikPods.Items {
				for _, owner := range pod.OwnerReferences {
					if owner.Kind == "DaemonSet" {
						needsDaemonSet = true
						break
					}
				}
				if needsDaemonSet {
					break
				}
			}
			if needsDaemonSet {
				if ds, dsErr := client.AppsV1().DaemonSets(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{
					LabelSelector: workerprotocol.TraefikLabelSelector,
				}); dsErr == nil {
					kubeIdx.addDaemonSets(ds.Items)
				}
			}
			remain := workerprotocol.SystemComponentLimit - len(report.Components)
			if len(traefikPods.Items) > remain {
				report.Truncated = true
			}
			for _, pod := range traefikPods.Items[:min(len(traefikPods.Items), remain)] {
				comp := podToSystemComponent(pod)
				attachWorkloadMetadata(comp, pod, kubeIdx)
				attachSystemPodMetrics(comp, pod, sysSnapshot, observedAt)
				report.Components = append(report.Components, comp)
			}
		}
	} else if !report.Truncated {
		// When yumme-system fills the cap exactly without Continue, probe for any Traefik pod
		// so the caller still knows the combined system report is truncated.
		if probe, tErr := client.CoreV1().Pods(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: workerprotocol.TraefikLabelSelector,
			Limit:         1,
		}); tErr == nil && (len(probe.Items) > 0 || probe.Continue != "") {
			report.Truncated = true
		}
	}

	slices.SortFunc(report.Components, func(a, b *platformv1.SystemComponent) int {
		oa, oka := systemComponentOrder[a.Name]
		ob, okb := systemComponentOrder[b.Name]
		switch {
		case oka && okb && oa != ob:
			return oa - ob
		case oka && !okb:
			return -1
		case !oka && okb:
			return 1
		}
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.PodName, b.PodName)
	})
	return report
}

func podToSystemComponent(pod corev1.Pod) *platformv1.SystemComponent {
	logicalName := strings.TrimSpace(pod.Labels["app.kubernetes.io/name"])
	if logicalName == "" {
		logicalName = strings.TrimSpace(pod.Labels["job-name"])
	}
	if logicalName == "" {
		logicalName = strings.TrimSpace(pod.Labels["app"])
	}
	if logicalName == "" {
		logicalName = pod.Name
	}

	containerName := ""
	image := ""
	if len(pod.Spec.Containers) > 0 {
		containerName = pod.Spec.Containers[0].Name
		image = pod.Spec.Containers[0].Image
	}

	ready := slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})

	phase := string(pod.Status.Phase)
	var restarts int32
	for _, st := range pod.Status.ContainerStatuses {
		restarts += st.RestartCount
		if st.Name == containerName {
			if st.State.Waiting != nil && st.State.Waiting.Reason != "" {
				phase = st.State.Waiting.Reason
			} else if st.State.Terminated != nil && st.State.Terminated.Reason != "" && phase != string(corev1.PodSucceeded) {
				phase = st.State.Terminated.Reason
			}
		}
	}
	for _, st := range pod.Status.InitContainerStatuses {
		restarts += st.RestartCount
		if !st.Ready && st.State.Waiting != nil && st.State.Waiting.Reason != "" {
			phase = "Init:" + st.State.Waiting.Reason
		}
	}

	startedAt := ""
	if pod.Status.StartTime != nil && !pod.Status.StartTime.IsZero() {
		startedAt = pod.Status.StartTime.UTC().Format(time.RFC3339)
	} else if !pod.CreationTimestamp.IsZero() {
		startedAt = pod.CreationTimestamp.UTC().Format(time.RFC3339)
	}

	return &platformv1.SystemComponent{
		Uid:       string(pod.UID),
		Namespace: pod.Namespace,
		Name:      logicalName,
		PodName:   pod.Name,
		Container: containerName,
		Image:     image,
		Phase:     phase,
		Ready:     ready,
		Restarts:  restarts,
		NodeName:  pod.Spec.NodeName,
		StartedAt: startedAt,
	}
}

// ReadSystemComponentLogs 按严格白名单拉取单个系统组件 Pod 的尾部容器日志（上限 128 KiB）。
func ReadSystemComponentLogs(ctx context.Context, client kubernetes.Interface, req *platformv1.WorkerSystemLogRequest) *platformv1.WorkerSystemLogResponse {
	resp := &platformv1.WorkerSystemLogResponse{RequestId: req.GetRequestId()}
	if client == nil || req == nil || !workerprotocol.AllowedSystemNamespace(req.Namespace) || !workerprotocol.ValidKubeObjectName(req.PodName) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if req.Container != "" && !workerprotocol.ValidKubeObjectName(req.Container) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	// 二次核验目标 Pod：确保 kube-system 命名空间下仅放行 Traefik 入口网关 Pod，拒绝访问其他系统组件。
	pod, err := client.CoreV1().Pods(req.Namespace).Get(ctx, req.PodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		resp.ErrorCode = "NOT_FOUND"
		return resp
	}
	if apierrors.IsForbidden(err) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if err != nil {
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	if req.Namespace == workerprotocol.KubeSystemNamespace && pod.Labels["app.kubernetes.io/name"] != "traefik" {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	container := strings.TrimSpace(req.Container)
	if container == "" && len(pod.Spec.Containers) > 0 {
		container = pod.Spec.Containers[0].Name
	}

	tailLines := int64(req.TailLines)
	if tailLines <= 0 {
		tailLines = workerprotocol.SystemLogDefaultTailLines
	}
	if tailLines > workerprotocol.SystemLogMaxTailLines {
		tailLines = workerprotocol.SystemLogMaxTailLines
	}
	limitBytes := int64(workerprotocol.SystemLogMaxBytes + 1)
	stream, err := client.CoreV1().Pods(req.Namespace).GetLogs(req.PodName, &corev1.PodLogOptions{
		Container:  container,
		TailLines:  &tailLines,
		Previous:   req.Previous,
		Timestamps: true,
		LimitBytes: &limitBytes,
	}).Stream(ctx)
	if apierrors.IsNotFound(err) {
		resp.ErrorCode = "NOT_FOUND"
		return resp
	}
	if apierrors.IsForbidden(err) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if err != nil {
		// 请求 previous 日志但容器从未崩溃重启时，kube-apiserver 返回 400 BadRequest；
		// 统一映射为 NOT_FOUND 供前端友好提示。
		if apierrors.IsBadRequest(err) && req.Previous {
			resp.ErrorCode = "NOT_FOUND"
			return resp
		}
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	defer stream.Close()

	data, err := io.ReadAll(io.LimitReader(stream, workerprotocol.SystemLogMaxBytes+1))
	if err != nil {
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	if len(data) > workerprotocol.SystemLogMaxBytes {
		resp.Truncated = true
		data = trimValidUTF8(data[:workerprotocol.SystemLogMaxBytes])
	}
	resp.Content = data
	return resp
}

func trimValidUTF8(data []byte) []byte {
	for len(data) > 0 && !utf8.Valid(data) {
		// 仅裁掉尾部被截断的多字节 UTF-8 残片（最多 3 字节）。
		n := len(data)
		cut := 0
		for cut < 4 && n-cut > 0 && !utf8.RuneStart(data[n-1-cut]) {
			cut++
		}
		if cut < 4 && n-1-cut >= 0 {
			data = data[:n-1-cut]
		} else {
			break
		}
	}
	return data
}

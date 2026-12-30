// Pod-level runtime observation for deployment slots: listing with placement
// and cached metrics, Kubernetes event inspection, and single-pod restart.
// Every entry point re-verifies the exact managed ownership labels so a
// worker can never observe or mutate pods outside its (workspace, application,
// deployment slot) scope, and never returns pod spec secrets (env, command,
// args, volumes) to the control plane.
package workerexec

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// ListRuntimePods discovers pods strictly owned by (workspace, application,
// deployment slot) in the runtime namespace and projects them with node
// placement, serving traffic, resources, and the latest cached kubelet
// metrics. Metrics come from hub.CachedSnapshot() only: listing never
// triggers a scrape and never fabricates zero samples.
func ListRuntimePods(ctx context.Context, client kubernetes.Interface, hub *metricsHub, req *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
	resp := &platformv1.WorkerRuntimePodsResponse{RequestId: req.GetRequestId()}
	if client == nil || req == nil {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !allowedRuntimePodNamespace(req.Namespace) ||
		!validLabelValue(req.WorkspaceId) ||
		!validLabelValue(req.ApplicationId) ||
		!naming.ValidDeploymentSlug(req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	// Match the exact ownership labels stamped by kube.labelsForDeployment.
	selector := labels.SelectorFromSet(map[string]string{
		kube.LabelManaged:     "worker",
		kube.LabelWorkspace:   req.WorkspaceId,
		kube.LabelApplication: req.ApplicationId,
		kube.LabelDeployment:  req.DeploymentSlot,
	}).String()

	podList, err := client.CoreV1().Pods(req.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if apierrors.IsForbidden(err) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if err != nil {
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}

	pods := slices.Clone(podList.Items)
	// Pre-deploy hook pods are auxiliary workloads: they are never listed as
	// runtime pods (app and cronjob pods stay listed).
	pods = slices.DeleteFunc(pods, func(pod corev1.Pod) bool {
		return pod.Labels[kube.LabelWorkloadRole] == kube.WorkloadRoleHook
	})
	slices.SortFunc(pods, compareRuntimePods)
	if len(pods) > workerprotocol.RuntimePodLimit {
		pods = pods[:workerprotocol.RuntimePodLimit]
	}

	zones := listRuntimePodZones(ctx, client, pods)
	servingUIDs := listRuntimeServingUIDs(ctx, client, req.Namespace, req.DeploymentName)
	metricSnap, metricObservedAt := hub.CachedSnapshot()

	resp.Pods = make([]*platformv1.RuntimePodInfo, 0, len(pods))
	for i := range pods {
		resp.Pods = append(resp.Pods, runtimePodInfoFrom(&pods[i], zones, servingUIDs, metricSnap, metricObservedAt))
	}
	return resp
}

// listRuntimePodZones maps node name to availability zone for every node
// hosting the listed pods. Best effort only: lookup failures degrade to an
// empty zone, never fail the listing. One Nodes list with the protocol cap
// keeps cluster-wide RBAC read-only and bounded.
func listRuntimePodZones(ctx context.Context, client kubernetes.Interface, pods []corev1.Pod) map[string]string {
	needZone := false
	for i := range pods {
		if pods[i].Spec.NodeName != "" {
			needZone = true
			break
		}
	}
	if !needZone {
		return nil
	}
	nodeList, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: workerprotocol.ClusterMachineLimit})
	if err != nil {
		return nil
	}
	zones := make(map[string]string, len(nodeList.Items))
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		zone := node.Labels["topology.kubernetes.io/zone"]
		if zone == "" {
			zone = node.Labels["failure-domain.beta.kubernetes.io/zone"]
		}
		if zone != "" {
			zones[node.Name] = zone
		}
	}
	return zones
}

// listRuntimeServingUIDs collects UIDs of pods currently receiving Service
// traffic, from ready and non-terminating EndpointSlice endpoints. WORKER apps
// expose no Service, so any lookup failure (including a missing one) degrades
// to an empty set; the filter also re-verifies the target ref is a Pod so
// exotic endpoints never leak into the result.
func listRuntimeServingUIDs(ctx context.Context, client kubernetes.Interface, namespace, deploymentName string) map[types.UID]bool {
	if deploymentName == "" || !workerprotocol.ValidKubeObjectName(deploymentName) {
		return nil
	}
	sliceList, err := client.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{discoveryv1.LabelServiceName: deploymentName}.String(),
	})
	if err != nil {
		return nil
	}
	serving := make(map[types.UID]bool)
	for i := range sliceList.Items {
		for _, endpoint := range sliceList.Items[i].Endpoints {
			if endpoint.TargetRef == nil || endpoint.TargetRef.Kind != "Pod" || endpoint.TargetRef.UID == "" {
				continue
			}
			if endpoint.Conditions.Ready == nil || !*endpoint.Conditions.Ready {
				continue
			}
			if endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating {
				continue
			}
			serving[endpoint.TargetRef.UID] = true
		}
	}
	return serving
}

// runtimePodInfoFrom projects one pod onto the wire contract. It reuses the
// log-view fields 1-8 semantics from podToRuntimePodInfo and adds placement,
// serving, resource requests/limits, status diagnostics, and truthful cached
// metrics. SECURITY: env, command, args, volumes, and annotations are never
// read here.
func runtimePodInfoFrom(pod *corev1.Pod, zones map[string]string, servingUIDs map[types.UID]bool, metricSnap map[types.UID]kube.MetricSample, metricObservedAt time.Time) *platformv1.RuntimePodInfo {
	info := podToRuntimePodInfo(*pod)
	primary := info.Container
	primaryStatus := containerStatusByName(pod.Status.ContainerStatuses, primary)

	info.NodeName = pod.Spec.NodeName
	info.Zone = zones[pod.Spec.NodeName]
	info.PodIp = pod.Status.PodIP
	info.HostIp = pod.Status.HostIP
	info.Deleting = pod.DeletionTimestamp != nil
	info.ServingTraffic = servingUIDs[pod.UID]
	info.Generation = pod.Labels[kube.LabelGeneration]
	if !pod.CreationTimestamp.IsZero() {
		info.CreatedAt = pod.CreationTimestamp.UTC().Format(time.RFC3339)
	}

	// Image from the primary container spec, digest from its status.
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == primary {
			info.Image = pod.Spec.Containers[i].Image
			break
		}
	}
	if primaryStatus != nil {
		info.ImageId = primaryStatus.ImageID
	}

	// Aggregate regular container requests/limits; init containers and
	// sidecars beyond the spec list are excluded by construction.
	var cpuRequestMilli, cpuLimitMilli, memoryRequestMib, memoryLimitMib int64
	for _, container := range pod.Spec.Containers {
		cpuRequestMilli += container.Resources.Requests.Cpu().MilliValue()
		cpuLimitMilli += container.Resources.Limits.Cpu().MilliValue()
		memoryRequestMib += container.Resources.Requests.Memory().Value() / (1024 * 1024)
		memoryLimitMib += container.Resources.Limits.Memory().Value() / (1024 * 1024)
	}
	info.CpuRequestMilli = cpuRequestMilli
	info.CpuLimitMilli = cpuLimitMilli
	info.MemoryRequestMib = memoryRequestMib
	info.MemoryLimitMib = memoryLimitMib

	// Status diagnostics: primary container state, then a stuck init
	// container, then an unscheduled/unready pod condition.
	reason, message := runtimePodStatusDiagnosis(pod, primary, primaryStatus)
	info.StatusReason = truncateUTF8(reason, workerprotocol.RuntimePodStatusMaxMessageBytes)
	info.StatusMessage = truncateUTF8(message, workerprotocol.RuntimePodStatusMaxMessageBytes)

	// Last observed termination of the primary container: previous instance
	// first, falling back to the current terminated state.
	var lastTerm *corev1.ContainerStateTerminated
	if primaryStatus != nil {
		lastTerm = primaryStatus.LastTerminationState.Terminated
		if lastTerm == nil {
			lastTerm = primaryStatus.State.Terminated
		}
	}
	if lastTerm != nil {
		info.LastTerminationReason = lastTerm.Reason
		info.LastTerminationExitCode = lastTerm.ExitCode
		if !lastTerm.FinishedAt.IsZero() {
			info.LastTerminatedAt = lastTerm.FinishedAt.UTC().Format(time.RFC3339)
		}
	}

	// Truthful metrics: only pods present in the cached snapshot carry usage,
	// and only fields the kubelet actually reported. Missing samples stay
	// unset instead of being fabricated as zero.
	if sample, ok := metricSnap[pod.UID]; ok {
		if sample.CPUCores != nil && !math.IsNaN(*sample.CPUCores) && !math.IsInf(*sample.CPUCores, 0) && *sample.CPUCores >= 0 {
			cpuMilli := int64(math.Round(*sample.CPUCores * 1000))
			info.CpuUsageMilli = &cpuMilli
		}
		if sample.MemoryWorkingSetBytes != nil {
			memoryBytes := *sample.MemoryWorkingSetBytes
			info.MemoryWorkingSetBytes = &memoryBytes
		}
		collected := metricObservedAt
		if !sample.CollectedAt.IsZero() {
			collected = sample.CollectedAt
		}
		if !collected.IsZero() {
			info.MetricsCollectedAt = collected.UTC().Format(time.RFC3339)
		}
	}

	for i := range pod.Status.Conditions {
		condition := &pod.Status.Conditions[i]
		conditionInfo := &platformv1.RuntimePodCondition{
			Type:    string(condition.Type),
			Status:  string(condition.Status),
			Reason:  condition.Reason,
			Message: truncateUTF8(condition.Message, workerprotocol.RuntimePodStatusMaxMessageBytes),
		}
		if !condition.LastTransitionTime.IsZero() {
			conditionInfo.LastTransitionTime = condition.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		info.Conditions = append(info.Conditions, conditionInfo)
	}

	for i := range pod.Spec.InitContainers {
		info.Containers = append(info.Containers, runtimePodContainerInfo(&pod.Spec.InitContainers[i], true, pod.Status.InitContainerStatuses))
	}
	for i := range pod.Spec.Containers {
		info.Containers = append(info.Containers, runtimePodContainerInfo(&pod.Spec.Containers[i], false, pod.Status.ContainerStatuses))
	}
	return info
}

// runtimePodStatusDiagnosis extracts the most actionable (reason, message)
// pair: the primary container's waiting/terminated state, else an
// unready/stuck init container state, else an unsatisfied scheduling or
// readiness condition. Empty when the pod is simply healthy.
func runtimePodStatusDiagnosis(pod *corev1.Pod, primary string, primaryStatus *corev1.ContainerStatus) (reason, message string) {
	if primaryStatus != nil {
		if primaryStatus.State.Waiting != nil && primaryStatus.State.Waiting.Reason != "" {
			return primaryStatus.State.Waiting.Reason, primaryStatus.State.Waiting.Message
		}
		if primaryStatus.State.Terminated != nil && primaryStatus.State.Terminated.Reason != "" {
			return primaryStatus.State.Terminated.Reason, primaryStatus.State.Terminated.Message
		}
	}
	for i := range pod.Status.InitContainerStatuses {
		initStatus := &pod.Status.InitContainerStatuses[i]
		if initStatus.Ready {
			continue
		}
		if initStatus.State.Waiting != nil && initStatus.State.Waiting.Reason != "" {
			return initStatus.State.Waiting.Reason, initStatus.State.Waiting.Message
		}
		if initStatus.State.Terminated != nil && initStatus.State.Terminated.Reason != "" {
			return initStatus.State.Terminated.Reason, initStatus.State.Terminated.Message
		}
	}
	if !isPodReady(*pod) {
		for i := range pod.Status.Conditions {
			condition := &pod.Status.Conditions[i]
			if condition.Status != corev1.ConditionFalse {
				continue
			}
			if condition.Type == corev1.PodScheduled || condition.Type == corev1.ContainersReady {
				// Prefer the condition's own reason (e.g. "Unschedulable")
				// over the generic condition type so frontend danger-badge
				// mapping (RUNTIME_POD_ERROR_REASONS) gets the precise cause.
				reason := condition.Reason
				if reason == "" {
					reason = string(condition.Type)
				}
				return reason, condition.Message
			}
		}
	}
	return "", ""
}

// runtimePodContainerInfo projects one container spec joined with its status
// by name; a missing status yields state "unknown".
func runtimePodContainerInfo(container *corev1.Container, isInit bool, statuses []corev1.ContainerStatus) *platformv1.RuntimePodContainer {
	entry := &platformv1.RuntimePodContainer{
		Name:  container.Name,
		Init:  isInit,
		Image: container.Image,
	}
	status := containerStatusByName(statuses, container.Name)
	if status == nil {
		entry.State = "unknown"
		return entry
	}
	entry.Ready = status.Ready
	entry.RestartCount = status.RestartCount
	entry.ImageId = status.ImageID
	switch {
	case status.State.Running != nil:
		entry.State = "running"
	case status.State.Waiting != nil:
		entry.State = "waiting"
		entry.StateReason = status.State.Waiting.Reason
		entry.StateMessage = truncateUTF8(status.State.Waiting.Message, workerprotocol.RuntimePodStatusMaxMessageBytes)
	case status.State.Terminated != nil:
		entry.State = "terminated"
		entry.StateReason = status.State.Terminated.Reason
		entry.StateMessage = truncateUTF8(status.State.Terminated.Message, workerprotocol.RuntimePodStatusMaxMessageBytes)
	default:
		entry.State = "unknown"
	}
	var lastTerm *corev1.ContainerStateTerminated
	if status.LastTerminationState.Terminated != nil {
		lastTerm = status.LastTerminationState.Terminated
	} else {
		lastTerm = status.State.Terminated
	}
	if lastTerm != nil {
		entry.LastTerminationReason = lastTerm.Reason
		entry.LastTerminationExitCode = lastTerm.ExitCode
		if !lastTerm.FinishedAt.IsZero() {
			entry.LastTerminatedAt = lastTerm.FinishedAt.UTC().Format(time.RFC3339)
		}
	}
	return entry
}

func containerStatusByName(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range statuses {
		if statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

// ListRuntimePodEvents returns the newest Kubernetes events for one owned pod.
// The field selector narrows server-side work, but results are filtered again
// in Go because client-go fake clients (and some API surrogates) ignore field
// selectors; ownership scoping must never depend on that.
func ListRuntimePodEvents(ctx context.Context, client kubernetes.Interface, req *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse {
	resp := &platformv1.WorkerRuntimePodEventsResponse{RequestId: req.GetRequestId()}
	if client == nil || req == nil {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !allowedRuntimePodNamespace(req.Namespace) ||
		!validLabelValue(req.WorkspaceId) ||
		!validLabelValue(req.ApplicationId) ||
		!naming.ValidDeploymentSlug(req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !workerprotocol.ValidKubeObjectName(req.PodName) {
		resp.ErrorCode = "INVALID_ARGUMENT"
		return resp
	}
	limit := int(req.Limit)
	if limit <= 0 {
		limit = 50
	}
	if limit > workerprotocol.RuntimePodEventLimit {
		limit = workerprotocol.RuntimePodEventLimit
	}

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
	if !podMatchesOwnership(pod, req.WorkspaceId, req.ApplicationId, req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	eventList, err := client.CoreV1().Events(req.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.uid=" + string(pod.UID) + ",involvedObject.kind=Pod",
	})
	if apierrors.IsForbidden(err) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if err != nil {
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	events := make([]corev1.Event, 0, len(eventList.Items))
	for i := range eventList.Items {
		event := &eventList.Items[i]
		// Go-side ownership filter: only events naming this exact pod pass.
		if event.InvolvedObject.UID != pod.UID || event.InvolvedObject.Kind != "Pod" {
			continue
		}
		events = append(events, *event)
	}

	sort.SliceStable(events, func(i, j int) bool {
		ti, tj := runtimePodEventTime(&events[i]), runtimePodEventTime(&events[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		// "Warning" surfaces before "Normal" inside the same timestamp bucket
		// (explicit comparison: alphabetical order would put Normal first).
		wi, wj := events[i].Type == "Warning", events[j].Type == "Warning"
		if wi != wj {
			return wi
		}
		if events[i].Reason != events[j].Reason {
			return events[i].Reason < events[j].Reason
		}
		return events[i].Name < events[j].Name
	})
	if len(events) > limit {
		resp.Truncated = true
		events = events[:limit]
	}

	resp.PodName = pod.Name
	resp.PodUid = string(pod.UID)
	for i := range events {
		event := &events[i]
		count := event.Count
		if count == 0 {
			count = 1
		}
		resp.Events = append(resp.Events, &platformv1.RuntimePodEventInfo{
			Type:              event.Type,
			Reason:            event.Reason,
			Message:           truncateUTF8(event.Message, workerprotocol.RuntimePodEventMaxMessageBytes),
			Count:             count,
			FirstTimestamp:    formatRFC3339IfSet(event.FirstTimestamp.Time),
			LastTimestamp:     formatRFC3339IfSet(runtimePodEventTime(event)),
			SourceComponent:   event.Source.Component,
			InvolvedFieldPath: event.InvolvedObject.FieldPath,
		})
	}
	return resp
}

// runtimePodEventTime picks the most precise event timestamp available:
// aggregated LastTimestamp, then single-instance EventTime, then creation.
func runtimePodEventTime(event *corev1.Event) time.Time {
	if !event.LastTimestamp.IsZero() {
		return event.LastTimestamp.Time
	}
	if !event.EventTime.IsZero() {
		return event.EventTime.Time
	}
	return event.CreationTimestamp.Time
}

func formatRFC3339IfSet(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// RestartRuntimePod deletes one owned pod with a UID precondition so a
// recreated pod (same name, new UID) can never be deleted by a stale request.
// The ReplicaSet controller recreates the pod, which is the restart.
func RestartRuntimePod(ctx context.Context, client kubernetes.Interface, req *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse {
	resp := &platformv1.WorkerRuntimePodRestartResponse{RequestId: req.GetRequestId()}
	if client == nil || req == nil {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !allowedRuntimePodNamespace(req.Namespace) ||
		!validLabelValue(req.WorkspaceId) ||
		!validLabelValue(req.ApplicationId) ||
		!naming.ValidDeploymentSlug(req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !workerprotocol.ValidKubeObjectName(req.PodName) || len(req.PodUid) > 128 {
		resp.ErrorCode = "INVALID_ARGUMENT"
		return resp
	}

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
	if !podMatchesOwnership(pod, req.WorkspaceId, req.ApplicationId, req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	// Aux workload isolation: pre-deploy hook pods, cron pods, and any
	// Job-owned pod are never restartable from the console.
	if restartForbiddenPod(pod) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if req.PodUid != "" && string(pod.UID) != req.PodUid {
		resp.ErrorCode = "CONFLICT"
		resp.Message = "pod UID has changed"
		return resp
	}

	uid := pod.UID
	err = client.CoreV1().Pods(req.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	switch {
	case err == nil:
	case apierrors.IsNotFound(err):
		resp.ErrorCode = "NOT_FOUND"
		return resp
	case apierrors.IsConflict(err):
		resp.ErrorCode = "CONFLICT"
		resp.Message = "pod UID has changed"
		return resp
	case apierrors.IsForbidden(err):
		resp.ErrorCode = "FORBIDDEN"
		return resp
	default:
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	resp.PodName = pod.Name
	resp.PodUid = string(pod.UID)
	return resp
}

// allowedRuntimePodNamespace extends the runtime-log allowlist: build
// namespaces host untrusted build jobs and are never pod-listed.
func allowedRuntimePodNamespace(namespace string) bool {
	if forbiddenRuntimeLogNamespaces[namespace] || strings.HasPrefix(namespace, "build-") {
		return false
	}
	return workerprotocol.ValidKubeObjectName(namespace)
}

// restartForbiddenPod denies restarts for auxiliary workloads: pre-deploy
// hook pods, cron pods, and any Job-owned pod (including legacy Job-owned
// pods without a workload-role label).
func restartForbiddenPod(pod *corev1.Pod) bool {
	if pod == nil {
		return true
	}
	switch pod.Labels[kube.LabelWorkloadRole] {
	case kube.WorkloadRoleHook, kube.WorkloadRoleCron:
		return true
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "Job" {
			return true
		}
	}
	return false
}

// podMatchesOwnership verifies the pod carries the exact managed ownership
// labels stamped by kube.labelsForDeployment. Cross-tenant or unmanaged pods
// never match, so ownership holds even without the list selector (e.g. Get).
func podMatchesOwnership(pod *corev1.Pod, workspaceID, appID, deploymentSlot string) bool {
	if pod == nil {
		return false
	}
	return pod.Labels[kube.LabelManaged] == "worker" &&
		pod.Labels[kube.LabelWorkspace] == workspaceID &&
		pod.Labels[kube.LabelApplication] == appID &&
		pod.Labels[kube.LabelDeployment] == deploymentSlot
}

// truncateUTF8 cuts s to at most maxBytes without splitting a multi-byte
// UTF-8 rune; the result is always valid UTF-8.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return string(trimValidUTF8([]byte(s[:maxBytes])))
}

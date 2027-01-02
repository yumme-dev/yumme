package workerexec

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

var forbiddenRuntimeLogNamespaces = map[string]bool{
	"yumme-system":    true,
	"kube-system":     true,
	"kube-public":     true,
	"kube-node-lease": true,
	"default":         true,
}

// ReadRuntimeLogs discovers pods strictly owned by (workspace, application,
// deployment slot) in the target runtime namespace and fetches trailing logs
// for the selected pod directly from Kubernetes on demand.
func ReadRuntimeLogs(ctx context.Context, client kubernetes.Interface, req *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse {
	resp := &platformv1.WorkerRuntimeLogResponse{RequestId: req.GetRequestId()}
	if client == nil || req == nil {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if !allowedRuntimeLogNamespace(req.Namespace) ||
		!validLabelValue(req.WorkspaceId) ||
		!validLabelValue(req.ApplicationId) ||
		!naming.ValidDeploymentSlug(req.DeploymentSlot) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	container := strings.TrimSpace(req.Container)
	if container == "" {
		container = "app"
	} else if !workerprotocol.ValidKubeObjectName(container) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}

	if req.PodName != "" && !validRequestedPodSelector(req.PodName) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	hookJobName := strings.TrimSpace(req.GetHookJobName())
	hookJobUID := strings.TrimSpace(req.GetHookJobUid())
	hookOpID := strings.TrimSpace(req.GetOperationId())
	hookMode := hookJobName != "" || hookJobUID != "" || hookOpID != ""
	var verifiedOpID int64
	if hookMode {
		if hookJobName == "" || hookJobUID == "" || hookOpID == "" {
			resp.ErrorCode = "INVALID_ARGUMENT"
			return resp
		}
		if !workerprotocol.ValidKubeObjectName(hookJobName) || len(hookJobUID) > 128 || !validLabelValue(hookOpID) {
			resp.ErrorCode = "INVALID_ARGUMENT"
			return resp
		}
		parsedOpID, err := strconv.ParseInt(hookOpID, 10, 64)
		if err != nil || parsedOpID <= 0 {
			resp.ErrorCode = "INVALID_ARGUMENT"
			return resp
		}
		verifiedOpID = parsedOpID
	}

	if req.SinceSeconds < 0 {
		resp.ErrorCode = "INVALID_ARGUMENT"
		return resp
	}
	var sinceTime *metav1.Time
	if req.SinceTime != "" {
		parsed, err := time.Parse(time.RFC3339Nano, req.SinceTime)
		if err != nil {
			resp.ErrorCode = "INVALID_ARGUMENT"
			return resp
		}
		t := metav1.NewTime(parsed)
		sinceTime = &t
	}
	if req.SinceSeconds > 0 && sinceTime != nil {
		resp.ErrorCode = "INVALID_ARGUMENT"
		return resp
	}

	tailLines := int64(req.TailLines)
	if tailLines <= 0 {
		tailLines = workerprotocol.RuntimeLogDefaultTailLines
	}
	if tailLines > workerprotocol.RuntimeLogMaxTailLines {
		tailLines = workerprotocol.RuntimeLogMaxTailLines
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
	if hookMode {
		pods = slices.DeleteFunc(pods, func(pod corev1.Pod) bool {
			return !podMatchesPreDeployHookJob(pod, hookJobName, hookJobUID, hookOpID)
		})
	} else {
		// Normal runtime log queries exclude pre-deploy hook pods to match ListRuntimePods.
		pods = slices.DeleteFunc(pods, func(pod corev1.Pod) bool {
			return pod.Labels[kube.LabelWorkloadRole] == kube.WorkloadRoleHook
		})
	}
	slices.SortFunc(pods, compareRuntimePods)
	if len(pods) > workerprotocol.RuntimePodLimit {
		pods = pods[:workerprotocol.RuntimePodLimit]
	}

	resp.Pods = make([]*platformv1.RuntimePodInfo, 0, len(pods))
	for i := range pods {
		resp.Pods = append(resp.Pods, podToRuntimePodInfo(pods[i]))
	}

	if len(pods) == 0 {
		if req.PodName != "" || hookMode {
			resp.ErrorCode = "NOT_FOUND"
		}
		return resp
	}

	var target *corev1.Pod
	if req.PodName != "" {
		for i := range pods {
			if pods[i].Name == req.PodName || string(pods[i].UID) == req.PodName {
				target = &pods[i]
				break
			}
		}
		if target == nil {
			// Keep resp.Pods populated so the UI can switch to a live pod.
			resp.ErrorCode = "NOT_FOUND"
			return resp
		}
	} else {
		target = &pods[0]
	}

	resp.PodName = target.Name
	resp.PodUid = string(target.UID)
	resp.Container = container
	resp.ReleaseId = target.Labels[kube.LabelRelease]

	limitBytes := int64(workerprotocol.RuntimeLogMaxBytes + 1)
	opts := &corev1.PodLogOptions{
		Container:  container,
		TailLines:  &tailLines,
		Previous:   req.Previous,
		Timestamps: req.Timestamps,
		LimitBytes: &limitBytes,
	}
	if req.SinceSeconds > 0 {
		sinceSec := req.SinceSeconds
		opts.SinceSeconds = &sinceSec
	} else if sinceTime != nil {
		opts.SinceTime = sinceTime
	}

	stream, err := client.CoreV1().Pods(req.Namespace).GetLogs(target.Name, opts).Stream(ctx)
	if apierrors.IsNotFound(err) {
		resp.ErrorCode = "NOT_FOUND"
		return resp
	}
	if apierrors.IsForbidden(err) {
		resp.ErrorCode = "FORBIDDEN"
		return resp
	}
	if err != nil {
		if apierrors.IsBadRequest(err) {
			if req.Previous {
				resp.ErrorCode = "NOT_FOUND"
				return resp
			}
			// Container is still starting (e.g. ContainerCreating): return empty logs cleanly.
			if hookMode {
				resp.VerifiedOperationId = verifiedOpID
				resp.VerifiedHookJobUid = hookJobUID
			}
			return resp
		}
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	defer stream.Close()

	data, err := io.ReadAll(io.LimitReader(stream, workerprotocol.RuntimeLogMaxBytes+1))
	if err != nil {
		resp.ErrorCode = "UNAVAILABLE"
		return resp
	}
	if len(data) > workerprotocol.RuntimeLogMaxBytes {
		resp.Truncated = true
		data = trimValidUTF8(data[:workerprotocol.RuntimeLogMaxBytes])
	}
	resp.Content = data
	if hookMode {
		resp.VerifiedOperationId = verifiedOpID
		resp.VerifiedHookJobUid = hookJobUID
	}
	return resp
}

func allowedRuntimeLogNamespace(namespace string) bool {
	if forbiddenRuntimeLogNamespaces[namespace] {
		return false
	}
	return workerprotocol.ValidKubeObjectName(namespace)
}

func validLabelValue(value string) bool {
	return value != "" && len(validation.IsValidLabelValue(value)) == 0
}

func validRequestedPodSelector(value string) bool {
	if len(value) == 0 || len(value) > 253 {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 0x20 || b == 0x7f || b == '/' || b == '\\' {
			return false
		}
	}
	return true
}

func isPodReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func isPodTerminating(pod corev1.Pod) bool {
	return pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

func runtimePodRank(pod corev1.Pod) int {
	if isPodTerminating(pod) {
		return 3
	}
	if isPodReady(pod) {
		return 0
	}
	if pod.Status.Phase == corev1.PodRunning {
		return 1
	}
	return 2
}

func compareRuntimePods(a, b corev1.Pod) int {
	if ra, rb := runtimePodRank(a), runtimePodRank(b); ra != rb {
		return ra - rb
	}
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		if a.CreationTimestamp.After(b.CreationTimestamp.Time) {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Name, b.Name)
}

func podToRuntimePodInfo(pod corev1.Pod) *platformv1.RuntimePodInfo {
	containerName := "app"
	if len(pod.Spec.Containers) > 0 {
		hasApp := slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == "app"
		})
		if !hasApp {
			containerName = pod.Spec.Containers[0].Name
		}
	}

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

	return &platformv1.RuntimePodInfo{
		Name:         pod.Name,
		Uid:          string(pod.UID),
		Phase:        phase,
		Ready:        isPodReady(pod),
		RestartCount: restarts,
		Container:    containerName,
		ReleaseId:    pod.Labels[kube.LabelRelease],
		StartedAt:    startedAt,
	}
}

// podMatchesPreDeployHookJob strictly verifies that a pod is owned by a
// controller batch/* Job matching the exact hook Job name, UID, role label,
// and operation ID label. It never falls back to bare job-name labels or
// application pods.
func podMatchesPreDeployHookJob(pod corev1.Pod, jobName, jobUID, operationID string) bool {
	if jobName == "" || jobUID == "" || operationID == "" {
		return false
	}
	if pod.Labels[kube.LabelWorkloadRole] != kube.WorkloadRoleHook {
		return false
	}
	if pod.Labels[kube.LabelOperation] != operationID {
		return false
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller &&
			strings.HasPrefix(owner.APIVersion, "batch/") &&
			owner.Kind == "Job" &&
			owner.Name == jobName &&
			string(owner.UID) == jobUID {
			return true
		}
	}
	return false
}

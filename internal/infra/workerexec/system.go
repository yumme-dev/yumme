package workerexec

import (
	"context"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// ReadSystemComponents 只读采集当前集群中 yumme-system 与 kube-system/traefik 的核心系统组件状态。
// 不读取 Secret、环境变量或命令行参数，仅暴露 Pod 级只读观测元数据。
func ReadSystemComponents(ctx context.Context, client kubernetes.Interface) *platformv1.SystemComponentsReport {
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

	report := &platformv1.SystemComponentsReport{
		Truncated: sysPods.Continue != "" || len(sysPods.Items) > workerprotocol.SystemComponentLimit,
	}
	for _, pod := range sysPods.Items[:min(len(sysPods.Items), workerprotocol.SystemComponentLimit)] {
		report.Components = append(report.Components, podToSystemComponent(pod))
	}

	// 顺带观察 kube-system 中的 Traefik 入口网关（无权限或不存在时静默忽略，不影响主列表）。
	if len(report.Components) < workerprotocol.SystemComponentLimit {
		traefikPods, tErr := client.CoreV1().Pods(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: workerprotocol.TraefikLabelSelector,
			Limit:         16,
		})
		if tErr == nil {
			remain := workerprotocol.SystemComponentLimit - len(report.Components)
			if len(traefikPods.Items) > remain {
				report.Truncated = true
			}
			for _, pod := range traefikPods.Items[:min(len(traefikPods.Items), remain)] {
				report.Components = append(report.Components, podToSystemComponent(pod))
			}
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

package workerexec

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestReadSystemComponentsSortsCoreFirstAndIncludesTraefikOnly(t *testing.T) {
	now := metav1.NewTime(time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC))
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-redis"),
				Name:      "yumme-redis-abc",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app.kubernetes.io/name": "yumme-redis"},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: "redis", Image: "docker.io/library/redis:8-alpine"}},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				StartTime:  &now,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-server"),
				Name:      "yumme-server-xyz",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app.kubernetes.io/name": "yumme-server"},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: "server", Image: "ghcr.io/yumme-dev/yumme-server:v0.1.0"}},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				StartTime:         &now,
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "server", RestartCount: 2}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-traefik"),
				Name:      "traefik-123",
				Namespace: "kube-system",
				Labels:    map[string]string{"app.kubernetes.io/name": "traefik"},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: "traefik", Image: "rancher/mirrored-library-traefik:3.6.7"}},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				StartTime:  &now,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-coredns"),
				Name:      "coredns-456",
				Namespace: "kube-system",
				Labels:    map[string]string{"k8s-app": "kube-dns"},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: "coredns", Image: "rancher/mirrored-coredns-coredns:1.15.0"}},
			},
		},
	)

	report := ReadSystemComponents(context.Background(), client)
	if report.GetErrorCode() != "" {
		t.Fatalf("意外错误码: %s", report.GetErrorCode())
	}
	if len(report.Components) != 3 {
		t.Fatalf("应仅包含 2 个 yumme-system Pod + 1 个 traefik Pod，实际 %d: %+v", len(report.Components), report.Components)
	}
	if report.Components[0].Name != "yumme-server" || report.Components[0].Restarts != 2 || !report.Components[0].Ready {
		t.Fatalf("首位组件应为 yumme-server: %+v", report.Components[0])
	}
	if report.Components[1].Name != "yumme-redis" {
		t.Fatalf("次位组件应为 yumme-redis: %+v", report.Components[1])
	}
	if report.Components[2].Name != "traefik" || report.Components[2].Namespace != "kube-system" {
		t.Fatalf("末位组件应为 kube-system/traefik: %+v", report.Components[2])
	}
}

func TestReadSystemComponentLogsEnforcesNamespaceAndTraefikAllowlist(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "coredns-456",
				Namespace: "kube-system",
				Labels:    map[string]string{"k8s-app": "kube-dns"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "coredns"}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "yumme-server-xyz",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app.kubernetes.io/name": "yumme-server"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server"}}},
		},
	)

	// 拒绝非白名单命名空间。
	r1 := ReadSystemComponentLogs(context.Background(), client, &platformv1.WorkerSystemLogRequest{
		RequestId: "req-1", Namespace: "prod-main", PodName: "app-1",
	})
	if r1.ErrorCode != "FORBIDDEN" {
		t.Fatalf("非白名单命名空间应返回 FORBIDDEN，实际: %+v", r1)
	}

	// 拒绝 kube-system 中非 traefik 的 Pod（如 coredns）。
	r2 := ReadSystemComponentLogs(context.Background(), client, &platformv1.WorkerSystemLogRequest{
		RequestId: "req-2", Namespace: "kube-system", PodName: "coredns-456",
	})
	if r2.ErrorCode != "FORBIDDEN" {
		t.Fatalf("kube-system 非 traefik Pod 应返回 FORBIDDEN，实际: %+v", r2)
	}

	// 不存在的 Pod 返回 NOT_FOUND。
	r3 := ReadSystemComponentLogs(context.Background(), client, &platformv1.WorkerSystemLogRequest{
		RequestId: "req-3", Namespace: "yumme-system", PodName: "missing-pod",
	})
	if r3.ErrorCode != "NOT_FOUND" {
		t.Fatalf("不存在 Pod 应返回 NOT_FOUND，实际: %+v", r3)
	}

	// 合法 yumme-system Pod 放行（fake client 返回空日志流无报错）。
	r4 := ReadSystemComponentLogs(context.Background(), client, &platformv1.WorkerSystemLogRequest{
		RequestId: "req-4", Namespace: "yumme-system", PodName: "yumme-server-xyz", Container: "server", TailLines: 100,
	})
	if r4.ErrorCode != "" || r4.RequestId != "req-4" {
		t.Fatalf("合法 yumme-system Pod 拉取失败: %+v", r4)
	}
}

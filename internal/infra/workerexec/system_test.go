package workerexec

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

func TestReadSystemComponentsWithMetricsWorkloadsAndRBACFallback(t *testing.T) {
	now := metav1.NewTime(time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC))
	replicas2 := int32(2)
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "yumme-server", Namespace: "yumme-system", UID: "dep-srv"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas2,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "yumme-server"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 2},
		},
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "yumme-postgres", Namespace: "yumme-system", UID: "sts-pg"},
			// nil Spec.Replicas defaults to 1 per Kubernetes semantics.
			Spec:   appsv1.StatefulSetSpec{Replicas: nil},
			Status: appsv1.StatefulSetStatus{ReadyReplicas: 1},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "yumme-buildkit", Namespace: "yumme-system", UID: "ds-bk"},
			Status:     appsv1.DaemonSetStatus{NumberReady: 3, DesiredNumberScheduled: 3},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "traefik", Namespace: "kube-system", UID: "dep-tf", Labels: map[string]string{"app.kubernetes.io/name": "traefik"}},
			Spec: appsv1.DeploymentSpec{
				Replicas: nil, // defaults to 1
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "traefik"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-srv", Name: "yumme-server-abc-1", Namespace: "yumme-system",
				Labels:          map[string]string{"app.kubernetes.io/name": "yumme-server"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "yumme-server-abc"}},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "server"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-pg", Name: "yumme-postgres-0", Namespace: "yumme-system",
				Labels:          map[string]string{"app.kubernetes.io/name": "yumme-postgres"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "yumme-postgres", UID: "sts-pg"}},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "postgres"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-bk", Name: "yumme-buildkit-node1", Namespace: "yumme-system",
				Labels:          map[string]string{"app.kubernetes.io/name": "yumme-buildkit"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "yumme-buildkit", UID: "ds-bk"}},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "buildkitd"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-job", Name: "yumme-rustfs-init-xyz", Namespace: "yumme-system",
				Labels:          map[string]string{"job-name": "yumme-rustfs-init"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "yumme-rustfs-init"}},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "init"}}},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded, StartTime: &now},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-tf", Name: "traefik-abc-1", Namespace: "kube-system",
				Labels:          map[string]string{"app.kubernetes.io/name": "traefik"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "traefik-abc"}},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "traefik"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
	)

	cpu := 0.0426
	mem := int64(128 << 20)
	rx := int64(4096)
	zero := int64(0)
	hub := &metricsHub{
		systemSnapshot: map[types.UID]kube.SystemPodMetricSample{
			"uid-srv": {CollectedAt: now.Time, PodUID: "uid-srv", CPUCores: &cpu, MemoryWorkingSetBytes: &mem, NetworkRxBytesPerSec: &rx, DiskWriteBytesPerSec: &zero},
			// Terminal job pods must never have metrics attached even if present.
			"uid-job": {CollectedAt: now.Time, PodUID: "uid-job", MemoryWorkingSetBytes: &mem},
		},
		systemObservedAt:    now.Time,
		lastSystemSuccessAt: time.Now().UTC(),
	}

	report := ReadSystemComponentsWithMetrics(context.Background(), client, hub)
	if report.GetErrorCode() != "" {
		t.Fatalf("unexpected error code: %s", report.GetErrorCode())
	}
	byPod := map[string]*platformv1.SystemComponent{}
	for _, comp := range report.Components {
		byPod[comp.PodName] = comp
	}

	srv := byPod["yumme-server-abc-1"]
	if srv.WorkloadKind != "Deployment" || srv.WorkloadName != "yumme-server" || srv.ReadyReplicas == nil || *srv.ReadyReplicas != 2 || srv.DesiredReplicas == nil || *srv.DesiredReplicas != 2 {
		t.Fatalf("unexpected deployment metadata: %+v", srv)
	}
	if srv.CpuUsageMilli == nil || *srv.CpuUsageMilli != 43 {
		t.Fatalf("expected rounded cpu_usage_milli=43, got %v", srv.CpuUsageMilli)
	}
	if srv.MemoryWorkingSetBytes == nil || *srv.MemoryWorkingSetBytes != 128<<20 {
		t.Fatalf("unexpected memory: %v", srv.MemoryWorkingSetBytes)
	}
	if srv.NetworkRxBytesPerSec == nil || *srv.NetworkRxBytesPerSec != 4096 || srv.NetworkTxBytesPerSec != nil {
		t.Fatalf("unexpected network IO: rx=%v tx=%v", srv.NetworkRxBytesPerSec, srv.NetworkTxBytesPerSec)
	}
	if srv.DiskReadBytesPerSec != nil || srv.DiskWriteBytesPerSec == nil || *srv.DiskWriteBytesPerSec != 0 {
		t.Fatalf("unexpected disk IO: read=%v write=%v", srv.DiskReadBytesPerSec, srv.DiskWriteBytesPerSec)
	}
	if srv.MetricsCollectedAt != now.Time.UTC().Format(time.RFC3339) {
		t.Fatalf("unexpected metricsCollectedAt: %q", srv.MetricsCollectedAt)
	}

	pg := byPod["yumme-postgres-0"]
	if pg.WorkloadKind != "StatefulSet" || pg.ReadyReplicas == nil || *pg.ReadyReplicas != 1 || pg.DesiredReplicas == nil || *pg.DesiredReplicas != 1 {
		t.Fatalf("expected StatefulSet nil Spec.Replicas to default to 1: %+v", pg)
	}
	bk := byPod["yumme-buildkit-node1"]
	if bk.WorkloadKind != "DaemonSet" || bk.ReadyReplicas == nil || *bk.ReadyReplicas != 3 || bk.DesiredReplicas == nil || *bk.DesiredReplicas != 3 {
		t.Fatalf("unexpected DaemonSet metadata: %+v", bk)
	}
	job := byPod["yumme-rustfs-init-xyz"]
	if job.WorkloadKind != "Job" || job.ReadyReplicas != nil || job.DesiredReplicas != nil || job.MemoryWorkingSetBytes != nil {
		t.Fatalf("Job pod must omit replica counts and metrics: %+v", job)
	}
	tf := byPod["traefik-abc-1"]
	if tf.WorkloadKind != "Deployment" || tf.WorkloadName != "traefik" || tf.DesiredReplicas == nil || *tf.DesiredReplicas != 1 {
		t.Fatalf("unexpected traefik metadata: %+v", tf)
	}

	// Simulate legacy cluster RBAC returning 403 for DaemonSets and StatefulSets.
	client.PrependReactor("list", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, "", nil)
	})
	client.PrependReactor("list", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, "", nil)
	})
	degraded := ReadSystemComponentsWithMetrics(context.Background(), client, hub)
	if degraded.GetErrorCode() != "" {
		t.Fatalf("403 on DaemonSet/StatefulSet must degrade silently, got %s", degraded.GetErrorCode())
	}
	dByPod := map[string]*platformv1.SystemComponent{}
	for _, comp := range degraded.Components {
		dByPod[comp.PodName] = comp
	}
	if dByPod["yumme-server-abc-1"].ReadyReplicas == nil || *dByPod["yumme-server-abc-1"].ReadyReplicas != 2 {
		t.Fatalf("Deployment replicas must still work during RBAC degradation: %+v", dByPod["yumme-server-abc-1"])
	}
	if dByPod["yumme-buildkit-node1"].ReadyReplicas != nil || dByPod["yumme-postgres-0"].ReadyReplicas != nil {
		t.Fatalf("DaemonSet/StatefulSet replicas must degrade to nil on 403: bk=%+v pg=%+v", dByPod["yumme-buildkit-node1"], dByPod["yumme-postgres-0"])
	}
}

func TestAttachWorkloadMetadataPrefersExactReplicaSetDeploymentName(t *testing.T) {
	desiredFoo := int32(1)
	desiredCanary := int32(3)
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "foo",
				Namespace: "yumme-system",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &desiredFoo,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "foo-canary",
				Namespace: "yumme-system",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &desiredCanary,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web", "track": "canary"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 2},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-canary-1"),
				Name:      "foo-canary-7f8d9c6b5d-abcde",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app": "web", "track": "canary"},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ReplicaSet", Name: "foo-canary-7f8d9c6b5d"},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
	)

	report := ReadSystemComponentsWithMetrics(context.Background(), client, nil)
	if report.GetErrorCode() != "" || len(report.Components) != 1 {
		t.Fatalf("unexpected report: err=%s count=%d", report.GetErrorCode(), len(report.Components))
	}
	comp := report.Components[0]
	if comp.WorkloadKind != "Deployment" || comp.WorkloadName != "foo-canary" {
		t.Fatalf("expected Deployment foo-canary, got %s/%s", comp.WorkloadKind, comp.WorkloadName)
	}
	if comp.ReadyReplicas == nil || *comp.ReadyReplicas != 2 || comp.DesiredReplicas == nil || *comp.DesiredReplicas != 3 {
		t.Fatalf("expected canary replicas 2/3, got %v/%v", comp.ReadyReplicas, comp.DesiredReplicas)
	}
}

func TestAttachWorkloadMetadataRejectsPrefixSelectorAndUIDMismatch(t *testing.T) {
	desiredFoo := int32(1)
	desiredDS := int32(3)
	isController := true
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "foo",
				Namespace: "yumme-system",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &desiredFoo,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 1},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "yumme-buildkit",
				Namespace: "yumme-system",
				UID:       types.UID("ds-uid-new"),
			},
			Status: appsv1.DaemonSetStatus{NumberReady: 3, DesiredNumberScheduled: 3},
		},
		// Deleting foo-canary pod whose exact Deployment is gone must NOT attach to foo.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-canary-orphan"),
				Name:      "foo-canary-7f8d9c6b5d-abcde",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app": "web", "track": "canary"},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ReplicaSet", Name: "foo-canary-7f8d9c6b5d", Controller: &isController},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		// Pod with non-matching controller UID on same-name DaemonSet must keep identity and nil replicas.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-ds-old"),
				Name:      "yumme-buildkit-old-1",
				Namespace: "yumme-system",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "DaemonSet", Name: "yumme-buildkit", UID: types.UID("ds-uid-old"), Controller: &isController},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
	)
	_ = desiredDS

	report := ReadSystemComponentsWithMetrics(context.Background(), client, nil)
	if report.GetErrorCode() != "" || len(report.Components) != 2 {
		t.Fatalf("unexpected report: err=%s count=%d", report.GetErrorCode(), len(report.Components))
	}
	byPod := map[string]*platformv1.SystemComponent{}
	for _, c := range report.Components {
		byPod[c.PodName] = c
	}

	orphan := byPod["foo-canary-7f8d9c6b5d-abcde"]
	if orphan.WorkloadName != "" || orphan.ReadyReplicas != nil || orphan.DesiredReplicas != nil {
		t.Fatalf("orphan canary pod must not merge onto foo: %+v", orphan)
	}
	dsOld := byPod["yumme-buildkit-old-1"]
	if dsOld.WorkloadKind != "DaemonSet" || dsOld.WorkloadName != "yumme-buildkit" || dsOld.ReadyReplicas != nil || dsOld.DesiredReplicas != nil {
		t.Fatalf("UID-mismatched DaemonSet pod must leave replicas nil: %+v", dsOld)
	}
}

func TestReadSystemComponentsMarksTraefikContinueAsTruncated(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		listAction := action.(k8stesting.ListAction)
		if listAction.GetNamespace() == "kube-system" {
			return true, &corev1.PodList{
				ListMeta: metav1.ListMeta{Continue: "next-page-token"},
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							UID:       types.UID("uid-tf-1"),
							Name:      "traefik-1",
							Namespace: "kube-system",
							Labels:    map[string]string{"app.kubernetes.io/name": "traefik"},
						},
						Status: corev1.PodStatus{Phase: corev1.PodRunning},
					},
				},
			}, nil
		}
		return false, nil, nil
	})
	report := ReadSystemComponentsWithMetrics(context.Background(), client, nil)
	if !report.GetTruncated() {
		t.Fatalf("expected Truncated=true when traefik pod list returns Continue token")
	}
}

func TestSelectControllerOwnerAndSelectorMismatch(t *testing.T) {
	isFalse := false
	isTrue := true
	desired := int32(2)
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "yumme-system"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &desired,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
			Status: appsv1.DeploymentStatus{ReadyReplicas: 2},
		},
		// Controller=nil precedes Controller=true, plus explicit Controller=false before both.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-ctrl"),
				Name:      "web-abc-1",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app": "web"},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "Job", Name: "wrong-false", Controller: &isFalse},
					{Kind: "DaemonSet", Name: "wrong-nil", Controller: nil},
					{Kind: "ReplicaSet", Name: "web-abc", Controller: &isTrue},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		// Exact-name Deployment match with mismatched selector must be rejected.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-mismatch"),
				Name:      "web-xyz-1",
				Namespace: "yumme-system",
				Labels:    map[string]string{"app": "other"},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ReplicaSet", Name: "web-xyz", Controller: &isTrue},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
	)
	report := ReadSystemComponentsWithMetrics(context.Background(), client, nil)
	byPod := map[string]*platformv1.SystemComponent{}
	for _, c := range report.Components {
		byPod[c.PodName] = c
	}
	if got := byPod["web-abc-1"]; got.WorkloadKind != "Deployment" || got.WorkloadName != "web" || got.GetReadyReplicas() != 2 {
		t.Fatalf("expected Controller=true ReplicaSet web-abc to win, got %+v", got)
	}
	if got := byPod["web-xyz-1"]; got.WorkloadName != "" || got.ReadyReplicas != nil || got.DesiredReplicas != nil {
		t.Fatalf("expected selector mismatch to reject Deployment web, got %+v", got)
	}
}

func TestReadSystemComponentsTraefikEmptyContinueAndExactLimitProbe(t *testing.T) {
	// Case 1: Traefik returns 0 items with Continue != "" => Truncated = true.
	client1 := fake.NewSimpleClientset()
	client1.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.ListAction).GetNamespace() == "kube-system" {
			return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "more-traefik"}}, nil
		}
		return false, nil, nil
	})
	if r := ReadSystemComponentsWithMetrics(context.Background(), client1, nil); !r.GetTruncated() {
		t.Fatal("expected Truncated=true when traefik returns 0 items with Continue token")
	}

	// Case 2: yumme-system fills exact limit (64) without Continue, kube-system has 1 Traefik pod => Truncated = true.
	client2 := fake.NewSimpleClientset()
	full := make([]corev1.Pod, workerprotocol.SystemComponentLimit)
	for i := range full {
		full[i] = corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("uid-full-" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))),
				Name:      "sys-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i/26))),
				Namespace: "yumme-system",
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	client2.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ns := action.(k8stesting.ListAction).GetNamespace()
		if ns == "yumme-system" {
			return true, &corev1.PodList{Items: full}, nil
		}
		if ns == "kube-system" {
			return true, &corev1.PodList{Items: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "traefik-extra",
					Namespace: "kube-system",
					Labels:    map[string]string{"app.kubernetes.io/name": "traefik"},
				},
			}}}, nil
		}
		return false, nil, nil
	})
	r2 := ReadSystemComponentsWithMetrics(context.Background(), client2, nil)
	if !r2.GetTruncated() || len(r2.Components) != workerprotocol.SystemComponentLimit {
		t.Fatalf("expected Truncated=true and %d items when yumme-system hits limit and traefik exists, got truncated=%v len=%d",
			workerprotocol.SystemComponentLimit, r2.GetTruncated(), len(r2.Components))
	}
}

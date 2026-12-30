package workerexec

// Workload-role isolation tests: hook pods never appear in runtime pod
// listings, and restarts deny hook/cron/Job-owned pods while app and cron
// pods stay visible.

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func withWorkloadRole(pod *corev1.Pod, role string) *corev1.Pod {
	if role != "" {
		pod.Labels[kube.LabelWorkloadRole] = role
	}
	return pod
}

func TestListRuntimePodsFiltersHookPods(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-app", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		withWorkloadRole(pod, kube.WorkloadRoleApp)
	}))
	createPodOrFail(t, client, newOwnedPod("pod-hook", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		withWorkloadRole(pod, kube.WorkloadRoleHook)
	}))
	createPodOrFail(t, client, newOwnedPod("pod-cron", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		withWorkloadRole(pod, kube.WorkloadRoleCron)
	}))
	createPodOrFail(t, client, newOwnedPod("pod-legacy", "ws-1", "app-1", "default", nil))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		RequestId: "req-role", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" {
		t.Fatalf("list failed: %+v", resp)
	}
	names := map[string]bool{}
	for _, pod := range resp.Pods {
		names[pod.Name] = true
	}
	if names["pod-hook"] {
		t.Fatal("hook pod must never be listed as a runtime pod")
	}
	if !names["pod-app"] || !names["pod-cron"] || !names["pod-legacy"] {
		t.Fatalf("app/cron/legacy pods must stay listed: %v", names)
	}
}

func TestRestartRuntimePodAuxWorkloadDenials(t *testing.T) {
	for _, tc := range []struct {
		name, role, ownerKind string
		wantCode              string
	}{
		{name: "pod-hook", role: kube.WorkloadRoleHook, ownerKind: "Job", wantCode: "FORBIDDEN"},
		{name: "pod-cron", role: kube.WorkloadRoleCron, ownerKind: "Job", wantCode: "FORBIDDEN"},
		{name: "pod-job-owned-legacy", role: "", ownerKind: "Job", wantCode: "FORBIDDEN"},
		{name: "pod-app", role: kube.WorkloadRoleApp, ownerKind: "", wantCode: ""},
		{name: "pod-cron-restartable-listed", role: kube.WorkloadRoleCron, ownerKind: "", wantCode: "FORBIDDEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			createPodOrFail(t, client, newOwnedPod(tc.name, "ws-1", "app-1", "default", func(pod *corev1.Pod) {
				withWorkloadRole(pod, tc.role)
				if tc.ownerKind != "" {
					pod.OwnerReferences = []metav1.OwnerReference{{Kind: tc.ownerKind, Name: "some-job", UID: "uid-job", Controller: boolPtr2(true)}}
				}
			}))
			resp := RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{
				RequestId: "req-deny", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: tc.name,
			})
			if resp.ErrorCode != tc.wantCode {
				t.Fatalf("restart %s: got code %q want %q", tc.name, resp.ErrorCode, tc.wantCode)
			}
		})
	}
}

func boolPtr2(v bool) *bool { return &v }

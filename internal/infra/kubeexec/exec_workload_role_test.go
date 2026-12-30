package kubeexec

// Workload-role isolation tests: terminal exec must reach app pods (and
// legacy pods without a role label) but never pre-deploy hook pods, cron
// pods, or Job-owned pods.

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func rolePod(name, role string, ownerKind string) *corev1.Pod {
	pod := terminalPod(name, "prod-alpha", "ws_1", "app_1", corev1.PodRunning, true)
	if role != "" {
		pod.Labels[kube.LabelWorkloadRole] = role
	}
	if ownerKind != "" {
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: name, UID: types.UID("uid-" + name), Controller: boolPtr(true)}}
	}
	return pod
}

func boolPtr(v bool) *bool { return &v }

func TestResolveTargetPodWorkloadRoleIsolation(t *testing.T) {
	// App-role pod is the only eligible target; hook, cron, and Job-owned
	// pods (even legacy ones without a role label) are filtered from the
	// candidate list entirely.
	clientset := fake.NewClientset(
		rolePod("hook-pod", kube.WorkloadRoleHook, "Job"),
		rolePod("cron-pod", kube.WorkloadRoleCron, "Job"),
		rolePod("legacy-job-pod", "", "Job"),
		rolePod("app-pod", kube.WorkloadRoleApp, ""),
	)
	manager, _ := newTestManager(t, clientset, nil, nil)
	namespace, podName, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", nil))
	if err != nil {
		t.Fatalf("resolveTargetPod: %v", err)
	}
	if namespace != "prod-alpha" || podName != "app-pod" {
		t.Fatalf("unexpected target %s/%s, want prod-alpha/app-pod", namespace, podName)
	}
	// Only forbidden pods remain → NotFound, never a forbidden target.
	clientset2 := fake.NewClientset(
		rolePod("hook-pod", kube.WorkloadRoleHook, "Job"),
		rolePod("cron-pod", kube.WorkloadRoleCron, ""),
	)
	manager2, _ := newTestManager(t, clientset2, nil, nil)
	if _, _, _, err := manager2.resolveTargetPod(context.Background(), openCommand("t2", nil)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound with only auxiliary pods, got %v", err)
	}
}

func TestResolveTargetPodExplicitNameRejectsAuxWorkloads(t *testing.T) {
	clientset := fake.NewClientset(
		rolePod("hook-pod", kube.WorkloadRoleHook, "Job"),
		rolePod("cron-pod", kube.WorkloadRoleCron, "Job"),
		rolePod("legacy-job-pod", "", "Job"),
		rolePod("app-pod", kube.WorkloadRoleApp, ""),
	)
	manager, _ := newTestManager(t, clientset, nil, nil)
	for _, name := range []string{"hook-pod", "cron-pod", "legacy-job-pod"} {
		_, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
			cmd.PodName = name
		}))
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("explicit %q: expected ErrForbidden, got %v", name, err)
		}
	}
	// The app pod stays attachable by explicit name.
	_, podName, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.PodName = "app-pod"
	}))
	if err != nil || podName != "app-pod" {
		t.Fatalf("app pod explicit attach failed: %s %v", podName, err)
	}
}

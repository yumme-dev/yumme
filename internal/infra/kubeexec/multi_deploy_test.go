package kubeexec

import (
	"context"
	"errors"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

// deploymentPod builds a runtime pod stamped for one deployment slot.
func deploymentPod(name, namespace, workspace, app, deployment string, phase corev1.PodPhase, ready bool) *corev1.Pod {
	pod := terminalPod(name, namespace, workspace, app, phase, ready)
	if deployment == "" {
		// Model a legacy/unstamped pod: every deployment-scoped command must
		// deny it even when workspace/application match exactly.
		delete(pod.Labels, kube.LabelDeployment)
		return pod
	}
	pod.Labels[kube.LabelDeployment] = deployment
	return pod
}

// newDeploymentClientset places a "default" and a "worker" deployment pod of
// the same application in the same namespace, plus an unstamped pod.
func newDeploymentClientset(extra ...runtime.Object) *fake.Clientset {
	objects := []runtime.Object{
		deploymentPod("default-pod", "prod-alpha", "ws_1", "app_1", "default", corev1.PodRunning, true),
		deploymentPod("worker-pod", "prod-alpha", "ws_1", "app_1", "worker", corev1.PodRunning, true),
		deploymentPod("unstamped", "prod-alpha", "ws_1", "app_1", "", corev1.PodRunning, true),
	}
	return fake.NewClientset(append(objects, extra...)...)
}

// TestResolveTargetPodScopesOwnershipToDeployment proves the deployment slot
// participates in the ownership gate: a "worker" command only ever attaches to
// "worker" pods, never to the "default" slot or an unstamped pod of the same
// application in the same namespace.
func TestResolveTargetPodScopesOwnershipToDeployment(t *testing.T) {
	manager, _ := newTestManager(t, newDeploymentClientset(), nil, nil)

	// Automatic selection with DeploymentName="worker" can only pick the worker pod.
	_, podName, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.DeploymentName = "worker"
	}))
	if err != nil {
		t.Fatalf("resolveTargetPod worker: %v", err)
	}
	if podName != "worker-pod" {
		t.Fatalf("expected worker-pod, got %s", podName)
	}

	// Explicit name targeting a "default" pod is denied by ownership.
	if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.DeploymentName = "worker"
		cmd.PodName = "default-pod"
	})); !errors.Is(err, ErrForbidden) {
		t.Fatalf("worker command must not attach to default pod by name: %v", err)
	}

	// Explicit UID targeting a "default" pod is denied too: the UID fallback
	// search is scoped to the worker ownership selector and finds nothing.
	if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.DeploymentName = "worker"
		cmd.PodName = "uid-default-pod"
	})); !errors.Is(err, ErrNotFound) {
		t.Fatalf("worker command must not resolve default pod by UID: %v", err)
	}

	// The symmetric direction: a default command never attaches to the worker pod.
	if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.PodName = "worker-pod"
	})); !errors.Is(err, ErrForbidden) {
		t.Fatalf("default command must not attach to worker pod: %v", err)
	}
	// And an explicit worker target with the right name is accepted.
	_, podName, _, err = manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.DeploymentName = "worker"
		cmd.PodName = "worker-pod"
	}))
	if err != nil || podName != "worker-pod" {
		t.Fatalf("expected worker-pod attach, got pod=%s err=%v", podName, err)
	}
}

// TestResolveTargetPodDeniesUnstampedPod proves strict yumme.dev/deployment
// enforcement: a pod carrying correct workspace/application/managed-by labels
// but no deployment label is denied even for the normalized default command.
func TestResolveTargetPodDeniesUnstampedPod(t *testing.T) {
	manager, _ := newTestManager(t, newDeploymentClientset(), nil, nil)
	if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.PodName = "unstamped"
	})); !errors.Is(err, ErrForbidden) {
		t.Fatalf("pod without yumme.dev/deployment must be denied: %v", err)
	}
	// Automatic selection skips the unstamped pod entirely and still finds the
	// stamped default pod.
	_, podName, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", nil))
	if err != nil || podName != "default-pod" {
		t.Fatalf("expected default-pod selection, got pod=%s err=%v", podName, err)
	}
}

// TestResolveTargetPodRejectsInvalidDeploymentName proves malformed deployment
// slugs never reach the cluster.
func TestResolveTargetPodRejectsInvalidDeploymentName(t *testing.T) {
	manager, _ := newTestManager(t, newDeploymentClientset(), nil, nil)
	for _, bad := range []string{"../bad", "UPPER", "a--b", "a_b", "-lead", "trail-"} {
		if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
			cmd.DeploymentName = bad
		})); !errors.Is(err, ErrForbidden) {
			t.Fatalf("deployment name %q: expected ErrForbidden, got %v", bad, err)
		}
	}
	// An empty deployment name stays valid: it normalizes to the default slot.
	if _, _, _, err := manager.resolveTargetPod(context.Background(), openCommand("t", func(cmd *platformv1.WorkerExecCommand) {
		cmd.DeploymentName = ""
		cmd.PodName = "default-pod"
	})); err != nil {
		t.Fatalf("empty deployment name must resolve to default: %v", err)
	}
}

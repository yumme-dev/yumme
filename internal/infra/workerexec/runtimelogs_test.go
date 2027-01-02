package workerexec

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func ownedRuntimePod(ns, name, uid, ws, app, slot, release string, phase corev1.PodPhase, ready bool, created time.Time, restarts int32) *corev1.Pod {
	var conditions []corev1.PodCondition
	if ready {
		conditions = append(conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}
	started := metav1.NewTime(created)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			UID:               types.UID(uid),
			CreationTimestamp: started,
			Labels: map[string]string{
				kube.LabelManaged:     "worker",
				kube.LabelWorkspace:   ws,
				kube.LabelApplication: app,
				kube.LabelDeployment:  slot,
				kube.LabelRelease:     release,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "registry.example/app:v1"}},
		},
		Status: corev1.PodStatus{
			Phase:      phase,
			StartTime:  &started,
			Conditions: conditions,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", RestartCount: restarts},
			},
		},
	}
}

func TestReadRuntimeLogsRejectsSystemNamespacesAndInvalidArgs(t *testing.T) {
	client := fake.NewClientset()
	for _, ns := range []string{"", "yumme-system", "kube-system", "kube-public", "kube-node-lease", "default", "INVALID/NS"} {
		resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-ns",
			Namespace:      ns,
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
		})
		if resp.ErrorCode != "FORBIDDEN" {
			t.Fatalf("namespace %q should return FORBIDDEN, got %+v", ns, resp)
		}
	}

	if resp := ReadRuntimeLogs(context.Background(), nil, &platformv1.WorkerRuntimeLogRequest{RequestId: "r"}); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil client should return FORBIDDEN: %+v", resp)
	}
	if resp := ReadRuntimeLogs(context.Background(), client, nil); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil req should return FORBIDDEN: %+v", resp)
	}

	badRequests := []*platformv1.WorkerRuntimeLogRequest{
		{RequestId: "1", Namespace: "prod-team", WorkspaceId: "", ApplicationId: "app-1", DeploymentSlot: "default"},
		{RequestId: "2", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "", DeploymentSlot: "default"},
		{RequestId: "3", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "INVALID_SLOT"},
		{RequestId: "4", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", Container: "bad/name"},
		{RequestId: "5", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "a/b"},
		{RequestId: "6", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: strings.Repeat("a", 254)},
		{RequestId: "7", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "bad\nname"},
	}
	for _, req := range badRequests {
		resp := ReadRuntimeLogs(context.Background(), client, req)
		if resp.ErrorCode != "FORBIDDEN" {
			t.Fatalf("req %s should return FORBIDDEN, got %+v", req.RequestId, resp)
		}
	}

	invalidArgs := []*platformv1.WorkerRuntimeLogRequest{
		{RequestId: "s1", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", SinceSeconds: -1},
		{RequestId: "s2", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", SinceTime: "not-rfc3339"},
		{RequestId: "s3", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", SinceSeconds: 30, SinceTime: "2026-12-25T10:00:00Z"},
	}
	for _, req := range invalidArgs {
		resp := ReadRuntimeLogs(context.Background(), client, req)
		if resp.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("req %s should return INVALID_ARGUMENT, got %+v", req.RequestId, resp)
		}
	}
}

func TestReadRuntimeLogsOwnershipIsolationAndSortingAndSelection(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	delTime := metav1.NewTime(base.Add(5 * time.Minute))

	terminatingPod := ownedRuntimePod("prod-team", "app-term", "uid-term", "ws-1", "app-1", "default", "rel-0", corev1.PodRunning, true, base.Add(4*time.Minute), 0)
	terminatingPod.DeletionTimestamp = &delTime
	runningOlder := ownedRuntimePod("prod-team", "app-run-old", "uid-run-old", "ws-1", "app-1", "default", "rel-1", corev1.PodRunning, false, base.Add(1*time.Minute), 1)
	readyOlder := ownedRuntimePod("prod-team", "app-ready-old", "uid-ready-old", "ws-1", "app-1", "default", "rel-1", corev1.PodRunning, true, base.Add(2*time.Minute), 2)
	readyNewer := ownedRuntimePod("prod-team", "app-ready-new", "uid-ready-new", "ws-1", "app-1", "default", "rel-2", corev1.PodRunning, true, base.Add(3*time.Minute), 0)
	pendingPod := ownedRuntimePod("prod-team", "app-pending", "uid-pending", "ws-1", "app-1", "default", "rel-2", corev1.PodPending, false, base.Add(3*time.Minute), 0)
	pendingPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "app",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}

	otherSlotPod := ownedRuntimePod("prod-team", "app-worker", "uid-worker", "ws-1", "app-1", "worker", "rel-w", corev1.PodRunning, true, base.Add(10*time.Minute), 0)
	otherAppPod := ownedRuntimePod("prod-team", "other-app", "uid-other-app", "ws-1", "app-2", "default", "rel-x", corev1.PodRunning, true, base.Add(10*time.Minute), 0)
	otherWsPod := ownedRuntimePod("prod-team", "other-ws", "uid-other-ws", "ws-2", "app-1", "default", "rel-y", corev1.PodRunning, true, base.Add(10*time.Minute), 0)
	unmanagedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unmanaged",
			Namespace: "prod-team",
			UID:       "uid-unmanaged",
			Labels:    map[string]string{kube.LabelWorkspace: "ws-1", kube.LabelApplication: "app-1", kube.LabelDeployment: "default"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	}

	client := fake.NewClientset(terminatingPod, runningOlder, readyOlder, readyNewer, pendingPod, otherSlotPod, otherAppPod, otherWsPod, unmanagedPod)
	var lastOpts *corev1.PodLogOptions
	client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() == "log" {
			if ga, ok := action.(ktesting.GenericAction); ok {
				lastOpts, _ = ga.GetValue().(*corev1.PodLogOptions)
			}
			return true, &kruntime.Unknown{Raw: []byte("fake runtime logs")}, nil
		}
		return false, nil, nil
	})

	// Default selection picks ready newest owned pod and lists only the 5 owned pods sorted properly.
	resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-default",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" || resp.RequestId != "req-default" {
		t.Fatalf("unexpected error: %+v", resp)
	}
	if resp.PodName != "app-ready-new" || resp.PodUid != "uid-ready-new" || resp.Container != "app" || resp.ReleaseId != "rel-2" {
		t.Fatalf("unexpected selected pod metadata: %+v", resp)
	}
	if string(resp.Content) != "fake runtime logs" {
		t.Fatalf("unexpected log content: %q", resp.Content)
	}
	if lastOpts == nil || lastOpts.Container != "app" || lastOpts.TailLines == nil || *lastOpts.TailLines != workerprotocol.RuntimeLogDefaultTailLines {
		t.Fatalf("unexpected default PodLogOptions: %+v", lastOpts)
	}
	wantOrder := []string{"app-ready-new", "app-ready-old", "app-run-old", "app-pending", "app-term"}
	if len(resp.Pods) != len(wantOrder) {
		t.Fatalf("expected %d owned pods, got %d: %+v", len(wantOrder), len(resp.Pods), resp.Pods)
	}
	for i, want := range wantOrder {
		if resp.Pods[i].Name != want {
			t.Fatalf("pod[%d] = %q, want %q", i, resp.Pods[i].Name, want)
		}
	}
	if resp.Pods[3].Phase != "CrashLoopBackOff" {
		t.Fatalf("expected waiting reason surfaced as phase, got %q", resp.Pods[3].Phase)
	}

	// Selection by UID works strictly inside owned pods.
	byUID := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-uid",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
		PodName:        "uid-ready-old",
	})
	if byUID.ErrorCode != "" || byUID.PodName != "app-ready-old" || byUID.PodUid != "uid-ready-old" || string(byUID.Content) != "fake runtime logs" {
		t.Fatalf("select by UID failed: %+v", byUID)
	}

	// Selecting a foreign pod (different slot/app/ws) returns NOT_FOUND WITH resp.Pods populated.
	for _, foreign := range []string{"app-worker", "other-app", "other-ws", "unmanaged", "uid-worker"} {
		resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-foreign",
			Namespace:      "prod-team",
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
			PodName:        foreign,
		})
		if resp.ErrorCode != "NOT_FOUND" {
			t.Fatalf("foreign pod %q should return NOT_FOUND, got %+v", foreign, resp)
		}
		if len(resp.Pods) != len(wantOrder) {
			t.Fatalf("foreign pod response should still populate owned pods list: %+v", resp.Pods)
		}
	}
}

func TestReadRuntimeLogsEmptyPods(t *testing.T) {
	client := fake.NewClientset()
	resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-empty",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" || len(resp.Content) != 0 || len(resp.Pods) != 0 {
		t.Fatalf("empty deployment with no pod_name should return empty success: %+v", resp)
	}

	respNamed := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-empty-named",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
		PodName:        "missing-pod",
	})
	if respNamed.ErrorCode != "NOT_FOUND" {
		t.Fatalf("empty deployment with explicit pod_name should return NOT_FOUND: %+v", respNamed)
	}
}

func TestReadRuntimeLogsTruncationUTF8TrimAndLimit(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	var objs []kruntime.Object
	for i := 0; i < workerprotocol.RuntimePodLimit+5; i++ {
		objs = append(objs, ownedRuntimePod("prod-team", fmt.Sprintf("pod-%02d", i), fmt.Sprintf("uid-%02d", i), "ws-1", "app-1", "default", "rel-1", corev1.PodRunning, true, base, 0))
	}
	client := fake.NewClientset(objs...)

	// Place a 3-byte UTF-8 rune ("中") straddling the RuntimeLogMaxBytes boundary.
	payload := append(bytes.Repeat([]byte("a"), workerprotocol.RuntimeLogMaxBytes-1), []byte("中tail")...)
	client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() == "log" {
			return true, &kruntime.Unknown{Raw: payload}, nil
		}
		return false, nil, nil
	})

	resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-trunc",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" {
		t.Fatalf("unexpected error: %+v", resp)
	}
	if len(resp.Pods) != workerprotocol.RuntimePodLimit {
		t.Fatalf("expected pods capped at %d, got %d", workerprotocol.RuntimePodLimit, len(resp.Pods))
	}
	if !resp.Truncated {
		t.Fatal("expected Truncated=true")
	}
	if len(resp.Content) != workerprotocol.RuntimeLogMaxBytes-1 {
		t.Fatalf("expected incomplete trailing UTF-8 rune trimmed to %d bytes, got %d", workerprotocol.RuntimeLogMaxBytes-1, len(resp.Content))
	}
	if !utf8.Valid(resp.Content) {
		t.Fatal("truncated content must be valid UTF-8")
	}
}

func TestReadRuntimeLogsPreviousStartingAndOptions(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	pod := ownedRuntimePod("prod-team", "app-1", "uid-1", "ws-1", "app-1", "default", "rel-1", corev1.PodRunning, true, base, 1)

	t.Run("bad request with previous returns NOT_FOUND", func(t *testing.T) {
		client := fake.NewClientset(pod)
		client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
			if action.GetSubresource() == "log" {
				return true, nil, apierrors.NewBadRequest("previous terminated container app in pod app-1 not found")
			}
			return false, nil, nil
		})
		resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-prev",
			Namespace:      "prod-team",
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
			Previous:       true,
		})
		if resp.ErrorCode != "NOT_FOUND" || len(resp.Pods) != 1 || resp.PodName != "app-1" {
			t.Fatalf("previous bad request should return NOT_FOUND with pod metadata: %+v", resp)
		}
	})

	t.Run("bad request without previous returns empty success", func(t *testing.T) {
		client := fake.NewClientset(pod)
		client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
			if action.GetSubresource() == "log" {
				return true, nil, apierrors.NewBadRequest("container app in pod app-1 is waiting to start: ContainerCreating")
			}
			return false, nil, nil
		})
		resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-starting",
			Namespace:      "prod-team",
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
		})
		if resp.ErrorCode != "" || len(resp.Content) != 0 || resp.PodName != "app-1" || len(resp.Pods) != 1 {
			t.Fatalf("starting container should return empty success: %+v", resp)
		}
	})

	t.Run("forbidden list returns FORBIDDEN", func(t *testing.T) {
		client := fake.NewClientset()
		client.PrependReactor("list", "pods", func(ktesting.Action) (bool, kruntime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("denied"))
		})
		resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-forbid",
			Namespace:      "prod-team",
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
		})
		if resp.ErrorCode != "FORBIDDEN" {
			t.Fatalf("forbidden list should return FORBIDDEN: %+v", resp)
		}
	})

	t.Run("tail clamping and since_time accepted", func(t *testing.T) {
		client := fake.NewClientset(pod)
		var captured *corev1.PodLogOptions
		client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
			if action.GetSubresource() == "log" {
				if ga, ok := action.(ktesting.GenericAction); ok {
					captured, _ = ga.GetValue().(*corev1.PodLogOptions)
				}
				return true, &kruntime.Unknown{Raw: []byte("ok\n")}, nil
			}
			return false, nil, nil
		})
		executor, _, _, _ := newExecutorFixture(t)
		executor.options.Client = client
		resp := executor.ReadRuntimeLogs(context.Background(), &platformv1.WorkerRuntimeLogRequest{
			RequestId:      "req-exec",
			Namespace:      "prod-team",
			WorkspaceId:    "ws-1",
			ApplicationId:  "app-1",
			DeploymentSlot: "default",
			TailLines:      workerprotocol.RuntimeLogMaxTailLines + 500,
			SinceTime:      "2026-12-25T10:00:00.123Z",
			Timestamps:     true,
		})
		if resp.ErrorCode != "" || string(resp.Content) != "ok\n" || resp.RequestId != "req-exec" {
			t.Fatalf("executor ReadRuntimeLogs failed: %+v", resp)
		}
		if captured == nil || captured.TailLines == nil || *captured.TailLines != workerprotocol.RuntimeLogMaxTailLines || captured.SinceTime == nil || !captured.Timestamps || captured.LimitBytes == nil || *captured.LimitBytes != workerprotocol.RuntimeLogMaxBytes+1 {
			t.Fatalf("unexpected PodLogOptions: %+v", captured)
		}
	})
}

func TestReadRuntimeLogsPreDeployHookJobFilter(t *testing.T) {
	isController := true
	notController := false
	client := fake.NewClientset()
	appPod := newOwnedPod("pod-app", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		pod.Labels[kube.LabelWorkloadRole] = kube.WorkloadRoleApp
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	})
	hookPod := newOwnedPod("pod-hook", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		pod.Labels[kube.LabelWorkloadRole] = kube.WorkloadRoleHook
		pod.Labels[kube.LabelOperation] = "9020"
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "batch/v1",
			Kind:       "Job",
			Name:       "yh-abc",
			UID:        "job-uid-1",
			Controller: &isController,
		}}
		pod.Status.Phase = corev1.PodSucceeded
	})
	nonControllerHookPod := newOwnedPod("pod-hook-nonctl", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		pod.Labels[kube.LabelWorkloadRole] = kube.WorkloadRoleHook
		pod.Labels[kube.LabelOperation] = "9021"
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "batch/v1",
			Kind:       "Job",
			Name:       "yh-nonctl",
			UID:        "job-uid-nonctl",
			Controller: &notController,
		}}
		pod.Status.Phase = corev1.PodSucceeded
	})
	labelOnlyHookPod := newOwnedPod("pod-hook-labelonly", "ws-1", "app-1", "default", func(pod *corev1.Pod) {
		pod.Labels[kube.LabelWorkloadRole] = kube.WorkloadRoleHook
		pod.Labels[kube.LabelOperation] = "9022"
		pod.Labels["batch.kubernetes.io/job-name"] = "yh-labelonly"
		pod.Status.Phase = corev1.PodSucceeded
	})
	createPodOrFail(t, client, appPod)
	createPodOrFail(t, client, hookPod)
	createPodOrFail(t, client, nonControllerHookPod)
	createPodOrFail(t, client, labelOnlyHookPod)

	// Matching controller-owned hook job selects only the hook pod and stamps ownership proof.
	resp := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-hook",
		Namespace:      testPodNamespace,
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
		HookJobName:    "yh-abc",
		HookJobUid:     "job-uid-1",
		OperationId:    "9020",
	})
	if resp.ErrorCode != "" || resp.PodName != "pod-hook" || resp.VerifiedOperationId != 9020 || resp.VerifiedHookJobUid != "job-uid-1" {
		t.Fatalf("expected verified hook pod match, got %+v", resp)
	}

	// Non-controller OwnerReference is rejected without app pod fallback.
	if r := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId: "req-nonctl", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1",
		DeploymentSlot: "default", HookJobName: "yh-nonctl", HookJobUid: "job-uid-nonctl", OperationId: "9021",
	}); r.ErrorCode != "NOT_FOUND" || r.VerifiedOperationId != 0 || r.VerifiedHookJobUid != "" {
		t.Fatalf("non-controller owner ref must fail closed, got %+v", r)
	}

	// Label-only pod without controller OwnerReference is rejected.
	if r := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
		RequestId: "req-labelonly", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1",
		DeploymentSlot: "default", HookJobName: "yh-labelonly", HookJobUid: "any-uid", OperationId: "9022",
	}); r.ErrorCode != "NOT_FOUND" || r.VerifiedOperationId != 0 {
		t.Fatalf("label-only hook pod must fail closed, got %+v", r)
	}

	// Wrong UID or wrong operation ID returns NOT_FOUND and never falls back to appPod.
	for _, tc := range []struct{ uid, op string }{
		{"wrong-uid", "9020"},
		{"job-uid-1", "9999"},
	} {
		miss := ReadRuntimeLogs(context.Background(), client, &platformv1.WorkerRuntimeLogRequest{
			RequestId: "req-hook-miss", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1",
			DeploymentSlot: "default", HookJobName: "yh-abc", HookJobUid: tc.uid, OperationId: tc.op,
		})
		if miss.ErrorCode != "NOT_FOUND" || miss.PodName != "" || miss.VerifiedOperationId != 0 || miss.VerifiedHookJobUid != "" {
			t.Fatalf("expected NOT_FOUND without proof for (%s,%s), got %+v", tc.uid, tc.op, miss)
		}
	}

	// Partial hook fields or non-numeric operation ID are rejected as INVALID_ARGUMENT.
	for _, req := range []*platformv1.WorkerRuntimeLogRequest{
		{RequestId: "p1", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", HookJobName: "yh-abc"},
		{RequestId: "p2", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", HookJobUid: "job-uid-1"},
		{RequestId: "p3", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", OperationId: "9020"},
		{RequestId: "p4", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", HookJobName: "yh-abc", HookJobUid: "job-uid-1", OperationId: "not-a-number"},
		{RequestId: "p5", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", HookJobName: "INVALID/NAME", HookJobUid: "job-uid-1", OperationId: "9020"},
	} {
		if r := ReadRuntimeLogs(context.Background(), client, req); r.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("partial/invalid hook request %+v got %+v, want INVALID_ARGUMENT", req, r)
		}
	}

	// Reverse isolation: normal runtime log queries exclude pre-deploy hook pods even when only hook pods remain.
	hookOnly := fake.NewClientset()
	createPodOrFail(t, hookOnly, hookPod)
	normalResp := ReadRuntimeLogs(context.Background(), hookOnly, &platformv1.WorkerRuntimeLogRequest{
		RequestId: "req-normal-hookonly", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if len(normalResp.Pods) != 0 || normalResp.PodName != "" {
		t.Fatalf("normal runtime log query must exclude hook pods, got %+v", normalResp)
	}
}

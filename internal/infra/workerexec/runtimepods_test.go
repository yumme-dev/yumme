// Pod-level runtime observation tests: fake clientset only (no real k3s /
// control plane). Verifies ownership isolation, namespace and input
// validation, node zone lookup with legacy label fallback, EndpointSlice
// serving traffic, truthful cached metrics, status diagnostics, UTF-8
// truncation, event filtering/sorting/truncation, UID-preconditioned restart,
// and the absence of pod spec secret leaks (env, command, args, volumes).
package workerexec

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const (
	testPodNamespace   = "prod-team"
	testDeploymentName = "app1-default"
)

// newOwnedPod builds a healthy managed runtime pod with the exact ownership
// labels stamped by kube.labelsForDeployment; mutate adjusts per scenario.
func newOwnedPod(name, workspace, application, slot string, mutate func(*corev1.Pod)) *corev1.Pod {
	creation := metav1.NewTime(time.Now().UTC().Add(-time.Hour))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         testPodNamespace,
			UID:               types.UID("uid-" + name),
			CreationTimestamp: creation,
			Labels: map[string]string{
				kube.LabelManaged:     "worker",
				kube.LabelWorkspace:   workspace,
				kube.LabelApplication: application,
				kube.LabelDeployment:  slot,
				kube.LabelGeneration:  "3",
				kube.LabelRelease:     "rel-1",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "app", Image: "registry.example/app:v1"},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, RestartCount: 1, ImageID: "containerd://sha256:abc", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	if mutate != nil {
		mutate(pod)
	}
	return pod
}

func createPodOrFail(t *testing.T, client *fake.Clientset, pod *corev1.Pod) {
	t.Helper()
	if _, err := client.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// stubMetricsSource records Collect calls and returns its samples
// immediately; call counting proves CachedSnapshot never triggers a scrape.
type stubMetricsSource struct {
	mu      sync.Mutex
	calls   int
	samples []kube.MetricSample
}

func (s *stubMetricsSource) Collect(context.Context) ([]kube.MetricSample, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.samples, nil
}

func (s *stubMetricsSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestAllowedRuntimePodNamespace(t *testing.T) {
	for _, namespace := range []string{"kube-system", "yumme-system", "build-alpha", "default", "kube-public"} {
		if allowedRuntimePodNamespace(namespace) {
			t.Fatalf("namespace %q must be rejected", namespace)
		}
	}
	for _, namespace := range []string{"prod-team", "prod-team-2"} {
		if !allowedRuntimePodNamespace(namespace) {
			t.Fatalf("namespace %q must be allowed", namespace)
		}
	}
}

func TestListRuntimePodsOwnershipIsolation(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-ws1", "ws-1", "app-1", "default", nil))
	createPodOrFail(t, client, newOwnedPod("pod-ws2", "ws-2", "app-1", "default", nil))
	// Same workspace, different application: must never cross.
	createPodOrFail(t, client, newOwnedPod("pod-app2", "ws-1", "app-2", "default", nil))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		RequestId:      "req-1",
		Namespace:      testPodNamespace,
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" || len(resp.Pods) != 1 {
		t.Fatalf("expected exactly the owning pod, got code=%q pods=%+v", resp.ErrorCode, resp.Pods)
	}
	if resp.Pods[0].Name != "pod-ws1" || resp.Pods[0].Uid != "uid-pod-ws1" {
		t.Fatalf("unexpected pod: %+v", resp.Pods[0])
	}
	if resp.Pods[0].Generation != "3" || resp.Pods[0].ReleaseId != "rel-1" || !resp.Pods[0].Ready {
		t.Fatalf("unexpected pod projection: %+v", resp.Pods[0])
	}
	if resp.Pods[0].CreatedAt == "" {
		t.Fatalf("CreatedAt must be populated for non-zero creation timestamp")
	}
}

func TestListRuntimePodsForbiddenInputs(t *testing.T) {
	client := fake.NewClientset()
	base := &platformv1.WorkerRuntimePodsRequest{
		RequestId:      "req-1",
		Namespace:      testPodNamespace,
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	}
	for name, mutate := range map[string]func(*platformv1.WorkerRuntimePodsRequest){
		"system namespace":  func(r *platformv1.WorkerRuntimePodsRequest) { r.Namespace = "kube-system" },
		"build namespace":   func(r *platformv1.WorkerRuntimePodsRequest) { r.Namespace = "build-alpha" },
		"invalid namespace": func(r *platformv1.WorkerRuntimePodsRequest) { r.Namespace = "../escape" },
		"empty workspace":   func(r *platformv1.WorkerRuntimePodsRequest) { r.WorkspaceId = "" },
		"empty application": func(r *platformv1.WorkerRuntimePodsRequest) { r.ApplicationId = "" },
		"empty slot":        func(r *platformv1.WorkerRuntimePodsRequest) { r.DeploymentSlot = "" },
	} {
		request := &platformv1.WorkerRuntimePodsRequest{RequestId: "req-1", Namespace: base.Namespace, WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot}
		mutate(request)
		resp := ListRuntimePods(context.Background(), client, nil, request)
		if resp.ErrorCode != "FORBIDDEN" {
			t.Fatalf("%s: expected FORBIDDEN, got %q", name, resp.ErrorCode)
		}
	}
	if resp := ListRuntimePods(context.Background(), nil, nil, base); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil client must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	if resp := ListRuntimePods(context.Background(), client, nil, nil); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil request must be FORBIDDEN, got %q", resp.ErrorCode)
	}
}

func TestListRuntimePodsNodeZoneLookup(t *testing.T) {
	client := fake.NewClientset()
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"topology.kubernetes.io/zone": "cn-east-1a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-legacy", Labels: map[string]string{"failure-domain.beta.kubernetes.io/zone": "cn-east-1b"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-blank"}},
	}
	for i := range nodes {
		if _, err := client.CoreV1().Nodes().Create(context.Background(), &nodes[i], metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	createPodOrFail(t, client, newOwnedPod("pod-a", "ws-1", "app-1", "default", nil))
	createPodOrFail(t, client, newOwnedPod("pod-legacy", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-legacy"
		p.UID = "uid-pod-legacy"
		p.Spec.NodeName = "node-legacy"
	}))
	createPodOrFail(t, client, newOwnedPod("pod-blank", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-blank"
		p.UID = "uid-pod-blank"
		p.Spec.NodeName = "node-blank"
	}))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" {
		t.Fatalf("unexpected error %q", resp.ErrorCode)
	}
	zones := map[string]string{}
	for _, pod := range resp.Pods {
		zones[pod.Name] = pod.Zone
		if pod.NodeName == "" {
			t.Fatalf("NodeName must be projected: %+v", pod)
		}
	}
	if zones["pod-a"] != "cn-east-1a" {
		t.Fatalf("modern zone label expected, got %q", zones["pod-a"])
	}
	if zones["pod-legacy"] != "cn-east-1b" {
		t.Fatalf("legacy zone label fallback expected, got %q", zones["pod-legacy"])
	}
	if zones["pod-blank"] != "" {
		t.Fatalf("zoneless node must yield empty zone, got %q", zones["pod-blank"])
	}
}

func TestListRuntimePodsServingTraffic(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-serving", "ws-1", "app-1", "default", nil))
	createPodOrFail(t, client, newOwnedPod("pod-draining", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-draining"
		p.UID = "uid-pod-draining"
	}))
	readyTrue, readyFalse, terminatingTrue := true, false, true
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "slice-1",
			Namespace: testPodNamespace,
			Labels:    map[string]string{discoveryv1.LabelServiceName: testDeploymentName},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{
			{Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "pod-serving", UID: "uid-pod-serving"}, Addresses: []string{"10.1.2.3"}},
			// Terminating endpoints no longer receive traffic.
			{Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue, Terminating: &terminatingTrue}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "pod-draining", UID: "uid-pod-draining"}, Addresses: []string{"10.1.2.4"}},
			// Not-ready endpoints never receive traffic.
			{Conditions: discoveryv1.EndpointConditions{Ready: &readyFalse}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "pod-unready", UID: "uid-pod-unready"}, Addresses: []string{"10.1.2.5"}},
			// Non-pod target refs are ignored.
			{Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}, TargetRef: &corev1.ObjectReference{Kind: "Node", Name: "node-a"}, Addresses: []string{"10.1.2.6"}},
		},
	}
	if _, err := client.DiscoveryV1().EndpointSlices(testPodNamespace).Create(context.Background(), slice, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, DeploymentName: testDeploymentName, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" || len(resp.Pods) != 2 {
		t.Fatalf("unexpected resp code=%q pods=%d", resp.ErrorCode, len(resp.Pods))
	}
	for _, pod := range resp.Pods {
		want := pod.Name == "pod-serving"
		if pod.ServingTraffic != want {
			t.Fatalf("pod %s ServingTraffic=%v want %v", pod.Name, pod.ServingTraffic, want)
		}
	}
	// Without DeploymentName the lookup is skipped entirely.
	resp = ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	for _, pod := range resp.Pods {
		if pod.ServingTraffic {
			t.Fatalf("ServingTraffic must be false without DeploymentName: %+v", pod)
		}
	}
}

func TestMetricsHubCachedSnapshot(t *testing.T) {
	source := &stubMetricsSource{}
	hub := newMetricsHub(source, time.Minute)
	if snapshot, observedAt := hub.CachedSnapshot(); snapshot != nil || !observedAt.IsZero() {
		t.Fatalf("unprimed hub must yield nil/zero, got %+v %v", snapshot, observedAt)
	}
	// CachedSnapshot must not trigger a scrape even on a primed-but-empty hub.
	hub.CachedSnapshot()
	if source.callCount() != 0 {
		t.Fatalf("CachedSnapshot must not scrape, calls=%d", source.callCount())
	}

	observed := time.Now().UTC().Add(-30 * time.Second)
	source.samples = []kube.MetricSample{
		{PodUID: "uid-pod-a", CollectedAt: observed, CPUCores: floatPtr(0.25), MemoryWorkingSetBytes: int64Ptr(2 * 1024 * 1024)},
	}
	// Prime through the public Latest path (exactly one Collect call), then
	// verify CachedSnapshot serves the same data without further scrapes.
	if _, _, _, err := hub.Latest(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, observedAt := hub.CachedSnapshot()
	if len(snapshot) != 1 || observedAt.IsZero() || source.callCount() != 1 {
		t.Fatalf("unexpected cache state len=%d calls=%d", len(snapshot), source.callCount())
	}
	if _, ok := snapshot["uid-pod-a"]; !ok {
		t.Fatalf("cached sample missing")
	}
	var nilHub *metricsHub
	if snapshot, observedAt := nilHub.CachedSnapshot(); snapshot != nil || !observedAt.IsZero() {
		t.Fatalf("nil hub must yield nil/zero, got %+v %v", snapshot, observedAt)
	}
}

func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64     { return &v }

func TestListRuntimePodsMetricsTruthful(t *testing.T) {
	collected := time.Now().UTC().Add(-10 * time.Second)
	source := &stubMetricsSource{}
	source.samples = []kube.MetricSample{
		{PodUID: "uid-pod-a", CollectedAt: collected, CPUCores: floatPtr(0.25), MemoryWorkingSetBytes: int64Ptr(1048576)},
		// Non-finite or negative CPU must not become a usage value; memory still lands.
		{PodUID: "uid-pod-bad", CollectedAt: collected, CPUCores: floatPtr(math.NaN()), MemoryWorkingSetBytes: int64Ptr(2048)},
		{PodUID: "uid-pod-inf", CollectedAt: collected, CPUCores: floatPtr(math.Inf(1))},
		{PodUID: "uid-pod-neg", CollectedAt: collected, CPUCores: floatPtr(-0.5)},
		// No per-sample CollectedAt: fall back to the hub's observedAt.
		{PodUID: "uid-pod-fallback", CPUCores: floatPtr(0.1)},
	}
	hub := newMetricsHub(source, time.Minute)
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-a", "ws-1", "app-1", "default", nil))
	createPodOrFail(t, client, newOwnedPod("pod-bad", "ws-1", "app-1", "default", func(p *corev1.Pod) { p.UID = "uid-pod-bad"; p.Name = "pod-bad" }))
	createPodOrFail(t, client, newOwnedPod("pod-inf", "ws-1", "app-1", "default", func(p *corev1.Pod) { p.UID = "uid-pod-inf"; p.Name = "pod-inf" }))
	createPodOrFail(t, client, newOwnedPod("pod-neg", "ws-1", "app-1", "default", func(p *corev1.Pod) { p.UID = "uid-pod-neg"; p.Name = "pod-neg" }))
	createPodOrFail(t, client, newOwnedPod("pod-fallback", "ws-1", "app-1", "default", func(p *corev1.Pod) { p.UID = "uid-pod-fallback"; p.Name = "pod-fallback" }))
	createPodOrFail(t, client, newOwnedPod("pod-unsampled", "ws-1", "app-1", "default", func(p *corev1.Pod) { p.UID = "uid-pod-unsampled"; p.Name = "pod-unsampled" }))

	// Prime the hub through the public Latest path; every later reader
	// (including ListRuntimePods) must reuse the cache without scraping.
	if _, _, _, err := hub.Latest(context.Background()); err != nil {
		t.Fatal(err)
	}

	resp := ListRuntimePods(context.Background(), client, hub, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if resp.ErrorCode != "" {
		t.Fatalf("unexpected error %q", resp.ErrorCode)
	}
	byName := map[string]*platformv1.RuntimePodInfo{}
	for _, pod := range resp.Pods {
		byName[pod.Name] = pod
	}
	if got := byName["pod-a"]; got == nil || got.CpuUsageMilli == nil || *got.CpuUsageMilli != 250 || got.MemoryWorkingSetBytes == nil || *got.MemoryWorkingSetBytes != 1048576 || got.MetricsCollectedAt == "" {
		t.Fatalf("pod-a metrics projection wrong: %+v", got)
	}
	for _, name := range []string{"pod-bad", "pod-inf", "pod-neg"} {
		if got := byName[name]; got == nil || got.CpuUsageMilli != nil {
			t.Fatalf("%s must omit cpu usage for non-finite/negative samples: %+v", name, got)
		}
	}
	if got := byName["pod-bad"]; got == nil || got.MemoryWorkingSetBytes == nil || *got.MemoryWorkingSetBytes != 2048 {
		t.Fatalf("pod-bad memory must still be reported: %+v", got)
	}
	if got := byName["pod-fallback"]; got == nil || got.CpuUsageMilli == nil || *got.CpuUsageMilli != 100 || got.MetricsCollectedAt == "" {
		t.Fatalf("pod-fallback must use hub observedAt: %+v", got)
	}
	// Truthful omission: no sample means no metrics fields at all.
	if got := byName["pod-unsampled"]; got == nil || got.CpuUsageMilli != nil || got.MemoryWorkingSetBytes != nil || got.MetricsCollectedAt != "" {
		t.Fatalf("unsampled pod must omit metrics entirely: %+v", got)
	}

	// Nil hub (metrics disabled): nothing fabricated.
	resp = ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	for _, pod := range resp.Pods {
		if pod.CpuUsageMilli != nil || pod.MemoryWorkingSetBytes != nil || pod.MetricsCollectedAt != "" {
			t.Fatalf("nil hub must yield no metrics: %+v", pod)
		}
	}
}

func TestListRuntimePodsStatusReasons(t *testing.T) {
	client := fake.NewClientset()
	// Unschedulable: no container status, PodScheduled=False with a reason;
	// StatusReason must carry the precise "Unschedulable" cause (frontend
	// danger badge mapping depends on it), not the generic condition type.
	createPodOrFail(t, client, newOwnedPod("pod-pending", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-pending"
		p.UID = "uid-pod-pending"
		p.Status.Phase = corev1.PodPending
		p.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/1 nodes are available"},
		}
		p.Status.ContainerStatuses = nil
	}))
	// ConditionFalse without a reason falls back to the condition type name.
	createPodOrFail(t, client, newOwnedPod("pod-unready", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-unready"
		p.UID = "uid-pod-unready"
		p.Status.Phase = corev1.PodPending
		p.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.ContainersReady, Status: corev1.ConditionFalse},
		}
		p.Status.ContainerStatuses = nil
	}))
	// Waiting primary container: reason/message come from the container state.
	createPodOrFail(t, client, newOwnedPod("pod-crashloop", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-crashloop"
		p.UID = "uid-pod-crashloop"
		p.Status.Conditions = nil
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "app", Ready: false,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container"}},
		}}
	}))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	byName := map[string]*platformv1.RuntimePodInfo{}
	for _, pod := range resp.Pods {
		byName[pod.Name] = pod
	}
	if got := byName["pod-pending"]; got == nil || got.StatusReason != "Unschedulable" || got.StatusMessage != "0/1 nodes are available" {
		t.Fatalf("unschedulable diagnosis must report condition.Reason: %+v", got)
	}
	if got := byName["pod-unready"]; got == nil || got.StatusReason != "ContainersReady" {
		t.Fatalf("empty condition reason must fall back to condition type: %+v", got)
	}
	if got := byName["pod-crashloop"]; got == nil || got.StatusReason != "CrashLoopBackOff" || got.StatusMessage != "back-off 5m0s restarting failed container" {
		t.Fatalf("crashloop diagnosis wrong: %+v", got)
	}
}

func TestListRuntimePodsUTF8Truncation(t *testing.T) {
	// Build a message that cuts mid-rune at the 512-byte boundary.
	long := strings.Repeat("你", 400) // 1200 bytes of 3-byte runes
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-utf8", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Name = "pod-utf8"
		p.UID = "uid-pod-utf8"
		p.Status.Conditions = nil
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "app", Ready: false,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "Error", Message: long}},
		}}
	}))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	if len(resp.Pods) != 1 {
		t.Fatalf("unexpected pods: %d", len(resp.Pods))
	}
	message := resp.Pods[0].StatusMessage
	if len(message) > workerprotocol.RuntimePodStatusMaxMessageBytes {
		t.Fatalf("message must be truncated to %d bytes, got %d", workerprotocol.RuntimePodStatusMaxMessageBytes, len(message))
	}
	if !isUTF8Valid(message) {
		t.Fatal("truncated message must remain valid UTF-8")
	}
	if !strings.HasPrefix(long, message) {
		t.Fatal("truncated message must be a prefix of the original")
	}
}

func isUTF8Valid(s string) bool {
	for _, r := range s {
		if r == 0xFFFD {
			// replacement rune: only valid input if the source contained it
			return false
		}
	}
	return true
}

func TestListRuntimePodEventsLifecycle(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-events", "ws-1", "app-1", "default", nil))
	other := newOwnedPod("pod-other", "ws-2", "app-2", "default", nil)
	createPodOrFail(t, client, other)

	base := time.Now().UTC().Add(-3 * time.Hour)
	events := []*corev1.Event{
		// Belongs to the pod, oldest, aggregated count 3.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-pulled", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-pod-events"}, Type: "Normal", Reason: "Pulled", Message: strings.Repeat("pull ok ", 200), Count: 3, FirstTimestamp: metav1.NewTime(base), LastTimestamp: metav1.NewTime(base), Source: corev1.EventSource{Component: "kubelet"}},
		// Belongs to the pod, newest warning.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-backoff", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-pod-events"}, Type: "Warning", Reason: "BackOff", Message: "back-off", Count: 0, LastTimestamp: metav1.NewTime(base.Add(2 * time.Hour)), Source: corev1.EventSource{Component: "kubelet"}},
		// Belongs to the pod, middle.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-created", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-pod-events"}, Type: "Normal", Reason: "Created", Message: "created", Count: 1, LastTimestamp: metav1.NewTime(base.Add(time.Hour)), Source: corev1.EventSource{Component: "kubelet"}},
		// Same pod but a container-scoped event: field path preserved.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-container", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-pod-events", FieldPath: "spec.containers{app}"}, Type: "Warning", Reason: "Unhealthy", Message: "readiness probe failed", LastTimestamp: metav1.NewTime(base.Add(2 * time.Hour)), Source: corev1.EventSource{Component: "kubelet"}},
		// Same timestamp as the BackOff warning but Normal: must sort AFTER
		// every Warning in the bucket regardless of reason order.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-aaa", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-pod-events"}, Type: "Normal", Reason: "AAA", Message: "normal tie", LastTimestamp: metav1.NewTime(base.Add(2 * time.Hour)), Source: corev1.EventSource{Component: "kubelet"}},
		// Cross-UID event must be filtered in Go (fake ignores field selectors).
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-other-uid", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-events", UID: "uid-elsewhere"}, Type: "Normal", Reason: "Started", Message: "elsewhere", LastTimestamp: metav1.NewTime(base.Add(3 * time.Hour))},
		// Cross-kind event must be filtered in Go.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-other-kind", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Deployment", Name: "app1-default", UID: "uid-pod-events"}, Type: "Normal", Reason: "ScalingReplicaSet", Message: "deployment", LastTimestamp: metav1.NewTime(base.Add(3 * time.Hour))},
		// Cross-tenant event naming the other pod.
		{ObjectMeta: metav1.ObjectMeta{Name: "ev-other-pod", Namespace: testPodNamespace}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "pod-other", UID: other.UID}, Type: "Normal", Reason: "Started", Message: "other tenant", LastTimestamp: metav1.NewTime(base.Add(3 * time.Hour))},
	}
	for i := range events {
		if _, err := client.CoreV1().Events(testPodNamespace).Create(context.Background(), events[i], metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	resp := ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		RequestId: "req-ev", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "pod-events", Limit: 2,
	})
	if resp.ErrorCode != "" {
		t.Fatalf("unexpected error %q", resp.ErrorCode)
	}
	if resp.PodName != "pod-events" || resp.PodUid != "uid-pod-events" {
		t.Fatalf("unexpected pod identity: %+v", resp)
	}
	if !resp.Truncated || len(resp.Events) != 2 {
		t.Fatalf("expected truncation with 2 events, got %+v", resp)
	}
	// Newest first; the same-timestamp Warning "Unhealthy" ties with BackOff
	// and wins by Reason descending? No: both warnings, Unhealthy > BackOff
	// alphabetically, so BackOff first.
	first, second := resp.Events[0], resp.Events[1]
	if first.Reason != "BackOff" || second.Reason != "Unhealthy" {
		t.Fatalf("unexpected order: %s then %s", first.Reason, second.Reason)
	}
	if first.Count != 1 {
		t.Fatalf("zero count must default to 1, got %d", first.Count)
	}
	if first.SourceComponent != "kubelet" || second.InvolvedFieldPath != "spec.containers{app}" {
		t.Fatalf("unexpected event projection: %+v %+v", first, second)
	}
	if len(first.Message) > workerprotocol.RuntimePodEventMaxMessageBytes {
		t.Fatalf("event message must be truncated, got %d bytes", len(first.Message))
	}
	if first.LastTimestamp == "" || second.FirstTimestamp != "" {
		t.Fatalf("unexpected timestamps: %+v %+v", first, second)
	}

	// No limit: default 50, everything for this pod, newest first.
	resp = ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "pod-events",
	})
	if resp.Truncated || len(resp.Events) != 5 {
		t.Fatalf("expected all 5 owned events untruncated, got %d", len(resp.Events))
	}
	if resp.Events[0].Reason != "BackOff" || resp.Events[4].Reason != "Pulled" {
		t.Fatalf("newest-first order violated: %+v", resp.Events)
	}
	// Same bucket: both Warnings first (BackOff, Unhealthy), then the Normal
	// event despite its alphabetically-first reason.
	if resp.Events[0].Type != "Warning" || resp.Events[1].Type != "Warning" || resp.Events[2].Type != "Normal" {
		t.Fatalf("warning-before-normal tie-break violated: %+v", resp.Events[:3])
	}
	if resp.Events[3].Reason != "Created" {
		t.Fatalf("middle event out of order: %+v", resp.Events)
	}
	// Same bucket: both Warnings first (BackOff, Unhealthy), then the Normal
	// event despite its alphabetically-first reason.
	if resp.Events[0].Type != "Warning" || resp.Events[1].Type != "Warning" || resp.Events[2].Type != "Normal" {
		t.Fatalf("warning-before-normal tie-break violated: %+v", resp.Events[:3])
	}
	if resp.Events[4].Count != 3 || resp.Events[4].FirstTimestamp == "" || resp.Events[4].Message == "" || len(resp.Events[4].Message) > workerprotocol.RuntimePodEventMaxMessageBytes {
		t.Fatalf("aggregated event projection wrong: %+v", resp.Events[4])
	}
}

func TestListRuntimePodEventsDenials(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-events", "ws-1", "app-1", "default", nil))

	// Cross-app read of an owned pod: ownership mismatch is FORBIDDEN.
	resp := ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-2", ApplicationId: "app-2", DeploymentSlot: "default", PodName: "pod-events",
	})
	if resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("cross-app read must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	// Unknown pod is NOT_FOUND.
	resp = ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "pod-missing",
	})
	if resp.ErrorCode != "NOT_FOUND" {
		t.Fatalf("missing pod must be NOT_FOUND, got %q", resp.ErrorCode)
	}
	// Bad pod name is INVALID_ARGUMENT.
	resp = ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "../escape",
	})
	if resp.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("bad pod name must be INVALID_ARGUMENT, got %q", resp.ErrorCode)
	}
	// Forbidden system namespace.
	resp = ListRuntimePodEvents(context.Background(), client, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-system", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "pod-events",
	})
	if resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("system namespace must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	if resp := ListRuntimePodEvents(context.Background(), nil, nil); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil request must be FORBIDDEN, got %q", resp.ErrorCode)
	}
}

func TestRestartRuntimePodLifecycle(t *testing.T) {
	client := fake.NewClientset()
	pod := newOwnedPod("pod-restart", "ws-1", "app-1", "default", nil)
	createPodOrFail(t, client, pod)

	// Capture the delete options to prove the UID precondition travels with
	// the request (fake tracker ignores preconditions, so assert on the wire).
	var capturedUID string
	client.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if deleteAction, ok := action.(ktesting.DeleteAction); ok {
			if pre := deleteAction.GetDeleteOptions().Preconditions; pre != nil && pre.UID != nil {
				capturedUID = string(*pre.UID)
			}
		}
		return false, nil, nil
	})

	resp := RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{
		RequestId: "req-rs", Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
		PodName: "pod-restart", PodUid: "uid-pod-restart",
	})
	if resp.ErrorCode != "" || resp.PodName != "pod-restart" || resp.PodUid != "uid-pod-restart" {
		t.Fatalf("unexpected restart response: %+v", resp)
	}
	if capturedUID != "uid-pod-restart" {
		t.Fatalf("delete must carry UID precondition, got %q", capturedUID)
	}
	if _, err := client.CoreV1().Pods(testPodNamespace).Get(context.Background(), "pod-restart", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("pod must be deleted, got %v", err)
	}
}

func TestRestartRuntimePodDenials(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-restart", "ws-1", "app-1", "default", nil))

	base := &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "pod-restart",
	}

	// Stale UID: CONFLICT before any delete happens.
	resp := RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: base.Namespace, WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot, PodName: base.PodName, PodUid: "uid-stale"})
	if resp.ErrorCode != "CONFLICT" || resp.Message == "" {
		t.Fatalf("stale UID must CONFLICT, got %+v", resp)
	}
	// Cross-tenant ownership mismatch.
	resp = RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: base.Namespace, WorkspaceId: "ws-2", ApplicationId: "app-2", DeploymentSlot: base.DeploymentSlot, PodName: base.PodName})
	if resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("cross-tenant restart must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	// Missing pod.
	resp = RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: base.Namespace, WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot, PodName: "pod-missing"})
	if resp.ErrorCode != "NOT_FOUND" {
		t.Fatalf("missing pod must be NOT_FOUND, got %q", resp.ErrorCode)
	}
	// Bad pod name and oversized UID are INVALID_ARGUMENT.
	resp = RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: base.Namespace, WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot, PodName: "../escape"})
	if resp.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("bad pod name must be INVALID_ARGUMENT, got %q", resp.ErrorCode)
	}
	resp = RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: base.Namespace, WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot, PodName: base.PodName, PodUid: strings.Repeat("u", 129)})
	if resp.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("oversized pod UID must be INVALID_ARGUMENT, got %q", resp.ErrorCode)
	}
	// Forbidden build namespace.
	resp = RestartRuntimePod(context.Background(), client, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "r", Namespace: "build-alpha", WorkspaceId: base.WorkspaceId, ApplicationId: base.ApplicationId, DeploymentSlot: base.DeploymentSlot, PodName: base.PodName})
	if resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("build namespace restart must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	// Nil client/request guards.
	if resp := RestartRuntimePod(context.Background(), nil, base); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil client must be FORBIDDEN, got %q", resp.ErrorCode)
	}
	if resp := RestartRuntimePod(context.Background(), client, nil); resp.ErrorCode != "FORBIDDEN" {
		t.Fatalf("nil request must be FORBIDDEN, got %q", resp.ErrorCode)
	}

	// The pod must still exist after every denied attempt above.
	if _, err := client.CoreV1().Pods(testPodNamespace).Get(context.Background(), "pod-restart", metav1.GetOptions{}); err != nil {
		t.Fatalf("denied restarts must not delete the pod: %v", err)
	}
}

func TestListRuntimePodsNoSecretLeaks(t *testing.T) {
	client := fake.NewClientset()
	createPodOrFail(t, client, newOwnedPod("pod-secret", "ws-1", "app-1", "default", func(p *corev1.Pod) {
		p.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "DATABASE_URL", Value: "SUPERSECRETVALUE"},
			{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "SECRETKEYNAME"}}},
		}
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{Prefix: "SECRETPREFIX"}}
		p.Spec.Containers[0].Command = []string{"/bin/sh", "-c", "RUNCMDPAYLOAD"}
		p.Spec.Containers[0].Args = []string{"--password=ARGSPAYLOAD"}
		p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "creds", MountPath: "/creds"}}
		p.Spec.Volumes = []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "SECRETVOLUMENAME"}}}}
		p.Annotations = map[string]string{"yumme.dev/internal-note": "ANNOTATIONPAYLOAD"}
	}))

	resp := ListRuntimePods(context.Background(), client, nil, &platformv1.WorkerRuntimePodsRequest{
		Namespace: testPodNamespace, WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default",
	})
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(data)
	for _, secret := range []string{"SUPERSECRETVALUE", "SECRETKEYNAME", "SECRETPREFIX", "RUNCMDPAYLOAD", "ARGSPAYLOAD", "SECRETVOLUMENAME", "ANNOTATIONPAYLOAD", "\"env\"", "\"command\"", "\"args\"", "\"volumes\""} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("pod projection leaked %q: %s", secret, encoded)
		}
	}
}

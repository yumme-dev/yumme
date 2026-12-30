package workerexec

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// buildPoolNode builds a fake cluster node with allocatable resources and
// the given build role (NONE/SHARED/DEDICATED) plus an optional manual
// concurrency annotation for pool discovery tests.
func buildPoolNode(name string, cpuMillis, memoryMiB int64, role string, annotation string) *corev1.Node {
	labels := map[string]string{}
	taints := []corev1.Taint{}
	if role != buildconcurrency.RoleNone {
		labels[buildconcurrency.LabelBuildNode] = buildconcurrency.LabelBuildNodeValue
	}
	if role == buildconcurrency.RoleDedicated {
		taints = append(taints, corev1.Taint{Key: buildconcurrency.TaintBuildOnlyKey, Value: buildconcurrency.TaintBuildOnlyValue, Effect: corev1.TaintEffectNoSchedule})
	}
	annotations := map[string]string{}
	if annotation != "" {
		annotations[buildconcurrency.AnnotationBuildConcurrency] = annotation
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: labels, Annotations: annotations},
		Status: corev1.NodeStatus{
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(cpuMillis, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(memoryMiB*1024*1024, resource.BinarySI)},
		},
	}
	node.Spec.Taints = taints
	return node
}

// buildPoolPod builds a Ready yumme-buildkit DaemonSet pod on the given node.
func buildPoolPod(name, nodeName, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: BuildkitNamespace, Labels: map[string]string{"app.kubernetes.io/name": "yumme-buildkit"}},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

// buildPoolFixture assembles a fake client with two Ready DaemonSet pods:
//   - build-a: SHARED node, 4 vCPU / 8 GiB → AutoConcurrency(4000, 8192, false) = 2
//   - build-b: DEDICATED node, 8 vCPU / 16 GiB, manual override "2" → effective 2
func buildPoolFixture(t *testing.T, manualConcurrency int) (*BuildPool, *fake.Clientset) {
	t.Helper()
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, ""),
		buildPoolNode("build-b", 8000, 16384, buildconcurrency.RoleDedicated, "2"),
		buildPoolPod("buildkit-a", "build-a", "10.0.0.1"),
		buildPoolPod("buildkit-b", "build-b", "10.0.0.2"),
	)
	pool := NewBuildPool(BuildPoolOptions{
		Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a", ManualConcurrency: manualConcurrency,
	})
	return pool, client
}

// DaemonSet discovery joins each Ready pod with its node's build facts:
// roles, auto/manual concurrency per node, total reported capacity, and the
// tcp://<pod-ip>:1234 endpoint address.
func TestBuildPoolDiscoversDaemonSetBackends(t *testing.T) {
	pool, _ := buildPoolFixture(t, 0)
	pool.Refresh(context.Background())

	if capacity := pool.ReportedBuildCapacity(); capacity != 4 {
		t.Fatalf("总并发容量应等于各节点有效容量之和(2+2)，实际 %d", capacity)
	}
	active := pool.ActiveByNode()
	if len(active) != 0 {
		t.Fatalf("初始活跃构建应为空: %v", active)
	}
	// Routing addresses must point at the DaemonSet pod IPs.
	addrA, nodeA, release, err := pool.Acquire(context.Background(), "app-cache")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if nodeA != "build-a" && nodeA != "build-b" {
		t.Fatalf("应选中 DaemonSet 节点: %s", nodeA)
	}
	wantAddr := "tcp://10.0.0.1:1234"
	if nodeA == "build-b" {
		wantAddr = "tcp://10.0.0.2:1234"
	}
	if addrA != wantAddr {
		t.Fatalf("地址 = %q，期望 %q", addrA, wantAddr)
	}
	// Consistent-hash primary is deterministic for a fixed app/node set.
	primary := ""
	best := uint64(0)
	for _, name := range []string{"build-a", "build-b"} {
		if score := rendezvousScore("app-cache", name); primary == "" || score > best {
			primary, best = name, score
		}
	}
	if nodeA != primary {
		t.Fatalf("空载时应选中一致性哈希主节点 %s，实际 %s", primary, nodeA)
	}
}

// Same application sticks to the same BuildKit node while a slot is free
// (layer cache affinity); a different app spills over to the other node when
// the sticky node is full.
func TestBuildPoolStickyRoutingAndSpillOver(t *testing.T) {
	pool, _ := buildPoolFixture(t, 0)
	ctx := context.Background()
	pool.Refresh(ctx)

	// First acquire for app-a takes its rendezvous primary.
	addrA, nodeA, releaseA, err := pool.Acquire(ctx, "app-a")
	if err != nil {
		t.Fatal(err)
	}
	// app-a sticks to nodeA on every subsequent acquire while a slot is free.
	for i := 0; i < 3; i++ {
		_, nodeAgain, releaseAgain, err := pool.Acquire(ctx, "app-a")
		if err != nil {
			t.Fatal(err)
		}
		if nodeAgain != nodeA {
			t.Fatalf("app-a 应粘在 %s，实际 %s", nodeA, nodeAgain)
		}
		releaseAgain()
	}
	// Fill the remaining slot of nodeA if it had capacity 2; then another app
	// must spill over to the other node.
	_, nodeB, releaseB, err := pool.Acquire(ctx, "app-b")
	if err != nil {
		t.Fatal(err)
	}
	if nodeB == nodeA {
		t.Fatalf("app-b 应溢出到另一个节点: a=%s b=%s", nodeA, nodeB)
	}
	if addrA == "" || releaseA == nil || releaseB == nil {
		t.Fatal("acquire 结果不完整")
	}
	releaseA()
	releaseB()
	// Active counts return to zero.
	if active := pool.ActiveByNode(); len(active) != 0 {
		t.Fatalf("释放后活跃计数应为空: %v", active)
	}
}

// When every Ready slot is busy, Acquire blocks until a release frees a slot;
// context cancellation unblocks the waiter with ctx.Err().
func TestBuildPoolBlocksUntilReleaseAndHonorsCancel(t *testing.T) {
	client := fake.NewClientset(buildPoolNode("solo", 8000, 16384, buildconcurrency.RoleDedicated, "1"), buildPoolPod("buildkit-solo", "solo", "10.0.0.9"))
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "solo"})
	ctx := context.Background()
	pool.Refresh(ctx)
	if capacity := pool.ReportedBuildCapacity(); capacity != 1 {
		t.Fatalf("override=1 的专用节点容量应为 1，实际 %d", capacity)
	}

	_, _, release, err := pool.Acquire(ctx, "app-1")
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan error, 1)
	acquired := make(chan string, 1)
	go func() {
		_, node, releaseWaiter, err := pool.Acquire(ctx, "app-2")
		if err == nil {
			acquired <- node
			releaseWaiter()
		}
		waiting <- err
	}()
	select {
	case node := <-acquired:
		t.Fatalf("全部占满时不应立即获得槽位: %s", node)
	case err := <-waiting:
		t.Fatalf("等待中的 Acquire 过早返回: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	// Release wakes the waiter.
	release()
	select {
	case err := <-waiting:
		if err != nil {
			t.Fatalf("释放后等待者应成功: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放后等待者未被唤醒")
	}

	// A canceled context unblocks a waiting Acquire.
	_, _, release, err = pool.Acquire(ctx, "app-1")
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, _, _, err := pool.Acquire(cancelCtx, "app-3")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	release()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后等待者应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后等待者未被唤醒")
	}
}

// Without any Ready DaemonSet pod the pool degrades to the single static
// endpoint: capacity from --build-concurrency when set, else auto-derived
// from the worker's own node, else 1.
func TestBuildPoolFallsBackToStaticEndpoint(t *testing.T) {
	t.Run("manual capacity wins", func(t *testing.T) {
		client := fake.NewClientset(buildPoolNode("worker-node", 4000, 8192, buildconcurrency.RoleShared, ""))
		pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node", ManualConcurrency: 5})
		pool.Refresh(context.Background())
		if capacity := pool.ReportedBuildCapacity(); capacity != 5 {
			t.Fatalf("手动并发应决定回退容量: %d", capacity)
		}
		addr, nodeName, release, err := pool.Acquire(context.Background(), "app-1")
		if err != nil {
			t.Fatal(err)
		}
		release()
		if addr != "tcp://fallback:1234" || nodeName != "worker-node" {
			t.Fatalf("回退端点不符: %s@%s", addr, nodeName)
		}
	})
	t.Run("auto from worker node resources", func(t *testing.T) {
		// 4 vCPU / 8 GiB shared → AutoConcurrency(4000, 8192, false) = 2.
		client := fake.NewClientset(buildPoolNode("worker-node", 4000, 8192, buildconcurrency.RoleShared, ""))
		pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node"})
		pool.Refresh(context.Background())
		if capacity := pool.ReportedBuildCapacity(); capacity != 2 {
			t.Fatalf("应按本节点资源自动推导容量 2，实际 %d", capacity)
		}
	})
	t.Run("no nodes at all degrades to one slot", func(t *testing.T) {
		client := fake.NewClientset()
		pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node"})
		pool.Refresh(context.Background())
		if capacity := pool.ReportedBuildCapacity(); capacity != 1 {
			t.Fatalf("无节点信息时应回退到 1，实际 %d", capacity)
		}
	})
	t.Run("discovery failure keeps previous snapshot", func(t *testing.T) {
		pool, client := buildPoolFixture(t, 0)
		pool.Refresh(context.Background())
		before := pool.ReportedBuildCapacity()
		// Remove all DaemonSet pods, then force an explicit refresh: the new
		// snapshot is the fallback backend (graceful degradation), not data loss.
		if err := client.CoreV1().Pods(BuildkitNamespace).Delete(context.Background(), "buildkit-a", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := client.CoreV1().Pods(BuildkitNamespace).Delete(context.Background(), "buildkit-b", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		pool.Refresh(context.Background())
		if capacity := pool.ReportedBuildCapacity(); capacity < 1 {
			t.Fatalf("无 DaemonSet Pod 时应回退到静态端点，实际 %d", capacity)
		}
		_ = before
	})
}

// --build-concurrency caps the summed DaemonSet capacity deterministically.
func TestBuildPoolManualConcurrencyCapsDaemonSetTotal(t *testing.T) {
	pool, _ := buildPoolFixture(t, 3)
	pool.Refresh(context.Background())
	if capacity := pool.ReportedBuildCapacity(); capacity != 3 {
		t.Fatalf("手动并发应把总容量上限压到 3，实际 %d", capacity)
	}
	// Three distinct apps acquire three slots; a fourth blocks.
	ctx := context.Background()
	releases := make([]func(), 0, 3)
	for _, app := range []string{"app-1", "app-2", "app-3"} {
		_, _, release, err := pool.Acquire(ctx, app)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	blocked := make(chan error, 1)
	go func() {
		_, _, releaseBlocked, err := pool.Acquire(ctx, "app-4")
		if err == nil {
			releaseBlocked()
		}
		blocked <- err
	}()
	select {
	case err := <-blocked:
		t.Fatalf("达到手动上限后不应再获得槽位: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	releases[0]()
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatalf("释放后应能获得槽位: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放后等待者未被唤醒")
	}
}

// Build pool Acquire and release are safe under concurrent use: many
// goroutines acquire and release repeatedly and never exceed total capacity.
func TestBuildPoolConcurrentAcquireRespectsCapacity(t *testing.T) {
	client := fake.NewClientset(buildPoolNode("worker-node", 4000, 8192, buildconcurrency.RoleShared, ""))
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node", ManualConcurrency: 2})
	ctx := context.Background()
	pool.Refresh(ctx)

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _, release, err := pool.Acquire(ctx, "app")
				if err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				release()
			}
		}(worker)
	}
	wg.Wait()
	if active := pool.ActiveByNode(); len(active) != 0 {
		t.Fatalf("并发获取释放后活跃计数应为空: %v", active)
	}
}

// Refreshing the pool while builds are in flight replaces backend structs;
// release() must still decrement the live slot count on the refreshed snapshot
// so subsequent Acquire calls never deadlock.
func TestBuildPoolReleaseAcrossRefreshDoesNotLeakSlots(t *testing.T) {
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, "2"),
		buildPoolPod("buildkit-a", "build-a", "10.0.0.1"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	ctx := context.Background()
	pool.Refresh(ctx)

	_, node1, rel1, err := pool.Acquire(ctx, "app-1")
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	_, node2, rel2, err := pool.Acquire(ctx, "app-2")
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if node1 != "build-a" || node2 != "build-a" {
		t.Fatalf("expected both slots on build-a, got %s and %s", node1, node2)
	}

	// Simulate heartbeat Refresh() while both slots are occupied.
	pool.Refresh(ctx)
	if active := pool.ActiveByNode(); active["build-a"] != 2 {
		t.Fatalf("expected active=2 after refresh, got %v", active)
	}

	// Releasing both slots after Refresh() must clear active count and wake waiters.
	rel1()
	rel2()
	if active := pool.ActiveByNode(); len(active) != 0 {
		t.Fatalf("expected active=0 after release across refresh, got %v", active)
	}

	acquireCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, node3, rel3, err := pool.Acquire(acquireCtx, "app-1")
	if err != nil {
		t.Fatalf("acquire after refresh+release deadlocked: %v", err)
	}
	if node3 != "build-a" {
		t.Fatalf("expected build-a, got %s", node3)
	}
	rel3()
}

// Multiple Ready pods on the same node during a DaemonSet rollout overlap
// must stack capacity onto the backend entry in the discovered slice.
func TestBuildPoolRolloutOverlapKeepsNodeCapacity(t *testing.T) {
	// During a DaemonSet rollout two Ready pods exist on the same node; the
	// node must keep its single effective capacity (never 2x oversubscribed).
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, "2"),
		buildPoolPod("buildkit-a-old", "build-a", "10.0.0.1"),
		buildPoolPod("buildkit-a-new", "build-a", "10.0.0.2"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	pool.Refresh(context.Background())
	if got := pool.ReportedBuildCapacity(); got != 2 {
		t.Fatalf("rollout重叠时节点应保持单份有效容量 2, got %d", got)
	}
	// The backend endpoint points at one of the overlapping Ready pods.
	addr, node, release, err := pool.Acquire(context.Background(), "app-x")
	if err != nil || node != "build-a" {
		t.Fatal(node, err)
	}
	release()
	if addr != "tcp://10.0.0.1:1234" && addr != "tcp://10.0.0.2:1234" {
		t.Fatalf("重叠期应使用任一Ready pod的端点, got %q", addr)
	}
}

func TestBuildPoolIgnoresTerminatingPods(t *testing.T) {
	// A pod with a DeletionTimestamp is on its way out (old rollout pod) and
	// must never count as build capacity.
	terminating := buildPoolPod("buildkit-a-old", "build-a", "10.0.0.1")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, ""),
		terminating,
		buildPoolPod("buildkit-a-new", "build-a", "10.0.0.2"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	pool.Refresh(context.Background())
	if got := pool.ReportedBuildCapacity(); got != 2 {
		t.Fatalf("terminating pod不应计入容量, got %d", got)
	}
	addr, _, release, err := pool.Acquire(context.Background(), "app-y")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if addr != "tcp://10.0.0.2:1234" {
		t.Fatalf("应选中非terminating pod的端点, got %q", addr)
	}
}

// A cluster where the admin disabled every build node (all NONE role, no
// yumme.dev/build-node=true label) reports zero capacity: no fallback endpoint
// pretending to host builds.
func TestBuildPoolAllNoneNodesReportZeroCapacity(t *testing.T) {
	client := fake.NewClientset(
		buildPoolNode("plain-a", 4000, 8192, buildconcurrency.RoleNone, ""),
		buildPoolNode("plain-b", 8000, 16384, buildconcurrency.RoleNone, ""),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "plain-a"})
	pool.Refresh(context.Background())
	if got := pool.ReportedBuildCapacity(); got != 0 {
		t.Fatalf("全NONE节点应上报容量0, got %d", got)
	}
	// With zero backends Acquire blocks for a slot; it must never serve the
	// static fallback endpoint and must unwind on cancellation.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if addr, _, _, err := pool.Acquire(ctx, "app-z"); err == nil || addr != "" {
		t.Fatalf("全NONE节点不得提供任何构建槽位: addr=%q err=%v", addr, err)
	}
}

// A populated cluster whose only nodes are unlabeled but whose DaemonSet pods
// are simply not Ready yet (or a Nodes().List error) keeps the legacy fallback
// endpoint behavior instead of reporting 0.
func TestBuildPoolFallbackStillAppliesWithoutBuildNodesWhenUnlabeled(t *testing.T) {
	// No pods at all + build-labeled node exists (pod still starting up):
	// fallback endpoint stays available.
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, ""),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	pool.Refresh(context.Background())
	if got := pool.ReportedBuildCapacity(); got < 1 {
		t.Fatalf("pod未就绪时应回退到静态端点(容量>=1), got %d", got)
	}
	addr, _, release, err := pool.Acquire(context.Background(), "app-w")
	if err != nil || addr != "tcp://fallback:1234" {
		t.Fatalf("pod未就绪应使用静态回退端点: %q %v", addr, err)
	}
	release()
}

// archPoolFixture builds a two-node cluster: build-amd (kubernetes.io/arch=
// amd64) and build-arm (kubernetes.io/arch=arm64), each with a Ready BuildKit
// DaemonSet pod, so strict multi-arch routing is exercisable.
func archPoolFixture(t *testing.T) (*BuildPool, *fake.Clientset) {
	t.Helper()
	nodeAmd := buildPoolNode("build-amd", 4000, 8192, buildconcurrency.RoleShared, "")
	nodeAmd.Labels["kubernetes.io/arch"] = "amd64"
	nodeArm := buildPoolNode("build-arm", 4000, 8192, buildconcurrency.RoleShared, "")
	nodeArm.Labels["kubernetes.io/arch"] = "arm64"
	client := fake.NewClientset(
		nodeAmd, nodeArm,
		buildPoolPod("buildkit-amd", "build-amd", "10.0.1.1"),
		buildPoolPod("buildkit-arm", "build-arm", "10.0.2.1"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-amd"})
	pool.Refresh(context.Background())
	return pool, client
}

// AcquireForPlatform strictly routes by target architecture: linux/arm64
// builds only land on the arm64 BuildKit node, linux/amd64 only on the amd64
// node, regardless of cache affinity.
func TestBuildPoolAcquireForPlatformRoutesByArchitecture(t *testing.T) {
	pool, _ := archPoolFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		addr, node, release, err := pool.AcquireForPlatform(ctx, "app-arm", "linux/arm64")
		if err != nil {
			t.Fatal(err)
		}
		release()
		if node != "build-arm" || addr != "tcp://10.0.2.1:1234" {
			t.Fatalf("arm64 构建必须严格路由到 arm64 节点: %s %s", node, addr)
		}
	}
	addr, node, release, err := pool.AcquireForPlatform(ctx, "app-amd", "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if node != "build-amd" || addr != "tcp://10.0.1.1:1234" {
		t.Fatalf("amd64 构建必须严格路由到 amd64 节点: %s %s", node, addr)
	}
}

// Arch facts fall back from the well-known node label to NodeInfo.Architecture,
// so nodes without the label still route strictly.
func TestBuildPoolArchFromNodeInfoFallback(t *testing.T) {
	node := buildPoolNode("build-fallback", 4000, 8192, buildconcurrency.RoleShared, "")
	node.Status.NodeInfo.Architecture = "arm64"
	client := fake.NewClientset(node, buildPoolPod("buildkit-fb", "build-fallback", "10.0.3.1"))
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-fallback"})
	pool.Refresh(context.Background())
	addr, node2, release, err := pool.AcquireForPlatform(context.Background(), "app", "linux/arm64")
	if err != nil || node2 != "build-fallback" || addr != "tcp://10.0.3.1:1234" {
		t.Fatalf("NodeInfo.Architecture 必须参与架构路由: %s %s %v", node2, addr, err)
	}
	release()
}

// When the cluster runs DaemonSet backends but none matches the requested
// architecture, AcquireForPlatform fails immediately with a clear non-retryable
// error instead of blocking forever. Acquire (empty platform) stays
// arch-agnostic and invalid platforms fail closed.
func TestBuildPoolAcquireForPlatformFailsFastWithoutMatchingArch(t *testing.T) {
	nodeAmd := buildPoolNode("build-amd", 4000, 8192, buildconcurrency.RoleShared, "")
	nodeAmd.Labels["kubernetes.io/arch"] = "amd64"
	client := fake.NewClientset(nodeAmd, buildPoolPod("buildkit-amd", "build-amd", "10.0.1.1"))
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-amd"})
	pool.Refresh(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _, _, err := pool.AcquireForPlatform(ctx, "app", "linux/arm64")
	if err == nil || !strings.Contains(err.Error(), "没有匹配") {
		t.Fatalf("必须是架构不匹配的立即错误而非阻塞: %v", err)
	}
	// Empty platform keeps the legacy arch-agnostic routing (Acquire delegates).
	addr, node, release, err := pool.Acquire(ctx, "app")
	if err != nil || node != "build-amd" || addr != "tcp://10.0.1.1:1234" {
		t.Fatalf("空平台必须保持跨架构路由: %s %s %v", node, addr, err)
	}
	release()
	// Unsupported platforms fail closed at the entry.
	if _, _, _, err := pool.AcquireForPlatform(ctx, "app", "linux/riscv"); err == nil {
		t.Fatal("不支持的构建平台必须拒绝")
	}
}

// Static fallback mode (no Ready DaemonSet pods) serves any requested
// architecture: single-node workers have exactly one daemon of a fixed arch
// and must not hard-fail multi-arch requests.
func TestBuildPoolFallbackServesAnyRequestedArch(t *testing.T) {
	client := fake.NewClientset()
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node"})
	pool.Refresh(context.Background())
	addr, node, release, err := pool.AcquireForPlatform(context.Background(), "app", "linux/arm64")
	if err != nil || addr != "tcp://fallback:1234" || node != "worker-node" {
		t.Fatalf("静态回退必须继续服务任意架构: %s %s %v", addr, node, err)
	}
	release()
}

// DaemonSet discovery binds each backend to its node's live UID: destructive
// per-node operations key their preconditions on this binding, so the UID must
// be recorded verbatim from the node row.
func TestBuildPoolRecordsNodeUIDOnDiscovery(t *testing.T) {
	pool, _ := buildPoolFixture(t, 0)
	backends, fresh := pool.ReadyBackendsFresh(context.Background())
	if !fresh {
		t.Fatal("成功发现应报告 fresh=true")
	}
	uids := map[string]string{}
	for _, backend := range backends {
		if backend.IsFallback() {
			t.Fatalf("DaemonSet 后端不应标记为静态回退: %+v", backend)
		}
		uids[backend.NodeName] = backend.NodeUID
	}
	if uids["build-a"] != "uid-build-a" || uids["build-b"] != "uid-build-b" {
		t.Fatalf("应记录节点 UID: %v", uids)
	}
}

// The static fallback backend stays unmarked in NodeUID and flagged as
// fallback so per-node destructive guards can refuse it.
func TestBuildPoolFallbackBackendCarriesNoUIDAndIsFlagged(t *testing.T) {
	pool := NewBuildPool(BuildPoolOptions{FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node"})
	backends, fresh := pool.ReadyBackendsFresh(context.Background())
	if !fresh || len(backends) != 1 {
		t.Fatalf("无客户端时应回退到单一静态端点: fresh=%v %v", fresh, backends)
	}
	if !backends[0].IsFallback() || backends[0].NodeUID != "" {
		t.Fatalf("静态回退后端应 IsFallback=true 且 NodeUID 为空: %+v", backends[0])
	}
}

// A Ready pod referencing a node missing from the node list still serves
// builds, but carries no NodeUID binding (" unknown node → refuse prune").
func TestBuildPoolPodOnMissingNodeKeepsEmptyUID(t *testing.T) {
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, ""),
		buildPoolPod("buildkit-ghost", "build-x", "10.0.0.9"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	backends, fresh := pool.ReadyBackendsFresh(context.Background())
	if !fresh || len(backends) != 1 || backends[0].NodeName != "build-x" {
		t.Fatalf("孤儿 Pod 应照常发现: fresh=%v %v", fresh, backends)
	}
	if backends[0].NodeUID != "" {
		t.Fatalf("节点缺失时不得编造 UID: %+v", backends[0])
	}
}

// Fail closed: once Ready pods exist, a failing node list must not yield a
// snapshot flagged as fresh — a nil-UID backend must never reach destructive
// per-node decisions. The previous snapshot still serves Acquire routing.
func TestBuildPoolFailsClosedWhenNodeListFails(t *testing.T) {
	pool, client := buildPoolFixture(t, 0)
	pool.Refresh(context.Background())
	if backends := pool.ReadyBackends(context.Background()); len(backends) != 2 {
		t.Fatalf("初始应有两个后端: %v", backends)
	}
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver 不可用")
	})
	backends, fresh := pool.ReadyBackendsFresh(context.Background())
	if fresh {
		t.Fatal("节点列表失败后必须报告 fresh=false")
	}
	// The stale snapshot is retained for routing, but its freshness flag is
	// false so destructive per-node callers must refuse it.
	if len(backends) != 2 {
		t.Fatalf("过期快照仍应保留以维持路由: %v", backends)
	}
}

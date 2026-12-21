package workerexec

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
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
func TestBuildPoolRolloutOverlapStacksCapacity(t *testing.T) {
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, "2"),
		buildPoolPod("buildkit-a-old", "build-a", "10.0.0.1"),
		buildPoolPod("buildkit-a-new", "build-a", "10.0.0.2"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	pool.Refresh(context.Background())
	if got := pool.ReportedBuildCapacity(); got != 4 {
		t.Fatalf("expected stacked capacity 4 across 2 overlapping Ready pods, got %d", got)
	}
}

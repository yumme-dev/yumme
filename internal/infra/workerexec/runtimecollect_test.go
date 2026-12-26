package workerexec

// Metrics sidecar tests: fake clientset and local TLS loopback only (no real
// k3s/kubelet/control plane). Verifies MetricsEnabled=false emits nothing,
// first sample is skipped and subsequent samples carry delta fields,
// multi-pod releases share a single hub scrape per interval with per-pod dedup,
// and stopping a collector terminates all sidecar goroutines cleanly.

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// sidecarExecutor 构造带旁路参数的执行器：观察间隔取校验下限 100ms，
// LogChunkBytes 缩小为 4 以便用固定内容断言分块与流内序号。
func sidecarExecutor(t *testing.T, adjust func(*Options)) (*Executor, *fake.Clientset, *stubGeneration, *recordingEmitter) {
	t.Helper()
	adapter, client := newKubeFixture(t)
	generation := &stubGeneration{}
	options := Options{Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, Generation: generation, ObserveInterval: 100 * time.Millisecond, LogChunkBytes: 4}
	if adjust != nil {
		adjust(&options)
	}
	executor, err := NewExecutor(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { executor.StopAllCollectors() })
	return executor, client, generation, newRecordingEmitter()
}

func waitCollectorsDone(t *testing.T, executor *Executor, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		executor.wgCollectors.Wait()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("等待采集器后台协程退出超时")
	}
}

// startRuntimePod 模拟Deployment控制器为当前发布创建受管Pod；ready 控制PodReady
// 条件，restarts 控制app容器重启次数，标签/注解与 Apply 产出的模板完全一致。
func startRuntimePod(t *testing.T, client *fake.Clientset, name string, ready bool, restarts int32) *corev1.Pod {
	t.Helper()
	ctx := context.Background()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicaSet, err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: name + "-rs", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: expectedDeploymentName(), UID: deployment.UID, Controller: boolPtr(true)}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var conditions []corev1.PodCondition
	if ready {
		conditions = append(conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}
	pod, err := client.CoreV1().Pods(testRuntimeNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), Annotations: copyLabelsForTest(deployment.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: boolPtr(true)}}}, Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: deployment.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: conditions, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: restarts, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

func setPodRestarts(t *testing.T, client *fake.Clientset, name string, restarts int32) {
	t.Helper()
	pod, err := client.CoreV1().Pods(testRuntimeNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[i].RestartCount = restarts
	}
	if _, err := client.CoreV1().Pods(testRuntimeNamespace).UpdateStatus(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func setPodReady(t *testing.T, client *fake.Clientset, name string) {
	t.Helper()
	pod, err := client.CoreV1().Pods(testRuntimeNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	if _, err := client.CoreV1().Pods(testRuntimeNamespace).UpdateStatus(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// completeWorkerGate 补齐WORKER部署的Deployment状态证据，让观察收敛为OBSERVED。
func completeWorkerGate(t *testing.T, client *fake.Clientset) {
	t.Helper()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(context.Background(), deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// completeHTTPGate 为HTTP部署补齐Service端点与Deployment状态；pod 须为当前发布
// 的就绪 Pod，端点唯一匹配后 ServiceEndpoints 证据成立，观察收敛为OBSERVED。
func completeHTTPGate(t *testing.T, client *fake.Clientset, pod *corev1.Pod) {
	t.Helper()
	ctx := context.Background()
	deploymentName := expectedDeploymentName()
	service, err := client.CoreV1().Services(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.DiscoveryV1().EndpointSlices(testRuntimeNamespace).Create(ctx, &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice-sidecar", Namespace: testRuntimeNamespace, Labels: map[string]string{"kubernetes.io/service-name": deploymentName}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: deploymentName, UID: service.UID, Controller: boolPtr(true)}}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: testRuntimeNamespace, Name: pod.Name, UID: pod.UID}, Addresses: []string{"10.1.2.4"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	completeWorkerGate(t, client)
}

// sidecarMetricText 伪造本节点 kubelet /metrics/resource 的 Prometheus 文本，
// 指标身份限定为运行命名空间内指定 Pod 的 app 容器。
func sidecarMetricText(namespace, pod string, cpu, start, memory float64) []byte {
	return []byte(fmt.Sprintf(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace=%q,pod=%q,container="app"} %g
# TYPE container_start_time_seconds gauge
container_start_time_seconds{namespace=%q,pod=%q,container="app"} %g
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace=%q,pod=%q,container="app"} %g
`, namespace, pod, cpu, namespace, pod, start, namespace, pod, memory))
}

func TestRuntimeMetricTargetsSelectsOnlyReadyCurrentReleasePods(t *testing.T) {
	command := &platformv1.WorkerDeploymentCommand{ReleaseId: "new-release"}
	previous := kube.PodEvidence{UID: "uid-old", Name: "old-pod", ReleaseID: "old-release", Ready: true}
	notReady := kube.PodEvidence{UID: "uid-pending", Name: "pending-pod", ReleaseID: "new-release", Ready: false}
	deleting := kube.PodEvidence{UID: "uid-del", Name: "deleting-pod", ReleaseID: "new-release", Ready: true, Deleting: true}
	succeeded := kube.PodEvidence{UID: "uid-done", Name: "done-pod", ReleaseID: "new-release", Ready: true, Phase: string(corev1.PodSucceeded)}
	ready1 := kube.PodEvidence{UID: "uid-cur-1", Name: "cur-pod-1", ReleaseID: "new-release", Ready: true}
	ready2 := kube.PodEvidence{UID: "uid-cur-2", Name: "cur-pod-2", ReleaseID: "new-release", Ready: true}

	metricPods := runtimeMetricTargets(command, kube.RuntimeEvidence{Pods: []kube.PodEvidence{previous, notReady, deleting, succeeded, ready1, ready2}})
	if len(metricPods) != 2 {
		t.Fatalf("expected exactly 2 ready current-release metric targets, got %+v", metricPods)
	}
	if metricPods[0].UID != ready1.UID || metricPods[1].UID != ready2.UID {
		t.Fatalf("unexpected metric targets: %+v", metricPods)
	}
}

// TestRuntimeSidecarEmitsMetricsForMultiplePods proves the metrics sidecar
// samples BOTH ready pods of one multi-replica release from the SAME shared
// hub snapshot (a single shared scrape, per-pod dedup keyed by pod UID).
func TestRuntimeSidecarEmitsMetricsForMultiplePods(t *testing.T) {
	var scrapes int32
	testStart := time.Now()
	// Prometheus text format allows each TYPE line exactly once, so the
	// multi-pod payload declares every metric type once and then lists one
	// sample line per pod.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics/cadvisor" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		cpu := 100 + 10*float64(atomic.AddInt32(&scrapes, 1))
		var b strings.Builder
		b.WriteString("# TYPE container_cpu_usage_seconds_total counter\n")
		b.WriteString(fmt.Sprintf("container_cpu_usage_seconds_total{namespace=%q,pod=\"pod-1\",container=\"app\"} %g\n", testRuntimeNamespace, cpu))
		b.WriteString(fmt.Sprintf("container_cpu_usage_seconds_total{namespace=%q,pod=\"pod-2\",container=\"app\"} %g\n", testRuntimeNamespace, cpu+5))
		b.WriteString("# TYPE container_start_time_seconds gauge\n")
		b.WriteString(fmt.Sprintf("container_start_time_seconds{namespace=%q,pod=\"pod-1\",container=\"app\"} 10\n", testRuntimeNamespace))
		b.WriteString(fmt.Sprintf("container_start_time_seconds{namespace=%q,pod=\"pod-2\",container=\"app\"} 10\n", testRuntimeNamespace))
		b.WriteString("# TYPE container_memory_working_set_bytes gauge\n")
		b.WriteString(fmt.Sprintf("container_memory_working_set_bytes{namespace=%q,pod=\"pod-1\",container=\"app\"} 2048\n", testRuntimeNamespace))
		b.WriteString(fmt.Sprintf("container_memory_working_set_bytes{namespace=%q,pod=\"pod-2\",container=\"app\"} 4096\n", testRuntimeNamespace))
		_, _ = w.Write([]byte(b.String()))
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	executor, client, _, emitter := sidecarExecutor(t, func(options *Options) {
		options.MetricsEnabled = true
		options.KubeletMetrics = &kube.MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	})
	command := deployCommandWithReplicas("DEPLOY", "operation-1", 1, false, 2)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	startRuntimePod(t, client, "pod-1", true, 0)
	startRuntimePod(t, client, "pod-2", true, 0)
	completeWorkerGateReplicas(t, client, 2)
	waitFor(t, 3*time.Second, func() bool {
		metrics := emitter.runtimeMetricsList()
		perPod := map[string]int{}
		for _, value := range metrics {
			perPod[value.PodUid]++
		}
		return perPod["uid-pod-1"] >= 2 && perPod["uid-pod-2"] >= 2
	})
	if err := <-done; err != nil {
		t.Fatalf("Deploy返回错误: %v", err)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
	waitCollectorsDone(t, executor, 2*time.Second)
	metrics := emitter.runtimeMetricsList()
	perPod := map[string]int{}
	lastCollected := map[string]int64{}
	for _, value := range metrics {
		if value.PodUid != "uid-pod-1" && value.PodUid != "uid-pod-2" {
			t.Fatalf("指标只允许来自当前发布 Pod: %+v", value)
		}
		if value.CpuNanoCores <= 0 || value.CpuWindowMillis <= 0 || value.MemoryWorkingSetBytes <= 0 {
			t.Fatalf("差值字段必须来自真实窗口: %+v", value)
		}
		if last, ok := lastCollected[value.PodUid]; ok && value.CollectedUnixMilli <= last {
			t.Fatalf("同一Pod的采集毫秒必须严格递增: %+v", value)
		}
		lastCollected[value.PodUid] = value.CollectedUnixMilli
		perPod[value.PodUid]++
	}
	if perPod["uid-pod-1"] < 2 || perPod["uid-pod-2"] < 2 {
		t.Fatalf("两个 Pod 都应各发射至少两次采样: %v", perPod)
	}
	// Scrapes stay one-per-interval regardless of replica count: the scrape
	// count tracks wall-clock observe intervals (O(1) per tick) — per-pod
	// amplification would roughly double it.
	intervals := int(time.Since(testStart)/(100*time.Millisecond)) + 4
	if got := int(atomic.LoadInt32(&scrapes)); got > intervals {
		t.Fatalf("多副本采样必须每观察间隔只抓取一次: scrapes=%d intervals=%d", got, intervals)
	}
}

func TestMetricsDisabledByDefaultNoEmission(t *testing.T) {
	executor, client, _, emitter := sidecarExecutor(t, nil)
	command := deployCommand("DEPLOY", "operation-1", 1, false)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	startRuntimePod(t, client, "pod-1", true, 0)
	completeWorkerGate(t, client)
	if err := <-done; err != nil {
		t.Fatalf("Deploy返回错误: %v", err)
	}
	if metrics := emitter.runtimeMetricsList(); len(metrics) != 0 {
		t.Fatalf("MetricsEnabled=false 绝不发射指标: %+v", metrics)
	}
}

func TestMetricsSkipsFirstSampleAndEmitsDelta(t *testing.T) {
	var scrapes int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics/cadvisor" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path != "/metrics/resource" {
			t.Errorf("Kubelet端点路径不正确: %s", r.URL.Path)
		}
		// 每次采集counter增加10秒：差值字段应反映真实的10 CPU秒/窗口。
		cpu := 100 + 10*float64(atomic.AddInt32(&scrapes, 1))
		_, _ = w.Write(sidecarMetricText(testRuntimeNamespace, "pod-1", cpu, 10, 2048))
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	executor, client, _, emitter := sidecarExecutor(t, func(options *Options) {
		options.MetricsEnabled = true
		options.KubeletMetrics = &kube.MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	})
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	// Pod就绪但HTTP端点未补齐：观察停在WAITING_READY，指标按观察间隔采样。
	pod := startRuntimePod(t, client, "pod-1", true, 0)
	waitFor(t, 3*time.Second, func() bool { return len(emitter.runtimeMetricsList()) >= 2 })
	completeHTTPGate(t, client, pod)
	if err := <-done; err != nil {
		t.Fatalf("Deploy返回错误: %v", err)
	}
	metrics := emitter.runtimeMetricsList()
	if len(metrics) < 2 {
		t.Fatalf("至少应发射两次采样: %d", len(metrics))
	}
	// 首样本跳过：采集次数必须多于发射次数。
	if int(atomic.LoadInt32(&scrapes)) <= len(metrics) {
		t.Fatalf("首样本必须跳过: scrapes=%d metrics=%d", atomic.LoadInt32(&scrapes), len(metrics))
	}
	for _, value := range metrics {
		if value.WorkspaceId != testWorkspace || value.ApplicationId != testApplication || value.ReleaseId != "release-1" || value.Generation != 1 || value.PodUid != "uid-pod-1" {
			t.Fatalf("指标身份字段不正确: %+v", value)
		}
		if value.CollectedUnixMilli <= 0 || value.CpuWindowMillis <= 0 || value.CpuNanoCores <= 0 || value.MemoryWorkingSetBytes != 2048 {
			t.Fatalf("差值字段必须来自真实窗口: %+v", value)
		}
	}
	for i := 1; i < len(metrics); i++ {
		if metrics[i].CollectedUnixMilli <= metrics[i-1].CollectedUnixMilli {
			t.Fatalf("同一Pod的采集毫秒必须严格递增: %+v", metrics[i-1:i+1])
		}
	}
	observations := emitter.observationsList()
	if last := observations[len(observations)-1]; last.Kind != "OBSERVED" {
		t.Fatalf("指标采样不得影响状态机收敛: %+v", last)
	}
}

func TestDeployCancelStopsSidecarGoroutines(t *testing.T) {
	executor, client, _, emitter := sidecarExecutor(t, nil)
	command := deployCommand("DEPLOY", "operation-1", 1, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(ctx, command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	startRuntimePod(t, client, "pod-1", false, 0)
	waitFor(t, 2*time.Second, func() bool { return len(emitter.observationsList()) >= 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx取消应让Deploy返回取消错误: %v", err)
	}
	// 新生命周期：采集器挂部署本体，Deploy 返回（甚至 ctx 取消）后采集继续；
	// 显式停止（部署消失/STOP 语义）后句柄移除且协程全部退出。
	handle := executor.collectorHandle(testWorkspace, testApplication)
	if handle == nil || handle.ctx.Err() != nil {
		t.Fatalf("Deploy 取消后运行采集器应保持存活: %+v", handle)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
	if remaining := executor.collectorHandle(testWorkspace, testApplication); remaining != nil {
		t.Fatalf("显式停止后采集器句柄未移除: %+v", remaining)
	}
	if handle.ctx.Err() == nil {
		t.Fatal("显式停止后采集器 context 未取消")
	}
	waitCollectorsDone(t, executor, 2*time.Second)
}

// TestRuntimeCollectorReplacedOnGenerationChange 验证采集器按应用替换：
// 同应用 release/generation 变化（RESTART 提升代际、新发布）时旧采集器被
// 取消，不能按 release 复用旧命令身份继续上报；显式停止后全部循环退出。
func TestRuntimeCollectorReplacedOnGenerationChange(t *testing.T) {
	executor, _, _, emitter := sidecarExecutor(t, func(options *Options) {
		// 部署观察持续失败（非 NotFound）：采集循环保持存活等待显式取消，
		// 才可验证句柄替换与显式停止语义。
		fakeClient := options.Client.(*fake.Clientset)
		fakeClient.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, kruntime.Object, error) {
			return true, nil, errors.New("观察故障")
		})
	})
	change1, _, err := executor.runtimeChange(deployCommand("DEPLOY", "operation-1", 1, false))
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.startRuntimeCollector(deployCommand("DEPLOY", "operation-1", 1, false), change1, runtimeconfig.TypeWorker, emitter); err != nil {
		t.Fatal(err)
	}
	h1 := executor.collectorHandle(testWorkspace, testApplication)
	if h1 == nil || h1.ctx.Err() != nil {
		t.Fatalf("首次启动后采集器应存活: %+v", h1)
	}
	// 同应用提升 generation：旧采集器立即让位并取消，新命令身份接管。
	change2, _, err := executor.runtimeChange(deployCommand("DEPLOY", "operation-2", 2, false))
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.startRuntimeCollector(deployCommand("DEPLOY", "operation-2", 2, false), change2, runtimeconfig.TypeWorker, emitter); err != nil {
		t.Fatal(err)
	}
	h2 := executor.collectorHandle(testWorkspace, testApplication)
	if h2 == nil || h2 == h1 || h1.ctx.Err() == nil || h2.ctx.Err() != nil {
		t.Fatalf("代际升级应替换并取消旧采集器: h1=%+v h2=%+v", h1, h2)
	}
	// 同 release+generation 重复下发（RECONCILE 重放）幂等，不叠加循环。
	if err := executor.startRuntimeCollector(deployCommand("DEPLOY", "operation-2", 2, false), change2, runtimeconfig.TypeWorker, emitter); err != nil {
		t.Fatal(err)
	}
	if got := executor.collectorHandle(testWorkspace, testApplication); got != h2 {
		t.Fatalf("RECONCILE 重放应幂等复用同一采集器: got=%p want=%p", got, h2)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
	if remaining := executor.collectorHandle(testWorkspace, testApplication); remaining != nil || h2.ctx.Err() == nil {
		t.Fatalf("显式停止后采集器应注销且取消: remaining=%+v ctxErr=%v", remaining, h2.ctx.Err())
	}
	waitCollectorsDone(t, executor, 2*time.Second)
}

func TestMetricsEmitsCadvisorIOFields(t *testing.T) {
	var resScrapes, cadScrapes int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics/resource":
			n := float64(atomic.AddInt32(&resScrapes, 1))
			_, _ = w.Write(sidecarMetricText(testRuntimeNamespace, "pod-1", 100+10*n, 10, 2048))
		case "/metrics/cadvisor":
			n := float64(atomic.AddInt32(&cadScrapes, 1))
			body := fmt.Sprintf(`# TYPE container_network_receive_bytes_total counter
container_network_receive_bytes_total{container="",interface="eth0",namespace=%q,pod="pod-1"} %g
container_network_receive_bytes_total{container="",interface="lo",namespace=%q,pod="pod-1"} %g
# TYPE container_network_transmit_bytes_total counter
container_network_transmit_bytes_total{container="",interface="eth0",namespace=%q,pod="pod-1"} %g
# TYPE container_fs_reads_bytes_total counter
container_fs_reads_bytes_total{container="app",device="/dev/vda1",namespace=%q,pod="pod-1"} %g
# TYPE container_fs_writes_bytes_total counter
container_fs_writes_bytes_total{container="app",device="/dev/vda1",namespace=%q,pod="pod-1"} %g
`, testRuntimeNamespace, 1000*n, testRuntimeNamespace, 99999*n, testRuntimeNamespace, 500*n, testRuntimeNamespace, 2000*n, testRuntimeNamespace, 300*n)
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	executor, client, _, emitter := sidecarExecutor(t, func(options *Options) {
		options.MetricsEnabled = true
		options.KubeletMetrics = &kube.MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	})
	command := deployCommand("DEPLOY", "operation-io-1", 1, false)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	startRuntimePod(t, client, "pod-1", true, 0)
	waitFor(t, 3*time.Second, func() bool {
		for _, m := range emitter.runtimeMetricsList() {
			if m.NetworkRxBytesPerSec != nil && m.NetworkTxBytesPerSec != nil && m.DiskReadBytesPerSec != nil && m.DiskWriteBytesPerSec != nil {
				return true
			}
		}
		return false
	})
	completeWorkerGate(t, client)
	if err := <-done; err != nil {
		t.Fatalf("Deploy returned error: %v", err)
	}
	found := false
	for _, m := range emitter.runtimeMetricsList() {
		if m.NetworkRxBytesPerSec != nil && m.NetworkTxBytesPerSec != nil && m.DiskReadBytesPerSec != nil && m.DiskWriteBytesPerSec != nil {
			if *m.NetworkRxBytesPerSec <= 0 || *m.NetworkTxBytesPerSec <= 0 || *m.DiskReadBytesPerSec <= 0 || *m.DiskWriteBytesPerSec <= 0 {
				t.Fatalf("expected positive IO rates, got %+v", m)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("expected at least one emitted metric with all four IO rates populated, got %+v", emitter.runtimeMetricsList())
	}
}

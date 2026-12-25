package workerexec

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// 全部测试使用fake clientset与本地httptest回环，不访问真实k3s/BuildKit/控制面。
const (
	testBuildNamespace   = "build"
	testRuntimeNamespace = "runtime"
	testNodeName         = "worker-node"
	testNodeUID          = "node-uid-1"
	testAttempt          = "attempt-1"
	testWorkspace        = "ws-1"
	testApplication      = "app-1"
)

var (
	testArtifactDigest = "sha256:" + strings.Repeat("c", 64)
	testAppDigest      = "sha256:" + strings.Repeat("d", 64)
	testAppImage       = "registry.example/app@" + testAppDigest
)

func boolPtr(value bool) *bool { return &value }

// stubGeneration 记录守卫调用并可控失败，验证每次写入前都被调用。
type stubGeneration struct {
	mu    sync.Mutex
	calls int
	fail  error
}

func (g *stubGeneration) Check(context.Context, kube.RuntimeChange) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	return g.fail
}

func (g *stubGeneration) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// recordingEmitter 模拟 workerclient.Journal 的序号语义：事件/日志/观察都以
// Seq=0 交给发射器并按执行身份自增，从而断言 Executor 不自造序号。
type recordingEmitter struct {
	mu             sync.Mutex
	events         []*platformv1.WorkerBuildEvent
	logs           []*platformv1.WorkerBuildLog
	observations   []*platformv1.WorkerDeploymentObservation
	runtimeLogs    []*platformv1.WorkerRuntimeLog
	runtimeMetrics []*platformv1.WorkerRuntimeMetric
	sequences      map[string]int64
}

func newRecordingEmitter() *recordingEmitter {
	return &recordingEmitter{sequences: map[string]int64{}}
}

func (e *recordingEmitter) next(channel, id string) int64 {
	e.sequences[channel+":"+id]++
	return e.sequences[channel+":"+id]
}

func (e *recordingEmitter) BuildEvent(value *platformv1.WorkerBuildEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	value.Seq = e.next("build-event", value.AttemptId)
	e.events = append(e.events, value)
	return nil
}

func (e *recordingEmitter) BuildLog(value *platformv1.WorkerBuildLog) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	value.Seq = e.next("build-log", value.AttemptId)
	e.logs = append(e.logs, value)
	return nil
}

func (e *recordingEmitter) Observation(value *platformv1.WorkerDeploymentObservation) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	value.Seq = e.next("deployment", value.OperationId)
	e.observations = append(e.observations, value)
	return nil
}

// RuntimeLog/RuntimeMetric 为 D 期新增 Emitter 方法：运行日志按 (pod, container,
// restart) 流键模拟 journal 的 Seq 自增，指标按原样记录，供 E 期旁路断言。
func (e *recordingEmitter) RuntimeLog(value *platformv1.WorkerRuntimeLog) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := value.PodUid + "/" + value.Container + "/" + strconv.Itoa(int(value.RestartCount))
	value.Seq = e.next("runtime-log", key)
	e.runtimeLogs = append(e.runtimeLogs, value)
	return nil
}

func (e *recordingEmitter) RuntimeMetric(value *platformv1.WorkerRuntimeMetric) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runtimeMetrics = append(e.runtimeMetrics, value)
	return nil
}

func (e *recordingEmitter) buildEvents() []*platformv1.WorkerBuildEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*platformv1.WorkerBuildEvent(nil), e.events...)
}

func (e *recordingEmitter) buildLogs() []*platformv1.WorkerBuildLog {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*platformv1.WorkerBuildLog(nil), e.logs...)
}

func (e *recordingEmitter) observationsList() []*platformv1.WorkerDeploymentObservation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*platformv1.WorkerDeploymentObservation(nil), e.observations...)
}

func (e *recordingEmitter) runtimeLogsList() []*platformv1.WorkerRuntimeLog {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*platformv1.WorkerRuntimeLog(nil), e.runtimeLogs...)
}

func (e *recordingEmitter) runtimeMetricsList() []*platformv1.WorkerRuntimeMetric {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*platformv1.WorkerRuntimeMetric(nil), e.runtimeMetrics...)
}

func newKubeFixture(t *testing.T) (*kube.Adapter, *fake.Clientset) {
	t.Helper()
	kubeSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(testNodeUID)}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNodeName, UID: types.UID(testNodeUID), Labels: map[string]string{"yumme.dev/build-node": "true"}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	client := fake.NewClientset(kubeSystem, node)
	// fake不运行admission/controller；UID只为适配逻辑测试显式模拟，不是集群验收。
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if object, ok := action.(ktesting.CreateAction).GetObject().(metav1.Object); ok {
			object.SetUID(types.UID("uid-" + object.GetName()))
		}
		return false, nil, nil
	})
	// fake日志流默认返回固定内容；这里替换为可断言的日志块。
	client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() == "log" {
			return true, &kruntime.Unknown{Raw: []byte("build log line")}, nil
		}
		return false, nil, nil
	})
	adapter, err := kube.New(client, kube.Config{Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, BuildDeadline: time.Minute, StorageClass: "local-path", IngressClass: "traefik", Installed: kube.InstalledCapabilities{Build: true, Runtime: true, Ingress: true, Metrics: true}})
	if err != nil {
		t.Fatal(err)
	}
	return adapter, client
}

func newExecutorFixture(t *testing.T) (*Executor, *fake.Clientset, *stubGeneration, *recordingEmitter) {
	t.Helper()
	adapter, client := newKubeFixture(t)
	generation := &stubGeneration{}
	executor, err := NewExecutor(Options{Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, Generation: generation, BuildPollInterval: 100 * time.Millisecond, ObserveInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return executor, client, generation, newRecordingEmitter()
}

func buildCommand(action string) *platformv1.WorkerBuildCommand {
	return &platformv1.WorkerBuildCommand{BuildId: "build-1", AttemptId: testAttempt, WorkspaceId: testWorkspace, ApplicationId: testApplication, NodeId: "node-1", WorkerId: "worker-1", Action: action, StableJobName: kube.JobName(testAttempt), Repository: "registry.example/app", Tag: "build-1", Platform: kube.Platform, Dockerfile: "Dockerfile", ContextPath: ".", SourceGrant: &platformv1.WorkerSourceGrant{Url: "https://source.example/grants/one", Token: "SOURCE-TOKEN", Sha256: "sha256:" + strings.Repeat("b", 64)}, Registry: &platformv1.WorkerRegistryCredential{Origin: "https://registry.example", Username: "user", Password: []byte("pass")}}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 超时时转储全部 goroutine，帮助定位偶发的调度或阻塞问题。
	buffer := make([]byte, 1<<20)
	stackSize := runtime.Stack(buffer, true)
	t.Fatalf("等待条件超时\n%s", buffer[:stackSize])
}

// waitObservationOrDone 等待首条观察或 Deploy 结束；Deploy 提前失败时以真实错误
// 失败，避免把"goroutine 已带错误退出"误报成观察等待超时。成功路径由本函数
// 等待 Deploy 收尾并消费 done，调用方不得再次读取 done。
func waitObservationOrDone(t *testing.T, timeout time.Duration, done <-chan error, emitter *recordingEmitter, client *fake.Clientset) {
	t.Helper()
	failDeploy := func(err error) {
		// 转储 fake 客户端操作序列，定位归属校验失败发生在哪一步。
		var actions strings.Builder
		for _, action := range client.Actions() {
			actions.WriteString(action.GetVerb() + "/" + action.GetResource().Resource + "/" + action.GetSubresource() + "\n")
		}
		t.Fatalf("Deploy在发射观察前失败: %v\n最近操作:\n%s", err, actions.String())
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err != nil {
				failDeploy(err)
			}
			return
		default:
		}
		if len(emitter.observationsList()) >= 1 {
			// 观察已到；observeLoop 发射终态后立即结束，等待其收尾。
			select {
			case err := <-done:
				if err != nil {
					failDeploy(err)
				}
				return
			case <-time.After(timeout):
				buffer := make([]byte, 1<<20)
				stackSize := runtime.Stack(buffer, true)
				t.Fatalf("观察已到但Deploy未收尾\n%s", buffer[:stackSize])
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	buffer := make([]byte, 1<<20)
	stackSize := runtime.Stack(buffer, true)
	t.Fatalf("等待观察超时\n%s", buffer[:stackSize])
}

func TestBuildRejectsUnknownAction(t *testing.T) {
	executor, _, _, emitter := newExecutorFixture(t)
	command := buildCommand("RESTART")
	if err := executor.Build(context.Background(), command, false, emitter); err == nil {
		t.Fatal("未知动作必须被拒绝")
	}
}

func TestNewExecutorRequiresExplicitNamespaces(t *testing.T) {
	adapter, client := newKubeFixture(t)
	options := Options{Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, Generation: &stubGeneration{}}
	if _, err := NewExecutor(options); err == nil {
		t.Fatal("缺少运行命名空间必须拒绝")
	}
	options.RuntimeNamespace = testRuntimeNamespace
	if _, err := NewExecutor(options); err != nil {
		t.Fatalf("完整参数应可构造: %v", err)
	}
}

type stubGenerationClient struct {
	request *platformv1.WorkerGenerationRequest
}

func (c *stubGenerationClient) CheckGeneration(_ context.Context, request *platformv1.WorkerGenerationRequest) error {
	c.request = request
	return nil
}

func TestGenerationGuardForwardsRuntimeChange(t *testing.T) {
	client := &stubGenerationClient{}
	change := kube.RuntimeChange{Release: kube.Release{ID: "rel-1", WorkspaceID: testWorkspace, ApplicationID: testApplication, Placement: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}}, OperationID: "op-1", ExpectedGeneration: 3}
	if err := GenerationGuard(client).Check(context.Background(), change); err != nil {
		t.Fatal(err)
	}
	request := client.request
	if request == nil || request.WorkspaceId != change.Release.WorkspaceID || request.ApplicationId != change.Release.ApplicationID || request.OperationId != change.OperationID || request.Generation != change.ExpectedGeneration || request.ReleaseId != change.Release.ID || request.ClusterNodeUid != string(change.Release.Placement.UID) {
		t.Fatalf("守卫字段翻译不完整: %+v", request)
	}
}

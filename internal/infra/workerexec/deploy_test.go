package workerexec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// deployCommand 构造控制面下发的部署命令；HTTP/WORKER 两种运行类型覆盖
// Service/Ingress 创建与纯缩容两条路径。
func deployCommand(action, operationID string, generation int64, http bool) *platformv1.WorkerDeploymentCommand {
	config := &platformv1.RuntimeConfig{WorkspaceId: testWorkspace, ApplicationId: testApplication, Revision: 1, Confirmed: true, Resources: &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 512}}
	if http {
		config.Type = "HTTP"
		config.Port = 8080
		config.Probe = &platformv1.RuntimeProbe{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}
		config.Domains = []string{"app.example.com"}
	} else {
		config.Type = "WORKER"
	}
	return &platformv1.WorkerDeploymentCommand{WorkspaceId: testWorkspace, ApplicationId: testApplication, OperationId: operationID, ReleaseId: "release-1", Action: action, Generation: generation, ClusterNodeUid: testNodeUID, Repository: "registry.example/app", Digest: testAppDigest, Platform: "linux/amd64", Config: config, MaterializedVariables: map[string]string{}, MaterializedFiles: map[string]string{}}
}

// completeHTTPReadiness 模拟Deployment控制器收敛：创建受管ReplicaSet、当前
// 发布的Pod、Service端点与状态，全部取自Apply产出的真实模板标签/注解。
func completeHTTPReadiness(t *testing.T, client *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	deploymentName := expectedDeploymentName()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicaSet, err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs-1", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentName, UID: deployment.UID, Controller: boolPtr(true)}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods(testRuntimeNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), Annotations: copyLabelsForTest(deployment.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: boolPtr(true)}}}, Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: deployment.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: 0}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := client.CoreV1().Services(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.DiscoveryV1().EndpointSlices(testRuntimeNamespace).Create(ctx, &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice-1", Namespace: testRuntimeNamespace, Labels: map[string]string{"kubernetes.io/service-name": deploymentName}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: deploymentName, UID: service.UID, Controller: boolPtr(true)}}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: testRuntimeNamespace, Name: pod.Name, UID: pod.UID}, Addresses: []string{"10.1.2.3"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func copyLabelsForTest(source map[string]string) map[string]string {
	result := map[string]string{}
	for k, v := range source {
		result[k] = v
	}
	return result
}

// deployCommandWithReplicas builds a deployment command with an explicit
// desired replica count in the frozen runtime config (multi-replica tests).
func deployCommandWithReplicas(action, operationID string, generation int64, http bool, replicas int32) *platformv1.WorkerDeploymentCommand {
	command := deployCommand(action, operationID, generation, http)
	command.Config.Replicas = replicas
	return command
}

// TestRuntimeChangeMapsReplicasAndPlatform proves the deploy translation
// freezes replica count and platform into both the view and the release so
// every action path computes the identical snapshot fingerprint, and rejects
// unknown platforms fail-closed at translation time.
func TestRuntimeChangeMapsReplicasAndPlatform(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	change, material, err := executor.runtimeChange(deployCommandWithReplicas("DEPLOY", "operation-1", 1, false, 3))
	if err != nil {
		t.Fatal(err)
	}
	if material.View.Replicas != 3 || change.Release.Replicas != 3 {
		t.Fatalf("副本数必须同时进入冻结视图与发布快照: view=%d release=%d", material.View.Replicas, change.Release.Replicas)
	}
	// All action paths must build the identical release (fingerprint stability
	// across Apply / Observe / Start / Restart / Stop).
	for _, action := range []string{"DEPLOY", "START", "RESTART", "STOP", "RECONCILE"} {
		actionChange, actionMaterial, err := executor.runtimeChange(deployCommandWithReplicas(action, "operation-1", 1, false, 3))
		if err != nil {
			t.Fatalf("%s 翻译失败: %v", action, err)
		}
		if actionChange.Release.Replicas != 3 || actionMaterial.View.Replicas != 3 || actionChange.Release.Platform != change.Release.Platform || actionChange.Release.Image != change.Release.Image {
			t.Fatalf("%s 必须构造出完全一致的发布快照: %+v", action, actionChange.Release)
		}
	}
	// An omitted replica count normalizes to the default (1); commands also
	// carry a platform in the general case, so clear it to model the legacy
	// platform-less command shape.
	legacy := deployCommand("DEPLOY", "operation-1", 1, false)
	legacy.Platform = ""
	legacyChange, legacyMaterial, err := executor.runtimeChange(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if legacyChange.Release.Replicas != 1 || legacyMaterial.View.Replicas != 1 {
		t.Fatalf("缺省副本数必须归一化为1: release=%d view=%d", legacyChange.Release.Replicas, legacyMaterial.View.Replicas)
	}
	if legacyChange.Release.Platform != "" {
		t.Fatalf("旧命令不携带平台，必须保持空以维持历史指纹: %q", legacyChange.Release.Platform)
	}
	// Explicit platform canonicalizes into the release; unknown platforms fail closed.
	arm := deployCommand("DEPLOY", "operation-1", 1, false)
	arm.Platform = "linux/arm64"
	armChange, _, err := executor.runtimeChange(arm)
	if err != nil || armChange.Release.Platform != "linux/arm64" {
		t.Fatalf("arm64 平台必须原样冻结: %+v %v", armChange.Release, err)
	}
	bad := deployCommand("DEPLOY", "operation-1", 1, false)
	bad.Platform = "linux/riscv"
	if _, _, err := executor.runtimeChange(bad); err == nil {
		t.Fatal("不支持的运行平台必须失败关闭")
	}
}

func TestDeployHTTPCreatesDeploymentServiceAndObservation(t *testing.T) {
	executor, client, generation, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	if generation.callCount() == 0 {
		t.Fatal("写入前必须调用generation守卫")
	}
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 1 {
		t.Fatal("部署副本数应为1")
	}
	service, err := client.CoreV1().Services(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil || len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 80 {
		t.Fatalf("HTTP部署必须创建Service: %+v %v", service, err)
	}
	ingress, err := client.NetworkingV1().Ingresses(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil || len(ingress.Spec.Rules) != 1 || ingress.Spec.Rules[0].Host != "app.example.com" {
		t.Fatalf("HTTP部署必须创建入口: %+v %v", ingress, err)
	}
	completeHTTPReadiness(t, client)
	// Deploy 提前失败时观察永远不来；等待函数同时监视 done 并消费收尾。
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	observations := emitter.observationsList()
	last := observations[len(observations)-1]
	if last.Kind != "OBSERVED" {
		t.Fatalf("终态观察应为OBSERVED: %+v", last)
	}
	if last.DeploymentUid != string(deployment.UID) || last.PodUid != "uid-pod-1" {
		t.Fatalf("UID必须来自运行证据: %+v", last)
	}
	if !last.CorrectGeneration || !last.OldPodsGone || !last.ServiceEndpoints || last.ReadyReplicas != 1 || last.Replicas != 1 {
		t.Fatalf("观察字段映射不正确: %+v", last)
	}
	if last.Digest != testAppDigest {
		t.Fatalf("digest只在镜像ID证据匹配时回传: %+v", last)
	}
	if last.WorkspaceId != testWorkspace || last.ApplicationId != testApplication || last.OperationId != "operation-1" || last.ReleaseId != "release-1" || last.Generation != 1 || last.ClusterNodeUid != testNodeUID {
		t.Fatalf("身份字段映射不正确: %+v", last)
	}
	if last.CollectedUnixMilli <= 0 || last.Seq != int64(len(observations)) {
		t.Fatalf("采集时间与序号必须由真实证据/发射器决定: %+v", last)
	}
}

func TestDeployStopOnlyScalesToZero(t *testing.T) {
	executor, client, generation, emitter := newExecutorFixture(t)
	ctx := context.Background()
	change, material, err := executor.runtimeChange(deployCommand("DEPLOY", "operation-1", 1, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.runtime.Apply(ctx, change, material, kube.Route{}); err != nil {
		t.Fatal(err)
	}
	stop := deployCommand("STOP", "operation-stop", 2, false)
	if err := executor.Deploy(ctx, stop, false, emitter); err != nil {
		t.Fatalf("STOP返回错误: %v", err)
	}
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
		t.Fatalf("STOP只应缩容为0: %+v", deployment.Spec.Replicas)
	}
	observations := emitter.observationsList()
	if len(observations) != 1 {
		t.Fatalf("停止应立即收敛为单条终态观察: %+v", observations)
	}
	last := observations[0]
	if last.Kind != "STOPPED" || last.Replicas != 0 || last.ReadyReplicas != 0 || !last.OldPodsGone || !last.CorrectGeneration || last.Generation != 2 || last.OperationId != "operation-stop" {
		t.Fatalf("停止观察字段不正确: %+v", last)
	}
	if last.DeploymentUid != string(deployment.UID) || last.CollectedUnixMilli <= 0 || last.Seq != 1 {
		t.Fatalf("停止观察证据不完整: %+v", last)
	}
	if generation.callCount() < 2 {
		t.Fatal("STOP写入与观察前都必须经过generation守卫")
	}
}

func TestDeployRejectsSupersededGeneration(t *testing.T) {
	executor, client, generation, emitter := newExecutorFixture(t)
	generation.fail = errors.New("已被新generation替代")
	if err := executor.Deploy(context.Background(), deployCommand("DEPLOY", "operation-1", 1, false), false, emitter); err == nil {
		t.Fatal("守卫失败必须中止写入")
	}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{}); err == nil {
		t.Fatal("守卫失败后不得创建Deployment")
	}
	if len(emitter.observationsList()) != 0 {
		t.Fatal("失败执行不得发射观察")
	}
}

func TestDeployRejectsForeignNode(t *testing.T) {
	executor, client, generation, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, false)
	command.ClusterNodeUid = "other-node-uid"
	if err := executor.Deploy(context.Background(), command, false, emitter); err == nil {
		t.Fatal("跨节点部署必须拒绝")
	}
	if generation.callCount() != 0 {
		t.Fatal("拒绝路径不得触发守卫写入")
	}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{}); err == nil {
		t.Fatal("拒绝路径不得创建资源")
	}
}

func TestDeployRedeliveryDoesNotDuplicateTemplates(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, true, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	before := len(emitter.observationsList())
	// RECONCILE重投：kube适配器幂等语义下复用同一组模板，不重复创建。
	// fake的Update会整体替换对象并清空status（真实API不会），这里由后台
	// 协程模拟控制器持续维持status收敛，直到重投执行结束。
	keepReady := make(chan struct{})
	go func() {
		for {
			select {
			case <-keepReady:
				return
			default:
			}
			deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
			if err == nil {
				deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
				_, _ = client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(context.Background(), deployment, metav1.UpdateOptions{})
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	client.ClearActions()
	done = make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, true, emitter) }()
	waitFor(t, 2*time.Second, func() bool { return len(emitter.observationsList()) > before })
	if err := <-done; err != nil {
		close(keepReady)
		t.Fatalf("重投Deploy失败: %v", err)
	}
	close(keepReady)
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			t.Fatalf("重投不得重复创建模板: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	deployments, err := client.AppsV1().Deployments(testRuntimeNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(deployments.Items) != 1 {
		t.Fatalf("Deployment必须保持唯一: %d %v", len(deployments.Items), err)
	}
	services, err := client.CoreV1().Services(testRuntimeNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(services.Items) != 1 {
		t.Fatalf("Service必须保持唯一: %d %v", len(services.Items), err)
	}
	observations := emitter.observationsList()
	last := observations[len(observations)-1]
	if last.Kind != "OBSERVED" || last.Seq != int64(len(observations)) {
		t.Fatalf("重投也应收敛为OBSERVED且序号连续: %+v", last)
	}
}

// 控制面下发 https+tls_secret_name 时，入口必须携带 Ingress.Spec.TLS；
// Secret 名与域名为控制面汇聚后的当下绑定，worker 只如实装配。
func TestDeployTLSCommandWritesIngressTLS(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	command.Https = true
	command.TlsSecretName = "wildcard-example"
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	// Apply 按 Service→Ingress→Deployment 顺序落资源，先等 Deployment 避免窗口期。
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	ingress, err := client.NetworkingV1().Ingresses(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ingress.Spec.TLS) != 1 || ingress.Spec.TLS[0].SecretName != "wildcard-example" || !slices.Contains(ingress.Spec.TLS[0].Hosts, "app.example.com") {
		t.Fatalf("TLS命令必须生成Ingress.Spec.TLS: %+v", ingress.Spec.TLS)
	}
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
}

// 非 HTTPS 命令（存在未绑定或不一致域名）保持入口无 TLS，绝不猜测证书。
func TestDeployPlainCommandLeavesIngressWithoutTLS(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	// Apply 按 Service→Ingress→Deployment 顺序落资源，先等 Deployment 避免窗口期。
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	ingress, err := client.NetworkingV1().Ingresses(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ingress.Spec.TLS) != 0 {
		t.Fatalf("非HTTPS命令不得写入TLS: %+v", ingress.Spec.TLS)
	}
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
}

// Reconcile resumes observation without applying resources or using registry credentials.
func TestDeployReconcileActionResumesObservationWithoutRegistryOrApply(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	deployCmd := deployCommand("DEPLOY", "operation-1", 1, true)
	deployCmd.Registry = &platformv1.WorkerRegistryCredential{Origin: "https://registry.example", Username: "u", Password: []byte("p")}
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), deployCmd, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	executor.stopRuntimeCollector(testWorkspace, testApplication)

	// 模拟 worker 重启后控制面合成的 RECONCILE 命令：不携带任何仓库凭据。
	reconcileCmd := deployCommand("RECONCILE", "operation-1", 1, true)
	before := len(emitter.observationsList())
	client.ClearActions()
	if err := executor.Deploy(context.Background(), reconcileCmd, true, emitter); err != nil {
		t.Fatalf("无明文仓库凭据的 RECONCILE 恢复观察失败: %v", err)
	}
	obs := emitter.observationsList()
	if len(obs) <= before || obs[len(obs)-1].Kind != observationKindObserved {
		t.Fatalf("RECONCILE 应重新收敛到 OBSERVED，实际: %+v", obs[before:])
	}
	for _, action := range client.Actions() {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete":
			t.Fatalf("RECONCILE 观察恢复不得修改集群资源: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
}

// 直接镜像发布：命令携带完整引用与标签引用时，worker 不要求 digest，
// 观察证据按标签引用收敛；摘要钉住引用照旧回传 digest。
func TestDeployDirectImageCommandTranslatesAndConverges(t *testing.T) {
	executor, client, generation, emitter := newExecutorFixture(t)
	command := deployCommand("DEPLOY", "operation-1", 1, true)
	command.ImageRef = "nginx:alpine"
	command.Repository, command.Digest = "", ""
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Spec.Containers[0].Image != "nginx:alpine" {
		t.Fatalf("Deployment 必须使用命令下发的直接镜像引用: %s", deployment.Spec.Template.Spec.Containers[0].Image)
	}
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	observations := emitter.observationsList()
	last := observations[len(observations)-1]
	if last.Kind != observationKindObserved {
		t.Fatalf("标签直接镜像应收敛为 OBSERVED: %+v", last)
	}
	if last.Digest != "" {
		t.Fatalf("标签直接镜像不得回传 digest: %+v", last)
	}
	if generation.callCount() == 0 {
		t.Fatal("写入前必须调用generation守卫")
	}

	// 摘要钉住的直接镜像引用：观察在证据匹配时照旧回传 digest。
	executor2, client2, _, emitter2 := newExecutorFixture(t)
	pinned := deployCommand("DEPLOY", "operation-2", 1, true)
	pinned.ImageRef = "ghcr.io/org/app@" + testAppDigest
	pinned.Repository, pinned.Digest = "ghcr.io/org/app", testAppDigest
	done2 := make(chan error, 1)
	go func() { done2 <- executor2.Deploy(context.Background(), pinned, false, emitter2) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client2.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	completeHTTPReadiness(t, client2)
	waitObservationOrDone(t, 2*time.Second, done2, emitter2, client2)
	last2 := emitter2.observationsList()
	observed2 := last2[len(last2)-1]
	if observed2.Kind != observationKindObserved || observed2.Digest != testAppDigest {
		t.Fatalf("摘要钉住直接镜像应回传 digest 并收敛: %+v", observed2)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
	executor2.stopRuntimeCollector(testWorkspace, testApplication)
}

// tcpDeployCommand 构造 TCP 运行类型的部署命令：主端口 5432，附加内部端口
// metrics:9090，用于验证 ExtraPorts 翻译与纯内部 ClusterIP 暴露。
func tcpDeployCommand(action, operationID string, generation int64) *platformv1.WorkerDeploymentCommand {
	config := &platformv1.RuntimeConfig{WorkspaceId: testWorkspace, ApplicationId: testApplication, Revision: 1, Confirmed: true, Type: runtimeconfig.TypeTCP, Port: 5432, Resources: &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 512}}
	config.ExtraPorts = []*platformv1.RuntimePort{{Name: "metrics", Port: 9090}}
	return &platformv1.WorkerDeploymentCommand{WorkspaceId: testWorkspace, ApplicationId: testApplication, OperationId: operationID, ReleaseId: "release-1", Action: action, Generation: generation, ClusterNodeUid: testNodeUID, Repository: "registry.example/app", Digest: testAppDigest, Platform: "linux/amd64", Config: config, MaterializedVariables: map[string]string{}, MaterializedFiles: map[string]string{}}
}

// 部署命令的 Config.ExtraPorts 必须映射进冻结快照 View.ExtraPorts，供 kube
// 适配器装配附加 ClusterIP 端口。
func TestRuntimeChangeMapsExtraPorts(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	_, material, err := executor.runtimeChange(tcpDeployCommand("DEPLOY", "operation-1", 1))
	if err != nil {
		t.Fatal(err)
	}
	if material.View.Type != runtimeconfig.TypeTCP || len(material.View.ExtraPorts) != 1 || material.View.ExtraPorts[0].Name != "metrics" || material.View.ExtraPorts[0].Port != 9090 {
		t.Fatalf("部署命令必须映射ExtraPorts到冻结快照: type=%s extra=%+v", material.View.Type, material.View.ExtraPorts)
	}
}

// TCP 部署：主端口+附加端口进入容器与 Service，绝不创建 Ingress；端点就绪后
// 收敛 OBSERVED 且 ServiceEndpoints 为真（TCP 与 HTTP 一样核对端点证据）。
func TestDeployTCPCreatesServiceWithoutIngress(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	command := tcpDeployCommand("DEPLOY", "operation-1", 1)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ports := deployment.Spec.Template.Spec.Containers[0].Ports
	if len(ports) != 2 || ports[0].Name != "tcp" || ports[0].ContainerPort != 5432 || ports[1].Name != "metrics" || ports[1].ContainerPort != 9090 {
		t.Fatalf("TCP容器端口必须含主端口与附加端口: %+v", ports)
	}
	service, err := client.CoreV1().Services(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil || len(service.Spec.Ports) != 2 || service.Spec.Ports[0].Port != 5432 || service.Spec.Ports[1].Port != 9090 || service.Spec.Ports[1].TargetPort.StrVal != "metrics" {
		t.Fatalf("TCP部署必须创建含附加端口的ClusterIP Service: %+v %v", service, err)
	}
	if _, err := client.NetworkingV1().Ingresses(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("TCP服务不得创建Ingress: %v", err)
	}
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	observations := emitter.observationsList()
	last := observations[len(observations)-1]
	if last.Kind != observationKindObserved || !last.ServiceEndpoints || last.PodUid != "uid-pod-1" {
		t.Fatalf("TCP部署应收敛OBSERVED且端点唯一匹配: %+v", last)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
}

// completeWorkerReadiness 模拟 WORKER 类型 Deployment 控制器收敛：无 Service
// 与端点，仅受管 ReplicaSet、当前发布 Pod 与状态字段。
func completeWorkerReadiness(t *testing.T, client *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	deploymentName := expectedDeploymentName()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicaSet, err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs-1", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentName, UID: deployment.UID, Controller: boolPtr(true)}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CoreV1().Pods(testRuntimeNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), Annotations: copyLabelsForTest(deployment.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: boolPtr(true)}}}, Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: deployment.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: 0}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// 收敛后持久采集器按 HeartbeatInterval 周期重发观察心跳：控制面 last_observed_at
// 持续新鲜，健康应用不再被 MarkStale 翻成「状态未知」。lastHeartbeat 从采集
// 循环启动起算，快速测试默认 30s 间隔不会看到多余心跳；本测试显式配置 20ms
// 使每个成功观察间隔（100ms）都产生一条心跳，可确定性断言。
func TestRuntimeCollectorEmitsPeriodicHeartbeats(t *testing.T) {
	adapter, client := newKubeFixture(t)
	executor, err := NewExecutor(Options{Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, Generation: &stubGeneration{}, BuildPollInterval: 100 * time.Millisecond, ObserveInterval: 100 * time.Millisecond, HeartbeatInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(executor.StopAllCollectors)
	emitter := newRecordingEmitter()
	command := deployCommand("DEPLOY", "operation-1", 1, false)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	completeWorkerReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	before := len(emitter.observationsList())
	// observeLoop 已退出；采集器继续在每个成功观察间隔重发心跳。
	waitFor(t, 2*time.Second, func() bool { return len(emitter.observationsList()) >= before+3 })
	executor.stopRuntimeCollector(testWorkspace, testApplication)
	for _, obs := range emitter.observationsList()[before:] {
		if obs.Kind != observationKindObserved {
			t.Fatalf("健康Pod的心跳应为OBSERVED: %+v", obs)
		}
		if obs.OperationId != "operation-1" || obs.Generation != 1 || obs.ReleaseId != "release-1" {
			t.Fatalf("心跳身份必须来自原命令: %+v", obs)
		}
	}
}

// Deployment 消失（应用被删除）时持久采集器必须补报 LOST 并自停：控制面把
// 运行态纠正为未知，而不是停留在最后一条陈旧观察。默认 HeartbeatInterval=30s
// 下快速测试不会看到心跳，LOST 是唯一新增观察。
func TestRuntimeCollectorEmitsLostWhenDeploymentDisappears(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	t.Cleanup(executor.StopAllCollectors)
	command := deployCommand("DEPLOY", "operation-1", 1, false)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	completeWorkerReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	before := len(emitter.observationsList())
	if err := client.AppsV1().Deployments(testRuntimeNamespace).Delete(context.Background(), deploymentName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return len(emitter.observationsList()) > before })
	observations := emitter.observationsList()
	if len(observations) != before+1 {
		t.Fatalf("LOST 之后不应有额外观察: before=%d got=%d", before, len(observations))
	}
	lost := observations[len(observations)-1]
	if lost.Kind != observationKindLost {
		t.Fatalf("Deployment消失后应上报LOST: %+v", lost)
	}
	waitFor(t, 2*time.Second, func() bool { return executor.collectorHandle(testWorkspace, testApplication) == nil })
}

// TestProgressDeadlineExceededDetectsSpaceNamespaceDeployment proves the
// deadline check looks up the deployment in prod-<space_slug> by its
// <app_name>-default name: before the fix the lookup ran against the legacy
// fixed namespace and ID-derived name and never found the deployment, so the
// release hung in WAITING_READY forever.
func TestProgressDeadlineExceededDetectsSpaceNamespaceDeployment(t *testing.T) {
	executor, client, _, _ := newExecutorFixture(t)
	change := kube.RuntimeChange{Release: kube.Release{ID: "release-1", WorkspaceID: testWorkspace, ApplicationID: testApplication, SpaceSlug: "team", AppName: "demo-app", Image: testAppImage, ConfigRevision: 1, Placement: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}}, OperationID: "operation-1", ExpectedGeneration: 1}
	namespace := kube.RuntimeNamespaceFor("team")
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: kube.DeployedName("demo-app"), Namespace: namespace, UID: types.UID("deploy-uid"),
		Labels: map[string]string{kube.LabelManaged: "worker", kube.LabelGeneration: "1", kube.LabelOperation: "operation-1", kube.LabelRelease: "release-1"},
	}, Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}}}
	if _, err := client.AppsV1().Deployments(namespace).Create(context.Background(), deployment, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The test fixture reactor reassigns UIDs on create; read back the stored
	// object and key the evidence to the UID the fake actually persisted.
	stored, err := client.AppsV1().Deployments(namespace).Get(context.Background(), kube.DeployedName("demo-app"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !executor.progressDeadlineExceeded(context.Background(), change, kube.RuntimeEvidence{DeploymentUID: stored.UID}) {
		t.Fatal("prod-<space> 中的 ProgressDeadlineExceeded 未被识别为 FAILED")
	}
	// Legacy commands without space/app names keep falling back to the
	// installed fixed namespace and ID-derived deployment name.
	legacyChange := change
	legacyChange.Release.SpaceSlug, legacyChange.Release.AppName = "", ""
	legacy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: expectedDeploymentName(), Namespace: testRuntimeNamespace, UID: types.UID("legacy-uid"),
		Labels: map[string]string{kube.LabelManaged: "worker", kube.LabelGeneration: "1", kube.LabelOperation: "operation-1", kube.LabelRelease: "release-1"},
	}, Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}}}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).Create(context.Background(), legacy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	legacyStored, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !executor.progressDeadlineExceeded(context.Background(), legacyChange, kube.RuntimeEvidence{DeploymentUID: legacyStored.UID}) {
		t.Fatal("旧命令的 ProgressDeadlineExceeded 未被识别为 FAILED")
	}
	// Evidence pointing at a different UID must never report failure.
	if executor.progressDeadlineExceeded(context.Background(), change, kube.RuntimeEvidence{DeploymentUID: types.UID("other-uid")}) {
		t.Fatal("UID不一致时不得上报失败")
	}
}

// completeWorkerReadinessReplicas simulates Deployment controller convergence
// for an n-replica worker release: one managed ReplicaSet, n ready pods of the
// current release, and matching status fields.
func completeWorkerReadinessReplicas(t *testing.T, client *fake.Clientset, n int32) {
	t.Helper()
	ctx := context.Background()
	deploymentName := expectedDeploymentName()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicaSet, err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs-1", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentName, UID: deployment.UID, Controller: boolPtr(true)}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := int32(1); i <= n; i++ {
		_, err := client.CoreV1().Pods(testRuntimeNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), Annotations: copyLabelsForTest(deployment.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: boolPtr(true)}}}, Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: deployment.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: 0}}}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n, AvailableReplicas: n}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// completeWorkerGateReplicas only fixes the Deployment status fields for an
// n-replica release; pods must already exist (used by sidecar tests that
// create pods through startRuntimePod).
func completeWorkerGateReplicas(t *testing.T, client *fake.Clientset, n int32) {
	t.Helper()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n, AvailableReplicas: n}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(context.Background(), deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Deploy with Config.Replicas = 3 creates a 3-replica Deployment with the
// rolling-update strategy and converges to OBSERVED with Replicas: 3,
// ReadyReplicas: 3 once all three pods are ready.
func TestDeployMultiReplicaCreatesThreeReplicaDeploymentAndObserves(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	command := deployCommandWithReplicas("DEPLOY", "operation-1", 1, false, 3)
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), command, false, emitter) }()
	deploymentName := expectedDeploymentName()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
		return err == nil
	})
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 {
		t.Fatalf("部署副本数应为3: %+v", deployment.Spec.Replicas)
	}
	if deployment.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType {
		t.Fatalf("无卷多副本应用必须使用滚动更新策略: %+v", deployment.Spec.Strategy)
	}
	completeWorkerReadinessReplicas(t, client, 3)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	observations := emitter.observationsList()
	last := observations[len(observations)-1]
	if last.Kind != observationKindObserved || last.Replicas != 3 || last.ReadyReplicas != 3 {
		t.Fatalf("三副本部署应收敛为OBSERVED且上报3/3副本: %+v", last)
	}
	if last.PodUid == "" {
		t.Fatalf("就绪Pod证据必须存在: %+v", last)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
}

// STOP scales a 3-replica app to 0; START must scale back to the release's
// frozen replica count (3), not collapse to 1.
func TestDeployStopThenStartScalesBackToThreeReplicas(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	t.Cleanup(executor.StopAllCollectors)
	ctx := context.Background()
	change, material, err := executor.runtimeChange(deployCommandWithReplicas("DEPLOY", "operation-1", 1, false, 3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.runtime.Apply(ctx, change, material, kube.Route{}); err != nil {
		t.Fatal(err)
	}
	stop := deployCommandWithReplicas("STOP", "operation-stop", 2, false, 3)
	if err := executor.Deploy(ctx, stop, false, emitter); err != nil {
		t.Fatalf("STOP返回错误: %v", err)
	}
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
	if err != nil || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
		t.Fatalf("STOP只应缩容为0: %+v %v", deployment.Spec.Replicas, err)
	}
	start := deployCommandWithReplicas("START", "operation-start", 3, false, 3)
	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(startCtx, start, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), expectedDeploymentName(), metav1.GetOptions{})
		return err == nil && deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 3
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("START观察循环应随ctx取消退出: %v", err)
	}
	executor.stopRuntimeCollector(testWorkspace, testApplication)
}

// seedHistoricalReleaseObject creates one release-scoped ConfigMap or Secret
// in the runtime namespace with the worker-managed owner labels.
func seedHistoricalReleaseObject(t *testing.T, client *fake.Clientset, kind, name, release string, generation int64) {
	t.Helper()
	labels := map[string]string{kube.LabelManaged: "worker", kube.LabelWorkspace: testWorkspace, kube.LabelApplication: testApplication, kube.LabelDeployment: "default", kube.LabelNodeUID: testNodeUID, kube.LabelRelease: release, kube.LabelGeneration: strconv.FormatInt(generation, 10)}
	metadata := metav1.ObjectMeta{Name: name, Namespace: testRuntimeNamespace, ResourceVersion: "42", Labels: labels}
	var err error
	if kind == "configmap" {
		_, err = client.CoreV1().ConfigMaps(testRuntimeNamespace).Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metadata}, metav1.CreateOptions{})
	} else {
		_, err = client.CoreV1().Secrets(testRuntimeNamespace).Create(context.Background(), &corev1.Secret{ObjectMeta: metadata, Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// expectHistoricalObject asserts a seeded historical object's presence.
func expectHistoricalObject(t *testing.T, client *fake.Clientset, kind, name string, present bool) {
	t.Helper()
	ctx := context.Background()
	var err error
	if kind == "configmap" {
		_, err = client.CoreV1().ConfigMaps(testRuntimeNamespace).Get(ctx, name, metav1.GetOptions{})
	} else {
		_, err = client.CoreV1().Secrets(testRuntimeNamespace).Get(ctx, name, metav1.GetOptions{})
	}
	if present && err != nil {
		t.Fatalf("%s 应保留: %v", name, err)
	}
	if !present && !apierrors.IsNotFound(err) {
		t.Fatalf("%s 应已删除: %v", name, err)
	}
}

// After DEPLOY/ROLLBACK converge to OBSERVED, release-scoped ConfigMaps and
// Secrets of the oldest historical releases are garbage-collected (current +
// newest DefaultKeepHistoricalReleases retained); the terminal observation is
// never delayed by the pruning.
func TestDeployPrunesHistoricalReleasesAfterObserved(t *testing.T) {
	for _, action := range []string{"DEPLOY", "ROLLBACK"} {
		t.Run(action, func(t *testing.T) {
			executor, client, _, emitter := newExecutorFixture(t)
			ctx := context.Background()
			command := deployCommand(action, "operation-1", 9, true)
			for generation := int64(1); generation <= 7; generation++ {
				seedHistoricalReleaseObject(t, client, "configmap", fmt.Sprintf("cm-hist-%d", generation), fmt.Sprintf("release-old-%d", generation), generation)
				seedHistoricalReleaseObject(t, client, "secret", fmt.Sprintf("sec-hist-%d", generation), fmt.Sprintf("release-old-%d", generation), generation)
			}
			done := make(chan error, 1)
			go func() { done <- executor.Deploy(ctx, command, false, emitter) }()
			waitFor(t, 2*time.Second, func() bool {
				_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
				return err == nil
			})
			completeHTTPReadiness(t, client)
			waitObservationOrDone(t, 2*time.Second, done, emitter, client)
			observations := emitter.observationsList()
			if last := observations[len(observations)-1]; last.Kind != "OBSERVED" {
				t.Fatalf("终态观察应为OBSERVED: %+v", last)
			}
			// Generations 1-2 (oldest two of seven historical releases) are
			// pruned; 3-7 stay within the default retention window.
			for _, name := range []string{"cm-hist-1", "sec-hist-1", "cm-hist-2", "sec-hist-2"} {
				kind := "configmap"
				if strings.HasPrefix(name, "sec-") {
					kind = "secret"
				}
				expectHistoricalObject(t, client, kind, name, false)
			}
			for generation := int64(3); generation <= 7; generation++ {
				expectHistoricalObject(t, client, "configmap", fmt.Sprintf("cm-hist-%d", generation), true)
				expectHistoricalObject(t, client, "secret", fmt.Sprintf("sec-hist-%d", generation), true)
			}
		})
	}
}

// A pruning API failure must never fail Deploy or suppress the OBSERVED
// terminal state; historical objects simply survive until the next deploy.
func TestDeployObservedSurvivesPruneFailure(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	ctx := context.Background()
	client.PrependReactor("list", "configmaps", func(ktesting.Action) (bool, kruntime.Object, error) {
		return true, nil, errors.New("api offline")
	})
	command := deployCommand("DEPLOY", "operation-1", 9, true)
	for generation := int64(1); generation <= 7; generation++ {
		seedHistoricalReleaseObject(t, client, "configmap", fmt.Sprintf("cm-hist-%d", generation), fmt.Sprintf("release-old-%d", generation), generation)
	}
	done := make(chan error, 1)
	go func() { done <- executor.Deploy(ctx, command, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
		return err == nil
	})
	completeHTTPReadiness(t, client)
	waitObservationOrDone(t, 2*time.Second, done, emitter, client)
	observations := emitter.observationsList()
	if last := observations[len(observations)-1]; last.Kind != "OBSERVED" {
		t.Fatalf("终态观察应为OBSERVED: %+v", last)
	}
	for generation := int64(1); generation <= 7; generation++ {
		expectHistoricalObject(t, client, "configmap", fmt.Sprintf("cm-hist-%d", generation), true)
	}
}

// STOP converges to STOPPED without ever touching historical release objects.
func TestDeployStopDoesNotPruneHistoricalReleases(t *testing.T) {
	executor, client, _, emitter := newExecutorFixture(t)
	ctx := context.Background()
	change, material, err := executor.runtimeChange(deployCommand("DEPLOY", "operation-1", 1, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.runtime.Apply(ctx, change, material, kube.Route{}); err != nil {
		t.Fatal(err)
	}
	seedHistoricalReleaseObject(t, client, "configmap", "cm-hist-1", "release-old-1", 1)
	seedHistoricalReleaseObject(t, client, "secret", "sec-hist-1", "release-old-1", 1)
	if err := executor.Deploy(ctx, deployCommand("STOP", "operation-stop", 2, false), false, emitter); err != nil {
		t.Fatalf("STOP返回错误: %v", err)
	}
	observations := emitter.observationsList()
	if last := observations[len(observations)-1]; last.Kind != "STOPPED" {
		t.Fatalf("停止终态应为STOPPED: %+v", last)
	}
	expectHistoricalObject(t, client, "configmap", "cm-hist-1", true)
	expectHistoricalObject(t, client, "secret", "sec-hist-1", true)
}

// expectedDeploymentName mirrors kube.DeployedNameForRelease for the fixture
// commands: they carry no AppName, so the base name is ID-derived and the
// deployment slot normalizes to the built-in "default".
func expectedDeploymentName() string {
	return kube.DeployedNameFor(kube.AppName(testApplication), "default")
}

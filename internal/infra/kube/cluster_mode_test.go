package kube

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func clusterFixture(t *testing.T, extraNodes ...*corev1.Node) (*Adapter, *fake.Clientset) {
	t.Helper()
	kubeSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster-kube-system-uid"}}
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "server-1", UID: "node-1-uid"},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	objects := []kruntime.Object{kubeSystem, node1}
	for _, n := range extraNodes {
		objects = append(objects, n)
	}
	client := fake.NewClientset(objects...)
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject()
		if m, ok := object.(metav1.Object); ok {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		return false, nil, nil
	})
	a, err := New(client, Config{
		Node:             NodeTarget{Name: "cluster", UID: "cluster-kube-system-uid"},
		BuildNamespace:   "build",
		RuntimeNamespace: "runtime",
		BuildDeadline:    time.Minute,
		StorageClass:     "local-path",
		IngressClass:     "traefik",
		Installed: InstalledCapabilities{
			Build: true, Runtime: true, Ingress: true, Metrics: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, client
}

func TestClusterSchedulesViaKubeSchedulerAndObservesAnyNode(t *testing.T) {
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-2", UID: "node-2-uid"},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	a, client := clusterFixture(t, node2)
	r, err := a.Runtime(guardFunc(func(context.Context, RuntimeChange) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	c := change(a)
	m := materialized(c, false)
	m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}

	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatalf("集群级 Apply 失败: %v", err)
	}

	dep, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Template.Spec.NodeName != "" {
		t.Fatalf("集群级模式不得硬编码 NodeName，实际: %q", dep.Spec.Template.Spec.NodeName)
	}
	if dep.Spec.Template.Spec.NodeSelector["kubernetes.io/os"] != "linux" || dep.Spec.Template.Spec.NodeSelector["kubernetes.io/arch"] != "amd64" {
		t.Fatalf("集群级模式应通过 NodeSelector 约束 linux/amd64: %+v", dep.Spec.Template.Spec.NodeSelector)
	}
	pvcs, err := client.CoreV1().PersistentVolumeClaims("runtime").List(ctx, metav1.ListOptions{})
	if err != nil || len(pvcs.Items) != 1 {
		t.Fatalf("应创建 1 个 PVC: %v %d", err, len(pvcs.Items))
	}
	if pvcs.Items[0].Annotations["volume.kubernetes.io/selected-node"] != "" {
		t.Fatalf("集群级模式 PVC 不得预写 selected-node，实际: %+v", pvcs.Items[0].Annotations)
	}

	dep.Status = appsv1.DeploymentStatus{
		ObservedGeneration: dep.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		ReadyReplicas:      1,
		AvailableReplicas:  1,
	}
	if _, err := client.AppsV1().Deployments("runtime").UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// 模拟 kube-scheduler 把 Pod 调度到了新加入的 agent-2 节点：Observe 必须正常识别并报告就绪。
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            dep.Name + "-rs1",
			Namespace:       "runtime",
			UID:             "rs-uid-1",
			Labels:          copyLabels(dep.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: ptr(true)}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            dep.Name + "-pod1",
			Namespace:       "runtime",
			UID:             "pod-uid-agent2",
			Labels:          copyLabels(dep.Spec.Template.Labels),
			Annotations:     copyLabels(dep.Spec.Template.Annotations),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}},
		},
		Spec: corev1.PodSpec{NodeName: "agent-2", Containers: []corev1.Container{{Name: "app", Image: c.Release.Image}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + c.Release.Image, Ready: true}},
		},
	}
	_ = client.Tracker().Add(rs)
	_ = client.Tracker().Add(pod)

	evidence, err := r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil {
		t.Fatalf("集群级 Observe 跨节点 Pod 失败: %v", err)
	}
	if !evidence.Ready || !evidence.OldPodsExited || len(evidence.Pods) != 1 || evidence.Pods[0].UID != pod.UID {
		t.Fatalf("集群级 Observe 应确认新节点上的 Pod 就绪: %+v", evidence)
	}
}

func TestClusterRejectsWhenNoSchedulableNode(t *testing.T) {
	a, client := clusterFixture(t)
	node, err := client.CoreV1().Nodes().Get(ctx, "server-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Spec.Unschedulable = true
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.checkNode(ctx, a.config.Node); err == nil {
		t.Fatal("集群无可用调度节点时必须拒绝")
	}
}

func TestClusterScopeMetricsScrapesAllReadyNodes(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics/resource" || r.Header.Get("Authorization") != "Bearer cluster-token" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprint(w, `# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="prod-alpha",pod="pod-a",container="app"} 12
container_cpu_usage_seconds_total{namespace="prod-beta",pod="pod-b",container="app"} 25
# TYPE container_start_time_seconds gauge
container_start_time_seconds{namespace="prod-alpha",pod="pod-a",container="app"} 100
container_start_time_seconds{namespace="prod-beta",pod="pod-b",container="app"} 100
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="prod-alpha",pod="pod-a",container="app"} 4096
container_memory_working_set_bytes{namespace="prod-beta",pod="pod-b",container="app"} 8192
`)
	}))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}

	a, client := clusterFixture(t)
	node1, _ := client.CoreV1().Nodes().Get(ctx, "server-1", metav1.GetOptions{})
	node1.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: parsed.Hostname()}}
	_, _ = client.CoreV1().Nodes().Update(ctx, node1, metav1.UpdateOptions{})
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-2", UID: "node-2-uid"},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: parsed.Hostname()}},
		},
	}
	_ = client.Tracker().Add(node2)

	baseLabelsA := labelsFor("ws-a", "app-a", a.config.Node.UID)
	baseLabelsA[LabelRelease] = "rel-a"
	baseLabelsB := labelsFor("ws-b", "app-b", a.config.Node.UID)
	baseLabelsB[LabelRelease] = "rel-b"
	_ = client.Tracker().Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "prod-alpha", UID: "uid-a", Labels: baseLabelsA},
		Spec:       corev1.PodSpec{NodeName: "server-1"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	})
	_ = client.Tracker().Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "prod-beta", UID: "uid-b", Labels: baseLabelsB},
		Spec:       corev1.PodSpec{NodeName: "agent-2"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	})

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	collector, err := a.Metrics(MetricsConfig{KubeletPort: port, CAData: ca, BearerToken: "cluster-token"})
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()

	samples, err := collector.Collect(ctx)
	if err != nil {
		t.Fatalf("集群级指标采集失败: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("应同时采到两个不同节点上的 2 个受管 Pod 指标，实际: %+v", samples)
	}
}

func TestIngressCertResolverAutoACMEAndExplicitSecretPrecedence(t *testing.T) {
	a, client := clusterFixture(t)
	a.config.IngressCertResolver = "letsencrypt"
	r, err := a.Runtime(guardFunc(func(context.Context, RuntimeChange) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	c := change(a)
	m := materialized(c, true)

	// 未显式绑定预置 Secret 时，应自动注入 Traefik ACME 注解。
	if _, err := r.Apply(ctx, c, m, Route{Hosts: []string{"demo-abcdef.apps.example.com"}}); err != nil {
		t.Fatalf("自动 ACME Apply 失败: %v", err)
	}
	ing, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ing.Annotations["traefik.ingress.kubernetes.io/router.tls"] != "true" ||
		ing.Annotations["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "letsencrypt" ||
		ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != "web,websecure" {
		t.Fatalf("未注入预期的 Traefik ACME 注解: %+v", ing.Annotations)
	}
	if len(ing.Spec.TLS) != 0 {
		t.Fatalf("自动 ACME 模式不应填写静态 Spec.TLS: %+v", ing.Spec.TLS)
	}

	// 显式绑定预置 TLS Secret 时，应优先使用 Spec.TLS 而不注入 certresolver。
	c.ExpectedGeneration = 2
	c.OperationID = "operation-2"
	if _, err := r.Apply(ctx, c, m, Route{Hosts: []string{"demo-abcdef.apps.example.com"}, HTTPS: true, TLSSecretName: "custom-tls"}); err != nil {
		t.Fatalf("显式 TLS Secret Apply 失败: %v", err)
	}
	ing, err = client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ing.Annotations["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "" {
		t.Fatalf("显式 TLS Secret 不应残留 certresolver 注解: %+v", ing.Annotations)
	}
	if len(ing.Spec.TLS) != 1 || ing.Spec.TLS[0].SecretName != "custom-tls" {
		t.Fatalf("显式 TLS Secret 未生效: %+v", ing.Spec.TLS)
	}

	// 非法 resolver 名称必须被拒绝。
	if _, err := New(client, Config{
		Node: a.config.Node, BuildNamespace: "build", RuntimeNamespace: "runtime",
		IngressCertResolver: "bad resolver!",
	}); err == nil {
		t.Fatal("非法 IngressCertResolver 必须被拒绝")
	}
}

// Multi-arch scheduling in cluster mode: an explicit release platform must
// translate into os/arch nodeSelector constraints (arm64 releases schedule on
// arm64 nodes), unknown platforms fail closed, and the pod-mode build path
// accepts linux/arm64 tasks and schedules their Job pods accordingly.
func TestClusterMultiArchScheduling(t *testing.T) {
	a, client := clusterFixture(t)
	r, err := a.Runtime(guardFunc(func(context.Context, RuntimeChange) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	c := change(a)
	m := materialized(c, false)
	c.Release.Platform = "linux/arm64"
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatalf("arm64 集群级 Apply 失败: %v", err)
	}
	dep, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Template.Spec.NodeName != "" {
		t.Fatalf("集群级模式不得硬编码 NodeName: %q", dep.Spec.Template.Spec.NodeName)
	}
	sel := dep.Spec.Template.Spec.NodeSelector
	if sel["kubernetes.io/os"] != "linux" || sel["kubernetes.io/arch"] != "arm64" {
		t.Fatalf("arm64 发布必须通过 NodeSelector 约束: %+v", sel)
	}
	// Unknown platforms are rejected fail-closed before any cluster write.
	bad := change(a)
	bad.Release.Platform = "linux/riscv"
	bad.ExpectedGeneration, bad.OperationID = 2, "operation-2"
	if _, err := r.Apply(ctx, bad, materialized(bad, false), Route{}); err == nil {
		t.Fatal("未知运行平台必须失败关闭")
	}
}

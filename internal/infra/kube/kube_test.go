package kube

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

var ctx = context.Background()

const image = "registry.example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fixture(t *testing.T) (*Adapter, *fake.Clientset, BuildTask) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node-uid"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	client := fake.NewClientset(node)
	// fake不会运行API admission/controller；UID只为适配逻辑测试显式模拟，不是集群验收。
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject()
		if m, ok := object.(metav1.Object); ok {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		return false, nil, nil
	})
	a, err := New(client, Config{Node: NodeTarget{"worker", "node-uid"}, BuildNamespace: "build", RuntimeNamespace: "runtime", BuildDeadline: time.Minute, StorageClass: "local-path", IngressClass: "traefik", Installed: InstalledCapabilities{Build: true, Runtime: true, Ingress: true, Metrics: true, RunnerImage: image, BuildKitImage: image}})
	if err != nil {
		t.Fatal(err)
	}
	task := BuildTask{AttemptID: "attempt-1", WorkspaceID: "ws-1", ApplicationID: "app-1", Node: a.config.Node, Platform: Platform, Source: SourceGrant{URI: "https://source.example/grants/one", ArchiveSHA256: "sha256:" + strings.Repeat("b", 64), MaxBytes: 1024, Token: []byte("SOURCE-TOKEN")}, ImageTag: "registry.example/app:build-1", Dockerfile: "Dockerfile", Context: ".", RegistryDockerConfig: []byte(`{"auths":{"registry.example":{"auth":"REGISTRY-CREDENTIAL"}}}`), Secrets: []BuildSecret{{ID: "npm", Version: "v1", Value: []byte("BUILD-SECRET")}}, BuildArgs: map[string]string{"MODE": "value; not shell"}}
	task.JobName = JobName(task.AttemptID)
	task.StableJobName = task.JobName
	return a, client, task
}
func change(a *Adapter) RuntimeChange {
	return RuntimeChange{Release: Release{ID: "release-1", WorkspaceID: "ws-1", ApplicationID: "app-1", Image: image, ConfigRevision: 1, Placement: a.config.Node}, OperationID: "operation-1", ExpectedGeneration: 1}
}
func materialized(c RuntimeChange, http bool) runtimeconfig.Materialized {
	input := runtimeconfig.DefaultInput()
	if !http {
		input.Type = runtimeconfig.TypeWorker
		input.Port = 0
		input.Probe = runtimeconfig.Probe{}
	}
	return runtimeconfig.Materialized{View: runtimeconfig.View{WorkspaceID: c.Release.WorkspaceID, ApplicationID: c.Release.ApplicationID, Revision: 1, Confirmed: true, Type: input.Type, Port: input.Port, Probe: input.Probe, Resources: input.Resources, Command: []string{"/app/server"}, Args: []string{"literal; echo no-shell"}, Variables: []runtimeconfig.Variable{{Name: "PUBLIC", Value: "public", Configured: true}, {Name: "PASSWORD", Sensitive: true, Configured: true}}, Files: []runtimeconfig.ConfigFile{{Path: "/etc/app/config", Configured: true}, {Path: "/etc/app/token", Sensitive: true, Configured: true}}}, Variables: map[string]string{"PUBLIC": "public", "PASSWORD": "RUNTIME-SECRET"}, Files: map[string]string{"/etc/app/config": "ordinary", "/etc/app/token": "FILE-SECRET"}}
}

type guardFunc func(context.Context, RuntimeChange) error

func (f guardFunc) Check(ctx context.Context, c RuntimeChange) error { return f(ctx, c) }
func runtimeFixture(t *testing.T) (*Runtime, *fake.Clientset, RuntimeChange, runtimeconfig.Materialized) {
	a, client, _ := fixture(t)
	r, err := a.Runtime(guardFunc(func(context.Context, RuntimeChange) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	c := change(a)
	return r, client, c, materialized(c, false)
}
func assertRestricted(t *testing.T, p corev1.PodSpec) {
	t.Helper()
	if p.HostNetwork || p.HostPID || p.HostIPC || p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken || p.SecurityContext == nil || p.SecurityContext.RunAsNonRoot == nil || !*p.SecurityContext.RunAsNonRoot {
		t.Fatal("Pod隔离约束缺失")
	}
	for _, v := range p.Volumes {
		if v.HostPath != nil {
			t.Fatal("禁止hostPath")
		}
		if v.EmptyDir != nil && (v.EmptyDir.SizeLimit == nil || v.EmptyDir.SizeLimit.Sign() <= 0) {
			t.Fatal("emptyDir必须有界")
		}
	}
	for _, c := range append(p.InitContainers, p.Containers...) {
		s := c.SecurityContext
		if s == nil || s.Privileged == nil || *s.Privileged || s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation || s.Capabilities == nil || len(s.Capabilities.Drop) != 1 || s.Capabilities.Drop[0] != "ALL" || s.AppArmorProfile.Type != corev1.AppArmorProfileTypeRuntimeDefault {
			t.Fatal("容器安全约束缺失")
		}
		if len(c.Resources.Limits) < 3 {
			t.Fatal("资源上限缺失")
		}
	}
}
func TestBuildRunSpecSecretsAndIdempotency(t *testing.T) {
	a, client, task := fixture(t)
	e, err := a.Run(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if !e.Found || e.JobUID == "" {
		t.Fatal(e)
	}
	job, err := client.BatchV1().Jobs("build").Get(ctx, task.JobName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertRestricted(t, job.Spec.Template.Spec)
	if *job.Spec.BackoffLimit != 0 || job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever || *job.Spec.ActiveDeadlineSeconds != 60 || job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != defaultBuildJobTTLSeconds {
		t.Fatal("Job生命周期配置")
	}
	data, _ := json.Marshal(job)
	for _, secret := range []string{"SOURCE-TOKEN", "REGISTRY-CREDENTIAL", "BUILD-SECRET"} {
		if strings.Contains(string(data), secret) {
			t.Fatal("秘密进入Pod对象")
		}
	}
	build := job.Spec.Template.Spec.Containers[0]
	if build.Command[0] != "/usr/local/bin/yumme-runner" || !strings.Contains(strings.Join(build.Args, "|"), "--secret=id=npm,src=/run/build-auth/secret-0") {
		t.Fatal(build.Args)
	}
	for _, mount := range build.VolumeMounts {
		if mount.Name == "source-auth" {
			t.Fatal("构建容器不得访问源码下载令牌")
		}
	}
	secret, err := client.CoreV1().Secrets("build").Get(ctx, task.JobName+"-auth", metav1.GetOptions{})
	if err != nil || string(secret.Data["source-token"]) != "SOURCE-TOKEN" || string(secret.Data["secret-0"]) != "BUILD-SECRET" {
		t.Fatal(secret, err)
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].APIVersion != "batch/v1" || secret.OwnerReferences[0].Kind != "Job" || secret.OwnerReferences[0].Name != job.Name || secret.OwnerReferences[0].UID != job.UID || secret.OwnerReferences[0].Controller == nil || !*secret.OwnerReferences[0].Controller {
		t.Fatalf("构建Secret必须挂到Job的controller OwnerReference: %+v", secret.OwnerReferences)
	}
	client.ClearActions()
	task.JobUID = e.JobUID
	task.Acknowledged = true
	if _, err := a.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			t.Fatal("重投重复创建")
		}
	}
}
func TestBuildOwnershipLostAndUnknown(t *testing.T) {
	for _, mode := range []string{"foreign-app", "foreign-uid", "different-spec", "lost", "unknown", "query-token", "not-qualified"} {
		t.Run(mode, func(t *testing.T) {
			a, client, task := fixture(t)
			want, _, _ := a.buildObjects(task)
			want.UID = "original"
			want.Spec.Template.Spec.Containers[0].Image = image
			switch mode {
			case "foreign-app":
				want.Labels[LabelApplication] = "other"
				_ = client.Tracker().Add(want)
			case "foreign-uid":
				task.JobUID = "expected"
				_ = client.Tracker().Add(want)
			case "different-spec":
				want.Spec.Template.Spec.HostNetwork = true
				_ = client.Tracker().Add(want)
			case "lost":
				task.Acknowledged = true
			case "unknown":
				client.PrependReactor("get", "jobs", func(ktesting.Action) (bool, kruntime.Object, error) { return true, nil, errors.New("network unknown") })
			case "query-token":
				task.Source.URI += "?token=secret"
			case "not-qualified":
				a.config.Installed.RunnerImage = "runner:latest"
			}
			_, err := a.Run(ctx, task)
			if err == nil {
				t.Fatal("危险输入未拒绝")
			}
			for _, action := range client.Actions() {
				if action.GetVerb() == "create" {
					t.Fatal("拒绝后不应创建")
				}
			}
		})
	}
}
func TestBuildAlreadyExistsAdoption(t *testing.T) {
	a, client, task := fixture(t)
	want, _, _ := a.buildObjects(task)
	want.UID = "adopted"
	client.PrependReactor("create", "jobs", func(ktesting.Action) (bool, kruntime.Object, error) {
		if err := client.Tracker().Add(want); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, task.JobName)
	})
	e, err := a.Run(ctx, task)
	if err != nil || e.JobUID != "adopted" {
		t.Fatal(e, err)
	}
}
func buildPod(task BuildTask, uid types.UID) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "build-pod", Namespace: "build", UID: "pod-uid", Labels: buildLabels(task), OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: task.JobName, UID: uid, Controller: ptr(true)}}}}
}
func TestBuildMetadataNotLogs(t *testing.T) {
	a, client, task := fixture(t)
	j, _, _ := a.buildObjects(task)
	j.UID = "job-uid"
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	p := buildPod(task, j.UID)
	task.JobUID, task.Acknowledged = j.UID, true
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "build", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "build succeeded"}}}}
	_ = client.Tracker().Add(j)
	_ = client.Tracker().Add(p)
	e, err := a.Reconcile(ctx, task)
	if err != nil || !e.Complete || e.Digest != "" || e.Reason == "" {
		t.Fatal(e, err)
	}
	p.Status.ContainerStatuses[0].State.Terminated.Message = `{"containerimage.digest":"sha256:` + strings.Repeat("a", 64) + `"}`
	_, _ = client.CoreV1().Pods("build").UpdateStatus(ctx, p, metav1.UpdateOptions{})
	e, err = a.Reconcile(ctx, task)
	if err != nil || e.Digest == "" {
		t.Fatal(e, err)
	}
}
func TestReconcileUsesPersistedUIDWithoutExpiringSecrets(t *testing.T) {
	a, client, task := fixture(t)
	original, err := a.Run(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	task.JobUID, task.Acknowledged = original.JobUID, true
	task.Source = SourceGrant{}
	task.RegistryDockerConfig, task.Secrets = nil, nil
	client.ClearActions()
	found, err := a.Reconcile(ctx, task)
	if err != nil || !found.Found || found.JobUID != original.JobUID {
		t.Fatalf("不带秘密恢复原任务失败: %+v %v", found, err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" || action.GetVerb() == "update" {
			t.Fatal("恢复查询不得创建或修改资源")
		}
	}
	task.JobUID = "wrong"
	if _, err := a.Reconcile(ctx, task); !errors.Is(err, ErrOwnership) {
		t.Fatalf("错 UID 恢复=%v", err)
	}
	task.JobUID = ""
	if _, err := a.Reconcile(ctx, task); !errors.Is(err, ErrOwnership) {
		t.Fatalf("无 UID 恢复=%v", err)
	}
}

func TestCancelConfirmsAbsenceNotAPIError(t *testing.T) {
	for _, mode := range []string{"delete-complete", "still-deleting", "unknown-get", "unknown-pods", "foreign-pod", "node-not-ready"} {
		t.Run(mode, func(t *testing.T) {
			a, client, task := fixture(t)
			j, _, _ := a.buildObjects(task)
			j.UID = "job-uid"
			task.JobUID = j.UID
			_ = client.Tracker().Add(j)
			p := buildPod(task, j.UID)
			_ = client.Tracker().Add(p)
			// 取消不再需要凭据，清空后也必须能停止。
			task.Source = SourceGrant{}
			task.RegistryDockerConfig = nil
			switch mode {
			case "still-deleting":
				client.PrependReactor("delete", "jobs", func(ktesting.Action) (bool, kruntime.Object, error) { return true, nil, nil })
			case "unknown-get":
				client.PrependReactor("get", "jobs", func(ktesting.Action) (bool, kruntime.Object, error) { return true, nil, errors.New("unknown") })
			case "unknown-pods":
				client.PrependReactor("list", "pods", func(ktesting.Action) (bool, kruntime.Object, error) { return true, nil, errors.New("unknown") })
			case "foreign-pod":
				p.OwnerReferences[0].UID = "foreign-job"
				_, _ = client.CoreV1().Pods("build").Update(ctx, p, metav1.UpdateOptions{})
			case "node-not-ready":
				node, _ := client.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
				node.Status.Conditions = nil
				_, _ = client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
			}
			e, err := a.Cancel(ctx, task)
			expected := mode == "delete-complete" || mode == "node-not-ready"
			if e.Stopped != expected {
				t.Fatal(e, err)
			}
			if expected && err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestRuntimeApplyResourcesAndSecrets(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	d, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertRestricted(t, d.Spec.Template.Spec)
	if *d.Spec.Replicas != 1 || d.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || d.Spec.Strategy.RollingUpdate.MaxSurge.IntVal != 1 || d.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal != 0 {
		t.Fatal("单实例滚动策略")
	}
	data, _ := json.Marshal(d)
	if strings.Contains(string(data), "RUNTIME-SECRET") || strings.Contains(string(data), "FILE-SECRET") {
		t.Fatal("秘密进入Deployment")
	}
	if d.Spec.Template.Spec.Containers[0].Env[1].ValueFrom.SecretKeyRef == nil {
		t.Fatal("秘密未使用引用")
	}
	for _, mount := range d.Spec.Template.Spec.Containers[0].VolumeMounts {
		if !mount.ReadOnly {
			t.Fatal("配置文件必须只读")
		}
	}
	secrets, _ := client.CoreV1().Secrets("runtime").List(ctx, metav1.ListOptions{})
	if len(secrets.Items) != 1 || string(secrets.Items[0].Data["env-PASSWORD"]) != "RUNTIME-SECRET" {
		t.Fatal(secrets)
	}
	client.ClearActions()
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			t.Fatal("重投不应创建配置副本")
		}
	}
}
func TestRuntimePVCAndIdempotentRestartStop(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	d, _ := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatal("卷必须Recreate")
	}
	c.ExpectedGeneration = 2
	c.OperationID = "restart-2"
	if err := r.Restart(ctx, c); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if err := r.Restart(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() == "update" {
			t.Fatal("重投重复restart")
		}
	}
	c.ExpectedGeneration = 3
	c.OperationID = "stop-3"
	if err := r.Stop(ctx, c); err != nil {
		t.Fatal(err)
	}
	pvcs, _ := client.CoreV1().PersistentVolumeClaims("runtime").List(ctx, metav1.ListOptions{})
	if len(pvcs.Items) != 1 {
		t.Fatal("Stop删除了PVC")
	}
	if pvcs.Items[0].Annotations["volume.kubernetes.io/selected-node"] != c.Release.Placement.Name {
		t.Fatalf("PVC 必须预写 selected-node 注解以兼容 WaitForFirstConsumer 存储类: %v", pvcs.Items[0].Annotations)
	}
	c.ExpectedGeneration = 4
	c.OperationID = "start-4"
	if err := r.Start(ctx, c); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if err := r.Start(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, a := range client.Actions() {
		if a.GetVerb() == "update" {
			t.Fatal("重投重复start")
		}
	}
}

// 已部署镜像的仓库凭据可能被轮换或移除，停止不能依赖这些历史明文。
// 停止依然只能作用于同一 release 和镜像，且必须等实际副本归零才报告停止。
func TestStopDoesNotRequireRegistryCredentials(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	c.Release.RegistryDockerConfig = []byte(`{"auths":{"registry.example":{"auth":"cHJpdmF0ZQ=="}}}`)
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	stop := c
	stop.ExpectedGeneration, stop.OperationID = 2, "stop-2"
	stop.Release.RegistryDockerConfig = nil
	other := stop
	other.Release.Image = "registry.example/app@sha256:" + strings.Repeat("b", 64)
	if err := r.Stop(ctx, other); !errors.Is(err, ErrOwnership) {
		t.Fatalf("不同镜像不得停止: %v", err)
	}
	if err := r.Stop(ctx, stop); err != nil {
		t.Fatal(err)
	}
	observed, err := r.Observe(ctx, stop, runtimeconfig.TypeWorker)
	if err != nil || !observed.Stopped || !observed.CorrectGeneration || observed.KubernetesReady {
		t.Fatalf("停止确认错误: %+v %v", observed, err)
	}
	deployment, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
		t.Fatalf("停止未缩容: %+v %v", deployment, err)
	}
}

func TestRuntimeGenerationAndOwnership(t *testing.T) {
	for _, mode := range []string{"guard", "guard-between-writes", "foreign-app", "future-generation", "node-replaced", "config-mismatch", "mutable-image", "pvc-size-change"} {
		t.Run(mode, func(t *testing.T) {
			r, client, c, m := runtimeFixture(t)
			switch mode {
			case "guard":
				r.guard = guardFunc(func(context.Context, RuntimeChange) error { return ErrGeneration })
			case "guard-between-writes":
				count := 0
				r.guard = guardFunc(func(context.Context, RuntimeChange) error {
					count++
					if count > 2 {
						return ErrGeneration
					}
					return nil
				})
			case "foreign-app", "future-generation":
				objects, _ := r.objects(c, m, Route{})
				d := objects.deployment
				d.UID = "d"
				if mode == "foreign-app" {
					d.Labels[LabelApplication] = "other"
				} else {
					d.Labels[LabelGeneration] = "99"
				}
				_ = client.Tracker().Add(d)
			case "node-replaced":
				node, _ := client.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
				node.UID = "replaced"
				_, _ = client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
			case "config-mismatch":
				m.View.Revision = 2
			case "mutable-image":
				c.Release.Image = "registry/app:latest"
			case "pvc-size-change":
				m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}
				if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
					t.Fatal(err)
				}
				m.View.Volumes[0].SizeGiB = 2
			}
			_, err := r.Apply(ctx, c, m, Route{})
			if err == nil {
				t.Fatal("未拒绝危险操作")
			}
		})
	}
}
func TestQualificationNotAPIReachability(t *testing.T) {
	a, _, _ := fixture(t)
	a.config.Installed = InstalledCapabilities{}
	e, err := a.Qualify(ctx)
	if err != nil || !e.APIReachable || e.Build || e.Runtime || e.Ingress || e.Metrics || len(e.Reasons) != 4 {
		t.Fatal(e, err)
	}
}
func TestObserveRequiresGenerationDigestOldPodAndEndpoints(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	m = materialized(c, true)
	route := Route{Hosts: []string{"app.example.com"}}
	if _, err := r.Apply(ctx, c, m, route); err != nil {
		t.Fatal(err)
	}
	d, _ := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	d.Generation = 2
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	_, _ = client.AppsV1().Deployments("runtime").UpdateStatus(ctx, d, metav1.UpdateOptions{})
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "runtime", UID: "rs-uid", Labels: runtimeLabels(c), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}}}
	_ = client.Tracker().Add(rs)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "app-pod-uid", Labels: runtimeLabels(c), Annotations: d.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}}, Spec: d.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: image}}}}
	_ = client.Tracker().Add(pod)
	e, err := r.Observe(ctx, c, runtimeconfig.TypeHTTP)
	if err != nil || e.KubernetesReady || e.ServiceEndpoints {
		t.Fatal(e, err)
	}
	service, _ := client.CoreV1().Services("runtime").Get(ctx, d.Name, metav1.GetOptions{})
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: "runtime", Labels: map[string]string{discoveryv1.LabelServiceName: d.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Service", UID: service.UID}}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "runtime", UID: pod.UID}}}}
	_ = client.Tracker().Add(slice)
	e, err = r.Observe(ctx, c, runtimeconfig.TypeHTTP)
	if err != nil || !e.KubernetesReady || !e.RequiresIngressProbe {
		t.Fatal(e, err)
	}
	old := pod.DeepCopy()
	old.Name = "old"
	old.UID = "old-uid"
	old.Labels = copyLabels(old.Labels)
	old.Labels[LabelOperation] = "old-operation"
	_ = client.Tracker().Add(old)
	e, err = r.Observe(ctx, c, runtimeconfig.TypeHTTP)
	if err != nil || e.KubernetesReady || e.OldPodsExited {
		t.Fatal(e, err)
	}
	_ = client.CoreV1().Pods("runtime").Delete(ctx, old.Name, metav1.DeleteOptions{})
	pod.Status.ContainerStatuses[0].ImageID = "containerd://sha256:" + strings.Repeat("f", 64)
	_, _ = client.CoreV1().Pods("runtime").UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	e, err = r.Observe(ctx, c, runtimeconfig.TypeHTTP)
	if err != nil || e.CorrectDigest || e.KubernetesReady {
		t.Fatal(e, err)
	}
}
func TestLogsRejectWrongUIDBeforeRequest(t *testing.T) {
	a, client, task := fixture(t)
	j, _, _ := a.buildObjects(task)
	j.UID = "job"
	p := buildPod(task, j.UID)
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "build", RestartCount: 1}}
	_ = client.Tracker().Add(j)
	_ = client.Tracker().Add(p)
	_, err := a.FollowLogs(ctx, task, LogRequest{Namespace: "build", PodName: p.Name, PodUID: "wrong", Container: "build", RestartCount: 1, TailLines: 100})
	if !errors.Is(err, ErrOwnership) {
		t.Fatal(err)
	}
}

func TestPodLogOptionsOmitsZeroTailLines(t *testing.T) {
	unbounded := podLogOptions(LogRequest{Container: "app"})
	if unbounded.TailLines != nil {
		t.Fatalf("未指定 TailLines 时必须保持 nil 以免 Kubernetes 跳过既有启动日志: %v", *unbounded.TailLines)
	}
	bounded := podLogOptions(LogRequest{Container: "app", TailLines: 200})
	if bounded.TailLines == nil || *bounded.TailLines != 200 {
		t.Fatalf("正数 TailLines 必须原样透传: %v", bounded.TailLines)
	}
}

func TestNewFromRESTConfigSeparatesUnlimitedStreamClient(t *testing.T) {
	adapter, err := NewFromRESTConfig(&rest.Config{Host: "https://127.0.0.1:6443"}, Config{
		Node:             NodeTarget{Name: "node-1", UID: "node-uid-1"},
		BuildNamespace:   "build",
		RuntimeNamespace: "runtime",
	})
	if err != nil {
		t.Fatalf("NewFromRESTConfig 失败: %v", err)
	}
	if adapter.streamClient == nil || adapter.streamClient == adapter.client {
		t.Fatal("流式日志必须使用独立的无全局 Timeout 客户端")
	}
	unaryClient := adapter.client.(*kubernetes.Clientset).CoreV1().RESTClient().(*rest.RESTClient).Client
	streamClient := adapter.streamClient.(*kubernetes.Clientset).CoreV1().RESTClient().(*rest.RESTClient).Client
	if unaryClient.Timeout <= 0 {
		t.Fatalf("普通 K8s API 客户端必须保留默认超时: %v", unaryClient.Timeout)
	}
	if streamClient.Timeout != 0 {
		t.Fatalf("日志跟随客户端不得设置全局 http.Client.Timeout，避免 30s 周期断流: %v", streamClient.Timeout)
	}
}

// 直接镜像发布（标签引用）放宽 digest 钉住校验为合法 OCI 引用；非直接镜像
// 仍拒绝未钉住镜像。观察侧 imageID 证据接受任一已解析 sha256 摘要或空值。
func TestDirectImageReleaseValidateAndObserve(t *testing.T) {
	t.Run("validate", func(t *testing.T) {
		_, _, c, _ := runtimeFixture(t)
		c.Release.DirectImage = true
		for _, image := range []string{"nginx:alpine", "ghcr.io/org/app:v1", "registry.example/app@sha256:" + strings.Repeat("b", 64)} {
			c.Release.Image = image
			if err := c.validate(); err != nil {
				t.Fatalf("直接镜像引用 %s 应通过校验: %v", image, err)
			}
		}
		for _, image := range []string{"", "UPPER/Repo:tag", "not a ref!"} {
			c.Release.Image = image
			if err := c.validate(); err == nil {
				t.Fatalf("非法直接镜像引用必须拒绝: %q", image)
			}
		}
	})
	t.Run("non-direct-still-requires-pinned", func(t *testing.T) {
		_, _, c, _ := runtimeFixture(t)
		for _, image := range []string{"nginx:alpine", "registry.example/app:latest", "registry.example/app"} {
			c.Release.Image = image
			if err := c.validate(); err == nil {
				t.Fatalf("非直接镜像不得接受未钉住引用: %s", image)
			}
		}
	})
	t.Run("observe-tag-image", func(t *testing.T) {
		r, client, c, m := runtimeFixture(t)
		c.Release.Image = "nginx:alpine"
		c.Release.DirectImage = true
		m = materialized(c, true)
		route := Route{Hosts: []string{"app.example.com"}}
		if _, err := r.Apply(ctx, c, m, route); err != nil {
			t.Fatal(err)
		}
		d, _ := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
		if d.Spec.Template.Spec.Containers[0].Image != "nginx:alpine" {
			t.Fatalf("Deployment 必须使用直接镜像引用: %s", d.Spec.Template.Spec.Containers[0].Image)
		}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
		_, _ = client.AppsV1().Deployments("runtime").UpdateStatus(ctx, d, metav1.UpdateOptions{})
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "runtime", UID: "rs-uid", Labels: runtimeLabels(c), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}}}
		_ = client.Tracker().Add(rs)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "app-pod-uid", Labels: runtimeLabels(c), Annotations: d.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}}, Spec: d.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "docker-pullable://nginx@sha256:" + strings.Repeat("f", 64)}}}}
		_ = client.Tracker().Add(pod)
		service, _ := client.CoreV1().Services("runtime").Get(ctx, d.Name, metav1.GetOptions{})
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: "runtime", Labels: map[string]string{discoveryv1.LabelServiceName: d.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Service", UID: service.UID}}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "runtime", UID: pod.UID}}}}
		_ = client.Tracker().Add(slice)
		e, err := r.Observe(ctx, c, runtimeconfig.TypeHTTP)
		if err != nil || !e.KubernetesReady {
			t.Fatalf("标签直接镜像应收敛: %+v %v", e, err)
		}
		// containerd 形态（无 @ 前缀）同样构成摘要证据。
		pod.Status.ContainerStatuses[0].ImageID = "containerd://sha256:" + strings.Repeat("e", 64)
		_, _ = client.CoreV1().Pods("runtime").UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		if e, err := r.Observe(ctx, c, runtimeconfig.TypeHTTP); err != nil || !e.KubernetesReady {
			t.Fatalf("containerd 摘要证据应收敛: %+v %v", e, err)
		}
		// kubelet 尚未写入 imageID 的空值中间态不阻断收敛。
		pod.Status.ContainerStatuses[0].ImageID = ""
		_, _ = client.CoreV1().Pods("runtime").UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		if e, err := r.Observe(ctx, c, runtimeconfig.TypeHTTP); err != nil || !e.KubernetesReady {
			t.Fatalf("空 imageID 中间态应收敛: %+v %v", e, err)
		}
	})
	t.Run("observe-digest-pinned-rejects-mismatch", func(t *testing.T) {
		r, client, c, m := runtimeFixture(t)
		c.Release.Image = "nginx@sha256:" + strings.Repeat("f", 64)
		c.Release.DirectImage = true
		if err := c.validate(); err != nil {
			t.Fatal(err)
		}
		m = materialized(c, false)
		if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
			t.Fatal(err)
		}
		d, _ := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
		_, _ = client.AppsV1().Deployments("runtime").UpdateStatus(ctx, d, metav1.UpdateOptions{})
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "runtime", UID: "rs-uid", Labels: runtimeLabels(c), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}}}
		_ = client.Tracker().Add(rs)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "app-pod-uid", Labels: runtimeLabels(c), Annotations: d.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}}, Spec: d.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://sha256:" + strings.Repeat("e", 64)}}}}
		_ = client.Tracker().Add(pod)
		if e, err := r.Observe(ctx, c, runtimeconfig.TypeWorker); err != nil || e.KubernetesReady {
			t.Fatalf("摘要不一致不得收敛: %+v %v", e, err)
		}
		pod.Status.ContainerStatuses[0].ImageID = "containerd://sha256:" + strings.Repeat("f", 64)
		_, _ = client.CoreV1().Pods("runtime").UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		if e, err := r.Observe(ctx, c, runtimeconfig.TypeWorker); err != nil || !e.KubernetesReady {
			t.Fatalf("摘要一致应收敛: %+v %v", e, err)
		}
	})
}

// materializedTCP 构造合法的 TCP 冻结快照：主端口 5432，附加内部端口 metrics:9090，
// 探针计时零值由 tcpProbe 回退默认值。
func materializedTCP(c RuntimeChange) runtimeconfig.Materialized {
	m := materialized(c, false)
	m.View.Type = runtimeconfig.TypeTCP
	m.View.Port = 5432
	m.View.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "metrics", Port: 9090}}
	m.View.Probe = runtimeconfig.Probe{}
	return m
}

// TCP 服务只做内部 ClusterIP 暴露：TCPSocket 探针、主端口+附加端口同时进入
// 容器与 Service，绝不创建 Ingress，也绝不要求 ingress 能力；路由占用与类型
// 不符的 Observe 一律拒绝。端点证据（EndpointSlice 唯一匹配当前发布 Pod）
// 是 KubernetesReady 的必要条件，与 HTTP 相同。
func TestRuntimeTCPExtraPortsApplyObserveAndRouteRejection(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := materializedTCP(c)
	// TCP 不要求 ingress 能力：禁用后仍可 Apply，HTTP 在同一配置下会被拒绝。
	r.adapter.config.Installed.Ingress = false
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	d, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	container := d.Spec.Template.Spec.Containers[0]
	if len(container.Ports) != 2 || container.Ports[0].Name != "tcp" || container.Ports[0].ContainerPort != 5432 || container.Ports[1].Name != "metrics" || container.Ports[1].ContainerPort != 9090 {
		t.Fatalf("TCP容器必须含主端口与附加端口: %+v", container.Ports)
	}
	if container.ReadinessProbe == nil || container.ReadinessProbe.TCPSocket == nil || container.ReadinessProbe.TCPSocket.Port.StrVal != "tcp" {
		t.Fatalf("TCP就绪探针必须是TCPSocket且指向tcp端口: %+v", container.ReadinessProbe)
	}
	if container.ReadinessProbe.PeriodSeconds != 10 || container.ReadinessProbe.TimeoutSeconds != 2 || container.ReadinessProbe.FailureThreshold != 3 {
		t.Fatalf("TCP探针零值必须回退默认10/2/3: %+v", container.ReadinessProbe)
	}
	if container.LivenessProbe == nil || container.LivenessProbe.TCPSocket == nil || container.StartupProbe == nil || container.StartupProbe.TCPSocket == nil || container.StartupProbe.FailureThreshold != 30 {
		t.Fatalf("TCP存活/启动探针缺失或启动阈值不正确: %+v %+v", container.LivenessProbe, container.StartupProbe)
	}
	service, err := client.CoreV1().Services("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil || len(service.Spec.Ports) != 2 {
		t.Fatalf("TCP部署必须创建含附加端口的ClusterIP Service: %+v %v", service, err)
	}
	if service.Spec.Ports[0].Name != "tcp" || service.Spec.Ports[0].Port != 5432 || service.Spec.Ports[0].TargetPort.StrVal != "tcp" {
		t.Fatalf("TCP主Service端口映射不正确: %+v", service.Spec.Ports[0])
	}
	if service.Spec.Ports[1].Name != "metrics" || service.Spec.Ports[1].Port != 9090 || service.Spec.Ports[1].TargetPort.StrVal != "metrics" {
		t.Fatalf("TCP附加Service端口映射不正确: %+v", service.Spec.Ports[1])
	}
	if _, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("TCP服务不得创建Ingress: %v", err)
	}
	// TCP 绝不占用路由：hosts/HTTPS/TLS 任一存在即拒绝。
	for _, route := range []Route{{Hosts: []string{"tcp.example.com"}}, {HTTPS: true, TLSSecretName: "tls-secret"}} {
		if _, err := r.Apply(ctx, c, m, route); !errors.Is(err, ErrInvalid) {
			t.Fatalf("TCP服务携带路由占用必须拒绝: %+v -> %v", route, err)
		}
	}

	// Observe：端点缺失时不得收敛；EndpointSlice 唯一匹配当前发布 Pod 后收敛，
	// 且 RequiresIngressProbe 恒为 false（TCP 没有入口探测）。
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	_, _ = client.AppsV1().Deployments("runtime").UpdateStatus(ctx, d, metav1.UpdateOptions{})
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "runtime", UID: "rs-uid", Labels: runtimeLabels(c), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}}}
	_ = client.Tracker().Add(rs)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "app-pod-uid", Labels: runtimeLabels(c), Annotations: d.Spec.Template.Annotations, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}}, Spec: d.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: image}}}}
	_ = client.Tracker().Add(pod)
	e, err := r.Observe(ctx, c, runtimeconfig.TypeTCP)
	if err != nil || e.KubernetesReady || e.ServiceEndpoints || e.RequiresIngressProbe {
		t.Fatalf("端点缺失时TCP不得收敛: %+v %v", e, err)
	}
	service, _ = client.CoreV1().Services("runtime").Get(ctx, d.Name, metav1.GetOptions{})
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: "runtime", Labels: map[string]string{discoveryv1.LabelServiceName: d.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Service", UID: service.UID}}}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "runtime", UID: pod.UID}}}}
	_ = client.Tracker().Add(slice)
	e, err = r.Observe(ctx, c, runtimeconfig.TypeTCP)
	if err != nil || !e.KubernetesReady || !e.ServiceEndpoints || e.RequiresIngressProbe {
		t.Fatalf("TCP端点就绪后应收敛: %+v %v", e, err)
	}
	// 类型不符一律拒绝：已部署快照是 TCP，HTTP/WORKER 观察请求不得被接受。
	for _, wrong := range []string{runtimeconfig.TypeHTTP, runtimeconfig.TypeWorker} {
		if _, err := r.Observe(ctx, c, wrong); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Observe类型不符必须拒绝: want=%s -> %v", wrong, err)
		}
	}
}

// HTTP 附加端口是纯内部 ClusterIP 端口：进入容器与 Service，但绝不进入
// Ingress；Ingress 后端继续指向 http 主端口。
func TestRuntimeHTTPExtraPortsStayInternal(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	m = materialized(c, true)
	m.View.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "metrics", Port: 9090}}
	if _, err := r.Apply(ctx, c, m, Route{Hosts: []string{"app.example.com"}}); err != nil {
		t.Fatal(err)
	}
	d, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ports := d.Spec.Template.Spec.Containers[0].Ports
	if len(ports) != 2 || ports[0].Name != "http" || ports[1].Name != "metrics" || ports[1].ContainerPort != 9090 {
		t.Fatalf("HTTP容器应保留http主端口并追加附加端口: %+v", ports)
	}
	service, err := client.CoreV1().Services("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil || len(service.Spec.Ports) != 2 || service.Spec.Ports[0].Port != 80 || service.Spec.Ports[1].Port != 9090 || service.Spec.Ports[1].TargetPort.StrVal != "metrics" {
		t.Fatalf("HTTP Service应保留80主端口并追加附加ClusterIP端口: %+v %v", service, err)
	}
	ingress, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(ingress)
	if strings.Contains(string(data), "metrics") || strings.Contains(string(data), "9090") {
		t.Fatalf("附加端口绝不能进入Ingress: %s", data)
	}
	if ingress.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Name != "http" {
		t.Fatalf("Ingress必须继续指向http后端端口: %+v", ingress.Spec.Rules[0])
	}
}

// TestBootstrapRuntimeNamespaceIsIdempotent proves the space NetworkPolicy
// bootstrap is a true no-op when the spec already matches and repairs a
// drifted spec via a ResourceVersion-preserving update.
func TestBootstrapRuntimeNamespaceIsIdempotent(t *testing.T) {
	a, client, _ := fixture(t)
	if err := a.BootstrapRuntimeNamespace(ctx, "policy", "ws-1"); err != nil {
		t.Fatal(err)
	}
	name := RuntimeNamespaceFor("policy")
	policy, err := client.NetworkingV1().NetworkPolicies(name).Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 2 {
		t.Fatalf("初次引导必须下发完整隔离规则: %+v", policy.Spec)
	}
	// A drifted (deny-all) policy pre-created with an explicit ResourceVersion
	// must be repaired without losing that ResourceVersion.
	driftedName := RuntimeNamespaceFor("policy2")
	if err := a.ensureNamespace(ctx, driftedName, map[string]string{LabelManaged: "worker", LabelWorkspace: "ws-1", "yumme.dev/env": EnvProd, "yumme.dev/role": "runtime"}); err != nil {
		t.Fatal(err)
	}
	drifted := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "yumme-workspace-isolation", Namespace: driftedName, ResourceVersion: "77", Labels: map[string]string{LabelManaged: "worker", LabelWorkspace: "ws-1"}}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}}}
	if _, err := client.NetworkingV1().NetworkPolicies(driftedName).Create(ctx, drifted, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	updates := 0
	client.PrependReactor("update", "networkpolicies", func(action ktesting.Action) (bool, kruntime.Object, error) {
		updates++
		return false, nil, nil
	})
	if err := a.BootstrapRuntimeNamespace(ctx, "policy2", "ws-1"); err != nil {
		t.Fatal(err)
	}
	if updates != 1 {
		t.Fatalf("漂移策略应恰好触发一次修复更新: %d", updates)
	}
	fixed, err := client.NetworkingV1().NetworkPolicies(driftedName).Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(fixed.Spec.Ingress) != 1 || len(fixed.Spec.Ingress[0].From) != 2 {
		t.Fatalf("损坏的隔离规则未被修复: %+v", fixed.Spec)
	}
	if fixed.ResourceVersion != "77" {
		t.Fatalf("修复更新必须沿用观察到的ResourceVersion: %q", fixed.ResourceVersion)
	}
	// Bootstrap with a matching spec must not issue any update at all.
	updates = 0
	if err := a.BootstrapRuntimeNamespace(ctx, "policy2", "ws-1"); err != nil {
		t.Fatal(err)
	}
	if updates != 0 {
		t.Fatalf("spec已匹配时不得改写策略: %d", updates)
	}
}

// TestFollowLogsValidatesSpaceDerivedBuildNamespace proves FollowLogs checks
// the space-derived build namespace instead of the legacy fixed one.
func TestFollowLogsValidatesSpaceDerivedBuildNamespace(t *testing.T) {
	a, _, task := fixture(t)
	task.SpaceSlug = "team"
	// The derived build-<slug> namespace must pass validation (the request then
	// fails later on the missing Job, which proves it got past the check).
	if _, err := a.FollowLogs(ctx, task, LogRequest{Namespace: BuildNamespaceFor("team"), PodName: "build-pod", PodUID: "pod-uid", Container: "build", RestartCount: 1, TailLines: 100}); errors.Is(err, ErrOwnership) {
		t.Fatalf("space派生的构建命名空间被拒绝: %v", err)
	}
	// The legacy fixed namespace must stay rejected for space-scoped tasks.
	if _, err := a.FollowLogs(ctx, task, LogRequest{Namespace: "build", PodName: "build-pod", PodUID: "pod-uid", Container: "build", RestartCount: 1, TailLines: 100}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("旧固定命名空间应被拒绝: %v", err)
	}
}

// runtimePodForTest creates one managed current-release pod for multi-replica
// observation tests, cloned from the applied deployment template.
func runtimePodForTest(t *testing.T, client *fake.Clientset, deployment *appsv1.Deployment, c RuntimeChange, name, uid string, ready bool) *corev1.Pod {
	t.Helper()
	var conditions []corev1.PodCondition
	if ready {
		conditions = append(conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "runtime", UID: types.UID(uid),
			Labels:          runtimeLabels(c),
			Annotations:     copyLabels(deployment.Spec.Template.Annotations),
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", UID: "rs-uid", Controller: ptr(true)}},
		},
		Spec:   *deployment.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: conditions, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: image, Ready: ready}}},
	}
	if _, err := client.CoreV1().Pods("runtime").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pod
}

// setDeploymentStatusForTest writes deployment status fields for an n-of-3
// replica rollout state.
func setDeploymentStatusForTest(t *testing.T, client *fake.Clientset, deployment *appsv1.Deployment, ready int32) {
	t.Helper()
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 3, ReadyReplicas: ready, UpdatedReplicas: 3, AvailableReplicas: ready}
	if _, err := client.AppsV1().Deployments("runtime").UpdateStatus(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestRuntimeMultiReplicaApplyObserveStartRestart covers the full 3-replica
// lifecycle: Apply writes Spec.Replicas=3 with the rolling-update strategy,
// Observe rejects 2/3-ready and passes on 3/3-ready, Stop scales to 0, and
// Start/Restart scale back to the release's frozen count (3, not 1).
func TestRuntimeMultiReplicaApplyObserveStartRestart(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	c.Release.Replicas = 3
	m.View.Replicas = 3
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	deployment, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 || deployment.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType {
		t.Fatalf("三副本应用必须使用Spec.Replicas=3与滚动更新: %v %+v", deployment.Spec.Replicas, deployment.Spec.Strategy)
	}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "runtime", UID: "rs-uid", Labels: runtimeLabels(c), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: deployment.Name, UID: deployment.UID, Controller: ptr(true)}}}}
	_ = client.Tracker().Add(rs)
	pod1 := runtimePodForTest(t, client, deployment, c, "pod-1", "pod-uid-1", true)
	pod2 := runtimePodForTest(t, client, deployment, c, "pod-2", "pod-uid-2", true)
	pod3 := runtimePodForTest(t, client, deployment, c, "pod-3", "pod-uid-3", false)
	setDeploymentStatusForTest(t, client, deployment, 2)
	// 2/3 ready must NOT converge.
	e, err := r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil || e.Ready || e.KubernetesReady {
		t.Fatalf("2/3 就绪不得收敛: %+v %v", e, err)
	}
	// Third pod becomes ready → 3/3 converges.
	pod3.Status.Conditions = append(pod3.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	pod3.Status.ContainerStatuses[0].Ready = true
	_, _ = client.CoreV1().Pods("runtime").UpdateStatus(ctx, pod3, metav1.UpdateOptions{})
	setDeploymentStatusForTest(t, client, deployment, 3)
	e, err = r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil || !e.Ready || !e.OldPodsExited || !e.KubernetesReady {
		t.Fatalf("3/3 就绪应收敛: %+v %v", e, err)
	}
	if len(e.Pods) != 3 {
		t.Fatalf("观察证据应包含全部3个Pod: %+v", e.Pods)
	}
	_ = pod1
	_ = pod2
	// Stop scales to 0.
	stop := c
	stop.ExpectedGeneration, stop.OperationID = 2, "stop-2"
	if err := r.Stop(ctx, stop); err != nil {
		t.Fatal(err)
	}
	deployment, _ = client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
		t.Fatalf("Stop应缩容为0: %v", deployment.Spec.Replicas)
	}
	// Start scales back to the frozen release count (3), not 1.
	start := c
	start.ExpectedGeneration, start.OperationID = 3, "start-3"
	if err := r.Start(ctx, start); err != nil {
		t.Fatal(err)
	}
	deployment, _ = client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 {
		t.Fatalf("Start必须恢复到3副本: %v", deployment.Spec.Replicas)
	}
	// Restart keeps the release count as well.
	restart := c
	restart.ExpectedGeneration, restart.OperationID = 4, "restart-4"
	if err := r.Restart(ctx, restart); err != nil {
		t.Fatal(err)
	}
	deployment, _ = client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 {
		t.Fatalf("Restart必须保持3副本: %v", deployment.Spec.Replicas)
	}
}

// Multi-replica with persistent volumes must be rejected both by the shared
// runtimeconfig contract (fail-closed worker-side re-validation) and by the
// adapter's own objects() guard; release/view replica disagreement is also
// rejected by validateMaterialized.
func TestApplyRejectsMultiReplicaWithVolumes(t *testing.T) {
	r, _, c, m := runtimeFixture(t)
	m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}
	m.View.Replicas = 2
	c.Release.Replicas = 2
	if _, err := r.Apply(ctx, c, m, Route{}); err == nil {
		t.Fatal("带持久卷的多副本Apply必须拒绝")
	}
	// Adapter-side defense in depth: objects() fails closed even if the
	// contract validation were bypassed.
	if _, err := r.objects(c, m, Route{}); err == nil || !strings.Contains(err.Error(), "1 副本") {
		t.Fatalf("objects必须独立失败关闭: %v", err)
	}
}

func TestValidateMaterializedRejectsReplicaMismatch(t *testing.T) {
	_, _, c, m := runtimeFixture(t)
	c.Release.Replicas = 3
	m.View.Replicas = 2
	if err := validateMaterialized(c, m); err == nil {
		t.Fatal("release与配置视图副本数不一致必须拒绝")
	}
	// Consistent counts (both 3) pass.
	m.View.Replicas = 3
	if err := validateMaterialized(c, m); err != nil {
		t.Fatalf("一致的3副本必须通过: %v", err)
	}
	// Legacy releases without an explicit count (Release.Replicas == 0) skip
	// the cross-check and default to 1.
	_, _, lc, _ := runtimeFixture(t)
	lc.Release.Replicas = 0
	lcMaterial := materialized(lc, false)
	lcMaterial.View.Replicas = 0
	if err := validateMaterialized(lc, lcMaterial); err != nil {
		t.Fatalf("旧快照缺省副本必须兼容: %v", err)
	}
}

// A lost auth Secret must be rebuilt by the next Run against the surviving
// verified Job: Job carries the 1h finished-TTL, the Secret carries the Job's
// controller OwnerReference, and the retry never recreates the Job itself.
func TestBuildRunSetsJobTTLAndRecreatesSecretWithJobOwnerReference(t *testing.T) {
	a, client, task := fixture(t)
	first, err := a.Run(ctx, task)
	if err != nil || first.JobUID == "" {
		t.Fatal(first, err)
	}
	job, err := client.BatchV1().Jobs("build").Get(ctx, task.JobName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != defaultBuildJobTTLSeconds {
		t.Fatalf("Pod模式构建Job必须携带1小时TTL: %+v", job.Spec.TTLSecondsAfterFinished)
	}
	readSecret := func() *corev1.Secret {
		s, err := client.CoreV1().Secrets("build").Get(ctx, task.JobName+"-auth", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	assertJobOwner := func(s *corev1.Secret) {
		if len(s.OwnerReferences) != 1 || s.OwnerReferences[0].APIVersion != "batch/v1" || s.OwnerReferences[0].Kind != "Job" || s.OwnerReferences[0].Name != job.Name || s.OwnerReferences[0].UID != job.UID || s.OwnerReferences[0].Controller == nil || !*s.OwnerReferences[0].Controller {
			t.Fatalf("构建Secret必须挂Job controller OwnerReference: %+v", s.OwnerReferences)
		}
	}
	assertJobOwner(readSecret())
	// Simulate a crash between Job creation and Secret creation: the retry on
	// the found-Job path rebuilds the Secret without recreating the Job.
	if err := client.CoreV1().Secrets("build").Delete(ctx, task.JobName+"-auth", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	again, err := a.Run(ctx, task)
	if err != nil || again.JobUID != first.JobUID {
		t.Fatalf("重投必须恢复同一Job: %+v %v", again, err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" && action.GetResource().Resource == "jobs" {
			t.Fatal("重投不得重建Job")
		}
	}
	assertJobOwner(readSecret())
}

// releaseObjectMeta builds metadata for a release-scoped runtime object with
// explicit UID/RV so delete preconditions are deterministic under the fake.
func releaseObjectMeta(namespace, name, workspace, application string, nodeUID types.UID, release string, generation int64) metav1.ObjectMeta {
	// Runtime objects are strictly deployment-scoped: pruning lists and owns
	// with the full label set including yumme.dev/deployment.
	labels := labelsForDeployment(workspace, application, nodeUID, naming.DefaultDeploymentSlug)
	labels[LabelRelease] = release
	labels[LabelGeneration] = strconv.FormatInt(generation, 10)
	return metav1.ObjectMeta{Name: name, Namespace: namespace, ResourceVersion: "42", Labels: labels}
}

// seedHistoricalReleaseObjects creates one ConfigMap and one Opaque Secret for
// a historical release in the runtime namespace.
func seedHistoricalReleaseObjects(t *testing.T, client *fake.Clientset, namespace, workspace, application string, nodeUID types.UID, release string, generation int64) (string, string) {
	t.Helper()
	cmName, secretName := "cm-hist-"+release, "sec-hist-"+release
	if _, err := client.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: releaseObjectMeta(namespace, cmName, workspace, application, nodeUID, release, generation)}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: releaseObjectMeta(namespace, secretName, workspace, application, nodeUID, release, generation), Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return cmName, secretName
}

// Eight historical releases plus the current one: pruning must retain the
// current release and the newest five historical releases, deleting only the
// oldest two historical releases' ConfigMaps and Secrets — never TLS secrets,
// PVCs, Deployments, the current release, or newer/concurrent generations.
func TestPruneOldReleasesRetainsRecentHistoryAndProtectedObjects(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	a := r.adapter
	c.Release.ID, c.ExpectedGeneration = "release-9", 9
	ns := a.runtimeNamespace(c)
	owned := func(gone bool, name string) {
		t.Helper()
		_, err := client.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
		if gone && !apierrors.IsNotFound(err) {
			t.Fatalf("%s 应已删除: %v", name, err)
		}
		if !gone && err != nil {
			t.Fatalf("%s 应保留: %v", name, err)
		}
	}
	ownedSecret := func(gone bool, name string) {
		t.Helper()
		_, err := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		if gone && !apierrors.IsNotFound(err) {
			t.Fatalf("%s 应已删除: %v", name, err)
		}
		if !gone && err != nil {
			t.Fatalf("%s 应保留: %v", name, err)
		}
	}
	for generation := int64(1); generation <= 7; generation++ {
		release := "release-" + strconv.FormatInt(generation, 10)
		seedHistoricalReleaseObjects(t, client, ns, c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, release, generation)
	}
	// Protected object shapes inside pruned releases: TLS secret of release-1,
	// PVC of release-2, Deployment of release-3.
	if _, err := client.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: releaseObjectMeta(ns, "tls-hist-release-1", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-1", 1), Type: corev1.SecretTypeTLS}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: releaseObjectMeta(ns, "pvc-hist-release-2", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-2", 2)}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{ObjectMeta: releaseObjectMeta(ns, "dep-hist-release-3", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-3", 3)}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Current release and a concurrent newer generation are always protected.
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: releaseObjectMeta(ns, "cm-current", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-9", 9)}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: releaseObjectMeta(ns, "sec-current", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-9", 9), Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: releaseObjectMeta(ns, "cm-concurrent", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-10", 10)}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Objects that fail the strict filter: foreign application, missing release
	// label, non-integer generation.
	foreign := releaseObjectMeta(ns, "cm-foreign", c.Release.WorkspaceID, "other-app", c.Release.Placement.UID, "release-1", 1)
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: foreign}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	unlabeled := releaseObjectMeta(ns, "cm-unlabeled", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "", 1)
	delete(unlabeled.Labels, LabelRelease)
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: unlabeled}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	badGeneration := releaseObjectMeta(ns, "cm-badgen", c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-0", 1)
	badGeneration.Labels[LabelGeneration] = "not-a-number"
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: badGeneration}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	deleted, err := r.PruneOldReleases(ctx, c, 5)
	if err != nil {
		t.Fatal(err)
	}
	// release-1 and release-2 lose their ConfigMap+Secret (4 objects).
	if deleted != 4 {
		t.Fatalf("应恰好删除4个对象: %d", deleted)
	}
	owned(true, "cm-hist-release-1")
	owned(true, "cm-hist-release-2")
	ownedSecret(true, "sec-hist-release-1")
	ownedSecret(true, "sec-hist-release-2")
	for _, release := range []string{"release-3", "release-4", "release-5", "release-6", "release-7"} {
		owned(false, "cm-hist-"+release)
		ownedSecret(false, "sec-hist-"+release)
	}
	ownedSecret(false, "tls-hist-release-1")
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "pvc-hist-release-2", metav1.GetOptions{}); err != nil {
		t.Fatalf("PVC永不删除: %v", err)
	}
	if _, err := client.AppsV1().Deployments(ns).Get(ctx, "dep-hist-release-3", metav1.GetOptions{}); err != nil {
		t.Fatalf("Deployment永不删除: %v", err)
	}
	owned(false, "cm-current")
	ownedSecret(false, "sec-current")
	owned(false, "cm-concurrent")
	owned(false, "cm-foreign")
	owned(false, "cm-unlabeled")
	owned(false, "cm-badgen")
}

// keepLastN < 0 falls back to DefaultKeepHistoricalReleases.
func TestPruneOldReleasesNegativeKeepUsesDefault(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	a := r.adapter
	c.Release.ID, c.ExpectedGeneration = "release-9", 9
	ns := a.runtimeNamespace(c)
	for generation := int64(1); generation <= 8; generation++ {
		seedHistoricalReleaseObjects(t, client, ns, c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, "release-"+strconv.FormatInt(generation, 10), generation)
	}
	deleted, err := r.PruneOldReleases(ctx, c, -1)
	if err != nil {
		t.Fatal(err)
	}
	// Keep 5 of 8 historical releases: the oldest 3 lose their ConfigMap+Secret.
	if deleted != 6 {
		t.Fatalf("默认保留5个历史发布，应删除最旧3个发布的CM+Secret: %d", deleted)
	}
	for _, release := range []string{"release-4", "release-8"} {
		if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, "cm-hist-"+release, metav1.GetOptions{}); err != nil {
			t.Fatalf("%s 应保留: %v", release, err)
		}
	}
	// Calling PruneOldReleases again when remaining historical releases are
	// within keepLastN (5 <= 5) must be a no-op and preserve every object.
	secondDeleted, err := r.PruneOldReleases(ctx, c, 5)
	if err != nil {
		t.Fatal(err)
	}
	if secondDeleted != 0 {
		t.Fatalf("历史发布数不超过保留上限时不得删除任何对象: %d", secondDeleted)
	}
	for _, release := range []string{"release-4", "release-5", "release-6", "release-7", "release-8"} {
		if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, "cm-hist-"+release, metav1.GetOptions{}); err != nil {
			t.Fatalf("二次修剪后 %s ConfigMap 应保留: %v", release, err)
		}
		if _, err := client.CoreV1().Secrets(ns).Get(ctx, "sec-hist-"+release, metav1.GetOptions{}); err != nil {
			t.Fatalf("二次修剪后 %s Secret 应保留: %v", release, err)
		}
	}
	for _, release := range []string{"release-1", "release-3"} {
		if _, err := client.CoreV1().ConfigMaps(ns).Get(ctx, "cm-hist-"+release, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s 应已删除: %v", release, err)
		}
	}
}

func TestPruneOldReleasesRejectsInvalidIdentity(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	c.Release.ID = ""
	if _, err := r.PruneOldReleases(ctx, c, 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("缺少发布身份必须拒绝: %v", err)
	}
}

// Cleanup deletes the whole collected batch with the lease checked exactly
// once per batch, unowned objects untouched, and IsNotFound outcomes tolerated.
// (True parallelism is asserted separately in
// TestRemoveCleanupTargetsRunsDeletesConcurrently because the fake clientset
// serializes every API invocation under one lock.)
func TestApplicationCleanupChecksLeaseOncePerBatchAndToleratesNotFound(t *testing.T) {
	a, client, _ := fixture(t)
	task := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo"}
	if err := a.BootstrapBuildNamespace(ctx, task.SpaceSlug, task.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if err := a.BootstrapRuntimeNamespace(ctx, task.SpaceSlug, task.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	buildNS, runtimeNS := BuildNamespaceFor(task.SpaceSlug), RuntimeNamespaceFor(task.SpaceSlug)
	metadata := func(namespace, name, application string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name, ResourceVersion: "42", Labels: labelsFor(task.WorkspaceID, application, a.config.Node.UID)}
	}
	for i := 0; i < 4; i++ {
		name := "build-job-" + strconv.Itoa(i)
		if _, err := client.BatchV1().Jobs(buildNS).Create(ctx, &batchv1.Job{ObjectMeta: metadata(buildNS, name, task.ApplicationID)}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CoreV1().Secrets(buildNS).Create(ctx, &corev1.Secret{ObjectMeta: metadata(buildNS, "build-secret-"+strconv.Itoa(i), task.ApplicationID), Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, object := range []struct{ kind, name string }{
		{"deployment", DeployedName(task.AppName)},
		{"configmap", "runtime-config"},
		{"secret", "runtime-secret"},
	} {
		switch object.kind {
		case "deployment":
			if _, err := client.AppsV1().Deployments(runtimeNS).Create(ctx, &appsv1.Deployment{ObjectMeta: metadata(runtimeNS, object.name, task.ApplicationID)}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case "configmap":
			if _, err := client.CoreV1().ConfigMaps(runtimeNS).Create(ctx, &corev1.ConfigMap{ObjectMeta: metadata(runtimeNS, object.name, task.ApplicationID)}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case "secret":
			if _, err := client.CoreV1().Secrets(runtimeNS).Create(ctx, &corev1.Secret{ObjectMeta: metadata(runtimeNS, object.name, task.ApplicationID), Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A different application's secret must survive cleanup untouched.
	if _, err := client.CoreV1().Secrets(runtimeNS).Create(ctx, &corev1.Secret{ObjectMeta: metadata(runtimeNS, "other-secret", "other-app"), Type: corev1.SecretTypeOpaque}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// IsNotFound on one delete must not fail the batch (already-gone target).
	client.PrependReactor("delete", "jobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.(ktesting.DeleteAction).GetName() == "build-job-2" {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, "build-job-2")
		}
		return false, nil, nil
	})
	var mu sync.Mutex
	beforeCalls := 0
	check := func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		beforeCalls++
		return nil
	}
	done, volumes, err := a.CleanupApplication(ctx, task, check)
	if err != nil || done || volumes {
		t.Fatalf("首轮清理: done=%v volumes=%v err=%v", done, volumes, err)
	}
	mu.Lock()
	calls := beforeCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("授权检查应每批一次: %d", calls)
	}
	for i := 0; i < 4; i++ {
		if i == 2 {
			continue
		}
		if _, err := client.BatchV1().Jobs(buildNS).Get(ctx, "build-job-"+strconv.Itoa(i), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("build-job-%d 应已删除: %v", i, err)
		}
		if _, err := client.CoreV1().Secrets(buildNS).Get(ctx, "build-secret-"+strconv.Itoa(i), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("build-secret-%d 应已删除: %v", i, err)
		}
	}
	if _, err := client.BatchV1().Jobs(buildNS).Get(ctx, "build-job-2", metav1.GetOptions{}); err != nil {
		t.Fatalf("NotFound目标应视为已处理: %v", err)
	}
	if _, err := client.AppsV1().Deployments(runtimeNS).Get(ctx, DeployedName(task.AppName), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("runtime Deployment 应已删除")
	}
	if _, err := client.CoreV1().ConfigMaps(runtimeNS).Get(ctx, "runtime-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("runtime ConfigMap 应已删除")
	}
	if _, err := client.CoreV1().Secrets(runtimeNS).Get(ctx, "runtime-secret", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("runtime Secret 应已删除")
	}
	if _, err := client.CoreV1().Secrets(runtimeNS).Get(ctx, "other-secret", metav1.GetOptions{}); err != nil {
		t.Fatalf("其他应用不得被清理: %v", err)
	}
	// Second pass with an empty workload: no delete batch, so the lease is not
	// checked again and cleanup reports done. (Tracker-level delete bypasses
	// the NotFound reactor above.)
	if err := client.Tracker().Delete(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, buildNS, "build-job-2"); err != nil {
		t.Fatal(err)
	}
	done, volumes, err = a.CleanupApplication(ctx, task, check)
	if err != nil || !done || volumes {
		t.Fatalf("收尾确认: done=%v volumes=%v err=%v", done, volumes, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if beforeCalls != 1 {
		t.Fatalf("空批次不得再次检查授权: %d", beforeCalls)
	}
}

// removeCleanupTargets must delete a batch with bounded concurrency and exact
// UID+ResourceVersion preconditions. Injected remove closures coordinate via
// channels, so a serial implementation fails deterministically (arrivals
// stall until the deadline) instead of depending on timing luck.
func TestRemoveCleanupTargetsRunsDeletesConcurrently(t *testing.T) {
	const total = 4
	var mu sync.Mutex
	inFlight, maxInFlight, beforeCalls := 0, 0, 0
	arrived := make(chan string, total)
	release := make(chan struct{})
	targets := make([]cleanupTarget, 0, total)
	for i := 0; i < total; i++ {
		name := "target-" + strconv.Itoa(i)
		uid := types.UID("uid-" + name)
		targets = append(targets, cleanupTarget{
			object: &metav1.ObjectMeta{Name: name, Namespace: "runtime", UID: uid, ResourceVersion: "42"},
			remove: func(_ context.Context, n string, options metav1.DeleteOptions) error {
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != uid || options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != "42" {
					return errors.New("删除缺少 UID/resourceVersion 前置条件")
				}
				mu.Lock()
				inFlight++
				if inFlight > maxInFlight {
					maxInFlight = inFlight
				}
				mu.Unlock()
				arrived <- n
				select {
				case <-release:
				case <-time.After(3 * time.Second):
				}
				mu.Lock()
				inFlight--
				mu.Unlock()
				return nil
			},
		})
	}
	done := make(chan error, 1)
	var deleted int
	go func() {
		count, err := removeCleanupTargets(ctx, targets, func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			beforeCalls++
			return nil
		})
		mu.Lock()
		deleted = count
		mu.Unlock()
		done <- err
	}()
	deadline := time.After(1 * time.Second)
	for i := 0; i < total; i++ {
		select {
		case <-arrived:
		case <-deadline:
			t.Fatal("删除未并发执行（串行实现会在截止时间内卡住）")
		}
	}
	mu.Lock()
	peak := maxInFlight
	mu.Unlock()
	if peak < 2 {
		t.Fatalf("并发删除应至少同时有两个在途: %d", peak)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("并发批次不应报错: %v", err)
	}
	if deleted != total {
		t.Fatalf("应删除全部目标: %d", deleted)
	}
	mu.Lock()
	defer mu.Unlock()
	if beforeCalls != 1 {
		t.Fatalf("before 应每批一次: %d", beforeCalls)
	}
}

// Deletion targets already marked deleting are skipped without an API call
// (before is not invoked for them), and an empty batch authorizes nothing.
func TestRemoveCleanupTargetsSkipsDeletingAndEmptyBatches(t *testing.T) {
	var mu sync.Mutex
	removes, beforeCalls := 0, 0
	live := cleanupTarget{
		object: &metav1.ObjectMeta{Name: "live", Namespace: "runtime", UID: "uid-live", ResourceVersion: "1"},
		remove: func(context.Context, string, metav1.DeleteOptions) error {
			mu.Lock()
			defer mu.Unlock()
			removes++
			return nil
		},
	}
	deleting := cleanupTarget{
		object: &metav1.ObjectMeta{Name: "deleting", Namespace: "runtime", UID: "uid-deleting", ResourceVersion: "1", DeletionTimestamp: ptr(metav1.Now())},
		remove: func(context.Context, string, metav1.DeleteOptions) error {
			t.Fatal("deleting中的目标不得再次删除")
			return nil
		},
	}
	count, err := removeCleanupTargets(ctx, []cleanupTarget{live, deleting}, func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		beforeCalls++
		return nil
	})
	if err != nil || count != 1 {
		t.Fatalf("只应删除活跃目标: %d %v", count, err)
	}
	count, err = removeCleanupTargets(ctx, nil, func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		beforeCalls++
		return nil
	})
	if err != nil || count != 0 {
		t.Fatalf("空批次必须直接返回: %d %v", count, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if removes != 1 || beforeCalls != 1 {
		t.Fatalf("批次授权与删除次数不符: removes=%d before=%d", removes, beforeCalls)
	}
}

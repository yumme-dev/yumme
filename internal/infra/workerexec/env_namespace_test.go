package workerexec

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/kubeexec"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDeployDevEnvironmentNamespaceAndEchoesEnvironmentId(t *testing.T) {
	var scrapes int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpu := 100 + 10*float64(atomic.AddInt32(&scrapes, 1))
		var b strings.Builder
		b.WriteString("# TYPE container_cpu_usage_seconds_total counter\n")
		b.WriteString(fmt.Sprintf("container_cpu_usage_seconds_total{namespace=\"dev-team\",pod=\"dev-pod\",container=\"app\"} %g\n", cpu))
		b.WriteString("# TYPE container_start_time_seconds gauge\n")
		b.WriteString("container_start_time_seconds{namespace=\"dev-team\",pod=\"dev-pod\",container=\"app\"} 10\n")
		b.WriteString("# TYPE container_memory_working_set_bytes gauge\n")
		b.WriteString("container_memory_working_set_bytes{namespace=\"dev-team\",pod=\"dev-pod\",container=\"app\"} 4096\n")
		_, _ = w.Write([]byte(b.String()))
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	executor, client, _, emitter := sidecarExecutor(t, func(options *Options) {
		options.MetricsEnabled = true
		options.KubeletMetrics = &kube.MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	})
	defer executor.StopAllCollectors()

	cmd := deployCommand("DEPLOY", "op-dev-1", 1, false)
	cmd.SpaceSlug = "team"
	cmd.AppName = "demo"
	cmd.EnvironmentSlug = "dev"
	cmd.EnvironmentId = "env-dev-1"

	done := make(chan error, 1)
	go func() { done <- executor.Deploy(context.Background(), cmd, false, emitter) }()

	// Deployment must land in dev-team, not prod-team or testRuntimeNamespace.
	waitFor(t, 2*time.Second, func() bool {
		_, err := client.AppsV1().Deployments("dev-team").Get(context.Background(), kube.DeployedName("demo"), metav1.GetOptions{})
		return err == nil
	})
	if _, err := client.AppsV1().Deployments("prod-team").Get(context.Background(), kube.DeployedName("demo"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("dev deploy must not write to prod-team: %v", err)
	}
	nsObj, err := client.CoreV1().Namespaces().Get(context.Background(), "dev-team", metav1.GetOptions{})
	if err != nil || nsObj.Labels["yumme.dev/env"] != "dev" {
		t.Fatalf("dev-team namespace should carry yumme.dev/env=dev: ns=%+v err=%v", nsObj, err)
	}

	// Simulate ReplicaSet + Ready Pod in dev-team.
	dep, err := client.AppsV1().Deployments("dev-team").Get(context.Background(), kube.DeployedName("demo"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := client.AppsV1().ReplicaSets("dev-team").Create(context.Background(), &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "dev-rs",
			Namespace:       "dev-team",
			Labels:          copyLabelsForTest(dep.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: boolPtr(true)}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Pods("dev-team").Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "dev-pod",
			Namespace:       "dev-team",
			Labels:          copyLabelsForTest(dep.Spec.Template.Labels),
			Annotations:     copyLabelsForTest(dep.Spec.Template.Annotations),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: boolPtr(true)}},
		},
		Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: dep.Spec.Template.Spec.Containers[0].Image}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: 0, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments("dev-team").UpdateStatus(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("Deploy in dev-team returned error: %v", err)
	}

	// Wait for sidecar logs and metrics from dev-team.
	waitFor(t, 3*time.Second, func() bool {
		return len(emitter.runtimeLogsList()) > 0 && len(emitter.runtimeMetricsList()) > 0
	})
	executor.StopAllCollectors()

	observations := emitter.observationsList()
	if len(observations) == 0 {
		t.Fatal("expected at least one deployment observation")
	}
	for _, obs := range observations {
		if obs.EnvironmentId != "env-dev-1" {
			t.Fatalf("observation must echo EnvironmentId=env-dev-1, got %+v", obs)
		}
	}
	for _, logItem := range emitter.runtimeLogsList() {
		if logItem.EnvironmentId != "env-dev-1" {
			t.Fatalf("runtime log must echo EnvironmentId=env-dev-1, got %+v", logItem)
		}
	}
	for _, metric := range emitter.runtimeMetricsList() {
		if metric.EnvironmentId != "env-dev-1" {
			t.Fatalf("runtime metric must echo EnvironmentId=env-dev-1, got %+v", metric)
		}
	}

	// Verify ProgressDeadlineExceeded looks up dev-team.
	dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
	if _, err := client.AppsV1().Deployments("dev-team").UpdateStatus(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	change, _, err := executor.runtimeChange(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !executor.progressDeadlineExceeded(context.Background(), change, kube.RuntimeEvidence{DeploymentUID: dep.UID}) {
		t.Fatal("progressDeadlineExceeded failed to detect dev-team deployment condition")
	}
}

func TestMultiEnvCollectorsStayIndependent(t *testing.T) {
	executor, _, _, emitter := newExecutorFixture(t)
	defer executor.StopAllCollectors()

	devCmd := deployCommand("DEPLOY", "op-dev", 1, false)
	devCmd.SpaceSlug, devCmd.AppName, devCmd.EnvironmentSlug, devCmd.EnvironmentId = "team", "demo", "dev", "env-dev"
	prodCmd := deployCommand("DEPLOY", "op-prod", 1, false)
	prodCmd.SpaceSlug, prodCmd.AppName, prodCmd.EnvironmentSlug, prodCmd.EnvironmentId = "team", "demo", "prod", "env-prod"

	devChange, _, err := executor.runtimeChange(devCmd)
	if err != nil {
		t.Fatal(err)
	}
	prodChange, _, err := executor.runtimeChange(prodCmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.startRuntimeCollector(devCmd, devChange, "WORKER", emitter); err != nil {
		t.Fatal(err)
	}
	if err := executor.startRuntimeCollector(prodCmd, prodChange, "WORKER", emitter); err != nil {
		t.Fatal(err)
	}

	devHandle := executor.collectorHandleForEnv(testWorkspace, testApplication, "env-dev", "dev")
	prodHandle := executor.collectorHandleForEnv(testWorkspace, testApplication, "env-prod", "prod")
	if devHandle == nil || prodHandle == nil || devHandle == prodHandle {
		t.Fatalf("expected two independent collectors for dev and prod: dev=%v prod=%v", devHandle, prodHandle)
	}

	executor.stopRuntimeCollectorForEnv(testWorkspace, testApplication, "env-dev", "dev")
	if devHandle.ctx.Err() == nil {
		t.Fatal("stopping dev collector must cancel dev handle")
	}
	if prodHandle.ctx.Err() != nil {
		t.Fatal("stopping dev collector must not cancel prod collector")
	}
}

func TestRunBackupTaskDevEnvironmentNamespace(t *testing.T) {
	client := backupExecClientset(t, true, "registry.example/yumme-worker:deployed")
	cmd := backupCommandFixture()
	cmd.EnvironmentSlug = "dev"
	cmd.TargetHost = "pg.dev-demo.svc"

	result := RunBackupTask(context.Background(), client, BackupOptions{PollInterval: 5 * time.Millisecond, Timeout: 5 * time.Second}, cmd)
	if !result.Ok || result.ErrorCode != "" {
		t.Fatalf("dev backup task should succeed: %+v", result)
	}
	jobs, err := client.BatchV1().Jobs("dev-demo").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("expected backup Job in dev-demo: len=%d err=%v", len(jobs.Items), err)
	}
	if prodJobs, _ := client.BatchV1().Jobs("prod-demo").List(context.Background(), metav1.ListOptions{}); len(prodJobs.Items) != 0 {
		t.Fatalf("dev backup must not create Job in prod-demo: %d", len(prodJobs.Items))
	}

	for _, badEnv := range []string{"build", "kube", "yumme"} {
		badCmd := backupCommandFixture()
		badCmd.EnvironmentSlug = badEnv
		res := RunBackupTask(context.Background(), client, BackupOptions{PollInterval: 5 * time.Millisecond, Timeout: 5 * time.Second}, badCmd)
		if res.Ok || res.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("expected INVALID_ARGUMENT for env %q, got %+v", badEnv, res)
		}
	}
}

type fakeExecManager struct {
	calls int
}

func (f *fakeExecManager) HandleCommand(_ context.Context, _ *platformv1.WorkerExecCommand, _ kubeexec.EmitFunc) error {
	f.calls++
	return nil
}

func (f *fakeExecManager) CloseAll() {}

func TestHandleExecCommandValidatesEnvNamespace(t *testing.T) {
	mgr := &fakeExecManager{}
	executor, _, _, _ := newExecutorFixture(t)
	executor.options.Exec = mgr

	var outputs []*platformv1.WorkerExecOutput
	emit := func(out *platformv1.WorkerExecOutput) error {
		outputs = append(outputs, out)
		return nil
	}

	// Valid dev environment passes through to ExecSessionManager.
	validCmd := &platformv1.WorkerExecCommand{
		SessionId:       "sess-dev",
		Kind:            kubeexec.KindOpen,
		SpaceSlug:       "team",
		EnvironmentSlug: "dev",
	}
	if err := executor.HandleExecCommand(context.Background(), validCmd, emit); err != nil {
		t.Fatalf("valid dev exec failed: %v", err)
	}
	if mgr.calls != 1 {
		t.Fatalf("expected ExecSessionManager to be called once, got %d", mgr.calls)
	}

	// Forbidden environment slug and forbidden space slug are rejected with EXIT/FORBIDDEN.
	for _, tc := range []struct{ env, space string }{
		{"build", "team"},
		{"kube", "team"},
		{"", "yumme-system"},
		{"dev", "kube-system"},
	} {
		outputs = nil
		cmd := &platformv1.WorkerExecCommand{
			SessionId:       "sess-bad",
			Kind:            kubeexec.KindOpen,
			SpaceSlug:       tc.space,
			EnvironmentSlug: tc.env,
		}
		if err := executor.HandleExecCommand(context.Background(), cmd, emit); err != nil {
			t.Fatalf("forbidden exec should emit EXIT frame with nil error: %v", err)
		}
		if len(outputs) != 1 || outputs[0].Kind != kubeexec.KindExit || outputs[0].ErrorCode != kubeexec.CodeForbidden {
			t.Fatalf("expected EXIT/FORBIDDEN for env=%q space=%q, got %+v", tc.env, tc.space, outputs)
		}
	}
	if mgr.calls != 1 {
		t.Fatalf("forbidden exec commands must not reach ExecSessionManager, calls=%d", mgr.calls)
	}
}

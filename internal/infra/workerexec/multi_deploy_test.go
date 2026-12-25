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

	"github.com/yumme-dev/yumme/internal/infra/kube"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// completeReadinessForSlot simulates Deployment controller convergence for one
// deployment slot of the fixture application: one managed ReplicaSet and one
// ready pod of the current release, with slot-unique object names.
func completeReadinessForSlot(t *testing.T, client *fake.Clientset, deploymentName string) {
	t.Helper()
	ctx := context.Background()
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicaSet, err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Create(ctx, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: deploymentName + "-rs", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentName, UID: deployment.UID, Controller: boolPtr(true)}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Pods(testRuntimeNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: deploymentName + "-pod", Namespace: testRuntimeNamespace, Labels: copyLabelsForTest(deployment.Spec.Template.Labels), Annotations: copyLabelsForTest(deployment.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: boolPtr(true)}}}, Spec: corev1.PodSpec{NodeName: testNodeName, Containers: []corev1.Container{{Name: "app", Image: deployment.Spec.Template.Spec.Containers[0].Image}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "containerd://" + testAppDigest, RestartCount: 0}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestMultiDeploymentSlotsStayIndependent proves two deployment slots
// ("default" and "worker") of one application in the same environment:
//   - both land in the same runtime namespace with slot-stamped pod templates;
//   - they run completely independent persistent collectors and heartbeats;
//   - observations, runtime logs and runtime metrics carry their own
//     deployment_name;
//   - stopping the "worker" slot stops only that slot's collector while the
//     "default" slot's collector keeps running and emitting.
func TestMultiDeploymentSlotsStayIndependent(t *testing.T) {
	var scrapes int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpu := 100 + 10*float64(atomic.AddInt32(&scrapes, 1))
		// Prometheus text format allows each TYPE line exactly once, so every
		// metric family is declared once and then lists one sample line per pod.
		var b strings.Builder
		b.WriteString("# TYPE container_cpu_usage_seconds_total counter\n")
		b.WriteString("# TYPE container_start_time_seconds gauge\n")
		b.WriteString("# TYPE container_memory_working_set_bytes gauge\n")
		for _, pod := range []string{"demo-default-pod", "demo-worker-pod"} {
			b.WriteString(fmt.Sprintf("container_cpu_usage_seconds_total{namespace=%q,pod=%q,container=\"app\"} %g\n", testRuntimeNamespace, pod, cpu))
			b.WriteString(fmt.Sprintf("container_start_time_seconds{namespace=%q,pod=%q,container=\"app\"} 10\n", testRuntimeNamespace, pod))
			b.WriteString(fmt.Sprintf("container_memory_working_set_bytes{namespace=%q,pod=%q,container=\"app\"} 4096\n", testRuntimeNamespace, pod))
		}
		_, _ = w.Write([]byte(b.String()))
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	executor, client, _, emitter := sidecarExecutor(t, func(options *Options) {
		options.MetricsEnabled = true
		// Short heartbeats so the post-stop "default keeps emitting" window is
		// observable within the test timeout.
		options.HeartbeatInterval = 200 * time.Millisecond
		options.KubeletMetrics = &kube.MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	})

	defaultCmd := deployCommand("DEPLOY", "op-default", 1, false)
	defaultCmd.AppName = "demo"
	workerCmd := deployCommand("DEPLOY", "op-worker", 1, false)
	workerCmd.AppName = "demo"
	workerCmd.DeploymentName = "worker"

	defaultDone := make(chan error, 1)
	workerDone := make(chan error, 1)
	go func() { defaultDone <- executor.Deploy(context.Background(), defaultCmd, false, emitter) }()
	go func() { workerDone <- executor.Deploy(context.Background(), workerCmd, false, emitter) }()

	waitFor(t, 2*time.Second, func() bool {
		_, errDefault := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "default"), metav1.GetOptions{})
		_, errWorker := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "worker"), metav1.GetOptions{})
		return errDefault == nil && errWorker == nil
	})
	defaultDep, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "default"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	workerDep, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "worker"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if defaultDep.Spec.Template.Labels[kube.LabelDeployment] != "default" || workerDep.Spec.Template.Labels[kube.LabelDeployment] != "worker" {
		t.Fatalf("pod template must carry yumme.dev/deployment: default=%v worker=%v", defaultDep.Spec.Template.Labels[kube.LabelDeployment], workerDep.Spec.Template.Labels[kube.LabelDeployment])
	}

	completeReadinessForSlot(t, client, kube.DeployedNameFor("demo", "default"))
	completeReadinessForSlot(t, client, kube.DeployedNameFor("demo", "worker"))
	for _, done := range []chan error{defaultDone, workerDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Deploy did not converge: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Deploy timed out before OBSERVED")
		}
	}

	// Independent persistent collectors keyed by (app, environment, slot).
	defaultHandle := executor.collectorHandleForSlot(testWorkspace, testApplication, "", "", "default")
	workerHandle := executor.collectorHandleForSlot(testWorkspace, testApplication, "", "", "worker")
	if defaultHandle == nil || workerHandle == nil || defaultHandle == workerHandle {
		t.Fatalf("expected two independent slot collectors: default=%v worker=%v", defaultHandle, workerHandle)
	}
	if executor.collectorHandleForEnv(testWorkspace, testApplication, "", "") != defaultHandle {
		t.Fatal("environment-scoped lookup must resolve the default slot collector")
	}

	// Observations echo their own deployment slot.
	sawDefault, sawWorker := false, false
	for _, obs := range emitter.observationsList() {
		if obs.Kind != "OBSERVED" {
			continue
		}
		switch obs.DeploymentName {
		case "default":
			sawDefault = true
		case "worker":
			sawWorker = true
		}
	}
	if !sawDefault || !sawWorker {
		t.Fatalf("observations must carry their deployment_name: default=%v worker=%v", sawDefault, sawWorker)
	}

	// Runtime logs and metrics carry the deployment slot of their pod.
	waitFor(t, 3*time.Second, func() bool {
		hasDefaultLog, hasWorkerLog, hasDefaultMetric, hasWorkerMetric := false, false, false, false
		for _, logItem := range emitter.runtimeLogsList() {
			switch logItem.DeploymentName {
			case "default":
				hasDefaultLog = true
			case "worker":
				hasWorkerLog = true
			}
		}
		for _, metric := range emitter.runtimeMetricsList() {
			switch metric.DeploymentName {
			case "default":
				hasDefaultMetric = true
			case "worker":
				hasWorkerMetric = true
			}
		}
		return hasDefaultLog && hasWorkerLog && hasDefaultMetric && hasWorkerMetric
	})

	// Stopping the worker slot stops only the worker collector.
	stopCmd := deployCommand("STOP", "op-worker-stop", 2, false)
	stopCmd.AppName = "demo"
	stopCmd.DeploymentName = "worker"
	stopDone := make(chan error, 1)
	go func() { stopDone <- executor.Deploy(context.Background(), stopCmd, false, emitter) }()
	waitFor(t, 2*time.Second, func() bool {
		deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "worker"), metav1.GetOptions{})
		return err == nil && deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0
	})
	// Simulate the Deployment controller terminating the slot's pods so STOP
	// observes Stopped evidence.
	if err := client.CoreV1().Pods(testRuntimeNamespace).Delete(context.Background(), kube.DeployedNameFor("demo", "worker")+"-pod", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.AppsV1().ReplicaSets(testRuntimeNamespace).Delete(context.Background(), kube.DeployedNameFor("demo", "worker")+"-rs", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	deployment, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(context.Background(), kube.DeployedNameFor("demo", "worker"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 0, ReadyReplicas: 0, UpdatedReplicas: 0, AvailableReplicas: 0}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).UpdateStatus(context.Background(), deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("STOP did not converge: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("STOP timed out")
	}
	if executor.collectorHandleForSlot(testWorkspace, testApplication, "", "", "worker") != nil {
		t.Fatal("stopping worker must remove the worker collector")
	}
	remaining := executor.collectorHandleForSlot(testWorkspace, testApplication, "", "", "default")
	if remaining == nil || remaining != defaultHandle || remaining.ctx.Err() != nil {
		t.Fatal("stopping worker must keep the default collector running")
	}
	// The default slot's collector keeps emitting observations after the stop.
	before := len(emitter.observationsList())
	waitFor(t, 2*time.Second, func() bool { return len(emitter.observationsList()) > before })
}

package kube

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestRuntimeNamespaceForEnvAndValidation(t *testing.T) {
	if got := RuntimeNamespaceForEnv("", "team"); got != "prod-team" {
		t.Fatalf("empty env slug should default to prod-team, got %q", got)
	}
	if got := RuntimeNamespaceFor("team"); got != "prod-team" {
		t.Fatalf("RuntimeNamespaceFor should return prod-team, got %q", got)
	}
	if got := RuntimeNamespaceForEnv("dev", "team"); got != "dev-team" {
		t.Fatalf("dev env slug should derive dev-team, got %q", got)
	}
	if got := RuntimeNamespaceForEnv("staging", "my-team"); got != "staging-my-team" {
		t.Fatalf("staging env slug should derive staging-my-team, got %q", got)
	}

	valid := []string{"prod-demo", "prod-default", "dev-team", "staging-team", "qa-1-my-team", "dev-default"}
	for _, ns := range valid {
		if !ValidRuntimeNamespace(ns) {
			t.Errorf("expected ValidRuntimeNamespace(%q) == true", ns)
		}
	}

	invalid := []string{
		"",
		"default",
		"foreign",
		"runtime",
		"yumme-system",
		"yumme-build",
		"yumme-runtime",
		"kube-system",
		"kube-public",
		"kube-node-lease",
		"build-team",
		"build-my-team",
		"kube-team",
		"yumme-team",
		"prod-",
		"-team",
		"prod-Demo!",
	}
	for _, ns := range invalid {
		if ValidRuntimeNamespace(ns) {
			t.Errorf("expected ValidRuntimeNamespace(%q) == false", ns)
		}
	}
}

func TestEnvNamespaceBootstrapApplyObserveAndFollowLogs(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	a := r.adapter
	c.Release.SpaceSlug = "team"
	c.Release.AppName = "demo"
	c.Release.EnvironmentSlug = "dev"

	if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "dev", "team", c.Release.WorkspaceID); err != nil {
		t.Fatalf("BootstrapRuntimeNamespaceForEnv failed: %v", err)
	}
	nsObj, err := client.CoreV1().Namespaces().Get(ctx, "dev-team", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("dev-team namespace not created: %v", err)
	}
	if nsObj.Labels["yumme.dev/env"] != "dev" || nsObj.Labels["yumme.dev/role"] != "runtime" {
		t.Fatalf("unexpected dev-team namespace labels: %+v", nsObj.Labels)
	}
	if _, err := client.NetworkingV1().NetworkPolicies("dev-team").Get(ctx, "yumme-workspace-isolation", metav1.GetOptions{}); err != nil {
		t.Fatalf("dev-team NetworkPolicy not created: %v", err)
	}

	// Reject forbidden environment and workspace slugs on bootstrap.
	for _, badEnv := range []string{"build", "kube", "yumme", "default"} {
		if err := a.BootstrapRuntimeNamespaceForEnv(ctx, badEnv, "team", c.Release.WorkspaceID); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for env %q, got %v", badEnv, err)
		}
	}
	for _, badSpace := range []string{"kube-system", "yumme-system"} {
		if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "dev", badSpace, c.Release.WorkspaceID); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for space %q, got %v", badSpace, err)
		}
	}

	// Apply lands Deployment/ConfigMap/Secret in dev-team only.
	depUID, err := r.Apply(ctx, c, m, Route{})
	if err != nil {
		t.Fatalf("Apply in dev-team failed: %v", err)
	}
	dep, err := client.AppsV1().Deployments("dev-team").Get(ctx, DeployedName("demo"), metav1.GetOptions{})
	if err != nil || dep.UID != depUID {
		t.Fatalf("expected deployment in dev-team: dep=%+v err=%v", dep, err)
	}
	if _, err := client.AppsV1().Deployments("prod-team").Get(ctx, DeployedName("demo"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("prod-team must not receive dev deployment: %v", err)
	}

	// Simulate controller readiness in dev-team and verify Observe converges.
	rs, err := client.AppsV1().ReplicaSets("dev-team").Create(ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "demo-rs",
			Namespace:       "dev-team",
			Labels:          copyLabels(dep.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: ptr(true)}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods("dev-team").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "demo-pod",
			Namespace:       "dev-team",
			Labels:          copyLabels(dep.Spec.Template.Labels),
			Annotations:     copyLabels(dep.Spec.Template.Annotations),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}},
		},
		Spec: corev1.PodSpec{
			NodeName:   a.config.Node.Name,
			Containers: []corev1.Container{{Name: "app", Image: c.Release.Image}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: "docker-pullable://" + c.Release.Image, RestartCount: 0}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments("dev-team").UpdateStatus(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	ev, err := r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil || !ev.KubernetesReady || ev.DeploymentUID != dep.UID {
		t.Fatalf("Observe in dev-team should report KubernetesReady: ev=%+v err=%v", ev, err)
	}

	// FollowLogs accepts dev-team and rejects mismatched/forbidden namespaces.
	stream, err := r.FollowLogs(ctx, c, LogRequest{Namespace: "dev-team", PodName: pod.Name, PodUID: pod.UID, Container: "app", RestartCount: 0})
	if err != nil {
		t.Fatalf("FollowLogs in dev-team failed: %v", err)
	}
	_ = stream.Close()

	for _, badNS := range []string{"prod-team", "build-team", "yumme-system", "kube-system"} {
		if _, err := r.FollowLogs(ctx, c, LogRequest{Namespace: badNS, PodName: pod.Name, PodUID: pod.UID, Container: "app", RestartCount: 0}); !errors.Is(err, ErrOwnership) {
			t.Fatalf("FollowLogs must reject namespace %q with ErrOwnership, got %v", badNS, err)
		}
	}

	// Reject releases with forbidden environment slugs on Apply/Observe.
	badChange := c
	badChange.Release.EnvironmentSlug = "build"
	if _, err := r.Apply(ctx, badChange, m, Route{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Apply must reject forbidden env slug 'build', got %v", err)
	}
	if _, err := r.Observe(ctx, badChange, runtimeconfig.TypeWorker); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Observe must reject forbidden env slug 'build', got %v", err)
	}
}

func TestEnvNamespaceCleanupIsolation(t *testing.T) {
	a, client, _ := fixture(t)
	if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "prod", "team", "workspace-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "dev", "team", "workspace-1"); err != nil {
		t.Fatal(err)
	}
	meta := func(ns, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: ns, Name: name, ResourceVersion: "11", Labels: labelsFor("workspace-1", "app-1", a.config.Node.UID)}
	}
	for _, ns := range []string{"prod-team", "dev-team"} {
		if _, err := client.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{ObjectMeta: meta(ns, DeployedName("demo"))}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: meta(ns, "demo-default-pvc-data")}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// Reject forbidden environment slug.
	badTask := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo", EnvironmentSlug: "build"}
	if _, _, err := a.CleanupApplication(ctx, badTask, func(context.Context) error { return nil }); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CleanupApplication must reject env 'build', got %v", err)
	}

	// Clean dev-team including volumes; prod-team must stay intact.
	devTask := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo", EnvironmentSlug: "dev", DeleteVolumes: true}
	noop := func(context.Context) error { return nil }
	// Pass 1 deletes workload, pass 2 deletes PVC, pass 3 confirms clean.
	if done, _, err := a.CleanupApplication(ctx, devTask, noop); err != nil || done {
		t.Fatalf("pass 1: done=%v err=%v", done, err)
	}
	if done, _, err := a.CleanupApplication(ctx, devTask, noop); err != nil || done {
		t.Fatalf("pass 2: done=%v err=%v", done, err)
	}
	if done, hasVolumes, err := a.CleanupApplication(ctx, devTask, noop); err != nil || !done || hasVolumes {
		t.Fatalf("pass 3: done=%v volumes=%v err=%v", done, hasVolumes, err)
	}

	if _, err := client.AppsV1().Deployments("dev-team").Get(ctx, DeployedName("demo"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("dev-team deployment should be deleted: %v", err)
	}
	if _, err := client.AppsV1().Deployments("prod-team").Get(ctx, DeployedName("demo"), metav1.GetOptions{}); err != nil {
		t.Fatalf("prod-team deployment must remain untouched: %v", err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("prod-team").Get(ctx, "demo-default-pvc-data", metav1.GetOptions{}); err != nil {
		t.Fatalf("prod-team PVC must remain untouched: %v", err)
	}
	// Whole-application cleanup must visit both runtime namespaces on this cluster.
	if _, err := client.CoreV1().ConfigMaps("dev-team").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "demo-config", UID: "config", ResourceVersion: "13", Labels: labelsFor("workspace-1", "app-1", a.config.Node.UID)}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	devTask.EnvironmentSlug = ""
	if done, volumes, err := a.CleanupApplication(ctx, devTask, noop); err != nil || done || !volumes {
		t.Fatalf("whole cleanup: %v %v %v", done, volumes, err)
	}
	if _, err := client.CoreV1().ConfigMaps("dev-team").Get(ctx, "demo-config", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("dev config survived: %v", err)
	}
	if _, err := client.AppsV1().Deployments("prod-team").Get(ctx, DeployedName("demo"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("prod deployment survived: %v", err)
	}
}

func TestRunBackupJobEnvNamespacesAndForbiddenRejection(t *testing.T) {
	for _, ns := range []string{"dev-demo", "staging-team"} {
		t.Run("allow_"+ns, func(t *testing.T) {
			spec := backupBaseSpec()
			spec.Namespace = ns
			spec.PollInterval = 5 * time.Millisecond
			client := backupTestClientset(t)
			results := runBackupJobAsync(t, client, spec)
			jobName := settleBackupJob(t, client, ns, false)
			result := awaitBackupResult(t, results)
			if !result.OK || result.JobName != jobName {
				t.Fatalf("expected backup Job in %s to succeed: %+v", ns, result)
			}
		})
	}

	for _, ns := range []string{"build-team", "build-my-team", "yumme-system", "kube-system", "kube-public", "kube-node-lease", "default"} {
		t.Run("reject_"+ns, func(t *testing.T) {
			spec := backupBaseSpec()
			spec.Namespace = ns
			client := backupTestClientset(t)
			result := RunBackupJob(context.Background(), client, spec)
			if result.OK || result.ErrorCode != "INVALID_ARGUMENT" {
				t.Fatalf("expected namespace %q to be rejected with INVALID_ARGUMENT, got %+v", ns, result)
			}
		})
	}
}

func TestMetricsCollectsMultiEnvRuntimeNamespaces(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	addPod := func(ns, name string, uid types.UID) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: uid, Labels: runtimeLabels(c)},
			Spec:       corev1.PodSpec{NodeName: a.config.Node.Name},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		if err := client.Tracker().Add(p); err != nil {
			t.Fatal(err)
		}
	}
	addPod("dev-team", "pod-dev", "uid-dev")
	addPod("staging-team", "pod-staging", "uid-staging")
	addPod("prod-team", "pod-prod", "uid-prod")
	addPod("build-team", "pod-build", "uid-build")
	addPod("yumme-system", "pod-sys", "uid-sys")
	addPod("kube-system", "pod-kube", "uid-kube")

	var b strings.Builder
	b.WriteString("# TYPE container_memory_working_set_bytes gauge\n")
	for _, entry := range []struct{ ns, pod string }{
		{"dev-team", "pod-dev"},
		{"staging-team", "pod-staging"},
		{"prod-team", "pod-prod"},
		{"build-team", "pod-build"},
		{"yumme-system", "pod-sys"},
		{"kube-system", "pod-kube"},
	} {
		b.WriteString(fmt.Sprintf("container_memory_working_set_bytes{namespace=%q,pod=%q,container=\"app\"} 1024\n", entry.ns, entry.pod))
	}

	m := &MetricsCollector{adapter: a, previous: map[metricIdentity]cpuPoint{}}
	samples, err := m.samples(ctx, [][]byte{[]byte(b.String())}, time.Unix(2000, 0))
	if err != nil {
		t.Fatal(err)
	}
	got := map[types.UID]bool{}
	for _, sample := range samples {
		got[sample.PodUID] = true
	}
	for _, want := range []types.UID{"uid-dev", "uid-staging", "uid-prod"} {
		if !got[want] {
			t.Fatalf("expected metric sample for %s, got %+v", want, got)
		}
	}
	for _, forbidden := range []types.UID{"uid-build", "uid-sys", "uid-kube"} {
		if got[forbidden] {
			t.Fatalf("must not collect metric sample for forbidden namespace pod %s", forbidden)
		}
	}
}

func TestWholeAppCleanupWaitsForNonDefaultSlotEndpointSlices(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	a := r.adapter
	c.Release.SpaceSlug = "team"
	c.Release.AppName = "demo"
	if err := a.BootstrapRuntimeNamespaceForEnv(ctx, "prod", "team", c.Release.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	owner := labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, a.config.Node.UID, "worker")
	owner[discoveryv1.LabelServiceName] = DeployedNameFor("demo", "worker")
	if _, err := client.DiscoveryV1().EndpointSlices("prod-team").Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-worker-slice",
			Namespace: "prod-team",
			Labels:    owner,
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	done, _, err := a.CleanupApplication(ctx, CleanupTask{
		WorkspaceID:   c.Release.WorkspaceID,
		ApplicationID: c.Release.ApplicationID,
		SpaceSlug:     "team",
		AppName:       "demo",
	}, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("CleanupApplication error: %v", err)
	}
	if done {
		t.Fatal("whole-app cleanup must wait for non-default slot EndpointSlice removal")
	}
}

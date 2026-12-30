package kube

// Cleanup isolation tests for the workload-role era: owned CronJobs, hook
// jobs and manual trigger jobs are cleaned with strict ownership while other
// slots and foreign (backup) jobs stay untouched.

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func cleanupCronFixture(t *testing.T) (*Adapter, *fake.Clientset, string) {
	t.Helper()
	a, client, _ := fixture(t)
	runtimeNS := RuntimeNamespaceFor("team")
	if err := a.BootstrapRuntimeNamespace(ctx, "team", "workspace-1"); err != nil {
		t.Fatal(err)
	}
	owner := labelsForDeployment("workspace-1", "app-1", a.config.Node.UID, "default")
	cronLabels := copyLabels(owner)
	cronLabels[LabelWorkloadRole] = WorkloadRoleCron
	cronLabels[LabelRelease] = "release-1"
	cronLabels[LabelGeneration] = "1"
	cronLabels[LabelOperation] = "operation-1"
	jobLabels := copyLabels(cronLabels)
	jobLabels[LabelWorkloadRole] = WorkloadRoleCron
	meta := func(name, role string) metav1.ObjectMeta {
		labels := copyLabels(jobLabels)
		labels[LabelWorkloadRole] = role
		return metav1.ObjectMeta{Name: name, Namespace: runtimeNS, ResourceVersion: "42", Labels: labels}
	}
	// Owned CronJob sharing the canonical deployed name.
	cronJob := &batchv1.CronJob{ObjectMeta: func() metav1.ObjectMeta {
		m := meta(DeployedNameFor("demo", "default"), WorkloadRoleCron)
		return m
	}(), Spec: batchv1.CronJobSpec{Schedule: "*/5 * * * *", JobTemplate: batchv1.JobTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: copyLabels(cronLabels)}}}}
	if _, err := client.BatchV1().CronJobs(runtimeNS).Create(ctx, cronJob, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Hook job pod + manual trigger job pod (owned by jobs, hook role on hook).
	hookPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "yh-hook", Namespace: runtimeNS, ResourceVersion: "42", Labels: withRole(jobLabels, WorkloadRoleHook)}}
	if _, err := client.CoreV1().Pods(runtimeNS).Create(ctx, hookPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	triggerJob := &batchv1.Job{ObjectMeta: meta("yc-trigger", WorkloadRoleCron)}
	if _, err := client.BatchV1().Jobs(runtimeNS).Create(ctx, triggerJob, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	triggerPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "yc-trigger-pod", Namespace: runtimeNS, ResourceVersion: "42", Labels: copyLabels(jobLabels)}}
	if _, err := client.CoreV1().Pods(runtimeNS).Create(ctx, triggerPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Another slot's cronjob (worker slot) must stay untouched.
	otherSlot := copyLabels(owner)
	otherSlot[LabelDeployment] = "worker"
	otherSlot[LabelWorkloadRole] = WorkloadRoleCron
	otherCron := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: DeployedNameFor("demo", "worker"), Namespace: runtimeNS, ResourceVersion: "42", Labels: otherSlot}, Spec: batchv1.CronJobSpec{Schedule: "0 * * * *"}}
	if _, err := client.BatchV1().CronJobs(runtimeNS).Create(ctx, otherCron, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// A foreign backup job (managed worker label but no workspace ownership)
	// must never be listed by cleanup.
	backup := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "backup-job", Namespace: runtimeNS, ResourceVersion: "42", Labels: map[string]string{LabelManaged: "worker", LabelApplication: "app-1", LabelOperation: "backup"}}}
	if _, err := client.BatchV1().Jobs(runtimeNS).Create(ctx, backup, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return a, client, runtimeNS
}

func TestCleanupApplicationRemovesCronJobsAndJobs(t *testing.T) {
	a, client, runtimeNS := cleanupCronFixture(t)
	task := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo", DeploymentName: "default"}
	client.ClearActions()
	check := func(context.Context) error { return nil }
	done, hasVolumes, err := a.CleanupApplication(ctx, task, check)
	if err != nil || done || hasVolumes {
		t.Fatalf("first cleanup round: done=%v volumes=%v err=%v", done, hasVolumes, err)
	}
	deleted := map[string]bool{}
	for _, action := range client.Actions() {
		if d, ok := action.(ktesting.DeleteAction); ok {
			deleted[d.GetName()] = true
		}
	}
	if !deleted[DeployedNameFor("demo", "default")] {
		t.Fatalf("owned cronjob must be deleted: %v", deleted)
	}
	if !deleted["yc-trigger"] || !deleted["yh-hook"] || !deleted["yc-trigger-pod"] {
		t.Fatalf("owned jobs/pods must be deleted: %v", deleted)
	}
	if deleted[DeployedNameFor("demo", "worker")] || deleted["backup-job"] {
		t.Fatalf("other slot cronjob and foreign backup job must stay: %v", deleted)
	}
	// The other slot's cronjob and the backup job survive.
	if _, err := client.BatchV1().CronJobs(runtimeNS).Get(ctx, DeployedNameFor("demo", "worker"), metav1.GetOptions{}); err != nil {
		t.Fatal("other slot cronjob must survive")
	}
	if _, err := client.BatchV1().Jobs(runtimeNS).Get(ctx, "backup-job", metav1.GetOptions{}); err != nil {
		t.Fatal("foreign backup job must survive")
	}
	// Second round converges once deletions are processed (fake deletes are
	// immediate): no owned workload remains for the slot.
	if _, _, err := a.CleanupApplication(ctx, task, check); err != nil {
		t.Fatalf("second cleanup round: %v", err)
	}
}

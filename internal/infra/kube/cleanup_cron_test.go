package kube

// Cleanup isolation tests for the workload-role era: owned CronJobs, hook
// jobs and manual trigger jobs are cleaned with strict ownership while other
// slots and foreign (backup) jobs stay untouched.

import (
	"context"
	"strconv"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

func TestCleanupApplicationSuspendsWithFreshRVBeforeDelete(t *testing.T) {
	a, client, runtimeNS := cleanupCronFixture(t)
	cronName := DeployedNameFor("demo", "default")
	rv := int64(100)
	client.PrependReactor("update", "cronjobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		cj := action.(ktesting.UpdateAction).GetObject().(*batchv1.CronJob).DeepCopy()
		if cj.Name == cronName {
			if cj.Spec.Suspend == nil || !*cj.Spec.Suspend {
				t.Errorf("CronJob update must set Spec.Suspend=true")
			}
			rv++
			cj.ResourceVersion = strconv.FormatInt(rv, 10)
			if err := client.Tracker().Update(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, cj, cj.Namespace); err != nil {
				return true, nil, err
			}
			return true, cj, nil
		}
		return false, nil, nil
	})
	client.PrependReactor("delete", "cronjobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		del := action.(ktesting.DeleteAction)
		if del.GetName() != cronName {
			return false, nil, nil
		}
		obj, err := client.Tracker().Get(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, runtimeNS, cronName)
		if err != nil {
			return true, nil, err
		}
		stored := obj.(*batchv1.CronJob)
		opts := del.GetDeleteOptions()
		if opts.Preconditions == nil || opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion != stored.ResourceVersion {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, cronName, nil)
		}
		return false, nil, nil
	})

	task := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo", DeploymentName: "default"}
	client.ClearActions()
	done, _, err := a.CleanupApplication(ctx, task, func(context.Context) error { return nil })
	if err != nil || done {
		t.Fatalf("cleanup with RV bump failed: done=%v err=%v", done, err)
	}
	if rv != 101 {
		t.Fatalf("expected exactly one CronJob suspend update bumping RV to 101, got %d", rv)
	}
	if _, err := client.BatchV1().CronJobs(runtimeNS).Get(ctx, cronName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected CronJob to be deleted, got %v", err)
	}
}

func TestCleanupApplicationCronJobUpdateConflictSkipsDelete(t *testing.T) {
	a, client, _ := cleanupCronFixture(t)
	cronName := DeployedNameFor("demo", "default")
	client.PrependReactor("update", "cronjobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, cronName, nil)
	})
	deleteCalled := false
	client.PrependReactor("delete", "cronjobs", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.(ktesting.DeleteAction).GetName() == cronName {
			deleteCalled = true
		}
		return false, nil, nil
	})

	task := CleanupTask{WorkspaceID: "workspace-1", ApplicationID: "app-1", SpaceSlug: "team", AppName: "demo", DeploymentName: "default"}
	_, _, err := a.CleanupApplication(ctx, task, func(context.Context) error { return nil })
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict error from CronJob update, got %v", err)
	}
	if deleteCalled {
		t.Fatal("Delete must not be called when CronJob suspend Update returns 409 Conflict")
	}
}

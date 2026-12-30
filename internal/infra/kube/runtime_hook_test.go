package kube

import (
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// hookMaterialized returns a WORKER materialized snapshot carrying a
// pre-deploy hook, matching the runtimeFixture change coordinates.
func hookMaterialized(c RuntimeChange) runtimeconfig.Materialized {
	m := materialized(c, false)
	m.View.PreDeployHook = &runtimeconfig.PreDeployHook{Command: []string{"/app/migrate", "--lock"}, Args: []string{"--fast"}, TimeoutSeconds: 120, WorkingDir: "/work"}
	return m
}

func TestPreparePreDeployHookCreatesSuspendedJob(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)
	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	name := HookJobName(c)
	if len(name) != len("yh-")+32 || name[:3] != "yh-" {
		t.Fatalf("hook job name = %s", name)
	}
	if evidence.JobName != name || evidence.JobUID == "" || evidence.Phase != HookPhasePrepared {
		t.Fatalf("prepare evidence = %+v", evidence)
	}
	job, err := client.BatchV1().Jobs("runtime").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend || job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Fatalf("hook job must be created suspended with backoffLimit 0: %+v", job.Spec)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 120 || job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("hook job deadline/ttl = %+v", job.Spec)
	}
	if job.Labels[LabelWorkloadRole] != WorkloadRoleHook || job.Spec.Template.Labels[LabelWorkloadRole] != WorkloadRoleHook {
		t.Fatal("hook job/pod template must carry the hook workload role")
	}
	if job.Spec.Template.Annotations[annotationSnapshot] != fingerprint(c.Release) {
		t.Fatal("hook pod template missing snapshot fingerprint")
	}
	container := job.Spec.Template.Spec.Containers[0]
	if container.Name != "app" || container.Image != c.Release.Image || container.WorkingDir != "/work" ||
		len(container.Command) != 2 || container.Command[1] != "--lock" || len(container.Args) != 1 {
		t.Fatalf("hook container = %+v", container)
	}
	if job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatal("hook pod restart policy must be Never")
	}
	if !containsEnv(container.Env, "YUMME_OPERATION_ID", c.OperationID) || !containsEnv(container.Env, "PUBLIC", "public") {
		t.Fatalf("hook env missing operation id or release variables: %+v", container.Env)
	}
	if _, sensitive := findEnvSecretRef(container.Env, "PASSWORD"); !sensitive {
		t.Fatal("hook sensitive variable must use SecretKeyRef")
	}
	// STRICTLY no PVC volumes, no probes, no container ports.
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			t.Fatal("hook job must never mount PVC volumes")
		}
	}
	if container.Ports != nil || container.ReadinessProbe != nil || container.LivenessProbe != nil || container.StartupProbe != nil {
		t.Fatal("hook container must have no ports or probes")
	}
	// Release config files are mounted read-only; env secret references point
	// at the release Secret.
	if len(container.VolumeMounts) != 2 {
		t.Fatalf("hook config file mounts = %+v", container.VolumeMounts)
	}
	// Idempotent re-prepare converges on the same job.
	second, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	if second.JobUID != evidence.JobUID || second.JobName != evidence.JobName {
		t.Fatalf("re-prepare diverged: %+v vs %+v", second, evidence)
	}
}

func containsEnv(env []corev1.EnvVar, name, value string) bool {
	for _, item := range env {
		if item.Name == name && item.Value == value && item.ValueFrom == nil {
			return true
		}
	}
	return false
}

func findEnvSecretRef(env []corev1.EnvVar, name string) (*corev1.EnvVar, bool) {
	for i, item := range env {
		if item.Name == name && item.ValueFrom != nil && item.ValueFrom.SecretKeyRef != nil {
			return &env[i], true
		}
	}
	return nil, false
}

func TestPreparePreDeployHookRejectsInvalidChanges(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	// Missing hook.
	if _, err := r.PreparePreDeployHook(ctx, c, materialized(c, false)); err == nil {
		t.Fatal("missing hook must fail")
	}
	// CRONJOB type never runs hooks.
	cron := hookMaterialized(c)
	cron.View.Type = runtimeconfig.TypeCronJob
	cron.View.Cron = &runtimeconfig.CronSchedule{Schedule: "*/5 * * * *"}
	if _, err := r.PreparePreDeployHook(ctx, c, cron); err == nil {
		t.Fatal("CRONJOB must not run pre-deploy hooks")
	}
}

func TestUnsuspendPreDeployHookTwoPhaseBarrier(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)
	name := HookJobName(c)
	api := client.BatchV1().Jobs("runtime")

	// Empty authorization and missing job → invalid / outcome unknown.
	if _, err := r.UnsuspendPreDeployHook(ctx, c, m, ""); err == nil {
		t.Fatal("empty authorized UID must fail")
	}
	if _, err := r.UnsuspendPreDeployHook(ctx, c, m, "uid-unknown"); !isOutcomeUnknown(err) {
		t.Fatalf("missing job must be ErrHookOutcomeUnknown, got %v", err)
	}

	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	// Wrong UID rejected.
	if _, err := r.UnsuspendPreDeployHook(ctx, c, m, "uid-forged"); err == nil || isOutcomeUnknown(err) {
		t.Fatalf("wrong UID must fail with ownership, got %v", err)
	}
	// Authorized UID unsuspends.
	started, err := r.UnsuspendPreDeployHook(ctx, c, m, evidence.JobUID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Phase != HookPhaseRunning {
		t.Fatalf("unsuspended hook phase = %s", started.Phase)
	}
	job, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.Suspend == nil || *job.Spec.Suspend {
		t.Fatal("hook job must be unsuspended after the barrier")
	}
	// NEVER recreate: delete the job, unsuspend again → outcome unknown.
	if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.UnsuspendPreDeployHook(ctx, c, m, evidence.JobUID); !isOutcomeUnknown(err) {
		t.Fatalf("deleted job must be ErrHookOutcomeUnknown, got %v", err)
	}
	if _, err := api.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("unsuspend must never recreate a missing hook job")
	}
}

func isOutcomeUnknown(err error) bool {
	return err != nil && err.Error() == "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN" || containsOutcomeUnknown(err)
}

func containsOutcomeUnknown(err error) bool {
	for err != nil {
		if err.Error() == "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN" {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestObservePreDeployHookPhases(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)
	name := HookJobName(c)
	api := client.BatchV1().Jobs("runtime")

	// Missing job → outcome unknown.
	if _, err := r.ObservePreDeployHook(ctx, c, ""); !isOutcomeUnknown(err) {
		t.Fatalf("observe missing job = %v", err)
	}

	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	observed, err := r.ObservePreDeployHook(ctx, c, evidence.JobUID)
	if err != nil {
		t.Fatal(err)
	}
	if observed.Phase != HookPhasePrepared || observed.ErrorCode != "" {
		t.Fatalf("prepared observation = %+v", observed)
	}
	// UID mismatch rejected.
	if _, err := r.ObservePreDeployHook(ctx, c, "uid-forged"); err == nil || isOutcomeUnknown(err) {
		t.Fatal("UID mismatch must fail")
	}

	// RUNNING after unsuspend.
	if _, err := r.UnsuspendPreDeployHook(ctx, c, m, evidence.JobUID); err != nil {
		t.Fatal(err)
	}
	observed, err = r.ObservePreDeployHook(ctx, c, evidence.JobUID)
	if err != nil || observed.Phase != HookPhaseRunning {
		t.Fatalf("running observation = %+v %v", observed, err)
	}

	// SUCCEEDED with the Complete condition.
	job, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.Status.Succeeded = 1
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
	if _, err := api.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	observed, err = r.ObservePreDeployHook(ctx, c, evidence.JobUID)
	if err != nil || observed.Phase != HookPhaseSucceeded {
		t.Fatalf("succeeded observation = %+v %v", observed, err)
	}

	// FAILED with DeadlineExceeded → timeout code.
	job, _ = api.Get(ctx, name, metav1.GetOptions{})
	job.Status.Succeeded = 0
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}
	if _, err := api.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	observed, err = r.ObservePreDeployHook(ctx, c, evidence.JobUID)
	if err != nil || observed.Phase != HookPhaseFailed || observed.ErrorCode != HookErrorCodeTimeout {
		t.Fatalf("timeout observation = %+v %v", observed, err)
	}

	// FAILED with any other reason → generic failure code (never log content).
	job, _ = api.Get(ctx, name, metav1.GetOptions{})
	job.Status.Succeeded = 0
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	if _, err := api.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	observed, err = r.ObservePreDeployHook(ctx, c, evidence.JobUID)
	if err != nil || observed.ErrorCode != HookErrorCodeFailed {
		t.Fatalf("failure observation = %+v %v", observed, err)
	}
}

func TestDeletePreDeployHookPreconditions(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)
	name := HookJobName(c)
	api := client.BatchV1().Jobs("runtime")

	// Absence is already the desired state.
	if err := r.DeletePreDeployHook(ctx, c); err != nil {
		t.Fatalf("delete missing hook = %v", err)
	}
	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.DeletePreDeployHook(ctx, c); err != nil {
		t.Fatalf("delete hook = %v", err)
	}
	if _, err := api.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("hook job must be gone after delete")
	}
	_ = evidence
}

// TestObserveIgnoresHookAndCronPods proves hook pods and cron pods never
// appear as orphan Deployment pods, for both new-role and legacy selectors.
func TestObserveIgnoresHookAndCronPods(t *testing.T) {
	r, client, c, m := runtimeFixture(t)
	if _, err := r.Apply(ctx, c, m, Route{}); err != nil {
		t.Fatal(err)
	}
	ns := "runtime"
	d, err := client.AppsV1().Deployments(ns).Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate controller convergence: one managed ReplicaSet plus one ready app pod.
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: ns, UID: "rs-uid", Labels: copyLabels(d.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr(true)}}}}
	_ = client.Tracker().Add(rs)
	appPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: ns, UID: "app-pod-uid", Labels: copyLabels(d.Spec.Template.Labels), Annotations: copyLabels(d.Spec.Template.Annotations), OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr(true)}}}, Spec: *d.Spec.Template.Spec.DeepCopy(), Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ImageID: image}}}}
	_ = client.Tracker().Add(appPod)
	// A hook pod: same ownership labels, hook role, owned by a Job.
	hookPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "yh-hook", Namespace: ns, UID: "hook-pod-uid", Labels: withRole(runtimeLabels(c), WorkloadRoleHook), OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "yh-hook", UID: "hook-job-uid", Controller: ptr(true)}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	_ = client.Tracker().Add(hookPod)
	// A cron pod: cron role, also carrying deployment ownership labels.
	cronPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "yc-cron", Namespace: ns, UID: "cron-pod-uid", Labels: withRole(runtimeLabels(c), WorkloadRoleCron), OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "yc-cron", UID: "cron-job-uid", Controller: ptr(true)}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	_ = client.Tracker().Add(cronPod)
	// Converge the deployment status for the single replica.
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if _, err := client.AppsV1().Deployments(ns).UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	e, err := r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Pods) != 1 || e.Pods[0].Name != "app-pod" {
		t.Fatalf("observe must only see the app pod: %+v", e.Pods)
	}
	if !e.Ready || !e.OldPodsExited || !e.KubernetesReady {
		t.Fatalf("hook/cron pods must not break convergence: %+v", e)
	}

	// Legacy deployment: selector without the role label; hook/cron pods
	// still match that selector and must still be skipped.
	legacy := withRole(runtimeLabels(c), WorkloadRoleApp)
	delete(legacy, LabelWorkloadRole)
	d.Spec.Selector.MatchLabels = legacy
	d.Spec.Template.Labels = legacy
	if _, err := client.AppsV1().Deployments(ns).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	appPod.Labels = legacy
	if _, err := client.CoreV1().Pods(ns).Update(ctx, appPod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e, err = r.Observe(ctx, c, runtimeconfig.TypeWorker)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Pods) != 1 || !e.OldPodsExited {
		t.Fatalf("legacy selector must still skip hook/cron pods: pods=%+v oldExited=%v", e.Pods, e.OldPodsExited)
	}
}

func withRole(labels map[string]string, role string) map[string]string {
	result := copyLabels(labels)
	result[LabelWorkloadRole] = role
	return result
}

func TestUnsuspendPreDeployHookNilSuspendNoOp(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)
	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	api := client.BatchV1().Jobs("runtime")
	job, err := api.Get(ctx, evidence.JobName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.Spec.Suspend = nil
	if _, err := api.Update(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	got, err := r.UnsuspendPreDeployHook(ctx, c, m, evidence.JobUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != HookPhaseRunning {
		t.Fatalf("nil Suspend must be treated as running, got %+v", got)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatal("UnsuspendPreDeployHook must not patch when Suspend is nil")
		}
	}
}

func TestVerifyHookJobOwnershipStrictLabels(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	c.ExpectedGeneration = 2
	m := hookMaterialized(c)
	base, err := r.hookJob(c, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyHookJobOwnership(base, c); err != nil {
		t.Fatalf("valid hook job rejected: %v", err)
	}
	for _, tc := range []struct {
		name  string
		label string
		value string
	}{
		{"wrong operation", LabelOperation, "other-op"},
		{"stale generation", LabelGeneration, "1"},
		{"wrong release", LabelRelease, "other-release"},
	} {
		job := base.DeepCopy()
		job.Labels[tc.label] = tc.value
		if err := verifyHookJobOwnership(job, c); !errors.Is(err, ErrOwnership) {
			t.Fatalf("%s: expected ErrOwnership, got %v", tc.name, err)
		}
	}
}

func TestPrepareAndObservePreDeployHookCheckNode(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := hookMaterialized(c)

	// Mark the only node unschedulable: PreparePreDeployHook must fail checkNode.
	node, err := client.CoreV1().Nodes().Get(ctx, "worker", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Spec.Unschedulable = true
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PreparePreDeployHook(ctx, c, m); !errors.Is(err, ErrNotReady) {
		t.Fatalf("PreparePreDeployHook must fail checkNode when node unschedulable, got %v", err)
	}

	// Restore node and create the hook; ObservePreDeployHook must reject wrong node identity.
	node.Spec.Unschedulable = false
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	evidence, err := r.PreparePreDeployHook(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	wrong := c
	wrong.Release.Placement.UID = types.UID("other-node-uid")
	if _, err := r.ObservePreDeployHook(ctx, wrong, evidence.JobUID); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ObservePreDeployHook must fail checkNodeIdentity on wrong node UID, got %v", err)
	}
}

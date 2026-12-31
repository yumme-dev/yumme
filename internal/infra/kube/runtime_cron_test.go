package kube

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// cronMaterialized returns a CRONJOB materialized snapshot with a full cron
// schedule matching the runtimeFixture change coordinates.
func cronMaterialized(c RuntimeChange) runtimeconfig.Materialized {
	m := materialized(c, false)
	m.View.Type = runtimeconfig.TypeCronJob
	m.View.Port = 0
	m.View.Probe = runtimeconfig.Probe{}
	m.View.Cron = &runtimeconfig.CronSchedule{Schedule: "*/5 * * * *", TimeZone: "Asia/Shanghai", ConcurrencyPolicy: "Forbid", ActiveDeadlineSeconds: 600, SuccessfulJobsHistoryLimit: 5, FailedJobsHistoryLimit: 0}
	return m
}

func TestApplyCronJobCreatesAndRenders(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	ns := "runtime"
	name := DeployedNameForRelease(c.Release)

	// Legacy workload objects from a pre-CRONJOB revision of the same slot.
	legacyDeployment := &appsv1.Deployment{ObjectMeta: runtimeMeta(name, ns, c), Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.EffectiveDeploymentName())}}}
	if _, err := client.AppsV1().Deployments(ns).Create(ctx, legacyDeployment, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	legacyService := &corev1.Service{ObjectMeta: runtimeMeta(name, ns, c)}
	if _, err := client.CoreV1().Services(ns).Create(ctx, legacyService, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	uid, err := r.ApplyCronJob(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	if uid == "" {
		t.Fatal("ApplyCronJob must return the CronJob UID")
	}
	cronJob, err := client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cronJob.UID != uid {
		t.Fatalf("returned UID mismatch: %s vs %s", cronJob.UID, uid)
	}
	if cronJob.Labels[LabelWorkloadRole] != WorkloadRoleCron ||
		cronJob.Spec.JobTemplate.Labels[LabelWorkloadRole] != WorkloadRoleCron ||
		cronJob.Spec.JobTemplate.Spec.Template.Labels[LabelWorkloadRole] != WorkloadRoleCron {
		t.Fatal("CronJob/JobTemplate/pod template must carry the cron workload role")
	}
	if cronJob.Spec.Schedule != "*/5 * * * *" || cronJob.Spec.TimeZone == nil || *cronJob.Spec.TimeZone != "Asia/Shanghai" {
		t.Fatalf("schedule/timezone = %s %+v", cronJob.Spec.Schedule, cronJob.Spec.TimeZone)
	}
	if cronJob.Spec.ConcurrencyPolicy != batchv1.ConcurrencyPolicy("Forbid") || cronJob.Spec.Suspend == nil || *cronJob.Spec.Suspend {
		t.Fatalf("concurrency/suspend = %s %+v", cronJob.Spec.ConcurrencyPolicy, cronJob.Spec.Suspend)
	}
	if cronJob.Spec.StartingDeadlineSeconds != nil || *cronJob.Spec.SuccessfulJobsHistoryLimit != 5 {
		t.Fatalf("startingDeadline/history = %+v %d", cronJob.Spec.StartingDeadlineSeconds, *cronJob.Spec.SuccessfulJobsHistoryLimit)
	}
	// FailedJobsHistoryLimit 0 renders as the default.
	if *cronJob.Spec.FailedJobsHistoryLimit != DefaultCronJobHistoryLimit {
		t.Fatalf("failed history default = %d", *cronJob.Spec.FailedJobsHistoryLimit)
	}
	if cronJob.Spec.JobTemplate.Spec.ActiveDeadlineSeconds == nil || *cronJob.Spec.JobTemplate.Spec.ActiveDeadlineSeconds != 600 {
		t.Fatalf("job active deadline = %+v", cronJob.Spec.JobTemplate.Spec.ActiveDeadlineSeconds)
	}
	container := cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	if container.Name != "app" || container.Image != c.Release.Image {
		t.Fatalf("cron container = %+v", container)
	}
	if cronJob.Spec.JobTemplate.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Fatal("cron pod restart policy must be OnFailure")
	}
	if cronJob.Spec.JobTemplate.Spec.Template.Annotations[annotationSnapshot] != fingerprint(c.Release) {
		t.Fatal("cron pod template missing snapshot fingerprint")
	}
	// Legacy objects removed with ownership checks.
	if _, err := client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("legacy deployment must be removed")
	}
	if _, err := client.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("legacy service must be removed")
	}

	// Second apply updates in place (same UID).
	updated := cronMaterialized(c)
	updated.View.Cron.Schedule = "0 2 * * *"
	if _, err := r.ApplyCronJob(ctx, c, updated); err != nil {
		t.Fatal(err)
	}
	cronJob, _ = client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
	if cronJob.UID != uid || cronJob.Spec.Schedule != "0 2 * * *" {
		t.Fatalf("cronjob update diverged: uid=%s schedule=%s", cronJob.UID, cronJob.Spec.Schedule)
	}
}

func TestApplyCronJobRejectsNonCronChanges(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	worker := materialized(c, false)
	if _, err := r.ApplyCronJob(ctx, c, worker); err == nil {
		t.Fatal("non-CRONJOB change must not create a CronJob")
	}
	cron := cronMaterialized(c)
	cron.View.Cron = nil
	if _, err := r.ApplyCronJob(ctx, c, cron); err == nil {
		t.Fatal("CRONJOB without schedule must fail")
	}
}

func TestSuspendCronJobToggle(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	ns := "runtime"
	name := DeployedNameForRelease(c.Release)
	get := func() bool {
		cronJob, err := client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return cronJob.Spec.Suspend != nil && *cronJob.Spec.Suspend
	}
	// The applied schedule starts suspended=false (Suspended omitted).
	if get() {
		t.Fatal("applied cron must start unsuspended")
	}
	if err := r.SuspendCronJob(ctx, c, true); err != nil {
		t.Fatal(err)
	}
	if !get() {
		t.Fatal("SuspendCronJob(true) must suspend")
	}
	// Idempotent no-op.
	if err := r.SuspendCronJob(ctx, c, true); err != nil {
		t.Fatal(err)
	}
	if err := r.SuspendCronJob(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	if get() {
		t.Fatal("SuspendCronJob(false) must resume")
	}
}

func TestObserveCronJobEvidence(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	m.View.Cron.Suspended = true
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	evidence, err := r.ObserveCronJob(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.CronJobName != DeployedNameForRelease(c.Release) || evidence.UID == "" {
		t.Fatalf("cron evidence identity = %+v", evidence)
	}
	if !evidence.CorrectGeneration || !evidence.CorrectDigest || !evidence.Suspended || evidence.ActiveJobs != 0 {
		t.Fatalf("cron evidence = %+v", evidence)
	}
	// Stale generation label fails the evidence (a NEWER generation would be
	// rejected outright by runtimeOwned — fail closed).
	ns := "runtime"
	cronJob, _ := client.BatchV1().CronJobs(ns).Get(ctx, evidence.CronJobName, metav1.GetOptions{})
	cronJob.Labels[LabelGeneration] = "0"
	if _, err := client.BatchV1().CronJobs(ns).Update(ctx, cronJob, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	evidence, err = r.ObserveCronJob(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.CorrectGeneration {
		t.Fatal("stale generation label must fail evidence")
	}
	// Tampered image fails digest evidence.
	cronJob, _ = client.BatchV1().CronJobs(ns).Get(ctx, evidence.CronJobName, metav1.GetOptions{})
	cronJob.Labels[LabelGeneration] = "1"
	cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image = "registry.example/other@sha256:" + strings.Repeat("b", 64)
	if _, err := client.BatchV1().CronJobs(ns).Update(ctx, cronJob, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	evidence, err = r.ObserveCronJob(ctx, c)
	if err != nil || evidence.CorrectDigest {
		t.Fatalf("tampered image must fail digest evidence: %+v %v", evidence, err)
	}
}

func TestTriggerCronJobIdempotentAndOwned(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	jobName, jobUID, err := r.TriggerCronJob(ctx, c, "trigger-operation-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(jobName, "yc-") || len(jobName) != len("yc-")+32 {
		t.Fatalf("trigger job name = %s", jobName)
	}
	job, err := client.BatchV1().Jobs("runtime").Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.UID != jobUID || job.Labels[LabelOperation] != "trigger-operation-1" || job.Labels[LabelWorkloadRole] != WorkloadRoleCron {
		t.Fatalf("trigger job labels = %+v", job.Labels)
	}
	found := false
	for _, owner := range job.OwnerReferences {
		if owner.Kind == "CronJob" && owner.Name == DeployedNameForRelease(c.Release) && owner.Controller != nil && *owner.Controller {
			found = true
		}
	}
	if !found {
		t.Fatal("trigger job must be owned by the CronJob")
	}
	// The trigger inherits the JobTemplate spec (same image and restart policy).
	if len(job.Spec.Template.Spec.Containers) != 1 || job.Spec.Template.Spec.Containers[0].Image != c.Release.Image {
		t.Fatalf("trigger job spec = %+v", job.Spec.Template.Spec)
	}
	// Idempotent second trigger returns the same job.
	secondName, secondUID, err := r.TriggerCronJob(ctx, c, "trigger-operation-1")
	if err != nil || secondName != jobName || secondUID != jobUID {
		t.Fatalf("second trigger diverged: %s/%s %v", secondName, secondUID, err)
	}
	for _, label := range []string{LabelDeployment, LabelRelease, LabelGeneration} {
		job.Labels[label] = "different-identity"
		if _, err := client.BatchV1().Jobs("runtime").Update(ctx, job, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.TriggerCronJob(ctx, c, "trigger-operation-1"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("mismatched %s: %v", label, err)
		}
		job.Labels[label] = cronLabels(c)[label]
		if _, err := client.BatchV1().Jobs("runtime").Update(ctx, job, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Invalid operation id rejected.
	if _, _, err := r.TriggerCronJob(ctx, c, "bad operation!"); err == nil {
		t.Fatal("invalid trigger operation id must fail")
	}
}

func TestApplyCronJobMountsPVCs(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	m.View.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/data", SizeGiB: 2}}
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	ns := "runtime"
	name := DeployedNameForRelease(c.Release)
	claimName := name + "-pvc-data"
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected PVC %s to exist: %v", claimName, err)
	}
	cronJob, err := client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	podSpec := cronJob.Spec.JobTemplate.Spec.Template.Spec
	foundVol := false
	for _, vol := range podSpec.Volumes {
		if vol.Name == "pvc-data" && vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName == claimName {
			foundVol = true
		}
	}
	if !foundVol {
		t.Fatalf("cronjob pod spec missing pvc-data volume: %+v", podSpec.Volumes)
	}
	foundMount := false
	for _, mount := range podSpec.Containers[0].VolumeMounts {
		if mount.Name == "pvc-data" && mount.MountPath == "/data" {
			foundMount = true
		}
	}
	if !foundMount {
		t.Fatalf("cronjob container missing pvc-data mount at /data: %+v", podSpec.Containers[0].VolumeMounts)
	}
}

func TestRuntimeApplyRejectsCronJob(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	if _, err := r.Apply(ctx, c, m, Route{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Runtime.Apply must reject TypeCronJob with ErrInvalid, got %v", err)
	}
}

func TestSuspendCronJobNilSuspendTreatedAsFalse(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	ns := "runtime"
	name := DeployedNameForRelease(c.Release)
	cronJob, err := client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cronJob.Spec.Suspend = nil
	if _, err := client.BatchV1().CronJobs(ns).Update(ctx, cronJob, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if err := r.SuspendCronJob(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "update" {
			t.Fatal("SuspendCronJob(false) must be a no-op when Spec.Suspend is nil")
		}
	}
	if err := r.SuspendCronJob(ctx, c, true); err != nil {
		t.Fatal(err)
	}
	cronJob, err = client.BatchV1().CronJobs(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cronJob.Spec.Suspend == nil || !*cronJob.Spec.Suspend {
		t.Fatalf("SuspendCronJob(true) must set Suspend=true when previously nil, got %+v", cronJob.Spec.Suspend)
	}
}

func TestObserveCronJobChecksNodeIdentity(t *testing.T) {
	r, _, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	if _, err := r.ApplyCronJob(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	wrong := c
	wrong.Release.Placement.UID = types.UID("other-node-uid")
	if _, err := r.ObserveCronJob(ctx, wrong); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ObserveCronJob must reject mismatched node identity with ErrOwnership, got %v", err)
	}
}

func TestTriggerCronJobAlreadyExistsVerifiesOperationAndOwner(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	m := cronMaterialized(c)
	cronUID, err := r.ApplyCronJob(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	ns := "runtime"
	opID := "trigger-op-conflict"
	jobName := "yc-" + shortHash(opID)
	baseLabels := labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.EffectiveDeploymentName())
	baseLabels[LabelRelease] = c.Release.ID
	baseLabels[LabelGeneration] = strconv.FormatInt(c.ExpectedGeneration, 10)
	baseLabels[LabelWorkloadRole] = WorkloadRoleCron
	baseLabels[LabelOperation] = "other-op"
	wrongOpJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            jobName,
			Namespace:       ns,
			Labels:          baseLabels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: DeployedNameForRelease(c.Release), UID: cronUID, Controller: ptr(true)}},
		},
	}
	if _, err := client.BatchV1().Jobs(ns).Create(ctx, wrongOpJob, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.TriggerCronJob(ctx, c, opID); !errors.Is(err, ErrOwnership) {
		t.Fatalf("existing job with wrong operation label must fail with ErrOwnership, got %v", err)
	}

	// Fix operation label, break owner UID.
	wrongOpJob.Labels[LabelOperation] = opID
	wrongOpJob.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: DeployedNameForRelease(c.Release), UID: "foreign-cron-uid", Controller: ptr(true)}}
	if _, err := client.BatchV1().Jobs(ns).Update(ctx, wrongOpJob, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.TriggerCronJob(ctx, c, opID); !errors.Is(err, ErrOwnership) {
		t.Fatalf("existing job with wrong owner UID must fail with ErrOwnership, got %v", err)
	}
}

func TestCronStopUpdatesIdentityAndTriggerRejectsChangedIdentity(t *testing.T) {
	r, client, c, _ := runtimeFixture(t)
	if _, err := r.ApplyCronJob(ctx, c, cronMaterialized(c)); err != nil {
		t.Fatal(err)
	}
	stop := c
	stop.OperationID = "stop-new"
	stop.ExpectedGeneration++
	for i := 0; i < 2; i++ {
		if err := r.SuspendCronJob(ctx, stop, true); err != nil {
			t.Fatal(err)
		}
		evidence, err := r.ObserveCronJob(ctx, stop)
		if err != nil || !evidence.Suspended || !evidence.CorrectGeneration {
			t.Fatalf("stop evidence: %+v %v", evidence, err)
		}
	}
	for _, field := range []string{LabelDeployment, LabelRelease, LabelGeneration} {
		cj, err := client.BatchV1().CronJobs("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		original := cj.Labels[field]
		cj.Labels[field] = "changed"
		if _, err = client.BatchV1().CronJobs("runtime").Update(ctx, cj, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, _, err = r.TriggerCronJob(ctx, stop, "test-trigger"); err == nil {
			t.Fatalf("trigger accepted mismatched %s", field)
		}
		cj.Labels[field] = original
		if _, err = client.BatchV1().CronJobs("runtime").Update(ctx, cj, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.TriggerCronJob(ctx, stop, "test-trigger"); err != nil {
		t.Fatal(err)
	}
}

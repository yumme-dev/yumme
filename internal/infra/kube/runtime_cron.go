package kube

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DefaultCronJobHistoryLimit applies when the stored schedule keeps a history
// limit at 0: explicit 0 vs default stays distinguishable in the stored spec,
// while the cluster object always carries a bounded retention.
const DefaultCronJobHistoryLimit = 3

// CronEvidence is the worker-side observation of one release's CronJob. It
// carries only structural facts (generation/digest/suspend/activity) and
// never pod logs or secret material.
type CronEvidence struct {
	CronJobName        string
	UID                types.UID
	CorrectGeneration  bool
	CorrectDigest      bool
	Suspended          bool
	ActiveJobs         int32
	LastScheduleTime   *time.Time
	LastSuccessfulTime *time.Time
}

// cronLabels stamps the platform ownership labels plus the cronjob workload
// role. Every CronJob, its JobTemplate and the spawned pod template carry the
// same set so exec/restart/list isolation and cleanup selector matching work
// without guessing.
func cronLabels(c RuntimeChange) map[string]string {
	l := runtimeLabels(c)
	l[LabelWorkloadRole] = WorkloadRoleCron
	return l
}

// verifyCronJobOwnership enforces ownership on a fetched CronJob: platform
// labels, generation bound, release/operation identity and the workload role.
func verifyCronJobOwnership(cronJob *batchv1.CronJob, c RuntimeChange) error {
	if err := runtimeOwned(cronJob, c); err != nil {
		return err
	}
	if cronJob.Labels[LabelWorkloadRole] != WorkloadRoleCron ||
		cronJob.Spec.JobTemplate.Labels[LabelWorkloadRole] != WorkloadRoleCron ||
		cronJob.Spec.JobTemplate.Spec.Template.Labels[LabelWorkloadRole] != WorkloadRoleCron {
		return ErrOwnership
	}
	return nil
}

// cronJob builds the desired CronJob object for one CRONJOB change. History
// limits stored as 0 render as the default so an explicit 0 stays
// distinguishable in the frozen spec while the cluster keeps bounded
// retention.
func (r *Runtime) cronJob(c RuntimeChange, m runtimeconfig.Materialized) (*batchv1.CronJob, error) {
	cron := m.View.Cron
	if cron == nil {
		return nil, fmt.Errorf("%w: 缺少定时调度配置", ErrInvalid)
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	cfg, err := a.releaseConfig(c, m, ns)
	if err != nil {
		return nil, err
	}
	nodeSelector, err := platformNodeSelector(c.Release.Platform)
	if err != nil {
		return nil, err
	}
	labels := cronLabels(c)
	container := corev1.Container{
		Name:            "app",
		Image:           c.Release.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         slices.Clone(m.View.Command),
		Args:            slices.Clone(m.View.Args),
		Env:             cfg.env,
		VolumeMounts:    slices.Clone(cfg.mounts),
		SecurityContext: containerSecurity(),
		Resources:       runtimeResources(m.View.Resources),
	}
	podVolumes := slices.Clone(cfg.volumes)
	for _, volume := range m.View.Volumes {
		claimName := name + "-pvc-" + volume.Name
		podVolumes = append(podVolumes, corev1.Volume{Name: "pvc-" + volume.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "pvc-" + volume.Name, MountPath: volume.MountPath})
	}
	pod := corev1.PodSpec{
		AutomountServiceAccountToken: ptr(false),
		SecurityContext:              podSecurity(),
		EnableServiceLinks:           ptr(false),
		RestartPolicy:                corev1.RestartPolicyOnFailure,
		NodeSelector:                 nodeSelector,
		Containers:                   []corev1.Container{container},
		Volumes:                      podVolumes,
	}
	if cfg.pullSecret != nil {
		pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: cfg.pullSecret.Name}}
	}
	successful, failed := cron.SuccessfulJobsHistoryLimit, cron.FailedJobsHistoryLimit
	if successful == 0 {
		successful = DefaultCronJobHistoryLimit
	}
	if failed == 0 {
		failed = DefaultCronJobHistoryLimit
	}
	jobSpec := batchv1.JobSpec{
		BackoffLimit:          ptr(int32(1)),
		ActiveDeadlineSeconds: optionalSeconds(cron.ActiveDeadlineSeconds),
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: copyLabels(labels), Annotations: map[string]string{"yumme.dev/operation": c.OperationID, annotationSnapshot: fingerprint(c.Release)}},
			Spec:       pod,
		},
	}
	cronJob := &batchv1.CronJob{
		ObjectMeta: runtimeMeta(name, ns, c),
		Spec: batchv1.CronJobSpec{
			Schedule:                   cron.Schedule,
			TimeZone:                   optionalString(cron.TimeZone),
			ConcurrencyPolicy:          batchv1.ConcurrencyPolicy(cron.ConcurrencyPolicy),
			Suspend:                    ptr(cron.Suspended),
			StartingDeadlineSeconds:    optionalSeconds(cron.StartingDeadlineSeconds),
			SuccessfulJobsHistoryLimit: ptr(successful),
			FailedJobsHistoryLimit:     ptr(failed),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: copyLabels(labels)},
				Spec:       jobSpec,
			},
		},
	}
	cronJob.Labels[LabelWorkloadRole] = WorkloadRoleCron
	return cronJob, nil
}

// ApplyCronJob creates or updates the release's CronJob for CRONJOB changes.
// Configuration objects and PVCs are applied first, then any legacy
// Deployment/Service/Ingress from a pre-CRONJOB revision is removed with full
// ownership checks, and finally the CronJob itself is created or updated.
// PVCs are never deleted.
func (r *Runtime) ApplyCronJob(ctx context.Context, c RuntimeChange, m runtimeconfig.Materialized) (types.UID, error) {
	if err := r.before(ctx, c); err != nil {
		return "", err
	}
	if m.View.Type != runtimeconfig.TypeCronJob || m.View.Cron == nil {
		return "", fmt.Errorf("%w: 只有定时任务能创建CronJob", ErrInvalid)
	}
	if err := r.adapter.capability("runtime"); err != nil {
		return "", err
	}
	if err := r.adapter.checkNode(ctx, c.Release.Placement); err != nil {
		return "", err
	}
	if err := validateMaterialized(c, m); err != nil {
		return "", err
	}
	if err := r.ApplyConfig(ctx, c, m); err != nil {
		return "", err
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	// PVC claims (optional for scheduled jobs; CRONJOB replicas stay at 1 so
	// RWO volumes are safe).
	for _, volume := range m.View.Volumes {
		if a.config.StorageClass == "" {
			return "", fmt.Errorf("%w: 未配置固定StorageClass", ErrNotReady)
		}
		claimName := name + "-pvc-" + volume.Name
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: runtimeMeta(claimName, ns, c), Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: ptr(a.config.StorageClass), Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(fmt.Sprintf("%dGi", volume.SizeGiB))}}}}
		api := a.client.CoreV1().PersistentVolumeClaims(ns)
		_, err := putObject(ctx, r, c, claim, api.Get, api.Create, api.Update, func(g, w *corev1.PersistentVolumeClaim) bool {
			return g.Spec.StorageClassName != nil && *g.Spec.StorageClassName == *w.Spec.StorageClassName && equality.Semantic.DeepEqual(g.Spec.AccessModes, w.Spec.AccessModes) && g.Spec.Resources.Requests.Storage().Cmp(*w.Spec.Resources.Requests.Storage()) == 0
		})
		if err != nil {
			return "", err
		}
	}
	// Remove legacy workload objects when this slot previously ran a
	// Deployment-based type; every removal carries full ownership checks and
	// treats absence as already-done.
	if err := r.removeDeployment(ctx, c); err != nil {
		return "", err
	}
	if err := r.removeRoute(ctx, c); err != nil {
		return "", err
	}
	cronJob, err := r.cronJob(c, m)
	if err != nil {
		return "", err
	}
	api := a.client.BatchV1().CronJobs(ns)
	stored, err := putObject(ctx, r, c, cronJob, api.Get, api.Create, api.Update, nil)
	if err != nil {
		return "", err
	}
	return stored.UID, nil
}

// SuspendCronJob toggles CronJob.Spec.Suspend for STOP/START with ownership
// and resourceVersion preconditions. The update is idempotent: an already
// matching suspend state is a no-op.
func (r *Runtime) SuspendCronJob(ctx context.Context, c RuntimeChange, suspend bool) error {
	if err := r.before(ctx, c); err != nil {
		return err
	}
	ns := r.adapter.runtimeNamespace(c)
	api := r.adapter.client.BatchV1().CronJobs(ns)
	cronJob, err := api.Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := verifyCronJobOwnership(cronJob, c); err != nil {
		return err
	}
	currentSuspended := cronJob.Spec.Suspend != nil && *cronJob.Spec.Suspend
	if currentSuspended == suspend && cronJob.Labels[LabelOperation] == c.OperationID && cronJob.Labels[LabelRelease] == c.Release.ID && cronJob.Labels[LabelGeneration] == strconv.FormatInt(c.ExpectedGeneration, 10) {
		return nil
	}
	if err := r.before(ctx, c); err != nil {
		return err
	}
	cronJob.Spec.Suspend = ptr(suspend)
	if cronJob.Labels == nil {
		cronJob.Labels = map[string]string{}
	}
	cronJob.Labels[LabelOperation] = c.OperationID
	cronJob.Labels[LabelRelease] = c.Release.ID
	cronJob.Labels[LabelGeneration] = strconv.FormatInt(c.ExpectedGeneration, 10)
	_, err = api.Update(ctx, cronJob, metav1.UpdateOptions{})
	return err
}

// ObserveCronJob collects the current CronJob evidence: generation, image and
// snapshot fingerprint correctness, suspend state and activity counters.
func (r *Runtime) ObserveCronJob(ctx context.Context, c RuntimeChange) (CronEvidence, error) {
	evidence := CronEvidence{}
	if err := c.validate(); err != nil {
		return evidence, err
	}
	if err := r.adapter.checkNodeIdentity(ctx, c.Release.Placement); err != nil {
		return evidence, err
	}
	ns := r.adapter.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	api := r.adapter.client.BatchV1().CronJobs(ns)
	cronJob, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return evidence, err
	}
	if err := verifyCronJobOwnership(cronJob, c); err != nil {
		return evidence, fmt.Errorf("%w: cronjob %s", err, name)
	}
	evidence.CronJobName = cronJob.Name
	evidence.UID = cronJob.UID
	// CronJobStatus carries no ObservedGeneration; generation correctness is
	// judged by the platform labels written at apply time.
	generation := strconv.FormatInt(c.ExpectedGeneration, 10)
	evidence.CorrectGeneration = cronJob.Labels[LabelGeneration] == generation && cronJob.Labels[LabelOperation] == c.OperationID && cronJob.Labels[LabelRelease] == c.Release.ID
	containers := cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers
	evidence.CorrectDigest = len(containers) == 1 && containers[0].Image == c.Release.Image && cronJob.Spec.JobTemplate.Spec.Template.Annotations[annotationSnapshot] == fingerprint(c.Release)
	evidence.Suspended = cronJob.Spec.Suspend != nil && *cronJob.Spec.Suspend
	evidence.ActiveJobs = int32(len(cronJob.Status.Active))
	if cronJob.Status.LastScheduleTime != nil {
		t := cronJob.Status.LastScheduleTime.Time
		evidence.LastScheduleTime = &t
	}
	if cronJob.Status.LastSuccessfulTime != nil {
		t := cronJob.Status.LastSuccessfulTime.Time
		evidence.LastSuccessfulTime = &t
	}
	return evidence, nil
}

// TriggerCronJob starts a deterministic one-off Job cloned from the CronJob's
// JobTemplate. The job is owned by the CronJob (garbage collected with it),
// labeled with the trigger operation id, and idempotent: an existing job with
// the same name is verified and returned instead of recreated.
func (r *Runtime) TriggerCronJob(ctx context.Context, c RuntimeChange, triggerOperationID string) (string, types.UID, error) {
	if err := r.before(ctx, c); err != nil {
		return "", "", err
	}
	if !validIdentity(triggerOperationID) {
		return "", "", fmt.Errorf("%w: triggerOperationID", ErrInvalid)
	}
	ns := r.adapter.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	api := r.adapter.client.BatchV1().CronJobs(ns)
	cronJob, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", err
	}
	if err := verifyCronJobOwnership(cronJob, c); err != nil {
		return "", "", fmt.Errorf("%w: cronjob %s", err, name)
	}
	if cronJob.Labels[LabelDeployment] != cronLabels(c)[LabelDeployment] || cronJob.Labels[LabelRelease] != c.Release.ID || cronJob.Labels[LabelGeneration] != strconv.FormatInt(c.ExpectedGeneration, 10) {
		return "", "", fmt.Errorf("%w: cronjob release identity mismatch", ErrInvalid)
	}
	jobName := "yc-" + shortHash(triggerOperationID)
	if len(validation.IsDNS1123Subdomain(jobName)) != 0 {
		return "", "", fmt.Errorf("%w: 派生job名称不合法", ErrInvalid)
	}
	labels := copyLabels(cronJob.Spec.JobTemplate.Labels)
	labels[LabelOperation] = triggerOperationID
	labels[LabelWorkloadRole] = WorkloadRoleCron
	template := cronJob.Spec.JobTemplate.DeepCopy()
	trueValue := true
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            jobName,
			Namespace:       ns,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cronJob.Name, UID: cronJob.UID, Controller: &trueValue}},
		},
		Spec: template.Spec,
	}
	// Keep the template's pod-template labels as rendered by the CronJob
	// (they already carry the workload role); only the Job-level labels above
	// mark the trigger operation.
	jobs := r.adapter.client.BatchV1().Jobs(ns)
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		got, getErr := jobs.Get(ctx, jobName, metav1.GetOptions{})
		if getErr != nil {
			return "", "", getErr
		}
		if err := owns(got, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.EffectiveDeploymentName()), ""); err != nil {
			return "", "", fmt.Errorf("%w: job %s", err, jobName)
		}
		if got.Labels[LabelDeployment] != cronLabels(c)[LabelDeployment] || got.Labels[LabelRelease] != c.Release.ID || got.Labels[LabelGeneration] != strconv.FormatInt(c.ExpectedGeneration, 10) {
			return "", "", fmt.Errorf("%w: existing trigger job release identity mismatch", ErrInvalid)
		}
		if got.Labels[LabelWorkloadRole] != WorkloadRoleCron || got.Labels[LabelOperation] != triggerOperationID {
			return "", "", ErrOwnership
		}
		if !slices.ContainsFunc(got.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == cronJob.UID }) {
			return "", "", ErrOwnership
		}
		return got.Name, got.UID, nil
	}
	if err != nil {
		return "", "", err
	}
	return created.Name, created.UID, nil
}

// removeDeployment deletes a legacy Deployment (pre-CRONJOB revision of the
// same slot) with full ownership checks and UID/RV preconditions. Absence is
// already the desired state.
func (r *Runtime) removeDeployment(ctx context.Context, c RuntimeChange) error {
	ns := r.adapter.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	api := r.adapter.client.AppsV1().Deployments(ns)
	deployment, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := runtimeOwned(deployment, c); err != nil {
		return err
	}
	if err := r.before(ctx, c); err != nil {
		return err
	}
	err = api.Delete(ctx, name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &deployment.UID, ResourceVersion: &deployment.ResourceVersion},
		PropagationPolicy: ptr(metav1.DeletePropagationBackground),
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// optionalSeconds maps 0 (unset) onto a nil pointer so the CronJob object
// only carries fields the frozen schedule actually configured.
func optionalSeconds(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return ptr(v)
}

func optionalString(v string) *string {
	if v == "" {
		return nil
	}
	return ptr(v)
}

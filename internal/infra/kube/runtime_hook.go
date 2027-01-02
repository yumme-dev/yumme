package kube

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Pre-deploy hook lifecycle phases surfaced in HookEvidence.Phase. A prepared
// hook is created but still suspended; only UnsuspendPreDeployHook may start
// it. Error codes are stable, log-free identifiers: hook pod logs never enter
// evidence, events or errors.
const (
	HookPhasePrepared  = "PREPARED"
	HookPhaseRunning   = "RUNNING"
	HookPhaseSucceeded = "SUCCEEDED"
	HookPhaseFailed    = "FAILED"

	HookErrorCodeFailed  = "PRE_DEPLOY_HOOK_FAILED"
	HookErrorCodeTimeout = "PRE_DEPLOY_HOOK_TIMEOUT"

	// hookOperationEnv carries the operation id into the hook process; the
	// release's frozen variables stay authoritative for everything else.
	hookOperationEnv = "YUMME_OPERATION_ID"
)

// HookEvidence is the worker-side execution evidence for one pre-deploy hook
// Job. It carries only names, phases and stable error codes — never raw hook
// pod logs or secret material.
type HookEvidence struct {
	JobName   string
	JobUID    types.UID
	Phase     string
	ErrorCode string
}

// HookJobName derives the deterministic DNS-1123 job name for the release's
// pre-deploy hook. The same (workspace, application, deployment, operation,
// generation) tuple always maps to the same job, so retries converge on the
// existing object instead of creating duplicates.
func HookJobName(c RuntimeChange) string {
	return naming.PreDeployHookJobName(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.EffectiveDeploymentName(), c.OperationID, c.ExpectedGeneration)
}

// verifyHookJobOwnership enforces the full ownership contract on a fetched
// hook job: platform ownership labels, generation, release, operation, the
// workload-role marker on both the Job and its pod template, and the release
// snapshot fingerprint annotation.
func verifyHookJobOwnership(job *batchv1.Job, c RuntimeChange) error {
	if err := runtimeOwned(job, c); err != nil {
		return err
	}
	if job.Labels[LabelOperation] != c.OperationID ||
		job.Labels[LabelGeneration] != strconv.FormatInt(c.ExpectedGeneration, 10) ||
		job.Labels[LabelRelease] != c.Release.ID {
		return ErrOwnership
	}
	if job.Labels[LabelWorkloadRole] != WorkloadRoleHook || job.Spec.Template.Labels[LabelWorkloadRole] != WorkloadRoleHook {
		return ErrOwnership
	}
	if job.Spec.Template.Annotations[annotationSnapshot] != fingerprint(c.Release) {
		return ErrOwnership
	}
	return nil
}

// hookJobMatchesSpec verifies an existing hook job carries exactly the
// desired workload definition, so a reused job can never silently run a
// different command, image or configuration than the current operation.
func hookJobMatchesSpec(got, want *batchv1.Job) bool {
	if got.Spec.BackoffLimit == nil || want.Spec.BackoffLimit == nil || *got.Spec.BackoffLimit != *want.Spec.BackoffLimit {
		return false
	}
	if (got.Spec.ActiveDeadlineSeconds == nil) != (want.Spec.ActiveDeadlineSeconds == nil) {
		return false
	}
	if got.Spec.ActiveDeadlineSeconds != nil && *got.Spec.ActiveDeadlineSeconds != *want.Spec.ActiveDeadlineSeconds {
		return false
	}
	gc, wc := got.Spec.Template.Spec.Containers, want.Spec.Template.Spec.Containers
	if len(gc) != 1 || len(wc) != 1 {
		return false
	}
	if gc[0].Image != wc[0].Image || gc[0].WorkingDir != wc[0].WorkingDir ||
		!slices.Equal(gc[0].Command, wc[0].Command) || !slices.Equal(gc[0].Args, wc[0].Args) {
		return false
	}
	return equality.Semantic.DeepEqual(gc[0].Env, wc[0].Env) &&
		equality.Semantic.DeepEqual(gc[0].VolumeMounts, wc[0].VolumeMounts) &&
		equality.Semantic.DeepEqual(got.Spec.Template.Spec.Volumes, want.Spec.Template.Spec.Volumes) &&
		equality.Semantic.DeepEqual(got.Spec.Template.Spec.ImagePullSecrets, want.Spec.Template.Spec.ImagePullSecrets) &&
		equality.Semantic.DeepEqual(got.Spec.Template.Spec.NodeSelector, want.Spec.Template.Spec.NodeSelector)
}

// hookJob builds the suspended one-shot pre-deploy hook Job for one change.
// STRICTLY no PVC volumes/mounts, no probes, no container ports, and no
// Service/Ingress: the hook is a bounded one-off container with the release
// image, the configured command, and the release's frozen configuration.
func (r *Runtime) hookJob(c RuntimeChange, m runtimeconfig.Materialized) (*batchv1.Job, error) {
	hook := m.View.PreDeployHook
	if hook == nil {
		return nil, fmt.Errorf("%w: 缺少预部署钩子配置", ErrInvalid)
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	name := HookJobName(c)
	cfg, err := a.releaseConfig(c, m, ns)
	if err != nil {
		return nil, err
	}
	labels := runtimeLabels(c)
	labels[LabelWorkloadRole] = WorkloadRoleHook
	timeout := hook.TimeoutSeconds
	if timeout == 0 {
		timeout = 300
	}
	// Inject the operation id unless the release already freezes a variable
	// with the same name (frozen configuration stays authoritative).
	if !slices.ContainsFunc(cfg.env, func(env corev1.EnvVar) bool { return env.Name == hookOperationEnv }) {
		cfg.env = append(cfg.env, corev1.EnvVar{Name: hookOperationEnv, Value: c.OperationID})
	}
	nodeSelector, err := platformNodeSelector(c.Release.Platform)
	if err != nil {
		return nil, err
	}
	container := corev1.Container{
		Name:            "app",
		Image:           c.Release.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         slices.Clone(hook.Command),
		Args:            slices.Clone(hook.Args),
		WorkingDir:      hook.WorkingDir,
		Env:             cfg.env,
		VolumeMounts:    cfg.mounts,
		SecurityContext: containerSecurity(),
		Resources:       runtimeResources(m.View.Resources),
	}
	pod := corev1.PodSpec{
		AutomountServiceAccountToken: ptr(false),
		SecurityContext:              podSecurity(),
		EnableServiceLinks:           ptr(false),
		RestartPolicy:                corev1.RestartPolicyNever,
		NodeSelector:                 nodeSelector,
		Containers:                   []corev1.Container{container},
		Volumes:                      cfg.volumes,
	}
	if cfg.pullSecret != nil {
		pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: cfg.pullSecret.Name}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: batchv1.JobSpec{
			// TTLSecondsAfterFinished stays unset: the caller deletes the hook
			// job explicitly (DeletePreDeployHook/cleanup) so the evidence
			// remains observable until then.
			Suspend:               ptr(true),
			BackoffLimit:          ptr(int32(0)),
			ActiveDeadlineSeconds: ptr(int64(timeout)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: copyLabels(labels), Annotations: map[string]string{"yumme.dev/operation": c.OperationID, annotationSnapshot: fingerprint(c.Release)}},
				Spec:       pod,
			},
		},
	}, nil
}

// PreparePreDeployHook ensures the release configuration objects exist and
// creates the suspended pre-deploy hook Job. The job is never unsuspended
// here: the control plane runs the hook through UnsuspendPreDeployHook with
// the authorized job UID returned by this call. On AlreadyExists the existing
// job is re-read and verified (ownership, role, fingerprint, spec) instead of
// being recreated or overwritten.
func (r *Runtime) PreparePreDeployHook(ctx context.Context, c RuntimeChange, m runtimeconfig.Materialized) (HookEvidence, error) {
	evidence := HookEvidence{}
	if err := r.before(ctx, c); err != nil {
		return evidence, err
	}
	if m.View.PreDeployHook == nil {
		return evidence, fmt.Errorf("%w: 缺少预部署钩子配置", ErrInvalid)
	}
	if m.View.Type == runtimeconfig.TypeCronJob {
		return evidence, fmt.Errorf("%w: 定时任务不执行预部署钩子", ErrInvalid)
	}
	if err := r.adapter.checkNode(ctx, c.Release.Placement); err != nil {
		return evidence, err
	}
	if err := validateMaterialized(c, m); err != nil {
		return evidence, err
	}
	if err := r.ApplyConfig(ctx, c, m); err != nil {
		return evidence, err
	}
	job, err := r.hookJob(c, m)
	if err != nil {
		return evidence, err
	}
	a := r.adapter
	api := a.client.BatchV1().Jobs(a.runtimeNamespace(c))
	created, err := api.Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		got, getErr := api.Get(ctx, job.Name, metav1.GetOptions{})
		if getErr != nil {
			return evidence, getErr
		}
		if err := verifyHookJobOwnership(got, c); err != nil {
			return evidence, fmt.Errorf("%w: job %s 归属校验失败", err, got.Name)
		}
		if !hookJobMatchesSpec(got, job) {
			return evidence, fmt.Errorf("%w: job %s 规格与当前操作不一致", ErrOwnership, got.Name)
		}
		return HookEvidence{JobName: got.Name, JobUID: got.UID, Phase: deriveHookPhase(got)}, nil
	}
	if err != nil {
		return evidence, err
	}
	return HookEvidence{JobName: created.Name, JobUID: created.UID, Phase: HookPhasePrepared}, nil
}

// UnsuspendPreDeployHook starts the prepared hook job. The job is resolved by
// its deterministic name and only the previously authorized UID may be
// unsuspended: a missing job is reported as ErrHookOutcomeUnknown and is
// NEVER recreated here. The patch is conditioned on the observed
// resourceVersion so a concurrently moved job fails closed.
func (r *Runtime) UnsuspendPreDeployHook(ctx context.Context, c RuntimeChange, m runtimeconfig.Materialized, authorizedJobUID types.UID) (HookEvidence, error) {
	evidence := HookEvidence{}
	if err := r.before(ctx, c); err != nil {
		return evidence, err
	}
	if authorizedJobUID == "" {
		return evidence, fmt.Errorf("%w: 缺少授权的hook job UID", ErrInvalid)
	}
	if m.View.PreDeployHook == nil || m.View.Type == runtimeconfig.TypeCronJob {
		return evidence, fmt.Errorf("%w: 变更未携带预部署钩子", ErrInvalid)
	}
	name := HookJobName(c)
	api := r.adapter.client.BatchV1().Jobs(r.adapter.runtimeNamespace(c))
	job, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return evidence, fmt.Errorf("%w: hook job %s", ErrHookOutcomeUnknown, name)
	}
	if err != nil {
		return evidence, err
	}
	if job.UID != authorizedJobUID {
		return evidence, fmt.Errorf("%w: job %s UID与授权不符", ErrOwnership, name)
	}
	if err := verifyHookJobOwnership(job, c); err != nil {
		return evidence, err
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		return HookEvidence{JobName: job.Name, JobUID: job.UID, Phase: deriveHookPhase(job)}, nil
	}
	if err := r.before(ctx, c); err != nil {
		return evidence, err
	}
	patch := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"spec":{"suspend":false}}`, job.ResourceVersion))
	patched, err := api.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return evidence, err
	}
	return HookEvidence{JobName: patched.Name, JobUID: patched.UID, Phase: deriveHookPhase(patched)}, nil
}

// ObservePreDeployHook reports the current hook job evidence without
// modifying anything. A missing job is ErrHookOutcomeUnknown: the outcome of
// a deleted hook job is unknowable and must never be guessed.
func (r *Runtime) ObservePreDeployHook(ctx context.Context, c RuntimeChange, authorizedJobUID types.UID) (HookEvidence, error) {
	evidence := HookEvidence{}
	if err := c.validate(); err != nil {
		return evidence, err
	}
	if err := r.adapter.checkNodeIdentity(ctx, c.Release.Placement); err != nil {
		return evidence, err
	}
	name := HookJobName(c)
	api := r.adapter.client.BatchV1().Jobs(r.adapter.runtimeNamespace(c))
	job, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return evidence, fmt.Errorf("%w: hook job %s", ErrHookOutcomeUnknown, name)
	}
	if err != nil {
		return evidence, err
	}
	if authorizedJobUID != "" && job.UID != authorizedJobUID {
		return evidence, fmt.Errorf("%w: job %s UID与授权不符", ErrOwnership, name)
	}
	if err := verifyHookJobOwnership(job, c); err != nil {
		return evidence, err
	}
	phase, code := deriveHookPhase(job), ""
	if phase == HookPhaseFailed {
		code = hookErrorCode(job)
	}
	return HookEvidence{JobName: job.Name, JobUID: job.UID, Phase: phase, ErrorCode: code}, nil
}

// DeletePreDeployHook removes the release's hook job with UID and
// resourceVersion preconditions and background propagation. A missing job is
// already the desired state.
func (r *Runtime) DeletePreDeployHook(ctx context.Context, c RuntimeChange) error {
	if err := c.validate(); err != nil {
		return err
	}
	name := HookJobName(c)
	ns := r.adapter.runtimeNamespace(c)
	api := r.adapter.client.BatchV1().Jobs(ns)
	job, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := verifyHookJobOwnership(job, c); err != nil {
		return err
	}
	if err := r.before(ctx, c); err != nil {
		return err
	}
	err = api.Delete(ctx, name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &job.UID, ResourceVersion: &job.ResourceVersion},
		PropagationPolicy: ptr(metav1.DeletePropagationBackground),
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// deriveHookPhase classifies one hook job's observable phase. Precedence
// follows the lifecycle: a still-suspended job stays PREPARED even if stale
// status counters exist; completion and failure conditions win over RUNNING.
func deriveHookPhase(job *batchv1.Job) string {
	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		return HookPhasePrepared
	}
	if jobConditionTrue(job, batchv1.JobComplete) || job.Status.Succeeded > 0 {
		return HookPhaseSucceeded
	}
	if jobConditionTrue(job, batchv1.JobFailed) || job.Status.Failed > 0 {
		return HookPhaseFailed
	}
	return HookPhaseRunning
}

// hookErrorCode maps a failed hook job onto a stable, log-free error code.
func hookErrorCode(job *batchv1.Job) string {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Reason == "DeadlineExceeded" {
			return HookErrorCodeTimeout
		}
	}
	return HookErrorCodeFailed
}

func jobConditionTrue(job *batchv1.Job, conditionType batchv1.JobConditionType) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == conditionType && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

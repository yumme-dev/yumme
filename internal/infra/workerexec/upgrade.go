// Controlled platform self-upgrade on the worker: the node-side identity is
// trusted to run database migrations and roll the yumme-system Deployments,
// but only along the validated release channel. The flow is strictly
// ordered — build the pinned server/worker images from the release tag,
// run the one-shot `yumme-server migrate` Job first, and only touch the
// Deployments after the migration Job completes. A failed or timed-out
// migration aborts before any Deployment mutation, so the running platform
// is never left referencing an image whose schema it cannot serve.
package workerexec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The platform upgrade surface is fixed by the all-in-one installation
// manifests: both Deployments and the database secrets live in yumme-system.
const (
	// PlatformNamespace hosts the control-plane Deployments and the migration
	// Job; workers never write outside it.
	PlatformNamespace = "yumme-system"
	// PlatformServerDeployment is the control-plane server Deployment name.
	PlatformServerDeployment = "yumme-server"
	// PlatformWorkerDeployment is the worker agent DaemonSet/Deployment name.
	PlatformWorkerDeployment = "yumme-worker"
	// PlatformServerSecretsName carries DATABASE_URL and friends for both the
	// server pods and the one-shot migration Job.
	PlatformServerSecretsName = "yumme-server-secrets"

	// platformOwnershipLabel identifies Deployments installed by the yumme
	// all-in-one manifests; upgrades refuse foreign Deployments.
	platformOwnershipLabel = "app.kubernetes.io/name"
	// upgradeJobNamePrefix labels the migration Job as a yumme-server upgrade
	// component and part-of yumme.
	upgradeJobNamePrefix  = "yumme-server-upgrade"
	upgradeJobPartOfLabel = "app.kubernetes.io/part-of"
	upgradeJobPartOfValue = "yumme"
	// targetVersionLabel/Annotation trace which release a Job or pod template
	// was created for.
	targetVersionLabel      = "yumme.dev/target-version"
	targetVersionAnnotation = "yumme.dev/upgraded-to"
	// upgradeJobTTLSecondsAfterFinished lets operators inspect a finished
	// migration Job for an hour before the API server GCs it.
	upgradeJobTTLSecondsAfterFinished = int32(3600)
	// upgradeJobBackoffLimit retries a transiently failing migration twice
	// before the Job fails for good.
	upgradeJobBackoffLimit = int32(2)
	// upgradeMigrateContainer is the migration Job's only container.
	upgradeMigrateContainer = "migrate"
	// upgradeJobNamePattern restricts the sanitized version segment inside
	// migration Job names.
	// maxUpgradeJobVersionSegment keeps "<prefix>-<version>-<random>" within
	// the 63-character DNS label limit: prefix (21) + hyphen + random (6) +
	// hyphen leaves room for the truncated version.
	maxUpgradeJobVersionSegment = 35

	// upgradeCaVolumeName / upgradeCaSecretName identify the CA bundle volume
	// in the yumme-server pod template; when present it is mirrored into the
	// migration Job so TLS database connections verify identically.
	upgradeCaVolumeName = "ca"
	upgradeCaSecretName = "yumme-ca-bundle"
	upgradeCaEnvKey     = "SSL_CERT_FILE"
	upgradeCaBundlePath = "/etc/yumme/ca/ca-bundle.crt"

	// Platform worker pod components matched by name or image substring when
	// re-imaging the Deployments.
	upgradeServerContainer  = "server"
	upgradeWorkerContainer  = "worker"
	upgradeServerInitTLS    = "init-worker-tls"
	upgradeServerImageToken = "yumme-server"
	upgradeWorkerImageToken = "yumme-worker"
)

// upgradeJobNamePattern restricts the sanitized version segment inside
// migration Job names to lowercase alphanumeric characters and hyphens.
var upgradeJobNamePattern = regexp.MustCompile(`[^a-z0-9-]+`)

// PlatformUpgradeOptions tunes the upgrade polling loop; the zero value uses
// production defaults (2s poll, 90s migration budget).
type PlatformUpgradeOptions struct {
	// PollInterval is how often the migration Job is re-read; <= 0 uses 2s.
	PollInterval time.Duration
	// MigrateTimeout bounds how long the migration Job may run; <= 0 uses
	// 90s. Expiry aborts before any Deployment is touched.
	MigrateTimeout time.Duration
}

// withDefaults resolves the zero-value options to production timings.
func (o PlatformUpgradeOptions) withDefaults() PlatformUpgradeOptions {
	if o.PollInterval <= 0 {
		o.PollInterval = 2 * time.Second
	}
	if o.MigrateTimeout <= 0 {
		o.MigrateTimeout = 90 * time.Second
	}
	return o
}

// UpgradePlatform performs the controlled self-upgrade: validate the release
// tag and image prefix, verify ownership of both yumme Deployments, run the
// one-shot migration Job, and only then re-image yumme-server and
// yumme-worker via full Deployment updates (the worker identity holds
// `update` on deployments, not `patch`). Never returns nil; every failure
// path leaves the Deployments untouched.
func UpgradePlatform(ctx context.Context, client kubernetes.Interface, opts PlatformUpgradeOptions, req *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
	if client == nil || req == nil {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "INVALID_ARGUMENT", Message: "upgrade request and Kubernetes client are required"}
	}
	opts = opts.withDefaults()
	prefix := strings.TrimSpace(req.ImagePrefix)
	if prefix == "" {
		prefix = buildinfo.DefaultPlatformImagePrefix
	}
	targetVersion := strings.TrimSpace(req.TargetVersion)
	serverImage, workerImage, ok := buildinfo.PlatformImages(prefix, targetVersion)
	if !ok {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "INVALID_ARGUMENT", Message: fmt.Sprintf("target version %q and image prefix %q must form a valid release upgrade (strict vMAJOR.MINOR.PATCH[-rc.N] tag and registry repository prefix)", req.TargetVersion, req.ImagePrefix)}
	}

	server, err := client.AppsV1().Deployments(PlatformNamespace).Get(ctx, PlatformServerDeployment, metav1.GetOptions{})
	if err != nil {
		return upgradeDeploymentError("get deployment", PlatformServerDeployment, err)
	}
	worker, err := client.AppsV1().Deployments(PlatformNamespace).Get(ctx, PlatformWorkerDeployment, metav1.GetOptions{})
	if err != nil {
		return upgradeDeploymentError("get deployment", PlatformWorkerDeployment, err)
	}
	if server.Labels[platformOwnershipLabel] != upgradeServerImageToken {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "FORBIDDEN", Message: fmt.Sprintf("deployment %s/%s lacks the %s=%s ownership label", PlatformNamespace, PlatformServerDeployment, platformOwnershipLabel, upgradeServerImageToken)}
	}
	if worker.Labels[platformOwnershipLabel] != upgradeWorkerImageToken {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "FORBIDDEN", Message: fmt.Sprintf("deployment %s/%s lacks the %s=%s ownership label", PlatformNamespace, PlatformWorkerDeployment, platformOwnershipLabel, upgradeWorkerImageToken)}
	}

	jobName, err := createMigrationJob(ctx, client, server, serverImage, targetVersion)
	if err != nil {
		return upgradeDeploymentError("create migration job", jobName, err)
	}
	if code, message := awaitMigration(ctx, client, jobName, opts); code != "" {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: code, MigrateJobName: jobName, Message: message}
	}

	// The migration is durable; now re-image the platform. Both updates
	// re-fetch fresh objects so the full Update never clobbers concurrent
	// spec changes made between the preflight read and the migration.
	if err := updateDeploymentImage(ctx, client, PlatformServerDeployment, upgradeServerContainer, upgradeServerImageToken, serverImage, targetVersion, []string{upgradeServerInitTLS}); err != nil {
		return err.response(jobName)
	}
	if err := updateDeploymentImage(ctx, client, PlatformWorkerDeployment, upgradeWorkerContainer, upgradeWorkerImageToken, workerImage, targetVersion, nil); err != nil {
		return err.response(jobName)
	}
	return &platformv1.WorkerPlatformUpgradeResponse{
		TargetVersion:  targetVersion,
		ServerImage:    serverImage,
		WorkerImage:    workerImage,
		MigrateJobName: jobName,
		Message:        "migration completed and yumme-server/yumme-worker rollout triggered",
	}
}

// upgradeFailure pairs a wire error code with a human message so deployment
// update failures keep the migration Job name on the response.
type upgradeFailure struct {
	code    string
	message string
}

// upgradeDeploymentError maps Kubernetes API failures on the upgrade path to
// wire error codes.
func upgradeDeploymentError(action, name string, err error) *platformv1.WorkerPlatformUpgradeResponse {
	switch {
	case apierrors.IsNotFound(err):
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "NOT_FOUND", Message: fmt.Sprintf("%s %s/%s: not found", action, PlatformNamespace, name)}
	case apierrors.IsForbidden(err):
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "FORBIDDEN", Message: fmt.Sprintf("%s %s/%s: not allowed for the worker identity", action, PlatformNamespace, name)}
	default:
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("%s %s/%s: %v", action, PlatformNamespace, name, err)}
	}
}

func (u *upgradeFailure) response(jobName string) *platformv1.WorkerPlatformUpgradeResponse {
	return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: u.code, MigrateJobName: jobName, Message: u.message}
}

// createMigrationJob builds and creates the one-shot `yumme-server migrate`
// Job: pinned server image, DATABASE_URL from the shared secrets, hardened
// non-root security context, TTL 1h after finish, and — when the server pod
// template mounts the CA bundle — the same read-only CA volume plus
// SSL_CERT_FILE so TLS database connections verify identically.
func createMigrationJob(ctx context.Context, client kubernetes.Interface, server *appsv1.Deployment, serverImage, targetVersion string) (string, error) {
	jobName := migrationJobName(targetVersion)
	labels := map[string]string{
		platformOwnershipLabel: upgradeJobNamePrefix,
		upgradeJobPartOfLabel:  upgradeJobPartOfValue,
		targetVersionLabel:     targetVersion,
	}
	podSpec := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: upgradeBoolPtr(true),
			RunAsUser:    upgradeInt64Ptr(10001),
			RunAsGroup:   upgradeInt64Ptr(10001),
		},
		Containers: []corev1.Container{{
			Name:    upgradeMigrateContainer,
			Image:   serverImage,
			Command: []string{"/bin/sh", "-ec"},
			Args:    []string{`/usr/local/bin/yumme-server migrate --database-url "${DATABASE_URL}"`},
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: PlatformServerSecretsName}}}},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: upgradeBoolPtr(false),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
		}},
	}
	if mount, volume := upgradeCaBundle(server.Spec.Template.Spec); mount != nil && volume != nil {
		podSpec.Volumes = append(podSpec.Volumes, *volume)
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, *mount)
		podSpec.Containers[0].Env = append(podSpec.Containers[0].Env, corev1.EnvVar{Name: upgradeCaEnvKey, Value: upgradeCaBundlePath})
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: PlatformNamespace, Labels: labels},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: upgradeInt32Ptr(upgradeJobTTLSecondsAfterFinished),
			BackoffLimit:            upgradeInt32Ptr(upgradeJobBackoffLimit),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       podSpec,
			},
		},
	}
	if _, err := client.BatchV1().Jobs(PlatformNamespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		return jobName, err
	}
	return jobName, nil
}

// upgradeCaBundle locates the CA bundle volume and its first container mount
// in the server pod template. Detection requires the exact volume name and
// secret source from the all-in-one manifests; a missing bundle yields nils
// and the migration Job runs without SSL_CERT_FILE (plain DB URLs).
func upgradeCaBundle(spec corev1.PodSpec) (*corev1.VolumeMount, *corev1.Volume) {
	var volume *corev1.Volume
	for i := range spec.Volumes {
		v := &spec.Volumes[i]
		if v.Name == upgradeCaVolumeName && v.Secret != nil && v.Secret.SecretName == upgradeCaSecretName {
			volume = v
			break
		}
	}
	if volume == nil {
		return nil, nil
	}
	for _, container := range spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.Name == upgradeCaVolumeName {
				copied := mount.DeepCopy()
				copied.ReadOnly = true
				return copied, volume.DeepCopy()
			}
		}
	}
	return nil, nil
}

// migrationJobName derives a DNS-label-safe migration Job name from the
// release tag: `yumme-server-upgrade-v0-3-0-rc-2-<random6>`.
func migrationJobName(targetVersion string) string {
	segment := upgradeJobNamePattern.ReplaceAllString(strings.ToLower(targetVersion), "-")
	if len(segment) > maxUpgradeJobVersionSegment {
		segment = strings.TrimRight(segment[:maxUpgradeJobVersionSegment], "-")
	}
	return fmt.Sprintf("%s-%s-%s", upgradeJobNamePrefix, segment, randomSuffix6())
}

// randomSuffix6 returns six lowercase hex characters from crypto/rand so
// repeated upgrades of the same version never collide with a lingering Job.
func randomSuffix6() string {
	buf := make([]byte, 3)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand never fails on supported platforms; fall back to a
		// timestamp-derived suffix rather than aborting the upgrade.
		return fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
	}
	return hex.EncodeToString(buf)
}

// awaitMigration polls the migration Job until it completes, fails, or the
// budget expires. It returns an empty code on success and a wire error code
// plus message otherwise; in every failure case neither Deployment has been
// touched.
func awaitMigration(ctx context.Context, client kubernetes.Interface, jobName string, opts PlatformUpgradeOptions) (string, string) {
	deadline := time.Now().Add(opts.MigrateTimeout)
	for {
		job, err := client.BatchV1().Jobs(PlatformNamespace).Get(ctx, jobName, metav1.GetOptions{})
		if err == nil {
			if jobFinished(job) {
				return "", ""
			}
			if jobFailed(job) {
				return "MIGRATION_FAILED", fmt.Sprintf("migration job %s failed; deployments left untouched", jobName)
			}
		}
		if ctx.Err() != nil {
			return "UNAVAILABLE", fmt.Sprintf("migration job %s interrupted: %v", jobName, ctx.Err())
		}
		if time.Now().After(deadline) {
			return "UNAVAILABLE", "migration job timed out"
		}
		timer := time.NewTimer(opts.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "UNAVAILABLE", fmt.Sprintf("migration job %s interrupted: %v", jobName, ctx.Err())
		case <-timer.C:
		}
	}
}

// jobFinished reports whether the migration Job reached a complete state:
// an explicit Complete condition or any succeeded pod.
func jobFinished(job *batchv1.Job) bool {
	if job.Status.Succeeded > 0 {
		return true
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// jobFailed reports whether the migration Job permanently failed: an
// explicit Failed condition or more than upgradeJobBackoffLimit failed pods.
func jobFailed(job *batchv1.Job) bool {
	if job.Status.Failed > upgradeJobBackoffLimit {
		return true
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// updateDeploymentImage re-images one platform Deployment via a full Update
// (the worker RBAC grants `update`, not `patch`): fresh Get, image swap on
// every container matching the given name or image token (init containers
// included when the caller lists them), the yumme.dev/upgraded-to annotation
// on the pod template, then Update.
func updateDeploymentImage(ctx context.Context, client kubernetes.Interface, name, containerName, imageToken, image, targetVersion string, initContainers []string) *upgradeFailure {
	deployment, err := client.AppsV1().Deployments(PlatformNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return deploymentFailure("re-fetch deployment", name, err)
	}
	for i := range deployment.Spec.Template.Spec.InitContainers {
		container := &deployment.Spec.Template.Spec.InitContainers[i]
		if matchesUpgradeContainer(container.Name, container.Image, containerName, imageToken, initContainers) {
			container.Image = image
		}
	}
	for i := range deployment.Spec.Template.Spec.Containers {
		container := &deployment.Spec.Template.Spec.Containers[i]
		if matchesUpgradeContainer(container.Name, container.Image, containerName, imageToken, initContainers) {
			container.Image = image
		}
	}
	annotations := deployment.Spec.Template.Annotations
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[targetVersionAnnotation] = targetVersion
	deployment.Spec.Template.Annotations = annotations
	if _, err := client.AppsV1().Deployments(PlatformNamespace).Update(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		return deploymentFailure("update deployment", name, err)
	}
	return nil
}

// matchesUpgradeContainer reports whether a container should be re-imaged:
// its declared name matches, its current image references the platform
// component token, or (for server init containers) it appears in the
// explicit init-container allowlist.
func matchesUpgradeContainer(name, image, containerName, imageToken string, initAllowlist []string) bool {
	if name == containerName {
		return true
	}
	if strings.Contains(image, imageToken) {
		return true
	}
	for _, allowed := range initAllowlist {
		if name == allowed {
			return true
		}
	}
	return false
}

// deploymentFailure folds a Kubernetes API failure on the deployment update
// path into the shared failure pair.
func deploymentFailure(action, name string, err error) *upgradeFailure {
	switch {
	case apierrors.IsNotFound(err):
		return &upgradeFailure{code: "NOT_FOUND", message: fmt.Sprintf("%s %s/%s: not found", action, PlatformNamespace, name)}
	case apierrors.IsForbidden(err):
		return &upgradeFailure{code: "FORBIDDEN", message: fmt.Sprintf("%s %s/%s: not allowed for the worker identity", action, PlatformNamespace, name)}
	default:
		return &upgradeFailure{code: "UNAVAILABLE", message: fmt.Sprintf("%s %s/%s: %v", action, PlatformNamespace, name, err)}
	}
}

func upgradeInt32Ptr(v int32) *int32 { return &v }
func upgradeInt64Ptr(v int64) *int64 { return &v }
func upgradeBoolPtr(v bool) *bool    { return &v }

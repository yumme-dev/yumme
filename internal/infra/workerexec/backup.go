// Worker-side backup/restore command execution: map a control-plane
// WorkerBackupCommand onto a kube.RunBackupJob call in the target space
// namespace. The helper container reuses the exact worker image the cluster
// already runs (resolved from Deployment/yumme-system/yumme-worker), so the
// backup-transfer CLI is always in sync with the executing worker.
package workerexec

import (
	"context"
	"os"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// BackupOptions carries the worker's local assembly knobs; zero values fall
// back to the platform defaults (helper image auto-detection, SSL_CERT_FILE,
// kube defaults for poll interval and timeout).
type BackupOptions struct {
	// HelperImage pins the worker image used by the transfer containers;
	// empty resolves from Deployment/yumme-system/yumme-worker and finally
	// from the buildinfo release channel.
	HelperImage string
	// CABundlePath points at a PEM bundle the transfer containers should
	// trust for the control plane endpoint; empty falls back to
	// SSL_CERT_FILE from the worker's own environment. Unreadable files are
	// ignored (the transfer then trusts only the system pool, fail-open to
	// the standard TLS default rather than skipping verification).
	CABundlePath string
	PollInterval time.Duration
	Timeout      time.Duration
}

// resolveBackupHelperImage prefers the explicit option, then the image the
// platform worker Deployment currently runs, then the release-channel image
// derived from buildinfo (same derivation as the self-upgrade flow).
func resolveBackupHelperImage(ctx context.Context, client kubernetes.Interface, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if deployment, err := client.AppsV1().Deployments(PlatformNamespace).Get(ctx, PlatformWorkerDeployment, metav1.GetOptions{}); err == nil {
		for i := range deployment.Spec.Template.Spec.Containers {
			if deployment.Spec.Template.Spec.Containers[i].Name != upgradeWorkerContainer {
				continue
			}
			if image := strings.TrimSpace(deployment.Spec.Template.Spec.Containers[i].Image); image != "" {
				return image
			}
		}
	}
	return buildinfo.DefaultPlatformImagePrefix + "/yumme-worker:" + buildinfo.Current().Version
}

// readBackupCABundle returns nil for an unset or unreadable path: the transfer
// containers then fall back to the system trust store instead of failing the
// whole backup on a cosmetic CA file.
func readBackupCABundle(path string) []byte {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

// RunBackupTask executes one WorkerBackupCommand on this worker's cluster and
// maps the Job evidence into a WorkerBackupResult. Never returns nil.
func RunBackupTask(ctx context.Context, client kubernetes.Interface, opts BackupOptions, cmd *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
	if client == nil || cmd == nil {
		return &platformv1.WorkerBackupResult{ErrorCode: "INVALID_ARGUMENT", Message: "backup command and Kubernetes client are required"}
	}
	result := &platformv1.WorkerBackupResult{TaskId: cmd.TaskId, RecordId: cmd.RecordId, Action: cmd.Action}
	if strings.TrimSpace(cmd.SpaceSlug) == "" || !naming.ValidWorkspaceSlug(cmd.SpaceSlug) {
		result.ErrorCode = "INVALID_ARGUMENT"
		result.Message = "space_slug is required and must be a valid workspace slug"
		return result
	}
	if cmd.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(cmd.EnvironmentSlug) {
		result.ErrorCode = "INVALID_ARGUMENT"
		result.Message = "environment_slug is invalid"
		return result
	}
	caPath := opts.CABundlePath
	if strings.TrimSpace(caPath) == "" {
		caPath = os.Getenv("SSL_CERT_FILE")
	}
	res := kube.RunBackupJob(ctx, client, kube.BackupJobSpec{
		TaskID: cmd.TaskId, RecordID: cmd.RecordId, Action: cmd.Action,
		Namespace: kube.RuntimeNamespaceForEnv(cmd.EnvironmentSlug, cmd.SpaceSlug),
		AppName:   cmd.AppName, Engine: cmd.Engine, DBImage: cmd.ImageRef,
		HelperImage: resolveBackupHelperImage(ctx, client, opts.HelperImage),
		TargetHost:  cmd.TargetHost, TargetPort: cmd.TargetPort,
		DBUsername: cmd.DbUsername, DBPassword: cmd.DbPassword, DBName: cmd.DbName,
		TransferURL: cmd.TransferUrl, TransferToken: cmd.TransferToken,
		ExpectedSHA256: cmd.ExpectedSha256,
		CABundle:       readBackupCABundle(caPath),
		PollInterval:   opts.PollInterval, Timeout: opts.Timeout,
	})
	result.Ok = res.OK
	result.ErrorCode = res.ErrorCode
	result.Message = res.Message
	return result
}

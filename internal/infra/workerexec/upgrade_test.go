package workerexec

import (
	"context"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// upgradeFastOptions makes the poll loop return quickly in tests.
var upgradeFastOptions = PlatformUpgradeOptions{PollInterval: 5 * time.Millisecond, MigrateTimeout: 5 * time.Second}

// upgradeServerDeployment mirrors the all-in-one yumme-server Deployment:
// ownership label, init-worker-tls init container, server container, and the
// yumme-ca-bundle CA volume mounted at /etc/yumme/ca.
func upgradeServerDeployment(image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: PlatformServerDeployment, Namespace: PlatformNamespace, UID: types.UID("uid-server"), Labels: map[string]string{platformOwnershipLabel: "yumme-server"}},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{platformOwnershipLabel: "yumme-server"}},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{Name: upgradeServerInitTLS, Image: image}},
					Containers: []corev1.Container{{
						Name:  upgradeServerContainer,
						Image: image,
						VolumeMounts: []corev1.VolumeMount{
							{Name: upgradeCaVolumeName, MountPath: "/etc/yumme/ca", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: upgradeCaVolumeName,
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: upgradeCaSecretName},
						},
					}},
				},
			},
		},
	}
}

// upgradeWorkerDeployment mirrors the yumme-worker Deployment.
func upgradeWorkerDeployment(image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: PlatformWorkerDeployment, Namespace: PlatformNamespace, UID: types.UID("uid-worker"), Labels: map[string]string{platformOwnershipLabel: "yumme-worker"}},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{platformOwnershipLabel: "yumme-worker"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: upgradeWorkerContainer, Image: image}},
				},
			},
		},
	}
}

// markMigrationJob flips the migration Job's status once it exists: either to
// Complete (succeeded = 1) or Failed (failed pods past the backoff limit).
func markMigrationJob(client *fake.Clientset, failed bool) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := client.BatchV1().Jobs(PlatformNamespace).List(context.Background(), metav1.ListOptions{})
		if err == nil && len(jobs.Items) == 1 {
			job := jobs.Items[0].DeepCopy()
			if failed {
				job.Status.Failed = upgradeJobBackoffLimit + 1
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
			} else {
				job.Status.Succeeded = 1
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			}
			_, _ = client.BatchV1().Jobs(PlatformNamespace).UpdateStatus(context.Background(), job, metav1.UpdateOptions{})
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// The happy path runs the migration Job to completion and re-images both
// Deployments; the Job carries TTL 3600, backoff 2, non-root security, the
// shared secrets envFrom, and the mirrored CA bundle volume + SSL_CERT_FILE.
func TestUpgradePlatformHappyPath(t *testing.T) {
	oldServer := "ghcr.io/yumme-dev/yumme-server:v0.2.0"
	oldWorker := "ghcr.io/yumme-dev/yumme-worker:v0.2.0"
	client := fake.NewClientset(upgradeServerDeployment(oldServer), upgradeWorkerDeployment(oldWorker))
	go markMigrationJob(client, false)

	response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-1", TargetVersion: "v0.3.0-rc.2"})
	if response.ErrorCode != "" {
		t.Fatalf("升级不应失败: %+v", response)
	}
	if response.TargetVersion != "v0.3.0-rc.2" || response.ServerImage != "ghcr.io/yumme-dev/yumme-server:v0.3.0-rc.2" || response.WorkerImage != "ghcr.io/yumme-dev/yumme-worker:v0.3.0-rc.2" {
		t.Fatalf("响应应携带目标版本与镜像: %+v", response)
	}
	if !strings.HasPrefix(response.MigrateJobName, "yumme-server-upgrade-v0-3-0-rc-2-") || len(response.MigrateJobName) > 63 {
		t.Fatalf("迁移 Job 名应为 yumme-server-upgrade-v0-3-0-rc-2-<random6> 且不超 63 字符: %q", response.MigrateJobName)
	}
	if response.Message != "migration completed and yumme-server/yumme-worker rollout triggered" {
		t.Fatalf("成功消息不符: %+v", response)
	}

	jobs, err := client.BatchV1().Jobs(PlatformNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("应恰好创建一个迁移 Job: %v %v", len(jobs.Items), err)
	}
	job := jobs.Items[0]
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("迁移 Job TTL 应为 3600: %+v", job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 2 {
		t.Fatalf("迁移 Job BackoffLimit 应为 2: %+v", job.Spec.BackoffLimit)
	}
	if job.Labels[targetVersionLabel] != "v0.3.0-rc.2" || job.Labels[platformOwnershipLabel] != upgradeJobNamePrefix || job.Labels[upgradeJobPartOfLabel] != "yumme" {
		t.Fatalf("迁移 Job 标签不符: %+v", job.Labels)
	}
	podSpec := job.Spec.Template.Spec
	if podSpec.SecurityContext == nil || podSpec.SecurityContext.RunAsNonRoot == nil || !*podSpec.SecurityContext.RunAsNonRoot || podSpec.SecurityContext.RunAsUser == nil || *podSpec.SecurityContext.RunAsUser != 10001 {
		t.Fatalf("迁移 Job Pod 必须非 root 运行: %+v", podSpec.SecurityContext)
	}
	migrate := podSpec.Containers[0]
	if migrate.Name != "migrate" || migrate.Image != response.ServerImage {
		t.Fatalf("迁移容器应钉住 server 镜像: %+v", migrate)
	}
	if len(migrate.EnvFrom) != 1 || migrate.EnvFrom[0].SecretRef == nil || migrate.EnvFrom[0].SecretRef.Name != PlatformServerSecretsName {
		t.Fatalf("迁移容器应引用 yumme-server-secrets: %+v", migrate.EnvFrom)
	}
	if len(migrate.Args) != 1 || !strings.Contains(migrate.Args[0], `yumme-server migrate --database-url "${DATABASE_URL}"`) {
		t.Fatalf("迁移命令不符: %+v", migrate.Args)
	}
	if len(podSpec.Volumes) != 1 || podSpec.Volumes[0].Name != upgradeCaVolumeName || podSpec.Volumes[0].Secret.SecretName != upgradeCaSecretName {
		t.Fatalf("迁移 Job 应镜像 ca 卷: %+v", podSpec.Volumes)
	}
	if len(migrate.VolumeMounts) != 1 || migrate.VolumeMounts[0].MountPath != "/etc/yumme/ca" || !migrate.VolumeMounts[0].ReadOnly {
		t.Fatalf("迁移容器应只读挂载 ca 卷: %+v", migrate.VolumeMounts)
	}
	if !hasEnv(migrate.Env, upgradeCaEnvKey, upgradeCaBundlePath) {
		t.Fatalf("迁移容器应设置 SSL_CERT_FILE=%s: %+v", upgradeCaBundlePath, migrate.Env)
	}

	server, err := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformServerDeployment, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 server Deployment: %v", err)
	}
	if server.Spec.Template.Spec.InitContainers[0].Image != response.ServerImage {
		t.Fatalf("init-worker-tls 应更新为新 server 镜像: %+v", server.Spec.Template.Spec.InitContainers)
	}
	if server.Spec.Template.Spec.Containers[0].Image != response.ServerImage {
		t.Fatalf("server 容器应更新为新镜像: %+v", server.Spec.Template.Spec.Containers)
	}
	if server.Spec.Template.Annotations[targetVersionAnnotation] != "v0.3.0-rc.2" {
		t.Fatalf("server pod 模板应记录 yumme.dev/upgraded-to: %+v", server.Spec.Template.Annotations)
	}
	if server.Spec.Template.Spec.Volumes[0].Name != upgradeCaVolumeName {
		t.Fatalf("无关的卷不得被动: %+v", server.Spec.Template.Spec.Volumes)
	}

	worker, err := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformWorkerDeployment, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取 worker Deployment: %v", err)
	}
	if worker.Spec.Template.Spec.Containers[0].Image != response.WorkerImage {
		t.Fatalf("worker 容器应更新为新镜像: %+v", worker.Spec.Template.Spec.Containers)
	}
	if worker.Spec.Template.Annotations[targetVersionAnnotation] != "v0.3.0-rc.2" {
		t.Fatalf("worker pod 模板应记录 yumme.dev/upgraded-to: %+v", worker.Spec.Template.Annotations)
	}
}

// Without a CA volume in the server template the migration Job runs without
// the CA mirror and without SSL_CERT_FILE.
func TestUpgradePlatformWithoutCaVolume(t *testing.T) {
	server := upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0")
	server.Spec.Template.Spec.Volumes = nil
	server.Spec.Template.Spec.Containers[0].VolumeMounts = nil
	client := fake.NewClientset(server, upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
	go markMigrationJob(client, false)

	response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-2", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "" {
		t.Fatalf("升级不应失败: %+v", response)
	}
	jobs, _ := client.BatchV1().Jobs(PlatformNamespace).List(context.Background(), metav1.ListOptions{})
	migrate := jobs.Items[0].Spec.Template.Spec.Containers[0]
	if len(jobs.Items[0].Spec.Template.Spec.Volumes) != 0 || len(migrate.VolumeMounts) != 0 || hasEnv(migrate.Env, upgradeCaEnvKey, "") || len(migrate.Env) != 0 {
		t.Fatalf("无 ca 卷时迁移 Job 不得携带 CA 挂载或 SSL_CERT_FILE: %+v %+v", jobs.Items[0].Spec.Template.Spec.Volumes, migrate)
	}
}

// A failed migration aborts with MIGRATION_FAILED and leaves BOTH Deployment
// images untouched.
func TestUpgradePlatformMigrationFailedAborts(t *testing.T) {
	oldServer := "ghcr.io/yumme-dev/yumme-server:v0.2.0"
	oldWorker := "ghcr.io/yumme-dev/yumme-worker:v0.2.0"
	client := fake.NewClientset(upgradeServerDeployment(oldServer), upgradeWorkerDeployment(oldWorker))
	go markMigrationJob(client, true)

	response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-3", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "MIGRATION_FAILED" || response.MigrateJobName == "" {
		t.Fatalf("迁移失败应回 MIGRATION_FAILED 并携带 Job 名: %+v", response)
	}
	server, _ := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformServerDeployment, metav1.GetOptions{})
	worker, _ := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformWorkerDeployment, metav1.GetOptions{})
	if server.Spec.Template.Spec.Containers[0].Image != oldServer || server.Spec.Template.Spec.InitContainers[0].Image != oldServer {
		t.Fatalf("迁移失败不得改动 server Deployment: %+v", server.Spec.Template.Spec)
	}
	if worker.Spec.Template.Spec.Containers[0].Image != oldWorker {
		t.Fatalf("迁移失败不得改动 worker Deployment: %+v", worker.Spec.Template.Spec)
	}
}

// Invalid release tags and image prefixes answer INVALID_ARGUMENT before any
// Kubernetes write: no Job is created and no Deployment changes.
func TestUpgradePlatformValidationRejectsWrites(t *testing.T) {
	cases := []struct {
		name        string
		version     string
		prefix      string
		description string
	}{
		{"latest tag", "latest", "", "分支名不是发布标签"},
		{"partial version", "v0.3", "", "缺补丁段"},
		{"path traversal", "../evil", "", "路径穿越"},
		{"beta prerelease", "v0.3.0-beta.1", "", "非 rc 预发布"},
		{"evil prefix", "v0.3.0", "http://evil.com", "带 scheme 的前缀"},
		{"dotdot prefix", "v0.3.0", "registry/../evil", ".. 序列"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0"), upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
			response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-4", TargetVersion: tc.version, ImagePrefix: tc.prefix})
			if response.ErrorCode != "INVALID_ARGUMENT" {
				t.Fatalf("%s 应回 INVALID_ARGUMENT: %+v", tc.description, response)
			}
			jobs, _ := client.BatchV1().Jobs(PlatformNamespace).List(context.Background(), metav1.ListOptions{})
			if len(jobs.Items) != 0 {
				t.Fatalf("校验失败不得创建迁移 Job: %+v", jobs.Items)
			}
			server, _ := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformServerDeployment, metav1.GetOptions{})
			if server.Spec.Template.Spec.Containers[0].Image != "ghcr.io/yumme-dev/yumme-server:v0.2.0" {
				t.Fatalf("校验失败不得改动 Deployment 镜像: %+v", server.Spec.Template.Spec.Containers)
			}
		})
	}
	t.Run("empty prefix falls back to default", func(t *testing.T) {
		client := fake.NewClientset(upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0"), upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
		go markMigrationJob(client, false)
		response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-5", TargetVersion: "v0.4.0"})
		if response.ServerImage != "ghcr.io/yumme-dev/yumme-server:v0.4.0" {
			t.Fatalf("空 prefix 应回退到默认镜像前缀: %+v", response)
		}
	})
	t.Run("nil client and nil request", func(t *testing.T) {
		if response := UpgradePlatform(context.Background(), nil, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-6", TargetVersion: "v0.3.0"}); response.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("nil client 应回 INVALID_ARGUMENT: %+v", response)
		}
		if response := UpgradePlatform(context.Background(), fake.NewClientset(), upgradeFastOptions, nil); response.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("nil request 应回 INVALID_ARGUMENT: %+v", response)
		}
	})
}

// Foreign Deployments (missing or wrong ownership label) are refused with
// FORBIDDEN before the migration Job is created.
func TestUpgradePlatformOwnershipForbidden(t *testing.T) {
	server := upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0")
	server.Labels = map[string]string{platformOwnershipLabel: "something-else"}
	client := fake.NewClientset(server, upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
	response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-7", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "FORBIDDEN" {
		t.Fatalf("server 属主不符应回 FORBIDDEN: %+v", response)
	}

	worker := upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0")
	worker.Labels = nil
	client = fake.NewClientset(upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0"), worker)
	response = UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-8", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "FORBIDDEN" {
		t.Fatalf("worker 缺属主标签应回 FORBIDDEN: %+v", response)
	}
	jobs, _ := client.BatchV1().Jobs(PlatformNamespace).List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Fatalf("FORBIDDEN 路径不得创建迁移 Job: %+v", jobs.Items)
	}
}

// Missing Deployments surface as NOT_FOUND.
func TestUpgradePlatformMissingDeploymentNotFound(t *testing.T) {
	client := fake.NewClientset(upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
	response := UpgradePlatform(context.Background(), client, upgradeFastOptions, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-9", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "NOT_FOUND" {
		t.Fatalf("缺 server Deployment 应回 NOT_FOUND: %+v", response)
	}
}

// A migration Job that never finishes inside the budget aborts with
// UNAVAILABLE ("migration job timed out") and leaves both Deployments alone.
func TestUpgradePlatformMigrationTimeout(t *testing.T) {
	client := fake.NewClientset(upgradeServerDeployment("ghcr.io/yumme-dev/yumme-server:v0.2.0"), upgradeWorkerDeployment("ghcr.io/yumme-dev/yumme-worker:v0.2.0"))
	response := UpgradePlatform(context.Background(), client, PlatformUpgradeOptions{PollInterval: 5 * time.Millisecond, MigrateTimeout: 60 * time.Millisecond}, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-10", TargetVersion: "v0.3.0"})
	if response.ErrorCode != "UNAVAILABLE" || response.Message != "migration job timed out" || response.MigrateJobName == "" {
		t.Fatalf("迁移超时应回 UNAVAILABLE 并携带 Job 名: %+v", response)
	}
	server, _ := client.AppsV1().Deployments(PlatformNamespace).Get(context.Background(), PlatformServerDeployment, metav1.GetOptions{})
	if server.Spec.Template.Spec.Containers[0].Image != "ghcr.io/yumme-dev/yumme-server:v0.2.0" {
		t.Fatalf("迁移超时不得改动 server Deployment: %+v", server.Spec.Template.Spec.Containers)
	}
}

// migrationJobName sanitizes the release tag into a DNS-label-safe segment.
func TestMigrationJobNameShape(t *testing.T) {
	name := migrationJobName("v0.3.0-rc.2")
	if !strings.HasPrefix(name, "yumme-server-upgrade-v0-3-0-rc-2-") {
		t.Fatalf("Job 名前缀不符: %q", name)
	}
	long := migrationJobName("v999.999.999-rc.99999999999")
	if len(long) > 63 {
		t.Fatalf("Job 名不得超过 63 字符: %q (%d)", long, len(long))
	}
	for _, r := range long {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			t.Fatalf("Job 名只能含小写字母数字与连字符: %q", long)
		}
	}
}

func hasEnv(env []corev1.EnvVar, key, value string) bool {
	for _, item := range env {
		if item.Name == key && item.Value == value {
			return true
		}
	}
	return false
}

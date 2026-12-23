package workerexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func backupCommandFixture() *platformv1.WorkerBackupCommand {
	return &platformv1.WorkerBackupCommand{
		TaskId: "task-9", RecordId: "REC_ZZ9", Action: "BACKUP",
		SpaceSlug: "demo", AppName: "app-z", Engine: "POSTGRES",
		ImageRef: "postgres:18-alpine", TargetHost: "pg.prod-demo.svc", TargetPort: 5432,
		DbUsername: "app", DbPassword: []byte("pw"), DbName: "appdb",
		TransferUrl: "https://server.example/put", TransferToken: "token-9",
	}
}

// backupExecClientset assigns deterministic UIDs and can complete the backup
// Job as soon as it appears, so RunBackupTask returns quickly.
func backupExecClientset(t *testing.T, complete bool, workerImage string) *fake.Clientset {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject()
		if m, ok := object.(metav1.Object); ok {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		if job, ok := object.(*batchv1.Job); ok && complete {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			job.Status.Succeeded = 1
		}
		return false, nil, nil
	})
	if workerImage != "" {
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: PlatformWorkerDeployment, Namespace: PlatformNamespace}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "sidecar", Image: "registry.example/other:1"},
			{Name: upgradeWorkerContainer, Image: workerImage},
		}}}}}
		if _, err := client.AppsV1().Deployments(PlatformNamespace).Create(context.Background(), deployment, metav1.CreateOptions{}); err != nil {
			t.Fatalf("创建worker Deployment失败: %v", err)
		}
	}
	return client
}

// Helper image resolution prefers the explicit option, then the running
// platform worker Deployment, then the buildinfo release channel.
func TestResolveBackupHelperImage(t *testing.T) {
	ctx := context.Background()
	t.Run("explicit option wins", func(t *testing.T) {
		client := backupExecClientset(t, false, "registry.example/yumme-worker:deployed")
		if got := resolveBackupHelperImage(ctx, client, "registry.example/pinned@sha256:aa"); got != "registry.example/pinned@sha256:aa" {
			t.Fatalf("显式镜像应优先: %s", got)
		}
	})
	t.Run("worker deployment image", func(t *testing.T) {
		client := backupExecClientset(t, false, "registry.example/yumme-worker:v0.9.9")
		if got := resolveBackupHelperImage(ctx, client, ""); got != "registry.example/yumme-worker:v0.9.9" {
			t.Fatalf("应取worker Deployment的worker容器镜像: %s", got)
		}
	})
	t.Run("buildinfo fallback", func(t *testing.T) {
		client := backupExecClientset(t, false, "")
		want := buildinfo.DefaultPlatformImagePrefix + "/yumme-worker:" + buildinfo.Current().Version
		if got := resolveBackupHelperImage(ctx, client, ""); got != want {
			t.Fatalf("缺少Deployment时应回退buildinfo: got %s want %s", got, want)
		}
	})
}

// Unreadable or unset CA bundle paths degrade to the system trust store
// instead of failing the task.
func TestReadBackupCABundle(t *testing.T) {
	if got := readBackupCABundle(""); got != nil {
		t.Fatalf("空路径应返回nil: %v", got)
	}
	if got := readBackupCABundle(filepath.Join(t.TempDir(), "missing.crt")); got != nil {
		t.Fatalf("不可读路径应返回nil: %v", got)
	}
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, []byte("PEM-DATA"), 0o600); err != nil {
		t.Fatalf("写CA文件失败: %v", err)
	}
	if got := readBackupCABundle(path); string(got) != "PEM-DATA" {
		t.Fatalf("应读取CA内容: %q", string(got))
	}
}

// RunBackupTask passes the command through to a completed backup Job and maps
// the evidence into the result envelope.
func TestRunBackupTaskSuccess(t *testing.T) {
	client := backupExecClientset(t, true, "registry.example/yumme-worker:deployed")
	cmd := backupCommandFixture()
	cmd.ExpectedSha256 = strings.Repeat("ab", 32)
	cmd.DeadlineUnix = time.Now().Add(time.Minute).Unix()
	result := RunBackupTask(context.Background(), client, BackupOptions{PollInterval: 5 * time.Millisecond, Timeout: 5 * time.Second}, cmd)
	if !result.Ok || result.ErrorCode != "" || result.TaskId != "task-9" || result.RecordId != "REC_ZZ9" || result.Action != "BACKUP" {
		t.Fatalf("应映射成功结果并回带身份: %+v", result)
	}
	jobs, err := client.BatchV1().Jobs("prod-demo").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("应在prod-demo命名空间创建一个Job: %v %d", err, len(jobs.Items))
	}
	job := jobs.Items[0]
	if !strings.HasPrefix(job.Name, "yumme-backup-rec-zz9-") {
		t.Fatalf("Job名应来自记录ID: %q", job.Name)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 0 || len(job.Spec.Template.Spec.Containers) != 2 {
		t.Fatalf("备份Job应使用双主容器以兼容NetworkPolicy: init=%d main=%d", len(job.Spec.Template.Spec.InitContainers), len(job.Spec.Template.Spec.Containers))
	}
	transfer := job.Spec.Template.Spec.Containers[1]
	if transfer.Name != "transfer" || transfer.Image != "registry.example/yumme-worker:deployed" {
		t.Fatalf("transfer容器应使用部署中的worker镜像: %s (%s)", transfer.Image, transfer.Name)
	}
	secret, err := client.CoreV1().Secrets("prod-demo").Get(context.Background(), job.Name+"-auth", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取临时Secret失败: %v", err)
	}
	if string(secret.Data["token"]) != "token-9" || string(secret.Data["db-password"]) != "pw" {
		t.Fatalf("命令凭据应进入临时Secret: %+v", secret.Data)
	}
}

// A failed Job maps to ok=false with the Job's error code and message.
func TestRunBackupTaskFailureMapping(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject()
		if m, ok := object.(metav1.Object); ok {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		if job, ok := object.(*batchv1.Job); ok {
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
		}
		return false, nil, nil
	})
	result := RunBackupTask(context.Background(), client, BackupOptions{HelperImage: "registry.example/pinned:v1", PollInterval: 5 * time.Millisecond, Timeout: 5 * time.Second}, backupCommandFixture())
	if result.Ok || result.ErrorCode != "JOB_FAILED" {
		t.Fatalf("失败Job应映射JOB_FAILED: %+v", result)
	}
	if result.TaskId != "task-9" || result.RecordId != "REC_ZZ9" {
		t.Fatalf("失败结果也应回带身份: %+v", result)
	}
}

// Guard rails: nil inputs and an empty space slug are rejected without any
// cluster writes.
func TestRunBackupTaskInvalidInput(t *testing.T) {
	client := backupExecClientset(t, true, "")
	cmd := backupCommandFixture()
	t.Run("nil command", func(t *testing.T) {
		result := RunBackupTask(context.Background(), client, BackupOptions{}, nil)
		if result == nil || result.Ok || result.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("nil命令应拒绝: %+v", result)
		}
	})
	t.Run("nil client", func(t *testing.T) {
		result := RunBackupTask(context.Background(), nil, BackupOptions{}, cmd)
		if result.Ok || result.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("nil客户端应拒绝: %+v", result)
		}
	})
	t.Run("empty space slug", func(t *testing.T) {
		broken := backupCommandFixture()
		broken.SpaceSlug = " "
		result := RunBackupTask(context.Background(), client, BackupOptions{}, broken)
		if result.Ok || result.ErrorCode != "INVALID_ARGUMENT" || !strings.Contains(result.Message, "space_slug") {
			t.Fatalf("空space_slug应拒绝: %+v", result)
		}
		if jobs, _ := client.BatchV1().Jobs("prod-").List(context.Background(), metav1.ListOptions{}); len(jobs.Items) != 0 {
			t.Fatal("拒绝路径不应创建Job")
		}
	})
}

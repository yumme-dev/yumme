package kube

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func backupBaseSpec() BackupJobSpec {
	return BackupJobSpec{
		TaskID: "task-1", RecordID: "REC_01AB", Action: BackupActionBackup,
		Namespace: "prod-demo", AppName: "app-a", Engine: BackupEnginePostgres,
		DBImage: "postgres:18-alpine", HelperImage: "ghcr.io/yumme-dev/yumme-worker:v1",
		TargetHost: "pg.prod-demo.svc", TargetPort: 5432,
		DBUsername: "app", DBPassword: []byte("pw-123"), DBName: "appdb",
		TransferURL: "https://server.example/backup-put", TransferToken: "transfer-token",
	}
}

// backupTestClientset hands out deterministic UIDs on create (the fake API has
// no admission/controllers) so Secret OwnerReferences can be asserted.
func backupTestClientset(t *testing.T) *fake.Clientset {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "*", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if m, ok := action.(ktesting.CreateAction).GetObject().(metav1.Object); ok {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		return false, nil, nil
	})
	return client
}

// settleBackupJob waits for the backup Job to appear, then drives it to a
// terminal condition the way the job controller would. Returns the job name.
func settleBackupJob(t *testing.T, client *fake.Clientset, namespace string, fail bool) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := client.BatchV1().Jobs(namespace).List(context.Background(), metav1.ListOptions{})
		if err == nil && len(jobs.Items) == 1 {
			job := jobs.Items[0].DeepCopy()
			conditionType := batchv1.JobComplete
			if fail {
				conditionType = batchv1.JobFailed
			}
			job.Status.Conditions = []batchv1.JobCondition{{Type: conditionType, Status: corev1.ConditionTrue}}
			if !fail {
				job.Status.Succeeded = 1
			}
			_, _ = client.BatchV1().Jobs(namespace).UpdateStatus(context.Background(), job, metav1.UpdateOptions{})
			return job.Name
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("备份Job未在预期时间内创建")
	return ""
}

func runBackupJobAsync(t *testing.T, client *fake.Clientset, spec BackupJobSpec) <-chan BackupJobResult {
	t.Helper()
	results := make(chan BackupJobResult, 1)
	go func() { results <- RunBackupJob(context.Background(), client, spec) }()
	return results
}

func awaitBackupResult(t *testing.T, results <-chan BackupJobResult) BackupJobResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("RunBackupJob未在预期时间内返回")
		return BackupJobResult{}
	}
}

// A complete POSTGRES BACKUP Job must carry the hardened 2-container pipeline:
// pg_dump init container from the app's DB image plus the worker-image upload
// helper, both non-root, sharing the bounded emptyDir and reading credentials
// from the mounted Secret only.
func TestRunBackupJobPostgresBackupSpec(t *testing.T) {
	spec := backupBaseSpec()
	client := backupTestClientset(t)
	results := runBackupJobAsync(t, client, spec)
	jobName := settleBackupJob(t, client, spec.Namespace, false)
	result := awaitBackupResult(t, results)
	if !result.OK || result.JobName != jobName || result.ErrorCode != "" {
		t.Fatalf("完成的备份Job应返回OK: %+v", result)
	}
	if len(validation.IsDNS1123Label(jobName)) != 0 || len(jobName) > 63 || !strings.HasPrefix(jobName, "yumme-backup-rec-01ab-") {
		t.Fatalf("Job名应满足 yumme-backup-<记录>-<rand6> 且≤63字符: %q", jobName)
	}

	job, err := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取Job失败: %v", err)
	}
	if got := *job.Spec.TTLSecondsAfterFinished; got != 3600 {
		t.Fatalf("TTLSecondsAfterFinished应为3600: %d", got)
	}
	if got := *job.Spec.BackoffLimit; got != 1 {
		t.Fatalf("BackoffLimit应为1: %d", got)
	}
	if got := *job.Spec.ActiveDeadlineSeconds; got != int64((25 * time.Minute).Seconds()) {
		t.Fatalf("ActiveDeadlineSeconds应对齐默认25分钟: %d", got)
	}
	podSpec := job.Spec.Template.Spec
	if podSpec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("RestartPolicy应为Never: %s", podSpec.RestartPolicy)
	}
	security := podSpec.SecurityContext
	if security.RunAsNonRoot == nil || !*security.RunAsNonRoot || *security.RunAsUser != 10001 || *security.RunAsGroup != 10001 || *security.FSGroup != 10001 {
		t.Fatalf("Pod安全上下文应为非root 10001: %+v", security)
	}
	if podSpec.AutomountServiceAccountToken == nil || *podSpec.AutomountServiceAccountToken {
		t.Fatal("备份Pod不应挂载服务账户令牌")
	}

	var workVolume, authVolume *corev1.Volume
	for i := range podSpec.Volumes {
		switch podSpec.Volumes[i].Name {
		case "work":
			workVolume = &podSpec.Volumes[i]
		case "auth":
			authVolume = &podSpec.Volumes[i]
		}
	}
	if workVolume == nil || workVolume.EmptyDir == nil || workVolume.EmptyDir.SizeLimit == nil || workVolume.EmptyDir.SizeLimit.String() != "2Gi" {
		t.Fatalf("work卷应为2Gi emptyDir: %+v", workVolume)
	}
	if authVolume == nil || authVolume.Secret == nil || *authVolume.Secret.DefaultMode != int32(0o400) || authVolume.Secret.SecretName != jobName+"-auth" {
		t.Fatalf("auth卷应以0400挂载临时Secret: %+v", authVolume)
	}

	if len(podSpec.InitContainers) != 0 || len(podSpec.Containers) != 2 {
		t.Fatalf("备份Job应使用双主容器(无init容器以兼容kube-router NetworkPolicy): %d/%d", len(podSpec.InitContainers), len(podSpec.Containers))
	}
	dump := podSpec.Containers[0]
	if dump.Name != "dump" || dump.Image != spec.DBImage || len(dump.Command) != 3 || dump.Command[0] != "sh" || dump.Command[1] != "-ec" {
		t.Fatalf("dump容器应为数据库镜像的sh脚本: %+v", dump)
	}
	script := dump.Command[2]
	for _, fragment := range []string{"PGPASSWORD", "cat /run/backup-auth/db-password", "pg_isready", "pg_dump", "-Fc", "-Z6", "/backup-work/dump.bin", "/backup-work/.dump-done", "/backup-work/.dump-failed", "$DB_HOST", "$DB_PORT", "$DB_USER", "$DB_NAME"} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("pg_dump脚本缺少 %q: %s", fragment, script)
		}
	}
	if dump.SecurityContext.AllowPrivilegeEscalation == nil || *dump.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("dump容器必须禁止提权")
	}
	if dump.SecurityContext.Capabilities == nil || len(dump.SecurityContext.Capabilities.Drop) == 0 || dump.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatal("dump容器必须drop ALL能力")
	}
	envNames := map[string]string{}
	for _, item := range dump.Env {
		envNames[item.Name] = item.Value
	}
	if envNames["DB_HOST"] != spec.TargetHost || envNames["DB_PORT"] != "5432" || envNames["DB_USER"] != spec.DBUsername || envNames["DB_NAME"] != spec.DBName {
		t.Fatalf("dump容器环境变量不符: %+v", envNames)
	}

	transfer := podSpec.Containers[1]
	if transfer.Name != "transfer" || transfer.Image != spec.HelperImage {
		t.Fatalf("transfer容器应为worker镜像: %+v", transfer)
	}
	uploadCommand := strings.Join(transfer.Command, " ")
	for _, fragment := range []string{"backup-transfer", "upload", "--url " + spec.TransferURL, "--token-file /run/backup-auth/token", "--file /backup-work/dump.bin", "--wait-ready /backup-work/.dump-done", "--fail-marker /backup-work/.dump-failed"} {
		if !strings.Contains(uploadCommand, fragment) {
			t.Fatalf("上传命令缺少 %q: %s", fragment, uploadCommand)
		}
	}
	for _, container := range []corev1.Container{dump, transfer} {
		for _, mount := range container.VolumeMounts {
			if mount.Name == "auth" && !mount.ReadOnly {
				t.Fatalf("auth挂载必须只读: %+v", container.VolumeMounts)
			}
		}
	}
	if len(transfer.Env) != 0 {
		t.Fatalf("无CA捆绑包时transfer不应设置SSL_CERT_FILE: %+v", transfer.Env)
	}

	secret, err := client.CoreV1().Secrets(spec.Namespace).Get(context.Background(), jobName+"-auth", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取临时Secret失败: %v", err)
	}
	if secret.Type != corev1.SecretTypeOpaque || secret.Immutable == nil || !*secret.Immutable {
		t.Fatal("临时Secret应为不可变Opaque")
	}
	if string(secret.Data["token"]) != spec.TransferToken || string(secret.Data["db-password"]) != "pw-123" {
		t.Fatalf("临时Secret数据不符: %+v", secret.Data)
	}
	if _, hasCA := secret.Data["ca-bundle.crt"]; hasCA {
		t.Fatal("未提供CA捆绑包时不应有ca-bundle.crt")
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Kind != "Job" || secret.OwnerReferences[0].Name != jobName || secret.OwnerReferences[0].UID != types.UID("uid-"+jobName) || secret.OwnerReferences[0].Controller == nil || !*secret.OwnerReferences[0].Controller {
		t.Fatalf("临时Secret必须带Job controller OwnerReference: %+v", secret.OwnerReferences)
	}
}

// POSTGRES RESTORE flips the pipeline: verified download first (fail-closed
// SHA-256 check), then pg_restore against the target database.
func TestRunBackupJobPostgresRestoreSpec(t *testing.T) {
	spec := backupBaseSpec()
	spec.Action = BackupActionRestore
	spec.ExpectedSHA256 = strings.ToUpper("0123456789abcdef" + strings.Repeat("0", 48))
	client := backupTestClientset(t)
	results := runBackupJobAsync(t, client, spec)
	jobName := settleBackupJob(t, client, spec.Namespace, false)
	if result := awaitBackupResult(t, results); !result.OK {
		t.Fatalf("恢复Job应完成: %+v", result)
	}
	job, err := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取Job失败: %v", err)
	}
	if !strings.HasPrefix(jobName, "yumme-restore-") {
		t.Fatalf("恢复Job名应以yumme-restore-开头: %q", jobName)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 1 || len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("恢复流水线容器数不符")
	}
	transfer := job.Spec.Template.Spec.InitContainers[0]
	downloadCommand := strings.Join(transfer.Command, " ")
	for _, fragment := range []string{"backup-transfer", "download", "--url " + spec.TransferURL, "--token-file /run/backup-auth/token", "--expected-sha256", strings.ToLower(spec.ExpectedSHA256), "--file /backup-work/dump.bin"} {
		if !strings.Contains(downloadCommand, fragment) {
			t.Fatalf("下载命令缺少 %q: %s", fragment, downloadCommand)
		}
	}
	restore := job.Spec.Template.Spec.Containers[0]
	if restore.Name != "restore" || restore.Image != spec.DBImage {
		t.Fatalf("restore容器应为数据库镜像: %+v", restore)
	}
	script := restore.Command[2]
	for _, fragment := range []string{"PGPASSWORD", "pg_restore", "--clean", "--if-exists", "--no-owner", "/backup-work/dump.bin"} {
		if !strings.Contains(script, fragment) {
			t.Fatalf("pg_restore脚本缺少 %q: %s", fragment, script)
		}
	}
}

// MYSQL pipelines use mysqldump piped through gzip for backup and gunzip|mysql
// for restore, with credentials via MYSQL_PWD from the Secret file.
func TestRunBackupJobMySQLSpecs(t *testing.T) {
	t.Run("backup", func(t *testing.T) {
		spec := backupBaseSpec()
		spec.Engine = BackupEngineMySQL
		spec.TargetPort = 3306
		client := backupTestClientset(t)
		results := runBackupJobAsync(t, client, spec)
		jobName := settleBackupJob(t, client, spec.Namespace, false)
		if result := awaitBackupResult(t, results); !result.OK {
			t.Fatalf("MySQL备份Job应完成: %+v", result)
		}
		job, _ := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
		script := job.Spec.Template.Spec.Containers[0].Command[2]
		for _, fragment := range []string{"MYSQL_PWD", "cat /run/backup-auth/db-password", "mysqladmin ping", "mysqldump", "--single-transaction", "--routines", "--triggers", "--no-tablespaces", "| gzip -c > /backup-work/dump.bin", "/backup-work/.dump-done", "$DB_NAME"} {
			if !strings.Contains(script, fragment) {
				t.Fatalf("mysqldump脚本缺少 %q: %s", fragment, script)
			}
		}
		if script == "" || !strings.Contains(script, "-P \"$DB_PORT\"") {
			t.Fatalf("mysqldump脚本应带 -P 端口: %s", script)
		}
	})
	t.Run("restore", func(t *testing.T) {
		spec := backupBaseSpec()
		spec.Engine = BackupEngineMySQL
		spec.Action = BackupActionRestore
		client := backupTestClientset(t)
		results := runBackupJobAsync(t, client, spec)
		jobName := settleBackupJob(t, client, spec.Namespace, false)
		if result := awaitBackupResult(t, results); !result.OK {
			t.Fatalf("MySQL恢复Job应完成: %+v", result)
		}
		job, _ := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
		script := job.Spec.Template.Spec.Containers[0].Command[2]
		for _, fragment := range []string{"MYSQL_PWD", "gunzip -c /backup-work/dump.bin | mysql", "-P \"$DB_PORT\"", "$DB_NAME"} {
			if !strings.Contains(script, fragment) {
				t.Fatalf("mysql恢复脚本缺少 %q: %s", fragment, script)
			}
		}
	})
}

// REDIS runs both pipeline stages in the worker helper image; the dump stage
// talks RESP2 to the target Redis using the db-password Secret file.
func TestRunBackupJobRedisSpecs(t *testing.T) {
	t.Run("backup", func(t *testing.T) {
		spec := backupBaseSpec()
		spec.Engine = BackupEngineRedis
		spec.DBImage = ""
		spec.TargetPort = 6379
		client := backupTestClientset(t)
		results := runBackupJobAsync(t, client, spec)
		jobName := settleBackupJob(t, client, spec.Namespace, false)
		if result := awaitBackupResult(t, results); !result.OK {
			t.Fatalf("Redis备份Job应完成: %+v", result)
		}
		job, _ := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
		dump := job.Spec.Template.Spec.Containers[0]
		transfer := job.Spec.Template.Spec.Containers[1]
		if dump.Image != spec.HelperImage || transfer.Image != spec.HelperImage {
			t.Fatalf("Redis两个容器都应为worker镜像: %s %s", dump.Image, transfer.Image)
		}
		dumpCommand := strings.Join(dump.Command, " ")
		for _, fragment := range []string{"backup-transfer", "redis-dump", "--host " + spec.TargetHost, "--port 6379", "--password-file /run/backup-auth/db-password", "--file /backup-work/dump.bin", "--ready-marker /backup-work/.dump-done", "--fail-marker /backup-work/.dump-failed"} {
			if !strings.Contains(dumpCommand, fragment) {
				t.Fatalf("redis-dump命令缺少 %q: %s", fragment, dumpCommand)
			}
		}
	})
	t.Run("restore", func(t *testing.T) {
		spec := backupBaseSpec()
		spec.Engine = BackupEngineRedis
		spec.Action = BackupActionRestore
		client := backupTestClientset(t)
		results := runBackupJobAsync(t, client, spec)
		jobName := settleBackupJob(t, client, spec.Namespace, false)
		if result := awaitBackupResult(t, results); !result.OK {
			t.Fatalf("Redis恢复Job应完成: %+v", result)
		}
		job, _ := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
		restore := job.Spec.Template.Spec.Containers[0]
		restoreCommand := strings.Join(restore.Command, " ")
		for _, fragment := range []string{"backup-transfer", "redis-restore", "--host " + spec.TargetHost, "--password-file /run/backup-auth/db-password"} {
			if !strings.Contains(restoreCommand, fragment) {
				t.Fatalf("redis-restore命令缺少 %q: %s", fragment, restoreCommand)
			}
		}
	})
}

// With a CA bundle the Secret gains ca-bundle.crt and every helper container
// trusts it via SSL_CERT_FILE.
func TestRunBackupJobCABundle(t *testing.T) {
	spec := backupBaseSpec()
	spec.CABundle = []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	client := backupTestClientset(t)
	results := runBackupJobAsync(t, client, spec)
	jobName := settleBackupJob(t, client, spec.Namespace, false)
	if result := awaitBackupResult(t, results); !result.OK {
		t.Fatalf("备份Job应完成: %+v", result)
	}
	secret, err := client.CoreV1().Secrets(spec.Namespace).Get(context.Background(), jobName+"-auth", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("读取Secret失败: %v", err)
	}
	if string(secret.Data["ca-bundle.crt"]) != string(spec.CABundle) {
		t.Fatalf("Secret应携带CA捆绑包: %+v", secret.Data)
	}
	job, _ := client.BatchV1().Jobs(spec.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
	transfer := job.Spec.Template.Spec.Containers[1]
	found := false
	for _, item := range transfer.Env {
		if item.Name == "SSL_CERT_FILE" && item.Value == "/run/backup-auth/ca-bundle.crt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("transfer容器应设置SSL_CERT_FILE: %+v", transfer.Env)
	}
}

// Invalid specs must be rejected before any cluster write: system namespaces,
// wrong prod- prefix, bad action/engine, missing required fields.
func TestRunBackupJobRejectsInvalidSpecs(t *testing.T) {
	cases := map[string]func(*BackupJobSpec){
		"system yumme-system":  func(s *BackupJobSpec) { s.Namespace = "yumme-system" },
		"system kube-system":   func(s *BackupJobSpec) { s.Namespace = "kube-system" },
		"wrong ns prefix":      func(s *BackupJobSpec) { s.Namespace = "build-demo" },
		"invalid ns label":     func(s *BackupJobSpec) { s.Namespace = "prod-Demo!" },
		"bad action":           func(s *BackupJobSpec) { s.Action = "SNAPSHOT" },
		"bad engine":           func(s *BackupJobSpec) { s.Engine = "ORACLE" },
		"missing record":       func(s *BackupJobSpec) { s.RecordID = "" },
		"missing target host":  func(s *BackupJobSpec) { s.TargetHost = "" },
		"missing transfer url": func(s *BackupJobSpec) { s.TransferURL = "" },
		"missing token":        func(s *BackupJobSpec) { s.TransferToken = "" },
		"missing helper image": func(s *BackupJobSpec) { s.HelperImage = "" },
		"pg missing dbname":    func(s *BackupJobSpec) { s.DBName = "" },
		"pg missing dbimage":   func(s *BackupJobSpec) { s.DBImage = "" },
		"oversized token":      func(s *BackupJobSpec) { s.TransferToken = strings.Repeat("t", 64<<10+1) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := backupBaseSpec()
			mutate(&spec)
			client := backupTestClientset(t)
			result := RunBackupJob(context.Background(), client, spec)
			if result.OK || result.ErrorCode != "INVALID_ARGUMENT" {
				t.Fatalf("应拒绝非法spec: %+v", result)
			}
			jobs, _ := client.BatchV1().Jobs(spec.Namespace).List(context.Background(), metav1.ListOptions{})
			if len(jobs.Items) != 0 {
				t.Fatalf("拒绝后不应创建任何Job: %d", len(jobs.Items))
			}
		})
	}
}

// A failed Job surfaces JOB_FAILED with the best-effort log tail attached.
func TestRunBackupJobFailedOutcome(t *testing.T) {
	spec := backupBaseSpec()
	spec.PollInterval = 5 * time.Millisecond
	spec.Timeout = 5 * time.Second
	client := backupTestClientset(t)
	client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() == "log" {
			return true, &kruntime.Unknown{Raw: []byte(strings.Repeat("pg_dump: error connection refused\n", 200))}, nil
		}
		return false, nil, nil
	})
	results := runBackupJobAsync(t, client, spec)
	// Wait for the Job to be created, attach its failed Pod first, and only
	// then mark the Job as Failed so RunBackupJob's poll loop cannot observe
	// JobFailed before the Pod exists.
	var jobName string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := client.BatchV1().Jobs(spec.Namespace).List(context.Background(), metav1.ListOptions{})
		if err == nil && len(jobs.Items) == 1 {
			jobName = jobs.Items[0].Name
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if jobName == "" {
		t.Fatal("备份Job未在预期时间内创建")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: jobName + "-abcde", Namespace: spec.Namespace, Labels: map[string]string{"job-name": jobName}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "restore"}}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "restore", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}}}
	if _, err := client.CoreV1().Pods(spec.Namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("创建失败Pod失败: %v", err)
	}
	settleBackupJob(t, client, spec.Namespace, true)
	result := awaitBackupResult(t, results)
	if result.OK || result.ErrorCode != "JOB_FAILED" || result.JobName != jobName {
		t.Fatalf("失败Job应返回JOB_FAILED: %+v", result)
	}
	if !strings.Contains(result.Message, "pg_dump: error connection refused") {
		t.Fatalf("失败消息应携带日志尾部: %s", result.Message)
	}
	if len(result.Message) > 4096 {
		t.Fatalf("失败消息应保持精简: %d", len(result.Message))
	}
}

// A Job that never finishes must time out with TIMEOUT instead of hanging.
func TestRunBackupJobTimeout(t *testing.T) {
	spec := backupBaseSpec()
	spec.PollInterval = 5 * time.Millisecond
	spec.Timeout = 80 * time.Millisecond
	client := backupTestClientset(t)
	result := RunBackupJob(context.Background(), client, spec)
	if result.OK || result.ErrorCode != "TIMEOUT" {
		t.Fatalf("未完成Job应返回TIMEOUT: %+v", result)
	}
	if result.JobName == "" {
		t.Fatal("TIMEOUT结果应携带Job名便于清理")
	}
}

// backupJobName must sanitize hostile record IDs into DNS1123-safe names and
// keep the total length within the 63-character label limit.
func TestBackupJobNameSanitization(t *testing.T) {
	name := backupJobName(BackupActionBackup, "REC/01 AB$$weird")
	if len(validation.IsDNS1123Label(name)) != 0 {
		t.Fatalf("清洗后的Job名应满足DNS1123: %q", name)
	}
	if !strings.HasPrefix(name, "yumme-backup-rec-01-ab-weird-") {
		t.Fatalf("Job名应清洗并保留记录标识: %q", name)
	}
	long := backupJobName(BackupActionRestore, strings.Repeat("a", 120))
	if len(long) > 63 || len(validation.IsDNS1123Label(long)) != 0 || !strings.HasPrefix(long, "yumme-restore-") {
		t.Fatalf("超长记录ID应截断到63字符: %d %q", len(long), long)
	}
	empty := backupJobName(BackupActionBackup, "///")
	if len(validation.IsDNS1123Label(empty)) != 0 || len(empty) > 63 {
		t.Fatalf("全非法记录ID应回退哈希并保持合法: %q", empty)
	}
}

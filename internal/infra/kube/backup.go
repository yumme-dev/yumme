// backup 在目标空间命名空间（prod-<slug>）内执行数据库备份/恢复的一次性K8s Job：
// 双容器流水线（dump/transfer 或 transfer/restore）共享有界 emptyDir，凭据放在
// 挂载到 Job 的临时 Secret 里，完成后 Job 与 Secret（经 controller OwnerReference）
// 一起被GC。POSTGRES/MYSQL 的 dump/restore 容器直接使用用户应用的数据库镜像自带
// 的 pg_dump/mysqldump 等工具；Redis 与跨容器传输统一由 worker 镜像内的纯标准库
// `yumme-worker backup-transfer` 子命令完成，不依赖 curl 或第三方客户端。
package kube

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

// 备份动作与引擎是控制面下发命令里的固定字符串，这里集中定义避免裸字符串漂移。
const (
	BackupActionBackup  = "BACKUP"
	BackupActionRestore = "RESTORE"

	BackupEnginePostgres = "POSTGRES"
	BackupEngineMySQL    = "MYSQL"
	BackupEngineRedis    = "REDIS"

	// backupJobTTLSeconds lets operators inspect a finished backup Job for an
	// hour before the API server GCs it (and, via the controller
	// OwnerReference, its credential Secret).
	backupJobTTLSeconds = int32(3600)
	// backupJobBackoffLimit retries a transiently failing backup once before
	// the Job fails for good.
	backupJobBackoffLimit = int32(1)
	// backupWorkSizeLimit bounds the shared dump directory so a runaway dump
	// cannot fill the node disk.
	backupWorkSizeLimit = "2Gi"

	backupAuthVolumeName = "auth"
	backupAuthMountPath  = "/run/backup-auth"
	backupWorkVolumeName = "work"
	backupWorkMountPath  = "/backup-work"
	backupDumpFilePath   = backupWorkMountPath + "/dump.bin"
	backupDumpReadyPath  = backupWorkMountPath + "/.dump-done"
	backupDumpFailedPath = backupWorkMountPath + "/.dump-failed"
	// backupHelperBinary is the yumme-worker path inside the platform worker
	// image (see deploy/worker.Dockerfile).
	backupHelperBinary = "/usr/local/bin/yumme-worker"

	defaultBackupTimeout      = 25 * time.Minute
	defaultBackupPollInterval = 2 * time.Second
)

// BackupJobSpec 描述一次数据库备份/恢复 Job 的全部输入；凭据只进临时Secret，
// 不出现在任何容器命令行或环境变量里。
type BackupJobSpec struct {
	TaskID, RecordID, Action, Namespace, AppName, Engine, DBImage, HelperImage, TargetHost string
	TargetPort                                                                             int32
	DBUsername                                                                             string
	DBPassword                                                                             []byte
	DBName, TransferURL, TransferToken, ExpectedSHA256                                     string
	CABundle                                                                               []byte
	PollInterval                                                                           time.Duration
	Timeout                                                                                time.Duration
}

// BackupJobResult 是控制面可见的执行证据：错误码沿用控制面网关的字符串约定。
type BackupJobResult struct {
	OK        bool
	JobName   string
	ErrorCode string
	Message   string
}

// 系统命名空间绝不允许承载备份Job：备份/恢复会直连其中数据库并写大量临时数据。
var backupForbiddenNamespaces = map[string]bool{
	"kube-system": true, "kube-public": true, "kube-node-lease": true,
	"yumme-system": true, "yumme-build": true, "yumme-runtime": true,
}

var backupJobNameInvalidRunes = regexp.MustCompile(`[^a-z0-9-]+`)

func (s BackupJobSpec) withDefaults() BackupJobSpec {
	if s.PollInterval <= 0 {
		s.PollInterval = defaultBackupPollInterval
	}
	if s.Timeout <= 0 {
		s.Timeout = defaultBackupTimeout
	}
	return s
}

// port 只用于连库：控制面显式下发端口，缺省回退各引擎的默认端口。
func (s BackupJobSpec) port() int32 {
	if s.TargetPort > 0 {
		return s.TargetPort
	}
	switch s.Engine {
	case BackupEnginePostgres:
		return 5432
	case BackupEngineMySQL:
		return 3306
	default:
		return 6379
	}
}

func (s BackupJobSpec) validate() error {
	switch s.Action {
	case BackupActionBackup, BackupActionRestore:
	default:
		return fmt.Errorf("%w: Action 必须是 BACKUP 或 RESTORE", ErrInvalid)
	}
	switch s.Engine {
	case BackupEnginePostgres, BackupEngineMySQL, BackupEngineRedis:
	default:
		return fmt.Errorf("%w: Engine 必须是 POSTGRES、MYSQL 或 REDIS", ErrInvalid)
	}
	if s.RecordID == "" {
		return fmt.Errorf("%w: RecordID 必填", ErrInvalid)
	}
	if s.Namespace == "" || len(validation.IsDNS1123Label(s.Namespace)) != 0 {
		return fmt.Errorf("%w: Namespace 必须是合法DNS标签", ErrInvalid)
	}
	if backupForbiddenNamespaces[s.Namespace] {
		return fmt.Errorf("%w: 禁止在系统命名空间 %s 执行备份Job", ErrInvalid, s.Namespace)
	}
	// Backup/restore Jobs may only target valid environment-scoped runtime
	// namespaces (<env_slug>-<space_slug>), rejecting system, build, and
	// arbitrary namespaces.
	if !ValidRuntimeNamespace(s.Namespace) {
		return fmt.Errorf("%w: backup namespace must be a valid <env>-<space> runtime namespace", ErrInvalid)
	}
	if s.TargetHost == "" {
		return fmt.Errorf("%w: TargetHost 必填", ErrInvalid)
	}
	if s.TransferURL == "" {
		return fmt.Errorf("%w: TransferURL 必填", ErrInvalid)
	}
	if len(s.TransferToken) == 0 {
		return fmt.Errorf("%w: TransferToken 必填", ErrInvalid)
	}
	if s.HelperImage == "" {
		return fmt.Errorf("%w: HelperImage 必填", ErrInvalid)
	}
	if s.Engine == BackupEnginePostgres || s.Engine == BackupEngineMySQL {
		if s.DBImage == "" || s.DBUsername == "" || s.DBName == "" {
			return fmt.Errorf("%w: 数据库镜像/用户/库名必填", ErrInvalid)
		}
	}
	// 临时Secret体量上限：与构建凭据同样的65536字节单值约束，CA捆绑包放宽到256KiB。
	if len(s.TransferToken) > 64<<10 || len(s.DBPassword) > 64<<10 || len(s.CABundle) > 256<<10 {
		return fmt.Errorf("%w: 临时Secret过大", ErrInvalid)
	}
	return nil
}

// backupJobName 派生 "yumme-backup-<sanitized-record-id>-<rand6>"：记录ID先做
// DNS1123 清洗，超长截断，随机后缀保证重试永不同名；整体不超过63字符。
func backupJobName(action, recordID string) string {
	prefix := "yumme-backup"
	if action == BackupActionRestore {
		prefix = "yumme-restore"
	}
	base := backupJobNameInvalidRunes.ReplaceAllString(strings.ToLower(recordID), "-")
	base = strings.Trim(base, "-")
	if base == "" {
		base = shortHash(recordID)
	}
	random := make([]byte, 3)
	if _, err := rand.Read(random); err != nil {
		random = []byte(shortHash(recordID)[:6])
	} else {
		random = []byte(hex.EncodeToString(random))
	}
	maxBase := 63 - len(prefix) - 1 - len(random) - 1
	if len(base) > maxBase {
		base = strings.Trim(base[:maxBase], "-")
	}
	return prefix + "-" + base + "-" + string(random)
}

// backupObjects 构造 Job 与临时凭据 Secret（不含 OwnerReference；RunBackupJob
// 在 Job 落地拿到 UID 后再补上，与 build.go 的顺序一致）。
func backupObjects(spec BackupJobSpec) (*batchv1.Job, *corev1.Secret) {
	labels := map[string]string{LabelManaged: "worker", LabelOperation: strings.ToLower(spec.Action), LabelApplication: spec.AppName}
	jobName := backupJobName(spec.Action, spec.RecordID)

	secretData := map[string][]byte{
		"token":       []byte(spec.TransferToken),
		"db-password": slices.Clone(spec.DBPassword),
	}
	authItems := []corev1.KeyToPath{{Key: "token", Path: "token"}, {Key: "db-password", Path: "db-password"}}
	if len(spec.CABundle) > 0 {
		secretData["ca-bundle.crt"] = slices.Clone(spec.CABundle)
		authItems = append(authItems, corev1.KeyToPath{Key: "ca-bundle.crt", Path: "ca-bundle.crt"})
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: jobName + "-auth", Namespace: spec.Namespace, Labels: copyLabels(labels)}, Type: corev1.SecretTypeOpaque, Immutable: ptr(true), Data: secretData}

	workVolume := corev1.Volume{Name: backupWorkVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(resource.MustParse(backupWorkSizeLimit))}}}
	authVolume := corev1.Volume{Name: backupAuthVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret.Name, DefaultMode: ptr(int32(0o400)), Items: authItems}}}
	authMount := corev1.VolumeMount{Name: backupAuthVolumeName, MountPath: backupAuthMountPath, ReadOnly: true}
	workMount := corev1.VolumeMount{Name: backupWorkVolumeName, MountPath: backupWorkMountPath}

	hardening := &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	transferEnv := []corev1.EnvVar(nil)
	if len(spec.CABundle) > 0 {
		// 自签/私有CA经 Secret 文件交给 Go 标准库 crypto/x509（SSL_CERT_FILE），传输容器自动信任。
		transferEnv = []corev1.EnvVar{{Name: "SSL_CERT_FILE", Value: backupAuthMountPath + "/ca-bundle.crt"}}
	}
	dbEnv := []corev1.EnvVar{
		{Name: "DB_HOST", Value: spec.TargetHost},
		{Name: "DB_PORT", Value: strconv.FormatInt(int64(spec.port()), 10)},
		{Name: "DB_USER", Value: spec.DBUsername},
		{Name: "DB_NAME", Value: spec.DBName},
	}

	// Commands only reference mounted Secret files and non-secret env vars so
	// credentials never appear in pod specs. Both BACKUP stages run as peer main
	// containers (so the Pod reaches Phase=Running immediately and CNI
	// NetworkPolicies like k3s kube-router include the Pod IP in same-namespace
	// ipsets) coordinated via .dump-done/.dump-failed marker files, and DB
	// clients retry briefly until CNI ipset sync completes.
	pgWait := `i=0; while [ "$i" -lt 20 ]; do pg_isready -h "$DB_HOST" -p "$DB_PORT" -t 2 >/dev/null 2>&1 && break; i=$((i+1)); sleep 1; done`
	myWait := `i=0; while [ "$i" -lt 20 ]; do mysqladmin ping -h "$DB_HOST" -P "$DB_PORT" -u "$DB_USER" --connect-timeout=2 >/dev/null 2>&1 && break; i=$((i+1)); sleep 1; done`
	dumpFailTrap := `trap 'rc=$?; if [ "$rc" -ne 0 ]; then : > ` + backupDumpFailedPath + `; fi' EXIT`

	pgDumpScript := dumpFailTrap + `; export PGPASSWORD="$(cat /run/backup-auth/db-password)"; ` + pgWait + `; pg_dump -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" -Fc -Z6 -f ` + backupDumpFilePath + `; : > ` + backupDumpReadyPath
	pgRestoreScript := `export PGPASSWORD="$(cat /run/backup-auth/db-password)"; ` + pgWait + `; exec pg_restore -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" --clean --if-exists --no-owner ` + backupDumpFilePath
	myDumpScript := dumpFailTrap + `; export MYSQL_PWD="$(cat /run/backup-auth/db-password)"; ` + myWait + `; mysqldump -h "$DB_HOST" -P "$DB_PORT" -u "$DB_USER" --single-transaction --routines --triggers --no-tablespaces "$DB_NAME" | gzip -c > ` + backupDumpFilePath + `; : > ` + backupDumpReadyPath
	myRestoreScript := `export MYSQL_PWD="$(cat /run/backup-auth/db-password)"; ` + myWait + `; gunzip -c ` + backupDumpFilePath + ` | mysql -h "$DB_HOST" -P "$DB_PORT" -u "$DB_USER" "$DB_NAME"`

	helperUpload := []string{backupHelperBinary, "backup-transfer", "upload", "--url", spec.TransferURL, "--token-file", backupAuthMountPath + "/token", "--file", backupDumpFilePath, "--wait-ready", backupDumpReadyPath, "--fail-marker", backupDumpFailedPath}
	helperDownload := []string{backupHelperBinary, "backup-transfer", "download", "--url", spec.TransferURL, "--token-file", backupAuthMountPath + "/token", "--file", backupDumpFilePath}
	if strings.TrimSpace(spec.ExpectedSHA256) != "" {
		helperDownload = append(helperDownload, "--expected-sha256", strings.ToLower(strings.TrimSpace(spec.ExpectedSHA256)))
	}
	redisDumpArgs := []string{backupHelperBinary, "backup-transfer", "redis-dump", "--host", spec.TargetHost, "--port", strconv.FormatInt(int64(spec.port()), 10), "--password-file", backupAuthMountPath + "/db-password", "--file", backupDumpFilePath, "--ready-marker", backupDumpReadyPath, "--fail-marker", backupDumpFailedPath}
	redisRestoreArgs := []string{backupHelperBinary, "backup-transfer", "redis-restore", "--host", spec.TargetHost, "--port", strconv.FormatInt(int64(spec.port()), 10), "--password-file", backupAuthMountPath + "/db-password", "--file", backupDumpFilePath}

	newHelper := func(name string, args []string) corev1.Container {
		return corev1.Container{Name: name, Image: spec.HelperImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: args, SecurityContext: hardening.DeepCopy(), Env: transferEnv, VolumeMounts: []corev1.VolumeMount{workMount, authMount}, TerminationMessagePath: "/dev/termination-log", TerminationMessagePolicy: corev1.TerminationMessageReadFile}
	}
	newDB := func(name, script string) corev1.Container {
		return corev1.Container{Name: name, Image: spec.DBImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"sh", "-ec", script}, SecurityContext: hardening.DeepCopy(), Env: dbEnv, VolumeMounts: []corev1.VolumeMount{workMount, authMount}, TerminationMessagePath: "/dev/termination-log", TerminationMessagePolicy: corev1.TerminationMessageReadFile}
	}

	var initContainers, containers []corev1.Container
	switch {
	case spec.Engine == BackupEnginePostgres && spec.Action == BackupActionBackup:
		containers = []corev1.Container{newDB("dump", pgDumpScript), newHelper("transfer", helperUpload)}
	case spec.Engine == BackupEnginePostgres && spec.Action == BackupActionRestore:
		initContainers = []corev1.Container{newHelper("transfer", helperDownload)}
		containers = []corev1.Container{newDB("restore", pgRestoreScript)}
	case spec.Engine == BackupEngineMySQL && spec.Action == BackupActionBackup:
		containers = []corev1.Container{newDB("dump", myDumpScript), newHelper("transfer", helperUpload)}
	case spec.Engine == BackupEngineMySQL && spec.Action == BackupActionRestore:
		initContainers = []corev1.Container{newHelper("transfer", helperDownload)}
		containers = []corev1.Container{newDB("restore", myRestoreScript)}
	case spec.Engine == BackupEngineRedis && spec.Action == BackupActionBackup:
		containers = []corev1.Container{newHelper("dump", redisDumpArgs), newHelper("transfer", helperUpload)}
	case spec.Engine == BackupEngineRedis && spec.Action == BackupActionRestore:
		initContainers = []corev1.Container{newHelper("transfer", helperDownload)}
		containers = []corev1.Container{newHelper("restore", redisRestoreArgs)}
	}

	podSpec := corev1.PodSpec{
		AutomountServiceAccountToken: ptr(false),
		EnableServiceLinks:           ptr(false),
		RestartPolicy:                corev1.RestartPolicyNever,
		SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(10001)), RunAsGroup: ptr(int64(10001)), FSGroup: ptr(int64(10001)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Volumes:                      []corev1.Volume{workVolume, authVolume},
		InitContainers:               initContainers,
		Containers:                   containers,
	}
	spec = spec.withDefaults()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: spec.Namespace, Labels: copyLabels(labels)}, Spec: batchv1.JobSpec{BackoffLimit: ptr(backupJobBackoffLimit), TTLSecondsAfterFinished: ptr(backupJobTTLSeconds), ActiveDeadlineSeconds: ptr(int64(spec.Timeout.Seconds())), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: copyLabels(labels)}, Spec: podSpec}}}
	return job, secret
}

// RunBackupJob 创建备份/恢复Job并阻塞到终态。与 build.go 相同的顺序：先建 Job
// 拿到 UID，再建带 controller OwnerReference 的临时Secret（kubelet 会等待挂载
// 的Secret出现，重试路径同样能补建丢失的Secret）；Secret随TTL到期的Job一起GC。
func RunBackupJob(ctx context.Context, client kubernetes.Interface, spec BackupJobSpec) BackupJobResult {
	if client == nil {
		return BackupJobResult{ErrorCode: "INVALID_ARGUMENT", Message: "Kubernetes client is required"}
	}
	if err := spec.validate(); err != nil {
		return BackupJobResult{ErrorCode: "INVALID_ARGUMENT", Message: err.Error()}
	}
	spec = spec.withDefaults()
	job, secret := backupObjects(spec)
	created, err := client.BatchV1().Jobs(spec.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return BackupJobResult{JobName: job.Name, ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("create backup Job: %v", err)}
	}
	secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: created.Name, UID: created.UID, Controller: ptr(true), BlockOwnerDeletion: ptr(true)}}
	if _, err := client.CoreV1().Secrets(spec.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		// 没有凭据Secret的Job永远跑不起来：尽力删掉，避免悬挂到ActiveDeadline。
		_ = client.BatchV1().Jobs(spec.Namespace).Delete(ctx, created.Name, metav1.DeleteOptions{})
		return BackupJobResult{JobName: created.Name, ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("create backup auth Secret: %v", err)}
	}

	deadline := time.Now().Add(spec.Timeout)
	for {
		current, err := client.BatchV1().Jobs(spec.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err == nil {
			if backupJobComplete(current) {
				return BackupJobResult{OK: true, JobName: current.Name}
			}
			if backupJobFailed(current) {
				message := fmt.Sprintf("backup Job %s failed", current.Name)
				if tail := backupFailedPodLogs(ctx, client, spec.Namespace, current.Name); tail != "" {
					message += ": " + tail
				}
				return BackupJobResult{JobName: current.Name, ErrorCode: "JOB_FAILED", Message: message}
			}
		}
		if ctx.Err() != nil {
			return BackupJobResult{JobName: created.Name, ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("backup Job %s interrupted: %v", created.Name, ctx.Err())}
		}
		if time.Now().After(deadline) {
			return BackupJobResult{JobName: created.Name, ErrorCode: "TIMEOUT", Message: fmt.Sprintf("backup Job %s did not finish within %s", created.Name, spec.Timeout)}
		}
		timer := time.NewTimer(spec.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return BackupJobResult{JobName: created.Name, ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("backup Job %s interrupted: %v", created.Name, ctx.Err())}
		case <-timer.C:
		}
	}
}

func backupJobComplete(job *batchv1.Job) bool {
	if job.Status.Succeeded >= 1 {
		return true
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func backupJobFailed(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// backupFailedPodLogs 尽力读取失败Pod（init容器优先）日志的末尾2KiB用于诊断；
// 任何读取失败都不改变Job结果。
func backupFailedPodLogs(ctx context.Context, client kubernetes.Interface, namespace, jobName string) string {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + jobName})
	if err != nil || len(pods.Items) == 0 {
		return ""
	}
	pod := &pods.Items[0]
	failedContainer := ""
	for _, status := range pod.Status.InitContainerStatuses {
		if status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
			failedContainer = status.Name
			break
		}
	}
	if failedContainer == "" {
		// Prefer surfacing the database container (dump/restore) error over a
		// secondary transfer container that exited due to the fail marker.
		for _, status := range pod.Status.ContainerStatuses {
			if status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
				if failedContainer == "" || status.Name == "dump" || status.Name == "restore" {
					failedContainer = status.Name
				}
			}
		}
	}
	if failedContainer == "" && len(pod.Spec.Containers) > 0 {
		failedContainer = pod.Spec.Containers[0].Name
	}
	if failedContainer == "" {
		return ""
	}
	logRequest := client.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: failedContainer})
	raw, err := logRequest.Do(ctx).Raw()
	if err != nil {
		return ""
	}
	if len(raw) > 2048 {
		raw = raw[len(raw)-2048:]
	}
	return strings.TrimSpace(string(raw))
}

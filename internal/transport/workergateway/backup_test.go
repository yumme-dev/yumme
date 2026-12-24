package workergateway

import (
	"context"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/backup"
)

// fakeBackupBackend records the gateway's claim parameters and completions
// and hands out one canned dispatch on the first claim.
type fakeBackupBackend struct {
	mu                 sync.Mutex
	dispatches         []backup.WorkerDispatch
	claimClusterID     string
	claimLimit         int
	claimCalls         int
	completions        []backup.TaskCompletion
	completionClusters []string
}

func (f *fakeBackupBackend) ClaimPending(_ context.Context, clusterID string, limit int) ([]backup.WorkerDispatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimClusterID, f.claimLimit, f.claimCalls = clusterID, limit, f.claimCalls+1
	if len(f.dispatches) == 0 {
		return nil, nil
	}
	pending := f.dispatches
	f.dispatches = nil
	return pending, nil
}

func (f *fakeBackupBackend) CompleteTask(_ context.Context, clusterID string, completion backup.TaskCompletion) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completionClusters = append(f.completionClusters, clusterID)
	f.completions = append(f.completions, completion)
	return nil
}

func (f *fakeBackupBackend) claimSnapshot() (clusterID string, limit, calls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claimClusterID, f.claimLimit, f.claimCalls
}

func (f *fakeBackupBackend) completionSnapshot() ([]backup.TaskCompletion, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]backup.TaskCompletion(nil), f.completions...), append([]string(nil), f.completionClusters...)
}

func (f *fakeBackupBackend) completionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.completions)
}

// 领取排队任务必须逐字段映射为 WorkerBackupCommand（含从 PublicBaseURL 解析的
// transfer_url），worker 回执 BackupResult 必须以连接身份落回 CompleteTask。
func TestBackupClaimDispatchesCommandAndCompletesResult(t *testing.T) {
	backend := &fakeBackupBackend{dispatches: []backup.WorkerDispatch{{
		TaskID: "task-1", RecordID: "501", Action: backup.ActionBackup,
		WorkspaceID: "201", ApplicationID: "301", EnvironmentSlug: "staging", SpaceSlug: "space", AppName: "one",
		Engine: "POSTGRES", ImageRef: "docker.io/library/postgres:18-alpine",
		TargetHost: "one-default.prod.svc.cluster.local", TargetPort: 5432,
		DBUsername: "yumme", DBPassword: []byte("secret-password"), DBName: "app",
		TransferPath: backup.TransferUploadPath, TransferToken: "grant-token",
		ExpectedSHA256: "", DeadlineUnix: time.Now().Add(30 * time.Minute).Unix(),
	}}}
	env := setupTLS(t, func(config *Config) { config.Backups = backend; config.PublicBaseURL = "https://backup.example.com/" })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	var command *platformv1.WorkerBackupCommand
	for command == nil {
		message, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		command = message.GetBackupCommand()
	}
	claimNode, claimLimit, claimCalls := backend.claimSnapshot()
	if claimNode != env.identity.ClusterID || claimLimit != maxBackupClaimsPerScheduleTick || claimCalls < 1 {
		t.Fatalf("领取参数不正确: node=%q limit=%d calls=%d", claimNode, claimLimit, claimCalls)
	}
	if command.TaskId != "task-1" || command.RecordId != "501" || command.Action != backup.ActionBackup {
		t.Fatalf("任务标识未逐字映射: %+v", command)
	}
	if command.WorkspaceId != "201" || command.ApplicationId != "301" || command.SpaceSlug != "space" || command.AppName != "one" || command.EnvironmentSlug != "staging" {
		t.Fatalf("应用定位未逐字映射: %+v", command)
	}
	if command.Engine != "POSTGRES" || command.ImageRef != "docker.io/library/postgres:18-alpine" || command.TargetHost != "one-default.prod.svc.cluster.local" || command.TargetPort != 5432 {
		t.Fatalf("目标与镜像未逐字映射: %+v", command)
	}
	if command.DbUsername != "yumme" || string(command.DbPassword) != "secret-password" || command.DbName != "app" {
		t.Fatalf("数据库凭据未逐字映射: %+v", command)
	}
	if command.TransferUrl != "https://backup.example.com"+backup.TransferUploadPath || command.TransferToken != "grant-token" || command.DeadlineUnix == 0 {
		t.Fatalf("传输授权或截止时间不完整: %+v", command)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BackupResult{BackupResult: &platformv1.WorkerBackupResult{TaskId: "task-1", RecordId: "501", Action: backup.ActionBackup, Ok: true, SizeBytes: 4096, Sha256: "abc123"}}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return backend.completionCount() > 0 })
	completions, completionClusters := backend.completionSnapshot()
	if len(completions) != 1 || len(completionClusters) != 1 {
		t.Fatalf("完成回执数量不正确: %+v", completions)
	}
	if completionClusters[0] != env.identity.ClusterID {
		t.Fatalf("完成回执节点身份不正确: %q", completionClusters[0])
	}
	done := completions[0]
	if done.RecordID != "501" || done.Action != backup.ActionBackup || !done.OK || done.SizeBytes != 4096 || done.SHA256 != "abc123" {
		t.Fatalf("完成回执未逐字映射: %+v", done)
	}
}

// 未装配备份后端时，BackupResult 属于协议违规，必须断流而不是静默丢弃。
func TestBackupResultWithoutBackendKillsStream(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BackupResult{BackupResult: &platformv1.WorkerBackupResult{TaskId: "task", RecordId: "1", Action: backup.ActionBackup}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); err == nil {
		t.Fatal("未装配备份后端时结果帧未断流")
	}
}

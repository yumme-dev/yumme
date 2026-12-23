package workerclient

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func backupOpsTestClient(callback func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult) *WorkerClient {
	return &WorkerClient{config: WorkerConfig{Backup: callback}, active: map[string]bool{}}
}

func awaitBackupEnvelope(t *testing.T, outbound chan *platformv1.WorkerEnvelope) *platformv1.WorkerBackupResult {
	t.Helper()
	select {
	case envelope := <-outbound:
		result := envelope.GetBackupResult()
		if result == nil {
			t.Fatalf("应回 BackupResult: %+v", envelope.Payload)
		}
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("未收到备份结果")
		return nil
	}
}

// A backup command is cloned, relayed to the callback and answered with the
// result under the command's own identity.
func TestHandleBackupCommandRunsCallback(t *testing.T) {
	received := make(chan string, 1)
	client := backupOpsTestClient(func(_ context.Context, cmd *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
		received <- cmd.RecordId
		return &platformv1.WorkerBackupResult{Ok: true, SizeBytes: 42}
	})
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-1", RecordId: "rec-1", Action: "BACKUP"}, outbound)
	result := awaitBackupEnvelope(t, outbound)
	if !result.Ok || result.TaskId != "task-1" || result.RecordId != "rec-1" || result.Action != "BACKUP" || result.SizeBytes != 42 {
		t.Fatalf("应回带命令身份并携带回调结果: %+v", result)
	}
	if got := <-received; got != "rec-1" {
		t.Fatalf("回调应收到记录ID: %s", got)
	}
}

// Missing result fields are backfilled from the command; a nil callback
// response or a nil callback answer UNAVAILABLE; commands without a task id
// are dropped without any outbound message.
func TestHandleBackupCommandDegradations(t *testing.T) {
	t.Run("nil callback answers UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-2"}, outbound)
		if result := awaitBackupEnvelope(t, outbound); result.ErrorCode != "UNAVAILABLE" || result.TaskId != "task-2" {
			t.Fatalf("nil回调应回UNAVAILABLE并回带task id: %+v", result)
		}
	})
	t.Run("nil callback response is normalized", func(t *testing.T) {
		client := backupOpsTestClient(func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult { return nil })
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-3", RecordId: "rec-3", Action: "RESTORE"}, outbound)
		result := awaitBackupEnvelope(t, outbound)
		if result.ErrorCode != "UNAVAILABLE" || result.TaskId != "task-3" || result.RecordId != "rec-3" || result.Action != "RESTORE" {
			t.Fatalf("nil响应应归一化并回带身份: %+v", result)
		}
	})
	t.Run("partial response keeps callback fields and backfills identity", func(t *testing.T) {
		client := backupOpsTestClient(func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
			return &platformv1.WorkerBackupResult{ErrorCode: "JOB_FAILED", Message: "dump failed"}
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-4", RecordId: "rec-4", Action: "BACKUP"}, outbound)
		result := awaitBackupEnvelope(t, outbound)
		if result.ErrorCode != "JOB_FAILED" || result.TaskId != "task-4" || result.RecordId != "rec-4" {
			t.Fatalf("部分响应应保留错误码并回填身份: %+v", result)
		}
	})
	t.Run("missing task id is dropped", func(t *testing.T) {
		client := backupOpsTestClient(func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
			t.Fatal("无task id的命令不应触达回调")
			return nil
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{RecordId: "rec-5"}, outbound)
		select {
		case envelope := <-outbound:
			t.Fatalf("无task id的命令不应产生任何回复: %+v", envelope.Payload)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// Concurrency is bounded at 4: the fifth concurrent command answers BUSY
// immediately instead of queueing behind the running backups.
func TestHandleBackupCommandBoundedConcurrency(t *testing.T) {
	gate := make(chan struct{})
	var running atomic.Int32
	client := backupOpsTestClient(func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
		running.Add(1)
		<-gate
		return &platformv1.WorkerBackupResult{Ok: true}
	})
	outbound := make(chan *platformv1.WorkerEnvelope, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 4; i++ {
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: fmt.Sprintf("task-%d", i), RecordId: "rec", Action: "BACKUP"}, outbound)
	}
	deadline := time.Now().Add(2 * time.Second)
	for running.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if running.Load() != 4 {
		t.Fatalf("应有4个并发备份在执行: %d", running.Load())
	}
	client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-busy", RecordId: "rec", Action: "BACKUP"}, outbound)
	if result := awaitBackupEnvelope(t, outbound); result.ErrorCode != "BUSY" || result.TaskId != "task-busy" {
		t.Fatalf("第5个并发命令应立即回BUSY: %+v", result)
	}
	close(gate)
	finished := make(map[string]bool, 4)
	for i := 0; i < 4; i++ {
		result := awaitBackupEnvelope(t, outbound)
		if !result.Ok {
			t.Fatalf("释放后应收到完成结果: %+v", result)
		}
		finished[result.TaskId] = true
	}
	for i := 0; i < 4; i++ {
		if !finished[fmt.Sprintf("task-%d", i)] {
			t.Fatalf("并发结果应覆盖全部task id（到达顺序无关）: %v", finished)
		}
	}
	// A freed slot accepts new work again.
	client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-after", RecordId: "rec", Action: "RESTORE"}, outbound)
	if result := awaitBackupEnvelope(t, outbound); !result.Ok || result.TaskId != "task-after" {
		t.Fatalf("释放槽位后应接受新命令: %+v", result)
	}
}

// The control plane's absolute deadline is honored but capped at 30 minutes;
// a deadline already in the past hands the callback an expired context so the
// task fails fast instead of starting a doomed Job.
func TestHandleBackupCommandDeadlineHandling(t *testing.T) {
	t.Run("far-future deadline is capped", func(t *testing.T) {
		deadlineSeen := make(chan time.Time, 1)
		client := backupOpsTestClient(func(ctx context.Context, _ *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
			deadline, _ := ctx.Deadline()
			deadlineSeen <- deadline
			return &platformv1.WorkerBackupResult{Ok: true}
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-6", DeadlineUnix: time.Now().Add(6 * time.Hour).Unix()}, outbound)
		if result := awaitBackupEnvelope(t, outbound); !result.Ok {
			t.Fatalf("应正常完成: %+v", result)
		}
		select {
		case deadline := <-deadlineSeen:
			if remaining := time.Until(deadline); remaining <= 0 || remaining > backupCommandTimeout+5*time.Second {
				t.Fatalf("deadline应被截到约30分钟: %s", remaining)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("回调未执行")
		}
	})
	t.Run("past deadline expires the run context", func(t *testing.T) {
		errSeen := make(chan error, 1)
		client := backupOpsTestClient(func(ctx context.Context, _ *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult {
			errSeen <- ctx.Err()
			return &platformv1.WorkerBackupResult{Ok: false, ErrorCode: "DEADLINE_EXCEEDED"}
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBackupCommand(ctx, &platformv1.WorkerBackupCommand{TaskId: "task-7", DeadlineUnix: time.Now().Add(-time.Second).Unix()}, outbound)
		if result := awaitBackupEnvelope(t, outbound); result.Ok || result.ErrorCode != "DEADLINE_EXCEEDED" {
			t.Fatalf("过期deadline应快速失败: %+v", result)
		}
		select {
		case err := <-errSeen:
			if err != context.DeadlineExceeded {
				t.Fatalf("回调应收到已过期的context: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("回调未执行")
		}
	})
}

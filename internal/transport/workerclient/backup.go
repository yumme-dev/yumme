package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// maxConcurrentBackups bounds concurrent database backup/restore Jobs:
	// each one streams a full dump between the cluster and the control plane,
	// so a small semaphore keeps a batch of commands from saturating the node.
	maxConcurrentBackups = 4
	// backupCommandTimeout caps one backup/restore round trip (Job create +
	// dump + transfer + poll) even when the control plane sends a generous
	// deadline; the Job's own ActiveDeadlineSeconds terminates the Job too.
	backupCommandTimeout = 30 * time.Minute
)

// handleBackupCommand runs one database backup/restore command relayed over
// the worker mTLS stream and answers with the WorkerBackupResult envelope.
// Execution runs in a goroutine bounded by backupSem so the receive loop
// never blocks; a nil callback answers UNAVAILABLE and a command without a
// task id is dropped (nothing to correlate). A command arriving while four
// backups are already running answers BUSY immediately instead of queueing.
func (c *WorkerClient) handleBackupCommand(ctx context.Context, command *platformv1.WorkerBackupCommand, outbound chan<- *platformv1.WorkerEnvelope) {
	if command == nil || command.TaskId == "" {
		return
	}
	copied := proto.Clone(command).(*platformv1.WorkerBackupCommand)
	sendResult := func(result *platformv1.WorkerBackupResult) {
		if result == nil {
			result = &platformv1.WorkerBackupResult{TaskId: copied.TaskId, RecordId: copied.RecordId, Action: copied.Action, ErrorCode: "UNAVAILABLE"}
		}
		if result.TaskId == "" {
			result.TaskId = copied.TaskId
		}
		if result.RecordId == "" {
			result.RecordId = copied.RecordId
		}
		if result.Action == "" {
			result.Action = copied.Action
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BackupResult{BackupResult: result}}:
		}
	}
	if c.config.Backup == nil {
		go sendResult(&platformv1.WorkerBackupResult{ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.backupSem == nil {
		c.backupSem = make(chan struct{}, maxConcurrentBackups)
	}
	sem := c.backupSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResult(&platformv1.WorkerBackupResult{ErrorCode: "BUSY", Message: "maximum concurrent backups already running"})
		return
	}

	go func() {
		defer func() { <-sem }()
		// The control plane's absolute deadline bounds the run, capped at
		// backupCommandTimeout; parent cancellation still propagates.
		runCtx := ctx
		if copied.DeadlineUnix > 0 {
			deadline := time.Unix(copied.DeadlineUnix, 0)
			if capped := time.Now().Add(backupCommandTimeout); deadline.After(capped) {
				deadline = capped
			}
			deadlineCtx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			runCtx = deadlineCtx
		}
		sendResult(c.config.Backup(runCtx, copied))
	}()
}

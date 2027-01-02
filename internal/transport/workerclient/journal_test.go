package workerclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

func journalDirectory(t *testing.T) string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	return directory
}

func waitUntil(t *testing.T, fn func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !fn() {
		select {
		case <-ctx.Done():
			t.Fatal("等待条件超时")
		case <-ticker.C:
		}
	}
}

func TestJournalFsyncReplayAckAndConflictingSequence(t *testing.T) {
	directory := journalDirectory(t)
	journal, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	event := &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: &platformv1.WorkerBuildEvent{AttemptId: "attempt", Kind: "SUCCEEDED", Digest: "sha256:known"}}}
	if err := journal.append(event); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, "journal.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("journal权限=%v,%v", info, err)
	}
	restarted, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	pending, err := restarted.pending()
	if err != nil || len(pending) != 1 || pending[0].GetBuildEvent().Kind != "SUCCEEDED" || pending[0].GetBuildEvent().Seq != 1 {
		t.Fatalf("重启遗失成功=%#v,%v", pending, err)
	}
	if err := restarted.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: &platformv1.WorkerBuildEvent{AttemptId: "attempt", Seq: 1, Kind: "FAILED"}}}); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("相同序号不同内容=%v", err)
	}
	if err := restarted.ack(&platformv1.WorkerAck{Channel: "build-event", ExecutionId: "other", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	pending, _ = restarted.pending()
	if len(pending) != 1 {
		t.Fatal("跨任务ACK误删")
	}
	if err := restarted.ack(&platformv1.WorkerAck{Channel: "build-event", ExecutionId: "attempt", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	pending, _ = restarted.pending()
	if len(pending) != 0 {
		t.Fatal("ACK未清理")
	}
}
func TestJournalTruncatesLogsAndKeepsStateAndExecutionRecovery(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	journal.state.LogBytes["attempt"] = maxAttemptLogBytes - 1
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildLog{BuildLog: &platformv1.WorkerBuildLog{AttemptId: "attempt", Content: []byte("overflow")}}}); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildLog{BuildLog: &platformv1.WorkerBuildLog{AttemptId: "attempt", Content: []byte("discarded")}}}); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: &platformv1.WorkerBuildEvent{AttemptId: "attempt", Kind: "SUCCEEDED"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ := journal.pending()
	if len(pending) != 2 || !pending[0].GetBuildLog().Truncated || pending[1].GetBuildEvent().Kind != "SUCCEEDED" {
		t.Fatalf("截断阻塞关键状态=%#v", pending)
	}
	seen, done, err := journal.begin("build:attempt", "stable")
	if err != nil || seen || done {
		t.Fatal(seen, done, err)
	}
	seen, done, err = journal.begin("build:attempt", "stable")
	if err != nil || !seen || done {
		t.Fatal(seen, done, err)
	}
	if _, _, err := journal.begin("build:attempt", "changed"); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatal(err)
	}
	if err := journal.generation("app", 2); err != nil {
		t.Fatal(err)
	}
	if err := journal.generation("app", 1); !errors.Is(err, workerprotocol.ErrIdentity) {
		t.Fatal("旧generation未拒绝")
	}
}

// 控制面重投允许更换临时授权和已观察到的 Job UID，但不允许悄然改变冻结构建参数或发布配置。
func TestExecutionFingerprintsProtectImmutableSnapshotsWithoutSecrets(t *testing.T) {
	buildCommand := &platformv1.WorkerBuildCommand{AttemptId: "a", BuildId: "b", SourceSnapshotId: "source", Dockerfile: "Dockerfile", ContextPath: ".", BuildArgs: map[string]string{"MODE": "prod"}, SourceGrant: &platformv1.WorkerSourceGrant{Token: "secret-one"}, Secrets: []*platformv1.WorkerBuildSecret{{Name: "token", Value: []byte("private")}}}
	first, err := buildFingerprint(buildCommand)
	if err != nil {
		t.Fatal(err)
	}
	buildCommand.Action = "RECONCILE"
	buildCommand.JobUid = "job-uid"
	buildCommand.SourceGrant.Token = "secret-two"
	second, err := buildFingerprint(buildCommand)
	if err != nil || second != first {
		t.Fatalf("可变授权导致误拒绝: %q %q %v", first, second, err)
	}
	buildCommand.BuildArgs["MODE"] = "changed"
	second, _ = buildFingerprint(buildCommand)
	if second == first {
		t.Fatal("构建参数变化未检测")
	}
	deployment := &platformv1.WorkerDeploymentCommand{OperationId: "op", Generation: 1, Action: "DEPLOY", Config: &platformv1.RuntimeConfig{Revision: 1, Variables: []*platformv1.RuntimeVariable{{Name: "SECRET", Sensitive: true}}}, MaterializedVariables: map[string]string{"SECRET": "first"}}
	first, err = deploymentFingerprint(deployment)
	if err != nil {
		t.Fatal(err)
	}
	deployment.MaterializedVariables["SECRET"] = "second"
	second, _ = deploymentFingerprint(deployment)
	if second != first {
		t.Fatal("不应持久化敏感明文的摘要")
	}
	deployment.Config.Variables[0].Sensitive = false
	second, _ = deploymentFingerprint(deployment)
	if second == first {
		t.Fatal("敏感标志变化未检测")
	}
}

type stepExecutor struct{ calls atomic.Int64 }

func (e *stepExecutor) Build(_ context.Context, command *platformv1.WorkerBuildCommand, _ bool, out workerexec.Emitter) error {
	if e.calls.Add(1) == 1 {
		return out.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "ACCEPTED", JobUid: "job"})
	}
	return out.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "SUCCEEDED", JobUid: "job"})
}
func (e *stepExecutor) Deploy(context.Context, *platformv1.WorkerDeploymentCommand, bool, workerexec.Emitter) error {
	return nil
}

func TestExecutorCompletionRequiresTerminalEvidence(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	executor := &stepExecutor{}
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, Executor: executor, MaxExecutions: 4}, active: map[string]bool{}}
	command := &platformv1.WorkerBuildCommand{BuildId: "build", AttemptId: "attempt", NodeId: "node", WorkerId: "worker", Action: "RUN", StableJobName: "job"}
	wait := func() {
		waitUntil(t, func() bool { client.mu.Lock(); defer client.mu.Unlock(); return len(client.active) == 0 })
	}
	if err := client.startBuild(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	wait()
	if err := client.startBuild(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	wait()
	if err := client.startBuild(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	wait()
	if executor.calls.Load() != 2 {
		t.Fatalf("中间状态阻塞重试或终态被重复执行: %d", executor.calls.Load())
	}
}

type independentExecutor struct {
	started   chan struct{}
	release   chan struct{}
	canceled  atomic.Bool
	calls     atomic.Int64
	reconcile atomic.Bool
}

func (e *independentExecutor) Build(ctx context.Context, value *platformv1.WorkerBuildCommand, reconcile bool, emitter workerexec.Emitter) error {
	e.calls.Add(1)
	e.reconcile.Store(reconcile)
	if value.Action == "CANCEL" {
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: value.AttemptId, Kind: "STOPPED"})
	}
	select {
	case e.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		e.canceled.Store(true)
		return ctx.Err()
	case <-e.release:
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: value.AttemptId, Kind: "SUCCEEDED"})
	}
}
func (e *independentExecutor) Deploy(context.Context, *platformv1.WorkerDeploymentCommand, bool, workerexec.Emitter) error {
	return nil
}
func TestExecutionManagerAcceptsCancelWhileRunIsActiveAndReconcilesJournal(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	executor := &independentExecutor{started: make(chan struct{}, 1), release: make(chan struct{})}
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, Executor: executor, MaxExecutions: 4}, active: map[string]bool{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	command := &platformv1.WorkerBuildCommand{BuildId: "build", AttemptId: "attempt", NodeId: "node", WorkerId: "worker", Action: "RUN", StableJobName: "stable-job"}
	if err := client.startBuild(ctx, command); err != nil {
		t.Fatal(err)
	}
	select {
	case <-executor.started:
	case <-time.After(time.Second):
		t.Fatal("执行未异步启动")
	}
	if err := client.startBuild(ctx, command); err != nil {
		t.Fatal(err)
	}
	if executor.calls.Load() != 1 {
		t.Fatal("重投重复执行")
	}
	cancelCommand := &platformv1.WorkerBuildCommand{BuildId: "build", AttemptId: "attempt", NodeId: "node", WorkerId: "worker", Action: "CANCEL", StableJobName: "stable-job"}
	if err := client.startBuild(ctx, cancelCommand); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return executor.calls.Load() == 2 })
	if executor.canceled.Load() {
		t.Fatal("取消命令不应通过杀执行ctx伪造停止")
	}
	close(executor.release)
	waitUntil(t, func() bool { client.mu.Lock(); defer client.mu.Unlock(); return len(client.active) == 0 })
	pending, _ := journal.pending()
	if len(pending) != 2 {
		t.Fatalf("取消/成功关键状态未持久化=%d", len(pending))
	}
}

// Completing well over the legacy 1,024 cumulative-execution wall must
// succeed: finished executions with no pending entries are compacted away
// (keeping a recent dedup window), so only genuinely active or unacked
// executions count against the cap. Evicted executions leave no stale
// bookkeeping and journal.json stays small.
func TestJournalCompactsCompletedExecutionsBeyondLegacyCap(t *testing.T) {
	directory := journalDirectory(t)
	journal, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	const total = 1200
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("attempt-%d", i)
		key := "build:" + id
		seen, done, err := journal.begin(key, "fingerprint")
		if err != nil || seen || done {
			t.Fatalf("begin %d: seen=%t done=%t err=%v", i, seen, done, err)
		}
		event := &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: &platformv1.WorkerBuildEvent{AttemptId: id, Kind: "SUCCEEDED"}}}
		if err := journal.append(event); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if err := journal.ack(&platformv1.WorkerAck{Channel: "build-event", ExecutionId: id, Seq: 1}); err != nil {
			t.Fatalf("ack %d: %v", i, err)
		}
		if err := journal.done(key); err != nil {
			t.Fatalf("done %d: %v", i, err)
		}
	}
	// The recent dedup window still recognizes immediate redelivery of the
	// most recent completed command as duplicate/done.
	seen, done, err := journal.begin("build:attempt-1199", "fingerprint")
	if err != nil || !seen || !done {
		t.Fatalf("recent completed execution must stay deduplicated: seen=%t done=%t err=%v", seen, done, err)
	}
	if got := len(journal.state.Executions); got > completedDedupWindow {
		t.Fatalf("completed executions not compacted: %d", got)
	}
	if len(journal.state.Entries) != 0 {
		t.Fatalf("acked entries must be drained: %d", len(journal.state.Entries))
	}
	// Evicted executions leave no stale sequences/log accounting behind.
	if _, exists := journal.state.Sequences["build-event:attempt-0"]; exists {
		t.Fatal("evicted execution sequence not removed")
	}
	if _, exists := journal.state.LogBytes["attempt-0"]; exists {
		t.Fatal("evicted execution log accounting not removed")
	}
	if _, exists := journal.state.Truncated["attempt-0"]; exists {
		t.Fatal("evicted execution truncation flag not removed")
	}
	if journal.state.Sequences["build-event:attempt-1199"] != 1 {
		t.Fatalf("recent execution sequence must survive: %d", journal.state.Sequences["build-event:attempt-1199"])
	}
	// The compacted snapshot stays far below the spool budget.
	if err := journal.Flush(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, "journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 1<<20 {
		t.Fatalf("journal.json not compacted: %d bytes", info.Size())
	}
}

// High-frequency log appends and acks are coalesced in memory; Close must
// flush them synchronously, and reopening must restore every pending entry
// and sequence so streaming resumes cleanly. Close is idempotent.
func TestJournalCoalescedFlushReloadsPendingEntriesAndSequences(t *testing.T) {
	directory := journalDirectory(t)
	journal, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := func(seq int64) *platformv1.WorkerEnvelope {
		return &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildLog{BuildLog: &platformv1.WorkerBuildLog{AttemptId: "attempt", Content: []byte("chunk"), Seq: seq}}}
	}
	if err := journal.append(chunk(1)); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(chunk(2)); err != nil {
		t.Fatal(err)
	}
	// No explicit flush here: Close must persist the coalesced mutations.
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatalf("double close must be idempotent: %v", err)
	}
	restarted, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	pending, err := restarted.pending()
	if err != nil || len(pending) != 2 {
		t.Fatalf("coalesced entries lost across restart: %d %v", len(pending), err)
	}
	if restarted.state.Sequences["build-log:attempt"] != 2 {
		t.Fatalf("sequence not reloaded: %d", restarted.state.Sequences["build-log:attempt"])
	}
	// Sequence continuity continues after the reload.
	if err := restarted.append(chunk(3)); err != nil {
		t.Fatal(err)
	}
	pending, _ = restarted.pending()
	if len(pending) != 3 || pending[2].GetBuildLog().Seq != 3 {
		t.Fatalf("append after reload must continue the sequence: %#v", pending)
	}
	if err := restarted.ack(&platformv1.WorkerAck{Channel: "build-log", ExecutionId: "attempt", Seq: 2}); err != nil {
		t.Fatal(err)
	}
	pending, _ = restarted.pending()
	if len(pending) != 2 {
		t.Fatalf("ack after reload must drain exactly one entry: %d", len(pending))
	}
}

func TestDeploymentAckAndSupersessionCompactJournal(t *testing.T) {
	directory := journalDirectory(t)
	journal, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	for i := 0; i < 1030; i++ {
		id := fmt.Sprintf("deploy-%d", i)
		key := "deployment:" + id
		if _, _, err := journal.begin(key, "fingerprint"); err != nil {
			t.Fatalf("begin %d: %v", i, err)
		}
		if err := journal.bindDeployment(key, "slot", int64(i+1)); err != nil {
			t.Fatal(err)
		}
		event := &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: id, Kind: "OBSERVED"}}}
		if err := journal.append(event); err != nil {
			t.Fatal(err)
		}
		if err := journal.ack(&platformv1.WorkerAck{Channel: "deployment", ExecutionId: id, Seq: 1, State: "SUCCEEDED"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := journal.begin("build:after", "fingerprint"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := journal.begin("deployment:after", "fingerprint"); err != nil {
		t.Fatal(err)
	}
	if err := journal.bindDeployment("deployment:after", "slot", 1031); err != nil {
		t.Fatal(err)
	}
	hook := &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "after", Kind: "APPLYING", HookPhase: "PREPARED"}}}
	if err := journal.append(hook); err != nil {
		t.Fatal(err)
	}
	if err := journal.ack(&platformv1.WorkerAck{Channel: "deployment", ExecutionId: "after", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if journal.state.Executions["deployment:after"].Done {
		t.Fatal("hook stage sealed before terminal evidence")
	}
	pending := &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "after", Kind: "OBSERVED"}}}
	if err := journal.append(pending); err != nil {
		t.Fatal(err)
	}
	if err := journal.bindDeployment("deployment:new", "slot", 1032); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenJournal(directory, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	replay, err := restarted.pending()
	if err != nil || len(replay) != 1 {
		t.Fatalf("unacked replay lost: %d %v", len(replay), err)
	}
}

func TestDeploymentLostAckDoesNotSealExecution(t *testing.T) {
	j, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, _, err := j.begin("deployment:lost", "fingerprint"); err != nil {
		t.Fatal(err)
	}
	event := func(kind string) {
		t.Helper()
		if err := j.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "lost", Kind: kind}}}); err != nil {
			t.Fatal(err)
		}
	}
	event("LOST")
	if err := j.ack(&platformv1.WorkerAck{Channel: "deployment", ExecutionId: "lost", Seq: 1, State: "RECONCILING"}); err != nil {
		t.Fatal(err)
	}
	if j.state.Executions["deployment:lost"].Done {
		t.Fatal("LOST sealed execution")
	}
	event("OBSERVED")
	if err := j.ack(&platformv1.WorkerAck{Channel: "deployment", ExecutionId: "lost", Seq: 2, State: "SUCCEEDED"}); err != nil {
		t.Fatal(err)
	}
	if !j.state.Executions["deployment:lost"].Done {
		t.Fatal("terminal ACK did not seal execution")
	}
}
func TestDeploymentDiscardDoesNotSealExecution(t *testing.T) {
	j, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, _, err := j.begin("deployment:rejected", "fingerprint"); err != nil {
		t.Fatal(err)
	}
	if err := j.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "rejected", Kind: "FAILED"}}}); err != nil {
		t.Fatal(err)
	}
	if err := j.discard("deployment", "rejected", 1); err != nil {
		t.Fatal(err)
	}
	if j.state.Executions["deployment:rejected"].Done {
		t.Fatal("discard sealed execution")
	}
}

func TestPruneDeploymentKeepsSiblingSequence(t *testing.T) {
	j, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	j.mu.Lock()
	j.state.Executions["deployment:shared"] = journalExecution{Done: true, Order: 1}
	j.state.Executions["deployment:shared:RECONCILE"] = journalExecution{Done: false}
	j.state.Sequences["deployment:shared"] = 12
	for i := 0; i < completedDedupWindow; i++ {
		j.state.Executions[fmt.Sprintf("build:extra-%d", i)] = journalExecution{Done: true, Order: uint64(i + 2)}
	}
	j.pruneCompletedLocked()
	_, evicted := j.state.Executions["deployment:shared"]
	seq := j.state.Sequences["deployment:shared"]
	j.mu.Unlock()
	if evicted || seq != 12 {
		t.Fatalf("sibling sequence lost: evicted=%v seq=%d", !evicted, seq)
	}
}

func TestPruneCrossTypeExecutionPreservesActiveAccountingAfterRestart(t *testing.T) {
	for _, active := range []string{"build", "deployment"} {
		t.Run(active, func(t *testing.T) {
			dir := journalDirectory(t)
			j, err := OpenJournal(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			other := "build"
			if active == "build" {
				other = "deployment"
			}
			j.mu.Lock()
			j.state.Executions[active+":42"] = journalExecution{Fingerprint: "active"}
			j.state.Executions[other+":42"] = journalExecution{Done: true, Order: 1}
			j.state.LogBytes["42"] = 1234
			j.state.Truncated["42"] = true
			j.state.Sequences["build-event:42"] = 7
			j.state.Sequences["build-log:42"] = 8
			j.state.Sequences["deployment:42"] = 9
			for i := 0; i < completedDedupWindow; i++ {
				j.state.Executions[fmt.Sprintf("deployment:extra-%d", i)] = journalExecution{Done: true, Order: uint64(i + 2)}
			}
			j.pruneCompletedLocked()
			if err := j.save(); err != nil {
				j.mu.Unlock()
				t.Fatal(err)
			}
			j.mu.Unlock()
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			j, err = OpenJournal(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			if _, ok := j.state.Executions[other+":42"]; ok {
				t.Fatal("completed execution was not evicted")
			}
			if _, ok := j.state.Executions[active+":42"]; !ok {
				t.Fatal("active execution lost")
			}
			if active == "build" && (j.state.LogBytes["42"] != 1234 || !j.state.Truncated["42"] || j.state.Sequences["build-event:42"] != 7 || j.state.Sequences["build-log:42"] != 8) {
				t.Fatalf("build accounting lost: %+v", j.state)
			}
			if active == "deployment" && j.state.Sequences["deployment:42"] != 9 {
				t.Fatal("deployment sequence lost")
			}
		})
	}
}

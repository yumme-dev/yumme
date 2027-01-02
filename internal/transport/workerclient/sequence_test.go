package workerclient

import (
	"context"
	"sync"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"google.golang.org/protobuf/proto"
)

// deploymentExecutor records Deploy invocations and emits one progress
// observation with Seq=0 so the Journal assigns the next sequence.
type deploymentExecutor struct {
	mu    sync.Mutex
	calls int
}

func (e *deploymentExecutor) Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error {
	return nil
}

func (e *deploymentExecutor) Deploy(_ context.Context, command *platformv1.WorkerDeploymentCommand, _ bool, out workerexec.Emitter) error {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return out.Observation(&platformv1.WorkerDeploymentObservation{OperationId: command.OperationId, Kind: "PROGRESS"})
}

func (e *deploymentExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// Stateless workers restart with an empty journal: startDeployment must seed
// the observation sequence from WorkerDeploymentCommand.NextEventSeq, and the
// advancing next_event_seq on RECONCILE redeliveries must never invalidate
// the execution fingerprint.
func TestStartDeploymentSeedsObservationSequenceWithoutFingerprintMismatch(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	executor := &deploymentExecutor{}
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, Executor: executor, MaxExecutions: 4}, active: map[string]bool{}}
	waitIdle := func() {
		waitUntil(t, func() bool { client.mu.Lock(); defer client.mu.Unlock(); return len(client.active) == 0 })
	}
	deploy := &platformv1.WorkerDeploymentCommand{WorkspaceId: "ws", ApplicationId: "app", OperationId: "op", Generation: 1, Action: "DEPLOY", NodeId: "node", WorkerId: "worker", NextEventSeq: 12}
	if err := client.startDeployment(context.Background(), deploy); err != nil {
		t.Fatal(err)
	}
	waitIdle()
	pending, err := journal.pending()
	if err != nil || len(pending) != 1 || pending[0].GetDeploymentObservation().Seq != 12 {
		t.Fatalf("first observation must carry the seeded seq 12: %#v %v", pending, err)
	}
	reconcile := func(nextEventSeq int64) {
		command := proto.Clone(deploy).(*platformv1.WorkerDeploymentCommand)
		command.Action = "RECONCILE"
		command.NextEventSeq = nextEventSeq
		if err := client.startDeployment(context.Background(), command); err != nil {
			t.Fatalf("RECONCILE with next_event_seq=%d must not fail fingerprint verification: %v", nextEventSeq, err)
		}
		waitIdle()
	}
	reconcile(15)
	reconcile(18)
	if executor.callCount() != 3 {
		t.Fatalf("unexpected executor calls: %d", executor.callCount())
	}
	pending, _ = journal.pending()
	if len(pending) != 3 || pending[1].GetDeploymentObservation().Seq != 15 || pending[2].GetDeploymentObservation().Seq != 18 {
		t.Fatalf("reconcile observations must resume at the seeded sequence: %#v", pending)
	}
}

func TestDeploymentFingerprintIgnoresNextEventSeq(t *testing.T) {
	base := &platformv1.WorkerDeploymentCommand{WorkspaceId: "ws", ApplicationId: "app", OperationId: "op", ReleaseId: "rel", Generation: 2, Action: "DEPLOY", NodeId: "node", WorkerId: "worker", NextEventSeq: 12, Config: &platformv1.RuntimeConfig{Revision: 1}}
	first, err := deploymentFingerprint(base)
	if err != nil {
		t.Fatal(err)
	}
	redelivered := proto.Clone(base).(*platformv1.WorkerDeploymentCommand)
	redelivered.Action = "RECONCILE"
	redelivered.NextEventSeq = 15
	second, err := deploymentFingerprint(redelivered)
	if err != nil || second != first {
		t.Fatalf("advancing next_event_seq must not change the fingerprint: %q %q %v", first, second, err)
	}
}

func TestSeedSequenceOnlyMovesForwardAndIgnoresInertInput(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	// nextSeq <= 1 or empty identity must not touch the journal at all.
	if err := journal.seedSequence("deployment", "fresh", 1); err != nil {
		t.Fatal(err)
	}
	if err := journal.seedSequence("", "fresh", 5); err != nil {
		t.Fatal(err)
	}
	if err := journal.seedSequence("deployment", "", 5); err != nil {
		t.Fatal(err)
	}
	if _, exists := journal.state.Sequences["deployment:fresh"]; exists {
		t.Fatal("inert seeding must not create a sequence entry")
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "fresh", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ := journal.pending()
	if len(pending) != 1 || pending[0].GetDeploymentObservation().Seq != 1 {
		t.Fatalf("unseeded stream must start at seq 1: %#v", pending)
	}
	// Forward seeding advances the next appended sequence.
	if err := journal.seedSequence("deployment", "fresh", 9); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "fresh", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if len(pending) != 2 || pending[1].GetDeploymentObservation().Seq != 9 {
		t.Fatalf("forward seeding must advance the next appended seq: %#v", pending)
	}
	// A lower seed never rewinds the advanced sequence.
	if err := journal.seedSequence("deployment", "fresh", 5); err != nil {
		t.Fatal(err)
	}
	if journal.state.Sequences["deployment:fresh"] != 9 {
		t.Fatalf("seeding must not rewind: %d", journal.state.Sequences["deployment:fresh"])
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "fresh", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if len(pending) != 3 || pending[2].GetDeploymentObservation().Seq != 10 {
		t.Fatalf("append must continue after the advanced sequence: %#v", pending)
	}
}

// A SEQUENCE_CONFLICT rejection on the deployment observation channel must
// resync the journal: stale entries are dropped, the stream restarts at
// ExpectedNextSeq, and unrelated entries survive. Other rejections keep the
// plain single-entry discard.
func TestSequenceConflictRejectionResyncsObservationChannels(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, MaxExecutions: 4}, active: map[string]bool{}}
	for i := 0; i < 3; i++ {
		if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op", Kind: "PROGRESS"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: &platformv1.WorkerBuildEvent{AttemptId: "attempt", Kind: "ACCEPTED"}}}); err != nil {
		t.Fatal(err)
	}
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "SEQUENCE_CONFLICT", ExecutionId: "op", Seq: 3, ExpectedNextSeq: 20})
	pending, err := journal.pending()
	if err != nil || len(pending) != 1 {
		t.Fatalf("stale deployment entries must be dropped, others kept: %d %v", len(pending), err)
	}
	for _, message := range pending {
		if message.GetDeploymentObservation() != nil {
			t.Fatalf("deployment stream not resynced: %#v", pending)
		}
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if last := pending[len(pending)-1]; last.GetDeploymentObservation().Seq != 20 {
		t.Fatalf("next deployment observation must carry seq 20: %#v", pending)
	}
	// Non-conflict rejections keep the plain single-entry discard.
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "OBSOLETE", ExecutionId: "op", Seq: 20})
	pending, _ = journal.pending()
	for _, message := range pending {
		if observation := message.GetDeploymentObservation(); observation != nil && observation.Seq == 20 {
			t.Fatalf("plain rejection must drop exactly the named entry: %#v", pending)
		}
	}
	// SEQUENCE_CONFLICT on non-observation channels must not resync wholesale.
	if err := journal.resyncSequence("build-event", "attempt", 20); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if len(pending) != 1 {
		t.Fatalf("build-event entries must survive a resync attempt: %#v", pending)
	}
	if journal.state.Sequences["build-event:attempt"] != 1 {
		t.Fatalf("build-event sequence must stay untouched: %d", journal.state.Sequences["build-event:attempt"])
	}
	// resyncSequence is inert without a usable hint.
	if err := journal.resyncSequence("deployment", "op", 0); err != nil {
		t.Fatal(err)
	}
	if err := journal.resyncSequence("deployment", "", 20); err != nil {
		t.Fatal(err)
	}
	if journal.state.Sequences["deployment:op"] != 20 {
		t.Fatalf("inert resync must keep the resynced sequence: %d", journal.state.Sequences["deployment:op"])
	}
}

// handleRejection always reports the rejection itself and never fails the
// stream: a missing entry or a failed journal write is reported as noise
// while the connection stays alive.
func TestHandleRejectionReportsRejectionAndKeepsStreamAlive(t *testing.T) {
	reports := make(chan error, 4)
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, OnError: func(err error) { reports <- err }, MaxExecutions: 4}, active: map[string]bool{}}
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "OBSOLETE", ExecutionId: "missing", Seq: 7})
	// Exactly one report (the rejection notice): acking an unknown entry is a
	// silent no-op, not a journal failure.
	if len(reports) != 1 {
		t.Fatalf("unknown-entry ack must be a silent no-op: %d reports", len(reports))
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "SEQUENCE_CONFLICT", ExecutionId: "op", Seq: 1, ExpectedNextSeq: 4})
	pending, _ := journal.pending()
	if len(pending) != 0 {
		t.Fatalf("conflict resync must drop the stale entry: %#v", pending)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op", Kind: "PROGRESS"}}}); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if len(pending) != 1 || pending[0].GetDeploymentObservation().Seq != 4 {
		t.Fatalf("next observation after resync must carry seq 4: %#v", pending)
	}
}

func TestRetryLaterPreservesPendingEntryWithoutSealingDone(t *testing.T) {
	reports := make(chan error, 4)
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := &WorkerClient{config: WorkerConfig{NodeID: "node", WorkerID: "worker", Journal: journal, OnError: func(err error) { reports <- err }, MaxExecutions: 4}, active: map[string]bool{}}

	if _, _, err := journal.begin("deployment:op-retry", "fp"); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op-retry", Kind: "FAILED"}}}); err != nil {
		t.Fatal(err)
	}
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "RETRY_LATER", ExecutionId: "op-retry", Seq: 1})
	pending, err := journal.pending()
	if err != nil || len(pending) != 1 || pending[0].GetDeploymentObservation().Seq != 1 {
		t.Fatalf("RETRY_LATER must keep pending entry: %#v %v", pending, err)
	}
	if journal.state.Executions["deployment:op-retry"].Done {
		t.Fatal("RETRY_LATER must not seal Done")
	}

	// Real business rejection discards the entry without sealing Done.
	if _, _, err := journal.begin("deployment:op-reject", "fp"); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{OperationId: "op-reject", Kind: "FAILED"}}}); err != nil {
		t.Fatal(err)
	}
	client.handleRejection(&platformv1.WorkerRejection{Channel: "deployment", Code: "REJECTED", ExecutionId: "op-reject", Seq: 1})
	pending, err = journal.pending()
	if err != nil || len(pending) != 1 || pending[0].GetDeploymentObservation().OperationId != "op-retry" {
		t.Fatalf("REJECTED must discard only the rejected entry: %#v %v", pending, err)
	}
	if journal.state.Executions["deployment:op-reject"].Done {
		t.Fatal("REJECTED must not seal Done")
	}

	// Non-terminal RECONCILING ack (from LOST) must not seal Done.
	if err := journal.ack(&platformv1.WorkerAck{Channel: "deployment", ExecutionId: "op-retry", Seq: 1, State: "RECONCILING"}); err != nil {
		t.Fatal(err)
	}
	if journal.state.Executions["deployment:op-retry"].Done {
		t.Fatal("RECONCILING ack must not seal Done")
	}
}

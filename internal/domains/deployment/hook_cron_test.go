package deployment

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

type fakeCronTrigger struct {
	calls []CronTriggerRequest
	res   CronTriggerResult
	err   error
}

func (f *fakeCronTrigger) TriggerCronJob(_ context.Context, req CronTriggerRequest) (CronTriggerResult, error) {
	f.calls = append(f.calls, req)
	return f.res, f.err
}

func setupHookConfig(t *testing.T, e environment) int64 {
	t.Helper()
	input := runtimeconfig.DefaultInput()
	input.ExpectedRevision = 1
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Confirmed = true
	input.PreDeployHook = &runtimeconfig.PreDeployHook{
		Command:        []string{"/app/migrate"},
		Args:           []string{"--up"},
		TimeoutSeconds: 120,
	}
	view, err := e.configs.Save(context.Background(), e.root, "201", "301", input)
	if err != nil {
		t.Fatalf("save hook config: %v", err)
	}
	return view.Revision
}

func setupCronConfig(t *testing.T, e environment) int64 {
	t.Helper()
	input := runtimeconfig.DefaultInput()
	input.ExpectedRevision = 1
	input.Type = runtimeconfig.TypeCronJob
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Command = []string{"/bin/echo", "tick"}
	input.Confirmed = true
	input.Cron = &runtimeconfig.CronSchedule{
		Schedule:          "*/5 * * * *",
		ConcurrencyPolicy: "Forbid",
	}
	view, err := e.configs.Save(context.Background(), e.root, "201", "301", input)
	if err != nil {
		t.Fatalf("save cron config: %v", err)
	}
	return view.Revision
}

func createWebhookChannel(t *testing.T, e environment, events ...string) int64 {
	t.Helper()
	var id int64
	evJSON := `["` + strings.Join(events, `","`) + `"]`
	err := e.db.Raw(
		`INSERT INTO notification_channels (name, channel_type, enabled, scope_mode, events, workspace_ids, encrypted_config, revision)
		 VALUES (?, 'WEBHOOK', TRUE, 'ALL_WORKSPACES', ?::jsonb, '[]'::jsonb, ?, 1)
		 RETURNING id`,
		"ch-"+strings.Join(events, "-"), evJSON, "ENC(v1."+strings.Repeat("A", 64)+")",
	).Scan(&id).Error
	if err != nil {
		t.Fatalf("create notification channel: %v", err)
	}
	return id
}

func TestFrozenConfigServiceFreezeAndFailClosed(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.service.WithFrozenConfig(e.configs)

	input := runtimeconfig.DefaultInput()
	input.ExpectedRevision = 1
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{{Name: "GREETING", Value: "hello-frozen"}}
	saved, err := e.configs.Save(ctx, e.root, "201", "301", input)
	if err != nil {
		t.Fatalf("save config: %v", err)
	}

	deployed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID:             e.artifact,
		RuntimeConfigRevision:  saved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: saved.Revision},
		IdempotencyKey:         "frozen-deploy-1",
	})
	if err != nil {
		t.Fatalf("create deployment: %v", err)
	}

	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim pending: %v", err)
	}
	if dispatch.Config.Variables["GREETING"] != "hello-frozen" {
		t.Fatalf("expected frozen GREETING=hello-frozen, got %q", dispatch.Config.Variables["GREETING"])
	}
	if dispatch.DeploymentID == "" {
		t.Fatal("expected dispatch.DeploymentID to be populated")
	}

	// Missing frozen row on a release must fail closed when FrozenConfigService is wired.
	mustExec(t, e.db, "UPDATE deployment_operations SET next_dispatch_at = NOW() WHERE id = ?", deployed.Operation.ID)
	mustExec(t, e.db, "UPDATE application_releases SET encrypted_resolved_env = NULL WHERE id = ?", deployed.Release.ID)
	if _, err := e.service.ClaimPending(ctx, e.worker); err == nil {
		t.Fatal("expected ClaimPending to fail closed when frozen release env is missing")
	}

	// Invalid release ID helper must fail closed.
	if _, err := parseReleaseID("not-a-number"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for non-numeric release id, got %v", err)
	}
	if _, err := parseReleaseID("0"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for zero release id, got %v", err)
	}
}

func TestPreDeployHookTwoPhaseHappyPathAndRedelivery(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	rev := setupHookConfig(t, e)
	createWebhookChannel(t, e, notification.EventDeploySucceeded, notification.EventDeployFailed)

	deployed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID:             e.artifact,
		RuntimeConfigRevision:  rev,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: rev},
		IdempotencyKey:         "hook-happy-1",
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Phase 1: initial dispatch carries no authorization.
	d1, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim 1: %v", err)
	}
	if d1.AuthorizedHookJobUID != "" || d1.SkipPreDeployHook {
		t.Fatalf("unexpected initial hook auth fields: %+v", d1)
	}

	// Disconnect before ARMED commit: retry still has no authorization.
	mustExec(t, e.db, "UPDATE deployment_operations SET next_dispatch_at = NOW() WHERE id = ?", deployed.Operation.ID)
	dRetry, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim retry before armed: %v", err)
	}
	if dRetry.AuthorizedHookJobUID != "" || dRetry.SkipPreDeployHook {
		t.Fatalf("retry before ARMED must stay unauthorized: %+v", dRetry)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	// Worker reports PREPARED with job UID -> control plane moves to ARMED and sets next_dispatch_at=NOW().
	ack1, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 1, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhasePrepared, HookJobUID: "hook-uid-1",
		CollectedAt: now,
	})
	if err != nil {
		t.Fatalf("apply PREPARED: %v", err)
	}
	if ack1.State != Applying {
		t.Fatalf("expected APPLYING after PREPARED, got %s", ack1.State)
	}

	// Reject a second job UID for the same operation.
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 2, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhasePrepared, HookJobUID: "hook-uid-2",
		CollectedAt: now.Add(time.Second),
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("expected ErrConflict for second hook job UID, got %v", err)
	}

	// Immediate redispatch carries the exact AuthorizedHookJobUID.
	d2, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim 2 after ARMED: %v", err)
	}
	if d2.AuthorizedHookJobUID != "hook-uid-1" || d2.SkipPreDeployHook {
		t.Fatalf("expected AuthorizedHookJobUID=hook-uid-1, got %+v", d2)
	}

	// Worker reports RUNNING.
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 2, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhaseRunning, HookJobUID: "hook-uid-1",
		CollectedAt: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("apply RUNNING: %v", err)
	}

	// While RUNNING, redelivery still carries the same AuthorizedHookJobUID.
	mustExec(t, e.db, "UPDATE deployment_operations SET next_dispatch_at = NOW() WHERE id = ?", deployed.Operation.ID)
	d3, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim 3 during RUNNING: %v", err)
	}
	if d3.AuthorizedHookJobUID != "hook-uid-1" || d3.SkipPreDeployHook {
		t.Fatalf("expected AuthorizedHookJobUID=hook-uid-1 during RUNNING, got %+v", d3)
	}

	// Worker reports SUCCEEDED.
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 3, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhaseSucceeded, HookJobUID: "hook-uid-1",
		CollectedAt: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("apply SUCCEEDED: %v", err)
	}

	// Subsequent redelivery carries SkipPreDeployHook = true.
	mustExec(t, e.db, "UPDATE deployment_operations SET next_dispatch_at = NOW() WHERE id = ?", deployed.Operation.ID)
	d4, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatalf("claim 4 after SUCCEEDED: %v", err)
	}
	if !d4.SkipPreDeployHook || d4.AuthorizedHookJobUID != "" {
		t.Fatalf("expected SkipPreDeployHook=true after hook succeeded, got %+v", d4)
	}

	// Final OBSERVED converges to SUCCEEDED and enqueues exactly one DEPLOY_SUCCEEDED notification.
	ackFinal, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 4, ClusterUID: "node-uid",
		DeploymentUID: "dep-1", PodUID: "pod-1", Digest: deployed.Release.Artifact.Digest,
		CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
		Kind: "OBSERVED", CollectedAt: now.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatalf("apply OBSERVED: %v", err)
	}
	if ackFinal.State != Succeeded {
		t.Fatalf("expected SUCCEEDED, got %s", ackFinal.State)
	}

	var count int64
	if err := e.db.Table("notification_deliveries").Where("dedup_key = ?", "deploy:"+deployed.Operation.ID+":SUCCEEDED").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 DEPLOY_SUCCEEDED delivery, got %d", count)
	}
}

func TestPreDeployHookFailureDoesNotAutoRecover(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mustExec(t, e.db, "UPDATE environments SET auto_recovery_enabled = TRUE WHERE slug = 'prod'")
	rev := setupHookConfig(t, e)
	createWebhookChannel(t, e, notification.EventDeployFailed)

	// First deploy succeeds (serving baseline).
	first, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1,
		Expected: Expected{ConfigRevision: rev}, IdempotencyKey: "hook-rec-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: first.Operation.ID, ReleaseID: first.Release.ID,
		Generation: 1, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "dep-1", PodUID: "pod-1", Digest: first.Release.Artifact.Digest,
		CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
		Kind: "OBSERVED", CollectedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Second deploy fails in pre-deploy hook.
	second, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1,
		Expected: Expected{Generation: 1, ServingReleaseID: first.Release.ID, ConfigRevision: rev}, IdempotencyKey: "hook-rec-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: second.Operation.ID, ReleaseID: second.Release.ID,
		Generation: 2, Seq: 1, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhasePrepared, HookJobUID: "hook-fail-uid",
		CollectedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	// Mismatched hook Job UID on FAILED must be rejected with ErrConflict so a
	// foreign hook job can never fail the authorized operation.
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: second.Operation.ID, ReleaseID: second.Release.ID,
		Generation: 2, Seq: 2, ClusterUID: "node-uid",
		Kind: Failed, ErrorCode: HookErrorCodeFailed,
		HookPhase: HookPhaseFailed, HookJobUID: "foreign-hook-uid",
		CollectedAt: now.Add(1500 * time.Millisecond),
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("expected ErrConflict for mismatched hook job UID on FAILED, got %v", err)
	}
	ack, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: second.Operation.ID, ReleaseID: second.Release.ID,
		Generation: 2, Seq: 2, ClusterUID: "node-uid",
		Kind: Failed, ErrorCode: HookErrorCodeOutcomeUnknown,
		HookPhase: HookPhaseFailed, HookJobUID: "hook-fail-uid",
		CollectedAt: now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("apply hook failure: %v", err)
	}
	if ack.State != Failed {
		t.Fatalf("expected FAILED, got %s", ack.State)
	}

	var recoveryCount int64
	if err := e.db.Model(&operationRecord{}).Where("action = ?", Recovery).Count(&recoveryCount).Error; err != nil {
		t.Fatal(err)
	}
	if recoveryCount != 0 {
		t.Fatalf("hook failure must NOT trigger auto-recovery, got %d recovery ops", recoveryCount)
	}

	var failedDelivery int64
	if err := e.db.Table("notification_deliveries").Where("dedup_key = ?", "deploy:"+second.Operation.ID+":FAILED").Count(&failedDelivery).Error; err != nil {
		t.Fatal(err)
	}
	if failedDelivery != 1 {
		t.Fatalf("expected 1 DEPLOY_FAILED delivery, got %d", failedDelivery)
	}
}

func TestStopPreemptionDuringHookNoDeploymentAndOldDeployment(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	rev := setupHookConfig(t, e)
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Case 1: first deploy (no serving Deployment yet) halted during hook.
	first, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1,
		Expected: Expected{ConfigRevision: rev}, IdempotencyKey: "hook-stop-first",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: first.Operation.ID, ReleaseID: first.Release.ID,
		Generation: 1, Seq: 1, ClusterUID: "node-uid",
		Kind: Applying, HookPhase: HookPhasePrepared, HookJobUID: "hook-stop-uid-1",
		CollectedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	stop1, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{
		Expected: Expected{Generation: 1, ConfigRevision: rev}, IdempotencyKey: "stop-during-hook-1",
	})
	if err != nil {
		t.Fatalf("STOP during first deploy hook: %v", err)
	}
	if stop1.Operation.Action != Stop || stop1.Operation.Generation != 2 {
		t.Fatalf("unexpected stop1: %+v", stop1.Operation)
	}
	var op1 operationRecord
	if err := e.db.First(&op1, "id = ?", first.Operation.ID).Error; err != nil {
		t.Fatal(err)
	}
	if op1.State != Superseded {
		t.Fatalf("expected first op SUPERSEDED, got %s", op1.State)
	}

	// First deploy had no serving Deployment (ServingReleaseID == nil), so STOPPED
	// with empty DeploymentUID converges cleanly to SUCCEEDED / STOPPED.
	ackStop1, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: stop1.Operation.ID, ReleaseID: stop1.Release.ID,
		Generation: 2, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "", CorrectGeneration: true,
		Replicas: 0, ReadyReplicas: 0, OldPodsGone: true,
		Kind: Stopped, CollectedAt: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("expected first deploy STOP with empty DeploymentUID to converge: %v", err)
	}
	if ackStop1.State != Succeeded {
		t.Fatalf("expected SUCCEEDED for stop1, got %s", ackStop1.State)
	}

	// Case 2: existing serving Deployment (ServingReleaseID != nil) MUST reject empty DeploymentUID.
	started, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1,
		Expected: Expected{Generation: 2, ConfigRevision: rev}, IdempotencyKey: "redeploy-after-stop-1",
	})
	if err != nil {
		t.Fatalf("start after stop1: %v", err)
	}
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: started.Operation.ID, ReleaseID: started.Release.ID,
		Generation: 3, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "dep-serving-1", PodUID: "pod-serving-1", Digest: started.Release.Artifact.Digest,
		CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
		Kind: "OBSERVED", CollectedAt: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("serve deployment: %v", err)
	}
	stop2, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{
		Expected: Expected{Generation: 3, ServingReleaseID: started.Release.ID, ConfigRevision: rev}, IdempotencyKey: "stop-with-serving-1",
	})
	if err != nil {
		t.Fatalf("stop2: %v", err)
	}
	if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: stop2.Operation.ID, ReleaseID: stop2.Release.ID,
		Generation: 4, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "", CorrectGeneration: true,
		Replicas: 0, ReadyReplicas: 0, OldPodsGone: true,
		Kind: Stopped, CollectedAt: now.Add(3 * time.Second),
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for empty DeploymentUID when ServingReleaseID is set, got %v", err)
	}
	ackStop2, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: stop2.Operation.ID, ReleaseID: stop2.Release.ID,
		Generation: 4, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "dep-serving-1", CorrectGeneration: true,
		Replicas: 0, ReadyReplicas: 0, OldPodsGone: true,
		Kind: Stopped, CollectedAt: now.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatalf("stop2 with DeploymentUID failed: %v", err)
	}
	if ackStop2.State != Succeeded {
		t.Fatalf("expected SUCCEEDED for stop2, got %s", ackStop2.State)
	}
}

func TestCronJobLifecycleAndTrigger(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	rev := setupCronConfig(t, e)
	trigger := &fakeCronTrigger{res: CronTriggerResult{JobName: "yc-123", JobUID: "job-uid-123"}}
	e.service.WithCronTrigger(trigger)

	deployed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1,
		Expected: Expected{ConfigRevision: rev}, IdempotencyKey: "cron-deploy-1",
	})
	if err != nil {
		t.Fatalf("deploy cronjob: %v", err)
	}
	if deployed.Release.Placement.DefaultDomain != "" || len(deployed.Release.Domains) != 0 {
		t.Fatalf("CRONJOB must never allocate default_domain or domains: %+v", deployed.Release)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	ack, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
		Generation: 1, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "cron-uid-1", Digest: deployed.Release.Artifact.Digest,
		CorrectGeneration: true, Kind: "OBSERVED",
		CronObservation: &CronObservation{CronJobName: "one-default", Suspended: false, ActiveJobs: 0},
		CollectedAt:     now,
	})
	if err != nil {
		t.Fatalf("apply cron OBSERVED: %v", err)
	}
	if ack.State != Succeeded {
		t.Fatalf("expected SUCCEEDED for cron OBSERVED, got %s", ack.State)
	}

	// RESTART must fail closed for CRONJOB.
	if _, err := e.service.Restart(ctx, e.root, "201", "301", ChangeInput{
		Expected: Expected{Generation: 1, ServingReleaseID: deployed.Release.ID, ConfigRevision: rev}, IdempotencyKey: "cron-restart-1",
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for CRONJOB RESTART, got %v", err)
	}

	// TriggerCronJob succeeds and records audit.
	trigOp, err := e.service.TriggerCronJob(ctx, e.root, "201", "301", "", "default", "cron-trig-1")
	if err != nil {
		t.Fatalf("trigger cronjob: %v", err)
	}
	if trigOp.Action != "TRIGGER" || trigOp.State != Succeeded || len(trigger.calls) != 1 {
		t.Fatalf("unexpected trigger result: op=%+v calls=%d", trigOp, len(trigger.calls))
	}
	var auditCount int64
	if err := e.db.Model(&model.AuditEvent{}).Where("action = ?", "application.cronjob.trigger").Count(&auditCount).Error; err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("expected 1 cron trigger audit event, got %d", auditCount)
	}

	// STOP suspends the CronJob and converges on STOPPED with CronObservation.Suspended=true.
	stopped, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{
		Expected: Expected{Generation: 1, ServingReleaseID: deployed.Release.ID, ConfigRevision: rev}, IdempotencyKey: "cron-stop-1",
	})
	if err != nil {
		t.Fatalf("stop cronjob: %v", err)
	}
	if _, err := e.service.TriggerCronJob(ctx, e.root, "201", "301", "", "default", "during-stop"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("trigger during active operation: %v", err)
	}
	if trigger.calls[0].ReleaseID != deployed.Release.ID || trigger.calls[0].Generation != 1 || trigger.calls[0].DeploymentName != "default" {
		t.Fatalf("trigger identity: %+v", trigger.calls[0])
	}
	ackStop, err := e.service.ApplyObservation(ctx, e.worker, Observation{
		WorkspaceID: "201", ApplicationID: "301",
		OperationID: stopped.Operation.ID, ReleaseID: stopped.Release.ID,
		Generation: 2, Seq: 1, ClusterUID: "node-uid",
		DeploymentUID: "cron-uid-1", CorrectGeneration: true, Kind: Stopped,
		CronObservation: &CronObservation{CronJobName: "one-default", Suspended: true},
		CollectedAt:     now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("apply cron STOPPED: %v", err)
	}
	if ackStop.State != Succeeded {
		t.Fatalf("expected SUCCEEDED for cron STOP, got %s", ackStop.State)
	}
}

func TestLostNotificationEnqueuedOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	createWebhookChannel(t, e, notification.EventDeployFailed)

	deployed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID: e.artifact, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1,
		Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "lost-notify-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for seq := int64(1); seq <= 2; seq++ {
		if _, err := e.service.ApplyObservation(ctx, e.worker, Observation{
			WorkspaceID: "201", ApplicationID: "301",
			OperationID: deployed.Operation.ID, ReleaseID: deployed.Release.ID,
			Generation: 1, Seq: seq, ClusterUID: "node-uid",
			Kind: "LOST", CollectedAt: now.Add(time.Duration(seq) * time.Second),
		}); err != nil {
			t.Fatalf("apply LOST %d: %v", seq, err)
		}
	}
	var count int64
	if err := e.db.Table("notification_deliveries").Where("dedup_key = ?", "deploy:"+deployed.Operation.ID+":LOST").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 LOST notification delivery, got %d", count)
	}
}

type copyFrozenProbe struct {
	FrozenConfigService
	sources []string
	targets []string
	copyErr error
}

func (f *copyFrozenProbe) CopyFrozenReleaseEnv(tx *gorm.DB, source, target string) error {
	f.sources = append(f.sources, source)
	f.targets = append(f.targets, target)
	return f.copyErr
}

func TestRecoveryCopiesFrozenEnvironmentAndPreservesFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			one := create(t, e, "one")
			finishHTTP(t, e, one)
			mustExec(t, e.db, "UPDATE environments SET auto_recovery_enabled = TRUE WHERE is_default = TRUE")
			in := createInput("two")
			in.Expected = expected(status(t, e), 1)
			two, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
			if err != nil {
				t.Fatal(err)
			}
			probe := &copyFrozenProbe{FrozenConfigService: e.configs}
			if fail {
				probe.copyErr = errors.New("private-recovery-secret")
			}
			e.service.WithFrozenConfig(probe)
			failure := readyEvent(two, 1)
			failure.Kind = "FAILED"
			failure.ErrorCode = "IMAGE_PULL_FAILED"
			ack, err := e.service.ApplyObservation(ctx, e.worker, failure)
			if err != nil || ack.State != Failed {
				t.Fatalf("failure: %+v %v", ack, err)
			}
			v := status(t, e)
			if len(probe.sources) != 1 || probe.sources[0] != one.Release.ID {
				t.Fatalf("copy calls: %+v", probe.sources)
			}
			if fail {
				var row struct {
					Result   string
					Metadata string
				}
				if err := e.db.Raw("SELECT result, metadata::text AS metadata FROM audit_events WHERE action = ? AND object_id = ?", "deployment.recovery.failed", two.Operation.ID).Scan(&row).Error; err != nil {
					t.Fatal(err)
				}
				if row.Result != "FAILED" {
					t.Fatalf("recovery audit result = %q, want FAILED", row.Result)
				}
				if !strings.Contains(row.Metadata, two.Release.ID) || !strings.Contains(row.Metadata, "enqueue_failed") || strings.Contains(row.Metadata, "private-recovery-secret") {
					t.Fatalf("invalid recovery audit: %s", row.Metadata)
				}
				access, err := authorization.NewAccess(e.db)
				if err != nil {
					t.Fatal(err)
				}
				audits := audit.NewService(access)
				failedPage, err := audits.ListFiltered(ctx, e.root, audit.ListFilter{WorkspaceID: "201", Action: "deployment.recovery.failed", Result: "FAILED"})
				if err != nil {
					t.Fatal(err)
				}
				if len(failedPage.Events) != 1 || failedPage.Events[0].ObjectID != two.Operation.ID || failedPage.Events[0].Result != "FAILED" {
					t.Fatalf("expected FAILED audit in ListFiltered: %+v", failedPage.Events)
				}
				successPage, err := audits.ListFiltered(ctx, e.root, audit.ListFilter{WorkspaceID: "201", Action: "deployment.recovery.failed", Result: "SUCCESS"})
				if err != nil {
					t.Fatal(err)
				}
				if len(successPage.Events) != 0 {
					t.Fatalf("expected 0 SUCCESS audits for recovery failure: %+v", successPage.Events)
				}
				var persisted operationRecord
				if err := e.db.First(&persisted, "id = ?", two.Operation.ID).Error; err != nil || persisted.State != Failed {
					t.Fatalf("failed operation not preserved: %+v %v", persisted, err)
				}
			}
			if fail && (v.ActiveOperationID != "" || v.Generation != 2) {
				t.Fatalf("failed recovery persisted: %+v", v)
			}
			if !fail && (v.ActiveOperationID == "" || v.Generation != 3) {
				t.Fatalf("recovery missing: %+v", v)
			}
		})
	}
}

func (f *copyFrozenProbe) ResolveAndFreezeWithPrincipal(*gorm.DB, authorization.Principal, string, string, string, string, string, int64) (runtimeconfig.Materialized, error) {
	panic("rollback must not resolve live environment")
}
func (f *copyFrozenProbe) ResolveAndFreeze(*gorm.DB, string, string, string, string, string, int64) (runtimeconfig.Materialized, error) {
	panic("recovery must not resolve live environment")
}

func TestRollbackCopiesFrozenEnvironment(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	one := create(t, e, "one")
	finishHTTP(t, e, one)
	in := createInput("two")
	in.Expected = expected(status(t, e), 1)
	two, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, two)
	probe := &copyFrozenProbe{FrozenConfigService: e.configs}
	e.service.WithFrozenConfig(probe)
	result, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: one.Release.ID, ExpectedPolicyRevision: 1, Expected: expected(status(t, e), 1), IdempotencyKey: "rollback-copy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.sources) != 1 || probe.sources[0] != one.Release.ID || probe.targets[0] != result.Release.ID {
		t.Fatalf("copy: %+v -> %+v", probe.sources, probe.targets)
	}
}

func TestStartRejectsUnfinishedHook(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			rev := setupHookConfig(t, e)
			d, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: rev}, IdempotencyKey: "hook-start"})
			if err != nil {
				t.Fatal(err)
			}
			event := Observation{WorkspaceID: "201", ApplicationID: "301", OperationID: d.Operation.ID, ReleaseID: d.Release.ID, Generation: 1, Seq: 1, ClusterUID: "node-uid", Kind: Applying, HookPhase: HookPhasePrepared, HookJobUID: "hook-uid", CollectedAt: time.Now().UTC()}
			if _, err := e.service.ApplyObservation(ctx, e.worker, event); err != nil {
				t.Fatal(err)
			}
			if failed {
				event.Seq++
				event.Kind = Failed
				event.ErrorCode = HookErrorCodeFailed
				event.HookPhase = HookPhaseFailed
				if _, err := e.service.ApplyObservation(ctx, e.worker, event); err != nil {
					t.Fatal(err)
				}
			}
			st := status(t, e)
			if !failed {
				stopped, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{Expected: expected(st, rev), IdempotencyKey: "stop-hook"})
				if err != nil {
					t.Fatal(err)
				}
				stopEvent := readyEvent(stopped, 1)
				stopEvent.Kind = Stopped
				stopEvent.Replicas = 0
				stopEvent.ReadyReplicas = 0
				stopEvent.OldPodsGone = true
				if _, err := e.service.ApplyObservation(ctx, e.worker, stopEvent); err != nil {
					t.Fatal(err)
				}
			}
			st = status(t, e)
			if !failed {
				in := CreateInput{Expected: expected(st, rev), ExpectedPolicyRevision: 1}
				if _, err := e.service.Preview(ctx, e.root, "201", "301", in, d.Release.ID); !errors.Is(err, authorization.ErrInvalid) {
					t.Fatalf("preview accepted unfinished hook: %v", err)
				}
				if _, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: d.Release.ID, Expected: expected(st, rev), ExpectedPolicyRevision: 1, IdempotencyKey: "rollback-hook"}); !errors.Is(err, authorization.ErrInvalid) {
					t.Fatalf("rollback accepted unfinished hook: %v", err)
				}
			}
			if _, err := e.service.Restart(ctx, e.root, "201", "301", ChangeInput{Expected: expected(st, rev), IdempotencyKey: "restart-hook"}); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("restart accepted unfinished hook: %v", err)
			}
			if _, err := e.service.Start(ctx, e.root, "201", "301", ChangeInput{Expected: expected(st, rev), IdempotencyKey: "start-hook"}); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("start accepted unfinished hook: %v", err)
			}
		})
	}
}

func TestServedHookLifecycle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	rev := setupHookConfig(t, e)
	d, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: rev, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: rev}, IdempotencyKey: "served-hook"})
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, d)
	stop, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), rev), IdempotencyKey: "served-stop"})
	if err != nil {
		t.Fatal(err)
	}
	ev := readyEvent(stop, 1)
	ev.Kind = Stopped
	ev.Replicas = 0
	ev.ReadyReplicas = 0
	ev.OldPodsGone = true
	if _, err := e.service.ApplyObservation(ctx, e.worker, ev); err != nil {
		t.Fatal(err)
	}
	start, err := e.service.Start(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), rev), IdempotencyKey: "served-start"})
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, start)
	restart, err := e.service.Restart(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), rev), IdempotencyKey: "served-restart"})
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, restart)
	if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{Expected: expected(status(t, e), rev), ExpectedPolicyRevision: 1}, d.Release.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: d.Release.ID, Expected: expected(status(t, e), rev), ExpectedPolicyRevision: 1, IdempotencyKey: "served-rollback"}); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchBudgetRejectsOversizeBeforeEnqueueAndAllowsNearBoundary(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	access, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	shared := sharedvar.NewService(e.db, access, box).WithSlotVariables(e.configs)
	e.configs.WithSharedVariables(shared)
	e.service.WithFrozenConfig(e.configs)

	for i := 0; i < 5; i++ {
		val := strings.Repeat("v", 60<<10)
		if _, err := shared.Upsert(ctx, e.root, sharedvar.UpsertInput{
			ScopeType: sharedvar.ScopeInstance,
			Name:      fmt.Sprintf("SHARED_%d", i),
			Value:     &val,
		}); err != nil {
			t.Fatalf("upsert shared var %d: %v", i, err)
		}
	}
	part := strings.Repeat("a", 8<<10)
	cmd := make([]string, 63)
	args := make([]string, 128)
	for i := range cmd {
		cmd[i] = part
	}
	for i := range args {
		args[i] = part
	}
	oversize := runtimeconfig.DefaultInput()
	oversize.ExpectedRevision = 1
	oversize.Type = runtimeconfig.TypeWorker
	oversize.Port = 0
	oversize.Probe = runtimeconfig.Probe{}
	oversize.Domains = nil
	oversize.ExtraPorts = nil
	oversize.Confirmed = true
	oversize.Command = cmd
	oversize.Args = args
	oversize.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd, Args: args, TimeoutSeconds: 300}
	oversize.Files = []runtimeconfig.FileInput{{Path: "/app/blob", Content: strings.Repeat("f", 800<<10)}}
	savedOversize, err := e.configs.Save(ctx, e.root, "201", "301", oversize)
	if err != nil {
		t.Fatalf("save oversize worker config: %v", err)
	}
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID:             e.artifact,
		RuntimeConfigRevision:  savedOversize.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: savedOversize.Revision},
		IdempotencyKey:         "oversize-deploy",
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for oversize dispatch, got %v", err)
	}
	st := status(t, e)
	if st.ActiveOperationID != "" || st.Generation != 0 {
		t.Fatalf("oversize deploy left dangling state: %+v", st)
	}
	var releaseCount int64
	if err := e.db.Model(&releaseRecord{}).Where("application_id = ?", "301").Count(&releaseCount).Error; err != nil || releaseCount != 0 {
		t.Fatalf("oversize deploy left release rows: count=%d err=%v", releaseCount, err)
	}

	// Trim the hook command/args so the full materialized payload sits near
	// but strictly within the 3.5 MiB dispatch budget.
	near := oversize
	near.ExpectedRevision = savedOversize.Revision
	near.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd[:16], Args: args[:32], TimeoutSeconds: 300}
	savedNear, err := e.configs.Save(ctx, e.root, "201", "301", near)
	if err != nil {
		t.Fatalf("save near-boundary config: %v", err)
	}
	deployed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", CreateInput{
		ArtifactID:             e.artifact,
		RuntimeConfigRevision:  savedNear.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: savedNear.Revision},
		IdempotencyKey:         "near-boundary-deploy",
	})
	if err != nil {
		t.Fatalf("near-boundary deploy failed: %v", err)
	}
	if deployed.Operation.State != Queued {
		t.Fatalf("expected QUEUED operation, got %+v", deployed.Operation)
	}
}

func TestFailOversizeDispatchMarksTerminalWithoutAutoRecovery(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	one := create(t, e, "one")
	finishHTTP(t, e, one)
	mustExec(t, e.db, "UPDATE environments SET auto_recovery_enabled = TRUE WHERE is_default = TRUE")
	in := createInput("two")
	in.Expected = expected(status(t, e), 1)
	two, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.service.FailOversizeDispatch(ctx, e.worker, two.Operation.ID, two.Operation.Generation); err != nil {
		t.Fatalf("FailOversizeDispatch: %v", err)
	}
	// Repeating the call after terminal state is a safe idempotent no-op.
	if err := e.service.FailOversizeDispatch(ctx, e.worker, two.Operation.ID, two.Operation.Generation); err != nil {
		t.Fatalf("second FailOversizeDispatch: %v", err)
	}
	var op operationRecord
	if err := e.db.First(&op, "id = ?", two.Operation.ID).Error; err != nil {
		t.Fatal(err)
	}
	if op.State != Failed || op.ErrorCode != "DISPATCH_PAYLOAD_TOO_LARGE" || op.FinishedAt == nil {
		t.Fatalf("unexpected operation after oversize failure: %+v", op)
	}
	st := status(t, e)
	if st.ActiveOperationID != "" || st.Generation != two.Operation.Generation || st.ServingReleaseID != one.Release.ID {
		t.Fatalf("unexpected status (must clear active op and skip auto-recovery): %+v", st)
	}
	var row struct {
		Result   string
		Metadata string
	}
	if err := e.db.Raw("SELECT result, metadata::text AS metadata FROM audit_events WHERE action = ? AND object_id = ?", "application.deployment.failed", two.Operation.ID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Result != "FAILED" || !strings.Contains(row.Metadata, "DISPATCH_PAYLOAD_TOO_LARGE") {
		t.Fatalf("unexpected audit row: %+v", row)
	}
}

func TestRollbackEligibilityIncludesStartAndRestartThatServed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preempted bool
		via       string
	}{
		{"first-deploy-failed-then-start", false, Start},
		{"first-deploy-stopped-then-start", true, Start},
		{"first-deploy-failed-then-restart", false, Restart},
		{"first-deploy-stopped-then-restart", true, Restart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			r1 := create(t, e, "r1")
			if tc.preempted {
				stop, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "preempt-stop"})
				if err != nil {
					t.Fatal(err)
				}
				ev := readyEvent(stop, 1)
				ev.Kind = Stopped
				ev.Replicas = 0
				ev.ReadyReplicas = 0
				ev.OldPodsGone = true
				if _, err := e.service.ApplyObservation(ctx, e.worker, ev); err != nil {
					t.Fatal(err)
				}
			} else {
				ev := readyEvent(r1, 1)
				ev.Kind = Failed
				ev.ErrorCode = "IMAGE_PULL_FAILED"
				if _, err := e.service.ApplyObservation(ctx, e.worker, ev); err != nil {
					t.Fatal(err)
				}
			}
			var served Result
			var err error
			if tc.via == Start {
				served, err = e.service.Start(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "recover-start"})
			} else {
				served, err = e.service.Restart(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "recover-restart"})
			}
			if err != nil {
				t.Fatalf("%s failed: %v", tc.via, err)
			}
			finishHTTP(t, e, served)
			if status(t, e).ServingReleaseID != r1.Release.ID {
				t.Fatalf("expected r1 serving after %s, got %+v", tc.via, status(t, e))
			}

			in := createInput("r2")
			in.Expected = expected(status(t, e), 1)
			r2, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
			if err != nil {
				t.Fatal(err)
			}
			finishHTTP(t, e, r2)

			if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{Expected: expected(status(t, e), 1), ExpectedPolicyRevision: 1}, r1.Release.ID); err != nil {
				t.Fatalf("preview rollback to r1 failed: %v", err)
			}
			if _, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: r1.Release.ID, Expected: expected(status(t, e), 1), ExpectedPolicyRevision: 1, IdempotencyKey: "rollback-to-r1"}); err != nil {
				t.Fatalf("rollback to r1 failed: %v", err)
			}
		})
	}
}

func setupFrozenShared(t *testing.T, e environment) *sharedvar.Service {
	t.Helper()
	access, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	shared := sharedvar.NewService(e.db, access, box).WithSlotVariables(e.configs)
	e.configs.WithSharedVariables(shared)
	e.service.WithFrozenConfig(e.configs)
	return shared
}

func TestDomainCountParityThroughPreviewAndCreate(t *testing.T) {
	makeDomains := func(n int) []string {
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = fmt.Sprintf("custom-%d.example.com", i)
		}
		return out
	}

	t.Run("9 custom plus default succeeds", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		input := runtimeconfig.DefaultInput()
		input.ExpectedRevision = 1
		input.Confirmed = true
		input.Domains = makeDomains(9)
		saved, err := e.configs.Save(ctx, e.root, "201", "301", input)
		if err != nil {
			t.Fatal(err)
		}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "dom-10"}
		prev, err := e.service.Preview(ctx, e.root, "201", "301", in, "")
		if err != nil || len(prev.Domains) != 10 {
			t.Fatalf("preview 10 domains: len=%d err=%v", len(prev.Domains), err)
		}
		created, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
		if err != nil || len(created.Release.Domains) != 10 {
			t.Fatalf("create 10 domains: len=%d err=%v", len(created.Release.Domains), err)
		}
	})

	t.Run("10 distinct custom plus default succeeds", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		input := runtimeconfig.DefaultInput()
		input.ExpectedRevision = 1
		input.Confirmed = true
		input.Domains = makeDomains(runtimeconfig.MaxUserDomains)
		saved, err := e.configs.Save(ctx, e.root, "201", "301", input)
		if err != nil {
			t.Fatal(err)
		}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "dom-11"}
		prev, err := e.service.Preview(ctx, e.root, "201", "301", in, "")
		if err != nil || len(prev.Domains) != runtimeconfig.MaxReleaseDomains {
			t.Fatalf("preview 11 domains: len=%d err=%v", len(prev.Domains), err)
		}
		created, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
		if err != nil || len(created.Release.Domains) != runtimeconfig.MaxReleaseDomains {
			t.Fatalf("create 11 domains: len=%d err=%v", len(created.Release.Domains), err)
		}
	})

	t.Run("10 custom including default dedupes to 10", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		basePrev, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{
			ArtifactID: e.artifact, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1},
		}, "")
		if err != nil || len(basePrev.Domains) != 1 {
			t.Fatalf("base preview: %+v %v", basePrev, err)
		}
		input := runtimeconfig.DefaultInput()
		input.ExpectedRevision = 1
		input.Confirmed = true
		input.Domains = append(makeDomains(9), basePrev.Domains[0])
		saved, err := e.configs.Save(ctx, e.root, "201", "301", input)
		if err != nil {
			t.Fatal(err)
		}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "dom-dedup-10"}
		prev, err := e.service.Preview(ctx, e.root, "201", "301", in, "")
		if err != nil || len(prev.Domains) != 10 {
			t.Fatalf("preview dedup 10 domains: len=%d err=%v", len(prev.Domains), err)
		}
		created, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
		if err != nil || len(created.Release.Domains) != 10 {
			t.Fatalf("create dedup 10 domains: len=%d err=%v", len(created.Release.Domains), err)
		}
	})

	t.Run("12 domains rejected cleanly with zero dangling active op", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		// Inject 11 custom domains directly into a confirmed revision to simulate
		// a persisted anomaly bypassing Save validation; adding default yields 12.
		var specJSON string
		if err := e.db.Raw("SELECT spec::text FROM runtime_config_revisions WHERE workspace_id='201' AND application_id='301' AND revision=1").Scan(&specJSON).Error; err != nil {
			t.Fatal(err)
		}
		var spec map[string]any
		if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
			t.Fatal(err)
		}
		spec["domains"] = makeDomains(11)
		updated, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, e.db, "UPDATE runtime_config_revisions SET spec = ?::jsonb WHERE workspace_id='201' AND application_id='301' AND revision=1", string(updated))
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "dom-12"}
		if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected Preview ErrInvalid for 12 domains, got %v", err)
		}
		if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected CreateDeployment ErrInvalid for 12 domains, got %v", err)
		}
		st := status(t, e)
		if st.ActiveOperationID != "" || st.Generation != 0 {
			t.Fatalf("12-domain failure left dangling active op: %+v", st)
		}
		var relCount int64
		if err := e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&relCount).Error; err != nil || relCount != 0 {
			t.Fatalf("12-domain failure left release rows: count=%d err=%v", relCount, err)
		}
	})
}

type controllableLogStore struct {
	victoria.LogStore
	failErr atomic.Pointer[error]
	calls   atomic.Int64
}

func (s *controllableLogStore) setError(err error) {
	if err == nil {
		s.failErr.Store(nil)
		return
	}
	s.failErr.Store(&err)
}

func (s *controllableLogStore) WriteEvent(ctx context.Context, entries ...victoria.EventEntry) error {
	s.calls.Add(1)
	if p := s.failErr.Load(); p != nil {
		return *p
	}
	return s.LogStore.WriteEvent(ctx, entries...)
}

func TestApplyObservationOverFiveMinutesExactReplay(t *testing.T) {
	for _, kind := range []string{Failed, Stopped} {
		t.Run(kind, func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			base := time.Now().UTC().Truncate(time.Millisecond)
			cur := base
			logStore := &controllableLogStore{LogStore: victoria.NewMemoryStore(64)}
			e.service.WithObservability(logStore, victoria.NewMemoryStore(64)).WithClock(func() time.Time { return cur })

			var op Result
			var ev Observation
			var wantState string
			if kind == Failed {
				op = create(t, e, "replay-failed")
				ev = Observation{
					WorkspaceID: "201", ApplicationID: "301",
					OperationID: op.Operation.ID, ReleaseID: op.Release.ID,
					Generation: op.Operation.Generation, Seq: 1, ClusterUID: "node-uid",
					Kind: Failed, ErrorCode: "IMAGE_PULL_FAILED", CollectedAt: base,
				}
				wantState = Failed
			} else {
				first := create(t, e, "replay-stop-seed")
				finishHTTP(t, e, first)
				var err error
				op, err = e.service.Stop(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "replay-stop"})
				if err != nil {
					t.Fatal(err)
				}
				ev = readyEvent(op, 1)
				ev.Kind = Stopped
				ev.Replicas = 0
				ev.ReadyReplicas = 0
				ev.OldPodsGone = true
				ev.CollectedAt = base
				wantState = Succeeded
			}

			// First delivery commits state but VictoriaLogs fails.
			logStore.setError(errors.New("victoria logs outage"))
			if _, err := e.service.ApplyObservation(ctx, e.worker, ev); !errors.Is(err, ErrPostCommitLogWrite) {
				t.Fatalf("expected ErrPostCommitLogWrite, got %v", err)
			}

			// Within 5m: exact duplicate still returns ErrPostCommitLogWrite while log store is down.
			cur = base.Add(2 * time.Minute)
			if ack, err := e.service.ApplyObservation(ctx, e.worker, ev); !errors.Is(err, ErrPostCommitLogWrite) || !ack.Duplicate || ack.State != wantState {
				t.Fatalf("within 5m replay while down: ack=%+v err=%v", ack, err)
			}

			// Past 5m: VictoriaLogs recovers -> exact-seq matching-hash replay succeeds and repairs log.
			cur = base.Add(10 * time.Minute)
			logStore.setError(nil)
			callsBefore := logStore.calls.Load()
			ack, err := e.service.ApplyObservation(ctx, e.worker, ev)
			if err != nil {
				t.Fatalf("expected >5m exact-seq replay to succeed after recovery, got %v", err)
			}
			if !ack.Duplicate || ack.Seq != ev.Seq || ack.State != wantState {
				t.Fatalf("unexpected >5m replay ack: %+v want state=%s", ack, wantState)
			}
			if logStore.calls.Load() <= callsBefore {
				t.Fatal("expected >5m replay to call WriteEvent and repair VictoriaLogs")
			}

			// Past 5m: content-drifted same-seq is rejected with ErrInvalid.
			drifted := ev
			drifted.ErrorCode = "OTHER_ERROR"
			if _, err := e.service.ApplyObservation(ctx, e.worker, drifted); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("expected ErrInvalid for >5m drifted same-seq, got %v", err)
			}
		})
	}

	t.Run("expired first observation and strictly older seq rejected", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		base := time.Now().UTC().Truncate(time.Millisecond)
		cur := base
		e.service.WithClock(func() time.Time { return cur })
		op := create(t, e, "expired-first")

		// Expired first observation (>5m) returns ErrInvalid.
		cur = base.Add(6 * time.Minute)
		ev1 := Observation{
			WorkspaceID: "201", ApplicationID: "301",
			OperationID: op.Operation.ID, ReleaseID: op.Release.ID,
			Generation: 1, Seq: 1, ClusterUID: "node-uid",
			Kind: Applying, CollectedAt: base,
		}
		if _, err := e.service.ApplyObservation(ctx, e.worker, ev1); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for expired first observation, got %v", err)
		}

		// Commit seq 1 and seq 2 inside window, then advance past 5m and replay seq 1.
		cur = base
		if _, err := e.service.ApplyObservation(ctx, e.worker, ev1); err != nil {
			t.Fatal(err)
		}
		ev2 := ev1
		ev2.Seq = 2
		ev2.CollectedAt = base.Add(time.Second)
		if _, err := e.service.ApplyObservation(ctx, e.worker, ev2); err != nil {
			t.Fatal(err)
		}
		// Within 5m: strictly older seq returns plain duplicate ACK.
		if ack, err := e.service.ApplyObservation(ctx, e.worker, ev1); err != nil || !ack.Duplicate || ack.Seq != 1 {
			t.Fatalf("within 5m older seq: ack=%+v err=%v", ack, err)
		}
		// Past 5m: strictly older seq returns ErrInvalid.
		cur = base.Add(10 * time.Minute)
		if _, err := e.service.ApplyObservation(ctx, e.worker, ev1); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for >5m strictly older seq, got %v", err)
		}
	})
}

func TestReferenceShorteningThroughPreviewCreatePromoteAndRollback(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	setupFrozenShared(t, e)

	// Sidecar app ("302") holds a 1-byte secret KEY = "a".
	sidecarInput := runtimeconfig.DefaultInput()
	sidecarInput.ExpectedRevision = 1
	sidecarInput.Confirmed = true
	sidecarInput.Variables = []runtimeconfig.VariableInput{{Name: "KEY", Value: "a", Sensitive: true}}
	if _, err := e.configs.Save(ctx, e.root, "201", "302", sidecarInput); err != nil {
		t.Fatal(err)
	}

	// App "301" has a sensitive file of (900 KiB - 20 B) plus sensitive var
	// X = "${{two.KEY}}" (13 bytes, key "env-X" = 5 bytes -> raw exceeds 900 KiB,
	// resolved X = "a" -> fits inside 900 KiB).
	shortInput := runtimeconfig.DefaultInput()
	shortInput.ExpectedRevision = 1
	shortInput.Confirmed = true
	shortInput.Files = []runtimeconfig.FileInput{{Path: "/app/secret", Content: strings.Repeat("f", (900<<10)-20), Sensitive: true}}
	shortInput.Variables = []runtimeconfig.VariableInput{{Name: "X", Value: "${{two.KEY}}", Sensitive: true}}
	saved, err := e.configs.Save(ctx, e.root, "201", "301", shortInput)
	if err != nil {
		t.Fatal(err)
	}

	// Create canary deployment slot for PromoteDeployment parity.
	var envID string
	if err := e.db.Raw("SELECT id FROM environments WHERE is_default = TRUE").Scan(&envID).Error; err != nil || envID == "" {
		t.Fatalf("resolve default env: %q %v", envID, err)
	}
	mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status) VALUES ('201', '301', ?, ?, 'canary', 'Canary', 'can001', 'ACTIVE')`, envID, e.cluster.ID)
	canaryInput := shortInput
	canaryInput.ExpectedRevision = 0
	canarySaved, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", canaryInput)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Preview succeeds.
	in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "short-create-1"}
	if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); err != nil {
		t.Fatalf("Preview failed on reference shortening: %v", err)
	}
	// 2. CreateDeployment succeeds and freezes resolved X = "a".
	r1, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
	if err != nil {
		t.Fatalf("CreateDeployment failed on reference shortening: %v", err)
	}
	finishHTTP(t, e, r1)
	d1, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil && !errors.Is(err, ErrNoPending) {
		t.Fatalf("unexpected ClaimPending error: %v", err)
	}
	_ = d1

	// 3. PromoteDeployment into canary slot succeeds.
	promoted, err := e.service.PromoteDeployment(ctx, e.root, "201", "301", PromoteInput{
		SourceDeploymentName:   "default",
		TargetDeploymentName:   "canary",
		RuntimeConfigRevision:  canarySaved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: canarySaved.Revision},
		IdempotencyKey:         "short-promote-1",
	})
	if err != nil {
		t.Fatalf("PromoteDeployment failed on reference shortening: %v", err)
	}
	if promoted.Release.Source != Promote {
		t.Fatalf("expected PROMOTE release, got %+v", promoted.Release)
	}

	// 4. Deploy a second release, then Preview + Rollback to r1 both succeed.
	in2 := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: expected(status(t, e), saved.Revision), IdempotencyKey: "short-create-2"}
	r2, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in2)
	if err != nil {
		t.Fatalf("CreateDeployment r2 failed: %v", err)
	}
	finishHTTP(t, e, r2)
	if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{Expected: expected(status(t, e), saved.Revision), ExpectedPolicyRevision: 1}, r1.Release.ID); err != nil {
		t.Fatalf("Rollback Preview failed on reference shortening: %v", err)
	}
	if _, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: r1.Release.ID, Expected: expected(status(t, e), saved.Revision), ExpectedPolicyRevision: 1, IdempotencyKey: "short-rollback-1"}); err != nil {
		t.Fatalf("Rollback failed on reference shortening: %v", err)
	}
}

func TestSharedLayerExpansionAndStaticOversizeParity(t *testing.T) {
	t.Run("shared layer expansion rejected in preview create and promote", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		shared := setupFrozenShared(t, e)
		input := runtimeconfig.DefaultInput()
		input.ExpectedRevision = 1
		input.Confirmed = true
		input.Files = []runtimeconfig.FileInput{{Path: "/app/secret", Content: strings.Repeat("f", (900<<10)-16), Sensitive: true}}
		saved, err := e.configs.Save(ctx, e.root, "201", "301", input)
		if err != nil {
			t.Fatal(err)
		}
		// Seed serving baseline in default before expanding shared vars.
		base := createInput("base-expand")
		base.RuntimeConfigRevision = saved.Revision
		base.Expected = Expected{ConfigRevision: saved.Revision}
		r1, err := e.service.CreateDeployment(ctx, e.root, "201", "301", base)
		if err != nil {
			t.Fatal(err)
		}
		finishHTTP(t, e, r1)
		var envID string
		if err := e.db.Raw("SELECT id FROM environments WHERE is_default = TRUE").Scan(&envID).Error; err != nil || envID == "" {
			t.Fatalf("resolve default env: %q %v", envID, err)
		}
		mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status) VALUES ('201', '301', ?, ?, 'canary', 'Canary', 'can002', 'ACTIVE')`, envID, e.cluster.ID)
		canaryCfg := input
		canaryCfg.ExpectedRevision = 0
		canarySaved, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", canaryCfg)
		if err != nil {
			t.Fatal(err)
		}

		// Expand shared Secret past 900 KiB.
		secretVal := strings.Repeat("s", 100)
		if _, err := shared.Upsert(ctx, e.root, sharedvar.UpsertInput{
			ScopeType: sharedvar.ScopeInstance, Name: "EXPAND_TOK", Sensitive: true,
			Value: &secretVal, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{"301"},
		}); err != nil {
			t.Fatal(err)
		}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: expected(status(t, e), saved.Revision), IdempotencyKey: "expand-create"}
		if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); !errors.Is(err, authorization.ErrInvalid) || strings.Contains(err.Error(), secretVal) {
			t.Fatalf("expected Preview rejection without secret leak, got %v", err)
		}
		var relBefore int64
		_ = e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&relBefore).Error
		if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in); !errors.Is(err, authorization.ErrInvalid) || strings.Contains(err.Error(), secretVal) {
			t.Fatalf("expected CreateDeployment rejection without secret leak, got %v", err)
		}
		if _, err := e.service.PromoteDeployment(ctx, e.root, "201", "301", PromoteInput{
			SourceDeploymentName: "default", TargetDeploymentName: "canary",
			RuntimeConfigRevision: canarySaved.Revision, ExpectedPolicyRevision: 1,
			Expected: Expected{ConfigRevision: canarySaved.Revision}, IdempotencyKey: "expand-promote",
		}); !errors.Is(err, authorization.ErrInvalid) || strings.Contains(err.Error(), secretVal) {
			t.Fatalf("expected PromoteDeployment rejection without secret leak, got %v", err)
		}
		var relAfter int64
		_ = e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&relAfter).Error
		if relAfter != relBefore {
			t.Fatalf("rejected calls wrote release rows: before=%d after=%d", relBefore, relAfter)
		}
	})

	t.Run("static oversize worker config rejected in both preview and create", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		part := strings.Repeat("a", 8<<10)
		cmd := make([]string, 63)
		args := make([]string, 128)
		for i := range cmd {
			cmd[i] = part
		}
		for i := range args {
			args[i] = part
		}
		oversize := runtimeconfig.DefaultInput()
		oversize.ExpectedRevision = 1
		oversize.Type = runtimeconfig.TypeWorker
		oversize.Port = 0
		oversize.Probe = runtimeconfig.Probe{}
		oversize.Domains = nil
		oversize.ExtraPorts = nil
		oversize.Confirmed = true
		oversize.Command = cmd
		oversize.Args = args
		oversize.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd, Args: args, TimeoutSeconds: 300}
		oversize.Files = []runtimeconfig.FileInput{{Path: "/app/blob", Content: strings.Repeat("f", 600<<10)}}
		saved, err := e.configs.Save(ctx, e.root, "201", "301", oversize)
		if err != nil {
			t.Fatal(err)
		}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "static-oversize"}
		if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected Preview ErrInvalid for static oversize config, got %v", err)
		}
		var relCount int64
		if err := e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&relCount).Error; err != nil || relCount != 0 {
			t.Fatalf("Preview wrote release rows: count=%d err=%v", relCount, err)
		}
		if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected CreateDeployment ErrInvalid for static oversize config, got %v", err)
		}
		if err := e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&relCount).Error; err != nil || relCount != 0 {
			t.Fatalf("CreateDeployment wrote release rows: count=%d err=%v", relCount, err)
		}
	})

	t.Run("unauthorized cross-app secret ref rejected in both preview and create", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		setupFrozenShared(t, e)
		secret := "ultra-secret-val"
		sidecar := runtimeconfig.DefaultInput()
		sidecar.ExpectedRevision = 1
		sidecar.Confirmed = true
		sidecar.Variables = []runtimeconfig.VariableInput{{Name: "TARGET_SECRET", Value: secret, Sensitive: true}}
		if _, err := e.configs.Save(ctx, e.root, "201", "302", sidecar); err != nil {
			t.Fatal(err)
		}
		appCfg := runtimeconfig.DefaultInput()
		appCfg.ExpectedRevision = 1
		appCfg.Confirmed = true
		appCfg.Variables = []runtimeconfig.VariableInput{{Name: "LEAK", Value: "${{two.TARGET_SECRET}}"}}
		saved, err := e.configs.Save(ctx, e.root, "201", "301", appCfg)
		if err != nil {
			t.Fatal(err)
		}
		// Bob is maintainer on 301 (can deploy) but viewer on 302 (no SecretWrite).
		if err := e.db.Create(&model.User{ID: "104", Username: "bob-deploy", PasswordHash: "hash", AuthVersion: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.db.Create(&model.WorkspaceMember{WorkspaceID: "201", UserID: "104", Role: "member"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "104", Role: "maintainer"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := e.db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "302", UserID: "104", Role: "viewer"}).Error; err != nil {
			t.Fatal(err)
		}
		bob := authorization.Principal{UserID: "104", AuthVersion: 1}
		in := CreateInput{ArtifactID: e.artifact, RuntimeConfigRevision: saved.Revision, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "unauth-cross-app"}
		if _, err := e.service.Preview(ctx, bob, "201", "301", in, ""); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("expected Preview rejection without secret leak, got %v", err)
		}
		if _, err := e.service.CreateDeployment(ctx, bob, "201", "301", in); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("expected CreateDeployment rejection without secret leak, got %v", err)
		}
	})

	t.Run("rollback preview parity rejects missing frozen snapshot", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)
		r1 := create(t, e, "rb-prev-1")
		finishHTTP(t, e, r1)
		in2 := createInput("rb-prev-2")
		in2.Expected = expected(status(t, e), 1)
		r2, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in2)
		if err != nil {
			t.Fatal(err)
		}
		finishHTTP(t, e, r2)
		mustExec(t, e.db, "UPDATE application_releases SET encrypted_resolved_env = NULL WHERE id = ?", r1.Release.ID)
		if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{Expected: expected(status(t, e), 1), ExpectedPolicyRevision: 1}, r1.Release.ID); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected rollback Preview ErrInvalid for missing frozen snapshot, got %v", err)
		}
		if _, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: r1.Release.ID, Expected: expected(status(t, e), 1), ExpectedPolicyRevision: 1, IdempotencyKey: "rb-missing-snap"}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("expected Rollback ErrInvalid for missing frozen snapshot, got %v", err)
		}
	})
}

func TestFrozenCiphertextExpansionParityAcrossPreviewCreatePromote(t *testing.T) {
	makeVars := func(ch string) []runtimeconfig.VariableInput {
		val := strings.Repeat(ch, 60<<10)
		vars := make([]runtimeconfig.VariableInput, 9)
		for i := range vars {
			vars[i] = runtimeconfig.VariableInput{Name: fmt.Sprintf("V%d", i+1), Value: val}
		}
		return vars
	}
	tableCounts := func(t *testing.T, db *gorm.DB) map[string]int64 {
		t.Helper()
		tables := []string{
			"application_releases",
			"application_domain_claims",
			"application_runtime_states",
			"deployment_operations",
			"audit_events",
			"idempotency_keys",
		}
		counts := make(map[string]int64, len(tables))
		for _, table := range tables {
			var n int64
			if err := db.Table(table).Count(&n).Error; err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			counts[table] = n
		}
		return counts
	}

	t.Run("double quotes exceed frozen ciphertext limit with zero writes", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)

		// Deploy a valid base release in default slot so PromoteDeployment can
		// reach the target canary slot's frozen snapshot validation.
		base := create(t, e, "quote-base-1")
		finishHTTP(t, e, base)

		var envID string
		if err := e.db.Raw("SELECT id FROM environments WHERE is_default = TRUE").Scan(&envID).Error; err != nil || envID == "" {
			t.Fatalf("resolve default env: %q %v", envID, err)
		}
		mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status) VALUES ('201', '301', ?, ?, 'canary', 'Canary', 'canq01', 'ACTIVE')`, envID, e.cluster.ID)

		quoteCfg := runtimeconfig.DefaultInput()
		quoteCfg.Confirmed = true
		quoteCfg.Variables = makeVars(`"`)
		canarySaved, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", quoteCfg)
		if err != nil {
			t.Fatalf("save canary quote config: %v", err)
		}
		quoteCfg.ExpectedRevision = 1
		defaultSaved, err := e.configs.Save(ctx, e.root, "201", "301", quoteCfg)
		if err != nil {
			t.Fatalf("save default quote config: %v", err)
		}

		before := tableCounts(t, e.db)
		in := CreateInput{
			ArtifactID:             e.artifact,
			RuntimeConfigRevision:  defaultSaved.Revision,
			ExpectedPolicyRevision: 1,
			Expected:               expected(status(t, e), defaultSaved.Revision),
			IdempotencyKey:         "quote-expand-create",
		}
		if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); err == nil || !strings.Contains(err.Error(), "冻结变量快照超过数据库限制") {
			t.Fatalf("expected Preview frozen ciphertext limit error, got %v", err)
		}
		if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in); err == nil || !strings.Contains(err.Error(), "冻结变量快照超过数据库限制") {
			t.Fatalf("expected CreateDeployment frozen ciphertext limit error, got %v", err)
		}
		if _, err := e.service.PromoteDeployment(ctx, e.root, "201", "301", PromoteInput{
			SourceDeploymentName:   "default",
			TargetDeploymentName:   "canary",
			RuntimeConfigRevision:  canarySaved.Revision,
			ExpectedPolicyRevision: 1,
			Expected:               Expected{ConfigRevision: canarySaved.Revision},
			IdempotencyKey:         "quote-expand-promote",
		}); err == nil || !strings.Contains(err.Error(), "冻结变量快照超过数据库限制") {
			t.Fatalf("expected PromoteDeployment frozen ciphertext limit error, got %v", err)
		}
		after := tableCounts(t, e.db)
		for table, want := range before {
			if after[table] != want {
				t.Fatalf("table %s changed rows on rejected quote-expansion calls: before=%d after=%d", table, want, after[table])
			}
		}
	})

	t.Run("ascii letters succeed in preview create and promote", func(t *testing.T) {
		e := setup(t)
		ctx := context.Background()
		e.service.WithFrozenConfig(e.configs)

		letterCfg := runtimeconfig.DefaultInput()
		letterCfg.Confirmed = true
		letterCfg.ExpectedRevision = 1
		letterCfg.Variables = makeVars("a")
		saved, err := e.configs.Save(ctx, e.root, "201", "301", letterCfg)
		if err != nil {
			t.Fatalf("save default letter config: %v", err)
		}
		var envID string
		if err := e.db.Raw("SELECT id FROM environments WHERE is_default = TRUE").Scan(&envID).Error; err != nil || envID == "" {
			t.Fatalf("resolve default env: %q %v", envID, err)
		}
		mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status) VALUES ('201', '301', ?, ?, 'canary', 'Canary', 'cana01', 'ACTIVE')`, envID, e.cluster.ID)
		letterCfg.ExpectedRevision = 0
		canarySaved, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", letterCfg)
		if err != nil {
			t.Fatalf("save canary letter config: %v", err)
		}

		in := CreateInput{
			ArtifactID:             e.artifact,
			RuntimeConfigRevision:  saved.Revision,
			ExpectedPolicyRevision: 1,
			Expected:               Expected{ConfigRevision: saved.Revision},
			IdempotencyKey:         "letter-control-create",
		}
		if _, err := e.service.Preview(ctx, e.root, "201", "301", in, ""); err != nil {
			t.Fatalf("Preview failed for letter control: %v", err)
		}
		r1, err := e.service.CreateDeployment(ctx, e.root, "201", "301", in)
		if err != nil {
			t.Fatalf("CreateDeployment failed for letter control: %v", err)
		}
		finishHTTP(t, e, r1)
		if _, err := e.service.PromoteDeployment(ctx, e.root, "201", "301", PromoteInput{
			SourceDeploymentName:   "default",
			TargetDeploymentName:   "canary",
			RuntimeConfigRevision:  canarySaved.Revision,
			ExpectedPolicyRevision: 1,
			Expected:               Expected{ConfigRevision: canarySaved.Revision},
			IdempotencyKey:         "letter-control-promote",
		}); err != nil {
			t.Fatalf("PromoteDeployment failed for letter control: %v", err)
		}
	})
}

func TestPhase1ReadOnlyIdempotencyDoesNotDeleteExpiredKey(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.service.WithFrozenConfig(e.configs)

	// Base serving release for promote + live replay verification.
	base := create(t, e, "live-replay-deploy")
	finishHTTP(t, e, base)

	// Live non-expired idempotency key still replays identically.
	replayed, err := e.service.CreateDeployment(ctx, e.root, "201", "301", createInput("live-replay-deploy"))
	if err != nil {
		t.Fatalf("expected live idempotency replay to succeed, got %v", err)
	}
	if replayed.Operation.ID != base.Operation.ID {
		t.Fatalf("expected replayed op %q, got %q", base.Operation.ID, replayed.Operation.ID)
	}

	var envID, defaultSlotID string
	if err := e.db.Raw("SELECT id FROM environments WHERE is_default = TRUE").Scan(&envID).Error; err != nil || envID == "" {
		t.Fatalf("resolve default env: %q %v", envID, err)
	}
	if err := e.db.Raw("SELECT id FROM application_deployments WHERE workspace_id = '201' AND application_id = '301' AND environment_id = ? AND slug = 'default'", envID).Scan(&defaultSlotID).Error; err != nil || defaultSlotID == "" {
		t.Fatalf("resolve default slot: %q %v", defaultSlotID, err)
	}
	mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status) VALUES ('201', '301', ?, ?, 'canary', 'Canary', 'canexp', 'ACTIVE')`, envID, e.cluster.ID)
	var canarySlotID string
	if err := e.db.Raw("SELECT id FROM application_deployments WHERE workspace_id = '201' AND application_id = '301' AND environment_id = ? AND slug = 'canary'", envID).Scan(&canarySlotID).Error; err != nil || canarySlotID == "" {
		t.Fatalf("resolve canary slot: %q %v", canarySlotID, err)
	}
	canaryCfg := runtimeconfig.DefaultInput()
	canaryCfg.Confirmed = true
	canarySaved, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", canaryCfg)
	if err != nil {
		t.Fatal(err)
	}

	// Seed expired idempotency_keys rows for both Deploy and Promote.
	deployKey := "expired-deploy-phase1"
	deployIn := CreateInput{
		ArtifactID:             e.artifact,
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               expected(status(t, e), 1),
		IdempotencyKey:         deployKey,
	}
	deployAction := idempotencyAction(Deploy, defaultSlotID)
	if err := e.db.Create(&model.IdempotencyKey{
		WorkspaceID: "201",
		ActorID:     e.root.UserID,
		Action:      deployAction,
		Key:         deployKey,
		Fingerprint: deploymentFingerprint(Deploy, deployIn, ""),
		ResultID:    "99901",
		CreatedAt:   time.Now().Add(-2 * time.Hour),
		ExpiresAt:   time.Now().Add(-time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}

	promoteKey := "expired-promote-phase1"
	promoteIn := PromoteInput{
		SourceDeploymentName:   "default",
		TargetDeploymentName:   "canary",
		RuntimeConfigRevision:  canarySaved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: canarySaved.Revision},
		IdempotencyKey:         promoteKey,
	}
	promoteAction := idempotencyAction(Promote, canarySlotID)
	if err := e.db.Create(&model.IdempotencyKey{
		WorkspaceID: "201",
		ActorID:     e.root.UserID,
		Action:      promoteAction,
		Key:         promoteKey,
		Fingerprint: deploymentFingerprint(Promote, promoteIn, envID+":default->"+envID+":canary"),
		ResultID:    "99902",
		CreatedAt:   time.Now().Add(-2 * time.Hour),
		ExpiresAt:   time.Now().Add(-time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Fail Phase 2 artifact verification; Phase 1 must leave expired rows intact.
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error {
		return ErrArtifactInvalid
	})
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", deployIn); !errors.Is(err, ErrArtifactInvalid) {
		t.Fatalf("expected Phase 2 ErrArtifactInvalid on CreateDeployment, got %v", err)
	}
	if _, err := e.service.PromoteDeployment(ctx, e.root, "201", "301", promoteIn); !errors.Is(err, ErrArtifactInvalid) {
		t.Fatalf("expected Phase 2 ErrArtifactInvalid on PromoteDeployment, got %v", err)
	}

	var deployExpiredCount, promoteExpiredCount int64
	if err := e.db.Model(&model.IdempotencyKey{}).Where("action = ? AND \"key\" = ?", deployAction, deployKey).Count(&deployExpiredCount).Error; err != nil || deployExpiredCount != 1 {
		t.Fatalf("Phase 1 CreateDeployment deleted expired idempotency row: count=%d err=%v", deployExpiredCount, err)
	}
	if err := e.db.Model(&model.IdempotencyKey{}).Where("action = ? AND \"key\" = ?", promoteAction, promoteKey).Count(&promoteExpiredCount).Error; err != nil || promoteExpiredCount != 1 {
		t.Fatalf("Phase 1 PromoteDeployment deleted expired idempotency row: count=%d err=%v", promoteExpiredCount, err)
	}
}

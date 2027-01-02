package deployment

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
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

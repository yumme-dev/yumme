package workerexec

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuntimeChangeMapsPreDeployHookAndCron(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	cmd := deployCommand("DEPLOY", "op-map-1", 1, false)
	cmd.Config.PreDeployHook = &platformv1.PreDeployHook{
		Command:        []string{"/app/migrate"},
		Args:           []string{"--up"},
		TimeoutSeconds: 90,
		WorkingDir:     "/app",
	}
	cmd.Config.Type = "CRONJOB"
	cmd.Config.Cron = &platformv1.CronSchedule{
		Schedule:          "*/10 * * * *",
		ConcurrencyPolicy: "Forbid",
	}
	_, material, err := executor.runtimeChange(cmd)
	if err != nil {
		t.Fatalf("runtimeChange: %v", err)
	}
	if material.View.PreDeployHook == nil || material.View.PreDeployHook.TimeoutSeconds != 90 || material.View.PreDeployHook.WorkingDir != "/app" {
		t.Fatalf("unexpected PreDeployHook mapping: %+v", material.View.PreDeployHook)
	}
	if material.View.Cron == nil || material.View.Cron.Schedule != "*/10 * * * *" || material.View.Cron.ConcurrencyPolicy != "Forbid" {
		t.Fatalf("unexpected Cron mapping: %+v", material.View.Cron)
	}
}

func TestDeployPreDeployHookTwoPhaseAndDeletedJob(t *testing.T) {
	executor, client, _, _ := newExecutorFixture(t)
	executor.options.ObserveInterval = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := deployCommand("DEPLOY", "op-hook-1", 1, false)
	cmd.DeploymentId = "slot-1"
	cmd.Config.PreDeployHook = &platformv1.PreDeployHook{Command: []string{"/app/migrate"}, TimeoutSeconds: 60}

	// Phase 1: unauthorized -> creates suspended Job, emits PREPARED, does NOT create Deployment.
	em1 := newRecordingEmitter()
	if err := executor.Deploy(ctx, cmd, false, em1); err != nil {
		t.Fatalf("phase 1 deploy: %v", err)
	}
	if len(em1.observations) != 1 || em1.observations[0].HookPhase != kube.HookPhasePrepared || em1.observations[0].HookJobUid == "" {
		t.Fatalf("expected single PREPARED observation with UID, got %+v", em1.observations)
	}
	if _, err := client.AppsV1().Deployments(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{}); err == nil {
		t.Fatal("Deployment must NOT be created during phase 1 PREPARED")
	}

	// Phase 2: authorized -> deleted hook job emits PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN without recreating.
	jobUID := em1.observations[0].HookJobUid
	change, _, err := executor.runtimeChange(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.BatchV1().Jobs(testRuntimeNamespace).Delete(ctx, kube.HookJobName(change), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	cmdAuth := deployCommand("DEPLOY", "op-hook-1", 1, false)
	cmdAuth.DeploymentId = "slot-1"
	cmdAuth.AuthorizedHookJobUid = jobUID
	cmdAuth.Config.PreDeployHook = cmd.Config.PreDeployHook

	em2 := newRecordingEmitter()
	if err := executor.Deploy(ctx, cmdAuth, false, em2); err != nil {
		t.Fatalf("phase 2 deleted job deploy: %v", err)
	}
	if len(em2.observations) != 1 || em2.observations[0].Kind != observationKindFailed || em2.observations[0].ErrorCode != hookErrorCodeOutcomeUnknown {
		t.Fatalf("expected terminal FAILED with PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN, got %+v", em2.observations)
	}
	if _, err := client.BatchV1().Jobs(testRuntimeNamespace).Get(ctx, kube.HookJobName(change), metav1.GetOptions{}); err == nil {
		t.Fatal("deleted hook job must NEVER be recreated")
	}
}

func TestDeployCronJobLifecycleAndTrigger(t *testing.T) {
	executor, client, _, _ := newExecutorFixture(t)
	executor.options.ObserveInterval = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := deployCommand("DEPLOY", "op-cron-1", 1, false)
	cmd.DeploymentId = "slot-cron-1"
	cmd.Config.Type = "CRONJOB"
	cmd.Config.Command = []string{"/bin/echo", "hi"}
	cmd.Config.Cron = &platformv1.CronSchedule{Schedule: "*/5 * * * *", ConcurrencyPolicy: "Forbid"}

	// RESTART must fail closed.
	restartCmd := deployCommand("RESTART", "op-cron-restart", 2, false)
	restartCmd.Config.Type = "CRONJOB"
	restartCmd.Config.Cron = cmd.Config.Cron
	if err := executor.Deploy(ctx, restartCmd, false, newRecordingEmitter()); err == nil {
		t.Fatal("expected RESTART on CRONJOB to fail closed")
	}

	em := newRecordingEmitter()
	if err := executor.Deploy(ctx, cmd, false, em); err != nil {
		t.Fatalf("cron deploy: %v", err)
	}
	if len(em.observations) == 0 || em.observations[len(em.observations)-1].Kind != observationKindObserved || em.observations[len(em.observations)-1].CronObservation == nil {
		t.Fatalf("expected OBSERVED with CronObservation, got %+v", em.observations)
	}

	// TriggerCronJob creates an owned one-off Job.
	res, err := executor.TriggerCronJob(ctx, &platformv1.WorkerCronTriggerCommand{
		RequestId:     "req-1",
		WorkspaceId:   testWorkspace,
		ApplicationId: testApplication,
		OperationId:   "trig-op-1",
		CronjobName:   expectedDeploymentName(),
	})
	if err != nil {
		t.Fatalf("TriggerCronJob: %v", err)
	}
	if res.ErrorCode != "" || res.JobName == "" || res.JobUid == "" {
		t.Fatalf("unexpected TriggerCronJob result: %+v", res)
	}

	// STOP suspends the CronJob and emits STOPPED.
	stopCmd := deployCommand("STOP", "op-cron-stop", 2, false)
	stopCmd.DeploymentId = "slot-cron-1"
	stopCmd.Config.Type = "CRONJOB"
	stopCmd.Config.Cron = cmd.Config.Cron
	// Align CronJob generation/op labels so SuspendCronJob ownership passes.
	cj, err := client.BatchV1().CronJobs(testRuntimeNamespace).Get(ctx, expectedDeploymentName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cj.Status = batchv1.CronJobStatus{}
	_ = corev1.Pod{}
	emStop := newRecordingEmitter()
	if err := executor.Deploy(ctx, stopCmd, false, emStop); err != nil {
		t.Fatalf("cron stop: %v", err)
	}
	if len(emStop.observations) == 0 || emStop.observations[len(emStop.observations)-1].Kind != observationKindStopped || !emStop.observations[len(emStop.observations)-1].CronObservation.Suspended {
		t.Fatalf("expected STOPPED with Suspended=true, got %+v", emStop.observations)
	}
}

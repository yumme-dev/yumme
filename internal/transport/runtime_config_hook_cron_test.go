package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"
	"github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// setupRuntimeConfigHandler seeds one workspace/application plus the default
// environment and slot, then wires the RuntimeConfig RPC handler against the
// real domain service.
func setupRuntimeConfigHandler(t *testing.T) (*RuntimeConfigHandler, context.Context) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true, AuthVersion: 1},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		"INSERT INTO environments(id,slug,name,registry_id,is_default) VALUES(10,'prod','Production',601,TRUE)",
		"INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(10,501,TRUE)",
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	testkit.SeedDeployments(t, db)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	handler := &RuntimeConfigHandler{Service: cfgSvc, Log: zap.NewNop()}
	root := authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true}
	return handler, authorization.WithPrincipal(context.Background(), root)
}

// TestRuntimeConfigTransportHookAndCronMapping drives SaveRuntimeConfig,
// GetRuntimeConfig, RestoreRuntimeConfig and CompareRuntimeConfigs with
// pre-deploy hook and cron payloads and verifies the proto mapping round-trips
// through persistence without dropping fields.
func TestRuntimeConfigTransportHookAndCronMapping(t *testing.T) {
	handler, ctx := setupRuntimeConfigHandler(t)

	resources := &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 512}
	save, err := handler.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", Type: runtimeconfig.TypeWorker, Confirmed: true, ExpectedRevision: 0,
		Resources:     resources,
		PreDeployHook: &platformv1.PreDeployHook{Command: []string{"/app/migrate", "--lock"}, Args: []string{"--fast"}, TimeoutSeconds: 120, WorkingDir: "/work"},
	}))
	if err != nil {
		t.Fatalf("SaveRuntimeConfig(worker+hook): %v", err)
	}
	hook := save.Msg.Config.PreDeployHook
	if hook == nil || len(hook.Command) != 2 || hook.Command[1] != "--lock" || len(hook.Args) != 1 || hook.TimeoutSeconds != 120 || hook.WorkingDir != "/work" {
		t.Fatalf("saved hook mapping = %+v", hook)
	}
	if save.Msg.Config.Cron != nil {
		t.Fatalf("worker config must not map a cron: %+v", save.Msg.Config.Cron)
	}

	got, err := handler.GetRuntimeConfig(ctx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{WorkspaceId: "201", ApplicationId: "301"}))
	if err != nil {
		t.Fatalf("GetRuntimeConfig: %v", err)
	}
	hook = got.Msg.Config.PreDeployHook
	if hook == nil || hook.TimeoutSeconds != 120 || hook.WorkingDir != "/work" || len(hook.Command) != 2 {
		t.Fatalf("fetched hook mapping = %+v", hook)
	}

	// CRONJOB revision on the same (pre-deployment) slot.
	cronSave, err := handler.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", Type: runtimeconfig.TypeCronJob, Confirmed: true, ExpectedRevision: 1,
		Resources: resources,
		Cron:      &platformv1.CronSchedule{Schedule: "0 2 * * *", TimeZone: "UTC", SuccessfulJobsHistoryLimit: 5, FailedJobsHistoryLimit: 1},
	}))
	if err != nil {
		t.Fatalf("SaveRuntimeConfig(cronjob): %v", err)
	}
	cron := cronSave.Msg.Config.Cron
	if cron == nil || cron.Schedule != "0 2 * * *" || cron.TimeZone != "UTC" || cron.ConcurrencyPolicy != "Forbid" || cron.SuccessfulJobsHistoryLimit != 5 || cron.FailedJobsHistoryLimit != 1 {
		t.Fatalf("saved cron mapping = %+v", cron)
	}
	if cronSave.Msg.Config.PreDeployHook != nil {
		t.Fatalf("cronjob config must not map a hook: %+v", cronSave.Msg.Config.PreDeployHook)
	}

	// Compare surfaces the two new field names.
	compare, err := handler.CompareRuntimeConfigs(ctx, connect.NewRequest(&platformv1.CompareRuntimeConfigsRequest{
		WorkspaceId: "201", ApplicationId: "301", BaseRevision: 1, TargetRevision: 2,
	}))
	if err != nil {
		t.Fatalf("CompareRuntimeConfigs: %v", err)
	}
	fields := map[string]bool{}
	for _, change := range compare.Msg.Changes {
		fields[change.Field] = true
	}
	if !fields["pre_deploy_hook"] || !fields["cron"] {
		t.Fatalf("compare changes missing hook/cron fields: %+v", compare.Msg.Changes)
	}

	// Restore revision 1 (hook) over revision 2: expectedRevision is the
	// current latest revision; the new revision carries the hook again.
	restore, err := handler.RestoreRuntimeConfig(ctx, connect.NewRequest(&platformv1.RestoreRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", SourceRevision: 1, ExpectedRevision: 2, IdempotencyKey: "transport-restore-hook-1",
	}))
	if err != nil {
		t.Fatalf("RestoreRuntimeConfig: %v", err)
	}
	hook = restore.Msg.Config.PreDeployHook
	if hook == nil || hook.TimeoutSeconds != 120 || restore.Msg.Config.Cron != nil {
		t.Fatalf("restored mapping = hook %+v cron %+v", hook, restore.Msg.Config.Cron)
	}
}

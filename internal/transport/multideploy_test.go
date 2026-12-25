package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// TestMultiDeploymentTransportHandlers drives the multi-deployment RPCs end to
// end against real domain services: application deployment slots (list/create/
// update/delete + clone_from_deployment), slot-scoped runtime configs, and
// slot-scoped deployment operations including same-environment cross-slot
// promotion.
func TestMultiDeploymentTransportHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", AddressSuffix: "axk101", DeployMode: "IMAGE"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	invSvc := inventory.NewService(db, access, box)
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, invSvc, cfgSvc)
	deploySvc := deployment.NewService(db, access, cfgSvc, buildSvc, noopDeployVerifier{})
	appSvc := application.NewService(db, access, deploySvc, buildSvc).WithConfigCloner(cfgSvc)

	appH := &ApplicationHandler{Service: appSvc, Log: zap.NewNop()}
	cfgH := &RuntimeConfigHandler{Service: cfgSvc, Log: zap.NewNop()}
	deployH := &DeploymentHandler{Service: deploySvc, Log: zap.NewNop()}
	invH := &InventoryHandler{Service: invSvc, Log: zap.NewNop()}

	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	rootCtx := authorization.WithPrincipal(context.Background(), root)

	clusterDefault, err := invSvc.CreateCluster(rootCtx, root, inventory.ClusterInput{Name: "Default Cluster", WorkerID: "worker-default", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterWorker, err := invSvc.CreateCluster(rootCtx, root, inventory.ClusterInput{Name: "Worker Cluster", WorkerID: "worker-slot", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := invSvc.CreateRegistry(rootCtx, root, inventory.RegistryInput{
		Name: "Main Registry", URL: "https://registry.example.com", RepositoryPrefix: "org", Username: "u", Password: "p",
	})
	if err != nil {
		t.Fatal(err)
	}
	markClusterAndRegistryReady(t, db, clusterDefault.ID, "cluster-default", reg.ID)
	markClusterAndRegistryReady(t, db, clusterWorker.ID, "cluster-worker", reg.ID)

	prodResp, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Production", ClusterIds: []string{clusterDefault.ID, clusterWorker.ID},
		DefaultClusterId: clusterDefault.ID, RegistryId: reg.ID, BaseDomain: "prod.example.com", IsDefault: true,
	}))
	if err != nil {
		t.Fatalf("CreateEnvironment(prod): %v", err)
	}
	prodEnv := prodResp.Msg.GetEnvironment()

	// Enabling the app environment auto-seeds the built-in default slot.
	if _, err := appH.EnableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	})); err != nil {
		t.Fatalf("EnableApplicationEnvironment: %v", err)
	}

	// 1. ListApplicationDeployments: exactly the seeded default slot.
	initial, err := appH.ListApplicationDeployments(rootCtx, connect.NewRequest(&platformv1.ListApplicationDeploymentsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil {
		t.Fatalf("ListApplicationDeployments: %v", err)
	}
	if len(initial.Msg.Deployments) != 1 {
		t.Fatalf("expected 1 seeded deployment slot, got %d", len(initial.Msg.Deployments))
	}
	seeded := initial.Msg.Deployments[0]
	if seeded.GetSlug() != "default" || seeded.GetEnvironmentSlug() != "prod" || seeded.GetClusterId() != clusterDefault.ID ||
		seeded.GetStatus() != application.AppDeploymentActive || seeded.GetRevision() != 1 || seeded.GetCreatedAt() == "" || seeded.GetUpdatedAt() == "" {
		t.Fatalf("unexpected seeded default slot: %+v", seeded)
	}

	// 2. Save confirmed configs on the default and worker slots with distinct
	// variable values so slot isolation is observable.
	saveSlotConfig := func(deployment, variableValue, key string, expectedRevision int64) *platformv1.RuntimeConfig {
		t.Helper()
		resp, err := cfgH.SaveRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
			WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: deployment,
			Type: runtimeconfig.TypeHTTP, Port: 8080, Replicas: 1, Confirmed: true,
			ExpectedRevision: expectedRevision, IdempotencyKey: key,
			Probe:     &platformv1.RuntimeProbe{Path: "/healthz", InitialDelaySeconds: 5, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
			Resources: &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 512},
			Variables: []*platformv1.RuntimeVariableInput{{Name: "APP_ENV", Value: variableValue}},
		}))
		if err != nil {
			t.Fatalf("SaveRuntimeConfig(slot=%q): %v", deployment, err)
		}
		return resp.Msg.GetConfig()
	}
	defaultCfg := saveSlotConfig("", "default-value", "cfg-slot-default-1", 0)
	if defaultCfg.GetDeploymentName() != "default" || defaultCfg.GetRevision() != 1 {
		t.Fatalf("unexpected default slot config: %+v", defaultCfg)
	}
	workerCfg := saveSlotConfig("worker", "worker-value", "cfg-slot-worker-1", 0)
	if workerCfg.GetDeploymentName() != "worker" || workerCfg.GetRevision() != 1 {
		t.Fatalf("unexpected worker slot config: %+v", workerCfg)
	}

	// 3. CreateApplicationDeployment binds the worker slot to the second cluster.
	created, err := appH.CreateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
		ClusterId: clusterWorker.ID, Slug: "worker", Name: "Worker Slot", Description: "canary lane",
	}))
	if err != nil {
		t.Fatalf("CreateApplicationDeployment(worker): %v", err)
	}
	workerSlot := created.Msg.GetDeployment()
	if workerSlot.GetSlug() != "worker" || workerSlot.GetClusterId() != clusterWorker.ID || workerSlot.GetClusterName() != "Worker Cluster" ||
		workerSlot.GetStatus() != application.AppDeploymentActive || workerSlot.GetRevision() != 1 || workerSlot.GetAddressSuffix() == "" {
		t.Fatalf("unexpected created worker slot: %+v", workerSlot)
	}

	// Same slug again must conflict; an invalid slug must be rejected.
	if _, err := appH.CreateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, Slug: "worker", Name: "Dup",
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("duplicate slot expected Aborted, got %v", err)
	}
	if _, err := appH.CreateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, Slug: "Bad_Slug", Name: "Bad",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid slug expected InvalidArgument, got %v", err)
	}

	// 4. CreateApplicationDeployment with clone_from_deployment copies the
	// source slot's latest confirmed config as an unconfirmed draft.
	cloned, err := appH.CreateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
		Slug: "canary", Name: "Canary Slot", CloneFromDeployment: "worker",
	}))
	if err != nil {
		t.Fatalf("CreateApplicationDeployment(canary, clone): %v", err)
	}
	canarySlot := cloned.Msg.GetDeployment()
	if canarySlot.GetSlug() != "canary" || canarySlot.GetStatus() != application.AppDeploymentActive {
		t.Fatalf("unexpected created canary slot: %+v", canarySlot)
	}
	clonedCfg, err := cfgH.GetRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "canary",
	}))
	if err != nil {
		t.Fatalf("GetRuntimeConfig(canary): %v", err)
	}
	got := clonedCfg.Msg.GetConfig()
	if got.GetDeploymentName() != "canary" || got.GetRevision() != 1 || got.GetConfirmed() {
		t.Fatalf("cloned draft must be unconfirmed revision 1 on the canary slot: %+v", got)
	}
	if len(got.GetVariables()) != 1 || got.GetVariables()[0].GetValue() != "worker-value" {
		t.Fatalf("cloned draft lost source variables: %+v", got.GetVariables())
	}

	// 5. List now shows three slots with default ordered first.
	listed, err := appH.ListApplicationDeployments(rootCtx, connect.NewRequest(&platformv1.ListApplicationDeploymentsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil {
		t.Fatalf("ListApplicationDeployments after create: %v", err)
	}
	if len(listed.Msg.Deployments) != 3 || listed.Msg.Deployments[0].GetSlug() != "default" {
		t.Fatalf("unexpected slot list: %+v", listed.Msg.Deployments)
	}

	// 6. GetRuntimeConfig is slot-scoped: worker and default stay isolated.
	for _, tc := range []struct {
		deployment string
		wantValue  string
	}{
		{deployment: "worker", wantValue: "worker-value"},
		{deployment: "", wantValue: "default-value"},
	} {
		resp, err := cfgH.GetRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{
			WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: tc.deployment,
		}))
		if err != nil {
			t.Fatalf("GetRuntimeConfig(slot=%q): %v", tc.deployment, err)
		}
		cfg := resp.Msg.GetConfig()
		if cfg.GetDeploymentName() != "default" && cfg.GetDeploymentName() != tc.deployment {
			t.Fatalf("GetRuntimeConfig(slot=%q) returned slot %q", tc.deployment, cfg.GetDeploymentName())
		}
		if len(cfg.GetVariables()) != 1 || cfg.GetVariables()[0].GetValue() != tc.wantValue {
			t.Fatalf("slot %q leaked another slot's variables: %+v", tc.deployment, cfg.GetVariables())
		}
	}

	// 7. Slot-scoped deployments carry the deployment name on release and
	// operation, and GetRuntimeStatus resolves per slot.
	deploySlot := func(deployment, key string) *platformv1.Deployment {
		t.Helper()
		resp, err := deployH.CreateDeployment(rootCtx, connect.NewRequest(&platformv1.CreateDeploymentRequest{
			WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: deployment,
			ImageRef:               "docker.io/library/nginx:1.27-alpine",
			RuntimeConfigRevision:  1,
			ExpectedPolicyRevision: prodEnv.Revision,
			Expected:               &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 1},
			IdempotencyKey:         key,
		}))
		if err != nil {
			t.Fatalf("CreateDeployment(slot=%q): %v", deployment, err)
		}
		return resp.Msg.GetDeployment()
	}
	defaultDeploy := deploySlot("", "deploy-slot-default-1")
	if defaultDeploy.GetRelease().GetDeploymentName() != "default" || defaultDeploy.GetOperation().GetDeploymentName() != "default" {
		t.Fatalf("default slot deployment missing deployment_name: %+v", defaultDeploy)
	}
	workerDeploy := deploySlot("worker", "deploy-slot-worker-1")
	if workerDeploy.GetRelease().GetDeploymentName() != "worker" || workerDeploy.GetOperation().GetDeploymentName() != "worker" {
		t.Fatalf("worker slot deployment missing deployment_name: %+v", workerDeploy)
	}

	workerStatus, err := deployH.GetRuntimeStatus(rootCtx, connect.NewRequest(&platformv1.GetRuntimeStatusRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "worker",
	}))
	if err != nil || workerStatus.Msg.GetStatus().GetDeploymentName() != "worker" {
		t.Fatalf("GetRuntimeStatus(worker) mismatch: resp=%+v err=%v", workerStatus, err)
	}
	defaultStatus, err := deployH.GetRuntimeStatus(rootCtx, connect.NewRequest(&platformv1.GetRuntimeStatusRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil || defaultStatus.Msg.GetStatus().GetDeploymentName() != "default" {
		t.Fatalf("GetRuntimeStatus(default) mismatch: resp=%+v err=%v", defaultStatus, err)
	}

	workerList, err := deployH.ListDeployments(rootCtx, connect.NewRequest(&platformv1.ListDeploymentsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "worker",
	}))
	if err != nil || len(workerList.Msg.Deployments) != 1 || workerList.Msg.Deployments[0].GetRelease().GetDeploymentName() != "worker" {
		t.Fatalf("ListDeployments(worker) mismatch: resp=%+v err=%v", workerList, err)
	}

	// 8. Same-environment cross-slot promotion: (prod, default) → (prod, stage).
	// The target is a fresh slot with a confirmed config, no runtime state and
	// no active operation (a slot's own active DEPLOY operation blocks both
	// promotion and deletion).
	if _, err := appH.CreateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
		ClusterId: clusterWorker.ID, Slug: "stage", Name: "Stage Slot",
	})); err != nil {
		t.Fatalf("CreateApplicationDeployment(stage): %v", err)
	}
	saveSlotConfig("stage", "stage-value", "cfg-slot-stage-1", 0)
	promoteReq := &platformv1.PromoteDeploymentRequest{
		WorkspaceId:            "201",
		ApplicationId:          "301",
		SourceEnvironmentId:    prodEnv.Id,
		TargetEnvironmentId:    prodEnv.Id,
		SourceDeploymentName:   "",
		TargetDeploymentName:   "stage",
		SourceReleaseId:        defaultDeploy.GetRelease().GetId(),
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: prodEnv.Revision,
		Expected:               &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 1},
		IdempotencyKey:         "promote-default-to-stage-1",
	}
	promoted, err := deployH.PromoteDeployment(rootCtx, connect.NewRequest(promoteReq))
	if err != nil {
		t.Fatalf("PromoteDeployment(default→stage): %v", err)
	}
	if promoted.Msg.GetRelease().GetDeploymentName() != "stage" || promoted.Msg.GetOperation().GetDeploymentName() != "stage" ||
		promoted.Msg.GetRelease().GetEnvironmentId() != prodEnv.Id {
		t.Fatalf("promoted release must land on the stage slot: %+v", promoted.Msg)
	}
	// Self-promotion within one slot must be rejected.
	if _, err := deployH.PromoteDeployment(rootCtx, connect.NewRequest(&platformv1.PromoteDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301",
		SourceEnvironmentId: prodEnv.Id, TargetEnvironmentId: prodEnv.Id,
		SourceDeploymentName: "worker", TargetDeploymentName: "worker",
		SourceReleaseId:        workerDeploy.GetRelease().GetId(),
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: prodEnv.Revision,
		Expected:               &platformv1.ExpectedRuntime{Generation: 1, ConfigRevision: 1},
		IdempotencyKey:         "promote-worker-to-worker",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("same-slot promotion expected InvalidArgument, got %v", err)
	}

	// 9. UpdateApplicationDeployment renames with optimistic locking only.
	updated, err := appH.UpdateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.UpdateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
		DeploymentName: "worker", Name: "Worker Slot Renamed", ExpectedRevision: workerSlot.GetRevision(),
	}))
	if err != nil {
		t.Fatalf("UpdateApplicationDeployment: %v", err)
	}
	if updated.Msg.GetDeployment().GetName() != "Worker Slot Renamed" || updated.Msg.GetDeployment().GetRevision() != 2 {
		t.Fatalf("unexpected updated slot: %+v", updated.Msg.GetDeployment())
	}
	if _, err := appH.UpdateApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.UpdateApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
		DeploymentName: "worker", Name: "Stale", ExpectedRevision: 1,
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale update expected Aborted, got %v", err)
	}

	// 10. DeleteApplicationDeployment: an active operation blocks deletion of
	// the deployed worker slot (fail-closed), the never-deployed canary hard
	// deletes, and the default slot is undeletable.
	if _, err := appH.DeleteApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.DeleteApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "worker",
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("deleting a slot with an active operation expected Aborted, got %v", err)
	}
	deleted, err := appH.DeleteApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.DeleteApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "canary",
	}))
	if err != nil || deleted.Msg.GetState() != application.CleanupDeleted {
		t.Fatalf("DeleteApplicationDeployment(canary) mismatch: resp=%+v err=%v", deleted, err)
	}
	if _, err := appH.DeleteApplicationDeployment(rootCtx, connect.NewRequest(&platformv1.DeleteApplicationDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id, DeploymentName: "default",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("deleting the default slot expected InvalidArgument, got %v", err)
	}

	// The deleted canary slot disappears from the list; default, worker and
	// stage remain.
	final, err := appH.ListApplicationDeployments(rootCtx, connect.NewRequest(&platformv1.ListApplicationDeploymentsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil || len(final.Msg.Deployments) != 3 {
		t.Fatalf("expected 3 slots after canary deletion: resp=%+v err=%v", final, err)
	}
}

package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type noopDeployVerifier struct{}

func (noopDeployVerifier) Verify(context.Context, deployment.ArtifactSnapshot) error { return nil }

func markClusterAndRegistryReady(t *testing.T, db *gorm.DB, clusterID, clusterUID, registryID string) {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Table("clusters").Where("id = ?", clusterID).Updates(map[string]any{
		"status":        "ACTIVE",
		"cluster_uid":   clusterUID,
		"os":            "linux",
		"arch":          "amd64",
		"last_seen":     now,
		"build_ready":   true,
		"runtime_ready": true,
		"ingress_ready": true,
		"metrics_ready": true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("registries").Where("id = ?", registryID).Updates(map[string]any{
		"status":            "ACTIVE",
		"verified_at":       now,
		"verified_revision": gorm.Expr("revision"),
	}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestMultiEnvironmentTransportHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", DeployMode: "IMAGE"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "pgdb", DeployMode: "TEMPLATE", TemplateID: "postgres"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{33}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	invSvc := inventory.NewService(db, access, box)
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, invSvc, cfgSvc)
	deploySvc := deployment.NewService(db, access, cfgSvc, buildSvc, noopDeployVerifier{})
	appSvc := application.NewService(db, access, deploySvc, buildSvc)
	catalogSvc := catalogdomain.NewService(db, access)
	if err := catalogSvc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	memStore := testkit.NewMemoryObjectStore()
	backupSvc, err := backup.NewService(backup.Config{
		DB: db, Access: access, Catalog: catalogSvc, RuntimeConfigs: cfgSvc, Store: memStore, Box: box,
	})
	if err != nil {
		t.Fatal(err)
	}

	invH := &InventoryHandler{Service: invSvc, Log: zap.NewNop()}
	appH := &ApplicationHandler{Service: appSvc, Log: zap.NewNop()}
	cfgH := &RuntimeConfigHandler{Service: cfgSvc, Log: zap.NewNop()}
	deployH := &DeploymentHandler{Service: deploySvc, Log: zap.NewNop()}
	backupH := &BackupHandler{Service: backupSvc, Log: zap.NewNop()}

	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	member := authorization.Principal{UserID: "102", AuthVersion: 1}
	rootCtx := authorization.WithPrincipal(context.Background(), root)
	memberCtx := authorization.WithPrincipal(context.Background(), member)

	clusterProd, err := invSvc.CreateCluster(rootCtx, root, inventory.ClusterInput{Name: "Prod Cluster", WorkerID: "worker-prod", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterStaging, err := invSvc.CreateCluster(rootCtx, root, inventory.ClusterInput{Name: "Staging Cluster", WorkerID: "worker-staging", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := invSvc.CreateRegistry(rootCtx, root, inventory.RegistryInput{
		Name: "Main Registry", URL: "https://registry.example.com", RepositoryPrefix: "org", Username: "u", Password: "p",
	})
	if err != nil {
		t.Fatal(err)
	}
	markClusterAndRegistryReady(t, db, clusterProd.ID, "cluster-prod", reg.ID)
	markClusterAndRegistryReady(t, db, clusterStaging.ID, "cluster-staging", reg.ID)

	// 1. InventoryService Environment CRUD RPCs and error mappings.
	if _, err := invH.CreateEnvironment(memberCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Production", ClusterIds: []string{clusterProd.ID}, DefaultClusterId: clusterProd.ID, RegistryId: reg.ID, BaseDomain: "prod.example.com",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("non-admin CreateEnvironment expected PermissionDenied, got %v", err)
	}

	prodResp, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Production", Description: "Prod env",
		ClusterIds: []string{clusterProd.ID}, DefaultClusterId: clusterProd.ID, RegistryId: reg.ID, BaseDomain: "prod.example.com",
		ResourceDefault: &platformv1.ExecutionResources{CpuMillis: 250, MemoryMib: 256},
		ResourceLimits:  &platformv1.ExecutionResources{CpuMillis: 2000, MemoryMib: 2048},
		SortOrder:       10, IsDefault: true, AutoRecoveryEnabled: true,
	}))
	if err != nil {
		t.Fatalf("CreateEnvironment(prod): %v", err)
	}
	prodEnv := prodResp.Msg.GetEnvironment()
	if prodEnv.GetSlug() != "prod" || !prodEnv.GetIsDefault() || prodEnv.GetDefaultClusterName() != "Prod Cluster" || prodEnv.GetRevision() != 1 {
		t.Fatalf("unexpected prod environment: %+v", prodEnv)
	}

	if _, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Dup", ClusterIds: []string{clusterProd.ID}, DefaultClusterId: clusterProd.ID, RegistryId: reg.ID, BaseDomain: "dup.example.com",
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate slug expected AlreadyExists, got %v", err)
	}
	if _, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "kube", Name: "Reserved", ClusterIds: []string{clusterProd.ID}, DefaultClusterId: clusterProd.ID, RegistryId: reg.ID, BaseDomain: "bad.example.com",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("reserved slug expected InvalidArgument, got %v", err)
	}

	stagingResp, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "staging", Name: "Staging", ClusterIds: []string{clusterStaging.ID, clusterProd.ID}, DefaultClusterId: clusterStaging.ID, RegistryId: reg.ID, BaseDomain: "staging.example.com",
		SortOrder: 20,
	}))
	if err != nil {
		t.Fatalf("CreateEnvironment(staging): %v", err)
	}
	stagingEnv := stagingResp.Msg.GetEnvironment()

	devResp, err := invH.CreateEnvironment(rootCtx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "dev", Name: "Dev", ClusterIds: []string{clusterStaging.ID}, DefaultClusterId: clusterStaging.ID, RegistryId: reg.ID, BaseDomain: "dev.example.com",
		SortOrder: 30,
	}))
	if err != nil {
		t.Fatalf("CreateEnvironment(dev): %v", err)
	}
	devEnv := devResp.Msg.GetEnvironment()

	updResp, err := invH.UpdateEnvironment(rootCtx, connect.NewRequest(&platformv1.UpdateEnvironmentRequest{
		EnvironmentId: stagingEnv.Id, Name: "Staging QA", Description: "Updated",
		ClusterIds: []string{clusterStaging.ID, clusterProd.ID}, DefaultClusterId: clusterStaging.ID, RegistryId: reg.ID, BaseDomain: "staging.example.com",
		SortOrder: 15, ExpectedRevision: stagingEnv.Revision,
	}))
	if err != nil {
		t.Fatalf("UpdateEnvironment: %v", err)
	}
	stagingEnv = updResp.Msg.GetEnvironment()
	if stagingEnv.Name != "Staging QA" || stagingEnv.Revision != 2 || len(stagingEnv.GetClusters()) != 2 {
		t.Fatalf("unexpected updated staging env: %+v", stagingEnv)
	}
	if _, err := invH.UpdateEnvironment(rootCtx, connect.NewRequest(&platformv1.UpdateEnvironmentRequest{
		EnvironmentId: stagingEnv.Id, Name: "Stale", ClusterIds: []string{clusterStaging.ID, clusterProd.ID}, DefaultClusterId: clusterStaging.ID, RegistryId: reg.ID,
		BaseDomain: "staging.example.com", ExpectedRevision: 1,
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale UpdateEnvironment expected Aborted, got %v", err)
	}

	listResp, err := invH.ListEnvironments(rootCtx, connect.NewRequest(&platformv1.ListEnvironmentsRequest{}))
	if err != nil {
		t.Fatalf("ListEnvironments: %v", err)
	}
	if len(listResp.Msg.Environments) != 3 || listResp.Msg.Environments[0].Slug != "prod" {
		t.Fatalf("unexpected environments list: %+v", listResp.Msg.Environments)
	}

	// SetDefaultEnvironment flip and restore.
	if _, err := invH.SetDefaultEnvironment(rootCtx, connect.NewRequest(&platformv1.SetDefaultEnvironmentRequest{EnvironmentId: devEnv.Id})); err != nil {
		t.Fatalf("SetDefaultEnvironment(dev): %v", err)
	}
	setProdResp, err := invH.SetDefaultEnvironment(rootCtx, connect.NewRequest(&platformv1.SetDefaultEnvironmentRequest{EnvironmentId: prodEnv.Id}))
	if err != nil {
		t.Fatalf("SetDefaultEnvironment(prod): %v", err)
	}
	prodEnv = setProdResp.Msg.GetEnvironment()
	if !prodEnv.IsDefault {
		t.Fatalf("expected prod default after restore: %+v", prodEnv)
	}
	if _, err := invH.DeleteEnvironment(rootCtx, connect.NewRequest(&platformv1.DeleteEnvironmentRequest{EnvironmentId: "999999"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing DeleteEnvironment expected NotFound, got %v", err)
	}
	if _, err := invH.DeleteEnvironment(rootCtx, connect.NewRequest(&platformv1.DeleteEnvironmentRequest{EnvironmentId: devEnv.Id})); err != nil {
		t.Fatalf("DeleteEnvironment(dev): %v", err)
	}

	// 2. ApplicationService AppEnvironment RPCs.
	enabledStaging, err := appH.EnableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: stagingEnv.Id,
	}))
	if err != nil {
		t.Fatalf("EnableApplicationEnvironment(staging): %v", err)
	}
	if ae := enabledStaging.Msg.GetEnvironment(); ae.GetEnvironmentId() != stagingEnv.Id || ae.GetEnvironmentSlug() != "staging" || ae.GetStatus() != application.AppEnvironmentActive {
		t.Fatalf("unexpected enabled app env: %+v", ae)
	}
	// Deleting an environment still bound to an application returns FailedPrecondition.
	if _, err := invH.DeleteEnvironment(rootCtx, connect.NewRequest(&platformv1.DeleteEnvironmentRequest{EnvironmentId: stagingEnv.Id})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("DeleteEnvironment in use expected FailedPrecondition, got %v", err)
	}
	// ResolveExecution routes by EnvironmentId and populates EnvironmentId/EnvironmentSlug.
	resolvedStaging, err := invH.ResolveExecution(rootCtx, connect.NewRequest(&platformv1.ResolveExecutionRequest{
		WorkspaceId: "201", ApplicationId: "301", Runtime: true, EnvironmentId: stagingEnv.Id,
	}))
	if err != nil {
		t.Fatalf("ResolveExecution(staging): %v", err)
	}
	if s := resolvedStaging.Msg.GetSummary(); s.GetEnvironmentId() != stagingEnv.Id || s.GetEnvironmentSlug() != "staging" || s.GetClusterId() != clusterStaging.ID {
		t.Fatalf("unexpected staging summary: %+v", s)
	}

	if _, err := appH.EnableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	})); err != nil {
		t.Fatalf("EnableApplicationEnvironment(prod): %v", err)
	}
	appEnvsResp, err := appH.ListApplicationEnvironments(rootCtx, connect.NewRequest(&platformv1.ListApplicationEnvironmentsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	}))
	if err != nil {
		t.Fatalf("ListApplicationEnvironments: %v", err)
	}
	if len(appEnvsResp.Msg.Environments) != 2 {
		t.Fatalf("expected 2 application environments, got %d", len(appEnvsResp.Msg.Environments))
	}

	// 3. RuntimeConfigService environment scoping.
	saveCfg := func(envID, envVar string, expectedRev int64, key string) *platformv1.RuntimeConfig {
		t.Helper()
		resp, err := cfgH.SaveRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
			WorkspaceId:      "201",
			ApplicationId:    "301",
			EnvironmentId:    envID,
			Type:             runtimeconfig.TypeHTTP,
			Port:             8080,
			Replicas:         1,
			Confirmed:        true,
			ExpectedRevision: expectedRev,
			IdempotencyKey:   key,
			Probe:            &platformv1.RuntimeProbe{Path: "/healthz", InitialDelaySeconds: 5, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
			Resources:        &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 512},
			Variables:        []*platformv1.RuntimeVariableInput{{Name: "APP_ENV", Value: envVar}},
		}))
		if err != nil {
			t.Fatalf("SaveRuntimeConfig(%s): %v", envID, err)
		}
		return resp.Msg.GetConfig()
	}
	stagingCfg1 := saveCfg(stagingEnv.Id, "staging-v1", 0, "cfg-stg-1")
	if stagingCfg1.GetEnvironmentId() != stagingEnv.Id || stagingCfg1.GetRevision() != 1 {
		t.Fatalf("unexpected staging config rev1: %+v", stagingCfg1)
	}
	stagingCfg2 := saveCfg(stagingEnv.Id, "staging-v2", 1, "cfg-stg-2")
	if stagingCfg2.GetRevision() != 2 {
		t.Fatalf("unexpected staging config rev2: %+v", stagingCfg2)
	}
	prodCfg1 := saveCfg(prodEnv.Id, "prod-v1", 0, "cfg-prod-1")
	if prodCfg1.GetEnvironmentId() != prodEnv.Id || prodCfg1.GetRevision() != 1 {
		t.Fatalf("unexpected prod config rev1: %+v", prodCfg1)
	}
	gotProdCfg, err := cfgH.GetRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil || gotProdCfg.Msg.GetConfig().GetEnvironmentId() != prodEnv.Id || gotProdCfg.Msg.GetConfig().GetRevision() != 1 {
		t.Fatalf("GetRuntimeConfig(prod) mismatch: resp=%+v err=%v", gotProdCfg, err)
	}
	cmpResp, err := cfgH.CompareRuntimeConfigs(rootCtx, connect.NewRequest(&platformv1.CompareRuntimeConfigsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: stagingEnv.Id, BaseRevision: 1, TargetRevision: 2,
	}))
	if err != nil || len(cmpResp.Msg.Changes) == 0 {
		t.Fatalf("CompareRuntimeConfigs(staging) expected changes, got %+v err=%v", cmpResp, err)
	}
	restoredCfg, err := cfgH.RestoreRuntimeConfig(rootCtx, connect.NewRequest(&platformv1.RestoreRuntimeConfigRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: stagingEnv.Id, SourceRevision: 1, ExpectedRevision: 2, IdempotencyKey: "cfg-stg-restore",
	}))
	if err != nil || restoredCfg.Msg.GetConfig().GetEnvironmentId() != stagingEnv.Id || restoredCfg.Msg.GetConfig().GetRevision() != 3 {
		t.Fatalf("RestoreRuntimeConfig(staging) mismatch: resp=%+v err=%v", restoredCfg, err)
	}

	// 4. DeploymentService environment scoping + PromoteDeployment.
	stgDeployResp, err := deployH.CreateDeployment(rootCtx, connect.NewRequest(&platformv1.CreateDeploymentRequest{
		WorkspaceId:            "201",
		ApplicationId:          "301",
		EnvironmentId:          stagingEnv.Id,
		ImageRef:               "docker.io/library/nginx:1.27-alpine",
		RuntimeConfigRevision:  3,
		ExpectedPolicyRevision: stagingEnv.Revision,
		Expected:               &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 3},
		IdempotencyKey:         "deploy-stg-1",
	}))
	if err != nil {
		t.Fatalf("CreateDeployment(staging): %v", err)
	}
	stgDep := stgDeployResp.Msg.GetDeployment()
	if stgDep.GetRelease().GetEnvironmentId() != stagingEnv.Id || stgDep.GetRelease().GetEnvironmentSlug() != "staging" ||
		stgDep.GetOperation().GetEnvironmentId() != stagingEnv.Id || stgDep.GetOperation().GetEnvironmentSlug() != "staging" {
		t.Fatalf("staging deployment missing env fields: %+v", stgDep)
	}

	stgStatus, err := deployH.GetRuntimeStatus(rootCtx, connect.NewRequest(&platformv1.GetRuntimeStatusRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: stagingEnv.Id,
	}))
	if err != nil || stgStatus.Msg.GetStatus().GetEnvironmentId() != stagingEnv.Id || stgStatus.Msg.GetStatus().GetEnvironmentSlug() != "staging" {
		t.Fatalf("GetRuntimeStatus(staging) mismatch: resp=%+v err=%v", stgStatus, err)
	}

	promoteReq := &platformv1.PromoteDeploymentRequest{
		WorkspaceId:            "201",
		ApplicationId:          "301",
		SourceEnvironmentId:    stagingEnv.Id,
		TargetEnvironmentId:    prodEnv.Id,
		SourceReleaseId:        stgDep.GetRelease().GetId(),
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: prodEnv.Revision,
		Expected:               &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 1},
		IdempotencyKey:         "promote-stg-to-prod-1",
	}
	promoteResp, err := deployH.PromoteDeployment(rootCtx, connect.NewRequest(promoteReq))
	if err != nil {
		t.Fatalf("PromoteDeployment: %v", err)
	}
	if promoteResp.Msg.GetReplayed() {
		t.Fatal("initial promote must not be marked replayed")
	}
	if promoteResp.Msg.GetRelease().GetEnvironmentId() != prodEnv.Id || promoteResp.Msg.GetRelease().GetEnvironmentSlug() != "prod" ||
		promoteResp.Msg.GetRelease().GetSource() != deployment.Promote ||
		promoteResp.Msg.GetOperation().GetEnvironmentId() != prodEnv.Id || promoteResp.Msg.GetOperation().GetEnvironmentSlug() != "prod" {
		t.Fatalf("unexpected promote response: %+v", promoteResp.Msg)
	}
	// Idempotent replay sets Replayed = true and returns the same release/operation.
	replayedResp, err := deployH.PromoteDeployment(rootCtx, connect.NewRequest(promoteReq))
	if err != nil {
		t.Fatalf("PromoteDeployment replay: %v", err)
	}
	if !replayedResp.Msg.GetReplayed() || replayedResp.Msg.GetRelease().GetId() != promoteResp.Msg.GetRelease().GetId() {
		t.Fatalf("expected idempotent replay, got %+v", replayedResp.Msg)
	}

	prodList, err := deployH.ListDeployments(rootCtx, connect.NewRequest(&platformv1.ListDeploymentsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: prodEnv.Id,
	}))
	if err != nil || len(prodList.Msg.Deployments) != 1 || prodList.Msg.Deployments[0].GetRelease().GetEnvironmentId() != prodEnv.Id {
		t.Fatalf("ListDeployments(prod) mismatch: resp=%+v err=%v", prodList, err)
	}

	// DisableApplicationEnvironment works on an undeployed non-default environment.
	if _, err := appH.EnableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{
		WorkspaceId: "201", ApplicationId: "302", EnvironmentId: stagingEnv.Id,
	})); err != nil {
		t.Fatalf("EnableApplicationEnvironment(302, staging): %v", err)
	}
	if _, err := appH.DisableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.DisableApplicationEnvironmentRequest{
		WorkspaceId: "201", ApplicationId: "302", EnvironmentId: stagingEnv.Id,
	})); err != nil {
		t.Fatalf("DisableApplicationEnvironment(302, staging): %v", err)
	}

	if _, err := appH.EnableApplicationEnvironment(rootCtx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{WorkspaceId: "201", ApplicationId: "302", EnvironmentId: stagingEnv.Id})); err != nil {
		t.Fatal(err)
	}
	// 5. BackupService environment scoping.
	testkit.SeedDeployments(t, db)
	savePGCfg := func(envID string) {
		t.Helper()
		in := runtimeconfig.DefaultInput()
		in.Type = runtimeconfig.TypeTCP
		in.Port = 5432
		in.Probe = runtimeconfig.Probe{}
		in.Confirmed = true
		in.Variables = []runtimeconfig.VariableInput{
			{Name: "POSTGRES_USER", Value: "yumme"},
			{Name: "POSTGRES_DB", Value: "app"},
			{Name: "POSTGRES_PASSWORD", Value: "secret-pass", Sensitive: true},
		}
		if _, _, err := cfgSvc.SaveForSlot(rootCtx, root, "201", "302", envID, naming.DefaultDeploymentSlug, in); err != nil {
			t.Fatalf("SaveForSlot(302, %s): %v", envID, err)
		}
	}
	savePGCfg(prodEnv.Id)
	savePGCfg(stagingEnv.Id)
	testkit.SeedServingDatabase(t, db, testkit.DeploymentID(t, db, "302", stagingEnv.Id, "default"))

	savedPol, err := backupH.SaveBackupPolicy(rootCtx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{
		WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, db, "302", stagingEnv.Id, "default"),
		Enabled: true, CronExpr: "0 3 * * *", RetentionCount: 5, ExpectedRevision: 0,
	}))
	if err != nil || savedPol.Msg.GetPolicy().GetEnvironmentId() != stagingEnv.Id {
		t.Fatalf("SaveBackupPolicy(staging) mismatch: resp=%+v err=%v", savedPol, err)
	}
	prodPol, err := backupH.GetBackupPolicy(rootCtx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{
		WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, db, "302", prodEnv.Id, "default"),
	}))
	if err != nil || prodPol.Msg.GetPolicy() != nil {
		t.Fatalf("prod backup policy should stay unset while staging has one: resp=%+v err=%v", prodPol, err)
	}
	stgBackup, err := backupH.CreateBackup(rootCtx, connect.NewRequest(&platformv1.CreateBackupRequest{
		WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, db, "302", stagingEnv.Id, "default"),
	}))
	if err != nil || stgBackup.Msg.GetBackup().GetEnvironmentId() != stagingEnv.Id {
		t.Fatalf("CreateBackup(staging) mismatch: resp=%+v err=%v", stgBackup, err)
	}
	stgBackups, err := backupH.ListBackups(rootCtx, connect.NewRequest(&platformv1.ListBackupsRequest{
		WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, db, "302", stagingEnv.Id, "default"),
	}))
	if err != nil || len(stgBackups.Msg.Backups) != 1 || stgBackups.Msg.Backups[0].GetEnvironmentId() != stagingEnv.Id {
		t.Fatalf("ListBackups(staging) mismatch: resp=%+v err=%v", stgBackups, err)
	}
	prodBackups, err := backupH.ListBackups(rootCtx, connect.NewRequest(&platformv1.ListBackupsRequest{
		WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, db, "302", prodEnv.Id, "default"),
	}))
	if err != nil || len(prodBackups.Msg.Backups) != 0 {
		t.Fatalf("ListBackups(prod) should be empty: resp=%+v err=%v", prodBackups, err)
	}
}

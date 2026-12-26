package application_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"regexp"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

func newInventoryService(t *testing.T, db *gorm.DB) *inventory.Service {
	t.Helper()
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return inventory.NewService(db, access, box)
}

func setupEnvironments(t *testing.T, db *gorm.DB, root authorization.Principal) (prod, dev, staging inventory.EnvironmentView) {
	t.Helper()
	ctx := context.Background()
	inv := newInventoryService(t, db)
	clusterProd, err := inv.CreateCluster(ctx, root, inventory.ClusterInput{Name: "生产集群", WorkerID: "w-prod", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterDev, err := inv.CreateCluster(ctx, root, inventory.ClusterInput{Name: "测试集群", WorkerID: "w-dev", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := inv.CreateRegistry(ctx, root, inventory.RegistryInput{Name: "仓库", URL: "https://reg.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	prod, err = inv.CreateEnvironment(ctx, root, inventory.CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		ClusterIDs:       []string{clusterProd.ID},
		DefaultClusterID: clusterProd.ID,
		BuildClusterID:   clusterProd.ID,
		RegistryID:       reg.ID,
		BaseDomain:       "apps.example.com",
		ResourceDefault:  inventory.Resources{CPUMillis: 250, MemoryMiB: 256},
		ResourceLimits:   inventory.Resources{CPUMillis: 2000, MemoryMiB: 2048},
		SortOrder:        10,
		IsDefault:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dev, err = inv.CreateEnvironment(ctx, root, inventory.CreateEnvironmentInput{
		Slug:             "dev",
		Name:             "开发环境",
		ClusterIDs:       []string{clusterDev.ID},
		DefaultClusterID: clusterDev.ID,
		RegistryID:       reg.ID,
		BaseDomain:       "dev.example.com",
		SortOrder:        5,
	})
	if err != nil {
		t.Fatal(err)
	}
	staging, err = inv.CreateEnvironment(ctx, root, inventory.CreateEnvironmentInput{
		Slug:             "staging",
		Name:             "预发环境",
		ClusterIDs:       []string{clusterDev.ID},
		DefaultClusterID: clusterDev.ID,
		RegistryID:       reg.ID,
		BaseDomain:       "staging.example.com",
		SortOrder:        20,
	})
	if err != nil {
		t.Fatal(err)
	}
	return prod, dev, staging
}

func TestCreateAutoBindsDefaultEnvironmentAndExplicitEnablement(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()

	// App created BEFORE any environment exists has no bindings yet.
	preApp, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "legacy-app", IdempotencyKey: "pre-1"})
	if err != nil {
		t.Fatal(err)
	}
	envs, err := service.ListEnvironments(ctx, root, spaceAID, preApp.ID)
	if err != nil || len(envs) != 0 {
		t.Fatalf("ListEnvironments before any env configured = %#v, %v", envs, err)
	}

	// Now configure prod (default), dev, and staging environments.
	prod, _, _ := setupEnvironments(t, db, root)

	if list, err := service.ListEnvironments(ctx, root, spaceAID, preApp.ID); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	slot, err := service.EnableEnvironment(ctx, root, spaceAID, preApp.ID, prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	envs, err = service.ListEnvironments(ctx, root, spaceAID, preApp.ID)
	if err != nil || len(envs) != 1 {
		t.Fatalf("enabled ListEnvironments = %#v, %v", envs, err)
	}
	if envs[0].EnvironmentID != prod.ID || envs[0].EnvironmentSlug != "prod" || !envs[0].IsDefault || envs[0].Status != application.AppEnvironmentActive || envs[0].AddressSuffix != slot.AddressSuffix || envs[0].DefaultDomain != "legacy-app-"+slot.AddressSuffix+".apps.example.com" || envs[0].InternalHost != "legacy-app-default.prod-space-a.svc.cluster.local" || envs[0].ObservedState != "NOT_DEPLOYED" {
		t.Fatalf("unexpected enabled default env = %#v", envs[0])
	}

	// App created AFTER default environment exists automatically gets a persisted binding row.
	newApp, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "fresh-app", IdempotencyKey: "post-1"})
	if err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Table("application_environments").Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND status = 'ACTIVE'", spaceAID, newApp.ID, prod.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("auto-inserted application_environments count = %d, err = %v", count, err)
	}
	envs, err = service.ListEnvironments(ctx, root, spaceAID, newApp.ID)
	if err != nil || len(envs) != 1 || envs[0].ClusterName != "生产集群" || envs[0].AddressSuffix != newApp.AddressSuffix {
		t.Fatalf("ListEnvironments for auto-bound app = %#v, %v", envs, err)
	}
}

func TestEnableDisableAndEnrichedListEnvironments(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	prod, dev, staging := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "api-1"})
	if err != nil {
		t.Fatal(err)
	}

	// Grant alice viewer role; bob developer role.
	if err := service.SetMember(ctx, root, spaceAID, app.ID, aliceUserID, model.ApplicationViewer); err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, bobUserID, model.ApplicationDeveloper); err != nil {
		t.Fatal(err)
	}
	bob := authorization.Principal{UserID: bobUserID, AuthVersion: 1}
	outsider := authorization.Principal{UserID: outsiderUserID, AuthVersion: 1}

	// Viewer can list environments but cannot enable or disable.
	if list, err := service.ListEnvironments(ctx, alice, spaceAID, app.ID); err != nil || len(list) != 1 {
		t.Fatalf("viewer ListEnvironments = %#v, %v", list, err)
	}
	if _, err := service.EnableEnvironment(ctx, alice, spaceAID, app.ID, "dev"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer EnableEnvironment should be rejected with ErrNotFound, got %v", err)
	}
	if err := service.DisableEnvironment(ctx, alice, spaceAID, app.ID, "dev"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer DisableEnvironment should be rejected with ErrNotFound, got %v", err)
	}
	if _, err := service.ListEnvironments(ctx, outsider, spaceAID, app.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("outsider ListEnvironments = %v", err)
	}

	// Developer enables dev (by slug) and staging (by ID).
	suffixPattern := regexp.MustCompile(`^[a-z0-9]{6}$`)
	devView, err := service.EnableEnvironment(ctx, bob, spaceAID, app.ID, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if devView.EnvironmentID != dev.ID || devView.EnvironmentSlug != "dev" || devView.ClusterName != "测试集群" || devView.Status != application.AppEnvironmentActive || !suffixPattern.MatchString(devView.AddressSuffix) || devView.DefaultDomain != "api-svc-dev-"+devView.AddressSuffix+".dev.example.com" || devView.InternalHost != "api-svc-default.dev-space-a.svc.cluster.local" || devView.ObservedState != "NOT_DEPLOYED" {
		t.Fatalf("unexpected dev AppEnvironmentView = %#v", devView)
	}
	stagingView, err := service.EnableEnvironment(ctx, bob, spaceAID, app.ID, staging.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stagingView.EnvironmentID != staging.ID || stagingView.DefaultDomain != "api-svc-staging-"+stagingView.AddressSuffix+".staging.example.com" {
		t.Fatalf("unexpected staging AppEnvironmentView = %#v", stagingView)
	}

	// Unknown environment fails with ErrNotFound.
	if _, err := service.EnableEnvironment(ctx, bob, spaceAID, app.ID, "does-not-exist"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("EnableEnvironment unknown = %v", err)
	}

	// Seed runtime state, multiple config revisions, and active operation for dev.
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, revision, confirmed, spec, deployment_id) VALUES (?, ?, ?, 1, false, '{}'::jsonb, ?), (?, ?, ?, 2, true, '{}'::jsonb, ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default"), spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_releases (id, workspace_id, application_id, environment_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, deployment_id) VALUES (801, ?, ?, ?, 2, 'nginx:alpine', 'linux/amd64', '{}'::jsonb, '[]'::jsonb, 'DEPLOY', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, serving_release_id, observed_state, desired_replicas, ready_replicas, deployment_id) VALUES (?, ?, ?, 801, 'RUNNING', 3, 2, ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO deployment_operations (workspace_id, application_id, environment_id, release_id, generation, action, state, deployment_id) VALUES (?, ?, ?, 801, 1, 'DEPLOY', 'APPLYING', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}

	// ListEnvironments returns environments sorted by environments.sort_order ASC (dev=5, prod=10, staging=20)
	// with live runtime state, latest config revision, and active operation state populated.
	list, err := service.ListEnvironments(ctx, alice, spaceAID, app.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListEnvironments = %#v, %v", list, err)
	}
	if list[0].EnvironmentSlug != "dev" || list[1].EnvironmentSlug != "prod" || list[2].EnvironmentSlug != "staging" {
		t.Fatalf("unexpected sort order: %q, %q, %q", list[0].EnvironmentSlug, list[1].EnvironmentSlug, list[2].EnvironmentSlug)
	}
	if list[0].ObservedState != "RUNNING" || list[0].ServingReleaseID != "801" || list[0].DesiredReplicas != 3 || list[0].ReadyReplicas != 2 || list[0].LatestConfigRevision != 2 || !list[0].LatestConfigConfirmed || list[0].ActiveOperationState != "APPLYING" {
		t.Fatalf("dev enrichment mismatch = %#v", list[0])
	}
	if list[1].EnvironmentID != prod.ID || list[1].ObservedState != "NOT_DEPLOYED" || list[1].LatestConfigRevision != 0 || list[1].ActiveOperationState != "" {
		t.Fatalf("prod enrichment mismatch = %#v", list[1])
	}

	// DisableEnvironment refuses default environment with ErrInvalid.
	if err := service.DisableEnvironment(ctx, bob, spaceAID, app.ID, "prod"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("DisableEnvironment default env = %v", err)
	}

	// DisableEnvironment refuses while runtime is RUNNING.
	if err := service.DisableEnvironment(ctx, bob, spaceAID, app.ID, "dev"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("DisableEnvironment while RUNNING = %v", err)
	}

	// Even when STOPPED, an active deployment operation blocks disabling.
	if err := db.Exec(`UPDATE application_runtime_states SET observed_state = 'STOPPED' WHERE application_id = ? AND environment_id = ?`, app.ID, dev.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.DisableEnvironment(ctx, bob, spaceAID, app.ID, "dev"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("DisableEnvironment with active operation = %v", err)
	}

	// Once operation finishes and state is STOPPED, DisableEnvironment succeeds.
	if err := db.Exec(`UPDATE deployment_operations SET state = 'SUCCEEDED' WHERE application_id = ? AND environment_id = ?`, app.ID, dev.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.DisableEnvironment(ctx, bob, spaceAID, app.ID, "dev"); err != nil {
		t.Fatalf("DisableEnvironment stopped dev = %v", err)
	}

	list, err = service.ListEnvironments(ctx, bob, spaceAID, app.ID)
	if err != nil || list[0].Status != application.AppEnvironmentDisabled || list[0].AddressSuffix != devView.AddressSuffix {
		t.Fatalf("disabled dev view = %#v, %v", list, err)
	}

	// Re-enabling a disabled environment restores ACTIVE status and preserves the frozen suffix.
	reenabled, err := service.EnableEnvironment(ctx, bob, spaceAID, app.ID, dev.ID)
	if err != nil || reenabled.Status != application.AppEnvironmentActive || reenabled.AddressSuffix != devView.AddressSuffix {
		t.Fatalf("re-enabled dev = %#v, %v", reenabled, err)
	}

	// Verify enable/disable audit events were recorded.
	var enableCount, disableCount int64
	if err := db.Model(&model.AuditEvent{}).Where("workspace_id = ? AND application_id = ? AND action = ?", spaceAID, app.ID, "application.environment.enable").Count(&enableCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AuditEvent{}).Where("workspace_id = ? AND application_id = ? AND action = ?", spaceAID, app.ID, "application.environment.disable").Count(&disableCount).Error; err != nil {
		t.Fatal(err)
	}
	if enableCount != 3 || disableCount != 1 {
		t.Fatalf("unexpected audit counts: enable=%d disable=%d", enableCount, disableCount)
	}
}

func TestListEnvironmentsOmitsDefaultDomainForTCPAndWorker(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	prod, dev, staging := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "db-svc", IdempotencyKey: "db-env-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, staging.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, deployment_name, revision, confirmed, spec, deployment_id) VALUES (?, ?, ?, 'default', 1, true, '{"type":"TCP"}'::jsonb, ?), (?, ?, ?, 'default', 1, true, '{"type":"WORKER"}'::jsonb, ?), (?, ?, ?, 'default', 1, true, '{"type":"HTTP"}'::jsonb, ?)`,
		spaceAID, app.ID, prod.ID, testkit.DeploymentID(t, db, app.ID, prod.ID, "default"),
		spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "default"),
		spaceAID, app.ID, staging.ID, testkit.DeploymentID(t, db, app.ID, staging.ID, "default"),
	).Error; err != nil {
		t.Fatal(err)
	}

	list, err := service.ListEnvironments(ctx, root, spaceAID, app.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListEnvironments = %#v, %v", list, err)
	}
	bySlug := make(map[string]application.AppEnvironmentView, len(list))
	for _, env := range list {
		bySlug[env.EnvironmentSlug] = env
	}
	if bySlug["prod"].DefaultDomain != "" {
		t.Fatalf("TCP environment must not expose DefaultDomain, got %q", bySlug["prod"].DefaultDomain)
	}
	if bySlug["dev"].DefaultDomain != "" {
		t.Fatalf("WORKER environment must not expose DefaultDomain, got %q", bySlug["dev"].DefaultDomain)
	}
	if bySlug["staging"].DefaultDomain == "" {
		t.Fatalf("HTTP environment must expose DefaultDomain")
	}
}

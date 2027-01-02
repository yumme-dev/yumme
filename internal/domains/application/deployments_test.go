package application_test

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// configClonerStub records CloneLatestToDeployment calls so tests can assert
// the application domain invokes the consumer-declared ConfigCloner with the
// exact slot identities inside its own transaction.
type configClonerStub struct {
	calls []cloneCall
	err   error
}

type cloneCall struct {
	Tx                                                   *gorm.DB
	WorkspaceID, ApplicationID, EnvID, From, To, ActorID string
}

func (s *configClonerStub) CloneLatestToDeployment(tx *gorm.DB, workspaceID, applicationID, envID, fromDeployment, toDeployment, actorID string) (int64, error) {
	s.calls = append(s.calls, cloneCall{Tx: tx, WorkspaceID: workspaceID, ApplicationID: applicationID, EnvID: envID, From: fromDeployment, To: toDeployment, ActorID: actorID})
	if s.err != nil {
		return 0, s.err
	}
	return 1, nil
}

// setupCanaryEnvironment builds on setupEnvironments: it adds one extra
// cluster and a "canary" environment that binds both the dev default cluster
// and the extra cluster, so explicit-cluster creation scenarios have a target
// whose bound cluster differs from the environment's default cluster.
func setupCanaryEnvironment(t *testing.T, db *gorm.DB, root authorization.Principal, dev inventory.EnvironmentView) (inventory.EnvironmentView, string) {
	t.Helper()
	ctx := context.Background()
	inv := newInventoryService(t, db)
	clusterSecond, err := inv.CreateCluster(ctx, root, inventory.ClusterInput{Name: "备用集群", WorkerID: "w-second", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := inv.CreateRegistry(ctx, root, inventory.RegistryInput{Name: "备用仓库", URL: "https://reg-backup.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	canary, err := inv.CreateEnvironment(ctx, root, inventory.CreateEnvironmentInput{
		Slug:             "canary",
		Name:             "金丝雀环境",
		ClusterIDs:       []string{dev.DefaultClusterID, clusterSecond.ID},
		DefaultClusterID: dev.DefaultClusterID,
		RegistryID:       reg.ID,
		BaseDomain:       "canary.example.com",
		SortOrder:        30,
	})
	if err != nil {
		t.Fatal(err)
	}
	return canary, clusterSecond.ID
}

// deploymentRow mirrors one application_deployments row for direct assertions.
type deploymentRow struct {
	ID            string `gorm:"column:id"`
	ClusterID     string `gorm:"column:cluster_id"`
	Slug          string `gorm:"column:slug"`
	Name          string `gorm:"column:name"`
	AddressSuffix string `gorm:"column:address_suffix"`
	Status        string `gorm:"column:status"`
	Revision      int64  `gorm:"column:revision"`
}

func countDeployments(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Table("application_deployments").Where(query, args...).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func takeDeployment(t *testing.T, db *gorm.DB, query string, args ...any) deploymentRow {
	t.Helper()
	var row deploymentRow
	if err := db.Table("application_deployments").
		Select("id, cluster_id, slug, name, address_suffix, status, revision").
		Where(query, args...).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func countAudits(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Table("audit_events").Where(query, args...).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

var suffixPattern = regexp.MustCompile(`^[a-z0-9]{6}$`)

// TestCreateAndEnableEnvironmentAutoSeedDefaultDeployment proves both entry
// points persist the built-in "default" slot on the environment's default
// cluster with the environment binding's suffix, and that re-running them
// stays idempotent (no duplicate rows).
func TestCreateAndEnableEnvironmentAutoSeedDefaultDeployment(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	prod, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, prod.ID, "default"); count != 1 {
		t.Fatalf("Create should auto-seed exactly one default deployment, got %d", count)
	}
	row := takeDeployment(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, prod.ID, "default")
	if row.ClusterID != prod.DefaultClusterID || row.Name != "默认部署" || row.Status != application.AppDeploymentActive || row.Revision != 1 {
		t.Fatalf("unexpected seeded default row = %+v (prod default cluster %s)", row, prod.DefaultClusterID)
	}
	if row.AddressSuffix != app.AddressSuffix || !suffixPattern.MatchString(row.AddressSuffix) {
		t.Fatalf("default slot must reuse the application suffix %q, got %q", app.AddressSuffix, row.AddressSuffix)
	}

	// EnableEnvironment seeds the same built-in slot on the dev environment
	// with dev's default cluster and the freshly generated binding suffix.
	devView, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "default"); count != 1 {
		t.Fatalf("EnableEnvironment should seed exactly one default deployment, got %d", count)
	}
	devRow := takeDeployment(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "default")
	if devRow.ClusterID != dev.DefaultClusterID || devRow.AddressSuffix != devView.AddressSuffix || devRow.Status != application.AppDeploymentActive {
		t.Fatalf("unexpected dev default row = %+v (dev default cluster %s, binding suffix %s)", devRow, dev.DefaultClusterID, devView.AddressSuffix)
	}

	// Both paths are idempotent: re-enable and re-resolve must not duplicate.
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	if count := countDeployments(t, db, "application_id = ?", app.ID); count != 2 {
		t.Fatalf("re-enabling must stay idempotent, deployment rows = %d", count)
	}
}

// TestCreateDeploymentExplicitClusterIndependentSuffixAndHosts covers the
// happy path: explicit bound cluster (different from the env default),
// independent per-deployment address suffix, public default domain without
// the deployment slug, and the slot-scoped internal host.
func TestCreateDeploymentExplicitClusterIndependentSuffixAndHosts(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)
	canary, clusterSecondID := setupCanaryEnvironment(t, db, root, dev)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "canary"); err != nil {
		t.Fatal(err)
	}
	defaultList, err := service.ListDeployments(ctx, root, spaceAID, app.ID, canary.ID)
	if err != nil || len(defaultList) != 1 {
		t.Fatalf("list before create = %#v, %v", defaultList, err)
	}

	view, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{
		EnvironmentID: canary.ID,
		ClusterID:     clusterSecondID,
		Slug:          "worker",
		Name:          "工作部署",
		Description:   "说明",
	})
	if err != nil {
		t.Fatal(err)
	}
	if view.ClusterID != clusterSecondID || view.Slug != "worker" || view.Name != "工作部署" || view.Status != application.AppDeploymentActive || view.Revision != 1 {
		t.Fatalf("unexpected created deployment view = %+v", view)
	}
	if view.ObservedState != "NOT_DEPLOYED" || view.EnvironmentSlug != "canary" {
		t.Fatalf("new slot must be undeployed on the canary env = %+v", view)
	}
	if !suffixPattern.MatchString(view.AddressSuffix) {
		t.Fatalf("suffix %q must match ^[a-z0-9]{6}$", view.AddressSuffix)
	}
	if view.AddressSuffix == defaultList[0].AddressSuffix {
		t.Fatalf("deployment suffix %q must be independent of the default slot suffix", view.AddressSuffix)
	}
	// The public default domain carries no deployment slug at all.
	if view.DefaultDomain != "api-svc-canary-"+view.AddressSuffix+".canary.example.com" {
		t.Fatalf("unexpected DefaultDomain %q", view.DefaultDomain)
	}
	if view.InternalHost != "api-svc-worker.canary-space-a.svc.cluster.local" {
		t.Fatalf("unexpected InternalHost %q", view.InternalHost)
	}

	// The persisted row matches the view and the audit event is recorded.
	row := takeDeployment(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, canary.ID, "worker")
	if row.ID != view.ID || row.ClusterID != clusterSecondID || row.AddressSuffix != view.AddressSuffix {
		t.Fatalf("persisted row = %+v, view = %+v", row, view)
	}
	if audits := countAudits(t, db, "workspace_id = ? AND action = ? AND object_type = ? AND metadata->>'deployment_slug' = ?", spaceAID, "application.deployment.create", "application_deployment", "worker"); audits != 1 {
		t.Fatalf("application.deployment.create audit count = %d", audits)
	}
}

// TestCreateDeploymentRejections covers the failure modes: invalid slug,
// missing name, unknown environment, unbound or malformed cluster, duplicate
// slug within the same environment, disabled environment, and insufficient
// role.
func TestCreateDeploymentRejections(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	_, dev, staging := setupEnvironments(t, db, root)
	canary, clusterSecondID := setupCanaryEnvironment(t, db, root, dev)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, aliceUserID, model.ApplicationViewer); err != nil {
		t.Fatal(err)
	}

	create := func(input application.CreateDeploymentInput) (application.AppDeploymentView, error) {
		return service.CreateDeployment(ctx, root, spaceAID, app.ID, input)
	}
	for _, slug := range []string{"", "Worker", "a--b", "-dev", "worker-"} {
		if _, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: slug, Name: "工作部署"}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("invalid slug %q = %v", slug, err)
		}
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("missing name = %v", err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: "does-not-exist", Slug: "worker", Name: "工作部署"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown env = %v", err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", ClusterID: clusterSecondID}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("cluster not bound to env = %v", err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", ClusterID: "abc"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("malformed cluster id = %v", err)
	}
	view, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "另一个"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("duplicate slug = %v", err)
	}
	// The same slug is allowed in another environment once it is enabled.
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "canary"); err != nil {
		t.Fatal(err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: canary.ID, Slug: "worker", Name: "跨环境同名"}); err != nil {
		t.Fatalf("same slug in another environment must be allowed: %v", err)
	}
	if _, err := service.CreateDeployment(ctx, alice, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "nope", Name: "越权"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer create = %v", err)
	}

	// A disabled environment rejects new slots.
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, staging.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.DisableEnvironment(ctx, root, spaceAID, app.ID, staging.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := create(application.CreateDeploymentInput{EnvironmentID: staging.ID, Slug: "late", Name: "迟到的部署"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("disabled env = %v", err)
	}
	_ = view
}

// TestCreateDeploymentClonesConfigViaConsumerInterface proves CloneFromDeployment
// reaches the consumer-declared ConfigCloner with the exact slot identities,
// that self/unknown clone sources are rejected, and that a missing cloner is
// an internal error instead of a silent skip.
func TestCreateDeploymentClonesConfigViaConsumerInterface(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}

	// No cloner wired yet: requesting a clone must fail loudly, not silently
	// skip, and must not leave the new slot behind.
	if _, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", CloneFromDeployment: "default"}); err == nil {
		t.Fatal("missing ConfigCloner must fail the clone request")
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "worker"); count != 0 {
		t.Fatalf("failed clone must roll back the slot insert, rows = %d", count)
	}

	stub := &configClonerStub{}
	svc := service.WithConfigCloner(stub)
	if _, err := svc.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", CloneFromDeployment: "worker"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("self clone = %v", err)
	}
	if _, err := svc.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", CloneFromDeployment: "ghost"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown clone source = %v", err)
	}
	if len(stub.calls) != 0 {
		t.Fatalf("rejected clones must not reach the cloner, calls = %d", len(stub.calls))
	}

	view, err := svc.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署", CloneFromDeployment: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("cloner calls = %d, want 1", len(stub.calls))
	}
	call := stub.calls[0]
	if call.Tx == nil || call.WorkspaceID != spaceAID || call.ApplicationID != app.ID || call.EnvID != dev.ID || call.From != "default" || call.To != "worker" || call.ActorID != rootUserID {
		t.Fatalf("unexpected cloner call = %+v", call)
	}
	if view.Slug != "worker" || view.Status != application.AppDeploymentActive {
		t.Fatalf("cloned slot view = %+v", view)
	}
}

// TestUpdateDeploymentOptimisticRevision proves only name/description are
// mutable, the revision CAS rejects stale writers, and immutable coordinates
// (environment_id, cluster_id, slug) never change.
func TestUpdateDeploymentOptimisticRevision(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"})
	if err != nil {
		t.Fatal(err)
	}
	update := func(input application.UpdateDeploymentInput) (application.AppDeploymentView, error) {
		return service.UpdateDeployment(ctx, root, spaceAID, app.ID, input)
	}
	if _, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "worker", Name: "x", ExpectedRevision: 0}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("revision 0 = %v", err)
	}
	if _, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "worker", Name: "x", ExpectedRevision: 99}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("future revision = %v", err)
	}
	if _, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "ghost", Name: "x", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown slot = %v", err)
	}

	updated, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "worker", Name: "灰度工作", Description: "说明", ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != created.ID || updated.Revision != 2 || updated.Name != "灰度工作" || updated.Description != "说明" {
		t.Fatalf("updated view = %+v", updated)
	}
	if updated.ClusterID != created.ClusterID || updated.EnvironmentID != created.EnvironmentID || updated.Slug != created.Slug || updated.AddressSuffix != created.AddressSuffix {
		t.Fatalf("immutable fields drifted: %+v vs %+v", updated, created)
	}
	if _, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "worker", Name: "并发写", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale revision = %v", err)
	}

	// The built-in default slot (empty name normalizes to "default") is
	// mutable through the same path.
	def, err := update(application.UpdateDeploymentInput{EnvironmentID: dev.ID, DeploymentName: "", Name: "默认部署改名", ExpectedRevision: 1})
	if err != nil || def.Slug != "default" || def.Revision != 2 {
		t.Fatalf("update default = %+v, %v", def, err)
	}
	if audits := countAudits(t, db, "workspace_id = ? AND action = ?", spaceAID, "application.deployment.update"); audits != 2 {
		t.Fatalf("application.deployment.update audit count = %d", audits)
	}
}

// TestDeleteDeploymentGuards covers the rejection paths: the built-in default
// slot, unknown slots, running observed state, and in-flight operations.
func TestDeleteDeploymentGuards(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "default", false); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("delete default = %v", err)
	}
	if _, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "ghost", false); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("delete unknown = %v", err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, observed_state, deployment_id) VALUES (?, ?, ?, 'worker', 'RUNNING', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("delete running = %v", err)
	}
	if err := db.Exec(`UPDATE application_runtime_states SET observed_state = 'NOT_DEPLOYED' WHERE application_id = ? AND deployment_name = 'worker'`, app.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO deployment_operations (workspace_id, application_id, environment_id, deployment_name, release_id, generation, action, state, deployment_id) VALUES (?, ?, ?, 'worker', 901, 1, 'DEPLOY', 'APPLYING', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("delete with active operation = %v", err)
	}
	// Nothing was deleted by the rejected attempts.
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "worker"); count != 1 {
		t.Fatalf("worker row must survive rejected deletes, rows = %d", count)
	}
}

// TestDeleteDeploymentNeverDeployedHardDeleteAndSlugReuse proves a
// never-deployed slot is removed in the same transaction (row, domain claims,
// config revisions) and the slug becomes creatable again immediately.
func TestDeleteDeploymentNeverDeployedHardDeleteAndSlugReuse(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"})
	if err != nil {
		t.Fatal(err)
	}
	// Seed claims and config revisions the never-deployed path must release.
	if err := db.Exec(`INSERT INTO application_domain_claims (domain, workspace_id, application_id, environment_id, deployment_name, deployment_id) VALUES ('worker.example.com', ?, ?, ?, 'worker', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, deployment_name, revision, spec, deployment_id) VALUES (?, ?, ?, 'worker', 1, '{}'::jsonb, ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}

	state, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false)
	if err != nil || state != application.CleanupDeleted {
		t.Fatalf("never-deployed delete = %q, %v", state, err)
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "worker"); count != 0 {
		t.Fatalf("worker row must be hard-deleted, rows = %d", count)
	}
	var claims, revisions int64
	if err := db.Table("application_domain_claims").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&claims).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("runtime_config_revisions").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&revisions).Error; err != nil {
		t.Fatal(err)
	}
	if claims != 0 || revisions != 0 {
		t.Fatalf("claims=%d revisions=%d must both be released", claims, revisions)
	}
	if audits := countAudits(t, db, "workspace_id = ? AND action = ? AND metadata->>'state' = ?", spaceAID, "application.deployment.delete", "DELETED"); audits != 1 {
		t.Fatalf("delete audit with state DELETED count = %d", audits)
	}

	// The slug is immediately reusable and gets a fresh row.
	recreated, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"})
	if err != nil {
		t.Fatalf("slug must be recreatable after hard delete: %v", err)
	}
	if recreated.ID == created.ID {
		t.Fatal("recreated slot must be a new row")
	}
	_ = state
}

// TestDeleteDeploymentStoppedSlotRunsPerDeploymentCleanup covers the full
// previously-deployed lifecycle: DELETING + per-deployment cleanupJob,
// idempotent re-request, worker claim carrying the deployment and environment
// slugs while the application stays ACTIVE, failure handling, volume reset,
// and terminal completion that removes only the worker slot.
func TestDeleteDeploymentStoppedSlotRunsPerDeploymentCleanup(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	worker, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a previously deployed, now stopped slot with frozen placement.
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, serving_release_id, observed_state, desired_replicas, ready_replicas, deployment_id) VALUES (?, ?, ?, 'worker', ?, 'w-dev', 'uid-dev', 1, 'HTTP', 'api-svc-worker.dev-space-a.svc.cluster.local', 901, 'STOPPED', 2, 0, ?)`, spaceAID, app.ID, dev.ID, worker.ClusterID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, deployment_name, revision, spec, deployment_id) VALUES (?, ?, ?, 'worker', 1, '{}'::jsonb, ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_domain_claims (domain, workspace_id, application_id, environment_id, deployment_name, deployment_id) VALUES ('worker.example.com', ?, ?, ?, 'worker', ?)`, spaceAID, app.ID, dev.ID, testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")).Error; err != nil {
		t.Fatal(err)
	}

	state, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false)
	if err != nil || state != application.CleanupPending {
		t.Fatalf("stopped slot delete = %q, %v", state, err)
	}
	row := takeDeployment(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "worker")
	if row.Status != application.AppDeploymentDeleting {
		t.Fatalf("slot status = %q, want DELETING", row.Status)
	}
	var claims int64
	if err := db.Table("application_domain_claims").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&claims).Error; err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("domain claims must be released immediately, got %d", claims)
	}
	var jobRow struct {
		State         string `gorm:"column:state"`
		Deployment    string `gorm:"column:deployment_id"`
		ClusterID     string `gorm:"column:cluster_id"`
		ClusterUID    string `gorm:"column:cluster_uid"`
		DeleteVolumes bool   `gorm:"column:delete_volumes"`
	}
	if err := db.Table("application_cleanup_jobs").
		Select("state, deployment_id, cluster_id, cluster_uid, delete_volumes").
		Where("workspace_id = ? AND application_id = ? AND deployment_id = ?", spaceAID, app.ID, worker.ID).
		Take(&jobRow).Error; err != nil {
		t.Fatal(err)
	}
	if jobRow.State != application.CleanupPending || jobRow.Deployment != worker.ID || jobRow.ClusterID != worker.ClusterID || jobRow.ClusterUID != "uid-dev" || jobRow.DeleteVolumes {
		t.Fatalf("unexpected per-deployment cleanup job = %+v", jobRow)
	}
	// Re-request while PENDING is idempotent and does not duplicate the job.
	if state, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); err != nil || state != application.CleanupPending {
		t.Fatalf("idempotent re-delete = %q, %v", state, err)
	}
	var jobCount int64
	if err := db.Table("application_cleanup_jobs").Where("application_id = ?", app.ID).Count(&jobCount).Error; err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("cleanup job rows = %d, want 1", jobCount)
	}

	// The worker claims the per-deployment job; the application stays ACTIVE.
	workerClient := application.CleanupWorker{ClusterID: worker.ClusterID, ClusterUID: "uid-dev", ConnectionEpoch: 1}
	claim, err := service.ClaimCleanup(ctx, workerClient)
	if err != nil {
		t.Fatal(err)
	}
	if claim.DeploymentName != "worker" || claim.EnvironmentSlug != "dev" || claim.ApplicationID != app.ID || claim.AppName != app.Name || claim.SpaceSlug != "space-a" {
		t.Fatalf("unexpected dispatch = %+v", claim)
	}
	var appStatus string
	if err := db.Table("applications").Select("status").Where("id = ?", app.ID).Take(&appStatus).Error; err != nil {
		t.Fatal(err)
	}
	if appStatus != model.ResourceActive {
		t.Fatalf("application status after claim = %q, want ACTIVE", appStatus)
	}

	// A failed attempt keeps the job retryable and the slot in DELETING.
	if err := service.CompleteCleanup(ctx, workerClient, claim.Lease, application.CleanupResult{ErrorCode: "PERMISSION_DENIED"}); err != nil {
		t.Fatal(err)
	}
	var failed struct {
		State     string `gorm:"column:state"`
		ErrorCode string `gorm:"column:error_code"`
	}
	if err := db.Table("application_cleanup_jobs").Select("state, error_code").Where("application_id = ?", app.ID).Take(&failed).Error; err != nil {
		t.Fatal(err)
	}
	if failed.State != application.CleanupFailed || failed.ErrorCode != "PERMISSION_DENIED" {
		t.Fatalf("failed job = %+v", failed)
	}
	if audits := countAudits(t, db, "workspace_id = ? AND action = ?", spaceAID, "application.deployment.cleanup.failed"); audits != 1 {
		t.Fatalf("cleanup.failed audit count = %d", audits)
	}
	if state, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); err != nil || state != application.CleanupPending {
		t.Fatalf("failed job must be re-queueable = %q, %v", state, err)
	}
	retry, err := service.ClaimCleanup(ctx, workerClient)
	if err != nil || retry.Lease.Revision <= claim.Lease.Revision {
		t.Fatalf("retry claim = %+v, %v", retry, err)
	}

	// Volumes found: WAITING_VOLUMES until the operator confirms deletion.
	if err := service.CompleteCleanup(ctx, workerClient, retry.Lease, application.CleanupResult{Done: true, HasVolumes: true}); err != nil {
		t.Fatal(err)
	}
	if state, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", true); err != nil || state != application.CleanupPending {
		t.Fatalf("volume-confirming re-delete = %q, %v", state, err)
	}
	volumeClaim, err := service.ClaimCleanup(ctx, workerClient)
	if err != nil || !volumeClaim.DeleteVolumes {
		t.Fatalf("volume claim = %+v, %v", volumeClaim, err)
	}

	// Terminal completion removes only the worker slot; the application and
	// its default deployment stay ACTIVE and untouched.
	if err := service.CompleteCleanup(ctx, workerClient, volumeClaim.Lease, application.CleanupResult{Done: true}); err != nil {
		t.Fatal(err)
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = ?", app.ID, dev.ID, "worker"); count != 0 {
		t.Fatalf("worker slot must be removed after cleanup, rows = %d", count)
	}
	if count := countDeployments(t, db, "application_id = ? AND environment_id = ? AND slug = 'default'", app.ID, dev.ID); count != 1 {
		t.Fatalf("default slot must stay untouched, rows = %d", count)
	}
	var leftStates, leftClaims, leftRevisions, leftJobs int64
	if err := db.Table("application_runtime_states").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&leftStates).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("application_domain_claims").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&leftClaims).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("runtime_config_revisions").Where("application_id = ? AND deployment_name = 'worker'", app.ID).Count(&leftRevisions).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Table("application_cleanup_jobs").Where("application_id = ?", app.ID).Count(&leftJobs).Error; err != nil {
		t.Fatal(err)
	}
	if leftStates != 0 || leftClaims != 0 || leftRevisions != 0 || leftJobs != 0 {
		t.Fatalf("worker artifacts must be gone: states=%d claims=%d revisions=%d jobs=%d", leftStates, leftClaims, leftRevisions, leftJobs)
	}
	if err := db.Table("applications").Select("status").Where("id = ?", app.ID).Take(&appStatus).Error; err != nil {
		t.Fatal(err)
	}
	if appStatus != model.ResourceActive {
		t.Fatalf("application status after terminal cleanup = %q, want ACTIVE", appStatus)
	}
	if audits := countAudits(t, db, "workspace_id = ? AND action = ? AND object_type = ?", spaceAID, "application.deployment.deleted", "application_deployment"); audits != 1 {
		t.Fatalf("application.deployment.deleted audit count = %d", audits)
	}
}

// TestDisableEnvironmentRequiresExtraDeploymentsRemoved proves the guard
// against non-default deployment rows and the success path after deletion.
func TestDisableEnvironmentRequiresExtraDeploymentsRemoved(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	_, dev, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "api-svc", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "工作部署"}); err != nil {
		t.Fatal(err)
	}
	if err := service.DisableEnvironment(ctx, root, spaceAID, app.ID, "dev"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("disable with extra deployment = %v", err)
	}
	if _, err := service.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); err != nil {
		t.Fatal(err)
	}
	if err := service.DisableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
		t.Fatalf("disable after removing extra deployment = %v", err)
	}
	list, err := service.ListEnvironments(ctx, root, spaceAID, app.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %#v, %v", list, err)
	}
	for _, env := range list {
		if env.EnvironmentSlug == "dev" && env.Status != application.AppEnvironmentDisabled {
			t.Fatalf("dev binding status = %q, want DISABLED", env.Status)
		}
	}
}

// TestListDeploymentsOrderingEnrichmentAndExplicitDefault proves ordering
// (default first, then id ASC), per-slot enrichment from runtime state /
// config revisions / active operations, the enabled default view for apps
// created before the environment existed, and read authorization.
func TestListDeploymentsOrderingEnrichmentAndExplicitDefault(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()

	// The application predates any environment: no deployment rows exist yet.
	preApp, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "legacy-app", IdempotencyKey: "pre"})
	if err != nil {
		t.Fatal(err)
	}
	if empty, err := service.ListDeployments(ctx, root, spaceAID, preApp.ID, ""); err != nil || len(empty) != 0 {
		t.Fatalf("list with no environments configured = %#v, %v", empty, err)
	}
	prod, _, _ := setupEnvironments(t, db, root)

	if list, err := service.ListDeployments(ctx, root, spaceAID, preApp.ID, "prod"); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	slot, err := service.EnableEnvironment(ctx, root, spaceAID, preApp.ID, prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	list, err := service.ListDeployments(ctx, root, spaceAID, preApp.ID, "prod")
	if err != nil || len(list) != 1 {
		t.Fatalf("enabled list = %#v, %v", list, err)
	}
	enabled := list[0]
	if enabled.Slug != "default" || enabled.ClusterID != prod.DefaultClusterID || enabled.ClusterName != "生产集群" || enabled.AddressSuffix != slot.AddressSuffix {
		t.Fatalf("unexpected enabled default = %+v", enabled)
	}
	if enabled.DefaultDomain != "legacy-app-"+slot.AddressSuffix+".apps.example.com" || enabled.InternalHost != "legacy-app-default.prod-space-a.svc.cluster.local" {
		t.Fatalf("enabled hosts = %q / %q", enabled.DefaultDomain, enabled.InternalHost)
	}
	if count := countDeployments(t, db, "application_id = ?", preApp.ID); count != 1 {
		t.Fatalf("default must be persisted, rows = %d", count)
	}

	// Enrichment: runtime state, latest confirmed config revision, and an
	// active operation on the default slot.
	if err := db.Exec(`INSERT INTO application_releases (id, workspace_id, application_id, environment_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, deployment_id) VALUES (801, ?, ?, ?, 2, 'nginx:alpine', 'linux/amd64', '{}'::jsonb, '[]'::jsonb, 'DEPLOY', ?)`, spaceAID, preApp.ID, prod.ID, testkit.DeploymentID(t, db, preApp.ID, prod.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, serving_release_id, observed_state, desired_replicas, ready_replicas, deployment_id) VALUES (?, ?, ?, 'default', 801, 'RUNNING', 3, 2, ?)`, spaceAID, preApp.ID, prod.ID, testkit.DeploymentID(t, db, preApp.ID, prod.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, deployment_name, revision, confirmed, spec, deployment_id) VALUES (?, ?, ?, 'default', 1, false, '{}'::jsonb, ?), (?, ?, ?, 'default', 2, true, '{}'::jsonb, ?)`, spaceAID, preApp.ID, prod.ID, testkit.DeploymentID(t, db, preApp.ID, prod.ID, "default"), spaceAID, preApp.ID, prod.ID, testkit.DeploymentID(t, db, preApp.ID, prod.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO deployment_operations (workspace_id, application_id, environment_id, deployment_name, release_id, generation, action, state, deployment_id) VALUES (?, ?, ?, 'default', 801, 1, 'DEPLOY', 'APPLYING', ?)`, spaceAID, preApp.ID, prod.ID, testkit.DeploymentID(t, db, preApp.ID, prod.ID, "default")).Error; err != nil {
		t.Fatal(err)
	}
	list, err = service.ListDeployments(ctx, root, spaceAID, preApp.ID, prod.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("enriched list = %#v, %v", list, err)
	}
	enriched := list[0]
	if enriched.ObservedState != "RUNNING" || enriched.ServingReleaseID != "801" || enriched.DesiredReplicas != 3 || enriched.ReadyReplicas != 2 || enriched.LatestConfigRevision != 2 || !enriched.LatestConfigConfirmed || enriched.ActiveOperationState != "APPLYING" {
		t.Fatalf("enrichment mismatch = %+v", enriched)
	}

	// A second slot joins the real rows: default stays first, then id ASC.
	if _, err := service.EnableEnvironment(ctx, root, spaceAID, preApp.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateDeployment(ctx, root, spaceAID, preApp.ID, application.CreateDeploymentInput{EnvironmentID: prod.ID, Slug: "canary", Name: "金丝雀"})
	if err != nil {
		t.Fatal(err)
	}
	list, err = service.ListDeployments(ctx, root, spaceAID, preApp.ID, prod.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("two-slot list = %#v, %v", list, err)
	}
	if list[0].Slug != "default" || list[1].Slug != "canary" || list[1].ID != created.ID {
		t.Fatalf("unexpected order: %q then %q", list[0].Slug, list[1].Slug)
	}
	if list[0].ObservedState != "RUNNING" || list[1].ObservedState != "NOT_DEPLOYED" || list[1].ActiveOperationState != "" {
		t.Fatalf("per-slot enrichment leaked across slots: %+v", list)
	}

	// Read authorization: granted viewer lists, non-member gets ErrNotFound.
	if err := service.SetMember(ctx, root, spaceAID, preApp.ID, aliceUserID, model.ApplicationViewer); err != nil {
		t.Fatal(err)
	}
	if list, err := service.ListDeployments(ctx, alice, spaceAID, preApp.ID, "prod"); err != nil || len(list) != 2 {
		t.Fatalf("viewer list = %#v, %v", list, err)
	}
	outsider := authorization.Principal{UserID: outsiderUserID, AuthVersion: 1}
	if _, err := service.ListDeployments(ctx, outsider, spaceAID, preApp.ID, "prod"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("outsider list = %v", err)
	}
}

func TestListDeploymentsOmitsDefaultDomainForTCPAndWorker(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	prod, _, _ := setupEnvironments(t, db, root)

	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "slots-svc", IdempotencyKey: "slots-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: prod.ID, Slug: "worker", Name: "Worker"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: prod.ID, Slug: "web", Name: "Web"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, deployment_name, revision, confirmed, spec, deployment_id) VALUES (?, ?, ?, 'default', 1, true, '{"type":"TCP"}'::jsonb, ?), (?, ?, ?, 'worker', 1, true, '{"type":"WORKER"}'::jsonb, ?), (?, ?, ?, 'web', 1, true, '{"type":"HTTP"}'::jsonb, ?)`, spaceAID, app.ID, prod.ID, testkit.DeploymentID(t, db, app.ID, prod.ID, "default"), spaceAID, app.ID, prod.ID, testkit.DeploymentID(t, db, app.ID, prod.ID, "worker"), spaceAID, app.ID, prod.ID, testkit.DeploymentID(t, db, app.ID, prod.ID, "web")).Error; err != nil {
		t.Fatal(err)
	}

	list, err := service.ListDeployments(ctx, root, spaceAID, app.ID, prod.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListDeployments = %#v, %v", list, err)
	}
	bySlug := make(map[string]application.AppDeploymentView, len(list))
	for _, slot := range list {
		bySlug[slot.Slug] = slot
	}
	if bySlug["default"].DefaultDomain != "" {
		t.Fatalf("TCP deployment must not expose DefaultDomain, got %q", bySlug["default"].DefaultDomain)
	}
	if bySlug["worker"].DefaultDomain != "" {
		t.Fatalf("WORKER deployment must not expose DefaultDomain, got %q", bySlug["worker"].DefaultDomain)
	}
	if bySlug["web"].DefaultDomain == "" {
		t.Fatalf("HTTP deployment must expose DefaultDomain")
	}
}

func TestCleanupSeparatesSameSlugAndWaitsForAllClusters(t *testing.T) {
	for _, whole := range []bool{false, true} {
		label := "slot"
		if whole {
			label = "application"
		}
		t.Run(label, func(t *testing.T) {
			db, svc, root, _ := fixture(t)
			ctx := context.Background()
			prod, dev, _ := setupEnvironments(t, db, root)
			app, err := svc.Create(ctx, root, spaceAID, application.CreateInput{Name: "shared", IdempotencyKey: "shared"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.EnableEnvironment(ctx, root, spaceAID, app.ID, dev.ID); err != nil {
				t.Fatal(err)
			}
			envs := []inventory.EnvironmentView{prod, dev}
			for _, env := range envs {
				slot, err := svc.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: env.ID, Slug: "worker", Name: "Worker"})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Exec(`INSERT INTO application_runtime_states(workspace_id,application_id,environment_id,deployment_id,deployment_name,cluster_id,worker_id,cluster_uid,policy_revision,runtime_type,desired_state,observed_state)
 VALUES (?,?,?,?,'worker',?,?,?,1,'HTTP','STOP','STOPPED')`, spaceAID, app.ID, env.ID, slot.ID, slot.ClusterID, "w-"+env.Slug, "uid-"+env.Slug).Error; err != nil {
					t.Fatal(err)
				}
				if !whole {
					if status, err := svc.DeleteDeployment(ctx, root, spaceAID, app.ID, env.ID, "worker", false); err != nil || status != application.CleanupPending {
						t.Fatal(status, err)
					}
				}
			}
			if whole {
				if err := svc.Archive(ctx, root, spaceAID, app.ID, 1); err != nil {
					t.Fatal(err)
				}
				if status, err := svc.Delete(ctx, root, spaceAID, app.ID, 2); err != nil || status != application.CleanupPending {
					t.Fatal(status, err)
				}
			} else if err := svc.Archive(ctx, root, spaceAID, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
				t.Fatal("archive with pending cleanup", err)
			}
			for i, env := range envs {
				w := application.CleanupWorker{ClusterID: env.DefaultClusterID, ClusterUID: "uid-" + env.Slug, ConnectionEpoch: 1}
				claim, err := svc.ClaimCleanup(ctx, w)
				if err != nil {
					t.Fatal(err)
				}
				if !whole && (claim.EnvironmentSlug != env.Slug || claim.DeploymentName != "worker") {
					t.Fatal("wrong cleanup target")
				}
				if err := svc.CompleteCleanup(ctx, w, claim.Lease, application.CleanupResult{Done: true}); err != nil {
					t.Fatal(err)
				}
				var n int64
				if err := db.Table("application_cleanup_jobs").Where("application_id=?", app.ID).Count(&n).Error; err != nil || n != int64(1-i) {
					t.Fatalf("remaining jobs: %d %v", n, err)
				}
				if whole {
					var status string
					if err := db.Table("applications").Select("status").Where("id=?", app.ID).Take(&status).Error; err != nil || (status == "DELETED") != (i == 1) {
						t.Fatal(status, err)
					}
					if err := db.Table("application_environments").Where("application_id=?", app.ID).Count(&n).Error; err != nil || (n == 0) != (i == 1) {
						t.Fatal("binding count", n, err)
					}
				}
			}
		})
	}
}

func TestBackupDeletionUnblocksApplicationAndStorage(t *testing.T) {
	for _, state := range []string{"SUCCEEDED", "FAILED"} {
		t.Run(state, func(t *testing.T) {
			db, apps, root, _ := fixture(t)
			ctx := context.Background()
			_, dev, _ := setupEnvironments(t, db, root)
			app, err := apps.Create(ctx, root, spaceAID, application.CreateInput{Name: "backup-guard", IdempotencyKey: "backup-guard"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = apps.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
				t.Fatal(err)
			}
			deployment := testkit.DeploymentID(t, db, app.ID, dev.ID, "default")
			key, err := security.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			box, err := security.NewSecretBox(key)
			if err != nil {
				t.Fatal(err)
			}
			storages := storage.NewService(db, apps.Access, box, nil, nil, storage.BuiltinInfo{})
			target, err := storages.Create(ctx, root, storage.CreateInput{Name: "backup-target", Provider: "RUSTFS", Endpoint: "https://storage.example.com", Bucket: "test-bucket", AccessKey: "access-key", SecretKey: "secret-key"})
			if err != nil {
				t.Fatal(err)
			}
			var id string
			if err := db.Raw(`INSERT INTO database_backups (workspace_id, application_id, environment_id, deployment_id, cluster_id, engine, state, storage_target_id) VALUES (?, ?, ?, ?, ?, 'POSTGRES', ?, ?) RETURNING id`, spaceAID, app.ID, dev.ID, deployment, dev.DefaultClusterID, state, target.ID).Scan(&id).Error; err != nil {
				t.Fatal(err)
			}
			backups, err := backup.NewService(backup.Config{DB: db, Access: apps.Access, Box: box, Catalog: catalog.NewService(db, apps.Access)})
			if err != nil {
				t.Fatal(err)
			}
			if err := apps.Archive(ctx, root, spaceAID, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
				t.Fatalf("archive with backup: %v", err)
			}
			if err := storages.Delete(ctx, root, target.ID, target.Revision); !errors.Is(err, authorization.ErrConflict) {
				t.Fatalf("storage with backup: %v", err)
			}
			if err := backups.DeleteBackup(ctx, root, spaceAID, app.ID, deployment, id); err != nil {
				t.Fatal(err)
			}
			if err := apps.Archive(ctx, root, spaceAID, app.ID, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := apps.Delete(ctx, root, spaceAID, app.ID, 2); err != nil {
				t.Fatal(err)
			}
			if err := storages.Delete(ctx, root, target.ID, target.Revision); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBackupDeletionUnblocksDeploymentSlot(t *testing.T) {
	for _, state := range []string{"SUCCEEDED", "FAILED"} {
		t.Run(state, func(t *testing.T) {
			db, apps, root, _ := fixture(t)
			ctx := context.Background()
			_, dev, _ := setupEnvironments(t, db, root)
			app, err := apps.Create(ctx, root, spaceAID, application.CreateInput{Name: "slot-backup-guard", IdempotencyKey: "slot-backup-guard"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := apps.EnableEnvironment(ctx, root, spaceAID, app.ID, "dev"); err != nil {
				t.Fatal(err)
			}
			if _, err := apps.CreateDeployment(ctx, root, spaceAID, app.ID, application.CreateDeploymentInput{EnvironmentID: dev.ID, Slug: "worker", Name: "worker"}); err != nil {
				t.Fatal(err)
			}
			deployment := testkit.DeploymentID(t, db, app.ID, dev.ID, "worker")
			key, err := security.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			box, err := security.NewSecretBox(key)
			if err != nil {
				t.Fatal(err)
			}
			storages := storage.NewService(db, apps.Access, box, nil, nil, storage.BuiltinInfo{})
			target, err := storages.Create(ctx, root, storage.CreateInput{Name: "slot-backup-target", Provider: "RUSTFS", Endpoint: "https://storage.example.com", Bucket: "test-bucket", AccessKey: "access-key", SecretKey: "secret-key"})
			if err != nil {
				t.Fatal(err)
			}
			var id string
			if err := db.Raw(`INSERT INTO database_backups (workspace_id, application_id, environment_id, deployment_id, cluster_id, engine, state, storage_target_id) VALUES (?, ?, ?, ?, ?, 'POSTGRES', ?, ?) RETURNING id`, spaceAID, app.ID, dev.ID, deployment, dev.DefaultClusterID, state, target.ID).Scan(&id).Error; err != nil {
				t.Fatal(err)
			}
			backups, err := backup.NewService(backup.Config{DB: db, Access: apps.Access, Box: box, Catalog: catalog.NewService(db, apps.Access)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := apps.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); !errors.Is(err, authorization.ErrConflict) {
				t.Fatalf("deployment deletion with backup: %v", err)
			}
			if err := backups.DeleteBackup(ctx, root, spaceAID, app.ID, deployment, id); err != nil {
				t.Fatal(err)
			}
			if _, err := apps.DeleteDeployment(ctx, root, spaceAID, app.ID, dev.ID, "worker", false); err != nil {
				t.Fatalf("deployment deletion after backup removal: %v", err)
			}
		})
	}
}

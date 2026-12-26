package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
)

// seedDeployment inserts one application_deployments row directly: the
// (environment_id, cluster_id, slug) binding is immutable and only Wave 2B's
// application domain will expose creation through the API.
func seedDeployment(t *testing.T, db *gorm.DB, workspaceID, applicationID, environmentID, clusterID, slug, suffix string) {
	t.Helper()
	if err := db.Exec(`INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		workspaceID, applicationID, environmentID, clusterID, slug, slug+" 部署", suffix).Error; err != nil {
		t.Fatal(err)
	}
}

func TestResolveRuntimeForSlotUsesDeploymentBinding(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	clusterA, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群A", WorkerID: "worker-a", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	clusterB, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群B", WorkerID: "worker-b", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	prod, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "prod", Name: "生产环境", ClusterIDs: []string{clusterA.ID, clusterB.ID}, DefaultClusterID: clusterA.ID, BuildClusterID: clusterA.ID,
		RegistryID: registry.ID, RepositoryPrefix: "prod", BaseDomain: "apps.example.com", IsDefault: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	staging, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "staging", Name: "预发环境", ClusterIDs: []string{clusterB.ID, clusterA.ID}, DefaultClusterID: clusterB.ID,
		RegistryID: registry.ID, RepositoryPrefix: "stage", BaseDomain: "staging.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	qualify(t, env, clusterA, registry)
	qualify(t, env, clusterB, registry)

	testkit.SeedDeployments(t, env.db)
	if err := env.db.Exec("UPDATE application_deployments SET address_suffix='k7m2x9' WHERE application_id=301 AND slug='default'").Error; err != nil {
		t.Fatal(err)
	}
	// Seed one non-default slot per environment, each bound to a cluster that
	// differs from the environment default and carrying its own 6-char suffix.
	seedDeployment(t, env.db, "201", "301", prod.ID, clusterB.ID, "worker", "zz9w4x")
	seedDeployment(t, env.db, "201", "301", staging.ID, clusterA.ID, "worker", "q8n3v7")

	// Default environment: the slot's immutable binding decides cluster and
	// suffix; the domain format stays <app>-<suffix>.<base> (no slug segment).
	summary, err := env.service.ResolveRuntimeForSlot(ctx, env.root, "201", "301", prod.ID, "worker", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Ready || summary.DeploymentName != "worker" {
		t.Fatalf("slot summary = %#v", summary)
	}
	if summary.ClusterID != clusterB.ID {
		t.Fatalf("slot must use its immutable bound cluster: got %s want %s", summary.ClusterID, clusterB.ID)
	}
	if summary.ClusterID == prod.DefaultClusterID {
		t.Fatalf("slot cluster must differ from env default cluster %s", prod.DefaultClusterID)
	}
	if summary.DefaultDomain != "gateway-zz9w4x.apps.example.com" {
		t.Fatalf("default-env slot domain = %q", summary.DefaultDomain)
	}

	// Non-default environment: <app>-<env>-<suffix>.<base>, still no slug.
	stagingSummary, err := env.service.ResolveRuntimeForSlot(ctx, env.root, "201", "301", "staging", "worker", 0)
	if err != nil {
		t.Fatal(err)
	}
	if stagingSummary.ClusterID != clusterA.ID || stagingSummary.DefaultDomain != "gateway-staging-q8n3v7.staging.example.com" {
		t.Fatalf("staging slot summary = %#v", stagingSummary)
	}

	defaultSummary, err := env.service.ResolveRuntimeForSlot(ctx, env.root, "201", "301", prod.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if defaultSummary.DeploymentName != naming.DefaultDeploymentSlug || defaultSummary.ClusterID != prod.DefaultClusterID {
		t.Fatalf("default slot summary = %#v", defaultSummary)
	}
	if defaultSummary.DefaultDomain != "gateway-k7m2x9.apps.example.com" {
		t.Fatalf("default slot domain = %q", defaultSummary.DefaultDomain)
	}

	// ResolveRuntime delegates to default-env default-slot resolution.
	envSummary, err := env.service.ResolveRuntime(ctx, env.root, "201", "301", 0)
	if err != nil {
		t.Fatal(err)
	}
	if envSummary.DeploymentName != naming.DefaultDeploymentSlug || envSummary.ClusterID != prod.DefaultClusterID {
		t.Fatalf("ResolveRuntime summary = %#v", envSummary)
	}

	// An unknown non-default deployment slug is ErrNotFound; an invalid slug
	// is ErrInvalid; build resolution still leaves DeploymentName empty.
	if _, err := env.service.ResolveRuntimeForSlot(ctx, env.root, "201", "301", prod.ID, "ghost", 0); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown slot = %v", err)
	}
	if _, err := env.service.ResolveRuntimeForSlot(ctx, env.root, "201", "301", prod.ID, "Ghost", 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("invalid slug = %v", err)
	}
	build, err := env.service.ResolveBuildForEnv(ctx, env.root, "201", "301", prod.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if build.DeploymentName != "" || build.ClusterID != prod.BuildClusterID {
		t.Fatalf("build summary = %#v", build)
	}
}

func TestUpdateEnvironmentRejectsUnbindWhileDeploymentBound(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	clusterA, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群A", WorkerID: "worker-a", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	clusterB, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群B", WorkerID: "worker-b", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	prod, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "prod", Name: "生产环境", ClusterIDs: []string{clusterA.ID, clusterB.ID}, DefaultClusterID: clusterA.ID,
		RegistryID: registry.ID, BaseDomain: "apps.example.com", IsDefault: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	staging, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "staging", Name: "预发环境", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID,
		RegistryID: registry.ID, BaseDomain: "staging.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	// No application_runtime_states rows exist at all — the deployment
	// binding alone must block the unbind.
	seedDeployment(t, env.db, "201", "301", prod.ID, clusterB.ID, "worker", "zz9w4x")
	var stateCount int64
	if err := env.db.Table("application_runtime_states").Count(&stateCount).Error; err != nil || stateCount != 0 {
		t.Fatalf("precondition runtime states = %d, %v", stateCount, err)
	}
	if _, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name: "生产环境", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID, ExpectedRevision: prod.Revision,
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("unbind with bound deployment = %v", err)
	}

	// Keeping the bound cluster succeeds.
	updated, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name: "生产环境", ClusterIDs: []string{clusterA.ID, clusterB.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID, ExpectedRevision: prod.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != prod.Revision+1 || len(updated.Clusters) != 2 {
		t.Fatalf("update keeping bound cluster = %#v", updated)
	}

	// DeleteEnvironment rejects a non-default environment that still has a
	// deployment bound, and succeeds once the deployment row is removed.
	seedDeployment(t, env.db, "201", "302", staging.ID, clusterA.ID, "canary", "m4t8r2")
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("delete env with deployment = %v", err)
	}
	if err := env.db.Exec(`DELETE FROM application_deployments WHERE environment_id = ?`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); err != nil {
		t.Fatalf("delete env after removing deployments = %v", err)
	}
}

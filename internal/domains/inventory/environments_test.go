package inventory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/naming"
)

func TestEnvironmentCRUDAuthAndAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	clusterA, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群A", WorkerID: "worker-a", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterB, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群B", WorkerID: "worker-b", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "默认仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant"})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin mutations must be denied.
	for _, principal := range []authorization.Principal{env.admin, env.viewer} {
		if _, err := env.service.CreateEnvironment(ctx, principal, CreateEnvironmentInput{
			Slug: "dev", Name: "开发环境", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID,
		}); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("non-admin CreateEnvironment = %v", err)
		}
	}

	// Invalid slugs (reserved, uppercase, too long) must be rejected.
	for _, badSlug := range []string{"", "kube", "k3s", "yumme", "build", "traefik", "default", "system", "DEV", "1dev", "dev-", "a-very-long-environment-slug-123"} {
		if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
			Slug: badSlug, Name: "非法", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID,
		}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("slug %q should fail with ErrInvalid, got %v", badSlug, err)
		}
	}

	// Missing cluster/registry associations must return ErrNotFound.
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterIDs: []string{"99999"}, DefaultClusterID: "99999", RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing runtime cluster = %v", err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, BuildClusterID: "99999", RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing build cluster = %v", err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: "99999",
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing registry = %v", err)
	}

	// The default cluster must stay inside the bound cluster list; an empty
	// association set is rejected outright.
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterB.ID, RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("default cluster outside list = %v", err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("empty cluster list = %v", err)
	}

	// Create default prod and non-default staging environments.
	prod, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		Description:      "主生产集群",
		ClusterIDs:       []string{clusterA.ID},
		DefaultClusterID: clusterA.ID,
		BuildClusterID:   clusterA.ID,
		RegistryID:       registry.ID,
		RepositoryPrefix: "prod",
		BaseDomain:       "Prod.Example.COM.",
		SortOrder:        10,
		IsDefault:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !prod.IsDefault || prod.Revision != 1 || prod.BaseDomain != "prod.example.com" || prod.DefaultClusterID != clusterA.ID || prod.DefaultClusterName != "集群A" || prod.BuildClusterID != clusterA.ID || len(prod.Clusters) != 1 || !prod.Clusters[0].IsDefault || prod.ResourceDefault.CPUMillis != 250 || prod.ResourceLimits.MemoryMiB != 2048 {
		t.Fatalf("unexpected prod view = %#v", prod)
	}

	// Duplicate slug conflicts.
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "prod", Name: "重复", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("duplicate slug = %v", err)
	}

	staging, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:                "staging",
		Name:                "预发环境",
		ClusterIDs:          []string{clusterB.ID},
		DefaultClusterID:    clusterB.ID,
		RegistryID:          registry.ID,
		BaseDomain:          "staging.example.com",
		ResourceDefault:     Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:      Resources{CPUMillis: 4000, MemoryMiB: 4096},
		AutoRecoveryEnabled: true,
		SortOrder:           20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if staging.IsDefault || staging.BuildClusterID != "" || staging.DefaultClusterName != "集群B" || !staging.AutoRecoveryEnabled {
		t.Fatalf("unexpected staging view = %#v", staging)
	}

	// Any authenticated user (workspace admin or viewer) can list and get environments.
	for _, principal := range []authorization.Principal{env.admin, env.viewer} {
		list, err := env.service.ListEnvironments(ctx, principal)
		if err != nil || len(list) != 2 || list[0].Slug != "prod" || list[1].Slug != "staging" || len(list[0].Clusters) != 1 {
			t.Fatalf("ListEnvironments(%s) = %#v, %v", principal.UserID, list, err)
		}
		gotByID, err := env.service.GetEnvironment(ctx, principal, staging.ID)
		if err != nil || gotByID.Slug != "staging" {
			t.Fatalf("GetEnvironment by ID = %#v, %v", gotByID, err)
		}
		gotBySlug, err := env.service.GetEnvironment(ctx, principal, "prod")
		if err != nil || gotBySlug.ID != prod.ID {
			t.Fatalf("GetEnvironment by slug = %#v, %v", gotBySlug, err)
		}
	}

	// Unauthenticated user is rejected.
	if _, err := env.service.ListEnvironments(ctx, authorization.Principal{}); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("unauthenticated ListEnvironments = %v", err)
	}

	// Update environment with CAS check, cluster rebind (removing clusterA,
	// which has no active runtime state) and clearing BuildClusterID.
	updated, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name:                "生产集群-新",
		Description:         "更新说明",
		ClusterIDs:          []string{clusterB.ID},
		DefaultClusterID:    clusterB.ID,
		RegistryID:          registry.ID,
		RepositoryPrefix:    "prod-v2",
		BaseDomain:          "prod2.example.com",
		ResourceDefault:     Resources{CPUMillis: 300, MemoryMiB: 384},
		ResourceLimits:      Resources{CPUMillis: 3000, MemoryMiB: 3072},
		AutoRecoveryEnabled: true,
		SortOrder:           5,
		ExpectedRevision:    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.BuildClusterID != "" || updated.DefaultClusterID != clusterB.ID || updated.DefaultClusterName != "集群B" || len(updated.Clusters) != 1 || updated.Clusters[0].ClusterID != clusterB.ID || updated.SortOrder != 5 {
		t.Fatalf("unexpected updated prod = %#v", updated)
	}
	var oldPairCount int64
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ?", prod.ID).Count(&oldPairCount).Error; err != nil || oldPairCount != 1 {
		t.Fatalf("rebind left stale pairs = %d, %v", oldPairCount, err)
	}
	// Stale revision conflicts.
	if _, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name: "过期", ClusterIDs: []string{clusterB.ID}, DefaultClusterID: clusterB.ID, RegistryID: registry.ID, ExpectedRevision: 1,
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale UpdateEnvironment = %v", err)
	}
	// Non-admin update/delete/set_default denied.
	if _, err := env.service.UpdateEnvironment(ctx, env.admin, prod.ID, UpdateEnvironmentInput{
		Name: "越权", ClusterIDs: []string{clusterB.ID}, DefaultClusterID: clusterB.ID, RegistryID: registry.ID, ExpectedRevision: 2,
	}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin UpdateEnvironment = %v", err)
	}
	if _, err := env.service.SetDefaultEnvironment(ctx, env.admin, staging.ID); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin SetDefaultEnvironment = %v", err)
	}
	if err := env.service.DeleteEnvironment(ctx, env.admin, staging.ID); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin DeleteEnvironment = %v", err)
	}

	// Unbinding a cluster with an active runtime state must be rejected: the
	// state row is placed on clusterB with desired_state RUN (default).
	if err := env.db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain) VALUES (201, 301, ?, ?, 'worker-b', 'uid-worker-b', 1, 'HTTP', 'gateway-k7m2x9.staging.example.com')`, staging.ID, clusterB.ID).Error; err != nil {
		t.Fatal(err)
	}
	_, unbindErr := env.service.UpdateEnvironment(ctx, env.root, staging.ID, UpdateEnvironmentInput{
		Name: "解绑运行中集群", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID, ExpectedRevision: 1,
	})
	if !errors.Is(unbindErr, authorization.ErrConflict) || !strings.Contains(unbindErr.Error(), "不能解绑") {
		t.Fatalf("unbind active cluster should conflict with 解绑 message = %v", unbindErr)
	}
	// A stopped state row no longer blocks the unbind.
	if err := env.db.Exec(`UPDATE application_runtime_states SET desired_state = 'STOP' WHERE environment_id = ?`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}
	unbound, err := env.service.UpdateEnvironment(ctx, env.root, staging.ID, UpdateEnvironmentInput{
		Name: "预发环境", ClusterIDs: []string{clusterA.ID}, DefaultClusterID: clusterA.ID, RegistryID: registry.ID, ExpectedRevision: 1,
	})
	if err != nil || unbound.DefaultClusterID != clusterA.ID || len(unbound.Clusters) != 1 {
		t.Fatalf("unbind stopped cluster = %#v, %v", unbound, err)
	}
	// Restore staging's original binding for the delete-guard checks below.
	if _, err := env.service.UpdateEnvironment(ctx, env.root, staging.ID, UpdateEnvironmentInput{
		Name: "预发环境", ClusterIDs: []string{clusterB.ID}, DefaultClusterID: clusterB.ID, RegistryID: registry.ID, ExpectedRevision: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec(`DELETE FROM application_runtime_states WHERE environment_id = ?`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}

	// Cannot delete the default environment.
	if err := env.service.DeleteEnvironment(ctx, env.root, prod.ID); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("delete default env should fail with ErrInvalid, got %v", err)
	}

	// Cannot delete environment referenced by non-NOT_DEPLOYED runtime state.
	if err := env.db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, observed_state) VALUES (201, 301, ?, 'RUNNING')`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("delete env with running runtime state = %v", err)
	}
	if err := env.db.Exec(`UPDATE application_runtime_states SET observed_state = 'NOT_DEPLOYED' WHERE environment_id = ?`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}

	// Cannot delete environment still referenced by application_environments.
	if err := env.db.Exec(`INSERT INTO application_environments (workspace_id, application_id, environment_id, address_suffix, status) VALUES (201, 301, ?, 'abc123', 'ACTIVE')`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("delete env with application_environments binding = %v", err)
	}
	if err := env.db.Exec(`DELETE FROM application_environments WHERE environment_id = ?`, staging.ID).Error; err != nil {
		t.Fatal(err)
	}

	// Switch default to staging, then delete old prod.
	switched, err := env.service.SetDefaultEnvironment(ctx, env.root, staging.ID)
	if err != nil || !switched.IsDefault || switched.Revision != 4 {
		t.Fatalf("SetDefaultEnvironment = %#v, %v", switched, err)
	}
	oldProd, err := env.service.GetEnvironment(ctx, env.root, prod.ID)
	if err != nil || oldProd.IsDefault || oldProd.Revision != 3 {
		t.Fatalf("old default after switch = %#v, %v", oldProd, err)
	}

	if err := env.service.DeleteEnvironment(ctx, env.root, prod.ID); err != nil {
		t.Fatalf("DeleteEnvironment on non-default unreferenced env = %v", err)
	}
	var prodPairs int64
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ?", prod.ID).Count(&prodPairs).Error; err != nil || prodPairs != 0 {
		t.Fatalf("delete must clear environment_clusters rows = %d, %v", prodPairs, err)
	}
	if _, err := env.service.GetEnvironment(ctx, env.root, prod.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("deleted env should return ErrNotFound, got %v", err)
	}

	prodAudits := auditActions(env, prod.ID)
	for _, action := range []string{"instance.environment.create", "instance.environment.update", "instance.environment.delete"} {
		if !prodAudits[action] {
			t.Fatalf("missing audit action %q on prod: %v", action, prodAudits)
		}
	}
	stagingAudits := auditActions(env, staging.ID)
	if !stagingAudits["instance.environment.create"] || !stagingAudits["instance.environment.set_default"] {
		t.Fatalf("missing audit actions on staging: %v", stagingAudits)
	}
}

func TestSavePolicySyncsDefaultEnvironmentAndClusters(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Before SavePolicy, ResolveEnvironment("") returns synthetic sentinel with found=false.
	synth, found, err := ResolveEnvironment(env.db, "")
	if err != nil || found || synth.ID != "0" || synth.Slug != naming.DefaultEnvironmentSlug || !synth.IsDefault || synth.DefaultClusterID != "" || len(synth.Clusters) != 0 {
		t.Fatalf("pre-policy ResolveEnvironment('') = %#v, found=%v, err=%v", synth, found, err)
	}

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

	// Legacy sentinel rows (environment_id = 0) stay untouched: the policy
	// sync must no longer backfill them.
	if err := env.db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, observed_state) VALUES (201, 301, 'NOT_DEPLOYED')`).Error; err != nil {
		t.Fatal(err)
	}

	// First SavePolicy creates the default prod environment and binds the
	// runtime cluster as its default in environment_clusters.
	policy, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildClusterID:      clusterA.ID,
		RuntimeClusterID:    clusterA.ID,
		RegistryID:          registry.ID,
		RepositoryPrefix:    "apps",
		BaseDomain:          "apps.example.com",
		ResourceDefault:     Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:      Resources{CPUMillis: 2000, MemoryMiB: 2048},
		AutoRecoveryEnabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	prod, found, err := ResolveEnvironment(env.db, "")
	if err != nil || !found || prod.Slug != "prod" || !prod.IsDefault || prod.DefaultClusterID != clusterA.ID || prod.DefaultClusterName != "集群A" || prod.BuildClusterID != clusterA.ID || len(prod.Clusters) != 1 || !prod.Clusters[0].IsDefault || prod.BaseDomain != "apps.example.com" {
		t.Fatalf("synced prod env = %#v, found=%v, err=%v", prod, found, err)
	}
	var pairCount, defaultCount int64
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ?", prod.ID).Count(&pairCount).Error; err != nil || pairCount != 1 {
		t.Fatalf("environment_clusters pairs after first sync = %d, %v", pairCount, err)
	}
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ? AND is_default = ?", prod.ID, true).Count(&defaultCount).Error; err != nil || defaultCount != 1 {
		t.Fatalf("default pairs after first sync = %d, %v", defaultCount, err)
	}
	var sentinelCount int64
	if err := env.db.Table("application_runtime_states").Where("environment_id = 0").Count(&sentinelCount).Error; err != nil || sentinelCount != 1 {
		t.Fatalf("environment_id = 0 sentinel must not be backfilled: %d, %v", sentinelCount, err)
	}

	// Subsequent SavePolicy updates the default prod row idempotently and
	// moves the default cluster binding to the new runtime cluster without
	// violating uk_environment_clusters_default.
	if _, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildClusterID:      clusterA.ID,
		RuntimeClusterID:    clusterB.ID,
		RegistryID:          registry.ID,
		RepositoryPrefix:    "apps-v2",
		BaseDomain:          "v2.example.com",
		ResourceDefault:     Resources{CPUMillis: 250, MemoryMiB: 256},
		ResourceLimits:      Resources{CPUMillis: 1500, MemoryMiB: 1536},
		AutoRecoveryEnabled: true,
		ExpectedRevision:    policy.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	list, err := env.service.ListEnvironments(ctx, env.root)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected single synced default env, got %#v, %v", list, err)
	}
	rebound := list[0]
	if rebound.ID != prod.ID || rebound.DefaultClusterID != clusterB.ID || rebound.DefaultClusterName != "集群B" || rebound.BuildClusterID != clusterA.ID || rebound.BaseDomain != "v2.example.com" || !rebound.AutoRecoveryEnabled || rebound.Revision != 2 || len(rebound.Clusters) != 2 {
		t.Fatalf("second SavePolicy did not rebind default cluster = %#v", rebound)
	}
	for _, item := range rebound.Clusters {
		if item.ClusterID == clusterA.ID && item.IsDefault {
			t.Fatalf("previous default cluster must lose the default flag: %#v", rebound.Clusters)
		}
		if item.ClusterID == clusterB.ID && !item.IsDefault {
			t.Fatalf("new runtime cluster must become the default: %#v", rebound.Clusters)
		}
	}
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ?", prod.ID).Count(&pairCount).Error; err != nil || pairCount != 2 {
		t.Fatalf("environment_clusters pairs after rebind = %d, %v", pairCount, err)
	}
	if err := env.db.Model(&environmentClusterRecord{}).Where("environment_id = ? AND is_default = ?", prod.ID, true).Count(&defaultCount).Error; err != nil || defaultCount != 1 {
		t.Fatalf("default pairs after rebind = %d, %v", defaultCount, err)
	}
	if !auditActions(env, model.SettingGroupExecutionPolicy)["instance.policy.save"] {
		t.Fatal("missing policy audit")
	}
}

func TestEnvironmentHasCluster(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群", WorkerID: "worker-a", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发环境", ClusterIDs: []string{cluster.ID}, DefaultClusterID: cluster.ID, RegistryID: registry.ID, BaseDomain: "dev.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	dev, _, err := ResolveEnvironment(env.db, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := EnvironmentHasCluster(env.db, dev.ID, cluster.ID); err != nil || !ok {
		t.Fatalf("EnvironmentHasCluster bound = %v, %v", ok, err)
	}
	if ok, err := EnvironmentHasCluster(env.db, dev.ID, "999"); err != nil || ok {
		t.Fatalf("EnvironmentHasCluster unbound = %v, %v", ok, err)
	}
}

func TestDefaultDomainForEnv(t *testing.T) {
	cases := []struct {
		name   string
		app    string
		suffix string
		env    EnvironmentView
		want   string
	}{
		{
			name:   "default prod omits env slug",
			app:    "gateway",
			suffix: "k7m2x9",
			env:    EnvironmentView{Slug: "prod", BaseDomain: "apps.example.com", IsDefault: true},
			want:   "gateway-k7m2x9.apps.example.com",
		},
		{
			name:   "non-default staging includes env slug",
			app:    "gateway",
			suffix: "z9y8x7",
			env:    EnvironmentView{Slug: "staging", BaseDomain: "staging.example.com", IsDefault: false},
			want:   "gateway-staging-z9y8x7.staging.example.com",
		},
		{
			name:   "prod slug keeps backward-compatible format even if not default",
			app:    "gateway",
			suffix: "k7m2x9",
			env:    EnvironmentView{Slug: "prod", BaseDomain: "apps.example.com", IsDefault: false},
			want:   "gateway-k7m2x9.apps.example.com",
		},
		{
			name:   "empty base domain returns empty",
			app:    "gateway",
			suffix: "k7m2x9",
			env:    EnvironmentView{Slug: "dev", BaseDomain: "", IsDefault: false},
			want:   "",
		},
	}
	for _, tc := range cases {
		if got := DefaultDomainForEnv(tc.app, tc.suffix, tc.env); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestResolveForEnvMultiClusterAndSuffixOverride(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	clusterProd, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "生产集群", WorkerID: "worker-prod", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterStaging, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "预发集群", WorkerID: "worker-staging", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	clusterBuild, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "独立构建集群", WorkerID: "worker-build", Capacity: 4})
	if err != nil {
		t.Fatal(err)
	}
	regProd, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "生产仓库", URL: "https://reg-prod.example.com", RepositoryPrefix: "org"})
	if err != nil {
		t.Fatal(err)
	}
	regStaging, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "预发仓库", URL: "https://reg-staging.example.com", RepositoryPrefix: "org-stg"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	for _, item := range []struct {
		cluster ClusterView
		arch    string
	}{
		{clusterProd, "amd64"},
		{clusterStaging, "arm64"},
		{clusterBuild, "amd64"},
	} {
		if err := env.db.Model(&clusterRecord{}).Where("id = ?", item.cluster.ID).Updates(map[string]any{
			"cluster_uid":   "uid-" + item.cluster.WorkerID,
			"os":            "linux",
			"arch":          item.arch,
			"connected_at":  now,
			"last_seen":     now,
			"build_ready":   true,
			"runtime_ready": true,
			"ingress_ready": true,
			"metrics_ready": true,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, reg := range []RegistryView{regProd, regStaging} {
		if err := env.db.Model(&registryRecord{}).Where("id = ?", reg.ID).Updates(map[string]any{
			"verified_at":       now,
			"verified_revision": reg.Revision,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	// SavePolicy creates default prod environment on clusterProd/regProd.
	policy, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildClusterID:   clusterProd.ID,
		RuntimeClusterID: clusterProd.ID,
		RegistryID:       regProd.ID,
		RepositoryPrefix: "apps",
		BaseDomain:       "apps.example.com",
		ResourceDefault:  Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:   Resources{CPUMillis: 2000, MemoryMiB: 2048},
	})
	if err != nil {
		t.Fatal(err)
	}
	prodEnv, err := env.service.GetEnvironment(ctx, env.root, "prod")
	if err != nil {
		t.Fatal(err)
	}

	// Create staging (two bound clusters, clusterStaging default) and dev
	// (dedicated build cluster).
	stagingEnv, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:                "staging",
		Name:                "预发环境",
		ClusterIDs:          []string{clusterStaging.ID, clusterProd.ID},
		DefaultClusterID:    clusterStaging.ID,
		RegistryID:          regStaging.ID,
		RepositoryPrefix:    "stg-apps",
		BaseDomain:          "staging.example.com",
		ResourceDefault:     Resources{CPUMillis: 250, MemoryMiB: 256},
		ResourceLimits:      Resources{CPUMillis: 1000, MemoryMiB: 1024},
		AutoRecoveryEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stagingEnv.Clusters) != 2 || stagingEnv.Clusters[0].ClusterID != clusterStaging.ID || !stagingEnv.Clusters[0].IsDefault || stagingEnv.Clusters[1].ClusterID != clusterProd.ID || stagingEnv.Clusters[1].IsDefault {
		t.Fatalf("staging clusters = %#v", stagingEnv.Clusters)
	}
	devEnv, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:             "dev",
		Name:             "开发环境",
		ClusterIDs:       []string{clusterStaging.ID},
		DefaultClusterID: clusterStaging.ID,
		BuildClusterID:   clusterBuild.ID,
		RegistryID:       regStaging.ID,
		BaseDomain:       "dev.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Default resolution (empty envIDOrSlug) uses prod.
	prodSummary, err := env.service.ResolveRuntime(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || !prodSummary.Ready {
		t.Fatalf("ResolveRuntime default = %#v, %v", prodSummary, err)
	}
	if prodSummary.EnvironmentID != prodEnv.ID || prodSummary.EnvironmentSlug != "prod" || prodSummary.ClusterID != clusterProd.ID || prodSummary.ClusterName != "生产集群" || prodSummary.Platform != "linux/amd64" || prodSummary.DefaultDomain != "gateway-k7m2x9.apps.example.com" || prodSummary.ImageRepository != "reg-prod.example.com/org/apps/301" {
		t.Fatalf("unexpected prod summary = %#v", prodSummary)
	}

	// Staging runtime & build resolution (by slug and by ID): arm64
	// clusterStaging is the default cluster, build falls back to it.
	stgRuntime, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", "staging", 0)
	if err != nil || !stgRuntime.Ready {
		t.Fatalf("ResolveRuntimeForEnv staging = %#v, %v", stgRuntime, err)
	}
	if stgRuntime.EnvironmentID != stagingEnv.ID || stgRuntime.EnvironmentSlug != "staging" || stgRuntime.ClusterID != clusterStaging.ID || stgRuntime.Platform != "linux/arm64" || stgRuntime.DefaultDomain != "gateway-staging-k7m2x9.staging.example.com" || stgRuntime.ImageRepository != "reg-staging.example.com/org-stg/stg-apps/301" || !stgRuntime.AutoRecoveryEnabled {
		t.Fatalf("unexpected staging runtime summary = %#v", stgRuntime)
	}
	stgBuild, err := env.service.ResolveBuildForEnv(ctx, env.viewer, "201", "301", stagingEnv.ID, stagingEnv.Revision)
	if err != nil || !stgBuild.Ready || stgBuild.ClusterID != clusterStaging.ID || stgBuild.Platform != "linux/arm64" {
		t.Fatalf("ResolveBuildForEnv staging fallback = %#v, %v", stgBuild, err)
	}

	// Dev uses separate build cluster (amd64) vs default runtime cluster (arm64).
	devBuild, err := env.service.ResolveBuildForEnv(ctx, env.viewer, "201", "301", devEnv.Slug, 0)
	if err != nil || !devBuild.Ready || devBuild.ClusterID != clusterBuild.ID || devBuild.Platform != "linux/amd64" {
		t.Fatalf("ResolveBuildForEnv dev = %#v, %v", devBuild, err)
	}
	devRuntime, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", devEnv.Slug, 0)
	if err != nil || !devRuntime.Ready || devRuntime.ClusterID != clusterStaging.ID || devRuntime.Platform != "linux/arm64" {
		t.Fatalf("ResolveRuntimeForEnv dev = %#v, %v", devRuntime, err)
	}

	// EnvironmentHasCluster sees the M:N associations written above.
	if ok, err := EnvironmentHasCluster(env.db, stagingEnv.ID, clusterProd.ID); err != nil || !ok {
		t.Fatalf("staging must contain clusterProd = %v, %v", ok, err)
	}
	if ok, err := EnvironmentHasCluster(env.db, prodEnv.ID, clusterStaging.ID); err != nil || ok {
		t.Fatalf("prod must not contain clusterStaging = %v, %v", ok, err)
	}

	// Application-specific address suffix in application_environments overrides applications.address_suffix.
	if err := env.db.Exec(`INSERT INTO application_environments (workspace_id, application_id, environment_id, address_suffix, status) VALUES (201, 301, ?, 'z9y8x7', 'ACTIVE')`, stagingEnv.ID).Error; err != nil {
		t.Fatal(err)
	}
	stgWithBinding, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", "staging", 0)
	if err != nil || stgWithBinding.DefaultDomain != "gateway-staging-z9y8x7.staging.example.com" {
		t.Fatalf("staging domain with binding = %#v, %v", stgWithBinding, err)
	}

	// Unknown environment returns ErrNotFound; stale revision returns ErrConflict.
	if _, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", "nonexistent", 0); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown env = %v", err)
	}
	if _, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", "staging", stagingEnv.Revision+1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale env revision = %v", err)
	}

	// Verify CurrentBaseDomain reflects the active default environment.
	base, err := env.service.CurrentBaseDomain(ctx)
	if err != nil || base != "apps.example.com" {
		t.Fatalf("CurrentBaseDomain = %q, %v", base, err)
	}
	if _, err := env.service.SetDefaultEnvironment(ctx, env.root, stagingEnv.ID); err != nil {
		t.Fatal(err)
	}
	base, err = env.service.CurrentBaseDomain(ctx)
	if err != nil || base != "staging.example.com" {
		t.Fatalf("CurrentBaseDomain after default switch = %q, %v", base, err)
	}
	// Verify no stale test rows leak into unrelated model usage.
	var appCount int64
	if err := env.db.Model(&model.Application{}).Count(&appCount).Error; err != nil || appCount != 2 {
		t.Fatalf("unexpected app count = %d, %v", appCount, err)
	}
}

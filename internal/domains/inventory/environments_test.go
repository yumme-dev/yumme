package inventory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/naming"
)

func TestEnvironmentCRUDAuthAndAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	nodeA, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "集群A", WorkerID: "worker-a", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	nodeB, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "集群B", WorkerID: "worker-b", Capacity: 2})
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
			Slug: "dev", Name: "开发环境", ClusterNodeID: nodeA.ID, RegistryID: registry.ID,
		}); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("non-admin CreateEnvironment = %v", err)
		}
	}

	// Invalid slugs (reserved, uppercase, too long) must be rejected.
	for _, badSlug := range []string{"", "kube", "k3s", "yumme", "build", "traefik", "default", "system", "DEV", "1dev", "dev-", "a-very-long-environment-slug-123"} {
		if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
			Slug: badSlug, Name: "非法", ClusterNodeID: nodeA.ID, RegistryID: registry.ID,
		}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("slug %q should fail with ErrInvalid, got %v", badSlug, err)
		}
	}

	// Missing node/registry associations must return ErrNotFound.
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterNodeID: "99999", RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing cluster node = %v", err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterNodeID: nodeA.ID, BuildNodeID: "99999", RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing build node = %v", err)
	}
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "dev", Name: "开发", ClusterNodeID: nodeA.ID, RegistryID: "99999",
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing registry = %v", err)
	}

	// Create default prod and non-default staging/dev environments.
	prod, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		Description:      "主生产集群",
		ClusterNodeID:    nodeA.ID,
		BuildNodeID:      nodeA.ID,
		RegistryID:       registry.ID,
		RepositoryPrefix: "prod",
		BaseDomain:       "Prod.Example.COM.",
		SortOrder:        10,
		IsDefault:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !prod.IsDefault || prod.Revision != 1 || prod.BaseDomain != "prod.example.com" || prod.ClusterNodeName != "集群A" || prod.ResourceDefault.CPUMillis != 250 || prod.ResourceLimits.MemoryMiB != 2048 {
		t.Fatalf("unexpected prod view = %#v", prod)
	}

	// Duplicate slug conflicts.
	if _, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "prod", Name: "重复", ClusterNodeID: nodeA.ID, RegistryID: registry.ID,
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("duplicate slug = %v", err)
	}

	staging, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:                "staging",
		Name:                "预发环境",
		ClusterNodeID:       nodeB.ID,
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
	if staging.IsDefault || staging.BuildNodeID != "" || staging.ClusterNodeName != "集群B" || !staging.AutoRecoveryEnabled {
		t.Fatalf("unexpected staging view = %#v", staging)
	}

	// Any authenticated user (workspace admin or viewer) can list and get environments.
	for _, principal := range []authorization.Principal{env.admin, env.viewer} {
		list, err := env.service.ListEnvironments(ctx, principal)
		if err != nil || len(list) != 2 || list[0].Slug != "prod" || list[1].Slug != "staging" {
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

	// Update environment with CAS check and clearing BuildNodeID.
	updated, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name:                "生产集群-新",
		Description:         "更新说明",
		ClusterNodeID:       nodeB.ID,
		BuildNodeID:         "",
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
	if updated.Revision != 2 || updated.BuildNodeID != "" || updated.ClusterNodeID != nodeB.ID || updated.ClusterNodeName != "集群B" || updated.SortOrder != 5 {
		t.Fatalf("unexpected updated prod = %#v", updated)
	}
	// Stale revision conflicts.
	if _, err := env.service.UpdateEnvironment(ctx, env.root, prod.ID, UpdateEnvironmentInput{
		Name: "过期", ClusterNodeID: nodeB.ID, RegistryID: registry.ID, ExpectedRevision: 1,
	}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale UpdateEnvironment = %v", err)
	}
	// Non-admin update/delete/set_default denied.
	if _, err := env.service.UpdateEnvironment(ctx, env.admin, prod.ID, UpdateEnvironmentInput{
		Name: "越权", ClusterNodeID: nodeB.ID, RegistryID: registry.ID, ExpectedRevision: 2,
	}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin UpdateEnvironment = %v", err)
	}
	if _, err := env.service.SetDefaultEnvironment(ctx, env.admin, staging.ID); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin SetDefaultEnvironment = %v", err)
	}
	if err := env.service.DeleteEnvironment(ctx, env.admin, staging.ID); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin DeleteEnvironment = %v", err)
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
	if err != nil || !switched.IsDefault || switched.Revision != staging.Revision+1 {
		t.Fatalf("SetDefaultEnvironment = %#v, %v", switched, err)
	}
	oldProd, err := env.service.GetEnvironment(ctx, env.root, prod.ID)
	if err != nil || oldProd.IsDefault || oldProd.Revision != updated.Revision+1 {
		t.Fatalf("old default after switch = %#v, %v", oldProd, err)
	}

	if err := env.service.DeleteEnvironment(ctx, env.root, prod.ID); err != nil {
		t.Fatalf("DeleteEnvironment on non-default unreferenced env = %v", err)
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

func TestSavePolicyAutoSyncAndEightTableBackfill(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Before SavePolicy, ResolveEnvironment("") returns synthetic sentinel with found=false.
	synth, found, err := ResolveEnvironment(env.db, "")
	if err != nil || found || synth.ID != "0" || synth.Slug != naming.DefaultEnvironmentSlug || !synth.IsDefault {
		t.Fatalf("pre-policy ResolveEnvironment('') = %#v, found=%v, err=%v", synth, found, err)
	}

	nodeA, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "节点A", WorkerID: "worker-a", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	nodeB, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "节点B", WorkerID: "worker-b", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant"})
	if err != nil {
		t.Fatal(err)
	}

	// Seed one pre-policy row (environment_id = 0) in every one of the 8 backfill tables.
	seedStatements := []struct {
		table string
		sql   string
		args  []any
	}{
		{"runtime_config_revisions", `INSERT INTO runtime_config_revisions (workspace_id, application_id, revision, confirmed, spec) VALUES (201, 301, 1, true, '{}'::jsonb)`, nil},
		{"application_releases", `INSERT INTO application_releases (id, workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source) VALUES (601, 201, 301, 1, 'nginx:alpine', 'linux/amd64', '{}'::jsonb, '[]'::jsonb, 'DEPLOY')`, nil},
		{"application_domain_claims", `INSERT INTO application_domain_claims (domain, workspace_id, application_id, is_default) VALUES ('gateway-k7m2x9.apps.example.com', 201, 301, true)`, nil},
		{"deployment_operations", `INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, active) VALUES (201, 301, 601, 1, 'DEPLOY', 'SUCCEEDED', false)`, nil},
		{"application_runtime_states", `INSERT INTO application_runtime_states (workspace_id, application_id, observed_state) VALUES (201, 301, 'NOT_DEPLOYED')`, nil},
		{"database_backup_policies", `INSERT INTO database_backup_policies (workspace_id, application_id, engine, enabled, cron_expr, retention_count) VALUES (201, 301, 'POSTGRES', false, '0 3 * * *', 7)`, nil},
		{"database_backups", `INSERT INTO database_backups (id, workspace_id, application_id, node_id, trigger_type, engine, state) VALUES (701, 201, 301, ?, 'MANUAL', 'POSTGRES', 'SUCCEEDED')`, []any{nodeA.ID}},
		{"database_restores", `INSERT INTO database_restores (workspace_id, application_id, backup_id, node_id, engine, state) VALUES (201, 301, 701, ?, 'POSTGRES', 'SUCCEEDED')`, []any{nodeA.ID}},
	}
	for _, stmt := range seedStatements {
		if err := env.db.Exec(stmt.sql, stmt.args...).Error; err != nil {
			t.Fatalf("seed %s: %v", stmt.table, err)
		}
	}

	// First SavePolicy creates default prod environment and backfills all 8 tables.
	policy, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildNodeID:         nodeA.ID,
		RuntimeNodeID:       nodeA.ID,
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
	if err != nil || !found || prod.Slug != "prod" || !prod.IsDefault || prod.ClusterNodeID != nodeA.ID || prod.BuildNodeID != nodeA.ID || prod.BaseDomain != "apps.example.com" {
		t.Fatalf("synced prod env = %#v, found=%v, err=%v", prod, found, err)
	}

	for _, tbl := range environmentBackfillTables {
		var zeroCount, attachedCount int64
		if err := env.db.Table(tbl).Where("environment_id = 0").Count(&zeroCount).Error; err != nil {
			t.Fatalf("count zero in %s: %v", tbl, err)
		}
		if err := env.db.Table(tbl).Where("environment_id = ?", prod.ID).Count(&attachedCount).Error; err != nil {
			t.Fatalf("count attached in %s: %v", tbl, err)
		}
		if zeroCount != 0 || attachedCount != 1 {
			t.Fatalf("table %s backfill mismatch: zero=%d attached=%d (expected 0 and 1)", tbl, zeroCount, attachedCount)
		}
	}

	// Subsequent SavePolicy updates the existing default prod row idempotently.
	if _, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildNodeID:         nodeA.ID,
		RuntimeNodeID:       nodeB.ID,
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
	if list[0].ID != prod.ID || list[0].ClusterNodeID != nodeB.ID || list[0].BuildNodeID != nodeA.ID || list[0].BaseDomain != "v2.example.com" || !list[0].AutoRecoveryEnabled || list[0].Revision != 2 {
		t.Fatalf("second SavePolicy did not update default env = %#v", list[0])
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

	nodeProd, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "生产集群", WorkerID: "worker-prod", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	nodeStaging, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "预发集群", WorkerID: "worker-staging", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	nodeBuild, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "独立构建节点", WorkerID: "worker-build", Capacity: 4})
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
		node NodeView
		arch string
	}{
		{nodeProd, "amd64"},
		{nodeStaging, "arm64"},
		{nodeBuild, "amd64"},
	} {
		if err := env.db.Model(&nodeRecord{}).Where("id = ?", item.node.ID).Updates(map[string]any{
			"cluster_node_uid": "uid-" + item.node.WorkerID,
			"os":               "linux",
			"arch":             item.arch,
			"connected_at":     now,
			"last_seen":        now,
			"build_ready":      true,
			"runtime_ready":    true,
			"ingress_ready":    true,
			"metrics_ready":    true,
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

	// SavePolicy creates default prod environment on nodeProd/regProd.
	policy, err := env.service.SavePolicy(ctx, env.root, PolicyInput{
		BuildNodeID:      nodeProd.ID,
		RuntimeNodeID:    nodeProd.ID,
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

	// Create staging (no explicit BuildNodeID -> falls back to ClusterNodeID) and dev (explicit BuildNodeID).
	stagingEnv, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:                "staging",
		Name:                "预发环境",
		ClusterNodeID:       nodeStaging.ID,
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
	devEnv, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:          "dev",
		Name:          "开发环境",
		ClusterNodeID: nodeStaging.ID,
		BuildNodeID:   nodeBuild.ID,
		RegistryID:    regStaging.ID,
		BaseDomain:    "dev.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Default resolution (empty envIDOrSlug) uses prod.
	prodSummary, err := env.service.ResolveRuntime(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || !prodSummary.Ready {
		t.Fatalf("ResolveRuntime default = %#v, %v", prodSummary, err)
	}
	if prodSummary.EnvironmentID != prodEnv.ID || prodSummary.EnvironmentSlug != "prod" || prodSummary.NodeID != nodeProd.ID || prodSummary.Platform != "linux/amd64" || prodSummary.DefaultDomain != "gateway-k7m2x9.apps.example.com" || prodSummary.ImageRepository != "reg-prod.example.com/org/apps/301" {
		t.Fatalf("unexpected prod summary = %#v", prodSummary)
	}

	// Staging runtime & build resolution (by slug and by ID): arm64 nodeStaging, fallback build node.
	stgRuntime, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", "staging", 0)
	if err != nil || !stgRuntime.Ready {
		t.Fatalf("ResolveRuntimeForEnv staging = %#v, %v", stgRuntime, err)
	}
	if stgRuntime.EnvironmentID != stagingEnv.ID || stgRuntime.EnvironmentSlug != "staging" || stgRuntime.NodeID != nodeStaging.ID || stgRuntime.Platform != "linux/arm64" || stgRuntime.DefaultDomain != "gateway-staging-k7m2x9.staging.example.com" || stgRuntime.ImageRepository != "reg-staging.example.com/org-stg/stg-apps/301" || !stgRuntime.AutoRecoveryEnabled {
		t.Fatalf("unexpected staging runtime summary = %#v", stgRuntime)
	}
	stgBuild, err := env.service.ResolveBuildForEnv(ctx, env.viewer, "201", "301", stagingEnv.ID, stagingEnv.Revision)
	if err != nil || !stgBuild.Ready || stgBuild.NodeID != nodeStaging.ID || stgBuild.Platform != "linux/arm64" {
		t.Fatalf("ResolveBuildForEnv staging fallback = %#v, %v", stgBuild, err)
	}

	// Dev uses separate build node (amd64) vs cluster node (arm64).
	devBuild, err := env.service.ResolveBuildForEnv(ctx, env.viewer, "201", "301", devEnv.Slug, 0)
	if err != nil || !devBuild.Ready || devBuild.NodeID != nodeBuild.ID || devBuild.Platform != "linux/amd64" {
		t.Fatalf("ResolveBuildForEnv dev = %#v, %v", devBuild, err)
	}
	devRuntime, err := env.service.ResolveRuntimeForEnv(ctx, env.viewer, "201", "301", devEnv.Slug, 0)
	if err != nil || !devRuntime.Ready || devRuntime.NodeID != nodeStaging.ID || devRuntime.Platform != "linux/arm64" {
		t.Fatalf("ResolveRuntimeForEnv dev = %#v, %v", devRuntime, err)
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

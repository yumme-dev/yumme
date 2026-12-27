package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// envTestConfigs implements the RuntimeConfigs interface directly against
// runtime_config_revisions so multi-environment tests verify per-environment
// config isolation end-to-end against PostgreSQL regardless of concurrent
// runtimeconfig domain changes.
type envTestConfigs struct{}

func (c envTestConfigs) LatestRevisionForSlot(tx *gorm.DB, ws, app, envID, deploymentSlug string) (int64, bool, error) {
	deploy := naming.NormalizeDeploymentSlug(deploymentSlug)
	var row struct {
		Revision  int64 `gorm:"column:revision"`
		Confirmed bool  `gorm:"column:confirmed"`
	}
	err := tx.Table("runtime_config_revisions").
		Select("revision, confirmed").
		Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", ws, app, envID, deploy).
		Order("revision DESC").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	return row.Revision, row.Confirmed, err
}

func (c envTestConfigs) MaterializeForDeploymentSlot(tx *gorm.DB, ws, app, envID, deploymentSlug string, rev int64) (runtimeconfig.Materialized, error) {
	deploy := naming.NormalizeDeploymentSlug(deploymentSlug)
	var row struct {
		Revision  int64  `gorm:"column:revision"`
		Confirmed bool   `gorm:"column:confirmed"`
		Spec      []byte `gorm:"column:spec"`
	}
	err := tx.Table("runtime_config_revisions").
		Select("revision, confirmed, spec").
		Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ? AND revision = ?", ws, app, envID, deploy, rev).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return runtimeconfig.Materialized{}, authorization.ErrNotFound
	}
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	if !row.Confirmed {
		return runtimeconfig.Materialized{}, invalid("首次部署前必须确认运行配置")
	}
	var spec struct {
		Type      string                   `json:"type"`
		Port      int32                    `json:"port"`
		Probe     runtimeconfig.Probe      `json:"probe"`
		Resources runtimeconfig.Resources  `json:"resources"`
		Replicas  int32                    `json:"replicas"`
		Domains   []string                 `json:"domains"`
		Variables []runtimeconfig.Variable `json:"variables"`
	}
	if err := json.Unmarshal(row.Spec, &spec); err != nil {
		return runtimeconfig.Materialized{}, err
	}
	vars := make(map[string]string, len(spec.Variables))
	for _, v := range spec.Variables {
		vars[v.Name] = v.Value
	}
	return runtimeconfig.Materialized{
		View: runtimeconfig.View{
			WorkspaceID:   ws,
			ApplicationID: app,
			Revision:      row.Revision,
			Confirmed:     row.Confirmed,
			Type:          spec.Type,
			Port:          spec.Port,
			Probe:         spec.Probe,
			Resources:     spec.Resources,
			Replicas:      runtimeconfig.EffectiveReplicas(spec.Replicas),
			Domains:       spec.Domains,
			Variables:     spec.Variables,
		},
		Variables: vars,
		Files:     map[string]string{},
	}, nil
}

type multiEnvFixture struct {
	environment
	clusterA  inventory.ClusterView
	clusterB  inventory.ClusterView
	clusterC  inventory.ClusterView // arm64 node for platform-mismatch test
	workerA   WorkerIdentity
	workerB   WorkerIdentity
	workerC   WorkerIdentity
	prodEnvID string
	devEnvID  string
	armEnvID  string
}

func seedEnvConfig(t *testing.T, db *gorm.DB, ws, app, envID string, rev int64, confirmed bool, replicas int32, appEnvVar string) {
	t.Helper()
	spec := map[string]any{
		"type":      runtimeconfig.TypeHTTP,
		"port":      8080,
		"probe":     map[string]any{"path": "/health", "timeoutSeconds": 3, "periodSeconds": 10},
		"resources": map[string]any{"cpuRequestMilli": 100, "cpuLimitMilli": 500, "memoryRequestMiB": 128, "memoryLimitMiB": 512},
		"replicas":  replicas,
		"domains":   []string{},
		"variables": []map[string]any{{"name": "APP_ENV", "value": appEnvVar, "sensitive": false, "configured": true}},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db,
		`INSERT INTO runtime_config_revisions(workspace_id, application_id, environment_id,deployment_id, revision, confirmed, spec, created_by) VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, '101')`,
		ws, app, envID, testkit.DeploymentID(t, db, app, envID, "default"), rev, confirmed, string(raw),
	)
}

func setupMultiEnv(t *testing.T) multiEnvFixture {
	t.Helper()
	e := setup(t)
	ctx := context.Background()
	e.service.configs = envTestConfigs{}

	// Cluster A = existing e.cluster (linux/amd64, worker-one).
	// Cluster B = second amd64 cluster (worker-b) for dev environment.
	nodeB, err := e.inventory.CreateCluster(ctx, e.root, inventory.ClusterInput{Name: "Cluster-B", WorkerID: "worker-b", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE clusters SET cluster_uid='cluster-b-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE,runtime_ready=TRUE,ingress_ready=TRUE,metrics_ready=TRUE WHERE id=?", nodeB.ID)
	mustExec(t, e.db, "INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (602,'b1',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", nodeB.ID, nodeB.WorkerID, strings.Repeat("3", 64))

	// Cluster C = arm64 node (worker-c) for platform mismatch test.
	nodeC, err := e.inventory.CreateCluster(ctx, e.root, inventory.ClusterInput{Name: "Cluster-C-ARM", WorkerID: "worker-c", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE clusters SET cluster_uid='cluster-c-uid',os='linux',arch='arm64',last_seen=NOW(),build_ready=TRUE,runtime_ready=TRUE,ingress_ready=TRUE,metrics_ready=TRUE WHERE id=?", nodeC.ID)
	mustExec(t, e.db, "INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (603,'c1',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", nodeC.ID, nodeC.WorkerID, strings.Repeat("5", 64))

	// Seed environments: prod (default, Cluster A), dev (Cluster B), arm-prod (Cluster C).
	// The default runtime cluster lives in the environment_clusters M:N join;
	// environments.build_cluster_id stays a dedicated optional build cluster.
	mustExec(t, e.db, `DELETE FROM application_deployments`)
	mustExec(t, e.db, `DELETE FROM application_environments`)
	mustExec(t, e.db, `DELETE FROM environments`)
	mustExec(t, e.db, `DELETE FROM environment_clusters`)
	mustExec(t, e.db,
		`INSERT INTO environments(id, slug, name, build_cluster_id, registry_id, repository_prefix, base_domain, resource_default_cpu_millis, resource_default_memory_mib, resource_limit_cpu_millis, resource_limit_memory_mib, auto_recovery_enabled, sort_order, is_default, revision)
		 VALUES
		 (10, 'prod', '生产环境', ?, ?, 'tenant', 'example.com', 100, 128, 2000, 2048, FALSE, 10, TRUE, 1),
		 (20, 'dev', '开发环境', ?, ?, 'tenant', 'dev.example.com', 100, 128, 2000, 2048, FALSE, 20, FALSE, 1),
		 (30, 'arm-prod', 'ARM生产', ?, ?, 'tenant', 'arm.example.com', 100, 128, 2000, 2048, FALSE, 30, FALSE, 1)`,
		e.cluster.ID, e.registry.ID,
		e.cluster.ID, e.registry.ID,
		e.cluster.ID, e.registry.ID,
	)
	mustExec(t, e.db,
		`INSERT INTO environment_clusters(environment_id, cluster_id, is_default)
		 VALUES (10, ?, TRUE), (20, ?, TRUE), (30, ?, TRUE)`,
		e.cluster.ID, nodeB.ID, nodeC.ID,
	)

	testkit.SeedDeployments(t, e.db)
	mustExec(t, e.db, `UPDATE application_deployments SET address_suffix = CASE
    WHEN environment_id=20 THEN 'dev111'
    WHEN application_id=302 THEN 'bxk202'
    ELSE 'axk101' END WHERE environment_id IN (10,20)`)
	// Seed isolated confirmed runtime configs for prod (rev 1, replicas 2) and dev (rev 1, replicas 1).
	for _, app := range []string{"301", "302"} {
		seedEnvConfig(t, e.db, "201", app, "10", 1, true, 2, "prod")
		seedEnvConfig(t, e.db, "201", app, "20", 1, true, 1, "dev")
		seedEnvConfig(t, e.db, "201", app, "30", 1, true, 1, "arm-prod")
	}

	return multiEnvFixture{
		environment: e,
		clusterA:    e.cluster,
		clusterB:    nodeB,
		clusterC:    nodeC,
		workerA:     e.worker,
		workerB:     WorkerIdentity{ClusterID: nodeB.ID, WorkerID: nodeB.WorkerID, CertificateSerial: "b1", CertificateSHA256: strings.Repeat("3", 64)},
		workerC:     WorkerIdentity{ClusterID: nodeC.ID, WorkerID: nodeC.WorkerID, CertificateSerial: "c1", CertificateSHA256: strings.Repeat("5", 64)},
		prodEnvID:   "10",
		devEnvID:    "20",
		armEnvID:    "30",
	}
}

func finishMultiEnvHTTP(t *testing.T, svc *Service, worker WorkerIdentity, clusterUID string, r Result, replicas int32, podUID string) {
	t.Helper()
	ctx := context.Background()
	ev := Observation{
		WorkspaceID:       r.Release.WorkspaceID,
		ApplicationID:     r.Release.ApplicationID,
		EnvironmentID:     r.Release.EnvironmentID,
		OperationID:       r.Operation.ID,
		ReleaseID:         r.Release.ID,
		Generation:        r.Operation.Generation,
		Seq:               1,
		ClusterUID:        clusterUID,
		DeploymentUID:     "dep-" + r.Release.EnvironmentSlug + "-" + r.Release.ID,
		PodUID:            podUID,
		Digest:            r.Release.Artifact.Digest,
		CorrectGeneration: true,
		Replicas:          replicas,
		ReadyReplicas:     replicas,
		OldPodsGone:       true,
		ServiceEndpoints:  true,
		Kind:              "OBSERVED",
		CollectedAt:       time.Now().UTC(),
	}
	ack, err := svc.ApplyObservation(ctx, worker, ev)
	if err != nil {
		t.Fatalf("ApplyObservation(%s): %v", r.Release.EnvironmentSlug, err)
	}
	if ack.State != Succeeded {
		t.Fatalf("ApplyObservation(%s) state = %s, want SUCCEEDED", r.Release.EnvironmentSlug, ack.State)
	}
}

func TestMultiEnvSimultaneousDeploymentAndClusterIsolation(t *testing.T) {
	f := setupMultiEnv(t)
	ctx := context.Background()

	// Deploy the SAME application (301) to BOTH dev (Cluster B) and prod (Cluster A) simultaneously.
	devRes, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "dev",
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "deploy-dev-1",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(dev): %v", err)
	}
	prodRes, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "", // empty resolves default env (prod)
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "deploy-prod-1",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(prod): %v", err)
	}

	// Independent generations, active operations, placements, and default domains.
	if devRes.Operation.Generation != 1 || prodRes.Operation.Generation != 1 {
		t.Fatalf("expected independent generation=1 per env, got dev=%d prod=%d", devRes.Operation.Generation, prodRes.Operation.Generation)
	}
	if !devRes.Operation.Active || !prodRes.Operation.Active {
		t.Fatalf("expected both envs active simultaneously: dev=%v prod=%v", devRes.Operation.Active, prodRes.Operation.Active)
	}
	if devRes.Release.EnvironmentID != f.devEnvID || devRes.Release.EnvironmentSlug != "dev" {
		t.Fatalf("dev env metadata mismatch: %+v", devRes.Release)
	}
	if prodRes.Release.EnvironmentID != f.prodEnvID || prodRes.Release.EnvironmentSlug != "prod" {
		t.Fatalf("prod env metadata mismatch: %+v", prodRes.Release)
	}
	if devRes.Release.Placement.ClusterID != f.clusterB.ID || prodRes.Release.Placement.ClusterID != f.clusterA.ID {
		t.Fatalf("multi-cluster placement mismatch: dev=%s (want %s) prod=%s (want %s)", devRes.Release.Placement.ClusterID, f.clusterB.ID, prodRes.Release.Placement.ClusterID, f.clusterA.ID)
	}
	if devRes.Release.Placement.DefaultDomain != "one-dev-dev111.dev.example.com" {
		t.Fatalf("dev default domain = %q, want one-dev-dev111.dev.example.com", devRes.Release.Placement.DefaultDomain)
	}
	if prodRes.Release.Placement.DefaultDomain != "one-axk101.example.com" {
		t.Fatalf("prod default domain = %q, want one-axk101.example.com", prodRes.Release.Placement.DefaultDomain)
	}
	if devRes.Release.Replicas != 1 || prodRes.Release.Replicas != 2 {
		t.Fatalf("per-env replicas mismatch: dev=%d prod=%d", devRes.Release.Replicas, prodRes.Release.Replicas)
	}

	// Cluster B claims ONLY dev (and cannot steal prod).
	devDispatch, err := f.service.ClaimPending(ctx, f.workerB)
	if err != nil {
		t.Fatalf("ClaimPending(Cluster B): %v", err)
	}
	if devDispatch.OperationID != devRes.Operation.ID || devDispatch.EnvironmentID != f.devEnvID || devDispatch.EnvironmentSlug != "dev" || devDispatch.Config.Variables["APP_ENV"] != "dev" {
		t.Fatalf("Cluster B dispatch mismatch: %+v", devDispatch)
	}
	if _, err := f.service.ClaimPending(ctx, f.workerB); !errors.Is(err, ErrNoPending) {
		t.Fatalf("Cluster B should not claim prod: got %v", err)
	}

	// Cluster A claims ONLY prod.
	prodDispatch, err := f.service.ClaimPending(ctx, f.workerA)
	if err != nil {
		t.Fatalf("ClaimPending(Cluster A): %v", err)
	}
	if prodDispatch.OperationID != prodRes.Operation.ID || prodDispatch.EnvironmentID != f.prodEnvID || prodDispatch.EnvironmentSlug != "prod" || prodDispatch.Config.Variables["APP_ENV"] != "prod" {
		t.Fatalf("Cluster A dispatch mismatch: %+v", prodDispatch)
	}
	if _, err := f.service.ClaimPending(ctx, f.workerA); !errors.Is(err, ErrNoPending) {
		t.Fatalf("Cluster A should have no more pending ops: got %v", err)
	}

	// Complete dev while prod is still PENDING.
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", devRes, 1, "pod-dev-1")
	devStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "dev", "")
	if err != nil || devStatus.ObservedState != "RUNNING" || devStatus.EnvironmentSlug != "dev" || devStatus.ServingReleaseID != devRes.Release.ID {
		t.Fatalf("dev status mismatch: %+v err=%v", devStatus, err)
	}
	prodStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "prod", "")
	if err != nil || prodStatus.ObservedState != "PENDING" || prodStatus.EnvironmentSlug != "prod" || prodStatus.ServingReleaseID != "" {
		t.Fatalf("prod status should still be PENDING: %+v err=%v", prodStatus, err)
	}

	// Complete prod.
	finishMultiEnvHTTP(t, f.service, f.workerA, "node-uid", prodRes, 2, "pod-prod-1")
	prodStatus, err = f.service.GetStatusForSlot(ctx, f.root, "201", "301", "prod", "")
	if err != nil || prodStatus.ObservedState != "RUNNING" || prodStatus.ServingReleaseID != prodRes.Release.ID || prodStatus.ReadyReplicas != 2 {
		t.Fatalf("prod status after finish mismatch: %+v err=%v", prodStatus, err)
	}

	// ListForSlot, ListReleases, ListOperations isolate dev vs prod.
	devList, err := f.service.ListForSlot(ctx, f.root, "201", "301", "dev", "", 10, "")
	if err != nil || len(devList.Items) != 1 || devList.Items[0].Release.ID != devRes.Release.ID {
		t.Fatalf("ListForSlot(dev) mismatch: %+v err=%v", devList, err)
	}
	prodReleases, err := f.service.ListReleases(ctx, f.root, "201", "301", "prod", 10, "")
	if err != nil || len(prodReleases.Items) != 1 || prodReleases.Items[0].ID != prodRes.Release.ID {
		t.Fatalf("ListReleases(prod) mismatch: %+v err=%v", prodReleases, err)
	}
	devOps, err := f.service.ListOperations(ctx, f.root, "201", "301", "dev", 10, "")
	if err != nil || len(devOps.Items) != 1 || devOps.Items[0].ID != devRes.Operation.ID {
		t.Fatalf("ListOperations(dev) mismatch: %+v err=%v", devOps, err)
	}

	// On-demand runtime log targets, metrics, and events stay strictly isolated per environment.
	now := dbNow(t, f.environment)
	devTarget, err := f.service.ResolveRuntimeLogTarget(ctx, f.root, "201", "301", "dev", "")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(dev): %v", err)
	}
	if devTarget.NotDeployed || devTarget.ClusterID != f.workerB.ClusterID || devTarget.EnvironmentID != f.devEnvID || devTarget.EnvironmentSlug != "dev" || devTarget.Namespace != "dev-space" || devTarget.WorkloadName != "one-default" {
		t.Fatalf("dev runtime log target mismatch: %+v", devTarget)
	}
	prodTarget, err := f.service.ResolveRuntimeLogTarget(ctx, f.root, "201", "301", "prod", "")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(prod): %v", err)
	}
	if prodTarget.NotDeployed || prodTarget.ClusterID != f.workerA.ClusterID || prodTarget.EnvironmentID != f.prodEnvID || prodTarget.EnvironmentSlug != "prod" || prodTarget.Namespace != "prod-space" || prodTarget.WorkloadName != "one-default" {
		t.Fatalf("prod runtime log target mismatch: %+v", prodTarget)
	}
	if _, err := f.service.ResolveRuntimeLogTarget(ctx, f.root, "201", "301", "missing-env", ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown env runtime log target = %v, want ErrNotFound", err)
	}

	if _, err := f.service.ApplyRuntimeMetric(ctx, f.workerB, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: f.devEnvID, ReleaseID: devRes.Release.ID,
		Generation: 1, PodUID: "pod-dev-1", CPUNanoCores: 111, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("ApplyRuntimeMetric(dev): %v", err)
	}
	if _, err := f.service.ApplyRuntimeMetric(ctx, f.workerA, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: f.prodEnvID, ReleaseID: prodRes.Release.ID,
		Generation: 1, PodUID: "pod-prod-1", CPUNanoCores: 999, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 8192, CollectedAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("ApplyRuntimeMetric(prod): %v", err)
	}
	devMetrics, err := f.service.ListRuntimeMetricsForSlot(ctx, f.root, "201", "301", "dev", "", time.Time{}, time.Time{})
	if err != nil || len(devMetrics) != 1 || devMetrics[0].CPUNanoCores != 111 {
		t.Fatalf("ListRuntimeMetricsForSlot(dev) mismatch: %+v err=%v", devMetrics, err)
	}
	prodMetrics, err := f.service.ListRuntimeMetricsForSlot(ctx, f.root, "201", "301", "prod", "", time.Time{}, time.Time{})
	if err != nil || len(prodMetrics) != 1 || prodMetrics[0].CPUNanoCores != 999 {
		t.Fatalf("ListRuntimeMetricsForSlot(prod) mismatch: %+v err=%v", prodMetrics, err)
	}

	devEvents, err := f.service.ListRuntimeEventsForSlot(ctx, f.root, "201", "301", "dev", "", "", 10)
	if err != nil || len(devEvents) != 1 || devEvents[0].RefID != devRes.Operation.ID {
		t.Fatalf("ListRuntimeEventsForSlot(dev) mismatch: %+v err=%v", devEvents, err)
	}
	prodEvents, err := f.service.ListRuntimeEventsForSlot(ctx, f.root, "201", "301", "prod", "", "", 10)
	if err != nil || len(prodEvents) != 1 || prodEvents[0].RefID != prodRes.Operation.ID {
		t.Fatalf("ListRuntimeEventsForSlot(prod) mismatch: %+v err=%v", prodEvents, err)
	}
}

func TestPromoteDeploymentBuildDirectImageAndGuards(t *testing.T) {
	f := setupMultiEnv(t)
	ctx := context.Background()

	// 1. Reject promote when source environment has no running release yet.
	if _, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "prod",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "promote-no-serving",
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("promote without serving release = %v, want ErrInvalid", err)
	}

	// 2. Deploy build artifact to dev (Cluster B) and bring it to RUNNING.
	devRes, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "dev",
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "dev-build-1",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(dev): %v", err)
	}
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", devRes, 1, "pod-dev-build")

	// 3. Reject same-environment promote (by slug or ID).
	if _, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    f.devEnvID,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: 1, ServingReleaseID: devRes.Release.ID, ConfigRevision: 1},
		IdempotencyKey:         "promote-same-env",
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("same-env promote = %v, want ErrInvalid", err)
	}

	// 4. Reject platform mismatch (linux/amd64 dev -> linux/arm64 arm-prod) fail-closed.
	if _, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "arm-prod",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "promote-arm-mismatch",
	}); !errors.Is(err, ErrArtifactInvalid) {
		t.Fatalf("platform mismatch promote = %v, want ErrArtifactInvalid", err)
	}

	// 5. Viewer (lacking deployment:write) is rejected by application authorization.
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}
	if _, err := f.service.PromoteDeployment(ctx, viewer, "201", "301", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "prod",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "promote-viewer",
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer promote = %v, want ErrNotFound", err)
	}

	// 6. One-Click Promote from dev -> prod (auto-picks dev serving_release_id & prod latest confirmed config).
	promoteIn := PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "prod",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "promote-dev-to-prod-1",
	}
	promoted, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", promoteIn)
	if err != nil {
		t.Fatalf("PromoteDeployment(dev->prod): %v", err)
	}
	if promoted.Replayed {
		t.Fatalf("first promote should not be marked Replayed")
	}
	if promoted.Release.Source != Promote {
		t.Fatalf("promoted release source = %q, want %q", promoted.Release.Source, Promote)
	}
	if promoted.Release.EnvironmentID != f.prodEnvID || promoted.Release.EnvironmentSlug != "prod" {
		t.Fatalf("promoted release env mismatch: %+v", promoted.Release)
	}
	if promoted.Operation.Action != Deploy || promoted.Operation.EnvironmentID != f.prodEnvID || promoted.Operation.EnvironmentSlug != "prod" {
		t.Fatalf("promoted op mismatch: %+v", promoted.Operation)
	}
	// Exact immutable repository@digest copied from dev without rebuild.
	if promoted.Release.Artifact.ID != devRes.Release.Artifact.ID ||
		promoted.Release.Artifact.RegistryID != devRes.Release.Artifact.RegistryID ||
		promoted.Release.Artifact.Repository != devRes.Release.Artifact.Repository ||
		promoted.Release.Artifact.Digest != devRes.Release.Artifact.Digest ||
		promoted.Release.Artifact.Platform != devRes.Release.Artifact.Platform {
		t.Fatalf("promoted artifact mismatch: got %+v want %+v", promoted.Release.Artifact, devRes.Release.Artifact)
	}
	// Target env (prod) placement, domain, and replicas applied.
	if promoted.Release.Placement.ClusterID != f.clusterA.ID || promoted.Release.Placement.DefaultDomain != "one-axk101.example.com" || promoted.Release.Replicas != 2 {
		t.Fatalf("promoted placement/replicas mismatch: %+v", promoted.Release)
	}

	// Audit record `deployment.promote` carries expected metadata.
	var auditRow model.AuditEvent
	if err := f.db.Where("action = ? AND object_id = ?", "deployment.promote", promoted.Operation.ID).First(&auditRow).Error; err != nil {
		t.Fatalf("expected deployment.promote audit event: %v", err)
	}
	meta := auditRow.Metadata
	if meta["source_environment_id"] != f.devEnvID || meta["target_environment_id"] != f.prodEnvID ||
		meta["source_release_id"] != devRes.Release.ID || meta["target_release_id"] != promoted.Release.ID {
		t.Fatalf("audit metadata mismatch: %+v", meta)
	}

	// Idempotent replay returns same release & operation with Replayed=true.
	replayed, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", promoteIn)
	if err != nil {
		t.Fatalf("PromoteDeployment replay: %v", err)
	}
	if !replayed.Replayed || replayed.Release.ID != promoted.Release.ID || replayed.Operation.ID != promoted.Operation.ID {
		t.Fatalf("promote replay mismatch: got %+v want release=%s op=%s", replayed, promoted.Release.ID, promoted.Operation.ID)
	}

	// Cluster A claims promoted deployment with prod runtime config (APP_ENV=prod).
	dispatch, err := f.service.ClaimPending(ctx, f.workerA)
	if err != nil {
		t.Fatalf("ClaimPending(Cluster A promoted): %v", err)
	}
	if dispatch.ReleaseID != promoted.Release.ID || dispatch.EnvironmentSlug != "prod" || dispatch.Config.Variables["APP_ENV"] != "prod" || dispatch.Artifact.Digest != devRes.Release.Artifact.Digest {
		t.Fatalf("promoted dispatch mismatch: %+v", dispatch)
	}

	// 7. Direct-image promote (dev -> prod on app 302) copies image_ref verbatim.
	directDev, err := f.service.CreateDeployment(ctx, f.root, "201", "302", CreateInput{
		EnvironmentID:          "dev",
		ImageRef:               "nginx:1.27-alpine",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "direct-dev-1",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(direct dev): %v", err)
	}
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", directDev, 1, "pod-direct-dev")

	directPromoted, err := f.service.PromoteDeployment(ctx, f.root, "201", "302", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "prod",
		SourceReleaseID:        directDev.Release.ID,
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "promote-direct-1",
	})
	if err != nil {
		t.Fatalf("PromoteDeployment(direct dev->prod): %v", err)
	}
	if directPromoted.Release.Source != Promote || directPromoted.Release.Artifact.ImageRef != "nginx:1.27-alpine" || directPromoted.Release.Artifact.ID != "" {
		t.Fatalf("direct-image promoted release mismatch: %+v", directPromoted.Release)
	}
	if directPromoted.Release.Placement.ClusterID != f.clusterA.ID || directPromoted.Release.Placement.DefaultDomain != "two-bxk202.example.com" {
		t.Fatalf("direct-image promoted placement mismatch: %+v", directPromoted.Release.Placement)
	}
}

func TestDeploymentFreezesAndPromotesGitArtifactProvenance(t *testing.T) {
	f := setupMultiEnv(t)
	ctx := context.Background()
	const commit = "3e1e042abcdef1234567890abcdef1234567890a"
	const wantTag = "feature-login-3e1e042-b301"

	mustExec(t, f.db, `UPDATE builds SET git_branch='feature/login', git_commit_sha=? WHERE id='301'`, commit)

	preview, err := f.service.Preview(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "dev",
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
	}, "")
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.Artifact.Tag != wantTag || preview.Artifact.GitBranch != "feature/login" || preview.Artifact.GitCommitSHA != commit {
		t.Fatalf("preview artifact provenance mismatch: %+v", preview.Artifact)
	}

	devRes, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "dev",
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "prov-dev-1",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(dev): %v", err)
	}
	if devRes.Release.Artifact.Tag != wantTag || devRes.Release.Artifact.GitBranch != "feature/login" || devRes.Release.Artifact.GitCommitSHA != commit {
		t.Fatalf("dev release artifact provenance mismatch: %+v", devRes.Release.Artifact)
	}
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", devRes, 1, "pod-prov-dev")

	promoted, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "dev",
		TargetEnvironmentID:    "prod",
		SourceReleaseID:        devRes.Release.ID,
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         "prov-promote-1",
	})
	if err != nil {
		t.Fatalf("PromoteDeployment: %v", err)
	}
	if promoted.Release.Artifact.Tag != wantTag || promoted.Release.Artifact.GitBranch != "feature/login" || promoted.Release.Artifact.GitCommitSHA != commit {
		t.Fatalf("promoted release artifact provenance mismatch: %+v", promoted.Release.Artifact)
	}

	// Rollback preserves the frozen tag and Git provenance on the new release.
	devV2, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{
		EnvironmentID:          "dev",
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: devRes.Operation.Generation, ServingReleaseID: devRes.Release.ID, ConfigRevision: 1},
		IdempotencyKey:         "prov-dev-2",
	})
	if err != nil {
		t.Fatalf("CreateDeployment(dev v2): %v", err)
	}
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", devV2, 1, "pod-prov-dev-2")

	rolled, err := f.service.Rollback(ctx, f.root, "201", "301", RollbackInput{
		EnvironmentID:          "dev",
		TargetReleaseID:        devRes.Release.ID,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: devV2.Operation.Generation, ServingReleaseID: devV2.Release.ID, ConfigRevision: 1},
		IdempotencyKey:         "prov-rollback-1",
	})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rolled.Release.Artifact.Tag != wantTag || rolled.Release.Artifact.GitBranch != "feature/login" || rolled.Release.Artifact.GitCommitSHA != commit {
		t.Fatalf("rollback release artifact provenance mismatch: %+v", rolled.Release.Artifact)
	}
}

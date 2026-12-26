package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// multiDeployFixture builds on the multi-environment base (prod on Cluster A,
// dev/arm on Clusters B/C) and seeds two application_deployments rows for app
// 301 in prod: the built-in "default" slot bound to Cluster A with the
// app-level suffix and a "worker" slot bound to Cluster B with its own suffix.
// Cluster B is additionally associated to the prod environment (non-default)
// so the fail-closed environment_clusters verification accepts the worker
// slot's immutable binding.
type multiDeployFixture struct {
	multiEnvFixture
	workerSlotConfigRevision int64
}

func seedSlotConfig(t *testing.T, db *gorm.DB, ws, app, envID, deploy string, rev int64, confirmed bool, replicas int32, envVar string) {
	t.Helper()
	spec := map[string]any{
		"type":      runtimeconfig.TypeHTTP,
		"port":      8080,
		"probe":     map[string]any{"path": "/health", "timeoutSeconds": 3, "periodSeconds": 10},
		"resources": map[string]any{"cpuRequestMilli": 100, "cpuLimitMilli": 500, "memoryRequestMiB": 128, "memoryLimitMiB": 512},
		"replicas":  replicas,
		"domains":   []string{},
		"variables": []map[string]any{{"name": "APP_ENV", "value": envVar, "sensitive": false, "configured": true}},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %T %v", err, err)
	}
	if err := db.Exec(`INSERT INTO runtime_config_revisions(workspace_id, application_id, environment_id, deployment_name,deployment_id, revision, confirmed, spec, created_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb, '101')`, ws, app, envID, deploy, testkit.DeploymentID(t, db, app, envID, deploy), rev, confirmed, raw).Error; err != nil {
		t.Fatalf("seed runtime_config_revisions(%s): %T %v", deploy, err, err)
	}
}

func setupMultiDeploy(t *testing.T) multiDeployFixture {
	t.Helper()
	f := multiDeployFixture{multiEnvFixture: setupMultiEnv(t)}
	// Prod environment (id 10) binds BOTH clusters: A stays the default
	// runtime cluster, B hosts the worker slot's immutable binding.
	mustExec(t, f.db,
		`INSERT INTO environment_clusters(environment_id, cluster_id, is_default) VALUES (10, ?, FALSE)`, f.clusterB.ID)
	// Immutable (environment_id, cluster_id) deployment bindings for app 301 in prod.
	mustExec(t, f.db,
		`INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status)
		 VALUES ('201', '301', 10, ?, 'worker', 'Worker 部署', 'wkr001', 'ACTIVE')`,
		f.clusterB.ID)
	// Independent confirmed runtime config for the worker slot (rev 1).
	seedSlotConfig(t, f.db, "201", "301", "10", "worker", 1, true, 1, "worker")
	return f
}

func deploySlot(t *testing.T, f multiDeployFixture, deploy, key string) Result {
	t.Helper()
	r, err := f.service.CreateDeployment(context.Background(), f.root, "201", "301", CreateInput{
		EnvironmentID:          "10",
		DeploymentName:         deploy,
		ArtifactID:             "301",
		RuntimeConfigRevision:  1,
		ExpectedPolicyRevision: 1,
		Expected:               Expected{ConfigRevision: 1},
		IdempotencyKey:         key,
	})
	if err != nil {
		t.Fatalf("CreateDeployment(%s): %T %v", deploy, err, err)
	}
	return r
}

func stopSlot(t *testing.T, f multiDeployFixture, deploy, key string) Result {
	t.Helper()
	ctx := context.Background()
	status, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", deploy)
	if err != nil {
		t.Fatalf("GetStatusForSlot(%s): %v", deploy, err)
	}
	stopped, err := f.service.Stop(ctx, f.root, "201", "301", ChangeInput{
		EnvironmentID:  "10",
		DeploymentName: deploy,
		Expected:       Expected{Generation: status.Generation, ServingReleaseID: status.ServingReleaseID, ConfigRevision: 1},
		IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("Stop(%s): %v", deploy, err)
	}
	return stopped
}

func stoppedObservation(f multiDeployFixture, r Result, clusterUID string) Observation {
	return Observation{
		WorkspaceID:       r.Release.WorkspaceID,
		ApplicationID:     r.Release.ApplicationID,
		EnvironmentID:     r.Release.EnvironmentID,
		DeploymentName:    r.Release.DeploymentName,
		OperationID:       r.Operation.ID,
		ReleaseID:         r.Release.ID,
		Generation:        r.Operation.Generation,
		Seq:               1,
		ClusterUID:        clusterUID,
		DeploymentUID:     "dep-" + r.Release.DeploymentName,
		PodUID:            "pod-" + r.Release.DeploymentName,
		Digest:            r.Release.Artifact.Digest,
		CorrectGeneration: true,
		Replicas:          0,
		ReadyReplicas:     0,
		OldPodsGone:       true,
		Kind:              "STOPPED",
		CollectedAt:       time.Now().UTC(),
	}
}

// TestMultiDeploymentSlotsBindIndependentClustersAndState proves two
// deployments of one app in one environment run simultaneously with distinct
// immutable clusters, generations, states, default domains (no deployment slug
// in the public domain), releases, and slot-tagged dispatches — and that a
// shared idempotency key does not collide across slots.
func TestMultiDeploymentSlotsBindIndependentClustersAndState(t *testing.T) {
	f := setupMultiDeploy(t)
	ctx := context.Background()

	// The SAME idempotency key on both slots must not collide (slot-scoped
	// idempotency actions).
	defRes := deploySlot(t, f, "default", "deploy-slot")
	wkrRes := deploySlot(t, f, "worker", "deploy-slot")

	if defRes.Release.DeploymentName != "default" || wkrRes.Release.DeploymentName != "worker" {
		t.Fatalf("release deployment names mismatch: %q / %q", defRes.Release.DeploymentName, wkrRes.Release.DeploymentName)
	}
	if defRes.Operation.DeploymentName != "default" || wkrRes.Operation.DeploymentName != "worker" {
		t.Fatalf("operation deployment names mismatch: %q / %q", defRes.Operation.DeploymentName, wkrRes.Operation.DeploymentName)
	}
	if defRes.Operation.Generation != 1 || wkrRes.Operation.Generation != 1 {
		t.Fatalf("expected independent generation=1 per slot, got default=%d worker=%d", defRes.Operation.Generation, wkrRes.Operation.Generation)
	}
	if !defRes.Operation.Active || !wkrRes.Operation.Active {
		t.Fatalf("expected both slots active simultaneously")
	}
	// Immutable cluster bindings: default -> Cluster A, worker -> Cluster B.
	if defRes.Release.Placement.ClusterID != f.clusterA.ID || wkrRes.Release.Placement.ClusterID != f.clusterB.ID {
		t.Fatalf("slot cluster binding mismatch: default=%s worker=%s", defRes.Release.Placement.ClusterID, wkrRes.Release.Placement.ClusterID)
	}
	// Default domains carry the slot's own address suffix and NEVER the slug.
	if defRes.Release.Placement.DefaultDomain != "one-axk101.example.com" {
		t.Fatalf("default slot domain = %q", defRes.Release.Placement.DefaultDomain)
	}
	if wkrRes.Release.Placement.DefaultDomain != "one-wkr001.example.com" {
		t.Fatalf("worker slot domain = %q", wkrRes.Release.Placement.DefaultDomain)
	}
	if strings.Contains(defRes.Release.Placement.DefaultDomain, "default") || strings.Contains(wkrRes.Release.Placement.DefaultDomain, "worker") {
		t.Fatal("deployment slug leaked into the public default domain")
	}

	// Independent runtime state rows exist for both slots right away.
	defStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "default")
	if err != nil || defStatus.DeploymentName != "default" || defStatus.Generation != 1 || defStatus.ObservedState != "PENDING" {
		t.Fatalf("default status mismatch: %+v err=%v", defStatus, err)
	}
	wkrStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "worker")
	if err != nil || wkrStatus.DeploymentName != "worker" || wkrStatus.Generation != 1 || wkrStatus.ObservedState != "PENDING" {
		t.Fatalf("worker status mismatch: %+v err=%v", wkrStatus, err)
	}
	if defStatus.ActiveOperationID != defRes.Operation.ID || wkrStatus.ActiveOperationID != wkrRes.Operation.ID {
		t.Fatalf("slot status active ops mismatch: %q / %q", defStatus.ActiveOperationID, wkrStatus.ActiveOperationID)
	}

	// Cluster A claims ONLY the default slot; the dispatch carries the slot
	// name and the slot's immutable cluster identity.
	defDispatch, err := f.service.ClaimPending(ctx, f.workerA)
	if err != nil {
		t.Fatalf("ClaimPending(default slot): %v", err)
	}
	if defDispatch.DeploymentName != "default" || defDispatch.OperationID != defRes.Operation.ID || defDispatch.Placement.ClusterID != f.clusterA.ID || defDispatch.Config.Variables["APP_ENV"] != "prod" {
		t.Fatalf("default dispatch mismatch: %+v", defDispatch)
	}
	// Cluster A has no more pending work: the worker slot is bound to Cluster B.
	if _, err := f.service.ClaimPending(ctx, f.workerA); !errors.Is(err, ErrNoPending) {
		t.Fatalf("Cluster A must not claim the worker slot: %v", err)
	}
	wkrDispatch, err := f.service.ClaimPending(ctx, f.workerB)
	if err != nil {
		t.Fatalf("ClaimPending(worker slot): %v", err)
	}
	if wkrDispatch.DeploymentName != "worker" || wkrDispatch.OperationID != wkrRes.Operation.ID || wkrDispatch.Placement.ClusterID != f.clusterB.ID || wkrDispatch.Config.Variables["APP_ENV"] != "worker" {
		t.Fatalf("worker dispatch mismatch: %+v", wkrDispatch)
	}

	// Complete both slots; independent serving states and domains are visible.
	finishMultiEnvHTTP(t, f.service, f.workerA, "node-uid", defRes, 2, "pod-def")
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", wkrRes, 1, "pod-wkr")
	defStatus, err = f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "default")
	if err != nil || defStatus.ObservedState != "RUNNING" || defStatus.ServingReleaseID != defRes.Release.ID || defStatus.ReadyReplicas != 2 {
		t.Fatalf("default status after finish mismatch: %+v err=%v", defStatus, err)
	}
	wkrStatus, err = f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "worker")
	if err != nil || wkrStatus.ObservedState != "RUNNING" || wkrStatus.ServingReleaseID != wkrRes.Release.ID || wkrStatus.ReadyReplicas != 1 {
		t.Fatalf("worker status after finish mismatch: %+v err=%v", wkrStatus, err)
	}
	defAll, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", naming.DefaultDeploymentSlug)
	if err != nil || defAll.ServingReleaseID != defRes.Release.ID {
		t.Fatalf("blank slug must resolve the default slot: %+v err=%v", defAll, err)
	}

	// History listing is strictly slot-scoped.
	defList, err := f.service.ListForSlot(ctx, f.root, "201", "301", "10", "default", 10, "")
	if err != nil || len(defList.Items) != 1 || defList.Items[0].Operation.ID != defRes.Operation.ID || defList.Items[0].Release.ID != defRes.Release.ID {
		t.Fatalf("ListForSlot(default) mismatch: %+v err=%v", defList, err)
	}
	wkrList, err := f.service.ListForSlot(ctx, f.root, "201", "301", "10", "worker", 10, "")
	if err != nil || len(wkrList.Items) != 1 || wkrList.Items[0].Operation.ID != wkrRes.Operation.ID {
		t.Fatalf("ListForSlot(worker) mismatch: %+v err=%v", wkrList, err)
	}
	wkrReleases, err := f.service.ListReleasesForSlot(ctx, f.root, "201", "301", "10", "worker", 10, "")
	if err != nil || len(wkrReleases.Items) != 1 || wkrReleases.Items[0].ID != wkrRes.Release.ID || wkrReleases.Items[0].DeploymentName != "worker" {
		t.Fatalf("ListReleasesForSlot(worker) mismatch: %+v err=%v", wkrReleases, err)
	}
	wkrOps, err := f.service.ListOperationsForSlot(ctx, f.root, "201", "301", "10", "worker", 10, "")
	if err != nil || len(wkrOps.Items) != 1 || wkrOps.Items[0].ID != wkrRes.Operation.ID || wkrOps.Items[0].DeploymentName != "worker" {
		t.Fatalf("ListOperationsForSlot(worker) mismatch: %+v err=%v", wkrOps, err)
	}

	// The frozen state rows carry each slot's own cluster.
	var defState, wkrState stateRecord
	if err := f.db.Where("application_id = ? AND environment_id = ? AND deployment_name = ?", "301", "10", "default").Take(&defState).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Where("application_id = ? AND environment_id = ? AND deployment_name = ?", "301", "10", "worker").Take(&wkrState).Error; err != nil {
		t.Fatal(err)
	}
	if text(defState.ClusterID) != f.clusterA.ID || text(wkrState.ClusterID) != f.clusterB.ID {
		t.Fatalf("frozen state clusters mismatch: default=%s worker=%s", text(defState.ClusterID), text(wkrState.ClusterID))
	}

	// Unknown slots are rejected with ErrNotFound, deleting slots with invalid.
	if _, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{EnvironmentID: "10", DeploymentName: "ghost", ArtifactID: "301", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "ghost"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown slot deploy = %v, want ErrNotFound", err)
	}
	mustExec(t, f.db, `UPDATE application_deployments SET status='DELETING' WHERE application_id='301' AND environment_id=10 AND slug='worker'`)
	if _, err := f.service.CreateDeployment(ctx, f.root, "201", "301", CreateInput{EnvironmentID: "10", DeploymentName: "worker", ArtifactID: "301", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "deleting"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("deleting slot deploy = %v, want ErrInvalid", err)
	}
	if _, err := f.service.Stop(ctx, f.root, "201", "301", ChangeInput{EnvironmentID: "10", DeploymentName: "worker", Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "stop-deleting"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("deleting slot stop = %v, want ErrInvalid", err)
	}
}

// TestStoppedForArchiveRequiresAllSlotsStopped proves stopping one slot leaves
// the other untouched and the whole-app archive gate stays closed until every
// deployment of every environment is stopped.
func TestStoppedForArchiveRequiresAllSlotsStopped(t *testing.T) {
	f := setupMultiDeploy(t)
	ctx := context.Background()

	defRes := deploySlot(t, f, "default", "deploy-def")
	wkrRes := deploySlot(t, f, "worker", "deploy-wkr")
	finishMultiEnvHTTP(t, f.service, f.workerA, "node-uid", defRes, 2, "pod-def")
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", wkrRes, 1, "pod-wkr")

	if ok, err := f.service.StoppedForArchive(f.db, "201", "301"); err != nil || ok {
		t.Fatalf("archive gate must be closed while slots run: ok=%v err=%v", ok, err)
	}

	// Stop the worker slot only; the default slot keeps serving.
	wkrStopped := stopSlot(t, f, "worker", "stop-wkr")
	if _, err := f.service.ApplyObservation(ctx, f.workerB, stoppedObservation(f, wkrStopped, "cluster-b-uid")); err != nil {
		t.Fatalf("ApplyObservation(STOPPED worker): %v", err)
	}
	wkrStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "worker")
	if err != nil || wkrStatus.ObservedState != Stopped || wkrStatus.DesiredState != DesiredStop {
		t.Fatalf("worker slot should be STOPPED: %+v err=%v", wkrStatus, err)
	}
	defStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "default")
	if err != nil || defStatus.ObservedState != "RUNNING" || defStatus.DesiredState != Run {
		t.Fatalf("default slot must keep RUNNING: %+v err=%v", defStatus, err)
	}
	if ok, err := f.service.StoppedForArchive(f.db, "201", "301"); err != nil || ok {
		t.Fatalf("archive gate must stay closed until default stops too: ok=%v err=%v", ok, err)
	}

	defStopped := stopSlot(t, f, "default", "stop-def")
	if _, err := f.service.ApplyObservation(ctx, f.workerA, stoppedObservation(f, defStopped, "node-uid")); err != nil {
		t.Fatalf("ApplyObservation(STOPPED default): %v", err)
	}
	ok, err := f.service.StoppedForArchive(f.db, "201", "301")
	if err != nil || !ok {
		t.Fatalf("archive gate must open once ALL slots stopped: ok=%v err=%v", ok, err)
	}
}

// TestRuntimeObservationSlotIsolation proves runtime logs, metrics and
// observation events stay strictly isolated between the default and worker
// slots in Victoria, even with identical pod UIDs and collection instants.
func TestRuntimeObservationSlotIsolation(t *testing.T) {
	f := setupMultiDeploy(t)
	ctx := context.Background()

	defRes := deploySlot(t, f, "default", "deploy-def")
	wkrRes := deploySlot(t, f, "worker", "deploy-wkr")
	now := dbNow(t, f.environment)

	// On-demand runtime log targets stay strictly isolated per deployment slot.
	defTarget, err := f.service.ResolveRuntimeLogTarget(ctx, f.root, "201", "301", "10", "default")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(default): %v", err)
	}
	if defTarget.NotDeployed || defTarget.ClusterID != f.workerA.ClusterID || defTarget.DeploymentName != "default" || defTarget.Namespace != "prod-space" || defTarget.WorkloadName != "one-default" {
		t.Fatalf("default runtime log target mismatch: %+v", defTarget)
	}
	wkrTarget, err := f.service.ResolveRuntimeLogTarget(ctx, f.root, "201", "301", "10", "worker")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(worker): %v", err)
	}
	if wkrTarget.NotDeployed || wkrTarget.ClusterID != f.workerB.ClusterID || wkrTarget.DeploymentName != "worker" || wkrTarget.Namespace != "prod-space" || wkrTarget.WorkloadName != "one-worker" {
		t.Fatalf("worker runtime log target mismatch: %+v", wkrTarget)
	}

	// Metrics: identical pod + collection instant across slots stay distinct
	// samples; the per-slot dedup keys never interfere.
	if _, err := f.service.ApplyRuntimeMetric(ctx, f.workerA, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: "10", DeploymentName: "default", ReleaseID: defRes.Release.ID,
		Generation: 1, PodUID: "pod-shared", CPUNanoCores: 111, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("ApplyRuntimeMetric(default): %v", err)
	}
	if _, err := f.service.ApplyRuntimeMetric(ctx, f.workerB, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: "10", DeploymentName: "worker", ReleaseID: wkrRes.Release.ID,
		Generation: 1, PodUID: "pod-shared", CPUNanoCores: 999, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 8192, CollectedAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("ApplyRuntimeMetric(worker): %v", err)
	}
	defMetrics, err := f.service.ListRuntimeMetricsForSlot(ctx, f.root, "201", "301", "10", "default", time.Time{}, time.Time{})
	if err != nil || len(defMetrics) != 1 || defMetrics[0].CPUNanoCores != 111 || defMetrics[0].DeploymentName != "default" {
		t.Fatalf("ListRuntimeMetricsForSlot(default) mismatch: %+v err=%v", defMetrics, err)
	}
	wkrMetrics, err := f.service.ListRuntimeMetricsForSlot(ctx, f.root, "201", "301", "10", "worker", time.Time{}, time.Time{})
	if err != nil || len(wkrMetrics) != 1 || wkrMetrics[0].CPUNanoCores != 999 || wkrMetrics[0].DeploymentName != "worker" {
		t.Fatalf("ListRuntimeMetricsForSlot(worker) mismatch: %+v err=%v", wkrMetrics, err)
	}
	// Same-slot replay with identical facts is a duplicate; drifted facts conflict.
	ack, err := f.service.ApplyRuntimeMetric(ctx, f.workerA, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: "10", DeploymentName: "default", ReleaseID: defRes.Release.ID,
		Generation: 1, PodUID: "pod-shared", CPUNanoCores: 111, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: now.Add(-time.Second),
	})
	if err != nil || !ack.Duplicate {
		t.Fatalf("identical metric replay should be duplicate: ack=%+v err=%v", ack, err)
	}
	if _, err := f.service.ApplyRuntimeMetric(ctx, f.workerA, RuntimeMetricInput{
		WorkspaceID: "201", ApplicationID: "301", EnvironmentID: "10", DeploymentName: "default", ReleaseID: defRes.Release.ID,
		Generation: 1, PodUID: "pod-shared", CPUNanoCores: 222, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: now.Add(-time.Second),
	}); !errors.Is(err, ErrSequence) {
		t.Fatalf("drifted metric replay = %v, want ErrSequence", err)
	}
	// The worker slot's identical instants stay untouched by the default conflicts.
	wkrMetrics, err = f.service.ListRuntimeMetricsForSlot(ctx, f.root, "201", "301", "10", "worker", time.Time{}, time.Time{})
	if err != nil || len(wkrMetrics) != 1 || wkrMetrics[0].CPUNanoCores != 999 {
		t.Fatalf("worker metrics drifted after default replays: %+v err=%v", wkrMetrics, err)
	}

	// Observation events carry the slot tag and list per slot.
	finishMultiEnvHTTP(t, f.service, f.workerA, "node-uid", defRes, 2, "pod-def")
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", wkrRes, 1, "pod-wkr")
	defEvents, err := f.service.ListRuntimeEventsForSlot(ctx, f.root, "201", "301", "10", "default", "", 10)
	if err != nil || len(defEvents) != 1 || defEvents[0].RefID != defRes.Operation.ID || defEvents[0].DeploymentName != "default" {
		t.Fatalf("ListRuntimeEventsForSlot(default) mismatch: %+v err=%v", defEvents, err)
	}
	wkrEvents, err := f.service.ListRuntimeEventsForSlot(ctx, f.root, "201", "301", "10", "worker", "", 10)
	if err != nil || len(wkrEvents) != 1 || wkrEvents[0].RefID != wkrRes.Operation.ID || wkrEvents[0].DeploymentName != "worker" {
		t.Fatalf("ListRuntimeEventsForSlot(worker) mismatch: %+v err=%v", wkrEvents, err)
	}
}

// TestPromoteDeploymentSameEnvironmentCrossSlot proves same-environment
// cross-slot promotion (prod default -> prod canary) copies the immutable
// artifact verbatim onto the canary slot's own immutable cluster and config
// with zero rebuild, and that promoting a slot onto itself is rejected.
func TestPromoteDeploymentSameEnvironmentCrossSlot(t *testing.T) {
	f := setupMultiDeploy(t)
	ctx := context.Background()

	// Canary slot bound to Cluster B with its own suffix and confirmed config.
	mustExec(t, f.db,
		`INSERT INTO application_deployments(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status)
		 VALUES ('201', '301', 10, ?, 'canary', 'Canary 部署', 'cny001', 'ACTIVE')`, f.clusterB.ID)
	seedSlotConfig(t, f.db, "201", "301", "10", "canary", 1, true, 1, "canary")

	defRes := deploySlot(t, f, "default", "deploy-def")
	finishMultiEnvHTTP(t, f.service, f.workerA, "node-uid", defRes, 2, "pod-def")

	// Reject promoting a slot onto itself (same environment, same deployment).
	if _, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "10",
		TargetEnvironmentID:    "10",
		SourceDeploymentName:   "default",
		TargetDeploymentName:   "default",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: 1, ServingReleaseID: defRes.Release.ID, ConfigRevision: 1},
		IdempotencyKey:         "promote-self",
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("same-slot promote = %v, want ErrInvalid", err)
	}
	// Reject promoting into an unknown target slot.
	if _, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "10",
		TargetEnvironmentID:    "10",
		SourceDeploymentName:   "default",
		TargetDeploymentName:   "ghost",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: 0, ServingReleaseID: "", ConfigRevision: 1},
		IdempotencyKey:         "promote-ghost",
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown target slot promote = %v, want ErrNotFound", err)
	}

	// Cross-slot promotion (prod, default) -> (prod, canary). The canary slot
	// was never deployed: its expected state is the fresh (generation 0, no
	// serving) shape.
	promoted, err := f.service.PromoteDeployment(ctx, f.root, "201", "301", PromoteInput{
		SourceEnvironmentID:    "10",
		TargetEnvironmentID:    "10",
		SourceDeploymentName:   "default",
		TargetDeploymentName:   "canary",
		ExpectedPolicyRevision: 1,
		Expected:               Expected{Generation: 0, ServingReleaseID: "", ConfigRevision: 1},
		IdempotencyKey:         "promote-default-to-canary",
	})
	if err != nil {
		t.Fatalf("PromoteDeployment(default->canary): %v", err)
	}
	if promoted.Release.Source != Promote || promoted.Release.DeploymentName != "canary" || promoted.Operation.DeploymentName != "canary" {
		t.Fatalf("promoted release/op mismatch: %+v / %+v", promoted.Release, promoted.Operation)
	}
	// Zero rebuild: artifact facts copied verbatim from the default slot.
	if promoted.Release.Artifact.ID != defRes.Release.Artifact.ID ||
		promoted.Release.Artifact.Repository != defRes.Release.Artifact.Repository ||
		promoted.Release.Artifact.Digest != defRes.Release.Artifact.Digest ||
		promoted.Release.Artifact.Platform != defRes.Release.Artifact.Platform {
		t.Fatalf("promoted artifact must copy verbatim: got %+v want %+v", promoted.Release.Artifact, defRes.Release.Artifact)
	}
	// Canary's immutable cluster binding and own suffix drive placement; the
	// public domain carries the canary suffix, never the slug.
	if promoted.Release.Placement.ClusterID != f.clusterB.ID {
		t.Fatalf("promoted cluster = %s, want canary's immutable clusterB %s", promoted.Release.Placement.ClusterID, f.clusterB.ID)
	}
	if promoted.Release.Placement.DefaultDomain != "one-cny001.example.com" {
		t.Fatalf("promoted domain = %q, want one-cny001.example.com", promoted.Release.Placement.DefaultDomain)
	}
	// Canary's own runtime config drives replicas/variables.
	if promoted.Release.Replicas != 1 {
		t.Fatalf("promoted replicas = %d, want canary config's 1", promoted.Release.Replicas)
	}

	// The promote audit event carries the slot pair.
	var auditRow model.AuditEvent
	if err := f.db.Where("action = ? AND object_id = ?", "deployment.promote", promoted.Operation.ID).First(&auditRow).Error; err != nil {
		t.Fatalf("expected deployment.promote audit event: %v", err)
	}
	if auditRow.Metadata["source_deployment_name"] != "default" || auditRow.Metadata["target_deployment_name"] != "canary" ||
		auditRow.Metadata["source_environment_id"] != "10" || auditRow.Metadata["target_environment_id"] != "10" {
		t.Fatalf("promote audit metadata mismatch: %+v", auditRow.Metadata)
	}

	// Cluster B claims the promoted canary deployment with canary config.
	dispatch, err := f.service.ClaimPending(ctx, f.workerB)
	if err != nil {
		t.Fatalf("ClaimPending(canary): %v", err)
	}
	if dispatch.DeploymentName != "canary" || dispatch.ReleaseID != promoted.Release.ID || dispatch.Placement.ClusterID != f.clusterB.ID || dispatch.Config.Variables["APP_ENV"] != "canary" {
		t.Fatalf("canary dispatch mismatch: %+v", dispatch)
	}

	// The default slot stayed untouched: its state still serves the original release.
	defStatus, err := f.service.GetStatusForSlot(ctx, f.root, "201", "301", "10", "default")
	if err != nil || defStatus.ServingReleaseID != defRes.Release.ID || defStatus.ObservedState != "RUNNING" || defStatus.ActiveOperationID != "" {
		t.Fatalf("default slot disturbed by promote: %+v err=%v", defStatus, err)
	}
}

func TestRecreatedDeploymentStartsNewHistory(t *testing.T) {
	f := setupMultiDeploy(t)
	ctx := context.Background()
	first := deploySlot(t, f, "worker", "same-key")
	finishMultiEnvHTTP(t, f.service, f.workerB, "cluster-b-uid", first, 1, "first-pod")
	id := testkit.DeploymentID(t, f.db, "301", "10", "worker")
	// Remove the live state as cleanup would, retaining historical releases and operations.
	for _, table := range []string{"application_domain_claims", "application_runtime_states", "runtime_config_revisions"} {
		mustExec(t, f.db, "DELETE FROM "+table+" WHERE deployment_id=?", id)
	}
	mustExec(t, f.db, "DELETE FROM application_deployments WHERE id=?", id)
	mustExec(t, f.db, "INSERT INTO application_deployments(workspace_id,application_id,environment_id,cluster_id,slug,name,address_suffix) VALUES (201,301,10,?,'worker','New worker','wkr002')", f.clusterB.ID)
	seedSlotConfig(t, f.db, "201", "301", "10", "worker", 1, true, 1, "new-worker")
	second := deploySlot(t, f, "worker", "same-key")
	if first.Release.ID == second.Release.ID || second.Operation.Generation != 1 {
		t.Fatal("old operation replayed after recreation")
	}
	events, err := f.service.ListRuntimeEventsForSlot(ctx, f.root, "201", "301", "10", "worker", "", 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("events from a previous deployment: %d, %v", len(events), err)
	}
	var n int64
	if err := f.db.Table("deployment_operations").Where("deployment_id=?", id).Count(&n).Error; err != nil || n != 1 {
		t.Fatal("old history lost", err)
	}
}

func TestDeploymentAdmissionResolvesDefaultAndChecksBinding(t *testing.T) {
	f := setupMultiEnv(t)
	in := CreateInput{ArtifactID: "301", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "same-key"}
	deploy := func() (Result, error) {
		return f.service.CreateDeployment(context.Background(), f.root, "201", "301", in)
	}
	first, err := deploy()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, "UPDATE application_environments SET status='DISABLED' WHERE environment_id=20 AND application_id=301")
	in.EnvironmentID = "dev"
	if _, err := deploy(); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("disabled environment: %v", err)
	}
	mustExec(t, f.db, "UPDATE application_environments SET status='ACTIVE' WHERE environment_id=20 AND application_id=301")
	mustExec(t, f.db, "UPDATE environments SET is_default=FALSE WHERE id=10")
	mustExec(t, f.db, "UPDATE environments SET is_default=TRUE WHERE id=20")
	in.EnvironmentID = ""
	second, err := deploy()
	if err != nil {
		t.Fatal(err)
	}
	if first.Operation.ID == second.Operation.ID || second.Release.EnvironmentID != "20" {
		t.Fatal("default switch replayed an operation from another deployment")
	}
}

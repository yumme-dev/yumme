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
	"github.com/yumme-dev/yumme/internal/infra/victoria"
)

func createOn(t *testing.T, e environment, app, key string) Result {
	t.Helper()
	input := createInput(key)
	input.ArtifactID = app
	r, err := e.service.CreateDeployment(context.Background(), e.root, "201", app, input)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func runtimeMetricInput(r Result, app, pod string, collected time.Time) RuntimeMetricInput {
	return RuntimeMetricInput{WorkspaceID: "201", ApplicationID: app, ReleaseID: r.Release.ID, Generation: r.Operation.Generation, PodUID: pod, CPUNanoCores: 1000, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: collected}
}

func dbNow(t *testing.T, e environment) time.Time {
	t.Helper()
	var now time.Time
	if err := e.db.Raw("SELECT NOW()").Scan(&now).Error; err != nil {
		t.Fatal(err)
	}
	return now
}

func memoryMetricStore(t *testing.T, e environment) *victoria.MemoryStore {
	t.Helper()
	store, ok := e.service.metrics.(*victoria.MemoryStore)
	if !ok {
		t.Fatal("expected the in-process victoria memory metric store")
	}
	return store
}

// seedRuntimeMetric writes one sample at the requested collection time
// directly into the victoria store and returns the instant.
func seedRuntimeMetric(t *testing.T, e environment, app, release, pod string, ageSeconds int) time.Time {
	t.Helper()
	collected := time.Now().UTC().Add(-time.Duration(ageSeconds) * time.Second)
	var r releaseRecord
	if err := e.db.Take(&r, "id=?", release).Error; err != nil {
		t.Fatal(err)
	}
	if err := memoryMetricStore(t, e).WriteRuntimeMetric(context.Background(), victoria.RuntimeMetricSample{WorkspaceID: "201", ApplicationID: app, EnvironmentID: r.EnvironmentID, DeploymentID: r.DeploymentID, DeploymentName: r.DeploymentName, ReleaseID: release, Generation: 1, PodUID: pod, CPUNanoCores: 1, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 1, CollectedAt: collected}); err != nil {
		t.Fatal(err)
	}
	return collected
}

func TestResolveRuntimeLogTarget(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}

	// Undeployed app returns NotDeployed cleanly.
	fresh, err := e.service.ResolveRuntimeLogTarget(ctx, e.root, "201", "301", "", "")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(undeployed): %v", err)
	}
	if !fresh.NotDeployed || fresh.ClusterID != "" || fresh.DeploymentName != "default" || fresh.Namespace != "prod-space" || fresh.WorkloadName != "one-default" {
		t.Fatalf("undeployed target mismatch: %+v", fresh)
	}

	// Invalid deployment slug is rejected.
	if _, err := e.service.ResolveRuntimeLogTarget(ctx, e.root, "201", "301", "", "INVALID_SLUG"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("invalid slug = %v, want ErrInvalid", err)
	}

	// Explicit missing environment returns ErrNotFound.
	if _, err := e.service.ResolveRuntimeLogTarget(ctx, e.root, "201", "301", "missing", ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("explicit missing env = %v, want ErrNotFound", err)
	}

	// Deploy app 301 and confirm exact cluster, namespace, and workload resolution.
	create(t, e, "target-deployed")
	deployed, err := e.service.ResolveRuntimeLogTarget(ctx, e.root, "201", "301", "", "")
	if err != nil {
		t.Fatalf("ResolveRuntimeLogTarget(deployed): %v", err)
	}
	if deployed.NotDeployed || deployed.ClusterID != e.cluster.ID || deployed.EnvironmentSlug != "prod" || deployed.DeploymentName != "default" || deployed.Namespace != "prod-space" || deployed.WorkloadName != "one-default" {
		t.Fatalf("deployed target mismatch: %+v", deployed)
	}

	// Authorization checks: member viewer can read app 301 logs, cannot read app 302.
	if got, err := e.service.ResolveRuntimeLogTarget(ctx, viewer, "201", "301", "", ""); err != nil || got.ClusterID != e.cluster.ID {
		t.Fatalf("viewer on app 301 = %+v %v", got, err)
	}
	if got, err := e.service.ResolveRuntimePodTarget(ctx, viewer, "201", "301", "", ""); err != nil || got.ClusterID != e.cluster.ID {
		t.Fatalf("viewer pod target on app 301 = %+v %v", got, err)
	}
	if _, err := e.service.ResolveRuntimePodTarget(ctx, viewer, "201", "302", "", ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer pod target on app 302 = %v, want ErrNotFound", err)
	}
	if _, err := e.service.ResolveRuntimeLogTarget(ctx, viewer, "201", "302", "", ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer on app 302 = %v, want ErrNotFound", err)
	}
	if _, err := e.service.ResolveRuntimeLogTarget(ctx, authorization.Principal{UserID: "ghost", AuthVersion: 1}, "201", "301", "", ""); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("unknown principal = %v, want ErrUnauthenticated", err)
	}

	// No default environment configured + empty envIDOrSlug returns NotDeployed cleanly.
	mustExec(t, e.db, "UPDATE environments SET is_default = FALSE")
	noDefault, err := e.service.ResolveRuntimeLogTarget(ctx, e.root, "201", "301", "", "")
	if err != nil {
		t.Fatalf("no default env error = %v", err)
	}
	if !noDefault.NotDeployed || noDefault.ClusterID != "" || noDefault.DeploymentName != "default" {
		t.Fatalf("no default env target mismatch: %+v", noDefault)
	}
}

func TestApplyRuntimeMetricIdempotencyAndFreshness(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "runtime-metric")
	// 时间一律锚定数据库时钟，避免宿主机偏差影响窗口断言。
	now := dbNow(t, e)
	input := runtimeMetricInput(r, "301", "pod-1", now.Add(-time.Second))
	ack, err := e.service.ApplyRuntimeMetric(ctx, e.worker, input)
	if err != nil || ack.Duplicate || ack.Seq != input.CollectedAt.UnixMilli() {
		t.Fatalf("采样应受理: %+v %v", ack, err)
	}
	dup, err := e.service.ApplyRuntimeMetric(ctx, e.worker, input)
	if err != nil || !dup.Duplicate {
		t.Fatalf("同键同值重放应幂等: %+v %v", dup, err)
	}
	conflict := input
	conflict.CPUNanoCores = 2000
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, conflict); !errors.Is(err, ErrSequence) {
		t.Fatalf("同键不同值应冲突: %v", err)
	}
	future := input
	future.PodUID = "pod-future"
	future.CollectedAt = now.Add(time.Hour)
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, future); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("超前采样应无效: %v", err)
	}
	stale := input
	stale.PodUID = "pod-stale"
	stale.CollectedAt = now.Add(-runtimeMetricRetention - time.Hour)
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, stale); !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("过期采样应拒绝: %v", err)
	}
	staleLabel := input
	staleLabel.PodUID = "pod-label"
	staleLabel.Generation++
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, staleLabel); !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("旧代际采样应拒绝: %v", err)
	}
	// Historical retention is VictoriaMetrics' own policy: every sample inside
	// the queried window is kept.
	keep := input
	keep.PodUID = "pod-keep"
	keep.CollectedAt = now.Add(-2 * time.Second)
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, keep); err != nil {
		t.Fatal(err)
	}
	samples, err := e.service.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: "201", ApplicationID: "301", Limit: victoria.MaxQueryLimit})
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 {
		t.Fatalf("窗口内采样应全部保留: %d", len(samples))
	}
}

func TestListRuntimeMetricsWindowAndAccess(t *testing.T) {
	e := setup(t)
	r := createOn(t, e, "302", "list-metrics")
	m1 := seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-m", 90000)
	m2 := seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-m", 80000)
	m3 := seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-m", 70000)
	ctx := context.Background()
	all, err := e.service.ListRuntimeMetrics(ctx, e.root, "201", "302", time.Time{}, time.Time{})
	if err != nil || len(all) != 3 || !all[0].CollectedAt.Equal(m1) || !all[2].CollectedAt.Equal(m3) {
		t.Fatalf("全量窗口应按采集时间升序: %+v %v", all, err)
	}
	// 窗口 [81k..69k 秒前] 应恰好包含 m_2 (80k) 与 m_3 (70k)，排除 m_1 (90k)。
	dbNowValue := dbNow(t, e)
	since, until := dbNowValue.Add(-81000*time.Second), dbNowValue.Add(-69000*time.Second)
	window, err := e.service.ListRuntimeMetrics(ctx, e.root, "201", "302", since, until)
	if err != nil || len(window) != 2 || !window[0].CollectedAt.Equal(m2) || !window[1].CollectedAt.Equal(m3) {
		t.Fatalf("since/until 窗口错误: %+v %v", window, err)
	}
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}
	if _, err := e.service.ListRuntimeMetrics(ctx, viewer, "201", "302", time.Time{}, time.Time{}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("跨应用应拒绝: %v", err)
	}
	if _, err := e.service.ListRuntimeMetrics(ctx, e.root, "201", "302", until, since); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("窗口倒置应无效: %v", err)
	}
}

func TestResolveRuntimePodRestartTarget(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}
	// A developer (deployment:write) mirrors the full-deployment restart permission.
	if err := e.db.Create(&model.User{ID: "104", Username: "dev", PasswordHash: "hash"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Create(&model.WorkspaceMember{WorkspaceID: "201", UserID: "104", Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "104", Role: "developer"}).Error; err != nil {
		t.Fatal(err)
	}
	developer := authorization.Principal{UserID: "104", AuthVersion: 1}

	// Undeployed app resolves a NotDeployed target cleanly without error.
	fresh, err := e.service.ResolveRuntimePodRestartTarget(ctx, e.root, "201", "301", "", "")
	if err != nil || !fresh.NotDeployed || fresh.ClusterID != "" {
		t.Fatalf("undeployed restart target = %+v %v", fresh, err)
	}

	create(t, e, "pod-restart")
	target, err := e.service.ResolveRuntimePodRestartTarget(ctx, developer, "201", "301", "", "")
	if err != nil {
		t.Fatalf("developer restart target = %v", err)
	}
	if target.NotDeployed || target.ClusterID != e.cluster.ID || target.ClusterName != "节点" || target.WorkloadName != "one-default" || target.DeploymentName != "default" {
		t.Fatalf("restart target mismatch: %+v", target)
	}
	if target.ServingReleaseID == "" && target.DesiredReleaseID == "" || target.RuntimeType == "" {
		t.Fatalf("restart target missing release pointers or runtime type: %+v", target)
	}

	// Viewers lack deployment:write and must be denied.
	if _, err := e.service.ResolveRuntimePodRestartTarget(ctx, viewer, "201", "301", "", ""); err == nil {
		t.Fatal("viewer restart target must be denied")
	}

	// A slot being deleted must refuse pod restarts with a specific message.
	mustExec(t, e.db, `UPDATE application_deployments SET status = 'DELETING' WHERE workspace_id='201' AND application_id='301' AND slug='default'`)
	if _, err := e.service.ResolveRuntimePodRestartTarget(ctx, developer, "201", "301", "", ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("deleting slot restart target = %v, want ErrInvalid", err)
	}
	mustExec(t, e.db, `UPDATE application_deployments SET status = 'ACTIVE' WHERE workspace_id='201' AND application_id='301' AND slug='default'`)
	if _, err := e.service.ResolveRuntimePodRestartTarget(ctx, developer, "201", "301", "", ""); err != nil {
		t.Fatalf("restored slot restart target = %v", err)
	}
}

func TestRecordRuntimePodRestartAudit(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.db.Create(&model.User{ID: "104", Username: "dev-audit", PasswordHash: "hash"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Create(&model.WorkspaceMember{WorkspaceID: "201", UserID: "104", Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "104", Role: "developer"}).Error; err != nil {
		t.Fatal(err)
	}
	developer := authorization.Principal{UserID: "104", AuthVersion: 1}
	create(t, e, "pod-audit")
	target, err := e.service.ResolveRuntimePodRestartTarget(ctx, developer, "201", "301", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.service.RecordRuntimePodRestartAudit(ctx, developer, target, "one-default-0", "pod-uid-0"); err != nil {
		t.Fatalf("RecordRuntimePodRestartAudit = %v", err)
	}
	var row struct {
		ActorID    string
		ObjectType string
		ObjectID   string
		Metadata   string
	}
	if err := e.db.Raw(`SELECT actor_id, object_type, object_id, metadata::text AS metadata FROM audit_events WHERE action = 'application.runtime.pod_restart'`).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.ObjectType != "runtime_pod" || row.ObjectID != "one-default-0" {
		t.Fatalf("audit row mismatch: %+v", row)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(row.Metadata), &meta); err != nil {
		t.Fatalf("unmarshal audit metadata %q: %v", row.Metadata, err)
	}
	for k, want := range map[string]string{
		"pod_name":         "one-default-0",
		"pod_uid":          "pod-uid-0",
		"deployment_name":  "default",
		"environment_slug": "prod",
	} {
		if meta[k] != want {
			t.Fatalf("audit metadata[%q] = %q, want %q (raw=%s)", k, meta[k], want, row.Metadata)
		}
	}
	if row.ActorID != "104" {
		t.Fatalf("audit actor = %q, want 104", row.ActorID)
	}

	// The audit write re-authorizes deployment:write; a viewer cannot record.
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}
	if err := e.service.RecordRuntimePodRestartAudit(ctx, viewer, target, "one-default-0", "pod-uid-0"); err == nil {
		t.Fatal("viewer audit write must be denied")
	}
}

func TestListRuntimeMetricsForPod(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := createOn(t, e, "302", "metrics-pod")
	a1 := seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-a", 60000)
	seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-b", 50000)
	a2 := seedRuntimeMetric(t, e, "302", r.Release.ID, "pod-a", 40000)

	samples, err := e.service.ListRuntimeMetricsForPod(ctx, e.root, "201", "302", "", "", "pod-a", time.Time{}, time.Time{})
	if err != nil || len(samples) != 2 || !samples[0].CollectedAt.Equal(a1) || samples[0].PodUID != "pod-a" || !samples[1].CollectedAt.Equal(a2) {
		t.Fatalf("pod drilldown must filter strictly by podUID: %+v %v", samples, err)
	}
	if _, err := e.service.ListRuntimeMetricsForPod(ctx, e.root, "201", "302", "", "", "pod-b", time.Time{}, time.Time{}); err != nil {
		t.Fatalf("pod-b drilldown = %v", err)
	}
	// The unfiltered slot query still returns every pod's samples.
	all, err := e.service.ListRuntimeMetricsForSlot(ctx, e.root, "201", "302", "", "", time.Time{}, time.Time{})
	if err != nil || len(all) != 3 {
		t.Fatalf("slot query must keep all pods: %d %v", len(all), err)
	}
	// An oversized podUID is rejected before any store query.
	if _, err := e.service.ListRuntimeMetricsForPod(ctx, e.root, "201", "302", "", "", strings.Repeat("u", 129), time.Time{}, time.Time{}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("oversized podUID = %v, want ErrInvalid", err)
	}
}

func TestClaimPendingSynthesizesObservationResume(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "resume-1")
	finishHTTP(t, e, r)
	// 观察新鲜（刚完成发布）时不合成恢复命令。
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("新鲜观察不应合成恢复=%v", err)
	}
	// 观察停更超过阈值（worker 重启丢采集器的实机形态）：合成 RECONCILE，
	// 指向 serving 操作本身，观察从已持久化序号之后续传。
	mustExec(t, e.db, "UPDATE application_runtime_states SET last_observed_at = NOW() - INTERVAL '3 minutes' WHERE workspace_id='201' AND application_id='301'")
	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Action != Reconcile || dispatch.OperationID != r.Operation.ID || dispatch.ReleaseID != r.Release.ID || dispatch.Generation != r.Operation.Generation || dispatch.NextEventSeq != 2 {
		t.Fatalf("恢复命令字段不符: %+v", dispatch)
	}
	if dispatch.Config.View.Revision < 1 || dispatch.SpaceSlug != "space" || dispatch.AppName != "one" || len(dispatch.Config.View.Domains) == 0 || len(dispatch.Config.View.Domains) != len(dispatch.Domains) {
		t.Fatalf("恢复命令配置或入口域名不完整: %+v", dispatch)
	}
	// 退避窗口内不重复合成，恢复完成前（LastObservedAt 刷新）的周期轮询安静。
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("退避窗口不应重复合成=%v", err)
	}
	// 停止意图（DesiredState=STOP）的应用绝不为它合成恢复。
	mustExec(t, e.db, "UPDATE application_runtime_states SET desired_state='STOP' WHERE workspace_id='201' AND application_id='301'")
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("停止意图不应合成恢复=%v", err)
	}
}

func TestApplyRuntimeMetricOptionalIOValidationAndRoundTrip(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "runtime-io-metric")
	now := dbNow(t, e)
	zero := int64(0)
	neg := int64(-1)
	rx := int64(128)
	dw := int64(2048)

	bad := runtimeMetricInput(r, "301", "pod-bad", now.Add(-time.Second))
	bad.NetworkRxBytesPerSec = &neg
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, bad); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("negative IO metric must fail validation: %v", err)
	}

	input := runtimeMetricInput(r, "301", "pod-io", now.Add(-time.Second))
	input.NetworkRxBytesPerSec = &rx
	input.NetworkTxBytesPerSec = &zero
	input.DiskWriteBytesPerSec = &dw
	if _, err := e.service.ApplyRuntimeMetric(ctx, e.worker, input); err != nil {
		t.Fatalf("ApplyRuntimeMetric with IO failed: %v", err)
	}

	samples, err := e.service.ListRuntimeMetrics(ctx, e.root, "201", "301", time.Time{}, time.Time{})
	if err != nil || len(samples) != 1 {
		t.Fatalf("ListRuntimeMetrics len=%d err=%v", len(samples), err)
	}
	got := samples[0]
	if got.NetworkRxBytesPerSec == nil || *got.NetworkRxBytesPerSec != 128 ||
		got.NetworkTxBytesPerSec == nil || *got.NetworkTxBytesPerSec != 0 ||
		got.DiskReadBytesPerSec != nil ||
		got.DiskWriteBytesPerSec == nil || *got.DiskWriteBytesPerSec != 2048 {
		t.Fatalf("IO round trip mismatch: %+v", got)
	}
}

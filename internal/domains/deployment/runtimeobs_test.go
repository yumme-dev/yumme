package deployment

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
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

func runtimeLogInput(r Result, app, pod string, seq int64, content string) RuntimeLogInput {
	return RuntimeLogInput{WorkspaceID: "201", ApplicationID: app, OperationID: r.Operation.ID, ReleaseID: r.Release.ID, Generation: r.Operation.Generation, PodUID: pod, Container: "app", RestartCount: 0, Seq: seq, Content: []byte(content)}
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

// memoryLogStore asserts the service currently uses the in-process victoria
// store: tests inject the facts they need explicitly and never prove a real
// VictoriaLogs/VictoriaMetrics network deployment.
func memoryLogStore(t *testing.T, e environment) *victoria.MemoryStore {
	t.Helper()
	store, ok := e.service.logs.(*victoria.MemoryStore)
	if !ok {
		t.Fatal("expected the in-process victoria memory log store")
	}
	return store
}

func memoryMetricStore(t *testing.T, e environment) *victoria.MemoryStore {
	t.Helper()
	store, ok := e.service.metrics.(*victoria.MemoryStore)
	if !ok {
		t.Fatal("expected the in-process victoria memory metric store")
	}
	return store
}

// storedRuntimeLogCount counts the application's runtime log chunks currently
// held in the victoria store.
func storedRuntimeLogCount(t *testing.T, e environment, app string) int {
	t.Helper()
	entries, err := e.service.logs.QueryRuntimeLogs(context.Background(), victoria.RuntimeLogQuery{WorkspaceID: "201", ApplicationID: app, Limit: victoria.MaxQueryLimit})
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// seedRuntimeLogs writes directly into the victoria store with explicitly
// spaced timestamps so the list pagination order is deterministic.
func seedRuntimeLogs(t *testing.T, e environment, app, pod string, count, size, ageBaseSeconds int) {
	t.Helper()
	base := time.Now().UTC().Add(-time.Duration(ageBaseSeconds) * time.Second)
	entries := make([]victoria.RuntimeLogEntry, 0, count)
	for g := 1; g <= count; g++ {
		entries = append(entries, victoria.RuntimeLogEntry{WorkspaceID: "201", ApplicationID: app, PodUID: pod, Container: "app", RestartCount: 0, Seq: int64(g), Content: strings.Repeat("x", size), Timestamp: base.Add(time.Duration(g) * time.Second)})
	}
	if err := memoryLogStore(t, e).WriteRuntimeLog(context.Background(), entries...); err != nil {
		t.Fatal(err)
	}
}

// seedRuntimeMetric writes one sample at the requested collection time
// directly into the victoria store and returns the instant.
func seedRuntimeMetric(t *testing.T, e environment, app, release, pod string, ageSeconds int) time.Time {
	t.Helper()
	collected := time.Now().UTC().Add(-time.Duration(ageSeconds) * time.Second)
	if err := memoryMetricStore(t, e).WriteRuntimeMetric(context.Background(), victoria.RuntimeMetricSample{WorkspaceID: "201", ApplicationID: app, ReleaseID: release, Generation: 1, PodUID: pod, CPUNanoCores: 1, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 1, CollectedAt: collected}); err != nil {
		t.Fatal(err)
	}
	return collected
}

func TestApplyRuntimeLogIdempotencySequenceAndAccess(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "runtime-log")
	first := runtimeLogInput(r, "301", "pod-1", 1, "first")
	first.PodReleaseID = r.Release.ID
	if ack, err := e.service.ApplyRuntimeLog(ctx, e.worker, first); err != nil || ack.Seq != first.Seq {
		t.Fatalf("首次落库的确认应携带当前块序号：%+v %v", ack, err)
	}
	filtered, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{ReleaseID: r.Release.ID})
	if err != nil || len(filtered.Items) != 1 || filtered.Items[0].ReleaseID != r.Release.ID {
		t.Fatalf("按发布筛选日志：%+v %v", filtered, err)
	}
	if _, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Cursor: filtered.ResumeCursor}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("跨版本筛选使用游标：%v", err)
	}
	ack, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "301", "pod-1", 1, "first"))
	if err != nil || !ack.Duplicate || ack.Seq != 1 {
		t.Fatalf("相同内容重放应幂等: %+v %v", ack, err)
	}
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "301", "pod-1", 1, "changed")); !errors.Is(err, ErrSequence) {
		t.Fatalf("同键不同内容应冲突: %v", err)
	}
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "301", "pod-1", 3, "gap")); !errors.Is(err, ErrSequence) {
		t.Fatalf("断号应拒绝: %v", err)
	}
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "301", "pod-1", 2, "second")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "301", "pod-2", 1, "other-pod")); err != nil {
		t.Fatal(err)
	}
	if count := storedRuntimeLogCount(t, e, "301"); count != 3 {
		t.Fatalf("块数=%d", count)
	}
	// 大小上限与代际标签校验。
	tooBig := runtimeLogInput(r, "301", "pod-1", 3, "")
	tooBig.Content = make([]byte, workerprotocol.RuntimeLogMaxChunkBytes+1)
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, tooBig); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("超大块应无效: %v", err)
	}
	stale := runtimeLogInput(r, "301", "pod-1", 3, "stale")
	stale.Generation++
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, stale); !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("旧代际应拒绝: %v", err)
	}
	// 未部署的 app_two 没有运行位置：worker 标签对不上 placement 应拒绝。
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, runtimeLogInput(r, "302", "pod-9", 1, "no-placement")); !errors.Is(err, ErrStaleObservation) {
		t.Fatalf("无发布应用应拒绝: %v", err)
	}
	if _, err := e.service.ApplyRuntimeLog(ctx, WorkerIdentity{ClusterID: e.cluster.ID, WorkerID: e.cluster.WorkerID, CertificateSerial: "ghost", CertificateSHA256: strings.Repeat("1", 64)}, runtimeLogInput(r, "301", "pod-1", 3, "ghost")); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("未知证书应拒绝: %v", err)
	}
}

func TestRuntimeLogsKeepSourceReleaseDuringRollout(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	old := create(t, e, "old-release")
	finishHTTP(t, e, old)
	input := createInput("new-release")
	input.Expected = expected(status(t, e), 1)
	current, err := e.service.CreateDeployment(ctx, e.root, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}
	oldPod := runtimeLogInput(current, "301", "old-pod", 1, "旧版本仍在运行")
	oldPod.PodReleaseID = old.Release.ID
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, oldPod); err != nil {
		t.Fatalf("接受当前操作代次中的旧 Pod 日志：%v", err)
	}
	newPod := runtimeLogInput(current, "301", "new-pod", 1, "新版本正在启动")
	newPod.PodReleaseID = current.Release.ID
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, newPod); err != nil {
		t.Fatal(err)
	}
	for _, log := range []RuntimeLogInput{oldPod, newPod} {
		page, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{ReleaseID: log.PodReleaseID})
		if err != nil || len(page.Items) != 1 || page.Items[0].PodUID != log.PodUID {
			t.Fatalf("按来源发布筛选 %s：%+v %v", log.PodReleaseID, page, err)
		}
	}
	oldPod.Seq++
	oldPod.PodReleaseID = current.Release.ID
	if _, err := e.service.ApplyRuntimeLog(ctx, e.worker, oldPod); !errors.Is(err, ErrSequence) {
		t.Fatalf("拒绝改变同一日志流的发布归属：%v", err)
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

func TestListRuntimeLogsPaginationFilterAndAccess(t *testing.T) {
	e := setup(t)
	seedRuntimeLogs(t, e, "301", "pod-list", 5, 64, 100000)
	ctx := context.Background()
	viewer := authorization.Principal{UserID: "103", AuthVersion: 1}
	page, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 2})
	if err != nil || len(page.Items) != 2 || page.Items[0].Seq != 1 || page.Items[1].Seq != 2 || page.NextCursor == "" {
		t.Fatalf("第一页错误: %+v %v", page, err)
	}
	second, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 2, Cursor: page.NextCursor})
	if err != nil || len(second.Items) != 2 || second.Items[0].Seq != 3 || second.Items[1].Seq != 4 || second.NextCursor == "" {
		t.Fatalf("第二页错误: %+v %v", second, err)
	}
	third, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 2, Cursor: second.NextCursor})
	if err != nil || len(third.Items) != 1 || third.Items[0].Seq != 5 || third.NextCursor != "" || third.ResumeCursor == "" {
		t.Fatalf("尾页错误: %+v %v", third, err)
	}
	bounded, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Since: second.Items[0].Timestamp, Until: third.Items[0].Timestamp, Limit: 1})
	if err != nil || len(bounded.Items) != 1 || bounded.Items[0].Seq != 3 || bounded.NextCursor == "" {
		t.Fatalf("时间范围不准确: %+v %v", bounded, err)
	}
	if _, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Cursor: bounded.NextCursor}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("时间过滤游标可跨范围复用: %v", err)
	}
	resumed, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 2, Cursor: third.ResumeCursor})
	if err != nil || len(resumed.Items) != 0 || resumed.ResumeCursor != third.ResumeCursor {
		t.Fatalf("追踪游标重复读取尾页: %+v %v", resumed, err)
	}
	filtered, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 10, PodUID: "pod-list", Container: "app"})
	if err != nil || len(filtered.Items) != 5 {
		t.Fatalf("pod/container 过滤错误: %+v %v", filtered, err)
	}
	searched, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 10, Search: strings.Repeat("x", 64)})
	if err != nil || len(searched.Items) != 5 {
		t.Fatalf("内容子串过滤错误: %+v %v", searched, err)
	}
	empty, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 10, PodUID: "pod-none"})
	if err != nil || len(empty.Items) != 0 {
		t.Fatalf("空过滤应返回空: %+v %v", empty, err)
	}
	// 游标绑定过滤作用域：换过滤条件的游标无效。
	if _, err := e.service.ListRuntimeLogs(ctx, e.root, "201", "301", RuntimeLogQuery{Limit: 2, Cursor: page.NextCursor, PodUID: "pod-list"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("跨作用域游标应无效: %v", err)
	}
	// viewer 是 app_one 成员（viewer 角色，含 application:read）可读；非成员应用拒绝。
	if _, err := e.service.ListRuntimeLogs(ctx, viewer, "201", "301", RuntimeLogQuery{Limit: 10}); err != nil {
		t.Fatalf("应用成员应可读: %v", err)
	}
	if _, err := e.service.ListRuntimeLogs(ctx, viewer, "201", "302", RuntimeLogQuery{Limit: 10}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("跨应用应拒绝: %v", err)
	}
	if _, err := e.service.ListRuntimeLogs(ctx, authorization.Principal{UserID: "ghost", AuthVersion: 1}, "201", "301", RuntimeLogQuery{Limit: 10}); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("未知身份应拒绝: %v", err)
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

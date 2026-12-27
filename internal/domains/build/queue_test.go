package build

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
)

// secondReadyCluster registers and qualifies an additional build worker so
// tests can exercise the shared late-binding queue across a multi-cluster pool.
func secondReadyCluster(t *testing.T, e environment, workerID, serial string) (inventory.ClusterView, WorkerIdentity) {
	t.Helper()
	ctx := context.Background()
	cluster, err := e.inv.CreateCluster(ctx, e.root, inventory.ClusterInput{Name: "集群-" + workerID, WorkerID: workerID, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mustExec(t, e.db, "UPDATE clusters SET cluster_uid='cluster-uid', os='linux', arch='amd64', last_seen=?, build_ready=TRUE WHERE id=?", now, cluster.ID)
	mustExec(t, e.db, "INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (602,?,?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", serial, cluster.ID, workerID, strings.Repeat("c", 64))
	return cluster, WorkerIdentity{ClusterID: cluster.ID, WorkerID: workerID, CertificateSerial: serial}
}

// getForApp reads a build scoped to its owning application (get is hardcoded
// to the fixture application 301).
func getForApp(t *testing.T, e environment, app, id string) View {
	t.Helper()
	b, err := e.service.Get(context.Background(), e.admin, "201", app, id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// createForApp accepts a build for an arbitrary application with its own
// snapshot fixture, so per-app exclusivity can be observed across apps.
func createForApp(t *testing.T, e environment, app, snapshot, key string) View {
	t.Helper()
	b, err := e.service.CreateBuild(context.Background(), e.admin, "201", app, CreateInput{SourceSnapshotID: snapshot, ExpectedPolicyRevision: 1, IdempotencyKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCreateBuildLeavesClusterUnboundUntilClaim(t *testing.T) {
	e := setup(t)
	b := create(t, e, "unbound")
	if b.ClusterID != "" {
		t.Fatalf("QUEUED 构建不得预绑定集群=%q", b.ClusterID)
	}
	var row buildRecord
	if err := e.db.First(&row, "id=?", b.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.ClusterID != nil {
		t.Fatalf("cluster_id 应保持 NULL=%v", *row.ClusterID)
	}
	d := claim(t, e)
	if d.BuildID != b.ID || d.ClusterID != e.cluster.ID || d.Execution.ClusterID != e.cluster.ID || d.Execution.ClusterName != e.cluster.Name {
		t.Fatalf("领取后应绑定集群并刷新执行快照=%#v", d)
	}
	if v := get(t, e, b.ID); v.ClusterID != e.cluster.ID || v.State != Starting {
		t.Fatalf("构建视图集群绑定=%#v", v)
	}
}

func TestPerApplicationExclusivityMarksAppBusy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := create(t, e, "appbusy-stopped_at IS NULL")
	claim(t, e) // first build occupies the node
	second := create(t, e, "appbusy-queued")
	if _, err := e.service.Claim(ctx, e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("同应用第二个构建不得领取=%v", err)
	}
	if v := get(t, e, second.ID); v.State != Queued || v.QueueReason != "APP_BUSY" {
		t.Fatalf("同应用排队原因=%#v", v)
	}
	var occupied int64
	e.db.Model(&attemptRecord{}).Where("application_id = '301' AND stopped_at IS NULL").Count(&occupied)
	if occupied != 1 {
		t.Fatalf("同应用occupied数=%d", occupied)
	}
	if v := get(t, e, first.ID); v.State != Starting {
		t.Fatalf("占用中的构建不受影响=%#v", v)
	}
}

func TestQueueCollapseSupersedesOlderQueuedBuilds(t *testing.T) {
	e := setup(t)
	running := create(t, e, "collapse-running")
	claim(t, e)
	queued := create(t, e, "collapse-queued")
	newest := create(t, e, "collapse-newest")
	if v := get(t, e, queued.ID); v.State != Canceled || v.StopReason != "SUPERSEDED" || v.DesiredState != "CANCEL" || v.FinishedAt == nil || v.ClusterID != "" {
		t.Fatalf("旧排队构建未废弃=%#v", v)
	}
	if v := get(t, e, running.ID); v.State != Starting || v.StopReason != "" || v.FinishedAt != nil {
		t.Fatalf("运行中构建不受影响=%#v", v)
	}
	if v := get(t, e, newest.ID); v.State != Queued || v.QueueReason != "" {
		t.Fatalf("最新构建保持排队=%#v", v)
	}
	var audits int64
	e.db.Model(&model.AuditEvent{}).Where("action = 'build.superseded' AND object_id = ?", queued.ID).Count(&audits)
	if audits != 1 {
		t.Fatalf("缺少废弃审计=%d", audits)
	}
}

func TestGitBuildJoinsSharedQueueAndSupersedesQueued(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	old := create(t, e, "git-supersede-old")
	git, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("git-supersede"))
	if err != nil {
		t.Fatal(err)
	}
	if git.State != Queued || git.ClusterID != "" {
		t.Fatalf("GIT构建未进入共享队列=%#v", git)
	}
	if v := get(t, e, old.ID); v.State != Canceled || v.StopReason != "SUPERSEDED" {
		t.Fatalf("旧快照排队构建未废弃=%#v", v)
	}
	// The Git build is claimable from the shared queue like any other.
	d, err := e.service.Claim(ctx, e.worker)
	if err != nil || d.BuildID != git.ID {
		t.Fatalf("GIT构建领取=%#v,%v", d, err)
	}
}

func TestClaimSkipsBusyApplicationWithoutHeadOfLineBlocking(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	create(t, e, "hol-stopped_at IS NULL")
	claim(t, e)
	blocked := create(t, e, "hol-blocked") // same app 301: its queue is busy
	other := createForApp(t, e, "302", "402", "hol-other")
	d, err := e.service.Claim(ctx, e.worker)
	if err != nil {
		t.Fatal(err)
	}
	if d.BuildID != other.ID || d.ApplicationID != "302" {
		t.Fatalf("队头阻塞=%#v", d)
	}
	if v := get(t, e, blocked.ID); v.State != Queued || v.QueueReason != "APP_BUSY" {
		t.Fatalf("被阻塞应用=%#v", v)
	}
}

func TestMultiWorkerLateBindingSharesQueueAcrossNodes(t *testing.T) {
	e := setup(t)
	cluster2, worker2 := secondReadyCluster(t, e, "worker-two", "b2")
	first := create(t, e, "pool-first")
	second := createForApp(t, e, "302", "402", "pool-second")
	if first.ClusterID != "" || second.ClusterID != "" {
		t.Fatalf("共享队列构建不得预绑定集群=%q/%q", first.ClusterID, second.ClusterID)
	}
	d1, err := e.service.Claim(context.Background(), e.worker)
	if err != nil || d1.BuildID != first.ID {
		t.Fatalf("worker1领取=%#v,%v", d1, err)
	}
	if d1.ClusterID != e.cluster.ID {
		t.Fatalf("worker1集群绑定=%#v", d1)
	}
	// Worker 2 claims the unbound build from the shared queue even though it
	// was never addressed to its node: late binding, not pre-assignment.
	d2, err := e.service.Claim(context.Background(), worker2)
	if err != nil || d2.BuildID != second.ID {
		t.Fatalf("worker2领取=%#v,%v", d2, err)
	}
	if d2.ClusterID != cluster2.ID || d2.WorkerID != worker2.WorkerID {
		t.Fatalf("worker2集群绑定=%#v", d2)
	}
}

func TestManualCapacityLimitsAndSpillsToOtherNode(t *testing.T) {
	e := setup(t)
	cluster2, worker2 := secondReadyCluster(t, e, "worker-two", "b2")
	// Pin node 1 to a single MANUAL slot and re-qualify it (management
	// changes clear the self-reported readiness facts).
	mustExec(t, e.db, "UPDATE clusters SET capacity=1, concurrency_mode=? WHERE id=?", buildconcurrency.ModeManual, e.cluster.ID)
	mustExec(t, e.db, "UPDATE clusters SET last_seen=NOW(), build_ready=TRUE WHERE id=?", e.cluster.ID)
	first := create(t, e, "spill-first")
	second := createForApp(t, e, "302", "402", "spill-second")
	d1 := claim(t, e)
	if d1.BuildID != first.ID {
		t.Fatalf("首个构建领取=%#v", d1)
	}
	// Node 1 is full at its manual capacity of one slot.
	if _, err := e.service.Claim(context.Background(), e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("MANUAL容量已满=%v", err)
	}
	// The waiting build is still unbound, so the ready second node claims it.
	d2, err := e.service.Claim(context.Background(), worker2)
	if err != nil || d2.BuildID != second.ID || d2.ClusterID != cluster2.ID {
		t.Fatalf("溢出到第二集群=%#v,%v", d2, err)
	}
}

func TestAutoCapacityFollowsHeartbeatReportedValue(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	addApplication(t, e, "303", "three", "403")
	create(t, e, "auto-first")
	createForApp(t, e, "302", "402", "auto-second")
	third := createForApp(t, e, "303", "403", "auto-third")
	// AUTO mode seeded AutoCapacity=2 from Capacity=2: two distinct apps fill
	// both slots, the third waits marked CAPACITY_BUSY.
	claim(t, e)
	claim(t, e)
	if _, err := e.service.Claim(ctx, e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("AUTO容量已满=%v", err)
	}
	if v := getForApp(t, e, "303", third.ID); v.State != Queued || v.QueueReason != "CAPACITY_BUSY" {
		t.Fatalf("容量排队原因=%#v", v)
	}
	// A heartbeat raising reported capacity widens the pool dynamically even
	// though the manual Capacity field stays 2.
	mustExec(t, e.db, "UPDATE clusters SET auto_capacity=4 WHERE id=?", e.cluster.ID)
	d, err := e.service.Claim(ctx, e.worker)
	if err != nil || d.BuildID != third.ID {
		t.Fatalf("扩容后领取=%#v,%v", d, err)
	}
	if v := getForApp(t, e, "303", third.ID); v.QueueReason != "" {
		t.Fatalf("领取后排队原因=%#v", v)
	}
}

// TestArm64BuildClusterEndToEndAndNoCrossArchClaim proves multi-arch builds:
// an arm64 build node previews, creates, claims and verifies a linux/arm64
// build, while an amd64 worker can never claim a linux/arm64 build.
func TestArm64BuildClusterEndToEndAndNoCrossArchClaim(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	cluster2, worker2 := secondReadyCluster(t, e, "worker-two", "b2")
	// Re-report the policy build node as arm64; the amd64 pool node stays ready.
	mustExec(t, e.db, "UPDATE clusters SET arch='arm64' WHERE id=?", e.cluster.ID)
	preview, err := e.service.CreatePreview(ctx, e.admin, "201", "301", input("arm64-preview"))
	if err != nil {
		t.Fatal(err)
	}
	if preview.Execution.Platform != "linux/arm64" || !preview.Execution.Ready {
		t.Fatalf("arm64预览=%#v,%v", preview.Execution, err)
	}
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("arm64-build"))
	if err != nil {
		t.Fatal(err)
	}
	if b.Platform != "linux/arm64" {
		t.Fatalf("构建平台未随集群解析=%#v", b)
	}
	// The amd64 pool worker must never cross-claim a linux/arm64 build.
	if _, err := e.service.Claim(ctx, worker2); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("amd64 worker领取arm64构建=%v", err)
	}
	// The arm64 worker claims it; late binding refreshes the frozen snapshot.
	d, err := e.service.Claim(ctx, e.worker)
	if err != nil || d.BuildID != b.ID || d.Platform != "linux/arm64" || d.Execution.Platform != "linux/arm64" || d.ClusterID != e.cluster.ID {
		t.Fatalf("arm64 worker领取=%#v,%v", d, err)
	}
	_ = cluster2
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(goodVerifier)); err != nil {
		t.Fatal(err)
	}
	v := get(t, e, b.ID)
	if v.State != Succeeded || v.Artifact == nil || v.Artifact.State != "VERIFIED" || v.Artifact.Platform != "linux/arm64" {
		t.Fatalf("arm64构建未验证成功=%#v", v)
	}
}

func TestPrepareExecutionFallsBackToReadyPoolNode(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	cluster2, worker2 := secondReadyCluster(t, e, "worker-two", "b2")
	// The policy's build node goes unhealthy: acceptance must still succeed
	// because another ready build node exists in the pool.
	mustExec(t, e.db, "UPDATE clusters SET build_ready=FALSE WHERE id=?", e.cluster.ID)
	in := input("pool-fallback")
	summary, err := e.inv.ResolveBuild(ctx, e.admin, "201", "301", in.ExpectedPolicyRevision)
	if err != nil || summary.ClusterID != cluster2.ID {
		t.Fatalf("inventory fallback: %+v, %v", summary, err)
	}
	preview, err := e.service.CreatePreview(ctx, e.admin, "201", "301", in)
	if err != nil || preview.Execution.ClusterID != summary.ClusterID {
		t.Fatalf("preview fallback: %+v, %v", preview.Execution, err)
	}
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("pool-fallback"))
	if err != nil {
		t.Fatalf("存在可用集群时不得拒绝受理=%v", err)
	}
	if b.ClusterID != "" || b.State != Queued {
		t.Fatalf("受理预览不得预绑定集群=%#v", b)
	}
	// The policy node stays unusable, so only worker 2 can claim the build.
	if _, err := e.service.Claim(ctx, e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("不可用集群不得领取=%v", err)
	}
	d, err := e.service.Claim(context.Background(), worker2)
	if err != nil || d.BuildID != b.ID || d.ClusterID != cluster2.ID {
		t.Fatalf("池内集群领取=%#v,%v", d, err)
	}
	var row buildRecord
	if err := e.db.First(&row, "id=?", b.ID).Error; err != nil {
		t.Fatal(err)
	}
	if clusterIDOf(row.ClusterID) != cluster2.ID || row.ClaimedClusterName != cluster2.Name {
		t.Fatalf("冻结执行快照未落到可用集群=%#v", row.ClaimedClusterName)
	}
	// No ready build node anywhere: acceptance fails closed.
	mustExec(t, e.db, "UPDATE clusters SET build_ready=FALSE WHERE id=?", cluster2.ID)
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("pool-empty")); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatalf("无可用构建集群=%v", err)
	}
}

func TestBuildWithoutDefaultEnvironmentReturnsNotReady(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mustExec(t, e.db, "DELETE FROM environment_clusters")
	mustExec(t, e.db, "DELETE FROM environments")
	in := input("missing-env")
	if _, err := e.inv.ResolveBuild(ctx, e.admin, "201", "301", in.ExpectedPolicyRevision); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatalf("ResolveBuild without default env = %v, want ErrNotReady", err)
	}
	if _, err := e.service.CreatePreview(ctx, e.admin, "201", "301", in); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatalf("CreatePreview without default env = %v, want ErrNotReady", err)
	}
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatalf("CreateBuild without default env = %v, want ErrNotReady", err)
	}
}

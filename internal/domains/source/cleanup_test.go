// cleanup_test.go 在真实 PostgreSQL 上验证过期上传与快照的系统级回收语义。
package source

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// cleanupEnv 在 source 基础环境上补齐构建内核基础设施，builds 行经真实
// build.Service 受理产生，保证引用事实与生产状态机一致。
type cleanupEnv struct {
	*environment
	builder *build.Service
}

func cleanupSetup(t *testing.T) *cleanupEnv {
	t.Helper()
	base := setup(t)
	ctx := context.Background()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{43}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(base.db, base.access, box)
	node, err := inv.CreateCluster(ctx, base.admin, inventory.ClusterInput{Name: "构建集群", WorkerID: "worker-cleanup", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inv.CreateRegistry(ctx, base.admin, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "never-in-snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inv.CreateEnvironment(ctx, base.admin, inventory.CreateEnvironmentInput{
		Name:             "生产环境",
		Slug:             "prod",
		IsDefault:        true,
		SortOrder:        10,
		ClusterIDs:       []string{node.ID},
		DefaultClusterID: node.ID,
		BuildClusterID:   node.ID,
		RegistryID:       registry.ID,
		RepositoryPrefix: "apps",
		ResourceDefault:  inventory.Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:   inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024},
	}); err != nil {
		t.Fatal(err)
	}
	// 只有测试显式写入节点与仓库就绪事实；不声称本机执行过真实构建。
	for _, item := range []struct {
		query string
		args  []any
	}{
		{"UPDATE clusters SET cluster_uid='cluster-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE WHERE id=?", []any{node.ID}},
		{"UPDATE registries SET verified_at=NOW(),verified_revision=revision WHERE id=?", []any{registry.ID}},
	} {
		if err := base.db.Exec(item.query, item.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &cleanupEnv{environment: base, builder: build.NewService(base.db, base.access, inv, nil)}
}

// fixtureBuild 经真实 CreateBuild 受理引用指定快照的构建；state 非默认排队态时
// 测试显式写入目标状态（只构造引用事实，不模拟执行事件流）。
func (e *cleanupEnv) fixtureBuild(t *testing.T, snapshotID, state string) string {
	t.Helper()
	created, err := e.builder.CreateBuild(context.Background(), e.admin, sourceSpaceID, sourceAppID, build.CreateInput{SourceSnapshotID: snapshotID, ExpectedPolicyRevision: 1, IdempotencyKey: "cleanup-" + state + "-" + snapshotID})
	if err != nil {
		t.Fatal(err)
	}
	if state != build.Queued {
		if err := e.db.Exec("UPDATE builds SET state = ?, finished_at = NOW() WHERE id = ?", state, created.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	return created.ID
}

func expireSnapshot(t *testing.T, e *environment, snapshotID string) {
	t.Helper()
	// CHECK (expires_at > created_at) 要求同时回溯创建时间。
	if err := e.db.Model(&snapshotRecord{}).Where("id = ?", snapshotID).Updates(map[string]any{"created_at": time.Now().Add(-8 * 24 * time.Hour), "expires_at": time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
}

func expireUpload(t *testing.T, e *environment, uploadID string) {
	t.Helper()
	// PENDING/UPLOADED 会话与快照共用同一张表，过期方式一致。
	if err := e.db.Model(&snapshotRecord{}).Where("id = ?", uploadID).Updates(map[string]any{"created_at": time.Now().Add(-time.Hour), "expires_at": time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
}

func rowCount(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// storedFileExists 判断数据库存储键对应的对象是否存在于对象存储。
func storedFileExists(e *environment, key string) bool {
	_, ok := e.objects.Data(objectKey(key))
	return ok
}

func mustGetSession(t *testing.T, e *environment, uploadID string) snapshotRecord {
	t.Helper()
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", uploadID).Error; err != nil {
		t.Fatalf("会话/快照行应存在: %v", err)
	}
	return stored
}

// writeStoredFile 在数据库存储键对应的位置放一份归档内容，模拟中断后的残留。
func writeStoredFile(t *testing.T, e *environment, key string) {
	t.Helper()
	e.objects.PutRaw(objectKey(key), e.data, time.Now())
}

func TestCleanupExpiredSessionsMarkExpiredAndRemoveFile(t *testing.T) {
	e := cleanupSetup(t)
	// PENDING 会话通常尚无最终对象；手写一份模拟收包中断后的残留。
	pending := e.create(t)
	pendingRow := mustGetSession(t, e.environment, pending.ID)
	writeStoredFile(t, e.environment, pendingRow.StorageKey)
	// UPLOADED 会话持有接收时复制到最终键的真实对象。
	received := e.received(t)
	uploadedRow := mustGetSession(t, e.environment, received.ID)
	if !storedFileExists(e.environment, uploadedRow.StorageKey) {
		t.Fatal("UPLOADED 文件应存在")
	}
	expireUpload(t, e.environment, pending.ID)
	expireUpload(t, e.environment, received.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 2 {
		t.Fatalf("过期会话回收: removed=%d err=%v", removed, err)
	}
	for _, row := range []snapshotRecord{pendingRow, uploadedRow} {
		after := mustGetSession(t, e.environment, row.ID)
		if after.State != StateExpired {
			t.Fatalf("会话行应置 EXPIRED 保留历史: %s -> %s", row.ID, after.State)
		}
		if storedFileExists(e.environment, row.StorageKey) {
			t.Fatalf("存储文件未删除: %s", row.StorageKey)
		}
	}
}

func TestCleanupSnapshotReferencedByActiveBuildIsSkipped(t *testing.T) {
	e := cleanupSetup(t)
	ready := e.ready(t)
	buildID := e.fixtureBuild(t, ready.ID, build.Running)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	expireSnapshot(t, e.environment, ready.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 0 {
		t.Fatalf("在途构建引用应完全跳过: removed=%d err=%v", removed, err)
	}
	var after snapshotRecord
	if err := e.db.First(&after, "id = ?", ready.ID).Error; err != nil || after.State != StateReady {
		t.Fatalf("快照行不应变化: %+v %v", after.State, err)
	}
	if !storedFileExists(e.environment, snapshot.StorageKey) {
		t.Fatal("在途构建的快照文件不可删除")
	}
	var builds int64
	if err := e.db.Table("builds").Where("id = ?", buildID).Count(&builds).Error; err != nil || builds != 1 {
		t.Fatalf("构建行应保留: %d %v", builds, err)
	}
}

func TestCleanupSnapshotKeepsFileWhenSelectedBeforeBuildReference(t *testing.T) {
	e := cleanupSetup(t)
	ctx := context.Background()
	ready := e.ready(t)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	// 先用清理截止时间取得候选，再模拟受理一条仍可读取该快照的构建。
	now := ready.ExpiresAt.Add(time.Minute)
	targets, err := e.service.selectExpiredSnapshots(ctx, now, 10)
	if err != nil || len(targets) != 1 {
		t.Fatalf("选取过期快照: %v, %v", targets, err)
	}
	e.fixtureBuild(t, ready.ID, build.Running)
	removed, err := e.service.cleanupSnapshot(ctx, targets[0], now)
	if err != nil || removed != 0 {
		t.Fatalf("应跳过已被在途构建引用的候选: removed=%d err=%v", removed, err)
	}
	if !storedFileExists(e.environment, snapshot.StorageKey) {
		t.Fatal("候选被选取后新增的构建引用仍需要快照文件")
	}
}

func TestCleanupSnapshotReferencedByFinishedBuildExpiresRow(t *testing.T) {
	e := cleanupSetup(t)
	ready := e.ready(t)
	buildID := e.fixtureBuild(t, ready.ID, build.Succeeded)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	expireSnapshot(t, e.environment, ready.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 1 {
		t.Fatalf("终态引用快照应回收文件: removed=%d err=%v", removed, err)
	}
	var after snapshotRecord
	if err := e.db.First(&after, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.State != StateExpired {
		t.Fatalf("快照行应置 EXPIRED: %s", after.State)
	}
	if storedFileExists(e.environment, snapshot.StorageKey) {
		t.Fatal("快照文件未删除")
	}
	var builds int64
	if err := e.db.Table("builds").Where("id = ?", buildID).Count(&builds).Error; err != nil || builds != 1 {
		t.Fatalf("构建行应保留: %d %v", builds, err)
	}
	// 已置 EXPIRED 的行不再被选取，重复清理必须无操作。
	again, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || again != 0 {
		t.Fatalf("重复清理应幂等: removed=%d err=%v", again, err)
	}
}

func TestCleanupUnreferencedSnapshotMarksExpired(t *testing.T) {
	e := cleanupSetup(t)
	ready := e.ready(t)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	expireSnapshot(t, e.environment, ready.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 1 {
		t.Fatalf("无引用快照应回收: removed=%d err=%v", removed, err)
	}
	// 行保留（置 EXPIRED 供构建历史引用），文件删除。
	after := mustGetSession(t, e.environment, ready.ID)
	if after.State != StateExpired {
		t.Fatalf("快照行应置 EXPIRED: %s", after.State)
	}
	if storedFileExists(e.environment, snapshot.StorageKey) {
		t.Fatal("快照文件未删除")
	}
}

func TestCleanupLimitBoundsEachClass(t *testing.T) {
	t.Run("上传", func(t *testing.T) {
		e := cleanupSetup(t)
		ids := make([]string, 0, 3)
		keys := make([]string, 0, 3)
		for range 3 {
			upload := e.create(t)
			row := mustGetSession(t, e.environment, upload.ID)
			writeStoredFile(t, e.environment, row.StorageKey)
			expireUpload(t, e.environment, upload.ID)
			ids = append(ids, upload.ID)
			keys = append(keys, row.StorageKey)
		}
		removed, err := e.service.Cleanup(context.Background(), time.Now(), 2)
		if err != nil || removed != 2 {
			t.Fatalf("limit 应限制每轮处理量: removed=%d err=%v", removed, err)
		}
		var remaining int64
		if err := e.db.Model(&snapshotRecord{}).Where("id IN ? AND state <> ?", ids, StateExpired).Count(&remaining).Error; err != nil || remaining != 1 {
			t.Fatalf("应剩一行未回收: %d %v", remaining, err)
		}
		if removed, err = e.service.Cleanup(context.Background(), time.Now(), 10); err != nil || removed != 1 {
			t.Fatalf("次轮应清空: removed=%d err=%v", removed, err)
		}
		var expired int64
		if err := e.db.Model(&snapshotRecord{}).Where("id IN ? AND state = ?", ids, StateExpired).Count(&expired).Error; err != nil || expired != 3 {
			t.Fatalf("三轮后应全部置 EXPIRED: %d %v", expired, err)
		}
		for _, key := range keys {
			if storedFileExists(e.environment, key) {
				t.Fatalf("文件未删除: %s", key)
			}
		}
	})
	t.Run("快照", func(t *testing.T) {
		e := cleanupSetup(t)
		first, second := e.ready(t), e.ready(t)
		expireSnapshot(t, e.environment, first.ID)
		expireSnapshot(t, e.environment, second.ID)
		removed, err := e.service.Cleanup(context.Background(), time.Now(), 1)
		if err != nil || removed != 1 {
			t.Fatalf("limit 应限制每轮处理量: removed=%d err=%v", removed, err)
		}
		var remaining int64
		if err := e.db.Model(&snapshotRecord{}).Where("state = ?", StateReady).Count(&remaining).Error; err != nil || remaining != 1 {
			t.Fatalf("应剩一个 READY 快照: %d %v", remaining, err)
		}
		if removed, err = e.service.Cleanup(context.Background(), time.Now(), 10); err != nil || removed != 1 {
			t.Fatalf("次轮应清空: removed=%d err=%v", removed, err)
		}
		var readyLeft int64
		if err := e.db.Model(&snapshotRecord{}).Where("state = ?", StateReady).Count(&readyLeft).Error; err != nil || readyLeft != 0 {
			t.Fatalf("两轮后不应再有 READY 快照: %d %v", readyLeft, err)
		}
	})
}

func TestCleanupMissingFileStillExpiresRows(t *testing.T) {
	e := cleanupSetup(t)
	// PENDING 会话从未写入最终对象：对象缺失应视为已删除并照常置 EXPIRED。
	pending := e.create(t)
	expireUpload(t, e.environment, pending.ID)
	// 快照文件被外部删除：同样照常回收。
	ready := e.ready(t)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.objects.Delete(context.Background(), objectKey(snapshot.StorageKey)); err != nil {
		t.Fatal(err)
	}
	expireSnapshot(t, e.environment, ready.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 2 {
		t.Fatalf("文件缺失不应阻塞回收: removed=%d err=%v", removed, err)
	}
	var rows int64
	if err := e.db.Model(&snapshotRecord{}).Where("state <> ?", StateExpired).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("所有过期行应置 EXPIRED: %d %v", rows, err)
	}
}

func TestCleanupFreshItemsUntouched(t *testing.T) {
	e := cleanupSetup(t)
	pending := e.create(t)
	received := e.received(t)
	ready := e.ready(t)
	uploadedRow := mustGetSession(t, e.environment, received.ID)
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err != nil || removed != 0 {
		t.Fatalf("未过期不应回收: removed=%d err=%v", removed, err)
	}
	var rows int64
	if err := e.db.Model(&snapshotRecord{}).Count(&rows).Error; err != nil || rows != 3 {
		t.Fatalf("会话与快照行应全部保留: %d %v", rows, err)
	}
	if row := mustGetSession(t, e.environment, pending.ID); row.State != StatePending {
		t.Fatalf("未过期上传行应原样保留: %+v", row)
	}
	if row := mustGetSession(t, e.environment, ready.ID); row.State != StateReady {
		t.Fatalf("未过期快照行应原样保留: %+v", row)
	}
	for _, key := range []string{uploadedRow.StorageKey, snapshot.StorageKey} {
		if !storedFileExists(e.environment, key) {
			t.Fatalf("未过期文件应保留: %s", key)
		}
	}
	// limit 非法返回 ErrInvalid。
	if _, err := e.service.Cleanup(context.Background(), time.Now(), 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法 limit: %v", err)
	}
	// 系统维护没有真实操作者，因此不写用户审计事件。
	var audits int64
	if err := e.db.Table("audit_events").Where("action LIKE 'source.cleanup%'").Count(&audits).Error; err != nil || audits != 0 {
		t.Fatalf("不应产生清理审计: %d %v", audits, err)
	}
}

func TestCleanupContinuesAfterIndividualFailure(t *testing.T) {
	e := cleanupSetup(t)
	blocked := e.create(t)
	blockedRow := mustGetSession(t, e.environment, blocked.ID)
	// 只让这一个对象的删除失败，其它对象照常，验证单条失败不中断整轮。
	writeStoredFile(t, e.environment, blockedRow.StorageKey)
	e.objects.FailKey("delete", objectKey(blockedRow.StorageKey), errors.New("对象存储拒绝删除"))
	good := e.create(t)
	goodRow := mustGetSession(t, e.environment, good.ID)
	writeStoredFile(t, e.environment, goodRow.StorageKey)
	expireUpload(t, e.environment, blocked.ID)
	expireUpload(t, e.environment, good.ID)
	removed, err := e.service.Cleanup(context.Background(), time.Now(), 10)
	if err == nil || removed != 1 {
		t.Fatalf("单条失败应记录并继续: removed=%d err=%v", removed, err)
	}
	if row := mustGetSession(t, e.environment, blocked.ID); row.State != StatePending {
		t.Fatalf("删除失败的条目行应保持原状态: %+v", row)
	}
	if !storedFileExists(e.environment, blockedRow.StorageKey) {
		t.Fatal("删除失败的对象应保留供排查")
	}
	if storedFileExists(e.environment, goodRow.StorageKey) {
		t.Fatal("成功条目文件未删除")
	}
}

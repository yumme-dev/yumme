package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

type buildCluster string

func (c buildCluster) CleanupBuildClusters(*gorm.DB, string, string) ([]string, error) {
	if c == "" {
		return nil, nil
	}
	return []string{string(c)}, nil
}

func TestApplicationCleanupRequiresSeparateVolumeConfirmationAndCurrentLease(t *testing.T) {
	db, svc, root, member := fixture(t)
	ctx := context.Background()
	const space = spaceAID
	const clusterID = "101"
	if err := db.Exec("INSERT INTO clusters(id, name, worker_id, cluster_uid) VALUES (?, 'cluster', 'worker-a', 'uid-a')", clusterID).Error; err != nil {
		t.Fatal(err)
	}
	svc.Builds = buildCluster(clusterID)
	app, err := svc.Create(ctx, root, space, application.CreateInput{Name: "gateway", IdempotencyKey: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Archive(ctx, root, space, app.ID, app.Revision); err != nil {
		t.Fatal(err)
	}
	if state, err := svc.Delete(ctx, root, space, app.ID, 2); state != application.CleanupPending || err != nil {
		t.Fatalf("删除没有进入队列：%q %v", state, err)
	}
	spaces := workspace.NewService(db, svc.Access)
	spaces.ApplicationCleanup = svc
	if err := spaces.Archive(ctx, root, space, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("有待清理应用时允许归档空间：%v", err)
	}
	worker := application.CleanupWorker{ClusterID: clusterID, ClusterUID: "uid-a", ConnectionEpoch: 1}
	claim, err := svc.ClaimCleanup(ctx, worker)
	if err != nil || claim.ApplicationID != app.ID || claim.SpaceSlug != "space-a" || claim.AppName != app.Name || claim.DeleteVolumes {
		t.Fatalf("首次领取清理：%+v %v", claim, err)
	}
	if _, err := svc.DeleteVolumes(ctx, root, space, app.ID, 2, app.Name); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("工作负载清理前可删卷：%v", err)
	}
	stale := worker
	stale.ConnectionEpoch++
	if err := svc.CompleteCleanup(ctx, stale, claim.Lease, application.CleanupResult{Done: true}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("不同连接可确认完成：%v", err)
	}
	if err := svc.CompleteCleanup(ctx, worker, claim.Lease, application.CleanupResult{ErrorCode: "PERMISSION_DENIED"}); err != nil {
		t.Fatal(err)
	}
	failed, err := svc.ListArchived(ctx, root, space, 10, "")
	if err != nil || len(failed.Items) != 1 || failed.Items[0].DeletionState != application.CleanupFailed || failed.Items[0].DeletionError != "PERMISSION_DENIED" {
		t.Fatalf("清理失败没有保留重试入口：%+v %v", failed, err)
	}
	if _, err := svc.Delete(ctx, root, space, app.ID, 2); err != nil {
		t.Fatal(err)
	}
	priorLease := claim.Lease
	claim, err = svc.ClaimCleanup(ctx, worker)
	if err != nil || claim.Lease.Revision <= priorLease.Revision || claim.DeleteVolumes {
		t.Fatalf("重试没有保持清理阶段：%+v %v", claim, err)
	}
	if err := svc.CompleteCleanup(ctx, worker, claim.Lease, application.CleanupResult{Done: true, HasVolumes: true}); err != nil {
		t.Fatal(err)
	}
	page, err := svc.ListArchived(ctx, root, space, 10, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].DeletionState != application.CleanupWaitingVolumes {
		t.Fatalf("等待删卷状态：%+v %v", page, err)
	}
	if _, err := svc.Create(ctx, root, space, application.CreateInput{Name: app.Name, IdempotencyKey: "too-early"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("卷保留时释放了名称：%v", err)
	}
	if _, err := svc.DeleteVolumes(ctx, member, space, app.ID, 2, app.Name); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员可确认删卷：%v", err)
	}
	if _, err := svc.DeleteVolumes(ctx, root, space, app.ID, 2, "another-app"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("确认名称不匹配仍受理删卷：%v", err)
	}
	if _, err := svc.DeleteVolumes(ctx, root, space, app.ID, 2, app.Name); err != nil {
		t.Fatal(err)
	}
	volume, err := svc.ClaimCleanup(ctx, worker)
	if err != nil || !volume.DeleteVolumes || volume.Lease.Revision <= claim.Lease.Revision {
		t.Fatalf("删卷领取：%+v %v", volume, err)
	}
	if err := svc.CheckCleanup(ctx, worker, claim.Lease); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("旧租约仍有效：%v", err)
	}
	if err := svc.CompleteCleanup(ctx, worker, volume.Lease, application.CleanupResult{Done: true, HasVolumes: true}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("有卷时允许标记删除完成：%v", err)
	}
	if err := svc.CompleteCleanup(ctx, worker, volume.Lease, application.CleanupResult{Done: true}); err != nil {
		t.Fatal(err)
	}
	// 终态完成后：应用标记 DELETED，application_cleanup_jobs 行在同一事务删除，
	// 历史只保留在审计事件里。
	var deleted model.Application
	if err := db.First(&deleted, "id = ?", app.ID).Error; err != nil || deleted.Status != model.ApplicationDeleted {
		t.Fatalf("清理完成后应用应为 DELETED: %s %v", deleted.Status, err)
	}
	var leftover int64
	if err := db.Table("application_cleanup_jobs").Where("application_id = ?", app.ID).Count(&leftover).Error; err != nil || leftover != 0 {
		t.Fatalf("完成后的清理任务行必须被删除: %d %v", leftover, err)
	}
	other, err := svc.Create(ctx, root, space, application.CreateInput{Name: app.Name, IdempotencyKey: "replacement"})
	if err != nil || other.ID == app.ID {
		t.Fatalf("清理完成后同名重建：%+v %v", other, err)
	}
}

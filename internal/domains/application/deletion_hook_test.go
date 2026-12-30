package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

type sharedVarAppCleanupStub struct {
	calls [][2]string
	err   error
}

func (s *sharedVarAppCleanupStub) RemoveApplicationAuthorizationsInTx(_ *gorm.DB, workspaceID, applicationID string) error {
	s.calls = append(s.calls, [2]string{workspaceID, applicationID})
	return s.err
}

func createArchivedApp(t *testing.T, svc *application.Service, root authorization.Principal, name string) application.View {
	t.Helper()
	ctx := context.Background()
	created, err := svc.Create(ctx, root, spaceAID, application.CreateInput{Name: name, IdempotencyKey: name})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Archive(ctx, root, spaceAID, created.ID, created.Revision); err != nil {
		t.Fatal(err)
	}
	var row model.Application
	if err := svc.DB.First(&row, "id = ?", created.ID).Error; err != nil || row.Revision != 2 {
		t.Fatalf("归档应用 = %#v %v", row, err)
	}
	return created
}

func TestImmediateDeletionInvokesSharedVariableCleanup(t *testing.T) {
	db, svc, root, _ := fixture(t)
	ctx := context.Background()
	created := createArchivedApp(t, svc, root, "gateway")
	stub := &sharedVarAppCleanupStub{}
	svc.SharedVariableCleanup = stub

	state, err := svc.Delete(ctx, root, spaceAID, created.ID, 2)
	if err != nil || state != application.CleanupDeleted {
		t.Fatalf("直接删除 = %q %v", state, err)
	}
	if len(stub.calls) != 1 || stub.calls[0] != [2]string{spaceAID, created.ID} {
		t.Fatalf("共享变量清理调用 = %#v", stub.calls)
	}
	var row model.Application
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ApplicationDeleted || row.Revision != 3 {
		t.Fatalf("删除结果 = %#v %v", row, err)
	}
}

func TestImmediateDeletionRollsBackOnSharedVariableCleanupFailure(t *testing.T) {
	db, svc, root, _ := fixture(t)
	ctx := context.Background()
	created := createArchivedApp(t, svc, root, "gateway")
	svc.SharedVariableCleanup = &sharedVarAppCleanupStub{err: errors.New("共享变量清理失败")}

	if _, err := svc.Delete(ctx, root, spaceAID, created.ID, 2); err == nil {
		t.Fatal("清理钩子失败必须回滚删除")
	}
	var row model.Application
	// The whole deletion rolls back: the application stays ARCHIVED with its
	// original revision, so the delete can be retried.
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ResourceArchived || row.Revision != 2 {
		t.Fatalf("回滚后应用 = %#v %v", row, err)
	}
	var audits int64
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "application.delete", created.ID).Count(&audits).Error; err != nil || audits != 0 {
		t.Fatalf("回滚后审计 = %d %v", audits, err)
	}
}

func TestAsyncCleanupCompletionInvokesSharedVariableCleanup(t *testing.T) {
	db, svc, root, _ := fixture(t)
	ctx := context.Background()
	const clusterID = "101"
	if err := db.Exec("INSERT INTO clusters(id, name, worker_id, cluster_uid) VALUES (?, 'cluster', 'worker-a', 'uid-a')", clusterID).Error; err != nil {
		t.Fatal(err)
	}
	svc.Builds = buildCluster(clusterID)
	created := createArchivedApp(t, svc, root, "gateway")
	stub := &sharedVarAppCleanupStub{}
	svc.SharedVariableCleanup = stub

	if state, err := svc.Delete(ctx, root, spaceAID, created.ID, 2); state != application.CleanupPending || err != nil {
		t.Fatalf("受理异步清理 = %q %v", state, err)
	}
	worker := application.CleanupWorker{ClusterID: clusterID, ClusterUID: "uid-a", ConnectionEpoch: 1}
	claim, err := svc.ClaimCleanup(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CompleteCleanup(ctx, worker, claim.Lease, application.CleanupResult{Done: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.calls) != 1 || stub.calls[0] != [2]string{spaceAID, created.ID} {
		t.Fatalf("异步清理钩子调用 = %#v", stub.calls)
	}
	var row model.Application
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ApplicationDeleted {
		t.Fatalf("异步删除结果 = %#v %v", row, err)
	}
	var leftover int64
	if err := db.Table("application_cleanup_jobs").Where("application_id = ?", created.ID).Count(&leftover).Error; err != nil || leftover != 0 {
		t.Fatalf("清理任务残留 = %d %v", leftover, err)
	}
}

func TestAsyncCleanupRollsBackOnSharedVariableCleanupFailure(t *testing.T) {
	db, svc, root, _ := fixture(t)
	ctx := context.Background()
	const clusterID = "101"
	if err := db.Exec("INSERT INTO clusters(id, name, worker_id, cluster_uid) VALUES (?, 'cluster', 'worker-a', 'uid-a')", clusterID).Error; err != nil {
		t.Fatal(err)
	}
	svc.Builds = buildCluster(clusterID)
	created := createArchivedApp(t, svc, root, "gateway")
	svc.SharedVariableCleanup = &sharedVarAppCleanupStub{err: errors.New("共享变量清理失败")}

	if _, err := svc.Delete(ctx, root, spaceAID, created.ID, 2); err != nil {
		t.Fatal(err)
	}
	worker := application.CleanupWorker{ClusterID: clusterID, ClusterUID: "uid-a", ConnectionEpoch: 1}
	claim, err := svc.ClaimCleanup(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CompleteCleanup(ctx, worker, claim.Lease, application.CleanupResult{Done: true}); err == nil {
		t.Fatal("异步清理钩子失败必须报错")
	}
	// The completion rolls back: the job stays PENDING and the application
	// stays ARCHIVED, so the worker can retry.
	var row model.Application
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ResourceArchived || row.Revision != 2 {
		t.Fatalf("回滚后应用 = %#v %v", row, err)
	}
	var jobs int64
	if err := db.Table("application_cleanup_jobs").Where("application_id = ? AND state = ?", created.ID, application.CleanupPending).Count(&jobs).Error; err != nil || jobs != 1 {
		t.Fatalf("回滚后清理任务 = %d %v", jobs, err)
	}
	// A successful retry completes the deletion.
	svc.SharedVariableCleanup = &sharedVarAppCleanupStub{}
	if err := svc.CompleteCleanup(ctx, worker, claim.Lease, application.CleanupResult{Done: true}); err != nil {
		t.Fatal(err)
	}
	if len(svc.SharedVariableCleanup.(*sharedVarAppCleanupStub).calls) != 1 {
		t.Fatalf("重试钩子调用 = %#v", svc.SharedVariableCleanup.(*sharedVarAppCleanupStub).calls)
	}
}

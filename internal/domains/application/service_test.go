package application_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

const (
	rootUserID     = "101"
	aliceUserID    = "102"
	bobUserID      = "103"
	outsiderUserID = "104"
	spaceAID       = "201"
	spaceBID       = "202"
)

// runtimeGuardStub 以 30 表基线语义实现应用域声明的 RuntimeGuard：放置字段
// （node_id/worker_id/cluster_node_uid）冻结在 application_runtime_states 行内，
// 归档检查与清理定位只读运行状态行。部署域尚未迁移到新基线，测试改用消费方桩，
// 应用域本身只依赖该接口，控制面装配仍接真实实现。
type runtimeGuardStub struct{}

func (runtimeGuardStub) StoppedForArchive(tx *gorm.DB, workspaceID, applicationID string) (bool, error) {
	var runtime struct {
		DesiredState      string
		ObservedState     string
		ActiveOperationID *string
	}
	err := tx.Table("application_runtime_states").Select("desired_state, observed_state, active_operation_id").Where("workspace_id = ? AND application_id = ?", workspaceID, applicationID).Take(&runtime).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return runtime.DesiredState == "STOP" && runtime.ObservedState == "STOPPED" && runtime.ActiveOperationID == nil, nil
}

func (runtimeGuardStub) CleanupPlacement(tx *gorm.DB, workspaceID, applicationID string) (nodeID, clusterUID string, err error) {
	var row struct {
		NodeID         *string
		ClusterNodeUID string
	}
	err = tx.Table("application_runtime_states").Select("node_id, cluster_node_uid").Where("workspace_id = ? AND application_id = ?", workspaceID, applicationID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", nil
	}
	if err != nil || row.NodeID == nil {
		return "", "", err
	}
	return *row.NodeID, row.ClusterNodeUID, nil
}

func fixture(t *testing.T) (*gorm.DB, *application.Service, authorization.Principal, authorization.Principal) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{&model.User{ID: rootUserID, Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: aliceUserID, Username: "alice", PasswordHash: "hash"}, &model.User{ID: bobUserID, Username: "bob", PasswordHash: "hash"}, &model.User{ID: outsiderUserID, Username: "outsider", PasswordHash: "hash"}, &model.Workspace{ID: spaceAID, Name: "甲", Slug: "space-a"}, &model.Workspace{ID: spaceBID, Name: "乙", Slug: "space-b"}, &model.WorkspaceMember{WorkspaceID: spaceAID, UserID: rootUserID, Role: "admin"}, &model.WorkspaceMember{WorkspaceID: spaceAID, UserID: aliceUserID, Role: "member"}, &model.WorkspaceMember{WorkspaceID: spaceAID, UserID: bobUserID, Role: "member"}, &model.WorkspaceMember{WorkspaceID: spaceBID, UserID: outsiderUserID, Role: "admin"}}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	// 归档前置校验与清理定位接消费方桩（见 runtimeGuardStub）：应用域只依赖
	// 其声明的 RuntimeGuard 接口，不耦合部署域的迁移进度。
	return db, application.NewService(db, access, runtimeGuardStub{}, build.NewService(db, access, nil, nil)), authorization.Principal{UserID: rootUserID, AuthVersion: 1}, authorization.Principal{UserID: aliceUserID, AuthVersion: 1}
}

func TestCreateApplicationIsNameOnlyIdempotentAndAuditedOnce(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	if _, err := service.Create(ctx, alice, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("member create=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("empty key=%v", err)
	}
	for _, name := range []string{"1gateway", "gateway-", "UPPER", "-bad"} {
		if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: name, IdempotencyKey: "bad"}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("invalid name %q=%v", name, err)
		}
	}
	value, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil || replayed.ID != value.ID {
		t.Fatalf("replay=%#v,%v", replayed, err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "changed", IdempotencyKey: "one"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("fingerprint conflict=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "two"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("duplicate name=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceBID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"}); err != nil {
		t.Fatal(err)
	}
	var count int64
	db.Model(&model.AuditEvent{}).Where("workspace_id = ? AND action = ?", spaceAID, "application.create").Count(&count)
	if count != 1 {
		t.Fatalf("创建审计=%d", count)
	}
	var keys int64
	db.Model(&model.IdempotencyKey{}).Where("workspace_id = ?", spaceAID).Count(&keys)
	if keys != 1 {
		t.Fatalf("失败请求不应保留幂等键=%d", keys)
	}
}

func TestWorkspaceAdminCanCreateAndGrantWithoutInstancePermission(t *testing.T) {
	db, service, _, alice := fixture(t)
	ctx := context.Background()
	if err := db.Model(&model.WorkspaceMember{}).Where("workspace_id = ? AND user_id = ?", spaceAID, aliceUserID).Update("role", "admin").Error; err != nil {
		t.Fatal(err)
	}
	value, err := service.Create(ctx, alice, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "space-admin"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(value.Capabilities, "member:write") {
		t.Fatal("空间管理员缺少应用授权能力")
	}
	if err := service.SetMember(ctx, alice, spaceAID, value.ID, bobUserID, "developer"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, alice, spaceBID, application.CreateInput{Name: "blocked", IdempotencyKey: "cross-space"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("跨空间创建 = %v", err)
	}
}

func TestConcurrentIdempotentCreateUsesDatabaseLock(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	otherAccess, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	other := application.NewService(db, otherAccess, service.Runtimes, service.Builds)
	start := make(chan struct{})
	ids := make(chan string, 2)
	failures := make(chan error, 2)
	var workers sync.WaitGroup
	for _, current := range []*application.Service{service, other} {
		workers.Add(1)
		go func(current *application.Service) {
			defer workers.Done()
			<-start
			value, err := current.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "same"})
			if err != nil {
				failures <- err
			} else {
				ids <- value.ID
			}
		}(current)
	}
	close(start)
	workers.Wait()
	close(failures)
	close(ids)
	for err := range failures {
		t.Fatal(err)
	}
	var first string
	count := 0
	for id := range ids {
		count++
		if first == "" {
			first = id
		} else if id != first {
			t.Fatalf("重复创建不同结果=%s,%s", first, id)
		}
	}
	if count != 2 {
		t.Fatalf("返回数量=%d", count)
	}
	var applications int64
	db.Model(&model.Application{}).Count(&applications)
	if applications != 1 {
		t.Fatalf("实际应用=%d", applications)
	}
}

func TestApplicationListsAndCapabilitiesRespectMembershipAndTokenScope(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	one, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "one", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "two", IdempotencyKey: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, one.ID, aliceUserID, "viewer"); err != nil {
		t.Fatal(err)
	}
	page, err := service.List(ctx, alice, spaceAID, 20, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != one.ID {
		t.Fatalf("authorized list=%#v,%v", page, err)
	}
	if slices.Contains(page.Items[0].Capabilities, "build:write") {
		t.Fatal("viewer不能有写权限")
	}
	if _, err := service.Get(ctx, alice, spaceAID, two.ID, ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unauthorized get=%v", err)
	}
	if _, err := service.Get(ctx, root, spaceBID, one.ID, ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("cross workspace=%v", err)
	}
	page, err = service.List(ctx, root, spaceAID, 1, "")
	if err != nil || page.NextCursor == "" {
		t.Fatalf("page one=%#v,%v", page, err)
	}
	next, err := service.List(ctx, root, spaceAID, 1, page.NextCursor)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == page.Items[0].ID {
		t.Fatalf("page next=%#v,%v", next, err)
	}
	if _, err := service.List(ctx, root, spaceBID, 1, page.NextCursor); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("cross scope cursor=%v", err)
	}
	token := model.AccessToken{UserID: rootUserID, Name: "admin-pat", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	bearer := authorization.Principal{UserID: rootUserID, AuthVersion: 1, TokenID: token.ID}
	page, err = service.List(ctx, bearer, spaceAID, 20, "")
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("PAT 列表应与会话一致=%#v,%v", page, err)
	}
	if !slices.Contains(page.Items[0].Capabilities, "member:write") || !slices.Contains(page.Items[0].Capabilities, "config:write") {
		t.Fatal("管理员 PAT 应具备与会话一致的能力")
	}
	if _, err := service.Create(ctx, bearer, spaceAID, application.CreateInput{Name: "from-pat", IdempotencyKey: "from-pat"}); err != nil {
		t.Fatalf("管理员 PAT 创建应用失败=%v", err)
	}
	aliceToken := model.AccessToken{UserID: aliceUserID, Name: "alice-pat", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&aliceToken).Error; err != nil {
		t.Fatal(err)
	}
	aliceBearer := authorization.Principal{UserID: aliceUserID, AuthVersion: 1, TokenID: aliceToken.ID}
	if _, err := service.Create(ctx, aliceBearer, spaceAID, application.CreateInput{Name: "blocked", IdempotencyKey: "blocked"}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员 PAT 越权创建应用=%v", err)
	}
}

func TestMemberAuthorizationRequiresSpaceAdminAndActiveSameSpaceMember(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, aliceUserID, "maintainer"); err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, alice, spaceAID, app.ID, bobUserID, "viewer"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("maintainer grants=%v", err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, outsiderUserID, "viewer"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("outsider grant=%v", err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, rootUserID, "viewer"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("inherited admin grant=%v", err)
	}
	if err := service.RemoveMember(ctx, root, spaceAID, app.ID, rootUserID); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("inherited admin revoke=%v", err)
	}
	members, err := service.ListMembers(ctx, root, spaceAID, app.ID, 20, "")
	if err != nil || len(members.Items) != 2 {
		t.Fatalf("members=%#v,%v", members, err)
	}
	if err := db.Model(&model.User{}).Where("id = ?", bobUserID).Update("status", model.UserDisabled).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, bobUserID, "viewer"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("disabled grant=%v", err)
	}
	if err := db.Model(&model.User{}).Where("id = ?", aliceUserID).Update("status", model.UserDisabled).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.RemoveMember(ctx, root, spaceAID, app.ID, aliceUserID); err != nil {
		t.Fatalf("disabled user's grant must remain removable: %v", err)
	}
}

func TestAuditFailureRollsBackApplicationAndIdempotencyKey(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	// 在独占 schema 注入审计写失败，验证业务与幂等结果不会先于审计提交。
	if err := db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT test_reject_application_create CHECK (action <> 'application.create')`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "retry"}); err == nil {
		t.Fatal("审计失败时必须拒绝业务变更")
	}
	var applications, keys int64
	if err := db.Model(&model.Application{}).Count(&applications).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.IdempotencyKey{}).Count(&keys).Error; err != nil {
		t.Fatal(err)
	}
	if applications != 0 || keys != 0 {
		t.Fatalf("事务未完整回滚: applications=%d, keys=%d", applications, keys)
	}
	if err := db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT test_reject_application_create`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "retry"}); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRevisionAndArchiveBoundaries(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetMember(ctx, root, spaceAID, app.ID, aliceUserID, "maintainer"); err != nil {
		t.Fatal(err)
	}
	// 应用名创建后不可修改：改名请求被拒绝，且不消耗修订号。
	if _, err := service.Update(ctx, alice, spaceAID, app.ID, application.UpdateInput{Name: "renamed", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("应用名不可修改=%v", err)
	}
	updated, err := service.Update(ctx, alice, spaceAID, app.ID, application.UpdateInput{Name: "gateway", Description: "说明", ExpectedRevision: 1})
	if err != nil || updated.Revision != 2 {
		t.Fatalf("update=%#v,%v", updated, err)
	}
	if _, err := service.Update(ctx, alice, spaceAID, app.ID, application.UpdateInput{Name: "gateway", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale update=%v", err)
	}
	if err := service.Archive(ctx, alice, spaceAID, app.ID, 2); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("maintainer archive=%v", err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale archive=%v", err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, root, spaceAID, app.ID, ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("archived get=%v", err)
	}
	var events int64
	db.Model(&model.AuditEvent{}).Where("application_id = ? AND action IN ?", app.ID, []string{"application.update", "application.archive"}).Count(&events)
	if events != 2 {
		t.Fatalf("write audits=%d", events)
	}
}

// TestArchiveRequiresStoppedRuntime 验证归档前的运行检查：期望运行（或在途部署）
// 的应用拒绝归档——归档后平台停止接口会因活跃状态校验拒绝，工作负载将失控运行；
// 已停止（或从未部署）的应用可正常归档。
func TestArchiveRequiresStoppedRuntime(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	state := func(query string, args ...any) error {
		t.Helper()
		return db.Exec("UPDATE application_runtime_states SET "+query, args...).Error
	}
	insert := "INSERT INTO application_runtime_states(workspace_id, application_id, generation, desired_state, observed_state) VALUES (?, ?, 1, 'RUN', 'PENDING')"
	if err := db.Exec(insert, spaceAID, app.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("运行中的应用可归档=%v", err)
	}
	if err := state("desired_state='STOP', observed_state='UNKNOWN' WHERE application_id = ?", app.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("停止失败且无在途操作的应用可归档=%v", err)
	}
	// 停止完成后（期望 STOP 且无在途操作）允许归档。
	if err := state("desired_state='STOP', observed_state='STOPPED' WHERE application_id = ?", app.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 1); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteArchivedUnusedApplicationPreservesHistoryAndReleasesName(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	const ws = spaceAID
	input := application.CreateInput{Name: "gateway", IdempotencyKey: "original"}
	app, err := service.Create(ctx, root, ws, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Delete(ctx, root, ws, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("活动应用不能删除：%v", err)
	}
	if err := service.Archive(ctx, root, ws, app.ID, 1); err != nil {
		t.Fatal(err)
	}
	page, err := service.ListArchived(ctx, root, ws, 24, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != app.ID || page.Items[0].Revision != 2 || !page.Items[0].DeletionReady {
		t.Fatalf("归档清单：%+v，%v", page, err)
	}
	if _, err := service.ListArchived(ctx, alice, ws, 24, ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员能枚举归档应用：%v", err)
	}
	if _, err := service.Delete(ctx, alice, ws, app.ID, 2); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员能删除归档应用：%v", err)
	}
	if _, err := service.Delete(ctx, root, ws, app.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("旧版本能删除归档应用：%v", err)
	}
	if _, err := service.Delete(ctx, root, ws, app.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Delete(ctx, root, ws, app.ID, 2); err != nil {
		t.Fatalf("重复删除应幂等：%v", err)
	}
	if page, err := service.ListArchived(ctx, root, ws, 24, ""); err != nil || len(page.Items) != 0 {
		t.Fatalf("归档清单仍有已删除应用：%+v，%v", page, err)
	}
	input.IdempotencyKey = "recreated"
	newApp, err := service.Create(ctx, root, ws, input)
	if err != nil || newApp.ID == app.ID {
		t.Fatalf("同名重建：%+v，%v", newApp, err)
	}
	if view, err := service.Get(ctx, root, ws, "", app.Name); err != nil || view.ID != newApp.ID {
		t.Fatalf("同名查找：%+v，%v", view, err)
	}
	var count int64
	if err := db.Model(&model.AuditEvent{}).Where("application_id = ? AND action = ?", app.ID, "application.delete").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("删除审计数 %d，%v", count, err)
	}
}

// TestDeleteReleasesDomainClaimsForNewApps proves that an application's
// global custom-domain reservations are deleted when the application reaches
// status DELETED, so another application can claim the same domain right away
// (uk_application_domain_claims_domain is instance-global). Both deletion
// paths (direct delete and worker cleanup completion) share markDeleted.
func TestDeleteReleasesDomainClaimsForNewApps(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	const domain = "gateway.example.com"
	app, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a global domain claim owned by the app (claims are written by the
	// deployment domain at release acceptance; the row shape mirrors the
	// application_domain_claims baseline columns).
	if err := db.Exec("INSERT INTO application_domain_claims (domain, workspace_id, application_id) VALUES (?, ?, ?)", domain, spaceAID, app.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, spaceAID, app.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Delete(ctx, root, spaceAID, app.ID, 2); err != nil {
		t.Fatal(err)
	}
	var remaining int64
	if err := db.Table("application_domain_claims").Where("workspace_id = ? AND application_id = ?", spaceAID, app.ID).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("删除应用后域名占用未释放: %d", remaining)
	}
	// The freed domain must be claimable by a new application: inserting the
	// same domain for another app would violate the UNIQUE(domain) index while
	// the deleted app's claim leaked.
	other, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "gateway-two", IdempotencyKey: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO application_domain_claims (domain, workspace_id, application_id) VALUES (?, ?, ?)", domain, spaceAID, other.ID).Error; err != nil {
		t.Fatalf("新应用应能认领已删除应用的域名: %v", err)
	}
}

// TestCreateApplicationDeployModes 验证统一应用模型的三种部署方式：空部署方式
// 默认 SOURCE；IMAGE 不允许携带模板；TEMPLATE 必须携带真实存在的模板；非法
// 组合与未知模板被拒绝；部署方式参与幂等指纹；列表与详情回读部署方式。
func TestCreateApplicationDeployModes(t *testing.T) {
	_, service, root, _ := fixture(t)
	ctx := context.Background()
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "bad-mode", IdempotencyKey: "bad-mode", DeployMode: "DOCKER"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知部署方式=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "img-with-template", IdempotencyKey: "img-template", DeployMode: "IMAGE", TemplateID: "postgres"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("镜像部署携带模板=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-empty", IdempotencyKey: "tpl-empty", DeployMode: "TEMPLATE"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("模板部署缺少模板=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-unknown", IdempotencyKey: "tpl-unknown", DeployMode: "TEMPLATE", TemplateID: "not-a-template"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知模板=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "source-with-template", IdempotencyKey: "src-template", TemplateID: "postgres"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("源码部署携带模板=%v", err)
	}

	source, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "src-app", IdempotencyKey: "src"})
	if err != nil || source.DeployMode != model.DeployModeSource || source.TemplateID != "" {
		t.Fatalf("默认部署方式=%#v,%v", source, err)
	}
	image, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "img-app", IdempotencyKey: "img", DeployMode: "IMAGE"})
	if err != nil || image.DeployMode != model.DeployModeImage || image.TemplateID != "" {
		t.Fatalf("镜像部署=%#v,%v", image, err)
	}
	tmpl, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-app", IdempotencyKey: "tpl", DeployMode: "TEMPLATE", TemplateID: "postgres"})
	if err != nil || tmpl.DeployMode != model.DeployModeTemplate || tmpl.TemplateID != "postgres" {
		t.Fatalf("模板部署=%#v,%v", tmpl, err)
	}
	// 相同幂等键但部署方式不同：指纹冲突，不返回已有应用。
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-app", IdempotencyKey: "tpl", DeployMode: "SOURCE"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("部署方式指纹冲突=%v", err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-app", IdempotencyKey: "tpl", DeployMode: "TEMPLATE", TemplateID: "redis"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("模板指纹冲突=%v", err)
	}
	// 幂等重放返回原应用。
	replayed, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-app", IdempotencyKey: "tpl", DeployMode: "TEMPLATE", TemplateID: "postgres"})
	if err != nil || replayed.ID != tmpl.ID {
		t.Fatalf("幂等重放=%#v,%v", replayed, err)
	}

	page, err := service.List(ctx, root, spaceAID, 20, "")
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("列表=%#v,%v", page, err)
	}
	modes := map[string]application.View{}
	for _, item := range page.Items {
		modes[item.Name] = item
	}
	if got := modes["tpl-app"]; got.DeployMode != model.DeployModeTemplate || got.TemplateID != "postgres" {
		t.Fatalf("列表回读模板部署=%#v", got)
	}
	got, err := service.Get(ctx, root, spaceAID, "", "src-app")
	if err != nil || got.DeployMode != model.DeployModeSource || got.TemplateID != "" {
		t.Fatalf("详情回读默认部署方式=%#v,%v", got, err)
	}
	updated, err := service.Update(ctx, root, spaceAID, image.ID, application.UpdateInput{Name: "img-app", Description: "说明", ExpectedRevision: 1})
	if err != nil || updated.DeployMode != model.DeployModeImage {
		t.Fatalf("更新后回读部署方式=%#v,%v", updated, err)
	}
	if _, err := service.Create(ctx, root, spaceAID, application.CreateInput{Name: "tpl-name", IdempotencyKey: "tpl-other-name", DeployMode: "TEMPLATE", TemplateID: " PostgreSQL "}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("模板ID不应允许空白=%v", err)
	}
}

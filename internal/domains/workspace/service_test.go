package workspace_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const (
	rootUserID  = "101"
	aliceUserID = "102"
	bobUserID   = "103"
	firstAppID  = "201"
	secondAppID = "202"
)

func fixture(t *testing.T) (*gorm.DB, *workspace.Service, authorization.Principal, authorization.Principal) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, user := range []model.User{{ID: rootUserID, Username: "root", PasswordHash: "hash", Status: model.UserActive, AuthVersion: 1, InstanceAdmin: true}, {ID: aliceUserID, Username: "alice", PasswordHash: "hash", Status: model.UserActive, AuthVersion: 1}, {ID: bobUserID, Username: "bob", PasswordHash: "hash", Status: model.UserActive, AuthVersion: 1}} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	return db, workspace.NewService(db, access), authorization.Principal{UserID: rootUserID, AuthVersion: 1}, authorization.Principal{UserID: aliceUserID, AuthVersion: 1}
}

func TestCreateWorkspaceRequiresInstanceAdminAndUpdatesUseRevision(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	if _, err := service.Create(ctx, alice, workspace.CreateInput{Name: "空间", Slug: "space"}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通用户创建 = %v", err)
	}
	if _, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "INVALID"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法slug = %v", err)
	}
	value, err := service.Create(ctx, root, workspace.CreateInput{Name: " 空间甲 ", Slug: "space-a", Description: " 说明 "})
	if err != nil {
		t.Fatal(err)
	}
	if value.Name != "空间甲" || value.Description != "说明" || value.Revision != 1 {
		t.Fatalf("创建结果=%#v", value)
	}
	var member model.WorkspaceMember
	if err := db.First(&member, "workspace_id = ? AND user_id = ?", value.ID, root.UserID).Error; err != nil || member.Role != "admin" {
		t.Fatalf("创建者管理员=%#v,%v", member, err)
	}
	// 空间名（slug）创建后不可修改：改名请求被拒绝，且不消耗修订号。
	if _, err := service.Update(ctx, root, value.ID, workspace.UpdateInput{Name: "改名", Slug: "space-b", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("空间名不可修改=%v", err)
	}
	updated, err := service.Update(ctx, root, value.ID, workspace.UpdateInput{Name: "空间乙", Slug: "space-a", Description: "", ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 {
		t.Fatal(updated)
	}
	if _, err := service.Update(ctx, root, value.ID, workspace.UpdateInput{Name: "过期", Slug: "space-a", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期revision=%v", err)
	}
	if _, err := service.Create(ctx, root, workspace.CreateInput{Name: "重复", Slug: "space-a"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复slug=%v", err)
	}
	var audits int64
	if err := db.Model(&model.AuditEvent{}).Count(&audits).Error; err != nil || audits != 2 {
		t.Fatalf("审计=%d,%v", audits, err)
	}
	if err := service.Archive(ctx, root, value.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, root, value.ID, ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("归档Get=%v", err)
	}
}

func TestWorkspaceListsFilterMembershipBearerScopeAndPagination(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	first, err := service.Create(ctx, root, workspace.CreateInput{Name: "甲", Slug: "one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Create(ctx, root, workspace.CreateInput{Name: "乙", Slug: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: first.ID, UserID: alice.UserID, Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Application{ID: firstAppID, WorkspaceID: first.ID, Name: "gateway"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Application{ID: secondAppID, WorkspaceID: second.ID, Name: "gateway"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: first.ID, ApplicationID: firstAppID, UserID: alice.UserID, Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	page, err := service.List(ctx, alice, 20, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != first.ID {
		t.Fatalf("成员过滤=%#v,%v", page, err)
	}
	page, err = service.List(ctx, root, 1, "")
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("第一页=%#v,%v", page, err)
	}
	next, err := service.List(ctx, root, 1, page.NextCursor)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == page.Items[0].ID {
		t.Fatalf("下一页=%#v,%v", next, err)
	}
	if _, err := service.List(ctx, alice, 1, page.NextCursor); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("跨用户游标=%v", err)
	}
	token := model.AccessToken{UserID: root.UserID, Name: "管理员令牌", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	bearer := authorization.Principal{UserID: root.UserID, AuthVersion: 1, TokenID: token.ID}
	page, err = service.List(ctx, bearer, 20, "")
	if err != nil || len(page.Items) != 2 || len(page.Items[0].Capabilities) < 2 {
		t.Fatalf("PAT 应与会话空间视图一致=%#v,%v", page, err)
	}
	if _, err := service.Get(ctx, bearer, second.ID, ""); err != nil {
		t.Fatalf("管理员 PAT Get=%v", err)
	}
	if _, err := service.ListMembers(ctx, bearer, first.ID, 20, ""); err != nil {
		t.Fatalf("管理员 PAT 空间成员管理=%v", err)
	}
	aliceToken := model.AccessToken{UserID: alice.UserID, Name: "普通成员令牌", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&aliceToken).Error; err != nil {
		t.Fatal(err)
	}
	aliceBearer := authorization.Principal{UserID: alice.UserID, AuthVersion: 1, TokenID: aliceToken.ID}
	if _, err := service.ListMembers(ctx, aliceBearer, first.ID, 20, ""); !errors.Is(err, authorization.ErrNotFound) && !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("无权成员 PAT 空间成员管理=%v", err)
	}
}

func TestMemberRemovalDropsApplicationGrantAndProtectsLastAdmin(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	space, err := service.Create(ctx, root, workspace.CreateInput{Name: "甲", Slug: "one"})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{&model.WorkspaceMember{WorkspaceID: space.ID, UserID: aliceUserID, Role: "member"}, &model.Application{ID: firstAppID, WorkspaceID: space.ID, Name: "gateway"}, &model.ApplicationMember{WorkspaceID: space.ID, ApplicationID: firstAppID, UserID: aliceUserID, Role: "viewer"}} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := service.RemoveMember(ctx, root, space.ID, root.UserID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("最后管理员=%v", err)
	}
	if err := service.ChangeMemberRole(ctx, root, space.ID, root.UserID, "member"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("最后管理员降级=%v", err)
	}
	if _, err := service.ListMembers(ctx, alice, space.ID, 20, ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("成员管理=%v", err)
	}
	members, err := service.ListMembers(ctx, root, space.ID, 20, "")
	if err != nil || len(members.Items) != 2 {
		t.Fatalf("成员列表=%#v,%v", members, err)
	}
	for _, member := range members.Items {
		if member.UserID == alice.UserID && (len(member.Applications) != 1 || member.Applications[0].Role != "viewer") {
			t.Fatal(member)
		}
	}
	if err := service.RemoveMember(ctx, root, space.ID, alice.UserID); err != nil {
		t.Fatal(err)
	}
	var grants int64
	db.Model(&model.ApplicationMember{}).Where("user_id = ?", alice.UserID).Count(&grants)
	if grants != 0 {
		t.Fatal("空间移除未清除应用授权")
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: space.ID, UserID: aliceUserID, Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	db.Model(&model.ApplicationMember{}).Where("user_id = ?", alice.UserID).Count(&grants)
	if grants != 0 {
		t.Fatal("重加空间成员不应恢复旧授权")
	}
	var audits int64
	db.Model(&model.AuditEvent{}).Where("action IN ?", []string{"workspace.member.remove", "application.member.remove"}).Count(&audits)
	if audits != 2 {
		t.Fatalf("移除审计=%d", audits)
	}
}

func TestConcurrentDemotionsCannotRemoveBothAdmins(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	space, err := service.Create(ctx, root, workspace.CreateInput{Name: "甲", Slug: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: space.ID, UserID: aliceUserID, Role: "admin"}).Error; err != nil {
		t.Fatal(err)
	}
	// 两个 Access 实例绕开进程锁，验证数据库 workspace 行锁仍保护不变量。
	otherAccess, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	other := workspace.NewService(db, otherAccess)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, entry := range []struct {
		service *workspace.Service
		user    string
	}{{service, rootUserID}, {other, aliceUserID}} {
		workers.Add(1)
		go func(entry struct {
			service *workspace.Service
			user    string
		}) {
			defer workers.Done()
			<-start
			results <- entry.service.ChangeMemberRole(ctx, root, space.ID, entry.user, "member")
		}(entry)
	}
	close(start)
	workers.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, authorization.ErrConflict) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("并发降级成功次数=%d", success)
	}
	var admins int64
	db.Model(&model.WorkspaceMember{}).Where("workspace_id = ? AND role = ?", space.ID, "admin").Count(&admins)
	if admins != 1 {
		t.Fatalf("剩余管理员=%d", admins)
	}
}

// TestWorkspaceCreateRestrictedToInstanceAdminsAndReservedNames 验证：自由建
// 空间已随 SaaS 形态移除，只有全局管理员能创建工作空间；保留名单（kube-system
// 等集群/平台命名空间派生源）对全局管理员同样生效。
func TestWorkspaceCreateRestrictedToInstanceAdminsAndReservedNames(t *testing.T) {
	_, service, root, alice := fixture(t)
	ctx := context.Background()
	if _, err := service.Create(ctx, alice, workspace.CreateInput{Name: "演示空间", Slug: "self-create-1"}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非全局管理员创建应被拒绝: %v", err)
	}
	created, err := service.Create(ctx, root, workspace.CreateInput{Name: "管理员空间", Slug: "admin-ws"})
	if err != nil {
		t.Fatalf("全局管理员创建应可用: %v", err)
	}
	if created.Role != "instance_admin" {
		t.Fatalf("创建者应保留全局管理员角色: %s", created.Role)
	}
	for _, slug := range []string{"kube-system", "yumme-system"} {
		if _, err := service.Create(ctx, root, workspace.CreateInput{Name: "保留测试", Slug: slug}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("保留名 %s 应被拒绝: %v", slug, err)
		}
	}
}

// TestAddMemberDirectlyGrantsExistingActiveUsers 验证空间管理员直接把既有活跃
// 用户加入空间（替代邀请流程）：按用户名或用户 ID 均可；停用/不存在用户返回
// 未找到；重复添加返回冲突；加成员与角色变更审计均带角色元数据。
func TestAddMemberDirectlyGrantsExistingActiveUsers(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	space, err := service.Create(ctx, root, workspace.CreateInput{Name: "甲", Slug: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AddMember(ctx, alice, space.ID, "bob", "member"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("非空间管理员加成员=%v", err)
	}
	if _, err := service.AddMember(ctx, root, space.ID, "bob", "owner"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法角色=%v", err)
	}
	if _, err := service.AddMember(ctx, root, space.ID, "missing-user", "member"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("不存在用户=%v", err)
	}
	if _, err := service.AddMember(ctx, root, space.ID, "999999", "member"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("不存在用户 ID=%v", err)
	}
	member, err := service.AddMember(ctx, root, space.ID, "bob", "member")
	if err != nil || member.UserID != bobUserID || member.Username != "bob" || member.Role != "member" {
		t.Fatalf("按用户名加入=%#v %v", member, err)
	}
	if _, err := service.AddMember(ctx, root, space.ID, "bob", "admin"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("已是成员=%v", err)
	}
	// 按用户 ID 也应能加入；停用用户一律返回未找到。
	if _, err := service.AddMember(ctx, root, space.ID, aliceUserID, "admin"); err != nil {
		t.Fatalf("按用户 ID 加入=%v", err)
	}
	if err := db.Model(&model.User{}).Where("id = ?", aliceUserID).Update("status", model.UserDisabled).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.AddMember(ctx, root, space.ID, aliceUserID, "member"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("停用用户=%v", err)
	}
	var addAudits int64
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND metadata->>'role' = 'member'", "workspace.member.add").Count(&addAudits).Error; err != nil || addAudits != 1 {
		t.Fatalf("加成员审计=%d %v", addAudits, err)
	}
	if err := service.ChangeMemberRole(ctx, root, space.ID, bobUserID, "admin"); err != nil {
		t.Fatal(err)
	}
	var roleAudits int64
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND metadata->>'from_role' = 'member' AND metadata->>'to_role' = 'admin'", "workspace.member.role").Count(&roleAudits).Error; err != nil || roleAudits != 1 {
		t.Fatalf("角色变更审计=%d %v", roleAudits, err)
	}
}

// TestUpdateWritesOperatorToUpdatedBy 验证更新回调把本次操作者写入 updated_by：
// 无条件覆盖写入，不保留上一个操作者（此前 Updates(map) 跳过填充、结构体仅在
// 字段为空时填充，改名成功后行上会一直留创建者）。
func TestUpdateWritesOperatorToUpdatedBy(t *testing.T) {
	db, service, root, alice := fixture(t)
	ctx := context.Background()
	value, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space-a"})
	if err != nil {
		t.Fatal(err)
	}
	var row model.Workspace
	if err := db.First(&row, "id = ?", value.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.UpdatedBy != root.UserID {
		t.Fatalf("创建后 updated_by=%q", row.UpdatedBy)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: value.ID, UserID: alice.UserID, Role: model.WorkspaceAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Update(ctx, alice, value.ID, workspace.UpdateInput{Name: "空间乙", ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&row, "id = ?", value.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.UpdatedBy != alice.UserID {
		t.Fatalf("改名后 updated_by 仍是 %q", row.UpdatedBy)
	}
}

// TestArchiveWorkspaceRequiresAllApplicationsArchived 验证空间归档的应用门槛：
// 存在未归档应用时拒绝（应用归档自身要求停止运行，由此传递保证无失控工作负载），
// 应用全部归档后才能归档空间。
func TestArchiveWorkspaceRequiresAllApplicationsArchived(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	value, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space-a"})
	if err != nil {
		t.Fatal(err)
	}
	app := model.Application{WorkspaceID: value.ID, Name: "gateway", Status: model.ResourceActive, Revision: 1}
	if err := db.Create(&app).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, value.ID, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("未归档应用未阻断空间归档=%v", err)
	}
	if err := db.Model(&model.Application{}).Where("id = ?", app.ID).Update("status", model.ResourceArchived).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, value.ID, 1); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceActiveApplicationCounts(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	emptySpace, err := service.Create(ctx, root, workspace.CreateInput{Name: "空空间", Slug: "empty-ws"})
	if err != nil {
		t.Fatal(err)
	}
	multiSpace, err := service.Create(ctx, root, workspace.CreateInput{Name: "多应用空间", Slug: "multi-ws"})
	if err != nil {
		t.Fatal(err)
	}
	if emptySpace.ActiveApplicationCount != 0 || multiSpace.ActiveApplicationCount != 0 {
		t.Fatalf("new workspaces must report 0 active apps: empty=%d multi=%d", emptySpace.ActiveApplicationCount, multiSpace.ActiveApplicationCount)
	}
	apps := []model.Application{
		{WorkspaceID: multiSpace.ID, Name: "api", Status: model.ResourceActive, Revision: 1},
		{WorkspaceID: multiSpace.ID, Name: "web", Status: model.ResourceActive, Revision: 1},
		{WorkspaceID: multiSpace.ID, Name: "old", Status: model.ResourceArchived, Revision: 1},
	}
	for i := range apps {
		if err := db.Create(&apps[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	page, err := service.List(ctx, root, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int32, len(page.Items))
	for _, item := range page.Items {
		counts[item.ID] = item.ActiveApplicationCount
	}
	if counts[emptySpace.ID] != 0 || counts[multiSpace.ID] != 2 {
		t.Fatalf("unexpected List activeApplicationCount map: %+v", counts)
	}
	gotEmpty, err := service.Get(ctx, root, emptySpace.ID, "")
	if err != nil || gotEmpty.ActiveApplicationCount != 0 {
		t.Fatalf("Get(empty)=%d err=%v", gotEmpty.ActiveApplicationCount, err)
	}
	gotMulti, err := service.Get(ctx, root, multiSpace.ID, "")
	if err != nil || gotMulti.ActiveApplicationCount != 2 {
		t.Fatalf("Get(multi)=%d err=%v", gotMulti.ActiveApplicationCount, err)
	}
	updated, err := service.Update(ctx, root, multiSpace.ID, workspace.UpdateInput{Name: "已更新", ExpectedRevision: 1})
	if err != nil || updated.ActiveApplicationCount != 2 {
		t.Fatalf("Update(multi)=%d err=%v", updated.ActiveApplicationCount, err)
	}
}

type stubSharedVariableCleanup struct {
	calls []string
	err   error
}

func (s *stubSharedVariableCleanup) CleanupArchivedWorkspaceInTx(_ *gorm.DB, workspaceID string) error {
	s.calls = append(s.calls, workspaceID)
	return s.err
}

type stubNotificationCleanup struct {
	calls []string
	err   error
}

func (s *stubNotificationCleanup) RemoveWorkspaceSubscriptionsInTx(_ *gorm.DB, workspaceID string) error {
	s.calls = append(s.calls, workspaceID)
	return s.err
}

func TestArchiveInvokesSharedVariableAndNotificationCleanups(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	created, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space"})
	if err != nil {
		t.Fatal(err)
	}
	sharedStub := &stubSharedVariableCleanup{}
	notificationStub := &stubNotificationCleanup{}
	service.SharedVariableCleanup = sharedStub
	service.NotificationCleanup = notificationStub

	if err := service.Archive(ctx, root, created.ID, 1); err != nil {
		t.Fatal(err)
	}
	if len(sharedStub.calls) != 1 || sharedStub.calls[0] != created.ID {
		t.Fatalf("SharedVariableCleanup 调用 = %#v", sharedStub.calls)
	}
	if len(notificationStub.calls) != 1 || notificationStub.calls[0] != created.ID {
		t.Fatalf("NotificationCleanup 调用 = %#v", notificationStub.calls)
	}
	var row model.Workspace
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ResourceArchived || row.Revision != 2 {
		t.Fatalf("归档结果 = %#v %v", row, err)
	}
}

func TestArchiveRollsBackWhenSharedVariableCleanupFails(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	created, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space"})
	if err != nil {
		t.Fatal(err)
	}
	service.SharedVariableCleanup = &stubSharedVariableCleanup{err: errors.New("清理失败")}
	service.NotificationCleanup = &stubNotificationCleanup{}
	if err := service.Archive(ctx, root, created.ID, 1); err == nil {
		t.Fatal("清理失败必须回滚归档")
	}
	var row model.Workspace
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ResourceActive || row.Revision != 1 {
		t.Fatalf("回滚后空间 = %#v %v", row, err)
	}
}

func TestArchiveRollsBackWhenNotificationCleanupFails(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	created, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space"})
	if err != nil {
		t.Fatal(err)
	}
	// The shared-variable hook runs first; the notification hook must still
	// roll the whole archive back when it fails.
	sharedStub := &stubSharedVariableCleanup{}
	service.SharedVariableCleanup = sharedStub
	service.NotificationCleanup = &stubNotificationCleanup{err: errors.New("通知清理失败")}
	if err := service.Archive(ctx, root, created.ID, 1); err == nil {
		t.Fatal("通知清理失败必须回滚归档")
	}
	if len(sharedStub.calls) != 1 {
		t.Fatalf("共享变量清理未被调用 = %#v", sharedStub.calls)
	}
	var row model.Workspace
	if err := db.First(&row, "id = ?", created.ID).Error; err != nil || row.Status != model.ResourceActive || row.Revision != 1 {
		t.Fatalf("回滚后空间 = %#v %v", row, err)
	}
}

// TestArchiveWithRealSharedVariableCleanup wires the real sharedvar service
// and verifies the archived workspace's variables die inside the transaction.
func TestArchiveWithRealSharedVariableCleanup(t *testing.T) {
	db, service, root, _ := fixture(t)
	ctx := context.Background()
	created, err := service.Create(ctx, root, workspace.CreateInput{Name: "空间", Slug: "space"})
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	sharedVars := sharedvar.NewService(db, service.Access, box)
	service.SharedVariableCleanup = sharedVars
	value := "ws-secret-value"
	if _, err := sharedVars.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: created.ID, Name: "WS_SECRET", Sensitive: true, Value: &value}); err != nil {
		t.Fatal(err)
	}
	if err := service.Archive(ctx, root, created.ID, 1); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Table("shared_variables").Where("scope_type = 'WORKSPACE' AND scope_id = ?", created.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("归档后空间变量残留 = %d %v", count, err)
	}
}

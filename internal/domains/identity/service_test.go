package identity

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

type fixture struct {
	db      *gorm.DB
	service *Service
	access  *authorization.Access
	admin   authorization.Principal
	viewer  authorization.Principal
}

func setup(t *testing.T) fixture {
	t.Helper()
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := service.InitializeAdmin(context.Background(), "root-admin", "a-secure-initial-password")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{
		&model.User{ID: "103", Username: "viewer", PasswordHash: "unused", Status: model.UserActive, AuthVersion: 1},
		&model.Workspace{ID: "201", Name: "测试空间", Slug: "space", Status: model.ResourceActive, Revision: 1},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: admin.ID, Role: model.WorkspaceAdmin},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: model.WorkspaceMemberRole},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "gateway", Status: model.ResourceActive, Revision: 1},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: model.ApplicationViewer},
	} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	return fixture{db: db, service: service, access: access, admin: authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}, viewer: authorization.Principal{UserID: "103", AuthVersion: 1}}
}

func TestInitializeAndAuthenticate(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.service.InitializeAdmin(ctx, "other-admin", "another-secure-password"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复初始化: %v", err)
	}
	user, p, err := f.service.Authenticate(ctx, "ROOT-ADMIN", "a-secure-initial-password")
	if err != nil || user.ID != f.admin.UserID || !p.InstanceAdmin {
		t.Fatalf("登录失败: %#v %v", user, err)
	}
	if _, _, err := f.service.Authenticate(ctx, "root-admin", "wrong-password"); !errors.Is(err, ErrCredentials) {
		t.Fatal(err)
	}
	if _, _, err := f.service.Authenticate(ctx, "unknown", "wrong-password"); !errors.Is(err, ErrCredentials) {
		t.Fatal(err)
	}
	if err := f.service.SetUserStatus(ctx, f.admin, f.admin.UserID, model.UserDisabled); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("最后全局管理员被停用: %v", err)
	}
}

func TestTokenLifecycleRevocationAndOwner(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.service.CreateToken(ctx, f.admin, CreateTokenInput{Name: "   "}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("空名称未被拒绝: %v", err)
	}
	created, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, Name: "viewer-pat"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.service.AuthenticatePAT(ctx, created.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	// Bearer 凭证不能再创建/查看/撤销 PAT 或修改密码。
	if _, err := f.service.CreateToken(ctx, p, CreateTokenInput{Name: "nested"}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer 创建 PAT 未被拒绝: %v", err)
	}
	if err := f.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildRead)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildWrite)
		return err
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("查看者 PAT 越权写构建: %v", err)
	}
	if err := f.service.RevokeToken(ctx, f.admin, created.Token.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("全局管理员能撤销他人凭证: %v", err)
	}
	if err := f.db.Where("application_id = ? AND user_id = ?", "301", f.viewer.UserID).Delete(&model.ApplicationMember{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildRead)
		return err
	}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("撤权后仍可读: %v", err)
	}
	if err := f.service.RevokeToken(ctx, f.viewer, created.Token.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AuthenticatePAT(ctx, created.Plaintext, "https://example.test/api"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("撤销凭证仍可用: %v", err)
	}
}

func TestUserDisableAndPasswordChangeInvalidateCredentials(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	created, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Name: "read-only", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.SetUserStatus(ctx, f.admin, f.viewer.UserID, model.UserDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Current(ctx, f.viewer); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("停用会话未失效: %v", err)
	}
	if _, err := f.service.AuthenticatePAT(ctx, created.Plaintext, "https://example.test/api"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("停用令牌未失效: %v", err)
	}
	if err := f.service.ChangePassword(ctx, f.admin, "a-secure-initial-password", "the-new-secure-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Current(ctx, f.admin); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("旧身份版本未失效: %v", err)
	}
	if _, _, err := f.service.Authenticate(ctx, "root-admin", "the-new-secure-password"); err != nil {
		t.Fatal(err)
	}
}

// TestCreateUserProvisionsUnactivatedAccountWithOneTimeActivation 验证全局
// 管理员建号流程：新账号无密码（password_hash IS NULL）且登录被拒；一次性
// 激活令牌（ym_act_）并发消费只有一个成功、消费后令牌行被删除；激活前登录
// 走常数时间拒绝路径，激活后可用新密码登录；创建与激活各留一条审计。
func TestCreateUserProvisionsUnactivatedAccountWithOneTimeActivation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.service.CreateUser(ctx, f.viewer, "no-permission", false); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非全局管理员建用户未被拒绝: %v", err)
	}
	if _, err := f.service.CreateUser(ctx, f.admin, "INVALID NAME", false); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法用户名未被拒绝: %v", err)
	}
	created, err := f.service.CreateUser(ctx, f.admin, "New-Person", false)
	if err != nil {
		t.Fatal(err)
	}
	if created.User.Username != "new-person" || created.User.Status != model.UserActive || created.User.InstanceAdmin {
		t.Fatalf("创建结果=%#v", created.User)
	}
	if !strings.HasPrefix(created.ActivationToken, "ym_act_") {
		t.Fatalf("激活令牌前缀=%q", created.ActivationToken)
	}
	var row model.User
	if err := f.db.First(&row, "id = ?", created.User.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.PasswordHash != "" {
		t.Fatalf("新账号必须无密码: %q", row.PasswordHash)
	}
	if _, _, err := f.service.Authenticate(ctx, "new-person", "any-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("未激活账号可登录: %v", err)
	}
	// Guard against passwordless accounts ever matching a timing dummy hash.
	if _, _, err := f.service.Authenticate(ctx, "new-person", "timing-only-invalid-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("unactivated account matched dummy password: %v", err)
	}
	if _, _, err := f.service.Authenticate(ctx, "new-person", ""); !errors.Is(err, ErrCredentials) {
		t.Fatalf("unactivated account accepted empty password: %v", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.service.CompletePasswordSetup(ctx, created.ActivationToken, "a-brand-new-password")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("激活令牌消费成功%d次", winners)
	}
	var tokens int64
	if err := f.db.Model(&model.OneTimeToken{}).Where("target_id = ?", created.User.ID).Count(&tokens).Error; err != nil || tokens != 0 {
		t.Fatalf("消费后未删除令牌行: %d %v", tokens, err)
	}
	if _, err := f.service.CompletePasswordSetup(ctx, created.ActivationToken, "replayed-password"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("激活令牌重放未被拒绝: %v", err)
	}
	if _, _, err := f.service.Authenticate(ctx, "new-person", "any-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("任意密码仍可登录: %v", err)
	}
	if _, _, err := f.service.Authenticate(ctx, "new-person", "a-brand-new-password"); err != nil {
		t.Fatal(err)
	}
	var createAudits, activateAudits int64
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ? AND metadata->>'username' = 'new-person'", "instance.user.create", created.User.ID).Count(&createAudits).Error; err != nil || createAudits != 1 {
		t.Fatalf("创建审计=%d %v", createAudits, err)
	}
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "account.activate", created.User.ID).Count(&activateAudits).Error; err != nil || activateAudits != 1 {
		t.Fatalf("激活审计=%d %v", activateAudits, err)
	}
	// 同名账号唯一：重复创建返回冲突。
	if _, err := f.service.CreateUser(ctx, f.admin, "new-person", false); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复用户名: %v", err)
	}
}

// TestPasswordResetUsesUnifiedOneTimeTokens 验证重设令牌迁移到 one_time_tokens：
// 重发令牌撤销旧令牌（旧令牌不可消费），统一入口可消费 PASSWORD_RESET 与
// USER_ACTIVATE 两种令牌。
func TestPasswordResetUsesUnifiedOneTimeTokens(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	first, err := f.service.CreatePasswordReset(ctx, f.admin, f.viewer.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, "ym_reset_") {
		t.Fatalf("重设令牌前缀=%q", first)
	}
	second, err := f.service.CreatePasswordReset(ctx, f.admin, f.viewer.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.CompletePasswordReset(ctx, first, "first-secure-password"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("旧重设令牌未失效: %v", err)
	}
	if _, err := f.service.CompletePasswordSetup(ctx, second, "second-secure-password"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Authenticate(ctx, "viewer", "second-secure-password"); err != nil {
		t.Fatal(err)
	}
	// 停用账号不能消费令牌完成重设。
	created, err := f.service.CreateUser(ctx, f.admin, "disabled-target", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.SetUserStatus(ctx, f.admin, created.User.ID, model.UserDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CompletePasswordSetup(ctx, created.ActivationToken, "never-usable-password"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("停用账号消费激活令牌: %v", err)
	}
}

// TestPruneExpiredTokens 验证后台清理删除过期、已消费、已撤销的一次性令牌，
// 保留仍然可用的令牌。
func TestPruneExpiredTokens(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	created, err := f.service.CreateUser(ctx, f.admin, "prune-target", false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	consumedAt := now.Add(-time.Hour)
	revokedAt := now.Add(-2 * time.Hour)
	hash := strings.Repeat("ab", 32)
	seeded := []model.OneTimeToken{
		{Purpose: model.TokenPurposePasswordReset, TargetID: f.viewer.UserID, TokenHash: hash, ExpiresAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)},
		{Purpose: model.TokenPurposePasswordReset, TargetID: f.viewer.UserID, TokenHash: strings.Repeat("cd", 32), ExpiresAt: now.Add(time.Hour), ConsumedAt: &consumedAt, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)},
		{Purpose: model.TokenPurposeUserActivate, TargetID: created.User.ID, TokenHash: strings.Repeat("ef", 32), ExpiresAt: now.Add(time.Hour), RevokedAt: &revokedAt, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)},
	}
	for i := range seeded {
		if err := f.db.Create(&seeded[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	removed, err := f.service.PruneExpiredTokens(ctx, now)
	if err != nil || removed != 3 {
		t.Fatalf("清理数量=%d %v", removed, err)
	}
	var remaining int64
	if err := f.db.Model(&model.OneTimeToken{}).Where("target_id IN ?", []string{f.viewer.UserID, created.User.ID}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	// 只剩 CreateUser 发出的、仍可用的激活令牌。
	if remaining != 1 {
		t.Fatalf("存活令牌数=%d", remaining)
	}
}

func TestPasswordResetSingleUseAndImmediateInvalidation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	plain, err := f.service.CreatePasswordReset(ctx, f.admin, f.admin.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Current(ctx, f.admin); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("发起重设未即时失效: %v", err)
	}
	if err := f.service.CompletePasswordReset(ctx, plain, "reset-secure-password"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.CompletePasswordReset(ctx, plain, "another-secure-password"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("重设重复消费: %v", err)
	}
	if _, _, err := f.service.Authenticate(ctx, "root-admin", "reset-secure-password"); err != nil {
		t.Fatal(err)
	}
}

func TestSetUserInstanceAdminAndRealtimePermissions(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	// 非全局管理员、未认证、无效/不存在用户及取消最后一位全局管理员均被拒绝。
	if err := f.service.SetUserInstanceAdmin(ctx, f.viewer, f.viewer.UserID, true); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员提权未被拒绝: %v", err)
	}
	if err := f.service.SetUserInstanceAdmin(ctx, authorization.Principal{}, f.viewer.UserID, true); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("匿名请求未被拒绝: %v", err)
	}
	if err := f.service.SetUserInstanceAdmin(ctx, f.admin, "not-a-number", true); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("非法用户 ID 错误码: %v", err)
	}
	if err := f.service.SetUserInstanceAdmin(ctx, f.admin, "999999", true); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("不存在用户错误码: %v", err)
	}
	if err := f.service.SetUserInstanceAdmin(ctx, f.admin, f.admin.UserID, false); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("取消最后一位全局管理员未返回冲突: %v", err)
	}

	// A PAT minted before promotion carries only non-platform scopes and must
	// not escalate when the user becomes an instance admin.
	created, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Name: "member-pat"})
	if err != nil {
		t.Fatal(err)
	}
	memberPAT, err := f.service.AuthenticatePAT(ctx, created.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ListUsers(ctx, memberPAT); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员 PAT 不应具备全局管理权限: %v", err)
	}

	adminCreated, err := f.service.CreateToken(ctx, f.admin, CreateTokenInput{Name: "admin-platform-read-pat", Scopes: []string{authscope.ScopePlatformRead}})
	if err != nil {
		t.Fatal(err)
	}
	adminPAT, err := f.service.AuthenticatePAT(ctx, adminCreated.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}

	if err := f.service.SetUserInstanceAdmin(ctx, f.admin, f.viewer.UserID, true); err != nil {
		t.Fatalf("授予全局管理员失败: %v", err)
	}
	// 幂等重复授予成功。
	if err := f.service.SetUserInstanceAdmin(ctx, f.admin, f.viewer.UserID, true); err != nil {
		t.Fatalf("幂等授予失败: %v", err)
	}
	if _, err := f.service.ListUsers(ctx, memberPAT); !errors.Is(err, authorization.ErrScopeDenied) {
		t.Fatalf("提权后既有无 platform:read PAT 不应越权访问全局用户列表: %v", err)
	}
	users, err := f.service.ListUsers(ctx, f.viewer)
	if err != nil || len(users) < 2 {
		t.Fatalf("提权后会话未实时获得全局权限: users=%d err=%v", len(users), err)
	}
	promotedCreated, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Name: "viewer-platform-read-pat", Scopes: []string{authscope.ScopePlatformRead}})
	if err != nil {
		t.Fatalf("提权后签发 platform:read PAT 失败: %v", err)
	}
	promotedPAT, err := f.service.AuthenticatePAT(ctx, promotedCreated.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if users, err := f.service.ListUsers(ctx, promotedPAT); err != nil || len(users) < 2 {
		t.Fatalf("提权后新签发 platform:read PAT 无法访问全局用户列表: users=%d err=%v", len(users), err)
	}
	var auditCount int64
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "instance.user.admin", f.viewer.UserID).Count(&auditCount).Error; err != nil || auditCount != 1 {
		t.Fatalf("审计记录异常: count=%d err=%v", auditCount, err)
	}

	// 存在两位正常状态的全局管理员时，可取消原管理员身份；被取消者立即失去全局权限但会话仍有效。
	if err := f.service.SetUserInstanceAdmin(ctx, f.viewer, f.admin.UserID, false); err != nil {
		t.Fatalf("取消全局管理员失败: %v", err)
	}
	if _, err := f.service.ListUsers(ctx, f.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("取消身份后仍可访问全局用户列表: %v", err)
	}
	if _, err := f.service.ListUsers(ctx, adminPAT); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("取消身份后原 platform:read PAT 仍可访问全局用户列表: %v", err)
	}
	currentAdmin, err := f.service.Current(ctx, f.admin)
	if err != nil || currentAdmin.InstanceAdmin {
		t.Fatalf("取消身份后会话未保留或身份未更新: %+v %v", currentAdmin, err)
	}

	// 新任唯一全局管理员再次受到最后一位保护。
	if err := f.service.SetUserInstanceAdmin(ctx, f.viewer, f.viewer.UserID, false); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("新任最后一位全局管理员被降级: %v", err)
	}
	if err := f.service.SetUserStatus(ctx, f.viewer, f.viewer.UserID, model.UserDisabled); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("新任最后一位全局管理员被停用: %v", err)
	}
}

func TestHierarchicalPATBoundaries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	// Default PAT uses read-only scopes even for an instance admin.
	roCreated, err := f.service.CreateToken(ctx, f.admin, CreateTokenInput{Name: "admin-ro"})
	if err != nil {
		t.Fatal(err)
	}
	if len(roCreated.Token.Scopes) != 2 || roCreated.Token.Scopes[0] != authscope.ScopeWorkspaceRead || roCreated.Token.Scopes[1] != authscope.ScopeAppRead {
		t.Fatalf("expected default PAT to be read-only: %+v", roCreated.Token)
	}
	listed, err := f.service.ListTokens(ctx, f.admin)
	if err != nil || len(listed) != 1 || len(listed[0].Scopes) != 2 {
		t.Fatalf("expected ListTokens to preserve scopes: %+v %v", listed, err)
	}
	var roAuditCount int64
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ? AND metadata->'scopes' = '[\"workspace:read\",\"app:read\"]'::jsonb", "account.token.create", roCreated.Token.ID).Count(&roAuditCount).Error; err != nil || roAuditCount != 1 {
		t.Fatalf("read-only PAT audit mismatch: count=%d err=%v", roAuditCount, err)
	}
	roPrincipal, err := f.service.AuthenticatePAT(ctx, roCreated.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if !roPrincipal.InstanceAdmin || roPrincipal.HasScope(authscope.ScopeAppDeploy) || roPrincipal.HasScope(authscope.ScopePlatformRead) {
		t.Fatalf("unexpected read-only principal: %+v", roPrincipal)
	}
	if err := f.access.Do(ctx, roPrincipal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildRead); err != nil {
			return err
		}
		if _, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildWrite); !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("read-only PAT allowed BuildWrite: %v", err)
		}
		if _, _, err := f.access.Application(tx, current, "201", "301", authorization.ConfigWrite); !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("read-only PAT allowed ConfigWrite: %v", err)
		}
		if err := f.access.RequireInstance(current); !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("read-only admin PAT allowed RequireInstance: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("read-only PAT BuildRead failed: %v", err)
	}

	// Non-admin cannot mint platform scopes.
	if _, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Name: "viewer-platform", Scopes: []string{authscope.ScopePlatformRead}}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("non-admin minted platform PAT: %v", err)
	}

	// CI/CD token can deploy but cannot manage app, config, or platform.
	ciCreated, err := f.service.CreateToken(ctx, f.admin, CreateTokenInput{Name: "admin-ci", Scopes: []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopeAppDeploy}})
	if err != nil {
		t.Fatal(err)
	}
	ciPrincipal, err := f.service.AuthenticatePAT(ctx, ciCreated.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.access.Do(ctx, ciPrincipal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildWrite); err != nil {
			return err
		}
		if _, _, err := f.access.Application(tx, current, "201", "301", authorization.ConfigWrite); !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("CI PAT allowed ConfigWrite: %v", err)
		}
		if err := f.access.RequireInstance(current); !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("CI PAT allowed RequireInstance: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("CI PAT BuildWrite failed: %v", err)
	}

	// Admin full workspace+app PAT still cannot perform platform:write.
	devCreated, err := f.service.CreateToken(ctx, f.admin, CreateTokenInput{Name: "admin-ws-app", Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}})
	if err != nil {
		t.Fatal(err)
	}
	devPrincipal, err := f.service.AuthenticatePAT(ctx, devCreated.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.access.RequireInstance(devPrincipal); !errors.Is(err, authorization.ErrScopeDenied) {
		t.Fatalf("workspace+app admin PAT allowed platform:write: %v", err)
	}

	// Viewer full workspace+app PAT still cannot exceed the viewer role.
	viewerRW, err := f.service.CreateToken(ctx, f.viewer, CreateTokenInput{Name: "viewer-rw", Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}})
	if err != nil {
		t.Fatal(err)
	}
	viewerPrincipal, err := f.service.AuthenticatePAT(ctx, viewerRW.Plaintext, "https://example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	if !viewerPrincipal.HasScope(authscope.ScopeAppDeploy) {
		t.Fatalf("expected viewer PAT to carry app:deploy scope: %+v", viewerPrincipal)
	}
	if err := f.access.Do(ctx, viewerPrincipal, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := f.access.Application(tx, current, "201", "301", authorization.BuildWrite)
		return err
	}); !errors.Is(err, authorization.ErrNotFound) || errors.Is(err, authorization.ErrScopeDenied) {
		t.Fatalf("viewer write PAT should fail role check with ErrNotFound, got %v", err)
	}
}

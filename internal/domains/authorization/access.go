package authorization

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// authAdvisoryLockKey is the dedicated 64-bit PostgreSQL advisory-lock key
// ("yumme\x01") shared by every yumme-server replica. Authorization mutations
// and reads serialize process-independently through it, so a revocation
// committed on one replica can no longer be followed by operations that use
// the old role on any replica.
const authAdvisoryLockKey int64 = 0x79756d6d6501

// acquireAuthLock takes a transaction-scoped advisory lock on
// authAdvisoryLockKey inside the caller's transaction; the lock releases
// automatically on commit or rollback and never leaks across requests.
// PG-specific: pg_advisory_xact_lock / pg_advisory_xact_lock_shared are
// PostgreSQL-only capabilities. Every caller acquires at transaction start
// in the same order, so cross-replica waits cannot deadlock.
// MySQL alternative: GET_LOCK (session-scoped, needs an explicit release on
// the same connection) or row-level FOR SHARE / FOR UPDATE locking on the
// authorization fact rows.
func acquireAuthLock(tx *gorm.DB, exclusive bool) error {
	if exclusive {
		return tx.Exec("SELECT pg_advisory_xact_lock(?)", authAdvisoryLockKey).Error
	}
	return tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", authAdvisoryLockKey).Error
}

// Access serializes authorization mutations and business authorization
// against them across all yumme-server replicas using a transaction-scoped
// PostgreSQL advisory lock (see acquireAuthLock), so a revocation commit is
// never followed by operations that still use the old role.
// verifierMu only guards process-local startup wiring of oauthVerifier.
type Access struct {
	DB            *gorm.DB
	Policy        *Policy
	verifierMu    sync.RWMutex
	oauthVerifier func(*gorm.DB, Principal) (Principal, error)
}

func NewAccess(db *gorm.DB) (*Access, error) {
	policy, err := NewPolicy()
	if err != nil {
		return nil, err
	}
	return &Access{DB: db, Policy: policy}, nil
}

// SetOAuthVerifier 只在控制面装配时注入可信协议模块，未注入时OAuth身份失败关闭。
func (a *Access) SetOAuthVerifier(verifier func(*gorm.DB, Principal) (Principal, error)) {
	a.verifierMu.Lock()
	defer a.verifierMu.Unlock()
	a.oauthVerifier = verifier
}

// Do 将身份复核、授权、业务写入和审计放在同一事务中。
// exclusive 用于成员、用户、凭证等权限事实的变更；互斥由事务内
// 的 PostgreSQL advisory lock 跨副本保证。
func (a *Access) Do(ctx context.Context, supplied Principal, exclusive bool, fn func(*gorm.DB, Principal) error) error {
	return a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize replica-wide before refreshing authorization facts:
		// shared readers coexist, exclusive mutations wait for all of them.
		if err := acquireAuthLock(tx, exclusive); err != nil {
			return err
		}
		current, err := a.Refresh(tx, supplied)
		if err != nil {
			return err
		}
		// 操作者写入上下文：写路径回调据此填充 created_by/updated_by。
		return fn(tx.WithContext(store.WithActor(tx.Statement.Context, current.UserID)), current)
	})
}

// DoInTx 在已有业务事务内复核权限；调用方在回调中提交，不额外占用连接。
// 适用于有界文件传输最终提交：共享 advisory lock 挂在调用方事务上，
// 长传输阶段不持锁，提交时才与其他副本的授权变更互斥。
func (a *Access) DoInTx(ctx context.Context, supplied Principal, tx *gorm.DB, fn func(*gorm.DB, Principal) error) error {
	// Shared lock in the caller's transaction keeps this commit ordered
	// against replica-wide authorization mutations; it releases when the
	// caller's transaction commits or rolls back.
	if err := acquireAuthLock(tx, false); err != nil {
		return err
	}
	current, err := a.Refresh(tx.WithContext(ctx), supplied)
	if err != nil {
		return err
	}
	tx = tx.WithContext(store.WithActor(ctx, current.UserID))
	return fn(tx.WithContext(ctx), current)
}

// Authorize validates the principal and runs an authorization-only callback
// inside a short shared-advisory-lock transaction, releasing the lock and the
// DB transaction before returning so callers can run external I/O (object-store
// streams, observability writes) safely outside both.
func (a *Access) Authorize(ctx context.Context, supplied Principal, fn func(*gorm.DB, Principal) error) error {
	return a.Do(ctx, supplied, false, fn)
}

// PublicMutation 仅供初始化、邀请消费、密码重设等持有专用凭证的入口使用。
// 调用方仍须在事务内检查一次性凭证，不能用它绕开已登录操作的授权。
func (a *Access) PublicMutation(ctx context.Context, fn func(*gorm.DB) error) error {
	return a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Exclusive lock: public-credential flows mutate authorization facts
		// (users, tokens) just like authenticated exclusive mutations do.
		if err := acquireAuthLock(tx, true); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (a *Access) Refresh(tx *gorm.DB, supplied Principal) (Principal, error) {
	if !store.ValidID(supplied.UserID) {
		return Principal{}, ErrUnauthenticated
	}
	var user model.User
	if err := tx.First(&user, "id = ?", supplied.UserID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{}, err
	}
	if user.Status != model.UserActive || user.AuthVersion != supplied.AuthVersion {
		return Principal{}, ErrUnauthenticated
	}
	current := Principal{UserID: user.ID, AuthVersion: user.AuthVersion, InstanceAdmin: user.InstanceAdmin}
	if supplied.AuthKind == "oauth" {
		a.verifierMu.RLock()
		verifier := a.oauthVerifier
		a.verifierMu.RUnlock()
		if verifier == nil || supplied.OAuthGrantID == "" || supplied.OAuthTokenSignature == "" || supplied.Audience == "" {
			return Principal{}, ErrUnauthenticated
		}
		verified, err := verifier(tx, supplied)
		if err != nil {
			return Principal{}, err
		}
		if verified.UserID != user.ID || verified.AuthVersion != user.AuthVersion || verified.AuthKind != "oauth" || verified.OAuthGrantID != supplied.OAuthGrantID || verified.OAuthTokenSignature != supplied.OAuthTokenSignature || verified.Audience != supplied.Audience {
			return Principal{}, ErrUnauthenticated
		}
		verified.InstanceAdmin = user.InstanceAdmin
		return verified, nil
	}
	if supplied.AuthKind != "" && supplied.AuthKind != "pat" {
		return Principal{}, ErrUnauthenticated
	}
	if supplied.IsBearer() {
		var token model.AccessToken
		if err := tx.First(&token, "id = ? AND user_id = ?", supplied.TokenID, user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return Principal{}, ErrUnauthenticated
			}
			return Principal{}, err
		}
		if token.RevokedAt != nil || !token.ExpiresAt.After(time.Now()) || token.AuthVersion != user.AuthVersion {
			return Principal{}, ErrUnauthenticated
		}
		current.TokenID, current.Audience = token.ID, supplied.Audience
	}
	return current, nil
}

func (a *Access) RequireInstance(principal Principal) error {
	if !principal.InstanceAdmin {
		return ErrDenied
	}
	return nil
}

func (a *Access) WorkspaceRole(tx *gorm.DB, principal Principal, workspaceID string) (string, error) {
	if !store.ValidID(workspaceID) {
		return "", ErrNotFound
	}
	var workspace model.Workspace
	if err := tx.First(&workspace, "id = ? AND status = ?", workspaceID, model.ResourceActive).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrNotFound
		}
		return "", err
	}
	if principal.InstanceAdmin {
		return "instance_admin", nil
	}
	var member model.WorkspaceMember
	if err := tx.First(&member, "workspace_id = ? AND user_id = ?", workspaceID, principal.UserID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrNotFound
		}
		return "", err
	}
	if member.Role == model.WorkspaceAdmin {
		return "workspace_admin", nil
	}
	return "member", nil
}

func (a *Access) RequireWorkspaceAdmin(tx *gorm.DB, principal Principal, workspaceID string) error {
	role, err := a.WorkspaceRole(tx, principal, workspaceID)
	if err != nil {
		return err
	}
	if role != "workspace_admin" && role != "instance_admin" {
		return ErrDenied
	}
	return nil
}

func (a *Access) Application(tx *gorm.DB, principal Principal, workspaceID, applicationID string, action Action) (model.Application, string, error) {
	var application model.Application
	if !store.ValidID(workspaceID) || !store.ValidID(applicationID) {
		return application, "", ErrNotFound
	}
	if err := tx.First(&application, "id = ? AND workspace_id = ? AND status = ?", applicationID, workspaceID, model.ResourceActive).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return application, "", ErrNotFound
		}
		return application, "", err
	}
	role, err := a.WorkspaceRole(tx, principal, workspaceID)
	if err != nil {
		return application, "", err
	}
	if role == "member" {
		var member model.ApplicationMember
		if err := tx.First(&member, "workspace_id = ? AND application_id = ? AND user_id = ?", workspaceID, applicationID, principal.UserID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return application, "", ErrNotFound
			}
			return application, "", err
		}
		role = member.Role
	}
	if !a.Policy.Allows(role, action) {
		return application, role, ErrNotFound
	}
	return application, role, nil
}

// ApplicationQuery 在数据库查询阶段过滤归属；不能查询全部业务数据后在前端隐藏。
func (a *Access) ApplicationQuery(tx *gorm.DB, principal Principal, workspaceID string) (*gorm.DB, error) {
	role, err := a.WorkspaceRole(tx, principal, workspaceID)
	if err != nil {
		return nil, err
	}
	query := tx.Model(&model.Application{}).Where("applications.workspace_id = ? AND applications.status = ?", workspaceID, model.ResourceActive)
	if role == "member" {
		query = query.Where("EXISTS (SELECT 1 FROM application_members am WHERE am.application_id = applications.id AND am.workspace_id = applications.workspace_id AND am.user_id = ?)", principal.UserID)
	}
	return query, nil
}

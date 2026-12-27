package authorization

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

// Access executes each authorized request in its own database transaction with
// a fresh authorization-fact lookup (Refresh) and no global advisory lock, so
// concurrent requests across workspaces never block each other and committed
// revocations take effect immediately for all subsequent transactions.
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

// Do runs identity refresh, authorization, business writes, and audit logging
// inside a single database transaction without acquiring a global advisory lock.
// The exclusive parameter is retained for signature stability and ignored;
// committed authorization changes take effect immediately for all subsequent
// transactions.
func (a *Access) Do(ctx context.Context, supplied Principal, exclusive bool, fn func(*gorm.DB, Principal) error) error {
	_ = exclusive
	return a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := a.Refresh(tx, supplied)
		if err != nil {
			return err
		}
		// Attach the verified actor to the transaction context so callbacks
		// populate created_by/updated_by.
		return fn(tx.WithContext(store.WithActor(tx.Statement.Context, current.UserID)), current)
	})
}

// DoInTx refreshes authorization facts inside the caller's existing database
// transaction without opening an extra connection or acquiring a global
// advisory lock. It is suited for bounded upload finalization where the caller
// owns the commit boundary.
func (a *Access) DoInTx(ctx context.Context, supplied Principal, tx *gorm.DB, fn func(*gorm.DB, Principal) error) error {
	current, err := a.Refresh(tx.WithContext(ctx), supplied)
	if err != nil {
		return err
	}
	tx = tx.WithContext(store.WithActor(ctx, current.UserID))
	return fn(tx.WithContext(ctx), current)
}

// Authorize validates the principal and runs an authorization-only callback
// inside a short database transaction without acquiring a global advisory lock,
// releasing the transaction before returning so callers can run external I/O
// (object-store streams, observability writes) safely outside it.
func (a *Access) Authorize(ctx context.Context, supplied Principal, fn func(*gorm.DB, Principal) error) error {
	return a.Do(ctx, supplied, false, fn)
}

// PublicMutation runs a database transaction for public-credential entrypoints
// (initialization, invite acceptance, password reset) without acquiring a
// global advisory lock. Callers must still verify one-time credentials inside
// the transaction and must not use it to bypass authenticated authorization.
func (a *Access) PublicMutation(ctx context.Context, fn func(*gorm.DB) error) error {
	return a.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
		scopes, err := authscope.Canonicalize(token.Scopes)
		if err != nil {
			return Principal{}, ErrUnauthenticated
		}
		current.Scopes = scopes
		current.TokenID, current.Audience = token.ID, supplied.Audience
	}
	return current, nil
}

// RequireInstance checks global administrator membership and platform:write
// credential scope (fail-closed default for platform mutations).
func (a *Access) RequireInstance(principal Principal) error {
	return a.RequireInstanceScope(principal, authscope.ScopePlatformWrite)
}

// RequireInstanceRead checks global administrator membership and platform:read
// credential scope for platform read endpoints.
func (a *Access) RequireInstanceRead(principal Principal) error {
	return a.RequireInstanceScope(principal, authscope.ScopePlatformRead)
}

// RequireInstanceScope checks global administrator membership followed by the
// required bearer credential scope.
func (a *Access) RequireInstanceScope(principal Principal, requiredScope string) error {
	if !principal.InstanceAdmin {
		return ErrDenied
	}
	if !principal.HasScope(requiredScope) {
		return ScopeDeniedError{Required: requiredScope}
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

// RequireWorkspaceAdmin checks workspace administrator membership and
// workspace:write credential scope (fail-closed default for mutations).
func (a *Access) RequireWorkspaceAdmin(tx *gorm.DB, principal Principal, workspaceID string) error {
	return a.RequireWorkspaceAdminScope(tx, principal, workspaceID, authscope.ScopeWorkspaceWrite)
}

// RequireWorkspaceAdminRead checks workspace administrator membership and
// workspace:read credential scope for workspace admin read endpoints.
func (a *Access) RequireWorkspaceAdminRead(tx *gorm.DB, principal Principal, workspaceID string) error {
	return a.RequireWorkspaceAdminScope(tx, principal, workspaceID, authscope.ScopeWorkspaceRead)
}

// RequireWorkspaceAdminScope checks workspace administrator membership
// followed by the required bearer credential scope.
func (a *Access) RequireWorkspaceAdminScope(tx *gorm.DB, principal Principal, workspaceID, requiredScope string) error {
	role, err := a.WorkspaceRole(tx, principal, workspaceID)
	if err != nil {
		return err
	}
	if role != "workspace_admin" && role != "instance_admin" {
		return ErrDenied
	}
	if !principal.HasScope(requiredScope) {
		return ScopeDeniedError{Required: requiredScope}
	}
	return nil
}

func (a *Access) Application(tx *gorm.DB, principal Principal, workspaceID, applicationID string, action Action) (model.Application, string, error) {
	return a.ApplicationWithScope(tx, principal, workspaceID, applicationID, action, ScopeForAction(action))
}

// ApplicationWithScope enforces resource existence, membership, and RBAC role
// before checking the bearer credential's required scope so unauthorized users
// continue to receive ErrNotFound while under-scoped credentials get 403.
func (a *Access) ApplicationWithScope(tx *gorm.DB, principal Principal, workspaceID, applicationID string, action Action, requiredScope string) (model.Application, string, error) {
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
	if !principal.HasScope(requiredScope) {
		return application, role, ScopeDeniedError{Required: requiredScope}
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

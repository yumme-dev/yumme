package identity

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var usernamePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,62}$`)
var ErrCredentials = errors.New("账号或密码错误")

// Service 不依赖 HTTP、Cookie 或 MCP，实现统一身份与凭证生命周期。
type Service struct {
	DB        *gorm.DB
	Access    *authorization.Access
	dummyHash string
	// keys 是联系方式加密使用的密钥环，由 EnableContacts 注入；未注入时联系方式方法一律拒绝。
	keys *store.InstanceKeyring
}

func NewService(db *gorm.DB, access *authorization.Access) (*Service, error) {
	// Generate a per-process random dummy hash for constant-time rejection of
	// unknown or passwordless accounts.
	randomDummy, err := security.NewToken("dummy_")
	if err != nil {
		return nil, err
	}
	dummy, err := security.HashPassword(randomDummy)
	if err != nil {
		return nil, err
	}
	return &Service{DB: db, Access: access, dummyHash: dummy}, nil
}

func normalizeUsername(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !usernamePattern.MatchString(value) {
		return "", fmt.Errorf("%w: 用户名需以小写字母开头，使用字母、数字、点、下划线或连字符，最长63字符", authorization.ErrInvalid)
	}
	return value, nil
}

func view(user model.User) UserView {
	return UserView{ID: user.ID, Username: user.Username, Status: user.Status, InstanceAdmin: user.InstanceAdmin, AuthVersion: user.AuthVersion}
}

func principal(user model.User) authorization.Principal {
	return authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion, InstanceAdmin: user.InstanceAdmin}
}

// userConflict maps the users.username unique constraint violation to the
// business conflict error; every other failure is returned unchanged.
func userConflict(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" && pgError.ConstraintName == "uk_users_username" {
		return fmt.Errorf("%w: 用户名已存在", authorization.ErrConflict)
	}
	return err
}

// InitializeAdmin 只提供给本机管理命令，不得挂载匿名 HTTP 入口。
func (s *Service) InitializeAdmin(ctx context.Context, username, password string) (UserView, error) {
	username, err := normalizeUsername(username)
	if err != nil {
		return UserView{}, err
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return UserView{}, err
	}
	user := model.User{Username: username, PasswordHash: hash, Status: model.UserActive, AuthVersion: 1, InstanceAdmin: true}
	err = s.Access.PublicMutation(ctx, func(tx *gorm.DB) error {
		// 所有初始化/全局管理员变更共用事务锁，不能靠先查询后插入保证唯一。
		if err := lockAdminMutation(tx); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.User{}).Where("instance_admin = TRUE").Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("%w: 已初始化全局管理员", authorization.ErrConflict)
		}
		if err := tx.Create(&user).Error; err != nil {
			return err
		}
		return audit.Record(tx, user.ID, "instance.initialize", "user", user.ID, nil, nil)
	})
	return view(user), err
}

// CreateUser provisions a new account on behalf of a global administrator:
// the row starts without a password (password_hash IS NULL) and login is
// impossible until the returned one-time activation token (24h TTL) is
// exchanged for a credential via CompletePasswordSetup. The admin mutation
// lock serializes duplicate-username detection with other admin account
// mutations; the users.username unique constraint stays the final guarantee
// under concurrency.
func (s *Service) CreateUser(ctx context.Context, supplied authorization.Principal, username string, instanceAdmin bool) (CreatedUser, error) {
	username, err := normalizeUsername(username)
	if err != nil {
		return CreatedUser{}, err
	}
	plain, err := security.NewToken("ym_act_")
	if err != nil {
		return CreatedUser{}, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(24 * time.Hour)
	var user model.User
	err = s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstance(p); err != nil {
			return err
		}
		if err := lockAdminMutation(tx); err != nil {
			return err
		}
		// PasswordHash stays empty: the default:null tag inserts SQL NULL so
		// the account cannot log in until activation.
		user = model.User{Username: username, Status: model.UserActive, AuthVersion: 1, InstanceAdmin: instanceAdmin}
		if err := tx.Create(&user).Error; err != nil {
			return userConflict(err)
		}
		token := model.OneTimeToken{Purpose: model.TokenPurposeUserActivate, TargetID: user.ID, TokenHash: security.Digest(plain), ExpiresAt: expiresAt}
		if err := tx.Create(&token).Error; err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, p.UserID, "instance.user.create", "user", user.ID, nil, nil, map[string]any{"username": user.Username, "instance_admin": instanceAdmin})
	})
	if err != nil {
		return CreatedUser{}, err
	}
	return CreatedUser{User: view(user), ActivationToken: plain, ExpiresAt: expiresAt}, nil
}

func (s *Service) Authenticate(ctx context.Context, username, password string) (UserView, authorization.Principal, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	var user model.User
	err := s.DB.WithContext(ctx).First(&user, "username = ?", username).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return UserView{}, authorization.Principal{}, err
	}
	hash := user.PasswordHash
	// Unactivated and OIDC-only accounts carry password_hash IS NULL. Verify
	// the supplied password against a precomputed dummy hash so response
	// timing matches a real credential check, then reject: no password set
	// means no password login.
	if hash == "" || err != nil {
		hash = s.dummyHash
	}
	valid := security.VerifyPassword(hash, password)
	if err != nil || user.PasswordHash == "" || !valid || user.Status != model.UserActive {
		return UserView{}, authorization.Principal{}, ErrCredentials
	}
	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return audit.Record(tx, user.ID, "account.login", "user", user.ID, nil, nil) }); err != nil {
		return UserView{}, authorization.Principal{}, err
	}
	return view(user), principal(user), nil
}

// ResolveAdminPrincipal 仅供本机控制面维护命令（如 admin bootstrap-cluster）按用户名
// 解析正常状态的全局管理员身份，用于经正式领域服务执行幂等初始化并记录完整审计。
func (s *Service) ResolveAdminPrincipal(ctx context.Context, username string) (authorization.Principal, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return authorization.Principal{}, authorization.ErrInvalid
	}
	var user model.User
	if err := s.DB.WithContext(ctx).First(&user, "username = ?", username).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.Principal{}, authorization.ErrNotFound
		}
		return authorization.Principal{}, err
	}
	if user.Status != model.UserActive || !user.InstanceAdmin {
		return authorization.Principal{}, authorization.ErrDenied
	}
	return principal(user), nil
}

func (s *Service) Current(ctx context.Context, supplied authorization.Principal) (UserView, error) {
	var result UserView
	err := s.Access.Do(ctx, supplied, false, func(tx *gorm.DB, current authorization.Principal) error {
		var user model.User
		if err := tx.First(&user, "id = ?", current.UserID).Error; err != nil {
			return err
		}
		result = view(user)
		return nil
	})
	return result, err
}

func (s *Service) AuthenticatePAT(ctx context.Context, plaintext, audience string) (authorization.Principal, error) {
	if !strings.HasPrefix(plaintext, "ym_pat_") || len(plaintext) > 128 {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	var token model.AccessToken
	err := s.DB.WithContext(ctx).First(&token, "token_hash = ?", security.Digest(plaintext)).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{}, err
	}
	result := authorization.Principal{}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user model.User
		if err := tx.First(&user, "id = ?", token.UserID).Error; err != nil {
			return err
		}
		var err error
		result, err = s.Access.Refresh(tx, authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion, TokenID: token.ID, Audience: audience})
		return err
	})
	return result, err
}

func (s *Service) ChangePassword(ctx context.Context, supplied authorization.Principal, oldPassword, newPassword string) error {
	if supplied.IsBearer() {
		return authorization.ErrDenied
	}
	hash, err := security.HashPassword(newPassword)
	if err != nil {
		return err
	}
	return s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		var user model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", p.UserID).Error; err != nil {
			return err
		}
		if !security.VerifyPassword(user.PasswordHash, oldPassword) {
			return ErrCredentials
		}
		if err := tx.Model(&user).Updates(map[string]any{"password_hash": hash, "auth_version": gorm.Expr("auth_version + 1")}).Error; err != nil {
			return err
		}
		return audit.Record(tx, p.UserID, "account.password.change", "user", p.UserID, nil, nil)
	})
}

func (s *Service) ListUsers(ctx context.Context, supplied authorization.Principal) ([]UserView, error) {
	result := make([]UserView, 0)
	err := s.Access.Do(ctx, supplied, false, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstanceRead(p); err != nil {
			return err
		}
		var users []model.User
		if err := tx.Order("username ASC").Limit(1000).Find(&users).Error; err != nil {
			return err
		}
		for _, user := range users {
			result = append(result, view(user))
		}
		return nil
	})
	return result, err
}

func (s *Service) SetUserStatus(ctx context.Context, supplied authorization.Principal, userID, status string) error {
	if !store.ValidID(userID) {
		return authorization.ErrNotFound
	}
	if status != model.UserActive && status != model.UserDisabled {
		return authorization.ErrInvalid
	}
	return s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstance(p); err != nil {
			return err
		}
		if err := lockAdminMutation(tx); err != nil {
			return err
		}
		var user model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if status == model.UserDisabled && user.InstanceAdmin && user.Status == model.UserActive {
			var count int64
			if err := tx.Model(&model.User{}).Where("instance_admin = TRUE AND status = ?", model.UserActive).Count(&count).Error; err != nil {
				return err
			}
			if count <= 1 {
				return fmt.Errorf("%w: 不能停用最后一位全局管理员", authorization.ErrConflict)
			}
		}
		if user.Status == status {
			return nil
		}
		if err := tx.Model(&user).Updates(map[string]any{"status": status, "auth_version": gorm.Expr("auth_version + 1")}).Error; err != nil {
			return err
		}
		return audit.Record(tx, p.UserID, "instance.user.status", "user", user.ID, nil, nil)
	})
}

// SetUserInstanceAdmin 授予或取消指定用户的全局管理员身份；变更不递增 auth_version，
// 由每次请求内的 Access.Refresh 从数据库实时读取最新身份生效。
func (s *Service) SetUserInstanceAdmin(ctx context.Context, supplied authorization.Principal, userID string, instanceAdmin bool) error {
	if !store.ValidID(userID) {
		return authorization.ErrNotFound
	}
	return s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstance(p); err != nil {
			return err
		}
		if err := lockAdminMutation(tx); err != nil {
			return err
		}
		var user model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if !instanceAdmin && user.InstanceAdmin && user.Status == model.UserActive {
			var count int64
			if err := tx.Model(&model.User{}).Where("instance_admin = TRUE AND status = ?", model.UserActive).Count(&count).Error; err != nil {
				return err
			}
			if count <= 1 {
				return fmt.Errorf("%w: 不能取消最后一位全局管理员身份", authorization.ErrConflict)
			}
		}
		if user.InstanceAdmin == instanceAdmin {
			return nil
		}
		if err := tx.Model(&user).Update("instance_admin", instanceAdmin).Error; err != nil {
			return err
		}
		return audit.Record(tx, p.UserID, "instance.user.admin", "user", user.ID, nil, nil)
	})
}

// CreatePasswordReset issues a one-time PASSWORD_RESET token (30 minutes) for
// an active user and revokes every still-unconsumed reset token of that user,
// so only the freshly returned plaintext can complete the reset. Issuing the
// reset also invalidates existing sessions and credentials by bumping
// auth_version; the administrator still cannot read the old password.
func (s *Service) CreatePasswordReset(ctx context.Context, supplied authorization.Principal, userID string) (string, error) {
	plain, err := security.NewToken("ym_reset_")
	if err != nil {
		return "", err
	}
	err = s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstance(p); err != nil {
			return err
		}
		var user model.User
		if err := tx.First(&user, "id = ? AND status = ?", userID, model.UserActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		// one_time_tokens_terminal_check forbids consumed_at and revoked_at
		// together, so only rows carrying neither marker may be revoked.
		if err := tx.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ? AND consumed_at IS NULL AND revoked_at IS NULL", model.TokenPurposePasswordReset, userID).Update("revoked_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		token := model.OneTimeToken{Purpose: model.TokenPurposePasswordReset, TargetID: userID, TokenHash: security.Digest(plain), ExpiresAt: time.Now().UTC().Add(30 * time.Minute)}
		if err := tx.Create(&token).Error; err != nil {
			return err
		}
		if err := tx.Model(&user).Update("auth_version", gorm.Expr("auth_version + 1")).Error; err != nil {
			return err
		}
		return audit.Record(tx, p.UserID, "instance.user.password-reset", "user", userID, nil, nil)
	})
	if err != nil {
		return "", err
	}
	return plain, nil
}

// CompletePasswordSetup exchanges a valid one-time token — USER_ACTIVATE for
// newly provisioned accounts or PASSWORD_RESET for resets — for a new
// password. The token row is deleted inside the same transaction right after
// winning the row lock, so a token can never be consumed twice, and
// auth_version increments to invalidate outstanding sessions. It returns the
// affected username for the activation/reset confirmation view.
func (s *Service) CompletePasswordSetup(ctx context.Context, plaintext, password string) (string, error) {
	hash, err := security.HashPassword(password)
	if err != nil {
		return "", err
	}
	var username string
	err = s.Access.PublicMutation(ctx, func(tx *gorm.DB) error {
		var token model.OneTimeToken
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&token, "token_hash = ? AND purpose IN ? AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > NOW()", security.Digest(plaintext), []string{model.TokenPurposeUserActivate, model.TokenPurposePasswordReset}).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		var user model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ? AND status = ?", token.TargetID, model.UserActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		result := tx.Where("id = ? AND consumed_at IS NULL AND revoked_at IS NULL", token.ID).Delete(&model.OneTimeToken{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := tx.Model(&user).Updates(map[string]any{"password_hash": hash, "auth_version": gorm.Expr("auth_version + 1")}).Error; err != nil {
			return err
		}
		action := "account.password.reset"
		if token.Purpose == model.TokenPurposeUserActivate {
			action = "account.activate"
		}
		if err := audit.Record(tx, user.ID, action, "user", user.ID, nil, nil); err != nil {
			return err
		}
		username = user.Username
		return nil
	})
	return username, err
}

// CompletePasswordReset keeps the reset-only entry point for existing callers;
// activation and reset share the unified one-time token path.
func (s *Service) CompletePasswordReset(ctx context.Context, plaintext, password string) error {
	_, err := s.CompletePasswordSetup(ctx, plaintext, password)
	return err
}

// PruneExpiredTokens removes one-time tokens that no consumer can use anymore:
// expired, already consumed, or revoked rows. The background cleanup loop
// calls it with a plain (non-transactional) database handle and its own clock;
// history lives in audit_events.
func (s *Service) PruneExpiredTokens(ctx context.Context, now time.Time) (int64, error) {
	result := s.DB.WithContext(ctx).Where("expires_at <= ? OR consumed_at IS NOT NULL OR revoked_at IS NOT NULL", now).Delete(&model.OneTimeToken{})
	return result.RowsAffected, result.Error
}

// ResolveUsernames 批量按用户 ID 查询用户名（仅投影 id 与 username，不触碰加密联系方式列）。
// 供审计列表等只读视图将操作者 ID 补充为可读用户名；不存在的 ID 不报错。
func (s *Service) ResolveUsernames(ctx context.Context, userIDs []string) (map[string]string, error) {
	result := make(map[string]string, len(userIDs))
	valid := make([]string, 0, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	for _, id := range userIDs {
		if !store.ValidID(id) {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		valid = append(valid, id)
	}
	if len(valid) == 0 {
		return result, nil
	}
	var rows []struct {
		ID       string `gorm:"column:id"`
		Username string `gorm:"column:username"`
	}
	if err := s.DB.WithContext(ctx).Table("users").Select("id, username").Where("id IN ?", valid).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.ID] = row.Username
	}
	return result, nil
}

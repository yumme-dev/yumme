package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrTOTPDisabled 表示服务没有注入 TOTP 密钥加密所需的实例主密钥。TOTP 秘密
// 不会以明文落库，所以缺少密钥时一律拒绝，不降级。
var ErrTOTPDisabled = errors.New("2FA 加密服务未启用")

const totpPendingTTL = 10 * time.Minute

// totpCredential 是 user_totp_credentials 的领域私有模型。EncryptedSecret 用
// 实例主密钥按资源身份（表 + 用户 + 列）AES-256-GCM 加密，读取与写入必须注入
// 字段加密上下文；密文身份绑定用户，不能跨账号或跨列替换。
type totpCredential struct {
	ID                string `gorm:"column:id;primaryKey;autoIncrement"`
	UserID            string `gorm:"column:user_id;not null"`
	EncryptedSecret   string `gorm:"column:encrypted_secret;serializer:encrypted;not null" json:"-"`
	CredentialVersion int64  `gorm:"column:credential_version;not null;default:1"`
	// Setup lifecycle: exactly one of the two is set — a pending (unconfirmed)
	// enrollment with expiry, or a confirmed credential (enforced by the
	// user_totp_credentials_lifecycle_check database constraint).
	PendingExpiresAt *time.Time `gorm:"column:pending_expires_at"`
	ConfirmedAt      *time.Time `gorm:"column:confirmed_at"`
	LastUsedStep     int64      `gorm:"column:last_used_step;not null;default:0"`
	CreatedAt        time.Time  `gorm:"column:created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at"`
	CreatedBy        string     `gorm:"column:created_by;default:null"`
	UpdatedBy        string     `gorm:"column:updated_by;default:null"`
}

func (totpCredential) TableName() string { return "user_totp_credentials" }

// EncryptionIdentity binds every ciphertext to its owner and column.
func (r totpCredential) EncryptionIdentity(column string) string {
	if r.UserID == "" {
		return ""
	}
	return "user_totp_credentials:" + r.UserID + ":" + column
}

// TOTPSetupView is the one-time enrollment payload: the Base32 secret and
// otpauth URI are only returned while the credential is unconfirmed.
type TOTPSetupView struct {
	Secret     string
	OTPAuthURL string
	ExpiresAt  time.Time
}

// EnableTOTP injects the instance master key used to encrypt TOTP secrets.
func (s *Service) EnableTOTP(box *security.SecretBox) { s.box = box }

// VerifyCredentials splits password verification from the login audit so
// multi-factor logins never record account.login (or establish a session)
// before the TOTP step succeeds. The returned bool reports whether a second
// factor must be completed via VerifyLoginTOTP.
func (s *Service) VerifyCredentials(ctx context.Context, username, password string) (UserView, authorization.Principal, bool, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	var user model.User
	err := s.DB.WithContext(ctx).First(&user, "username = ?", username).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return UserView{}, authorization.Principal{}, false, err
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
		return UserView{}, authorization.Principal{}, false, ErrCredentials
	}
	if user.TOTPEnabled {
		// Only the challenge marker is recorded here; account.login is
		// deferred to VerifyLoginTOTP so audit history never shows a login
		// that did not survive the second factor.
		if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return audit.Record(tx, user.ID, "account.login.mfa-challenge", "user", user.ID, nil, nil)
		}); err != nil {
			return UserView{}, authorization.Principal{}, false, err
		}
		return view(user), principal(user), true, nil
	}
	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return audit.Record(tx, user.ID, "account.login", "user", user.ID, nil, nil) }); err != nil {
		return UserView{}, authorization.Principal{}, false, err
	}
	return view(user), principal(user), false, nil
}

// VerifyLoginTOTP completes a multi-factor login: it re-locks the user row,
// re-checks status and the auth_version snapshot carried by the challenge,
// consumes one unused TOTP code (replay across clock skew is rejected by the
// persisted last_used_step), records the deferred account.login audit, and
// only then hands back the session principal.
func (s *Service) VerifyLoginTOTP(ctx context.Context, userID string, expectedAuthVersion int64, code string) (UserView, authorization.Principal, error) {
	return s.VerifyLoginTOTPWithConsume(ctx, userID, expectedAuthVersion, code, nil)
}

// VerifyLoginTOTPWithConsume consumes the challenge before committing the login.
func (s *Service) VerifyLoginTOTPWithConsume(ctx context.Context, userID string, expectedAuthVersion int64, code string, consume func(context.Context) error) (UserView, authorization.Principal, error) {
	if s.box == nil {
		return UserView{}, authorization.Principal{}, ErrTOTPDisabled
	}
	var user model.User
	err := s.Access.PublicMutation(ctx, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrCredentials
			}
			return err
		}
		if user.Status != model.UserActive || !user.TOTPEnabled || user.AuthVersion != expectedAuthVersion {
			return ErrCredentials
		}
		var credential totpCredential
		if err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).First(&credential, "user_id = ?", userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrCredentials
			}
			return err
		}
		if credential.ConfirmedAt == nil {
			return ErrCredentials
		}
		matchedStep, ok := security.ValidateTOTP(credential.EncryptedSecret, code, time.Now().UTC())
		// matchedStep is the exact accepted step: persisting it (instead of
		// the current step) blocks replaying a skewed-window code later.
		if !ok || matchedStep <= credential.LastUsedStep {
			return ErrCredentials
		}
		if err := store.WithFieldEncryption(tx, s.box).Model(&totpCredential{}).Where("user_id = ?", userID).Update("last_used_step", matchedStep).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, user.ID, "account.login", "user", user.ID, nil, nil, map[string]any{"mfa": "totp"}); err != nil {
			return err
		}
		if consume != nil {
			return consume(ctx)
		}
		return nil
	})
	if err != nil {
		return UserView{}, authorization.Principal{}, err
	}
	return view(user), principal(user), nil
}

// BeginTOTPSetup starts self-service enrollment: it stores a fresh encrypted
// secret as a pending credential (10 minutes) and returns the secret and
// otpauth URI exactly once. Re-beginning replaces the pending secret and
// advances credential_version.
func (s *Service) BeginTOTPSetup(ctx context.Context, supplied authorization.Principal, issuer string) (TOTPSetupView, error) {
	if supplied.IsBearer() {
		return TOTPSetupView{}, authorization.ErrDenied
	}
	if s.box == nil {
		return TOTPSetupView{}, ErrTOTPDisabled
	}
	secret, err := security.GenerateTOTPSecret()
	if err != nil {
		return TOTPSetupView{}, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(totpPendingTTL)
	setup := TOTPSetupView{Secret: secret, ExpiresAt: expiresAt}
	err = s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		var user model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", p.UserID).Error; err != nil {
			return err
		}
		if user.TOTPEnabled {
			return fmt.Errorf("%w: 已启用两步验证，如需更换请先关闭", authorization.ErrConflict)
		}
		// Passwordless accounts (awaiting activation / OIDC-only) cannot later
		// pass DisableTOTP's password check, so they must not enroll at all.
		if user.PasswordHash == "" {
			return fmt.Errorf("%w: 请先设置账号密码后再开启两步验证", authorization.ErrInvalid)
		}
		var existing totpCredential
		err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "user_id = ?", p.UserID).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			// The user row lock serializes concurrent enrollment for the same
			// account, so a plain insert cannot race into a unique violation.
			credential := totpCredential{UserID: p.UserID, EncryptedSecret: secret, CredentialVersion: 1, PendingExpiresAt: &expiresAt}
			if err := store.WithFieldEncryption(tx, s.box).Create(&credential).Error; err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			// Replace the still-pending enrollment; confirmed credentials are
			// already rejected above via user.TOTPEnabled.
			existing.EncryptedSecret = secret
			existing.CredentialVersion++
			existing.PendingExpiresAt = &expiresAt
			existing.ConfirmedAt = nil
			existing.LastUsedStep = 0
			if err := store.WithFieldEncryption(tx, s.box).Model(&existing).Select("encrypted_secret", "credential_version", "pending_expires_at", "confirmed_at", "last_used_step").Updates(&existing).Error; err != nil {
				return err
			}
		}
		if err := audit.Record(tx, p.UserID, "account.totp.setup.begin", "user", p.UserID, nil, nil); err != nil {
			return err
		}
		setup.OTPAuthURL = security.FormatTOTPAuthURI(issuer, user.Username, secret)
		return nil
	})
	if err != nil {
		return TOTPSetupView{}, err
	}
	return setup, nil
}

// ConfirmTOTPSetup activates a pending enrollment: one valid code from the
// pending secret flips users.totp_enabled and pins last_used_step so the
// confirming code cannot be replayed for login.
func (s *Service) ConfirmTOTPSetup(ctx context.Context, supplied authorization.Principal, code string) (UserView, error) {
	if supplied.IsBearer() {
		return UserView{}, authorization.ErrDenied
	}
	if s.box == nil {
		return UserView{}, ErrTOTPDisabled
	}
	var user model.User
	err := s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", p.UserID).Error; err != nil {
			return err
		}
		if user.TOTPEnabled {
			return fmt.Errorf("%w: 已启用两步验证", authorization.ErrConflict)
		}
		var credential totpCredential
		if err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).First(&credential, "user_id = ?", p.UserID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: 没有进行中的两步验证设置", authorization.ErrConflict)
			}
			return err
		}
		now := time.Now().UTC()
		if credential.ConfirmedAt != nil || credential.PendingExpiresAt == nil || !credential.PendingExpiresAt.After(now) {
			return fmt.Errorf("%w: 两步验证设置已过期，请重新开始", authorization.ErrConflict)
		}
		matchedStep, ok := security.ValidateTOTP(credential.EncryptedSecret, code, now)
		if !ok {
			return fmt.Errorf("%w: 验证码不正确", authorization.ErrInvalid)
		}
		confirmedAt := now
		credential.ConfirmedAt = &confirmedAt
		credential.PendingExpiresAt = nil
		credential.LastUsedStep = matchedStep
		if err := store.WithFieldEncryption(tx, s.box).Model(&credential).Select("confirmed_at", "pending_expires_at", "last_used_step").Updates(&credential).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.User{}).Where("id = ?", p.UserID).Update("totp_enabled", true).Error; err != nil {
			return err
		}
		user.TOTPEnabled = true
		return audit.Record(tx, p.UserID, "account.totp.enable", "user", p.UserID, nil, nil)
	})
	if err != nil {
		return UserView{}, err
	}
	return view(user), nil
}

// resetTOTPInTx removes the target's TOTP credential and bumps auth_version
// so every existing session, PAT, and MFA challenge loses validity at once.
// The caller owns authorization decisions, the audit action name, and the
// users row lock order (admin rows before targets, ordered by id).
func resetTOTPInTx(tx *gorm.DB, targetUserID, actorUserID, action string, metadata map[string]any) (model.User, error) {
	var user model.User
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", targetUserID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.User{}, authorization.ErrNotFound
		}
		return model.User{}, err
	}
	if err := tx.Where("user_id = ?", targetUserID).Delete(&totpCredential{}).Error; err != nil {
		return model.User{}, err
	}
	if err := tx.Model(&model.User{}).Where("id = ?", targetUserID).Updates(map[string]any{"totp_enabled": false, "auth_version": gorm.Expr("auth_version + 1")}).Error; err != nil {
		return model.User{}, err
	}
	if err := audit.RecordWithMetadata(tx, actorUserID, action, "user", targetUserID, nil, nil, metadata); err != nil {
		return model.User{}, err
	}
	user.TOTPEnabled = false
	user.AuthVersion++
	return user, nil
}

// DisableTOTP turns off the caller's own two-factor login after re-verifying
// the account password; the returned principal carries the incremented
// auth_version so the current browser session can be re-established.
func (s *Service) DisableTOTP(ctx context.Context, supplied authorization.Principal, password string) (UserView, authorization.Principal, error) {
	if supplied.IsBearer() {
		return UserView{}, authorization.Principal{}, authorization.ErrDenied
	}
	var user model.User
	err := s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "id = ?", p.UserID).Error; err != nil {
			return err
		}
		if user.PasswordHash == "" || !security.VerifyPassword(user.PasswordHash, password) {
			return ErrCredentials
		}
		if !user.TOTPEnabled {
			return fmt.Errorf("%w: 未启用两步验证", authorization.ErrConflict)
		}
		updated, err := resetTOTPInTx(tx, user.ID, p.UserID, "account.totp.disable", nil)
		if err != nil {
			return err
		}
		user = updated
		return nil
	})
	if err != nil {
		return UserView{}, authorization.Principal{}, err
	}
	return view(user), principal(user), nil
}

// ResetUserTOTP is the administrator break-glass for a lost or desynced
// authenticator: the global administrator re-enters their own password
// (never the target's) and the target's credential is deleted.
func (s *Service) ResetUserTOTP(ctx context.Context, supplied authorization.Principal, targetUserID, adminPassword string) (UserView, error) {
	if supplied.IsBearer() {
		return UserView{}, authorization.ErrDenied
	}
	if !store.ValidID(targetUserID) {
		return UserView{}, authorization.ErrNotFound
	}
	var target model.User
	err := s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if err := s.Access.RequireInstance(p); err != nil {
			return err
		}
		if targetUserID == p.UserID {
			return fmt.Errorf("%w: 不能重置自己的两步验证，请使用自助关闭", authorization.ErrInvalid)
		}
		// Lock both rows in ascending id order to avoid deadlocks against
		// concurrent admin self-service operations on the same pair.
		firstID, secondID := p.UserID, targetUserID
		if targetUserID < p.UserID {
			firstID, secondID = targetUserID, p.UserID
		}
		rows := make([]model.User, 0, 2)
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", []string{firstID, secondID}).Order("id ASC").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) != 2 {
			return authorization.ErrNotFound
		}
		admin, lockedTarget := rows[0], rows[1]
		if admin.ID != p.UserID {
			admin, lockedTarget = lockedTarget, admin
		}
		if admin.PasswordHash == "" || !security.VerifyPassword(admin.PasswordHash, adminPassword) {
			return ErrCredentials
		}
		if !lockedTarget.TOTPEnabled {
			return fmt.Errorf("%w: 目标账号未启用两步验证", authorization.ErrConflict)
		}
		updated, err := resetTOTPInTx(tx, lockedTarget.ID, p.UserID, "instance.user.totp.reset", map[string]any{"target_username": lockedTarget.Username})
		if err != nil {
			return err
		}
		target = updated
		return nil
	})
	if err != nil {
		return UserView{}, err
	}
	return view(target), nil
}

// AdminResetTOTP is the maintainer-only break-glass for a sole locked-out
// administrator: it runs from the local yumme-server admin command with a
// direct database connection, requires no browser session, and records a
// system audit event (empty actor).
func (s *Service) AdminResetTOTP(ctx context.Context, username string) (UserView, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return UserView{}, fmt.Errorf("%w: 用户名不能为空", authorization.ErrInvalid)
	}
	var user model.User
	err := s.Access.PublicMutation(ctx, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, "username = ?", username).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		updated, err := resetTOTPInTx(tx, user.ID, "", "instance.admin.totp.reset", map[string]any{"username": user.Username})
		if err != nil {
			return err
		}
		user = updated
		return nil
	})
	if err != nil {
		return UserView{}, err
	}
	return view(user), nil
}

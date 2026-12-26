package gitsource

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// maxRepoURLBytes matches the migration CHECK (repo_url length <= 1024).
	maxRepoURLBytes = 1024
	// maxBranchBytes matches the migration CHECK (branch length <= 255).
	maxBranchBytes = 255
	// maxUsernameBytes matches the migration CHECK (username length <= 255).
	maxUsernameBytes = 255
	// maxTokenBytes bounds plaintext token size before encryption so the
	// ENC(v1.…) ciphertext always fits the migration CHECK envelope range.
	maxTokenBytes = 8192
	// DefaultGitUsername is the conventional account name for token-based
	// Git auth when the user leaves the username empty.
	DefaultGitUsername = "x-access-token"
)

var (
	commitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	// zeroSHA matches the all-zero SHA GitHub/Gitea/GitLab send for deletions.
	zeroRE = regexp.MustCompile(`^0+$`)
)

// Service manages per-application Git source settings and webhook secrets.
type Service struct {
	db            *gorm.DB
	access        *authorization.Access
	box           *security.SecretBox
	publicBaseURL string
}

// NewService wires the Git source domain. publicBaseURL is the control plane
// base URL used to render the webhook endpoint; an empty value yields a
// relative WebhookURL in views.
func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox, publicBaseURL string) *Service {
	return &Service{db: db, access: access, box: box, publicBaseURL: strings.TrimRight(publicBaseURL, "/")}
}

// aad binds each encrypted field to the owning workspace, application, and
// field purpose so ciphertext cannot be swapped across rows or columns.
func aad(workspaceID, applicationID, purpose string) string {
	return fmt.Sprintf("workspace/%s/application/%s/git-source/%s", workspaceID, applicationID, purpose)
}

func invalid(message string) error {
	return fmt.Errorf("%w: %s", authorization.ErrInvalid, message)
}

func missing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}

// ValidateRepoURL enforces the storage contract for repo_url: an http(s) URL
// with a host, no embedded userinfo, no whitespace, and at most 1024 bytes.
func ValidateRepoURL(value string) error {
	if value == "" || len(value) > maxRepoURLBytes || !utf8.ValidString(value) {
		return invalid("仓库地址非法")
	}
	if strings.ContainsAny(value, " \t\r\n\x00") {
		return invalid("仓库地址不能包含空白字符")
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return invalid("仓库地址必须使用 https:// 或 http://")
	}
	if parsed.Host == "" {
		return invalid("仓库地址缺少主机名")
	}
	if parsed.User != nil || strings.Contains(parsed.Host, "@") {
		return invalid("仓库地址不能内嵌用户名或密码")
	}
	if strings.ContainsAny(parsed.Host, "\x00\r\n") {
		return invalid("仓库地址主机名非法")
	}
	return nil
}

// ValidateBranch enforces the storage contract for branch: non-empty UTF-8,
// no whitespace, no "..", no leading "-", at most 255 bytes.
func ValidateBranch(value string) error {
	if value == "" || len(value) > maxBranchBytes || !utf8.ValidString(value) {
		return invalid("分支名非法")
	}
	if strings.ContainsAny(value, " \t\r\n\x00") {
		return invalid("分支名不能包含空白字符")
	}
	if strings.Contains(value, "..") || strings.HasPrefix(value, "-") || strings.ContainsAny(value, "\\/") {
		return invalid("分支名包含非法字符")
	}
	return nil
}

// ValidateCommitSHA accepts an empty value or a short/full lowercase hex SHA.
func ValidateCommitSHA(value string) error {
	if value == "" || commitRE.MatchString(value) {
		return nil
	}
	return invalid("提交 SHA 非法")
}

// webhookURL renders the public webhook endpoint for a webhook token.
func (s *Service) webhookURL(token string) string {
	return s.publicBaseURL + WebhookURLPath + token
}

// view converts the stored row into the public GitSource view. Timestamps
// are normalized to UTC so views are deterministic across drivers and OSes;
// callers comparing views must use time.Time.Equal, because == on time.Time
// also compares the location pointer and the monotonic clock reading.
func (s *Service) view(value record) GitSource {
	var lastTriggeredAt *time.Time
	if value.LastTriggeredAt != nil {
		utc := value.LastTriggeredAt.UTC()
		lastTriggeredAt = &utc
	}
	return GitSource{
		WorkspaceID:     value.WorkspaceID,
		ApplicationID:   value.ApplicationID,
		RepoURL:         value.RepoURL,
		Branch:          value.Branch,
		AuthType:        tokenAuthType(value.EncryptedToken),
		Username:        value.Username,
		HasToken:        value.EncryptedToken != nil && *value.EncryptedToken != "",
		AutoDeploy:      value.AutoDeploy,
		WebhookEnabled:  value.WebhookEnabled,
		WebhookURL:      s.webhookURL(value.WebhookToken),
		LastCommitSHA:   value.LastCommitSHA,
		LastTriggeredAt: lastTriggeredAt,
		UpdatedAt:       value.UpdatedAt.UTC(),
	}
}

// reloadRecord re-reads the just-written row inside the same transaction so
// returned views carry exactly the persisted TIMESTAMPTZ values: microsecond
// precision in UTC with no monotonic clock reading. The in-memory value after
// a GORM write holds Go's time.Now() — nanosecond precision with a monotonic
// reading on Linux — which fails raw struct equality against values scanned
// back from PostgreSQL by Get.
func reloadRecord(tx *gorm.DB, workspaceID, appID string, value *record) error {
	return tx.Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Take(value).Error
}

func generateWebhookToken() (string, error) {
	// NewToken yields 43 URL-safe base64 characters, satisfying the migration
	// CHECK ^[A-Za-z0-9_-]{24,128}$ on application_git_sources.webhook_token.
	return security.NewToken("")
}

func generateWebhookSecret() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// Get returns the Git source view for an application, or (nil, nil) when no
// repository has been configured yet. Readable by ConfigRead or BuildRead.
func (s *Service) Get(ctx context.Context, p authorization.Principal, workspaceID, appID string) (*GitSource, error) {
	var out *GitSource
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		// Configuration-like data: ConfigRead is the primary gate; BuildRead
		// is accepted as the fallback so build viewers can also see provenance.
		if _, _, err := s.access.Application(tx, current, workspaceID, appID, authorization.ConfigRead); err != nil {
			if _, _, buildErr := s.access.Application(tx, current, workspaceID, appID, authorization.BuildRead); buildErr != nil {
				return err
			}
		}
		var value record
		err := tx.Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Take(&value).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		view := s.view(value)
		out = &view
		return nil
	})
	return out, err
}

// validateSaveInput enforces SaveInput invariants and resolves the plaintext
// token to store (empty result keeps the existing token, nil clears it).
func validateSaveInput(in SaveInput) (*string, error) {
	if err := ValidateRepoURL(in.RepoURL); err != nil {
		return nil, err
	}
	if err := ValidateBranch(in.Branch); err != nil {
		return nil, err
	}
	if in.AuthType != AuthTypeNone && in.AuthType != AuthTypeToken {
		return nil, invalid("认证方式只支持 NONE 或 TOKEN")
	}
	if len(in.Username) > maxUsernameBytes || !utf8.ValidString(in.Username) || strings.ContainsAny(in.Username, "\x00\r\n") {
		return nil, invalid("用户名非法")
	}
	var token *string
	if in.AuthType == AuthTypeToken {
		if in.Token != nil {
			value := strings.TrimSpace(*in.Token)
			if value == "" {
				return nil, invalid("TOKEN 认证需要提供访问令牌")
			}
			if len(value) > maxTokenBytes || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\r\n\t ") {
				return nil, invalid("访问令牌非法")
			}
			token = &value
		}
	}
	return token, nil
}

// Save creates or updates the Git source configuration. On initial creation it
// generates the webhook token and a random 32-byte hex webhook secret and
// returns the secret once; on update the existing webhook endpoint and secret
// are kept and an empty string is returned for the secret. Requires ConfigWrite.
// The shared (non-exclusive) Access lock suffices: saving repository settings
// and per-app credentials never mutates user/workspace/application RBAC roles,
// so it must not queue behind exclusive permission mutations. Per-application
// serialization still holds via the application row lock below.
func (s *Service) Save(ctx context.Context, p authorization.Principal, workspaceID, appID string, in SaveInput) (GitSource, string, error) {
	var out GitSource
	token, err := validateSaveInput(in)
	if err != nil {
		return out, "", err
	}
	var secret string
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, appID, authorization.ConfigWrite); err != nil {
			return err
		}
		// The application row lock serializes concurrent saves per application,
		// preventing duplicate rows against the UNIQUE(application_id) key.
		var application modelApplication
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&application, "workspace_id = ? AND id = ?", workspaceID, appID).Error; err != nil {
			return missing(err)
		}
		var value record
		err := tx.Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Take(&value).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		created := errors.Is(err, gorm.ErrRecordNotFound)
		if created {
			webhookToken, err := generateWebhookToken()
			if err != nil {
				return err
			}
			webhookSecret, err := generateWebhookSecret()
			if err != nil {
				return err
			}
			if in.AuthType == AuthTypeToken && token == nil {
				return invalid("TOKEN 认证需要提供访问令牌")
			}
			encryptedToken, err := s.encryptToken(workspaceID, appID, token)
			if err != nil {
				return err
			}
			encryptedSecret, err := s.box.EncryptField([]byte(webhookSecret), aad(workspaceID, appID, "webhook-secret"))
			if err != nil {
				return err
			}
			value = record{
				WorkspaceID:            workspaceID,
				ApplicationID:          appID,
				RepoURL:                in.RepoURL,
				Branch:                 in.Branch,
				Username:               in.Username,
				EncryptedToken:         encryptedToken,
				AutoDeploy:             in.AutoDeploy,
				WebhookEnabled:         in.WebhookEnabled,
				WebhookToken:           webhookToken,
				EncryptedWebhookSecret: encryptedSecret,
			}
			if err := tx.Create(&value).Error; err != nil {
				return err
			}
			// Adopt the persisted updated_at so Save's view matches what Get reads.
			if err := reloadRecord(tx, workspaceID, appID, &value); err != nil {
				return err
			}
			secret = webhookSecret
		} else {
			// Updates keep the webhook token and secret; only the credential
			// and repository settings change.
			if value.RepoURL != in.RepoURL && in.AuthType == AuthTypeToken && token == nil {
				return invalid("修改仓库地址后请重新输入访问令牌")
			}
			value.RepoURL = in.RepoURL
			value.Branch = in.Branch
			value.Username = in.Username
			value.AutoDeploy = in.AutoDeploy
			value.WebhookEnabled = in.WebhookEnabled
			switch {
			case in.AuthType == AuthTypeNone:
				// Switching to NONE always clears the stored token.
				value.EncryptedToken = nil
			case token != nil:
				encryptedToken, err := s.encryptToken(workspaceID, appID, token)
				if err != nil {
					return err
				}
				value.EncryptedToken = encryptedToken
			case value.EncryptedToken == nil:
				return invalid("TOKEN 认证需要提供访问令牌")
			}
			if err := tx.Save(&value).Error; err != nil {
				return err
			}
			// Adopt the persisted updated_at so Save's view matches what Get reads.
			if err := reloadRecord(tx, workspaceID, appID, &value); err != nil {
				return err
			}
			secret = ""
		}
		if err := audit.Record(tx, current.UserID, "git_source.save", "git_source", appID, &workspaceID, &appID); err != nil {
			return err
		}
		out = s.view(value)
		return nil
	})
	if err != nil {
		return GitSource{}, "", err
	}
	return out, secret, nil
}

// encryptToken wraps the plaintext token into an ENC(v1.…) envelope bound to
// the workspace/application identity; a nil token stores NULL.
func (s *Service) encryptToken(workspaceID, appID string, token *string) (*string, error) {
	if token == nil {
		return nil, nil
	}
	encrypted, err := s.box.EncryptField([]byte(*token), aad(workspaceID, appID, "token"))
	if err != nil {
		return nil, err
	}
	return &encrypted, nil
}

// decryptToken unwraps the stored token; an unconfigured token yields "".
func (s *Service) decryptToken(workspaceID, appID string, encrypted *string) (string, error) {
	if encrypted == nil || *encrypted == "" {
		return "", nil
	}
	plaintext, err := s.box.DecryptField(*encrypted, aad(workspaceID, appID, "token"))
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// decryptWebhookSecret unwraps the stored webhook HMAC secret.
func (s *Service) decryptWebhookSecret(value record) (string, error) {
	plaintext, err := s.box.DecryptField(value.EncryptedWebhookSecret, aad(value.WorkspaceID, value.ApplicationID, "webhook-secret"))
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// Delete removes the Git source configuration. Requires ConfigWrite.
// Shared (non-exclusive) Access lock: deleting the per-app Git source row
// never mutates RBAC roles or credentials.
func (s *Service) Delete(ctx context.Context, p authorization.Principal, workspaceID, appID string) error {
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, appID, authorization.ConfigWrite); err != nil {
			return err
		}
		deleted := tx.Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Delete(&record{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			return authorization.ErrNotFound
		}
		return audit.Record(tx, current.UserID, "git_source.delete", "git_source", appID, &workspaceID, &appID)
	})
}

// RotateWebhookSecret generates and stores a new webhook secret, returning the
// new plaintext secret exactly once. Requires ConfigWrite. The shared
// (non-exclusive) Access lock suffices: rotating the webhook secret does not
// touch user/workspace/application RBAC facts.
func (s *Service) RotateWebhookSecret(ctx context.Context, p authorization.Principal, workspaceID, appID string) (GitSource, string, error) {
	var out GitSource
	var secret string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, appID, authorization.ConfigWrite); err != nil {
			return err
		}
		var value record
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Take(&value).Error; err != nil {
			return missing(err)
		}
		generated, err := generateWebhookSecret()
		if err != nil {
			return err
		}
		encrypted, err := s.box.EncryptField([]byte(generated), aad(workspaceID, appID, "webhook-secret"))
		if err != nil {
			return err
		}
		value.EncryptedWebhookSecret = encrypted
		if err := tx.Save(&value).Error; err != nil {
			return err
		}
		// Adopt the persisted updated_at so the view matches what Get reads.
		if err := reloadRecord(tx, workspaceID, appID, &value); err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "git_source.rotate_secret", "git_source", appID, &workspaceID, &appID); err != nil {
			return err
		}
		out = s.view(value)
		secret = generated
		return nil
	})
	if err != nil {
		return GitSource{}, "", err
	}
	return out, secret, nil
}

// ResolveForBuild returns the decrypted repository credentials for dispatching
// a GIT build. The caller (build dispatch / worker material assembly) must
// already have verified authorization for the build; this method performs no
// principal check because it runs inside the control-plane dispatch path.
func (s *Service) ResolveForBuild(ctx context.Context, workspaceID, appID string) (BuildCredentials, error) {
	var value record
	err := s.db.WithContext(ctx).Where("workspace_id = ? AND application_id = ?", workspaceID, appID).Take(&value).Error
	if err != nil {
		return BuildCredentials{}, missing(err)
	}
	token, err := s.decryptToken(workspaceID, appID, value.EncryptedToken)
	if err != nil {
		return BuildCredentials{}, err
	}
	username := value.Username
	if value.EncryptedToken != nil && username == "" {
		username = DefaultGitUsername
	}
	return BuildCredentials{RepoURL: value.RepoURL, Branch: value.Branch, Username: username, Token: token}, nil
}

// RecordTrigger records the last pushed commit SHA and trigger time after a
// webhook-triggered (or manual git) build has been accepted.
func (s *Service) RecordTrigger(ctx context.Context, workspaceID, appID, commitSHA string) error {
	if err := ValidateCommitSHA(commitSHA); err != nil {
		return err
	}
	result := s.db.WithContext(ctx).Model(&record{}).
		Where("workspace_id = ? AND application_id = ?", workspaceID, appID).
		Updates(map[string]any{"last_commit_sha": commitSHA, "last_triggered_at": gorm.Expr("NOW()")})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return authorization.ErrNotFound
	}
	return nil
}

// triggerUserID returns the user attributed with webhook-triggered builds:
// the last editor of the Git source, falling back to its creator.
func triggerUserID(value record) string {
	if value.UpdatedBy != nil && *value.UpdatedBy != "" {
		return *value.UpdatedBy
	}
	if value.CreatedBy != nil {
		return *value.CreatedBy
	}
	return ""
}

// modelApplication is the minimal read-only projection of the applications
// table used to lock and verify the target application inside the write
// transaction (the domain never writes application rows itself).
type modelApplication struct {
	ID          string `gorm:"column:id;primaryKey"`
	WorkspaceID string `gorm:"column:workspace_id"`
	Status      string `gorm:"column:status"`
}

func (modelApplication) TableName() string { return "applications" }

func tokenAuthType(token *string) string {
	if token != nil {
		return AuthTypeToken
	}
	return AuthTypeNone
}

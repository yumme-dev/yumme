// Package gitsource manages per-application Git repository settings: the
// connected repo URL and branch, the encrypted personal access token, and the
// webhook endpoint used by GitHub/Gitea/Forgejo/Gitee/GitLab push events to
// trigger auto-deploys. Secrets are stored as ENC(v1.…) envelopes keyed by the
// workspace/application identity; plaintext token and webhook secret are never
// returned by views, logged, or audited.
package gitsource

import (
	"errors"
	"time"
)

// AuthType values derived from the stored credential.
const (
	AuthTypeNone  = "NONE"
	AuthTypeToken = "TOKEN"
)

// WebhookURLPath is the fixed public webhook endpoint prefix; the transport
// layer appends the per-application webhook token to it.
const WebhookURLPath = "/webhooks/git/"

// ErrWebhookUnauthorized is returned when the webhook token is unknown, the
// webhook is disabled, or the signature does not match the stored secret.
var ErrWebhookUnauthorized = errors.New("webhook verification failed")

// GitSource is the public view of an application's Git source configuration.
// It intentionally contains no plaintext token and no webhook secret.
type GitSource struct {
	WorkspaceID     string     `json:"workspaceId"`
	ApplicationID   string     `json:"applicationId"`
	RepoURL         string     `json:"repoUrl"`
	Branch          string     `json:"branch"`
	AuthType        string     `json:"authType"`
	Username        string     `json:"username"`
	HasToken        bool       `json:"hasToken"`
	AutoDeploy      bool       `json:"autoDeploy"`
	WebhookEnabled  bool       `json:"webhookEnabled"`
	WebhookURL      string     `json:"webhookUrl"`
	LastCommitSHA   string     `json:"lastCommitSha"`
	LastTriggeredAt *time.Time `json:"lastTriggeredAt,omitempty"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

// SaveInput creates or updates the Git source configuration. Token semantics:
// nil keeps the existing stored token on update (creation with AuthTypeToken
// therefore requires a non-nil, non-empty token); switching to AuthTypeNone
// clears the stored token regardless of this field.
type SaveInput struct {
	RepoURL        string  `json:"repoUrl"`
	Branch         string  `json:"branch"`
	AuthType       string  `json:"authType"`
	Username       string  `json:"username"`
	Token          *string `json:"token,omitempty"`
	AutoDeploy     bool    `json:"autoDeploy"`
	WebhookEnabled bool    `json:"webhookEnabled"`
}

// BuildCredentials is the decrypted material handed to the build dispatch path
// for GIT builds. It must never be serialized into public API responses, logs,
// or audit records.
type BuildCredentials struct {
	RepoURL  string
	Branch   string
	Username string
	Token    string
}

// WebhookEvent is a verified push event after signature validation and payload
// parsing. Ignored=true means the push was authentic but does not trigger a
// build (branch mismatch, branch deletion, or zero SHA); Reason explains why.
type WebhookEvent struct {
	Ignored       bool
	Reason        string
	WorkspaceID   string
	ApplicationID string
	RepoURL       string
	Branch        string
	CommitSHA     string
	AutoDeploy    bool
	DeliveryID    string
	TriggerUserID string
}

// record is the private GORM model for application_git_sources (see
// migrations/01_init.sql).
type record struct {
	ID                     int64      `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID            string     `gorm:"column:workspace_id"`
	ApplicationID          string     `gorm:"column:application_id"`
	RepoURL                string     `gorm:"column:repo_url"`
	Branch                 string     `gorm:"column:branch"`
	Username               string     `gorm:"column:username"`
	EncryptedToken         *string    `gorm:"column:encrypted_token"`
	AutoDeploy             bool       `gorm:"column:auto_deploy"`
	WebhookEnabled         bool       `gorm:"column:webhook_enabled"`
	WebhookToken           string     `gorm:"column:webhook_token"`
	EncryptedWebhookSecret string     `gorm:"column:encrypted_webhook_secret"`
	LastCommitSHA          string     `gorm:"column:last_commit_sha"`
	LastTriggeredAt        *time.Time `gorm:"column:last_triggered_at"`
	CreatedAt              time.Time  `gorm:"column:created_at"`
	UpdatedAt              time.Time  `gorm:"column:updated_at"`
	CreatedBy              *string    `gorm:"column:created_by;default:null"`
	UpdatedBy              *string    `gorm:"column:updated_by;default:null"`
}

func (record) TableName() string { return "application_git_sources" }

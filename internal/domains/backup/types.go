// Package backup implements scheduled and manual database backups for
// template applications that declare a BackupSpec (PostgreSQL / MySQL /
// Redis). Backup payloads never touch the stateless control-plane disk: the
// worker streams dumps through short-lived HMAC/AEAD transfer grants straight
// into the S3-compatible object store, the control plane pins size and
// SHA-256, retention keeps the newest N successes, and restores are
// confirm-guarded one-click operations claimed by the same worker.
//
// The domain is consumed by the gateway/transport layer (worker dispatch and
// transfer routes) and by the BFF (console/MCP views). Authorization always
// funnels through the authorization kernel; audit facts are written in the
// same transaction as the business mutation.
package backup

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/storage"
	libruntimeconfig "github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// Backup lifecycle states shared by database_backups and the pruning
// bookkeeping. QUEUED and RUNNING are the active states that make an
// application busy; DELETING/DELETED track asynchronous object-store removal.
const (
	StateQueued    = "QUEUED"
	StateRunning   = "RUNNING"
	StateSucceeded = "SUCCEEDED"
	StateFailed    = "FAILED"
	StateDeleting  = "DELETING"
	StateDeleted   = "DELETED"
)

// What started the backup attempt.
const (
	TriggerScheduled = "SCHEDULED"
	TriggerManual    = "MANUAL"
)

// Task actions carried by worker dispatches and completions.
const (
	ActionBackup  = "BACKUP"
	ActionRestore = "RESTORE"
)

// Policy and transfer tuning knobs.
const (
	// DefaultCronExpr is the nightly 02:00 UTC default schedule.
	DefaultCronExpr = "0 2 * * *"
	// DefaultRetentionCount keeps one week of nightly backups unless the
	// workspace chooses otherwise.
	DefaultRetentionCount = 7
	// MinBackupInterval is the smallest gap ValidateMinInterval enforces
	// between two schedule firings.
	MinBackupInterval = 15 * time.Minute
	// TransferTokenLifetime bounds every signed backup transfer grant.
	TransferTokenLifetime = 30 * time.Minute
	// MaxBackupUploadBytes caps one streamed dump at 10 GiB.
	MaxBackupUploadBytes = 10 << 30
	// StaleTaskTimeout is how long a RUNNING task may sit without progress
	// before ReconcileStale fails it.
	StaleTaskTimeout = 30 * time.Minute
)

// Transfer route constants mounted by the control-plane transport layer; the
// dispatch hands the exact path to the worker.
const (
	// TransferUploadPath receives backup uploads (worker -> object store).
	TransferUploadPath = "/transfer/backup-grants/upload"
	// TransferDownloadPath serves restore downloads (object store -> worker).
	TransferDownloadPath = "/transfer/backup-grants/download"
)

var (
	// ErrUnsupported means the application's template has no backup-capable
	// database declaration.
	ErrUnsupported = errors.New("当前应用不是受支持的数据库模板（仅支持 PostgreSQL / MySQL / Redis）")
	// ErrBusy means another backup or restore for this application is still
	// QUEUED or RUNNING; one active database task per deployment.
	ErrBusy = errors.New("该部署已有进行中的数据库备份或恢复任务")
	// ErrUnavailable means the object store is not configured, so no backup
	// payload can be persisted.
	ErrUnavailable = errors.New("对象存储不可用，无法执行数据库备份")
)

// StorageResolver hands out live stores for the exact target a backup row was
// frozen onto (nil pointer = the built-in primary store). Write resolution
// refuses DISABLED external targets; read resolution keeps them usable so
// historical backups stay restorable and deletable.
type StorageResolver interface {
	ResolveForWrite(ctx context.Context, targetID *string) (storage.ResolvedTarget, error)
	ResolveForRead(ctx context.Context, targetID *string) (storage.ResolvedTarget, error)
}

// FrozenReleaseEnvReader is the narrow fail-closed contract for materializing
// the environment snapshot frozen into an application release at acceptance
// time. Backups must never re-resolve configuration dynamically: a missing or
// unreadable snapshot fails the claim instead of falling back to the current
// variable state. Implemented by *runtimeconfig.Service (Wave 1B shared-vars).
type FrozenReleaseEnvReader interface {
	ReadFrozenReleaseEnv(tx *gorm.DB, releaseID int64) (libruntimeconfig.Materialized, error)
}

// PolicyView is the public read view of one database_backup_policies row.
type PolicyView struct {
	ID                string
	WorkspaceID       string
	ApplicationID     string
	EnvironmentID     string
	DeploymentID      string
	Engine            string
	Enabled           bool
	CronExpr          string
	RetentionCount    int32
	StorageTargetID   *string
	StorageTargetName string
	EncryptBackups    bool
	NextRunAt         *time.Time
	LastEvaluatedAt   *time.Time
	Revision          int64
	UpdatedAt         time.Time
}

// PolicySupport reports whether an application's template supports database
// backups, and the configured policy when it does. Policy is nil until the
// first successful SavePolicy.
type PolicySupport struct {
	Supported         bool
	Engine            string
	UnsupportedReason string
	Policy            *PolicyView
}

// SavePolicyInput carries the desired schedule plus the optimistic revision
// of the row being replaced (0 when creating the first policy).
type SavePolicyInput struct {
	Enabled          bool
	CronExpr         string
	RetentionCount   int32
	StorageTargetID  string
	EncryptBackups   bool
	ExpectedRevision int64
}

// CreateBackupInput carries the per-run storage selection of one manual
// backup. An empty StorageTargetID selects the built-in primary store;
// EncryptBackups nil follows the target default (false on OPTIONAL-mode
// targets and builtin, forced true on REQUIRED-mode targets).
type CreateBackupInput struct {
	StorageTargetID string
	EncryptBackups  *bool
}

// BackupView is the public read view of one database_backups row.
type BackupView struct {
	ID                  string
	WorkspaceID         string
	ApplicationID       string
	EnvironmentID       string
	DeploymentID        string
	PolicyID            string
	ClusterID           string
	TriggerType         string
	Engine              string
	State               string
	ObjectKey           string
	SHA256              string
	ErrorMessage        string
	SizeBytes           int64
	StorageTargetID     *string
	StorageTargetName   string
	IsEncrypted         bool
	EncryptionVersion   string
	CiphertextSizeBytes int64
	CreatedAt           time.Time
	StartedAt           *time.Time
	FinishedAt          *time.Time
}

// RestoreView is the public read view of one database_restores row.
type RestoreView struct {
	ID            string
	WorkspaceID   string
	ApplicationID string
	EnvironmentID string
	DeploymentID  string
	BackupID      string
	ClusterID     string
	Engine        string
	State         string
	ErrorMessage  string
	CreatedAt     time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
}

// BackupPage is one cursor-paginated backup listing (id DESC).
type BackupPage struct {
	Items      []BackupView
	NextCursor string
}

// RestorePage is one cursor-paginated restore listing (id DESC).
type RestorePage struct {
	Items      []RestoreView
	NextCursor string
}

// WorkerDispatch is one claimed task handed to the owning node's worker.
// DBPassword materializes the template's sensitive variable at claim time and
// never persists anywhere; TransferToken is a short-lived signed grant bound
// to (action, record, workspace, application, deployment, object key) with an expiry.
type WorkerDispatch struct {
	TaskID          string
	RecordID        string
	Action          string
	WorkspaceID     string
	ApplicationID   string
	EnvironmentID   string
	DeploymentID    string
	EnvironmentSlug string
	SpaceSlug       string
	AppName         string
	Engine          string
	ImageRef        string
	TargetHost      string
	TargetPort      int32
	DBUsername      string
	DBPassword      []byte
	DBName          string
	TransferPath    string
	TransferToken   string
	ExpectedSHA256  string
	DeadlineUnix    int64
}

// TaskCompletion is a worker's terminal report for one claimed task. It is
// idempotent: completions for already-terminal records are accepted and
// ignored.
type TaskCompletion struct {
	RecordID  string
	Action    string
	OK        bool
	SizeBytes int64
	SHA256    string
	ErrorCode string
	Message   string
}

// UploadResult reports the exact byte count and SHA-256 the control plane
// observed while streaming one backup upload into the object store.
type UploadResult struct {
	SizeBytes int64
	SHA256    string
}

// policyRecord maps database_backup_policies. deployment_id
// is UNIQUE, so the row lock serializes concurrent policy saves per deployment.
type policyRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string `gorm:"column:workspace_id"`
	ApplicationID string `gorm:"column:application_id"`

	EnvironmentID   string     `gorm:"column:environment_id"`
	DeploymentID    string     `gorm:"column:deployment_id"`
	Engine          string     `gorm:"column:engine"`
	Enabled         bool       `gorm:"column:enabled"`
	CronExpr        string     `gorm:"column:cron_expr"`
	RetentionCount  int32      `gorm:"column:retention_count"`
	StorageTargetID *string    `gorm:"column:storage_target_id;default:null"`
	EncryptBackups  bool       `gorm:"column:encrypt_backups"`
	NextRunAt       *time.Time `gorm:"column:next_run_at"`
	LastEvaluatedAt *time.Time `gorm:"column:last_evaluated_at"`
	Revision        int64      `gorm:"column:revision"`
	CreatedAt       time.Time  `gorm:"column:created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at"`
	CreatedBy       string     `gorm:"column:created_by;default:null"`
	UpdatedBy       string     `gorm:"column:updated_by;default:null"`
}

func (policyRecord) TableName() string { return "database_backup_policies" }

// backupRecord maps database_backups. object_key, size_bytes, sha256 and
// ciphertext_size_bytes are pinned server-side during UploadTransfer;
// payloads live only in the object store. The storage target and encryption
// envelope are frozen at row creation so policy changes never rewrite history.
type backupRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string `gorm:"column:workspace_id"`
	ApplicationID string `gorm:"column:application_id"`

	EnvironmentID       string     `gorm:"column:environment_id"`
	DeploymentID        string     `gorm:"column:deployment_id"`
	PolicyID            *string    `gorm:"column:policy_id;default:null"`
	ClusterID           string     `gorm:"column:cluster_id"`
	Engine              string     `gorm:"column:engine"`
	State               string     `gorm:"column:state"`
	StorageTargetID     *string    `gorm:"column:storage_target_id;default:null"`
	ObjectKey           string     `gorm:"column:object_key"`
	SizeBytes           int64      `gorm:"column:size_bytes"`
	SHA256              string     `gorm:"column:sha256"`
	IsEncrypted         bool       `gorm:"column:is_encrypted"`
	EncryptionVersion   string     `gorm:"column:encryption_version"`
	CiphertextSizeBytes int64      `gorm:"column:ciphertext_size_bytes"`
	ErrorMessage        string     `gorm:"column:error_message"`
	StartedAt           *time.Time `gorm:"column:started_at"`
	FinishedAt          *time.Time `gorm:"column:finished_at"`
	CreatedAt           time.Time  `gorm:"column:created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at"`
	CreatedBy           string     `gorm:"column:created_by;default:null"`
	UpdatedBy           string     `gorm:"column:updated_by;default:null"`
}

func (backupRecord) TableName() string { return "database_backups" }

// restoreRecord maps database_restores.
type restoreRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string `gorm:"column:workspace_id"`
	ApplicationID string `gorm:"column:application_id"`

	EnvironmentID string     `gorm:"column:environment_id"`
	DeploymentID  string     `gorm:"column:deployment_id"`
	BackupID      string     `gorm:"column:backup_id"`
	ClusterID     string     `gorm:"column:cluster_id"`
	Engine        string     `gorm:"column:engine"`
	State         string     `gorm:"column:state"`
	ErrorMessage  string     `gorm:"column:error_message"`
	StartedAt     *time.Time `gorm:"column:started_at"`
	FinishedAt    *time.Time `gorm:"column:finished_at"`
	CreatedAt     time.Time  `gorm:"column:created_at"`
	UpdatedAt     time.Time  `gorm:"column:updated_at"`
	CreatedBy     string     `gorm:"column:created_by;default:null"`
	UpdatedBy     string     `gorm:"column:updated_by;default:null"`
}

func (restoreRecord) TableName() string { return "database_restores" }

// transferClaims is the signed payload of one transfer grant. Field names
// follow the grant convention (snake_case inside a compact JSON payload).
type transferClaims struct {
	Action        string `json:"action"`
	RecordID      string `json:"record_id"`
	WorkspaceID   string `json:"workspace_id"`
	ApplicationID string `json:"application_id"`
	DeploymentID  string `json:"deployment_id"`
	ObjectKey     string `json:"object_key"`
	ExpiresUnix   int64  `json:"expires_unix"`
}

// transferTokenIdentity is the AEAD additional-authenticated-data identity
// binding every transfer token to this purpose, so grants can never be
// re-spun as other SecretBox ciphertexts.
const transferTokenIdentity = "backup-transfer/v1"

// errUploadTooLarge fails the upload mid-stream (before the object becomes
// visible) when the worker exceeds MaxBackupUploadBytes.
var errUploadTooLarge = errors.New("备份内容超过大小上限")

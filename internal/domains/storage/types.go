// Package storage 管理数据库备份的外部对象存储目标（storage_targets）。维护者自有的
// 内置主存储不落库（凭据永不入库），以虚拟只读条目 id="builtin" 呈现；外部目标的
// access_key/secret_key 整对 AES-256-GCM 加密后写入 encrypted_credentials，只写不读，
// 对外只暴露 access_key_hint 掩码提示。
package storage

import (
	"fmt"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
)

// BuiltinTargetID is the virtual read-only id of the maintainer-owned primary
// store. It never maps to a storage_targets row and its credentials never
// enter the database.
const BuiltinTargetID = "builtin"

// Supported target statuses and encryption modes.
const (
	StatusActive       = "ACTIVE"
	StatusDisabled     = "DISABLED"
	EncryptionOptional = "OPTIONAL"
	EncryptionRequired = "REQUIRED"
)

// ErrTargetDisabled marks a DISABLED external target: new writes are refused
// while reads (history, restore, cleanup) stay allowed. It keeps
// authorization.ErrConflict so callers can treat it as a conflict.
var ErrTargetDisabled = fmt.Errorf("存储目标已停用，无法写入新备份: %w", authorization.ErrConflict)

// BuiltinInfo carries the non-secret display metadata of the built-in store.
// It must never contain credentials: the builtin store's keys live only in
// instance configuration, not in the database.
type BuiltinInfo struct {
	Name     string
	Provider string
	Endpoint string
	Region   string
	Bucket   string
}

// Target is the public view of one storage target. Credentials are never
// included: only the masked access_key_hint.
type Target struct {
	ID               string
	Name             string
	Provider         string
	Endpoint         string
	Region           string
	Bucket           string
	Prefix           string
	PathStyle        bool
	AccessKeyHint    string
	EncryptionMode   string
	Status           string
	IsBuiltin        bool
	Revision         int64
	VerifiedAt       *time.Time
	VerifiedRevision int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// TargetSummary is the minimal non-secret projection for backup policy and
// manual backup pages (target selection).
type TargetSummary struct {
	ID             string
	Name           string
	Provider       string
	Status         string
	IsBuiltin      bool
	EncryptionMode string
	AccessKeyHint  string
}

// CreateInput carries the write-only credential pair; both keys are required.
type CreateInput struct {
	Name           string
	Provider       string
	Endpoint       string
	Region         string
	Bucket         string
	Prefix         string
	PathStyle      bool
	AccessKey      string
	SecretKey      string
	EncryptionMode string
}

// UpdateInput replaces the mutable metadata. AccessKey/SecretKey are optional
// and only rotate when BOTH are supplied; provider is immutable by design.
type UpdateInput struct {
	Name             string
	Endpoint         string
	Region           string
	Bucket           string
	Prefix           string
	PathStyle        bool
	AccessKey        *string
	SecretKey        *string
	EncryptionMode   string
	Status           string
	ExpectedRevision int64
}

// TestInput mirrors the draft fields of the Test RPC. StorageTargetID selects
// the saved target ("builtin" or numeric); empty id tests the draft fields.
type TestInput struct {
	StorageTargetID  string
	ExpectedRevision int64
	Provider         string
	Endpoint         string
	Region           string
	Bucket           string
	Prefix           string
	PathStyle        bool
	AccessKey        string
	SecretKey        string
}

// TestResult reports one verification probe. OK=false carries a safe
// operator-facing reason; credentials and raw endpoints never appear.
type TestResult struct {
	OK               bool
	Message          string
	TestedAt         time.Time
	VerifiedRevision int64
}

// ResolvedTarget is the export used by the backup domain: a live object store
// plus its metadata. Close releases idle connections and must be called when
// the caller is done; it is safe to call for builtin targets as well (no-op).
type ResolvedTarget struct {
	ID                 string
	Name               string
	IsBuiltin          bool
	EncryptionRequired bool
	Store              objectstore.Store
	Close              func()
}

// supportedProviders mirrors the storage_targets provider CHECK.
var supportedProviders = map[string]bool{
	"S3": true, "R2": true, "B2": true, "RUSTFS": true, "MINIO": true, "CUSTOM_S3": true,
}

// supportedEncryptionModes mirrors the encryption_mode CHECK.
var supportedEncryptionModes = map[string]bool{
	EncryptionOptional: true, EncryptionRequired: true,
}

// supportedStatuses mirrors the status CHECK.
var supportedStatuses = map[string]bool{
	StatusActive: true, StatusDisabled: true,
}

// invalid wraps authorization.ErrInvalid with an operator-facing reason.
func invalid(reason string) error {
	return fmt.Errorf("%w: %s", authorization.ErrInvalid, reason)
}

// errBuiltinImmutable is the clear Chinese message for builtin mutations.
var errBuiltinImmutable = fmt.Errorf("%w: 内置存储为只读虚拟目标，不能修改或删除", authorization.ErrDenied)

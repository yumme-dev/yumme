package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Audit action labels; metadata carries public facts only, never credentials.
const (
	auditActionCreate = "storage.target.create"
	auditActionUpdate = "storage.target.update"
	auditActionDelete = "storage.target.delete"
	auditActionTest   = "storage.target.test"
	auditObjectType   = "storage_target"
)

// reservedName is rejected on Create because List always surfaces the virtual
// builtin item under that id and names must stay unambiguous.
const reservedName = BuiltinTargetID

// externalTargetProbeTimeout bounds the credential probe of Test/Resolve.
const externalTargetProbeTimeout = 30 * time.Second

// bucketPattern mirrors objectstore's S3 bucket naming rules so invalid
// buckets are rejected at create/update time, not only at first use.
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// safeColumns lists every non-secret column; reads that do not need
// credentials use it so the encrypted column never leaves the database.
const safeColumns = "id, name, provider, endpoint, region, bucket, prefix, path_style, access_key_hint, encryption_mode, status, revision, verified_at, verified_revision, created_at, updated_at"

// Service manages external storage targets for database backups. db and box
// are shared control-plane dependencies; netPolicy guards every outbound
// probe against an external endpoint; builtinStore/builtinInfo surface the
// maintainer-owned primary store as the virtual "builtin" target.
type Service struct {
	db           *gorm.DB
	access       *authorization.Access
	box          *security.SecretBox
	netPolicy    *netguard.Policy
	builtinStore objectstore.Store
	builtinInfo  BuiltinInfo
}

// NewService wires the storage-target domain. A nil netPolicy falls back to
// the fail-closed default (public HTTPS only); builtinStore may be nil when
// the deployment has no built-in store, which disables the virtual target.
func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox, netPolicy *netguard.Policy, builtinStore objectstore.Store, builtinInfo BuiltinInfo) *Service {
	if netPolicy == nil {
		netPolicy = netguard.NewPolicy(nil)
	}
	return &Service{db: db, access: access, box: box, netPolicy: netPolicy, builtinStore: builtinStore, builtinInfo: builtinInfo}
}

// targetRecord maps one storage_targets row. EncryptedCredentials holds the
// AES-256-GCM envelope of the whole {"access_key","secret_key"} pair; the
// serializer encrypts on write and decrypts on read with the field-encryption
// context bound to the row identity below.
type targetRecord struct {
	ID                   string     `gorm:"column:id;primaryKey;autoIncrement"`
	Name                 string     `gorm:"column:name"`
	Provider             string     `gorm:"column:provider"`
	Endpoint             string     `gorm:"column:endpoint"`
	Region               string     `gorm:"column:region"`
	Bucket               string     `gorm:"column:bucket"`
	Prefix               string     `gorm:"column:prefix"`
	PathStyle            bool       `gorm:"column:path_style"`
	AccessKeyHint        string     `gorm:"column:access_key_hint"`
	EncryptedCredentials string     `gorm:"column:encrypted_credentials;serializer:encrypted"`
	EncryptionMode       string     `gorm:"column:encryption_mode"`
	Status               string     `gorm:"column:status"`
	Revision             int64      `gorm:"column:revision"`
	VerifiedAt           *time.Time `gorm:"column:verified_at"`
	VerifiedRevision     int64      `gorm:"column:verified_revision"`
	CreatedAt            time.Time  `gorm:"column:created_at"`
	UpdatedAt            time.Time  `gorm:"column:updated_at"`
	CreatedBy            *int64     `gorm:"column:created_by;default:null"`
	UpdatedBy            *int64     `gorm:"column:updated_by;default:null"`
}

func (targetRecord) TableName() string { return "storage_targets" }

// EncryptionIdentity binds the ciphertext envelope to the row so ciphertexts
// cannot be swapped across targets.
func (r targetRecord) EncryptionIdentity(column string) string {
	if r.ID == "" {
		return ""
	}
	return "storage-target/" + column + "/" + r.ID
}

// credentialsJSON is the plaintext envelope stored (encrypted) per target.
type credentialsJSON struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

func (s *Service) parseCredentials(row targetRecord) (credentialsJSON, error) {
	var credentials credentialsJSON
	if s.box == nil {
		return credentials, errors.New("缺少实例主密钥，无法读取存储目标凭据")
	}
	// The serializer has already decrypted the envelope when the row was read
	// with the field-encryption context; only the JSON shape is checked here.
	if err := json.Unmarshal([]byte(row.EncryptedCredentials), &credentials); err != nil {
		return credentials, errors.New("存储目标凭据格式无效")
	}
	return credentials, nil
}

func credentialsJSONString(credentials credentialsJSON) (string, error) {
	plain, err := json.Marshal(credentials)
	if err != nil {
		return "", err
	}
	// The field serializer encrypts this plaintext on write; it must never be
	// persisted through a raw column write.
	return string(plain), nil
}

// maskAccessKey renders the non-secret display hint: the last four characters
// behind a fixed mask, or only the mask when the key is too short to reveal
// anything safely.
func maskAccessKey(accessKey string) string {
	if accessKey == "" {
		return ""
	}
	if len(accessKey) <= 4 {
		return "****"
	}
	return "****" + accessKey[len(accessKey)-4:]
}

// builtinTarget builds the virtual read-only builtin view.
func (s *Service) builtinTarget() Target {
	name := s.builtinInfo.Name
	if name == "" {
		name = BuiltinTargetID
	}
	provider := s.builtinInfo.Provider
	if provider == "" {
		provider = "RUSTFS"
	}
	return Target{
		ID: BuiltinTargetID, Name: name, Provider: provider,
		Endpoint: s.builtinInfo.Endpoint, Region: s.builtinInfo.Region, Bucket: s.builtinInfo.Bucket,
		EncryptionMode: EncryptionOptional, Status: StatusActive, IsBuiltin: true,
	}
}

// builtinSummary builds the minimal non-secret summary of the builtin target.
func (s *Service) builtinSummary() TargetSummary {
	target := s.builtinTarget()
	return TargetSummary{ID: target.ID, Name: target.Name, Provider: target.Provider, Status: target.Status, IsBuiltin: true, EncryptionMode: target.EncryptionMode}
}

func targetView(row targetRecord) Target {
	return Target{
		ID: row.ID, Name: row.Name, Provider: row.Provider, Endpoint: row.Endpoint,
		Region: row.Region, Bucket: row.Bucket, Prefix: row.Prefix, PathStyle: row.PathStyle,
		AccessKeyHint: row.AccessKeyHint, EncryptionMode: row.EncryptionMode, Status: row.Status,
		Revision: row.Revision, VerifiedAt: row.VerifiedAt, VerifiedRevision: row.VerifiedRevision,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func summaryOf(target Target) TargetSummary {
	return TargetSummary{ID: target.ID, Name: target.Name, Provider: target.Provider, Status: target.Status, IsBuiltin: target.IsBuiltin, EncryptionMode: target.EncryptionMode, AccessKeyHint: target.AccessKeyHint}
}

// validateName enforces the display-name rules shared by create and update.
func validateName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name || !utf8.ValidString(name) || len(name) > 128 {
		return invalid("名称必须是去掉首尾空白后非空且不超过 128 字节的文本")
	}
	return nil
}

// validateEndpoint checks the endpoint shape only (no DNS resolution here:
// create/update must succeed offline; reachability is probed by Test and
// Resolve with netguard). The rules mirror objectstore.NewS3 plus the
// storage_targets endpoint CHECK.
func validateEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return invalid("端点必须是形如 https://主机:端口 的根地址，不含路径、凭据、查询参数和片段")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return invalid("端点协议必须是 http 或 https")
	}
	return nil
}

// validateBucket mirrors the S3 bucket naming rules enforced by objectstore.
func validateBucket(bucket string) error {
	if !bucketPattern.MatchString(bucket) {
		return invalid("桶名必须是 3 到 63 位的小写字母、数字、点和连字符，且以字母或数字开头和结尾")
	}
	return nil
}

// validateCredentials checks the write-only credential pair.
func validateCredentials(accessKey, secretKey string) error {
	for _, key := range []string{accessKey, secretKey} {
		if key == "" || len(key) > 256 || !utf8.ValidString(key) || strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return invalid("访问密钥 ID 和访问密钥都必须是非空且不含控制字符的文本")
		}
	}
	return nil
}

// validateEncryptionMode validates the mode value; empty maps to OPTIONAL.
func normalizeEncryptionMode(mode string) (string, error) {
	if mode == "" {
		return EncryptionOptional, nil
	}
	if !supportedEncryptionModes[mode] {
		return "", invalid("加密模式必须是 OPTIONAL 或 REQUIRED")
	}
	return mode, nil
}

// validateLocation validates endpoint/bucket/prefix together and returns the
// normalized prefix.
func validateLocation(endpoint, bucket, prefix string) (string, error) {
	if err := validateEndpoint(endpoint); err != nil {
		return "", err
	}
	if err := validateBucket(bucket); err != nil {
		return "", err
	}
	normalized, err := objectstore.NormalizePrefix(prefix)
	if err != nil {
		return "", fmt.Errorf("%w: %s", authorization.ErrInvalid, err)
	}
	return normalized, nil
}

// mapError normalizes storage-layer failures to authorization errors.
// clauseLockingUpdate is the row lock shared by every mutation path so
// concurrent updates, deletions and verifications serialize per target.
var clauseLockingUpdate = clause.Locking{Strength: "UPDATE"}

// auditRecordTest writes the storage.target.test audit fact; metadata carries
// the public outcome only, never credentials or endpoints.
func auditRecordTest(tx *gorm.DB, actorID, targetID string, ok bool) error {
	return audit.RecordWithMetadata(tx, actorID, auditActionTest, auditObjectType, targetID, nil, nil, map[string]any{"ok": ok})
}

func mapError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return fmt.Errorf("%w: 已存在同名的存储目标", authorization.ErrConflict)
	}
	return err
}

// List returns the virtual builtin item plus all external targets. It is the
// instance-admin management view.
func (s *Service) List(ctx context.Context, p authorization.Principal) ([]Target, error) {
	var targets []Target
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var rows []targetRecord
		if err := tx.Model(&targetRecord{}).Select(safeColumns).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		targets = make([]Target, 0, len(rows)+1)
		if s.builtinStore != nil {
			targets = append(targets, s.builtinTarget())
		}
		for _, row := range rows {
			targets = append(targets, targetView(row))
		}
		return nil
	})
	return targets, err
}

// Get returns one target; "builtin" resolves to the virtual read-only view.
func (s *Service) Get(ctx context.Context, p authorization.Principal, id string) (Target, error) {
	var result Target
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		if id == BuiltinTargetID {
			if s.builtinStore == nil {
				return objectstore.ErrUnavailable
			}
			result = s.builtinTarget()
			return nil
		}
		if !store.ValidID(id) {
			return invalid("存储目标 ID 无效")
		}
		var row targetRecord
		if err := tx.Model(&targetRecord{}).Select(safeColumns).Take(&row, "id = ?", id).Error; err != nil {
			return mapError(err)
		}
		result = targetView(row)
		return nil
	})
	return result, err
}

// Create stores a new external target. Credentials are encrypted with the
// instance master key and never returned; the target starts unverified.
func (s *Service) Create(ctx context.Context, p authorization.Principal, input CreateInput) (Target, error) {
	if err := validateName(input.Name); err != nil {
		return Target{}, err
	}
	if input.Name == reservedName {
		return Target{}, invalid("builtin 是内置存储的保留名称")
	}
	if !supportedProviders[input.Provider] {
		return Target{}, invalid("存储类型必须是 S3、R2、B2、RUSTFS、MINIO 或 CUSTOM_S3")
	}
	mode, err := normalizeEncryptionMode(input.EncryptionMode)
	if err != nil {
		return Target{}, err
	}
	prefix, err := validateLocation(input.Endpoint, input.Bucket, input.Prefix)
	if err != nil {
		return Target{}, err
	}
	if err := validateCredentials(input.AccessKey, input.SecretKey); err != nil {
		return Target{}, err
	}
	region := input.Region
	if region == "" {
		region = "us-east-1"
	}
	var result Target
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		id, err := store.NextID(tx, "storage_targets")
		if err != nil {
			return err
		}
		row := targetRecord{ID: id, Name: input.Name, Provider: input.Provider, Endpoint: input.Endpoint, Region: region, Bucket: input.Bucket, Prefix: prefix, PathStyle: input.PathStyle, AccessKeyHint: maskAccessKey(input.AccessKey), EncryptionMode: mode, Status: StatusActive, Revision: 1}
		credentials, err := credentialsJSONString(credentialsJSON{AccessKey: input.AccessKey, SecretKey: input.SecretKey})
		if err != nil {
			return err
		}
		row.EncryptedCredentials = credentials
		if err := store.WithFieldEncryption(tx, s.box).Create(&row).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, auditActionCreate, auditObjectType, row.ID, nil, nil, map[string]any{"provider": row.Provider}); err != nil {
			return err
		}
		result = targetView(row)
		return nil
	})
	return result, err
}

// Update applies the mutable metadata with optimistic locking. Location
// fields are frozen while any non-deleted backup still references the target;
// moving an unreferenced target requires a fresh credential pair so a change
// of destination can never silently reuse old-destination credentials.
func (s *Service) Update(ctx context.Context, p authorization.Principal, id string, input UpdateInput) (Target, error) {
	if id == BuiltinTargetID {
		return Target{}, errBuiltinImmutable
	}
	targetID, parseErr := strconv.ParseInt(id, 10, 64)
	if !store.ValidID(id) || parseErr != nil {
		return Target{}, invalid("存储目标 ID 无效")
	}
	if input.Name == reservedName {
		return Target{}, invalid("builtin 是内置存储的保留名称")
	}
	// 与 inventory.UpdateRegistry 一致：乐观锁版本号必填，调用方不能通过传 0 绕过。
	if input.ExpectedRevision < 1 {
		return Target{}, invalid("缺少乐观锁版本号")
	}
	if err := validateName(input.Name); err != nil {
		return Target{}, err
	}
	mode, err := normalizeEncryptionMode(input.EncryptionMode)
	if err != nil {
		return Target{}, err
	}
	if !supportedStatuses[input.Status] {
		return Target{}, invalid("状态必须是 ACTIVE 或 DISABLED")
	}
	rotate := input.AccessKey != nil || input.SecretKey != nil
	if (input.AccessKey == nil) != (input.SecretKey == nil) {
		return Target{}, invalid("轮换凭据必须同时提供访问密钥 ID 和访问密钥")
	}
	if rotate {
		if err := validateCredentials(*input.AccessKey, *input.SecretKey); err != nil {
			return Target{}, err
		}
	}
	prefix, err := objectstore.NormalizePrefix(input.Prefix)
	if err != nil {
		return Target{}, fmt.Errorf("%w: %s", authorization.ErrInvalid, err)
	}
	region := input.Region
	if region == "" {
		region = "us-east-1"
	}
	var result Target
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var row targetRecord
		// Read with the field-encryption context so EncryptedCredentials holds
		// the decrypted JSON inside this transaction; Save re-encrypts it.
		if err := store.WithFieldEncryption(tx, s.box).Clauses(clauseLockingUpdate).First(&row, "id = ?", id).Error; err != nil {
			return mapError(err)
		}
		if input.ExpectedRevision > 0 && input.ExpectedRevision != row.Revision {
			return fmt.Errorf("%w: 存储目标已被其他修改更新，请刷新后重试", authorization.ErrConflict)
		}
		// Fail closed on an undecryptable/corrupted credentials envelope before
		// any mutation; the plaintext is never logged or returned.
		if _, err := s.parseCredentials(row); err != nil {
			return err
		}
		locationChanged := input.Endpoint != row.Endpoint || region != row.Region || input.Bucket != row.Bucket || prefix != row.Prefix || input.PathStyle != row.PathStyle
		if locationChanged {
			var references int64
			if err := tx.Table("database_backups").Where("storage_target_id = ? AND state <> 'DELETED'", targetID).Count(&references).Error; err != nil {
				return err
			}
			if references > 0 {
				return fmt.Errorf("%w: 已有备份写入了该目标，端点、区域、桶、前缀和寻址风格都不能再修改，只能轮换凭据", authorization.ErrConflict)
			}
			destinationChanged := input.Endpoint != row.Endpoint || input.Bucket != row.Bucket || prefix != row.Prefix
			if destinationChanged && !rotate {
				return invalid("修改端点、桶或前缀会更换写入位置，必须同时提供新的访问密钥 ID 和访问密钥")
			}
			if _, err := validateLocation(input.Endpoint, input.Bucket, prefix); err != nil {
				return err
			}
		}
		row.Name = input.Name
		row.Endpoint = input.Endpoint
		row.Region = region
		row.Bucket = input.Bucket
		row.Prefix = prefix
		row.PathStyle = input.PathStyle
		row.EncryptionMode = mode
		row.Status = input.Status
		if rotate {
			credentials, err := credentialsJSONString(credentialsJSON{AccessKey: *input.AccessKey, SecretKey: *input.SecretKey})
			if err != nil {
				return err
			}
			row.EncryptedCredentials = credentials
			row.AccessKeyHint = maskAccessKey(*input.AccessKey)
		}
		if locationChanged || rotate {
			row.VerifiedAt = nil
			row.VerifiedRevision = 0
		}
		row.Revision++
		// Struct write: the encrypted column may only be persisted through the
		// model so the serializer applies the field-encryption context. The row
		// is already FOR UPDATE locked by the preceding First; no extra clause.
		if err := store.WithFieldEncryption(tx, s.box).Save(&row).Error; err != nil {
			return mapError(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, auditActionUpdate, auditObjectType, row.ID, nil, nil, map[string]any{"provider": row.Provider, "rotated_credentials": rotate, "location_changed": locationChanged}); err != nil {
			return err
		}
		result = targetView(row)
		return nil
	})
	return result, err
}

// Delete removes an unreferenced target. Policies or non-deleted backups
// pointing at the target block deletion; DELETED backups keep no claim.
func (s *Service) Delete(ctx context.Context, p authorization.Principal, id string, expectedRevision int64) error {
	if id == BuiltinTargetID {
		return errBuiltinImmutable
	}
	targetID, parseErr := strconv.ParseInt(id, 10, 64)
	if !store.ValidID(id) || parseErr != nil {
		return invalid("存储目标 ID 无效")
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Delete 不需要凭据：只取安全列，避免无谓的加密上下文。
		var row targetRecord
		if err := tx.Clauses(clauseLockingUpdate).Select(safeColumns).First(&row, "id = ?", id).Error; err != nil {
			return mapError(err)
		}
		if expectedRevision > 0 && expectedRevision != row.Revision {
			return fmt.Errorf("%w: 存储目标已被其他修改更新，请刷新后重试", authorization.ErrConflict)
		}
		var policies int64
		if err := tx.Table("database_backup_policies").Where("storage_target_id = ?", targetID).Count(&policies).Error; err != nil {
			return err
		}
		if policies > 0 {
			return fmt.Errorf("%w: 仍有备份计划指向该存储目标，先删除或改绑计划后再删除目标", authorization.ErrConflict)
		}
		var backups int64
		if err := tx.Table("database_backups").Where("storage_target_id = ? AND state <> 'DELETED'", targetID).Count(&backups).Error; err != nil {
			return err
		}
		if backups > 0 {
			return fmt.Errorf("%w: 仍有未删除的备份写在该存储目标上，不能删除", authorization.ErrConflict)
		}
		if err := tx.Delete(&row).Error; err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, auditActionDelete, auditObjectType, row.ID, nil, nil, map[string]any{"provider": row.Provider})
	})
}

// ListAvailable returns the minimal non-secret target list for backup policy
// and manual backup pages: the builtin item (when configured) plus ACTIVE
// external targets only. Every authenticated principal may read it, because
// workspace members configure backups against these targets.
func (s *Service) ListAvailable(ctx context.Context, p authorization.Principal) ([]TargetSummary, error) {
	var summaries []TargetSummary
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, _ authorization.Principal) error {
		var rows []targetRecord
		if err := tx.Model(&targetRecord{}).Select(safeColumns).Where("status = ?", StatusActive).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		summaries = make([]TargetSummary, 0, len(rows)+1)
		if s.builtinStore != nil {
			summaries = append(summaries, s.builtinSummary())
		}
		for _, row := range rows {
			summaries = append(summaries, summaryOf(targetView(row)))
		}
		return nil
	})
	return summaries, err
}

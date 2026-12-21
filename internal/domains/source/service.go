package source

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 对象键由控制面生成：固定前缀加 32 位十六进制随机串。
//
// source_snapshots.storage_key 是逻辑名：PENDING/UPLOADED 会话保存
// upload_<随机串>.tar.gz，完成后同一行改为 snapshot_<同一随机串>.tar.gz。
// 对象存储里没有改名，两者由 objectKey 确定性地映射到同一个对象
// objectPrefix+upload_<随机串>.tar.gz：Complete 因此不需要“复制再删除”，
// 也就没有“同一归档同时存在两个对象”的中间态和由此产生的孤儿对象。
const objectPrefix = "source/"

// partPrefix 放收包的临时对象，与最终对象分开前缀：兜底回收只需列出这个前缀，
// 规模取决于并发上传数而不是快照总数。
const partPrefix = objectPrefix + "part/"

var storageKeyPattern = regexp.MustCompile(`^(upload|snapshot)_[0-9a-f]{32}\.tar\.gz$`)

type Service struct {
	db             *gorm.DB
	access         *authorization.Access
	store          objectstore.Store
	limits         sourcearchive.Limits
	txStoreTimeout time.Duration
	openSem        chan struct{}
}

// NewService 要求注入已配置的对象存储，并在构造时验证它可用于持久化：
// 桶存在且能写入、读回、删除探针对象，不能把“配置了端点”当作可持久化资格。
func NewService(db *gorm.DB, access *authorization.Access, config Config) (*Service, error) {
	if db == nil || access == nil || config.Store == nil {
		return nil, authorization.ErrInvalid
	}
	limits, err := effectiveLimits(config.Limits)
	if err != nil {
		return nil, err
	}
	txTimeout := config.TxStoreTimeout
	if txTimeout <= 0 {
		txTimeout = defaultTxStoreTimeout
	}
	maxOpens := config.MaxConcurrentOpens
	if maxOpens <= 0 {
		maxOpens = defaultMaxConcurrentOpens
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := config.Store.Check(ctx); err != nil {
		return nil, err
	}
	return &Service{
		db:             db,
		access:         access,
		store:          config.Store,
		limits:         limits,
		txStoreTimeout: txTimeout,
		openSem:        make(chan struct{}, maxOpens),
	}, nil
}

// Close 应在所有在途调用完成后执行，不接管数据库、Access 或对象存储的生命周期。
func (s *Service) Close() error { return nil }

func effectiveLimits(configured sourcearchive.Limits) (sourcearchive.Limits, error) {
	defaults := sourcearchive.DefaultLimits()
	if configured.MaxCompressedBytes < 0 || configured.MaxExpandedBytes < 0 || configured.MaxEntries < 0 {
		return configured, sourcearchive.ErrLimit
	}
	if configured.MaxCompressedBytes == 0 {
		configured.MaxCompressedBytes = defaults.MaxCompressedBytes
	}
	if configured.MaxExpandedBytes == 0 {
		configured.MaxExpandedBytes = defaults.MaxExpandedBytes
	}
	if configured.MaxEntries == 0 {
		configured.MaxEntries = defaults.MaxEntries
	}
	if configured.MaxCompressedBytes > defaults.MaxCompressedBytes || configured.MaxExpandedBytes > defaults.MaxExpandedBytes || configured.MaxEntries > defaults.MaxEntries {
		return configured, sourcearchive.ErrLimit
	}
	return configured, nil
}

// CreateUpload opens an upload session by inserting a PENDING
// source_snapshots row. compressed_bytes/sha256 freeze the client's expected
// archive size and digest, storage_key is the logical upload_ key, and
// expires_at bounds the session. The row id doubles as the snapshot id, so
// CompleteUpload later finalizes this exact row.
func (s *Service) CreateUpload(ctx context.Context, principal authorization.Principal, workspaceID, applicationID string, input CreateInput) (result Upload, err error) {
	digest, decodeErr := hex.DecodeString(input.SHA256)
	if decodeErr != nil || len(digest) != 32 || input.Size <= 0 || input.Size > s.limits.MaxCompressedBytes {
		return result, authorization.ErrInvalid
	}
	// 空值表示不显式指定 Dockerfile（纯源码或由构建按上下文根目录自动选择）；
	// 显式路径必须合法，并在 CompleteUpload 时验证归档中确有该文件。
	dockerfile := input.Dockerfile
	if dockerfile != "" && !validDockerfile(dockerfile) {
		return result, sourcearchive.ErrDockerfile
	}
	err = s.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.SourceUpload); err != nil {
			return err
		}
		storageName, err := security.NewID("upload")
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		// entries 是 NOT NULL JSONB 数组：会话期保持空数组占位，完成后写入真实条目。
		session := snapshotRecord{WorkspaceID: workspaceID, ApplicationID: applicationID, CreatedBy: current.UserID, State: StatePending, StorageKey: storageName + ".tar.gz", SHA256: strings.ToLower(input.SHA256), CompressedBytes: input.Size, Dockerfile: dockerfile, Entries: []sourcearchive.Entry{}, ExpiresAt: now.Add(UploadLifetime)}
		if err := tx.Create(&session).Error; err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "source.upload.create", "source_snapshot", session.ID, &workspaceID, &applicationID); err != nil {
			return err
		}
		result = uploadDTO(session)
		return nil
	})
	return result, err
}

func validDockerfile(name string) bool {
	if len(name) > 4096 || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") || path.IsAbs(name) {
		return false
	}
	return true
}

func (s *Service) authorize(ctx context.Context, principal authorization.Principal, workspaceID, applicationID string, action authorization.Action) error {
	return s.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := s.access.Application(tx, current, workspaceID, applicationID, action)
		return err
	})
}

// lockSession locks the upload-session row (PENDING/UPLOADED states only).
func (s *Service) lockSession(tx *gorm.DB, principal authorization.Principal, workspaceID, applicationID, sessionID string) (snapshotRecord, error) {
	if !store.ValidID(sessionID) {
		return snapshotRecord{}, authorization.ErrNotFound
	}
	var value snapshotRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&value, "id = ? AND workspace_id = ? AND application_id = ? AND created_by = ?", sessionID, workspaceID, applicationID, principal.UserID).Error
	return finishLoadSession(value, err)
}

// loadSession 无锁读取上传会话：收包与归档校验在数据库事务外进行，只需要会话
// 事实的当下快照；提交前的短事务用 lockSession 重新锁定并复核全部状态。
func (s *Service) loadSession(db *gorm.DB, principal authorization.Principal, workspaceID, applicationID, sessionID string) (snapshotRecord, error) {
	if !store.ValidID(sessionID) {
		return snapshotRecord{}, authorization.ErrNotFound
	}
	var value snapshotRecord
	err := db.First(&value, "id = ? AND workspace_id = ? AND application_id = ? AND created_by = ?", sessionID, workspaceID, applicationID, principal.UserID).Error
	return finishLoadSession(value, err)
}

func finishLoadSession(value snapshotRecord, err error) (snapshotRecord, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return value, authorization.ErrNotFound
	}
	if err != nil {
		return value, err
	}
	if !storageKeyPattern.MatchString(value.StorageKey) || !store.ValidID(value.ID) {
		return value, ErrUnavailable
	}
	return value, nil
}

// commitAuthorized 只在提交时短暂持权限读锁，不让长上传阻塞停用、撤权。
// 对象已先写入存储；提交结果不确定时保留同名对象，后续重试按摘要核实并恢复。
func (s *Service) commitAuthorized(ctx context.Context, principal authorization.Principal, workspaceID, applicationID string, tx *gorm.DB) error {
	return s.access.DoInTx(ctx, principal, tx, func(authTx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(authTx, current, workspaceID, applicationID, authorization.SourceUpload); err != nil {
			return err
		}
		return tx.Commit().Error
	})
}

// snapshotKey 是 READY 行的逻辑存储键，与会话的 upload_ 键共用同一个随机串。
func snapshotKey(session snapshotRecord) string {
	return "snapshot_" + strings.TrimPrefix(session.StorageKey, "upload_")
}

// objectKey 把数据库里的逻辑存储键映射为对象存储键：上传键与对应的快照键指向同一个对象。
// 数据库只存不含前缀的逻辑键，前缀是部署内的固定约定，换桶或迁移时不需要改写行数据。
func objectKey(storageKey string) string {
	return objectPrefix + "upload_" + strings.TrimPrefix(strings.TrimPrefix(storageKey, "upload_"), "snapshot_")
}

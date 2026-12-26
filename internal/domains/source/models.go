// Package source 提供应用范围的源码上传、校验和不可变快照服务。
// 持久化模型仅在本模块内部使用，公共 DTO 不包含宿主存储路径。
package source

import (
	"time"

	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

const (
	StatePending  = "PENDING"
	StateUploaded = "UPLOADED"
	StateReady    = "READY"
	StateExpired  = "EXPIRED"
)

// snapshotRecord is the single source_snapshots row covering the whole
// upload lifecycle: creation opens a PENDING session (storage_key
// upload_<hex>.tar.gz, compressed_bytes/sha256 carry the client's expected
// size and digest), receiving bytes transitions to UPLOADED, and completed
// validation freezes archive facts on the SAME row and flips it to READY
// with the logical snapshot_<hex>.tar.gz storage key. The upload session id
// therefore IS the snapshot id; EXPIRED rows keep history and are marked by
// the cleanup sweep.
type snapshotRecord struct {
	ID              string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID     string
	ApplicationID   string
	CreatedBy       string `gorm:"column:created_by;default:null"`
	State           string
	StorageKey      string
	SHA256          string
	CompressedBytes int64
	ExpandedBytes   int64
	FileBytes       int64
	EntryCount      int64
	Dockerfile      string
	Entries         []sourcearchive.Entry `gorm:"serializer:json;type:jsonb"`
	ExpiresAt       time.Time
	CompletedAt     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	UpdatedBy       string `gorm:"column:updated_by;default:null"`
}

func (snapshotRecord) TableName() string { return "source_snapshots" }

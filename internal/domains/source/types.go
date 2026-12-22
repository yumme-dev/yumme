package source

import (
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

var (
	ErrExpired     = errors.New("源码或上传会话已过期")
	ErrNotReady    = errors.New("源码尚未验证就绪")
	ErrContent     = errors.New("上传内容大小或摘要不匹配")
	ErrUnavailable = errors.New("源码存储不可用，请重新上传")
)

const (
	// UploadLifetime bounds a PENDING/UPLOADED session: bytes must arrive and
	// validation must start before the session expires.
	UploadLifetime = 10 * time.Minute
	// SnapshotRetention extends expires_at when the snapshot becomes READY.
	SnapshotRetention = 7 * 24 * time.Hour

	defaultTxStoreTimeout     = 10 * time.Second
	defaultMaxConcurrentOpens = 4
	// defaultMaxConcurrentUploads bounds concurrent PutUpload receptions:
	// each in-flight upload streams up to MaxCompressedBytes through buffered
	// reads into the object store, so an unbounded burst would multiply that
	// memory footprint. The control plane runs as a single process, so the
	// cap is process-wide.
	defaultMaxConcurrentUploads = 16
)

// uploadSem caps concurrent PutUpload receptions (see
// defaultMaxConcurrentUploads); acquireUploadSlot queues the streaming
// section so bursty uploads cannot allocate unbounded part buffers.
var uploadSem = make(chan struct{}, defaultMaxConcurrentUploads)

// Config.Store 是保存源码归档的对象存储，控制面不使用本地磁盘。
// Limits 可收紧默认限制，但不可扩大首期认证边界。
// TxStoreTimeout 与 MaxConcurrentOpens 限制持有数据库事务/行锁期间等待对象存储的时长与并发度。
type Config struct {
	Store              objectstore.Store
	Limits             sourcearchive.Limits
	TxStoreTimeout     time.Duration
	MaxConcurrentOpens int
}

type CreateInput struct {
	Size   int64
	SHA256 string
	// Dockerfile 相对上传归档的根，不接受宿主路径；空值表示不显式指定，不要求归档含
	// Dockerfile（纯源码由构建受理时交给 Railpack）。显式路径必须在归档中存在。
	Dockerfile string
}

// Upload is the public projection of a PENDING/UPLOADED source_snapshots
// session. Its ID is already the snapshot id: CompleteUpload finalizes the
// SAME row instead of creating a second one.
type Upload struct {
	ID             string
	WorkspaceID    string
	ApplicationID  string
	State          string
	ExpectedSize   int64
	ExpectedSHA256 string
	Dockerfile     string
	ExpiresAt      time.Time
}

type Snapshot struct {
	ID              string
	WorkspaceID     string
	ApplicationID   string
	State           string
	SHA256          string
	CompressedBytes int64
	ExpandedBytes   int64
	FileBytes       int64
	EntryCount      int64
	Dockerfile      string
	Entries         []sourcearchive.Entry
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

type SnapshotPage struct {
	Items      []Snapshot
	NextCursor string
}

func uploadDTO(value snapshotRecord) Upload {
	return Upload{ID: value.ID, WorkspaceID: value.WorkspaceID, ApplicationID: value.ApplicationID, State: value.State, ExpectedSize: value.CompressedBytes, ExpectedSHA256: value.SHA256, Dockerfile: value.Dockerfile, ExpiresAt: value.ExpiresAt}
}

func snapshotDTO(value snapshotRecord, now time.Time) Snapshot {
	state := value.State
	if !value.ExpiresAt.After(now) {
		state = StateExpired
	}
	return Snapshot{ID: value.ID, WorkspaceID: value.WorkspaceID, ApplicationID: value.ApplicationID, State: state, SHA256: value.SHA256, CompressedBytes: value.CompressedBytes, ExpandedBytes: value.ExpandedBytes, FileBytes: value.FileBytes, EntryCount: value.EntryCount, Dockerfile: value.Dockerfile, Entries: append([]sourcearchive.Entry(nil), value.Entries...), CreatedAt: value.CreatedAt, ExpiresAt: value.ExpiresAt}
}

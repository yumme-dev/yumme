package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
)

// ListSnapshots 按创建时间倒序分页列出应用的源码快照元数据（省略条目树，减小列表载荷）。
func (s *Service) ListSnapshots(ctx context.Context, principal authorization.Principal, workspaceID, applicationID string, limit int, cursor string, readyOnly bool) (SnapshotPage, error) {
	out := SnapshotPage{Items: []Snapshot{}}
	scope := fmt.Sprintf("snapshots:%s:%s:%s:%s:%t", workspaceID, applicationID, principal.UserID, principal.TokenID, readyOnly)
	limit, afterID, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return out, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.SourceRead); err != nil {
			return err
		}
		now := time.Now().UTC()
		q := tx.Omit("entries").Where("workspace_id = ? AND application_id = ?", workspaceID, applicationID)
		if readyOnly {
			q = q.Where("state = ? AND expires_at > ?", StateReady, now)
		} else {
			// Upload sessions share the snapshot table; PENDING/UPLOADED rows are
			// unverified attempts (including rejected archives), never snapshots.
			q = q.Where("state IN ?", []string{StateReady, StateExpired})
		}
		if afterID != "" {
			var after snapshotRecord
			if err := tx.Select("id", "created_at").Where("workspace_id = ? AND application_id = ? AND id = ?", workspaceID, applicationID, afterID).Take(&after).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return authorization.ErrInvalid
				}
				return err
			}
			q = q.Where("(created_at < ? OR (created_at = ? AND id > ?))", after.CreatedAt, after.CreatedAt, after.ID)
		}
		var records []snapshotRecord
		if err := q.Order("created_at DESC, id ASC").Limit(limit + 1).Find(&records).Error; err != nil {
			return err
		}
		if len(records) > limit {
			records = records[:limit]
			out.NextCursor = store.NextCursor(scope, records[len(records)-1].ID)
		}
		for _, item := range records {
			out.Items = append(out.Items, snapshotDTO(item, now))
		}
		return nil
	})
	return out, err
}

func (s *Service) GetSnapshot(ctx context.Context, principal authorization.Principal, workspaceID, applicationID, snapshotID string) (result Snapshot, err error) {
	err = s.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.SourceRead); err != nil {
			return err
		}
		if !store.ValidID(snapshotID) {
			return authorization.ErrNotFound
		}
		var snapshot snapshotRecord
		// Filter to verified states: upload sessions share the snapshot table, so
		// PENDING/UPLOADED rows must surface as ErrNotFound like unknown IDs.
		if err := tx.First(&snapshot, "id = ? AND workspace_id = ? AND application_id = ? AND state IN ?", snapshotID, workspaceID, applicationID, []string{StateReady, StateExpired}).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		result = snapshotDTO(snapshot, time.Now())
		return nil
	})
	return result, err
}

// OpenSnapshot 返回的读取句柄由调用者关闭；授权在打开时复核，传输层仍负责截止时间。
// 过期元数据可查询，过期原始内容不可读取。物理回收由系统级 Cleanup 执行：确认无
// 在途构建引用后才删除文件；保留文件不代表延长源快照的可用有效期。
// Authorization and metadata reading run in a short read-locked transaction
// (via Access.Authorize) that closes before the object-store stream opens, so
// no Access.mu read lock and no PostgreSQL transaction/row lock are held
// while bytes stream from the object store.
func (s *Service) OpenSnapshot(ctx context.Context, principal authorization.Principal, workspaceID, applicationID, snapshotID string) (reader io.ReadCloser, result Snapshot, err error) {
	release, err := s.acquireOpenSlot(ctx)
	if err != nil {
		return nil, result, err
	}
	defer release()
	var snapshot snapshotRecord
	err = s.access.Authorize(ctx, principal, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.SourceRead); err != nil {
			return err
		}
		if !store.ValidID(snapshotID) {
			return authorization.ErrNotFound
		}
		// entries is a multi-MB JSONB file list this path never uses; omit it
		// so authorization stays a cheap metadata read.
		if err := tx.Omit("entries").First(&snapshot, "id = ? AND workspace_id = ? AND application_id = ?", snapshotID, workspaceID, applicationID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if snapshot.State != StateReady {
			return ErrNotReady
		}
		if !snapshot.ExpiresAt.After(time.Now()) {
			return ErrExpired
		}
		return nil
	})
	if err != nil {
		return nil, result, err
	}
	// Access.mu and the DB transaction are released: the object-store open
	// runs with no database locks held.
	file, size, err := s.openStored(ctx, snapshot.StorageKey)
	if err != nil {
		return nil, result, err
	}
	if size != snapshot.CompressedBytes {
		file.Close()
		return nil, result, ErrUnavailable
	}
	return file, snapshotDTO(snapshot, time.Now()), nil
}

// acquireOpenSlot 在进入数据库事务与行锁之前获取并发信号量，确保对象存储慢响应
// 不会占满整个数据库连接池；拿到读取流后由调用方 defer 立刻释放槽位。
func (s *Service) acquireOpenSlot(ctx context.Context) (func(), error) {
	if s.openSem == nil {
		return func() {}, nil
	}
	select {
	case s.openSem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-s.openSem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (r *cancelOnCloseReader) Close() error {
	var err error
	r.once.Do(func() {
		err = r.ReadCloser.Close()
		r.cancel()
	})
	return err
}

// openStored 打开已存储的归档并返回其长度。键必须通过存储键模式校验；对象缺失或
// 存储不可用都对外表现为 ErrUnavailable（“请重新上传”），不暴露存储的内部错误。
// 仅用 txStoreTimeout 限制事务内等待响应头阶段；打开成功后保持父 context 活性直到流关闭。
// 调用方负责关闭，并应核对长度与数据库记录一致。
func (s *Service) openStored(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if !storageKeyPattern.MatchString(key) {
		return nil, 0, ErrUnavailable
	}
	openCtx, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	var timer *time.Timer
	if s.txStoreTimeout > 0 {
		timer = time.AfterFunc(s.txStoreTimeout, func() {
			timedOut.Store(true)
			cancel()
		})
	}
	reader, size, err := s.store.Open(openCtx, objectKey(key))
	stopped := true
	if timer != nil {
		stopped = timer.Stop()
	}
	if err != nil {
		cancel()
		if timedOut.Load() && ctx.Err() == nil {
			return nil, 0, ErrUnavailable
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, err
		}
		return nil, 0, ErrUnavailable
	}
	if !stopped && timedOut.Load() {
		_ = reader.Close()
		cancel()
		return nil, 0, ErrUnavailable
	}
	return &cancelOnCloseReader{ReadCloser: reader, cancel: cancel}, size, nil
}

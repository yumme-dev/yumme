package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// acquireUploadSlot takes one bounded upload reception slot before streaming
// archive bytes into the object store; the slot is released by the returned
// func. Bursty uploads therefore queue here instead of each allocating part
// buffers, bounding the process-wide memory footprint of concurrent
// receptions (defaultMaxConcurrentUploads).
func acquireUploadSlot(ctx context.Context) (func(), error) {
	select {
	case uploadSem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-uploadSem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// PutUpload 仅接受上传会话既定的一份完整内容。中断不会修改会话状态，可以整包重传。
// reader 必须遵守外层传输 deadline/关闭语义：此处仅在 Read 边界检查 context，
// 不通过无法取消的 goroutine 读取阻塞 reader。HTTP 层应设置绝对读截止时间。
//
// 收包、摘要校验与写入对象存储全部在数据库事务外：慢上传不占用连接池连接与会话行锁，
// 其他空间的查询与权限修改照常进行。短事务只在提交点锁定会话、复核权限、
// 有效期与状态后把同一行从 PENDING 推进到 UPLOADED；复制到最终键已成功而提交失败
// （如中途撤权）时对象按会话派生键留存，后续重试按摘要核实并恢复，绝不覆盖异物。
func (s *Service) PutUpload(ctx context.Context, principal authorization.Principal, workspaceID, applicationID, sessionID string, reader io.Reader) (result Upload, err error) {
	if reader == nil {
		return result, authorization.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, UploadLifetime)
	defer cancel()
	if err := s.authorize(ctx, principal, workspaceID, applicationID, authorization.SourceUpload); err != nil {
		return result, err
	}
	// 事务外预读会话事实；与提交之间的状态变化由短事务锁定后复核兜底。
	session, err := s.loadSession(s.db.WithContext(ctx), principal, workspaceID, applicationID, sessionID)
	if err != nil {
		return result, err
	}
	if session.State != StatePending {
		return result, authorization.ErrConflict
	}
	if !session.ExpiresAt.After(time.Now()) {
		return result, ErrExpired
	}
	id, err := security.NewID("part")
	if err != nil {
		return result, err
	}
	// 流式收包前领取有界并发槽位：突发的上传在信号量上排队，而不是各自
	// 分配接收缓冲，把并发收包的内存占用上限固定在 defaultMaxConcurrentUploads。
	// 会话与授权事实已核对完毕，无效请求不占用槽位。
	releaseSlot, err := acquireUploadSlot(ctx)
	if err != nil {
		return result, err
	}
	defer releaseSlot()
	// 每个请求先写自己的临时对象，校验通过后才复制到会话的最终键。并发的两个请求
	// 因此互不覆盖：校验失败的请求只删自己的临时对象，不会破坏另一个请求已经提交的内容。
	temporary := partPrefix + id
	// 失败常由 ctx 取消或超时引起，清理必须使用独立的、带超时的 context。
	// 复制成功后临时对象已无用，删除为幂等空操作。
	defer func() {
		cleanup, release := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer release()
		_ = s.store.Delete(cleanup, temporary)
	}()
	digest := sha256.New()
	count, putErr := s.store.Put(ctx, temporary, io.TeeReader(io.LimitReader(readWithContext{ctx, reader}, session.CompressedBytes+1), digest))
	if putErr != nil {
		if errors.Is(putErr, objectstore.ErrUnavailable) || errors.Is(putErr, objectstore.ErrInvalid) {
			return result, ErrUnavailable
		}
		return result, putErr
	}
	if count != session.CompressedBytes || hex.EncodeToString(digest.Sum(nil)) != session.SHA256 {
		return result, ErrContent
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// 复制到会话的最终键放在数据库事务之前：服务端复制对大对象可能要几秒，
	// 不应占用连接池连接与会话行锁。提交失败（撤权、过期、并发提交）时对象按会话键留存，
	// 后续重试按摘要核实复用，绝不覆盖异物；并发的两个请求内容必然相同（都已通过摘要校验）。
	finalKey := objectKey(session.StorageKey)
	if _, statErr := s.store.Stat(ctx, finalKey); statErr == nil {
		// 进程在上次复制后、事务提交前崩溃时只复用相同内容，不覆盖异物。
		if err := s.checkContent(ctx, session.StorageKey, session); err != nil {
			return result, err
		}
	} else if !errors.Is(statErr, objectstore.ErrNotFound) {
		return result, ErrUnavailable
	} else if err := s.store.Copy(ctx, temporary, finalKey); err != nil {
		return result, ErrUnavailable
	}
	tx := s.db.WithContext(store.WithActor(ctx, principal.UserID)).Begin()
	if tx.Error != nil {
		return result, tx.Error
	}
	defer tx.Rollback()
	session, err = s.lockSession(tx, principal, workspaceID, applicationID, sessionID)
	if err != nil {
		if errors.Is(err, authorization.ErrNotFound) {
			// 会话行已不存在：上传跨过了会话到期时间且行已被人工清理，
			// 刚写出的最终对象不再有任何行引用，只能在这里删除。
			s.deleteOrphanObject(ctx, finalKey)
		}
		return result, err
	}
	if session.State == StateExpired || (session.State == StatePending && !session.ExpiresAt.After(time.Now())) {
		// 会话已死且没有任何已提交内容引用最终对象：回收刚复制的对象，
		// 避免留下无人引用的孤儿。并发成功提交必然表现为 UPLOADED（行锁串行），
		// 绝不会走进这个分支。
		s.deleteOrphanObject(ctx, finalKey)
		return result, ErrExpired
	}
	if session.State != StatePending {
		return result, authorization.ErrConflict
	}
	if !session.ExpiresAt.After(time.Now()) {
		return result, ErrExpired
	}
	if err := tx.Model(&session).Update("state", StateUploaded).Error; err != nil {
		return result, err
	}
	if err := audit.Record(tx, principal.UserID, "source.upload.receive", "source_snapshot", session.ID, &workspaceID, &applicationID); err != nil {
		return result, err
	}
	if err := s.commitAuthorized(ctx, principal, workspaceID, applicationID, tx); err != nil {
		return result, err
	}
	session.State = StateUploaded
	return uploadDTO(session), nil
}

// deleteOrphanObject 删除无人引用的最终对象，使用独立超时避免调用方取消吞掉清理。
func (s *Service) deleteOrphanObject(ctx context.Context, key string) {
	cleanup, release := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer release()
	_ = s.store.Delete(cleanup, key)
}

func (s *Service) checkContent(ctx context.Context, key string, session snapshotRecord) error {
	file, _, err := s.openStored(ctx, key)
	if err != nil {
		return err
	}
	defer file.Close()
	digest := sha256.New()
	count, err := io.Copy(digest, io.LimitReader(readWithContext{ctx, file}, session.CompressedBytes+1))
	if err != nil {
		// 读的是存储里的对象流：连接重置、响应被截断都是存储故障，不带出底层网络错误文本。
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrUnavailable
	}
	if count != session.CompressedBytes || hex.EncodeToString(digest.Sum(nil)) != session.SHA256 {
		return ErrContent
	}
	return nil
}

// CompleteUpload 仅校验归档，不解包或执行源码。Inspect 在数据库事务外：
// 归档校验是本入口最重的一步，不应占用连接池连接与会话行锁。快照与上传会话
// 共用同一行与同一对象键，对象存储没有改名，也就没有“改名成功而事务未提交”的
// 中间态；重试按同一个键重新校验即可恢复。验证通过后同一行推进到 READY，
// 逻辑存储键改为 snapshot_ 前缀并延长有效期。
func (s *Service) CompleteUpload(ctx context.Context, principal authorization.Principal, workspaceID, applicationID, sessionID string) (result Snapshot, err error) {
	ctx, cancel := context.WithTimeout(ctx, UploadLifetime)
	defer cancel()
	if err := s.authorize(ctx, principal, workspaceID, applicationID, authorization.SourceUpload); err != nil {
		return result, err
	}
	session, err := s.loadSession(s.db.WithContext(ctx), principal, workspaceID, applicationID, sessionID)
	if err != nil {
		return result, err
	}
	// 幂等重放：READY 行与文件不可变，入口授权已通过时可直接返回既有事实。
	if session.State == StateReady {
		return snapshotDTO(session, time.Now()), nil
	}
	if !session.ExpiresAt.After(time.Now()) {
		return result, ErrExpired
	}
	if session.State != StateUploaded {
		return result, ErrNotReady
	}
	file, _, err := s.openStored(ctx, session.StorageKey)
	if err != nil {
		return result, err
	}
	stream := &storageStream{reader: file}
	inspected, inspectErr := sourcearchive.Inspect(ctx, stream, sourcearchive.ArchiveOptions{Dockerfile: session.Dockerfile, ExpectedSHA256: session.SHA256, Limits: s.limits})
	closeErr := file.Close()
	if inspectErr != nil {
		return result, stream.classify(inspectErr)
	}
	if closeErr != nil {
		return result, closeErr
	}
	if inspected.CompressedBytes != session.CompressedBytes {
		return result, ErrContent
	}
	tx := s.db.WithContext(store.WithActor(ctx, principal.UserID)).Begin()
	if tx.Error != nil {
		return result, tx.Error
	}
	defer tx.Rollback()
	session, err = s.lockSession(tx, principal, workspaceID, applicationID, sessionID)
	if err != nil {
		return result, err
	}
	if session.State == StateReady {
		// 并发 CompleteUpload 已提交：返回既有快照，绝不重复改行。
		if err := s.commitAuthorized(ctx, principal, workspaceID, applicationID, tx); err != nil {
			return result, err
		}
		return snapshotDTO(session, time.Now()), nil
	}
	if !session.ExpiresAt.After(time.Now()) {
		return result, ErrExpired
	}
	if session.State != StateUploaded {
		return result, ErrNotReady
	}
	now := time.Now().UTC()
	// Struct + Select keeps the JSONB entries serializer active and writes the
	// full READY projection in one UPDATE on the SAME row.
	ready := snapshotRecord{State: StateReady, StorageKey: snapshotKey(session), ExpandedBytes: inspected.ExpandedBytes, FileBytes: inspected.FileBytes, EntryCount: int64(len(inspected.Entries)), Dockerfile: inspected.Dockerfile, Entries: inspected.Entries, CompletedAt: &now, ExpiresAt: now.Add(SnapshotRetention)}
	if err := tx.Model(&session).Select("state", "storage_key", "expanded_bytes", "file_bytes", "entry_count", "dockerfile", "entries", "completed_at", "expires_at", "updated_by").Updates(ready).Error; err != nil {
		return result, err
	}
	if err := audit.Record(tx, principal.UserID, "source.snapshot.complete", "source_snapshot", session.ID, &workspaceID, &applicationID); err != nil {
		return result, err
	}
	if err := s.commitAuthorized(ctx, principal, workspaceID, applicationID, tx); err != nil {
		return result, err
	}
	session.State = StateReady
	session.StorageKey = snapshotKey(session)
	session.ExpandedBytes = inspected.ExpandedBytes
	session.FileBytes = inspected.FileBytes
	session.EntryCount = int64(len(inspected.Entries))
	session.Dockerfile = inspected.Dockerfile
	session.Entries = inspected.Entries
	session.CompletedAt = &now
	session.ExpiresAt = now.Add(SnapshotRetention)
	return snapshotDTO(session, now), nil
}

// storageStream 记录对象存储流的第一个非 EOF 读错误。归档校验把任何读错误都当成归档损坏
// （400，并带出底层错误文本）；而对象来自网络存储时，连接重置或响应被截断是存储故障，
// 用户重做归档没有用，客户端也应当把它当作可重试的不可用。
type storageStream struct {
	reader  io.Reader
	failure error
}

func (s *storageStream) Read(p []byte) (int, error) {
	n, err := s.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && s.failure == nil {
		s.failure = err
	}
	return n, err
}

// classify 在底层流失败时把校验错误换成存储故障：调用方取消与超时原样透传，
// 其余统一为 ErrUnavailable，不带出存储地址等底层文本。没有读错误时校验错误原样返回。
func (s *storageStream) classify(inspectErr error) error {
	if s.failure == nil {
		return inspectErr
	}
	if errors.Is(s.failure, context.Canceled) || errors.Is(s.failure, context.DeadlineExceeded) {
		return s.failure
	}
	return ErrUnavailable
}

type readWithContext struct {
	ctx    context.Context
	reader io.Reader
}

func (r readWithContext) Read(bytes []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(bytes)
}

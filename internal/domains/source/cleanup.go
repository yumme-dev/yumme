// cleanup.go 实现过期上传会话与源码快照的系统级回收。
// 系统维护没有用户主体：不经过 authorization 授权，也不写 audit.Record
// （audit_events.actor_id 记录真实操作者），
// 结果经返回值交由调用方记录与监控。
package source

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 终态构建列表照抄 internal/domains/build 的构建状态约束（编译期常量拼接，
// 与 build 包状态机同步演进）。READY 快照被在途构建引用时本轮跳过：
// 构建受理与下载授权都依赖该文件仍然可读。
const terminalBuildStatesSQL = "'" + build.Succeeded + "','" + build.Failed + "','" + build.Canceled + "','" + build.TimedOut + "','" + build.Lost + "'"

// cleanupTarget 是待回收条目的最小事实集。
type cleanupTarget struct {
	ID string
}

// Cleanup 回收过期数据，本轮最多处理 limit 行（<=0 返回 ErrInvalid），now 由
// 调用方传入；removed 是本轮成功回收的条目数（置 EXPIRED 保留行也计为回收）。
//
// 上传会话与快照合并为同一张 source_snapshots 表后，回收只针对
// `state <> 'EXPIRED' AND expires_at <= now` 的行：
//   - PENDING/UPLOADED 过期会话：删 storage_key 对象，行置 EXPIRED（保留审计历史）；
//   - READY 过期快照、无在途构建引用：删对象，行置 EXPIRED 保留供构建历史引用；
//   - READY 过期快照、被非终态构建引用：本轮完全跳过（在途构建仍需读文件）；
//   - 收包临时 part 对象寿命超限（进程崩溃遗留，正常路径由 defer 删除）：按修改
//     时间有界删除。
//
// 每条先删对象再改行：对象不存在视为已删，行更新失败时下一轮重试仍能先处理对象；
// 对象删除失败则不触碰行，保持整轮可重试。单条失败记录后继续（errors.Join 汇总），
// 不中断整轮。孤儿快照对象（无对应行）不在本轮扫描范围，留待运维工具处理。
func (s *Service) Cleanup(ctx context.Context, now time.Time, limit int) (removed int, err error) {
	if limit <= 0 {
		return 0, authorization.ErrInvalid
	}
	var failures []error
	targets, selectErr := s.selectExpiredSnapshots(ctx, now, limit)
	if selectErr != nil {
		failures = append(failures, fmt.Errorf("选取过期快照: %w", selectErr))
	} else {
		for _, target := range targets {
			if ctx.Err() != nil {
				failures = append(failures, ctx.Err())
				break
			}
			count, targetErr := s.cleanupSnapshot(ctx, target, now)
			removed += count
			if targetErr != nil {
				failures = append(failures, fmt.Errorf("回收快照 %s: %w", target.ID, targetErr))
			}
		}
	}
	// 收包临时对象的兜底回收：收包已移到数据库事务外，进程崩溃遗留的半包
	// 不再有任何行可循，只能按文件名模式与寿命清理。
	count, sweepErr := s.sweepOrphanParts(ctx, now, limit)
	removed += count
	if sweepErr != nil {
		failures = append(failures, fmt.Errorf("回收遗留收包文件: %w", sweepErr))
	}
	return removed, errors.Join(failures...)
}

// selectExpiredSnapshots 选取全部非 EXPIRED 且已过期的行（PENDING/UPLOADED
// 会话与 READY 快照统一回收）；在途构建引用的 READY 条目在执行阶段复核后跳过。
// entries 不进扫描投影：多 MB 的 JSONB 文件清单与回收判定无关。
func (s *Service) selectExpiredSnapshots(ctx context.Context, now time.Time, limit int) ([]cleanupTarget, error) {
	var targets []cleanupTarget
	err := s.db.WithContext(ctx).Table("source_snapshots").
		Omit("entries").
		Select("id").
		Where("state <> ? AND expires_at <= ?", StateExpired, now).
		Order("expires_at, id").
		Limit(limit).
		Scan(&targets).Error
	return targets, err
}

// removeStored 删除对象，使“对象已删”先于行变更；对象不存在视为已删除（Delete 幂等）。
// 存储键必须通过模式校验，删除一律限定在 objectPrefix 之下，并受限于事务短超时。
func (s *Service) removeStored(ctx context.Context, key string) error {
	if !storageKeyPattern.MatchString(key) {
		return ErrUnavailable
	}
	if s.txStoreTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.txStoreTimeout)
		defer cancel()
	}
	return s.store.Delete(ctx, objectKey(key))
}

// cleanupSnapshot 处理单个过期行。事务内持行锁重读并复核引用事实，防止
// 选取与执行之间引用关系变化；单条失败由调用方记录后继续。
func (s *Service) cleanupSnapshot(ctx context.Context, target cleanupTarget, now time.Time) (int, error) {
	processed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var snapshot snapshotRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&snapshot, "id = ?", target.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // 并发清理已回收
		}
		if err != nil {
			return err
		}
		if snapshot.State == StateExpired || snapshot.ExpiresAt.After(now) {
			return nil // 状态或有效期已变化，跳过本轮
		}
		if snapshot.State == StateReady {
			// 在途构建依赖快照文件，本轮完全跳过。
			var active int64
			if err := tx.Table("builds").Where("workspace_id = ? AND application_id = ? AND source_snapshot_id = ? AND state NOT IN ("+terminalBuildStatesSQL+")", snapshot.WorkspaceID, snapshot.ApplicationID, snapshot.ID).Count(&active).Error; err != nil {
				return err
			}
			if active > 0 {
				return nil
			}
		}
		// 构建受理和下载授权均持有快照共享锁。在锁内检查引用后才能删除文件。
		if err := s.removeStored(ctx, snapshot.StorageKey); err != nil {
			return err
		}
		// The schema CHECK ties completed_at to the READY state
		// ((state = 'READY') = (completed_at IS NOT NULL)), so expiring a row
		// must clear completed_at as well; the row stays for build history.
		// Resetting entries to an empty JSONB array releases the multi-MB TOAST
		// storage held by expired snapshots instead of pinning it forever.
		result := tx.Exec("UPDATE source_snapshots SET state = ?, completed_at = NULL, entries = '[]'::jsonb WHERE id = ? AND state = ?", StateExpired, snapshot.ID, snapshot.State)
		if result.Error != nil {
			return result.Error
		}
		processed = result.RowsAffected > 0
		return nil
	})
	if err != nil {
		return 0, err
	}
	if processed {
		return 1, nil
	}
	return 0, nil
}

// partFilePattern 匹配收包临时对象名（security.NewID("part") 派生）。兜底回收只列出
// partPrefix 下的对象，最终对象在另一个前缀、名字也不匹配 upload_ 模式，
// 前缀与名字双重保证绝不误删已提交的内容。
var partFilePattern = regexp.MustCompile(`^part_[0-9a-f]{32}$`)

// orphanPartLifetime 是收包临时对象的兜底寿命：正常路径 part 对象由 defer
// 删除且收包自带 UploadLifetime 截止，超过寿命的 part 对象只可能是进程崩溃
// 遗留的半包，删除不影响任何活跃上传。
const orphanPartLifetime = time.Hour

// sweepOrphanParts 回收进程崩溃遗留的收包临时对象：只删修改时间早于
// orphanPartLifetime 的 part 对象，每轮最多 limit 个；失败记录后继续。
// 修改时间来自存储服务端的时钟，与控制面时钟可能有秒到分钟级偏差，而寿命阈值是
// 1 小时、正常收包截止是 UploadLifetime（10 分钟），安全边际足够。
func (s *Service) sweepOrphanParts(ctx context.Context, now time.Time, limit int) (int, error) {
	cutoff := now.Add(-orphanPartLifetime)
	removed := 0
	var failures []error
	stop := errors.New("达到本轮回收上限")
	err := s.store.List(ctx, partPrefix, func(info objectstore.Info) error {
		if removed >= limit {
			return stop
		}
		name := strings.TrimPrefix(info.Key, partPrefix)
		if !partFilePattern.MatchString(name) || info.LastModified.After(cutoff) {
			return nil
		}
		if err := s.store.Delete(ctx, info.Key); err != nil {
			failures = append(failures, fmt.Errorf("回收 %s: %w", name, err))
			return nil
		}
		removed++
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		failures = append(failures, err)
	}
	return removed, errors.Join(failures...)
}

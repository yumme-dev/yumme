package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/build"
	"go.uber.org/zap"
)

// Background loop cadence: artifact verification hits external registries, so it
// avoids tight 1s database polling loops that would amplify transient outages.
const (
	reconcileInterval = 5 * time.Second
	verifyInterval    = 30 * time.Second
	sweepInterval     = 30 * time.Second
	publishInterval   = 10 * time.Second
	cleanupInterval   = 10 * time.Minute
	// 仓库清单回收是低频批处理：保留窗口内的产物本就长期驻留，按小时推进即可；
	// 删除是网络操作且逐条守卫，租约窗口覆盖单轮批处理的上限。
	registryGCInterval = time.Hour
	registryGCLeaseTTL = 5 * time.Minute
	// 数据库备份调度按分钟推进：策略的 cron 精度是分钟，下一轮窗口由领域内
	// next_run_at 幂等去重，多副本抢不到租约也不会漏调度。陈旧任务收敛按
	// 2 分钟推进，覆盖 30 分钟无进展超时的判定粒度。
	backupScheduleInterval  = time.Minute
	backupScheduleLeaseTTL  = 3 * time.Minute
	backupReconcileInterval = 2 * time.Minute
	backupReconcileLeaseTTL = 5 * time.Minute
	// 通知投递 outbox 按 5 秒推进：投递是外部网络操作且逐条守卫，30 秒租约
	// 覆盖单批上限，多副本抢不到租约的副本下一轮重试即可（Wave 1C：唯一新增
	// 的常驻循环，不含任何告警引擎）。
	notificationDispatchInterval = 5 * time.Second
	notificationDispatchLeaseTTL = 30 * time.Second
)

// Lease TTLs keep singleton loops single-owner across replicas: roughly 3x
// the interval for the fast loops so failover lands within one lost cycle,
// and a fixed 120s window for the 10-minute cleanup loops (they run rarely,
// so a dead holder hands off within two minutes without per-tick renewals).
const (
	reconcileLeaseTTL = 15 * time.Second
	verifyLeaseTTL    = 90 * time.Second
	publishLeaseTTL   = 30 * time.Second
	sweepLeaseTTL     = 90 * time.Second
	cleanupLeaseTTL   = 120 * time.Second
)

// lifecycle 拥有控制面进程内请求外后台循环的生命周期。
// 这些循环只做数据库收敛与外部验证，任务派发由 worker 网关在已认证连接内完成，
// 不在这里重复调度，避免同一次执行被双份投递。
type lifecycle struct {
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	closed     atomic.Bool
	lease      *redisLease
	leaseNames []string
}

func (s *Server) startLifecycle() *lifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	l := &lifecycle{cancel: cancel, lease: newRedisLease(s.ownedRedis, "")}
	// Each run registers its lease name so Close can release them; with a
	// nil Redis client TryAcquireOrRenew always succeeds and behavior is
	// identical to the single-replica loop.
	run := func(name string, interval, leaseTTL time.Duration, fn func(context.Context)) {
		l.leaseNames = append(l.leaseNames, name)
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					acquired, err := l.lease.TryAcquireOrRenew(ctx, name, leaseTTL)
					if err != nil {
						// Fail closed: a Redis outage skips the tick everywhere
						// instead of making every replica duplicate the work.
						s.Log.Warn("控制面后台循环租约获取失败，本轮跳过", zap.String("scope", name), zap.Error(err))
						continue
					}
					if !acquired {
						// Another replica owns this loop's lease this tick.
						continue
					}
					fn(ctx)
				}
			}
		}()
	}
	report := func(scope string) func(error) {
		return func(err error) {
			if err != nil {
				s.Log.Error("控制面后台循环失败", zap.String("scope", scope), zap.Error(err))
			}
		}
	}
	// 构建断线/超时恢复与资格失效收敛；LOST 保留占用，不改派。
	run("build.reconcile", reconcileInterval, reconcileLeaseTTL, func(ctx context.Context) {
		report("build.reconcile")(s.Builds.Reconcile(ctx, time.Now().UTC()))
	})
	// 产物独立验证：不以 worker 成功结论为事实，网络暂不可用时保留待验证状态重试。
	run("build.verify", verifyInterval, verifyLeaseTTL, func(ctx context.Context) {
		report("build.verify")(s.Builds.VerifyPending(ctx, s.artifactVerifier, 16))
	})
	// 自动发布：构建成功且产物 VERIFIED 后按冻结配置受理发布；幂等且单个失败不中断整轮。
	run("deployment.publish", publishInterval, publishLeaseTTL, func(ctx context.Context) {
		report("deployment.publish")(func() error { _, err := s.Deployments.AutoPublish(ctx, 16); return err }())
	})
	// 观察收敛：过期运行观察置为 UNKNOWN，不伪造停止或成功。
	run("deployment.sweep", sweepInterval, sweepLeaseTTL, func(ctx context.Context) {
		report("deployment.sweep")(s.Deployments.Sweep(ctx, time.Now()))
	})
	// 源码清理：过期上传与无引用快照回收（在途构建的文件绝不删除）。
	// Cleanup 自身有界且逐条守卫，循环按较慢节奏推进，失败仅记录下次重试。
	run("source.cleanup", cleanupInterval, cleanupLeaseTTL, func(ctx context.Context) {
		report("source.cleanup")(func() error {
			_, err := s.Sources.Cleanup(ctx, time.Now().UTC(), 100)
			return err
		}())
	})
	// 仓库清单回收：引用核对后的无主镜像 manifest 删除，发布引用与保留窗口内的
	// 产物绝不清除；删除是网络操作且逐条守卫，单个失败不中断整轮。
	run("registry.gc", registryGCInterval, registryGCLeaseTTL, func(ctx context.Context) {
		report("registry.gc")(func() error {
			_, err := s.Builds.PruneArtifacts(ctx, s.artifactDeleter, build.DefaultKeepArtifactsPerApp, build.DefaultPruneArtifactBatch)
			return err
		}())
	})
	// 数据库备份：到期策略幂等受理排队任务（领取与派发由已认证 worker 网关
	// 在连接内完成，这里不重复派发），并按超时收敛陈旧的 RUNNING 任务。
	run("backup.schedule", backupScheduleInterval, backupScheduleLeaseTTL, func(ctx context.Context) {
		report("backup.schedule")(func() error { _, err := s.Backups.ScheduleDue(ctx, time.Now().UTC(), 32); return err }())
	})
	run("backup.reconcile", backupReconcileInterval, backupReconcileLeaseTTL, func(ctx context.Context) {
		report("backup.reconcile")(func() error { _, err := s.Backups.ReconcileStale(ctx, time.Now().UTC()); return err }())
	})
	// 通知投递出站批处理：租约保证单副本投递，每个实例 ID 一批，最多 20 条；
	// 通知服务未装配（理论上不可能）时静默跳过。这里只有 dispatch 循环——
	// 没有告警引擎、告警表或告警判定循环。
	if s.Notifications != nil {
		run("notification.dispatch", notificationDispatchInterval, notificationDispatchLeaseTTL, func(ctx context.Context) {
			report("notification.dispatch")(func() error {
				_, err := s.Notifications.DispatchBatch(ctx, s.instanceID, 20)
				return err
			}())
		})
	}
	// 授权请求清理：authorize 允许匿名发起，过期 oauth_requests 若不清理会无界增长。
	if s.OAuth != nil {
		run("oauth.cleanup", cleanupInterval, cleanupLeaseTTL, func(ctx context.Context) {
			report("oauth.cleanup")(func() error {
				_, err := s.OAuth.CleanupExpiredRequests(ctx, 500)
				return err
			}())
		})
	}
	// 过期瞬态行清理：一次性激活/重置令牌、共享幂等键与已消费的 oauth_sessions
	// 由 SweepTransient 统一收敛，防止无界增长。
	run("transient.cleanup", cleanupInterval, cleanupLeaseTTL, func(ctx context.Context) {
		report("transient.cleanup")(s.SweepTransient(ctx))
	})
	return l
}

// Close 先停后台循环再由调用方关闭数据库，保证循环不会使用已关闭的连接。
func (l *lifecycle) Close() {
	if l == nil || !l.closed.CompareAndSwap(false, true) {
		return
	}
	l.cancel()
	l.wg.Wait()
	// Release every loop lease on a fresh background context: the lifecycle
	// ctx is already canceled here, and Release must still reach Redis so a
	// graceful shutdown hands the singleton loops to surviving replicas
	// immediately instead of after the TTL expires.
	for _, name := range l.leaseNames {
		l.lease.Release(context.Background(), name)
	}
}

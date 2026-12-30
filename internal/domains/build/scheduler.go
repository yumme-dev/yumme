package build

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func verifyWorker(tx *gorm.DB, w WorkerIdentity) error {
	if w.ClusterID == "" || w.WorkerID == "" || w.CertificateSerial == "" {
		return authorization.ErrUnauthenticated
	}
	var count int64
	err := tx.Table("worker_certificates c").Joins("JOIN clusters n ON n.id = c.cluster_id AND n.worker_id = c.worker_id").Where("c.serial = ? AND c.cluster_id = ? AND c.worker_id = ? AND c.revoked_at IS NULL AND c.not_before <= NOW() AND c.not_after > NOW() AND n.status IN ('ACTIVE','DRAINING')", w.CertificateSerial, w.ClusterID, w.WorkerID).Count(&count).Error
	if err != nil {
		return err
	}
	if count != 1 {
		return authorization.ErrUnauthenticated
	}
	return nil
}
func saveBuild(tx *gorm.DB, b *buildRecord) error { b.Version++; return tx.Save(b).Error }

// enqueueBuildFailedNotification 在调用方事务内写入 BUILD_FAILED outbox 事件
// （transactional outbox：状态迁移与投递行同事务提交）。载荷只含脱敏的构建
// 标识、状态、错误码与平台，绝不含凭据、令牌或带凭据的 URL。Canceled 与
// 已是终态的收敛写不产生通知。
func enqueueBuildFailedNotification(tx *gorm.DB, b buildRecord) error {
	return notification.EnqueueInTx(tx, notification.Event{
		EventType:     notification.EventBuildFailed,
		WorkspaceID:   b.WorkspaceID,
		ApplicationID: b.ApplicationID,
		ClusterID:     clusterIDOf(b.ClusterID),
		DedupKey:      "build:" + b.ID + ":failed",
		Title:         "构建失败",
		Summary:       "应用构建未成功结束，请查看构建日志与错误码。",
		Fields: map[string]string{
			"buildId":   b.ID,
			"state":     b.State,
			"errorCode": b.ErrorCode,
			"platform":  b.Platform,
		},
	})
}

// notifyBuildFailedIfTerminal 首次进入失败终态（FAILED/TIMED_OUT/LOST）时在
// 同一事务投递 outbox 事件；CANCELED 与从终态收敛的写入绝不通知。
func notifyBuildFailedIfTerminal(tx *gorm.DB, b *buildRecord, previousState string) error {
	if previousState == b.State || terminal(previousState) || (b.State != Failed && b.State != TimedOut && b.State != Lost) {
		return nil
	}
	return enqueueBuildFailedNotification(tx, *b)
}

func finish(tx *gorm.DB, b *buildRecord, state, code string) error {
	now := time.Now().UTC()
	previousState := b.State
	b.State = state
	b.ErrorCode = code
	b.FinishedAt = &now
	if err := saveBuild(tx, b); err != nil {
		return err
	}
	return notifyBuildFailedIfTerminal(tx, b, previousState)
}
func requestStop(tx *gorm.DB, b *buildRecord, reason string) error {
	b.DesiredState = "CANCEL"
	b.StopReason = reason
	if b.State == Queued {
		state := Canceled
		if reason == "TIMEOUT" {
			state = TimedOut
		}
		return finish(tx, b, state, "")
	}
	if !terminal(b.State) {
		b.State = Canceling
	}
	// 请求停止后立即可重投；用数据库时钟与领取侧 NOW() 保持同一时间基准。
	if err := tx.Model(&attemptRecord{}).Where("build_id = ?", b.ID).Update("next_dispatch_at", gorm.Expr("NOW()")).Error; err != nil {
		return err
	}
	// Artifact facts live on the build row: a verifying artifact of a stopped
	// build becomes residual instead of blocking cancellation.
	if err := tx.Model(&buildRecord{}).Where("id = ? AND artifact_state = 'VERIFYING'", b.ID).Update("artifact_state", "RESIDUAL").Error; err != nil {
		return err
	}
	var a attemptRecord
	if err := tx.Where("build_id = ?", b.ID).Take(&a).Error; err != nil {
		return err
	}
	// worker 成功后尚在仓库验证阶段，也已经有停止证明；不必等不存在的活动 Job。
	if a.StoppedAt != nil && !terminal(b.State) {
		state := Canceled
		if reason == "TIMEOUT" {
			state = TimedOut
		}
		return finish(tx, b, state, "")
	}
	return saveBuild(tx, b)
}
func (s *Service) eligible(tx *gorm.DB, b buildRecord) (bool, error) {
	var user model.User
	if err := tx.First(&user, "id = ?", b.ActorID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if user.Status != model.UserActive {
		return false, nil
	}
	p := authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion, InstanceAdmin: user.InstanceAdmin}
	// GIT builds clone from the repository instead of consuming a source
	// snapshot, so SourceRead is only required for SNAPSHOT builds.
	actions := []authorization.Action{authorization.BuildWrite}
	if b.SourceType != SourceTypeGit {
		actions = append(actions, authorization.SourceRead)
	}
	for _, action := range actions {
		if _, _, err := s.access.Application(tx, p, b.WorkspaceID, b.ApplicationID, action); err != nil {
			if errors.Is(err, authorization.ErrNotFound) || errors.Is(err, authorization.ErrDenied) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

// effectiveClusterCapacity resolves the cluster's concurrent build slot count
// from its concurrency mode: MANUAL pins to capacity, AUTO (the default)
// follows the worker-reported auto_capacity.
func effectiveClusterCapacity(c clusterRecord) int {
	return buildconcurrency.EffectiveNodeCapacity(c.ConcurrencyMode, c.AutoCapacity, c.Capacity)
}

// Claim 只持数据库锁，不投递网络。cluster 与 workspace 的容量均计算仍 occupied
// 的 attempt；同一应用同时至多一个 occupied attempt（其他应用不受阻塞，最多扫描
// 32 个排队构建做无队头阻塞的匹配）。
func (s *Service) Claim(ctx context.Context, w WorkerIdentity) (Dispatch, error) {
	var out Dispatch
	claimed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := verifyWorker(tx, w); err != nil {
			return err
		}
		// Lock and verify the claiming worker's cluster row first: the row
		// lock also serializes capacity accounting for concurrent claimers of
		// the same cluster.
		var cluster clusterRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cluster, "id = ?", w.ClusterID).Error; err != nil {
			return missing(err)
		}
		now := time.Now()
		// The claiming cluster must expose a supported platform (linux/amd64
		// or linux/arm64); clusterReady covers the remaining eligibility facts.
		// The platform also scopes every claim below so an arm64 worker only
		// claims linux/arm64 builds and an amd64 worker only claims
		// linux/amd64 ones.
		clusterPlatform, platformOK := platform.FromOSArch(cluster.OS, cluster.Arch)
		if !platformOK || !clusterReady(cluster, now) || cluster.WorkerID != w.WorkerID {
			// This cluster cannot host builds right now; nothing is claimed
			// and queued builds keep waiting for a capable worker.
			return nil
		}
		// Capacity fast path: when every effective slot is occupied there is
		// nothing to claim; reflect the busy state on one waiting build and
		// return. A later successful claim clears queue_reason again.
		var clusterCount int64
		if err := tx.Model(&attemptRecord{}).Where("cluster_id = ? AND stopped_at IS NULL", w.ClusterID).Count(&clusterCount).Error; err != nil {
			return err
		}
		if clusterCount >= int64(effectiveClusterCapacity(cluster)) {
			var waiting buildRecord
			err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("(cluster_id IS NULL OR cluster_id = ?) AND state = ? AND queue_reason = '' AND platform = ?", w.ClusterID, Queued, clusterPlatform).Order("created_at, id").First(&waiting).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			waiting.QueueReason = "CAPACITY_BUSY"
			return saveBuild(tx, &waiting)
		}
		// SKIP LOCKED 在 PostgreSQL 与 MySQL 8.0+ 均支持，无需方言特判。
		// Unbound builds (cluster_id IS NULL) form the shared queue any
		// matching ready worker claims from; explicitly bound builds keep
		// their cluster. The platform predicate prevents wrong-arch
		// cross-claiming: the build's frozen platform must equal the claiming
		// cluster's platform.
		var candidates []buildRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("(cluster_id IS NULL OR cluster_id = ?) AND state = ? AND platform = ?", w.ClusterID, Queued, clusterPlatform).Order("created_at, id").Limit(32).Find(&candidates).Error; err != nil {
			return err
		}
		for i := range candidates {
			b := &candidates[i]
			eligible, err := s.eligible(tx, *b)
			if err != nil {
				return err
			}
			if !eligible {
				if err := requestStop(tx, b, "ACTOR_INELIGIBLE"); err != nil {
					return err
				}
				if err := audit.Record(tx, b.ActorID, "build.actor_ineligible", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
					return err
				}
				continue
			}
			if !b.DeadlineAt.After(time.Now()) {
				if err := requestStop(tx, b, "TIMEOUT"); err != nil {
					return err
				}
				if err := audit.Record(tx, b.ActorID, "build.queue_timeout", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
					return err
				}
				continue
			}
			// GIT builds carry their own repo/branch/commit and skip the source
			// snapshot freshness gate entirely (source_snapshot_id is NULL).
			if b.SourceType != SourceTypeGit {
				// Only State and ExpiresAt are checked here; omitting the
				// entries JSONB file list keeps multi-MB TOAST payloads from
				// being read while the build/attempt rows are locked.
				var src sourceRecord
				if err := tx.Omit("entries").Where("id = ? AND workspace_id = ? AND application_id = ?", *b.SourceSnapshotID, b.WorkspaceID, b.ApplicationID).Take(&src).Error; err != nil {
					return err
				}
				if src.State != "READY" || !src.ExpiresAt.After(time.Now()) {
					if err := finish(tx, b, Failed, "SOURCE_EXPIRED"); err != nil {
						return err
					}
					if err := audit.Record(tx, b.ActorID, "build.source_expired", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
						return err
					}
					continue
				}
			}
			// Per-application exclusivity: serialize the occupied-count check
			// against concurrent claimers of the same application (other nodes
			// included) before binding this build.
			if err := lockBuildApplication(tx, b.ApplicationID); err != nil {
				return err
			}
			var appOccupied int64
			if err := tx.Model(&attemptRecord{}).Where("application_id = ? AND stopped_at IS NULL", b.ApplicationID).Count(&appOccupied).Error; err != nil {
				return err
			}
			if appOccupied > 0 {
				// No head-of-line blocking: this application already has an
				// occupied attempt, so mark and skip it; other applications
				// later in the scan are still claimed by this call.
				if b.QueueReason != "APP_BUSY" {
					b.QueueReason = "APP_BUSY"
					if err := saveBuild(tx, b); err != nil {
						return err
					}
				}
				continue
			}
			// Late binding: the claimed build binds to this worker's cluster
			// from the shared queue; the frozen execution snapshot is
			// refreshed so dispatch reports the cluster (and its platform)
			// that actually runs the build.
			clusterID := w.ClusterID
			b.ClusterID = &clusterID
			b.ClaimedClusterName = cluster.Name
			id, err := store.NextID(tx, "build_attempts")
			if err != nil {
				return err
			}
			claimedAt := time.Now().UTC()
			a := attemptRecord{ID: id, WorkspaceID: b.WorkspaceID, ApplicationID: b.ApplicationID, BuildID: b.ID, ClusterID: w.ClusterID, WorkerID: w.WorkerID, JobName: "build-" + hash([]byte(id))[:40], NextDispatchAt: claimedAt.Add(5 * time.Second), DispatchCount: 1, CreatedAt: claimedAt}
			if err := tx.Create(&a).Error; err != nil {
				return err
			}
			// 领取租约用数据库时钟表达，避免宿主机与数据库时钟偏差使任务不可领取。
			if err := tx.Model(&a).Update("next_dispatch_at", store.NowPlusSeconds(tx, 5)).Error; err != nil {
				return err
			}
			b.State = Starting
			b.Stage = "PREPARING_SOURCE"
			b.QueueReason = ""
			if err := saveBuild(tx, b); err != nil {
				return err
			}
			if err := audit.Record(tx, b.ActorID, "build.claim", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
				return err
			}
			slug, slugErr := workspaceSlug(tx, b.WorkspaceID)
			if slugErr != nil {
				return slugErr
			}
			out = dispatch(*b, a, slug)
			out.RegistryCacheMode = resolveRegistryCacheMode(tx, *b)
			claimed = true
			return nil
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if !claimed {
		return out, ErrNoCapacity
	}
	return out, nil
}

// workspaceSlug 读取空间标识（统一命名规范），供按空间派生命名空间。
func workspaceSlug(tx *gorm.DB, workspaceID string) (string, error) {
	var ws model.Workspace
	if err := tx.First(&ws, "id = ?", workspaceID).Error; err != nil {
		return "", err
	}
	return ws.Slug, nil
}

// resolveRegistryCacheMode 解析构建的目标仓库 BuildKit 注册表缓存模式：
// registries.cache_mode 是唯一事实来源；构建快照冻结了 DisableCache、或仓库
// 不存在、或存储值不在 off/min/max 内时一律失败关闭为 off。调用方须持有事务。
func resolveRegistryCacheMode(tx *gorm.DB, b buildRecord) string {
	if b.ConfigSnapshot.DisableCache {
		return buildrunner.CacheModeOff
	}
	var row struct {
		CacheMode string `gorm:"column:cache_mode"`
	}
	if err := tx.Table("registries").Select("cache_mode").Where("id = ?", b.RegistryID).Take(&row).Error; err != nil {
		return buildrunner.CacheModeOff
	}
	if row.CacheMode != buildrunner.CacheModeMin && row.CacheMode != buildrunner.CacheModeMax {
		return buildrunner.CacheModeOff
	}
	return row.CacheMode
}

func dispatch(b buildRecord, a attemptRecord, spaceSlug string) Dispatch {
	command := "RECONCILE"
	if b.DesiredState == "CANCEL" {
		command = "CANCEL"
	} else if a.JobUID == "" && b.State == Starting {
		command = "RUN"
	}
	return Dispatch{BuildID: b.ID, AttemptID: a.ID, WorkspaceID: b.WorkspaceID, ApplicationID: b.ApplicationID, SpaceSlug: spaceSlug, ClusterID: a.ClusterID, WorkerID: a.WorkerID, JobName: a.JobName, JobUID: a.JobUID, Command: command, SourceType: b.SourceType, GitRepoURL: b.GitRepoURL, GitBranch: b.GitBranch, GitCommitSHA: b.GitCommitSHA, Config: b.ConfigSnapshot, RegistryID: b.RegistryID, Repository: b.Repository, Tag: naming.ArtifactTag(b.ID, b.GitBranch, b.GitCommitSHA), Platform: b.Platform, Execution: inventory.ExecutionSummary{ClusterID: a.ClusterID, ClusterName: b.ClaimedClusterName, Platform: b.Platform, ImageRepository: b.Repository, PolicyRevision: b.PolicyRevision}, DeadlineAt: b.DeadlineAt, SourceSHA256: b.SourceSHA256, SourceSnapshotID: snapshotID(b)}
}

// snapshotID dereferences the nullable source_snapshot_id; GIT builds yield "".
func snapshotID(b buildRecord) string {
	if b.SourceSnapshotID != nil {
		return *b.SourceSnapshotID
	}
	return ""
}

// PendingDispatch 从 PG 恢复同一个 attempt；发送失败不会创建新 Job 身份。
// 非 RUN 命令也只能查询/停止原 Job，已绑定 UID 的执行丢失不能补跑。
func (s *Service) PendingDispatch(ctx context.Context, w WorkerIdentity, limit int) ([]Dispatch, error) {
	out := []Dispatch{}
	if limit < 1 || limit > 100 {
		return out, authorization.ErrInvalid
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := verifyWorker(tx, w); err != nil {
			return err
		}
		records, err := lockDispatchableBuildsForCluster(tx, w.ClusterID, limit)
		if err != nil {
			return err
		}
		for _, b := range records {
			var a attemptRecord
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("build_id = ? AND worker_id = ?", b.ID, w.WorkerID).Take(&a).Error; err != nil {
				return err
			}
			a.DispatchCount++
			a.NextDispatchAt = time.Now().Add(5 * time.Second)
			if err := tx.Save(&a).Error; err != nil {
				return err
			}
			slug, slugErr := workspaceSlug(tx, b.WorkspaceID)
			if slugErr != nil {
				return slugErr
			}
			item := dispatch(b, a, slug)
			item.RegistryCacheMode = resolveRegistryCacheMode(tx, b)
			out = append(out, item)
		}
		return nil
	})
	return out, err
}
func lockAttempt(tx *gorm.DB, w WorkerIdentity, id string) (buildRecord, attemptRecord, error) {
	var b buildRecord
	var a attemptRecord
	if err := verifyWorker(tx, w); err != nil {
		return b, a, err
	}
	if err := tx.Where("id = ? AND cluster_id = ? AND worker_id = ?", id, w.ClusterID, w.WorkerID).Take(&a).Error; err != nil {
		return b, a, missing(err)
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&b, "id = ?", a.BuildID).Error; err != nil {
		return b, a, err
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&a).Error; err != nil {
		return b, a, err
	}
	return b, a, nil
}

// Reconcile 扫描断线与超时，LOST 保留占用，绝不自动改派或假定进程已停止。
func (s *Service) Reconcile(ctx context.Context, now time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var records []buildRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("state NOT IN ('SUCCEEDED','FAILED','CANCELED','TIMED_OUT','LOST')").Order("created_at, id").Limit(100).Find(&records).Error; err != nil {
			return err
		}
		for i := range records {
			b := &records[i]
			eligible, err := s.eligible(tx, *b)
			if err != nil {
				return err
			}
			if !eligible && b.DesiredState != "CANCEL" {
				if err := requestStop(tx, b, "ACTOR_INELIGIBLE"); err != nil {
					return err
				}
				if err := audit.Record(tx, b.ActorID, "build.actor_ineligible", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
					return err
				}
			}
			if !terminal(b.State) && !b.DeadlineAt.After(now) && b.StopReason != "TIMEOUT" {
				if err := requestStop(tx, b, "TIMEOUT"); err != nil {
					return err
				}
				if err := audit.Record(tx, b.ActorID, "build.timeout_requested", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
					return err
				}
			}
			if terminal(b.State) || b.State == Queued {
				continue
			}
			// A non-terminal, non-queued build always carries a bound cluster
			// once claimed; a NULL cluster_id means the build never reached a
			// worker, so there is no attempt lifecycle to reconcile yet.
			if b.ClusterID == nil {
				continue
			}
			var a attemptRecord
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("build_id = ?", b.ID).Take(&a).Error; err != nil {
				return err
			}
			if a.StoppedAt != nil {
				continue
			}
			var n clusterRecord
			if err := tx.First(&n, "id = ?", b.ClusterID).Error; err != nil {
				return err
			}
			seen := a.CreatedAt
			if a.LastEventAt != nil {
				seen = *a.LastEventAt
			}
			stale := n.LastSeen == nil || now.Sub(*n.LastSeen) > 90*time.Second || now.Sub(seen) > 90*time.Second
			if stale {
				oldState := b.State
				if a.ReconcilingAt == nil {
					v := now
					a.ReconcilingAt = &v
					b.State = Reconciling
				}
				if now.Sub(*a.ReconcilingAt) >= 5*time.Minute {
					b.DesiredState = "CANCEL"
					b.StopReason = "LOST"
					if err := finish(tx, b, Lost, "EXECUTION_UNKNOWN"); err != nil {
						return err
					}
				} else if err := saveBuild(tx, b); err != nil {
					return err
				}
				if b.State != oldState {
					if err := audit.Record(tx, b.ActorID, "build.reconcile."+b.State, "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
						return err
					}
				}
				a.NextDispatchAt = now
				if err := tx.Save(&a).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// StopActor 供账号停用后的收敛调用；只停止构建，不影响已经发布的应用。
func (s *Service) StopActor(ctx context.Context, actor string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var records []buildRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("actor_id = ? AND state NOT IN ('SUCCEEDED','FAILED','CANCELED','TIMED_OUT')", actor).Find(&records).Error; err != nil {
			return err
		}
		for i := range records {
			b := &records[i]
			if err := requestStop(tx, b, "ACTOR_DISABLED"); err != nil {
				return err
			}
			if err := audit.Record(tx, actor, "build.actor_stop", "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
				return err
			}
		}
		return nil
	})
}

// RunLoop 由控制面显式调用，ctx 是模块生命周期而非某次 HTTP/流请求。
// workers 来自已认证连接层；此循环不启动任何服务，不保留任务的内存事实。
func (s *Service) RunLoop(ctx context.Context, workers func() []WorkerIdentity, d Dispatcher, v ArtifactVerifier, onError func(error)) error {
	report := func(err error) {
		if err != nil && onError != nil {
			onError(err)
		}
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-tick.C:
			report(s.Reconcile(ctx, now))
			if d != nil && workers != nil {
				for _, w := range workers() {
					items, err := s.PendingDispatch(ctx, w, 32)
					report(err)
					if err == nil {
						for _, item := range items {
							report(d.Dispatch(ctx, item))
						}
					}
					item, err := s.Claim(ctx, w)
					if err == nil {
						report(d.Dispatch(ctx, item))
					} else if !errors.Is(err, ErrNoCapacity) {
						report(err)
					}
				}
			}
			if v != nil {
				report(s.VerifyPending(ctx, v, 16))
			}
		}
	}
}

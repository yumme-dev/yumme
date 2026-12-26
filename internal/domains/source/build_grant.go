package source

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BuildGrant 只允许交给已经验证身份的 worker，不属于普通用户 DTO。
// Grants are stateless: the token carries signed claims and no grant row is
// written or read, so re-issuing for the same attempt always produces the
// same token (idempotent for re-applied Kubernetes temp Secrets).
type BuildGrant struct {
	ID                                  string
	Token                               string `json:"-"`
	SHA256                              string
	BuildID, WorkspaceID, ApplicationID string
	Size                                int64
	ExpiresAt                           time.Time
}

// GrantForBuild 必须在调用方事务中执行；锁定构建、attempt、集群证书与快照后重新读取冻结事实，
// 然后无库写入地签发 HMAC 令牌（claims 绑定 build/attempt/snapshot/cluster 与构建 deadline）。
// 同一 attempt 总是返回同一个令牌以保持 Kubernetes 临时 Secret 幂等，令牌随任务 deadline 失效。
// 撤销语义由数据库事实承担：下载时（OpenBuildGrant）重新验证 attempt、集群、证书与快照仍然有效。
func (s *Service) GrantForBuild(tx *gorm.DB, box *security.SecretBox, identity build.WorkerIdentity, attemptID string) (BuildGrant, error) {
	if tx == nil || box == nil || !store.ValidID(identity.ClusterID) || identity.WorkerID == "" || identity.CertificateSerial == "" || !store.ValidID(attemptID) {
		return BuildGrant{}, authorization.ErrInvalid
	}
	var frozen struct {
		BuildID, WorkspaceID, ApplicationID, SnapshotID, SourceSHA256 string
		ClusterID, State, DesiredState                                string
		DeadlineAt                                                    time.Time
	}
	// 与构建状态机保持 build→attempt 的行锁顺序。来自 worker 的 attempt 仅用于定位。
	var lookup struct{ BuildID string }
	if err := tx.Table("build_attempts").Select("build_id").Where("id = ?", attemptID).Take(&lookup).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	if err := tx.Table("builds").Clauses(clause.Locking{Strength: "UPDATE"}).Select("id AS build_id, workspace_id, application_id, source_snapshot_id AS snapshot_id, source_sha256, cluster_id, state, desired_state, deadline_at").Where("id = ?", lookup.BuildID).Take(&frozen).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	var attempt struct {
		ClusterID, WorkerID string
		StoppedAt           *time.Time
	}
	if err := tx.Table("build_attempts").Clauses(clause.Locking{Strength: "UPDATE"}).Select("cluster_id,worker_id,stopped_at").Where("id = ? AND build_id = ? AND workspace_id = ? AND application_id = ?", attemptID, frozen.BuildID, frozen.WorkspaceID, frozen.ApplicationID).Take(&attempt).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	if frozen.ClusterID != identity.ClusterID || attempt.ClusterID != identity.ClusterID || attempt.WorkerID != identity.WorkerID || attempt.StoppedAt != nil || frozen.State != build.Starting || frozen.DesiredState != "RUN" || !frozen.DeadlineAt.After(time.Now()) {
		return BuildGrant{}, authorization.ErrDenied
	}
	// 与停用/轮换统一按 cluster→certificate 的顺序加共享锁，防止发放期间撤权提交。
	var cluster struct{ ID string }
	if err := tx.Table("clusters").Clauses(clause.Locking{Strength: "SHARE"}).Select("id").Where("id = ? AND worker_id = ? AND status IN ('ACTIVE','DRAINING')", identity.ClusterID, identity.WorkerID).Take(&cluster).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	var certificate struct{ Serial string }
	if err := tx.Table("worker_certificates").Clauses(clause.Locking{Strength: "SHARE"}).Select("serial").Where("serial = ? AND cluster_id = ? AND worker_id = ? AND revoked_at IS NULL AND not_before <= NOW() AND not_after > NOW()", identity.CertificateSerial, identity.ClusterID, identity.WorkerID).Take(&certificate).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	var snapshot snapshotRecord
	// Metadata-only read: grant issuance checks state/sha/size/key; the
	// multi-MB entries JSONB file list is never needed under these row locks.
	if err := tx.Omit("entries").Clauses(clause.Locking{Strength: "SHARE"}).First(&snapshot, "id = ? AND workspace_id = ? AND application_id = ?", frozen.SnapshotID, frozen.WorkspaceID, frozen.ApplicationID).Error; err != nil {
		return BuildGrant{}, grantError(err)
	}
	if snapshot.State != StateReady || snapshot.SHA256 != frozen.SourceSHA256 || snapshot.CompressedBytes < 1 || !storageKeyPattern.MatchString(snapshot.StorageKey) {
		return BuildGrant{}, ErrNotReady
	}
	// BuildSourceGrantClaims.NodeID is the shared grant protocol field (its
	// name is fixed by internal/lib/security); it carries the cluster ID.
	token, err := box.SignBuildSourceGrant(security.BuildSourceGrantClaims{
		BuildID:    frozen.BuildID,
		AttemptID:  attemptID,
		SnapshotID: snapshot.ID,
		NodeID:     identity.ClusterID,
		ExpiresAt:  frozen.DeadlineAt,
	})
	if err != nil {
		return BuildGrant{}, ErrUnavailable
	}
	return BuildGrant{Token: token, SHA256: snapshot.SHA256, BuildID: frozen.BuildID, WorkspaceID: frozen.WorkspaceID, ApplicationID: frozen.ApplicationID, Size: snapshot.CompressedBytes, ExpiresAt: frozen.DeadlineAt}, nil
}

// OpenBuildGrant 在打开文件时验证令牌签名，并在数据库中复核 attempt、构建、集群、
// 证书与快照仍然有效，读取句柄由调用者关闭。令牌本身无状态：撤销通过删除/停用
// 数据库事实（attempt 停止、集群停用、证书撤销、快照过期）生效。
// 下载开始后的流由 HTTP 截止时间控制；事实失效不会回滚已经发送的字节。
// 证书按集群粒度放行：下载有效性取决于该集群当前是否存在任一有效证书——证书轮换
// 不断在途构建，集群全部证书被撤销才阻断；下载端是受限 Bearer，集群才是信任边界。
func (s *Service) OpenBuildGrant(ctx context.Context, box *security.SecretBox, token string) (reader io.ReadCloser, result BuildGrant, err error) {
	if box == nil || token == "" {
		return nil, result, authorization.ErrUnauthenticated
	}
	claims, verifyErr := box.VerifyBuildSourceGrant(token, time.Now().UTC())
	if verifyErr != nil {
		return nil, result, authorization.ErrUnauthenticated
	}
	release, err := s.acquireOpenSlot(ctx)
	if err != nil {
		return nil, result, err
	}
	defer release()
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		// Claims carry no worker id: the attempt is bound to its cluster, and
		// the certificate/cluster EXISTS clauses below already require a live
		// certificate for the attempt's own worker on that cluster.
		if err := tx.Table("build_attempts AS a").Joins("JOIN builds b ON b.id = a.build_id AND b.workspace_id = a.workspace_id AND b.application_id = a.application_id").Where("a.id = ? AND a.build_id = ? AND a.cluster_id = ? AND a.stopped_at IS NULL AND b.source_snapshot_id = ? AND b.desired_state = 'RUN' AND b.state IN ('STARTING','RUNNING','RECONCILING') AND b.deadline_at > NOW()", claims.AttemptID, claims.BuildID, claims.NodeID, claims.SnapshotID).
			Where("EXISTS (SELECT 1 FROM worker_certificates c WHERE c.cluster_id = a.cluster_id AND c.worker_id = a.worker_id AND c.revoked_at IS NULL AND c.not_before <= NOW() AND c.not_after > NOW())").
			Where("EXISTS (SELECT 1 FROM clusters n WHERE n.id = a.cluster_id AND n.worker_id = a.worker_id AND n.status IN ('ACTIVE','DRAINING'))").
			Count(&count).Error; err != nil {
			return err
		}
		if count != 1 {
			return authorization.ErrUnauthenticated
		}
		var b struct {
			WorkspaceID, ApplicationID string
		}
		if err := tx.Table("builds").Select("workspace_id, application_id").Where("id = ?", claims.BuildID).Take(&b).Error; err != nil {
			return grantError(err)
		}
		var snapshot snapshotRecord
		// Metadata-only read under the snapshot share lock: the entries JSONB
		// file list is not needed to authorize or open the archive stream.
		if err := tx.Omit("entries").Clauses(clause.Locking{Strength: "SHARE"}).First(&snapshot, "id = ? AND workspace_id = ? AND application_id = ? AND state = ?", claims.SnapshotID, b.WorkspaceID, b.ApplicationID, StateReady).Error; err != nil {
			return grantError(err)
		}
		if !snapshot.ExpiresAt.After(time.Now()) {
			return ErrExpired
		}
		// 在持有快照共享锁的事务内打开对象：清理在同一行锁下确认无在途构建引用后才删除对象，
		// 打开成功后对象存储保证已打开的读取不受之后的删除影响。事务因此多包含一次对象存储的
		// 打开请求，换取与清理的互斥语义不变；下载按构建次数发生，频率低。
		file, size, err := s.openStored(ctx, snapshot.StorageKey)
		if err != nil {
			return err
		}
		if size != snapshot.CompressedBytes {
			_ = file.Close()
			return ErrUnavailable
		}
		reader = file
		result = BuildGrant{SHA256: snapshot.SHA256, BuildID: claims.BuildID, WorkspaceID: b.WorkspaceID, ApplicationID: b.ApplicationID, Size: snapshot.CompressedBytes, ExpiresAt: claims.ExpiresAt}
		return nil
	})
	if err != nil && reader != nil {
		_ = reader.Close()
		reader = nil
	}
	return reader, result, err
}

func grantError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrUnauthenticated
	}
	return err
}

package workergateway

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

func (g *Gateway) openPresence(ctx context.Context, s *session) error {
	// 【数据库专有】UPDATE ... RETURNING 为 PostgreSQL 专有语法，原子推进连接纪元并取回新值；
	// MySQL 切换时改为 UPDATE 后同事务 SELECT，或用 connection_epoch 作为 WHERE 条件做乐观校验。
	updated := g.config.DB.WithContext(ctx).Raw(`UPDATE clusters SET connection_epoch = connection_epoch + 1, connection_owner = ?, connected_at = NOW(), last_seen = NOW(), build_ready = FALSE, runtime_ready = FALSE, ingress_ready = FALSE, metrics_ready = FALSE, readiness_reason = '新连接等待资格核验' WHERE id = ? AND worker_id = ? AND status IN ('ACTIVE','DRAINING') RETURNING connection_epoch`, s.owner, s.identity.ClusterID, s.identity.WorkerID).Scan(&s.epoch)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 || s.epoch < 1 {
		return workerprotocol.ErrIdentity
	}
	return nil
}
func (g *Gateway) closePresence(ctx context.Context, s *session) (bool, error) {
	updated := g.config.DB.WithContext(ctx).Table("clusters").Where("id = ? AND connection_epoch = ? AND connection_owner = ?", s.identity.ClusterID, s.epoch, s.owner).Updates(map[string]any{"connected_at": nil, "connection_owner": "", "build_ready": false, "runtime_ready": false, "ingress_ready": false, "metrics_ready": false, "readiness_reason": "连接已断开，等待恢复核验"})
	return updated.RowsAffected > 0, updated.Error
}
func (g *Gateway) heartbeat(ctx context.Context, s *session, message *platformv1.WorkerHeartbeat) error {
	if len(message.ClusterNodeUid) > 256 || len(message.Os) > 32 || len(message.Arch) > 32 {
		return workerprotocol.ErrProtocol
	}
	// 未经资格检查只刷新连接事实，不把自报UID/能力写成资产与就绪事实。
	var registered struct {
		ClusterUID string
		OS         string
		Arch       string
	}
	if err := g.config.DB.WithContext(ctx).Table("clusters").Select("cluster_uid,os,arch").Where("id = ?", s.identity.ClusterID).Take(&registered).Error; err != nil {
		return err
	}
	if registered.ClusterUID != "" && message.ClusterNodeUid != registered.ClusterUID {
		return workerprotocol.ErrIdentity
	}
	if registered.OS != "" && message.Os != registered.OS {
		return workerprotocol.ErrIdentity
	}
	if registered.Arch != "" && message.Arch != registered.Arch {
		return workerprotocol.ErrIdentity
	}
	// The self-reported live build capacity rides the same authenticated
	// heartbeat as last_seen: AUTO-mode clusters keep auto_capacity in sync with
	// what the worker can actually run, clamped to the accepted column range
	// so a misbehaving worker cannot violate auto_capacity >= 1.
	updates := map[string]any{"last_seen": time.Now().UTC()}
	if capacity := message.GetReportedBuildCapacity(); capacity > 0 {
		if capacity > 1000 {
			capacity = 1000
		}
		updates["auto_capacity"] = capacity
	}
	updated := g.config.DB.WithContext(ctx).Table("clusters").Where("id = ? AND connection_epoch = ? AND connection_owner = ?", s.identity.ClusterID, s.epoch, s.owner).Updates(updates)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return workerprotocol.ErrIdentity
	}
	g.storeClusterMachines(s, registered.ClusterUID, message.GetClusterMachines())
	g.storeSystemComponents(s, registered.ClusterUID, message.GetSystemComponents())
	return nil
}

// qualification enforces the WorkerWelcome nonce challenge-response over the
// certificate-authenticated mTLS stream, then persists the worker's
// self-reported cluster identity and readiness booleans verbatim onto
// clusters. There is no qualification approval lookup in the baseline
// schema: the mTLS-authenticated connection plus the server-issued nonce is
// the entire trust base, and the UPDATE keeps an already-registered
// cluster_uid from being silently replaced.
func (g *Gateway) qualification(ctx context.Context, s *session, message *platformv1.WorkerQualification) error {
	if message.Nonce != s.nonce || message.ClusterNodeUid == "" || message.Os == "" || message.Arch == "" || len(message.ClusterNodeUid) > 256 || len(message.Os) > 32 || len(message.Arch) > 32 {
		return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Rejection{Rejection: &platformv1.WorkerRejection{Channel: "qualification", Code: "QUALIFICATION_REJECTED"}}})
	}
	updated := g.config.DB.WithContext(ctx).Table("clusters").Where("id = ? AND connection_epoch = ? AND connection_owner = ? AND status IN ('ACTIVE','DRAINING') AND (cluster_uid = '' OR cluster_uid = ?)", s.identity.ClusterID, s.epoch, s.owner, message.ClusterNodeUid).Updates(map[string]any{"cluster_uid": message.ClusterNodeUid, "os": message.Os, "arch": message.Arch, "build_ready": message.Build, "runtime_ready": message.Runtime, "ingress_ready": message.Ingress, "metrics_ready": message.Metrics, "readiness_reason": "worker 自报能力已按 nonce 校验入库", "last_seen": time.Now().UTC()})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return workerprotocol.ErrIdentity
	}
	return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Ack{Ack: &platformv1.WorkerAck{Channel: "qualification", State: "VERIFIED"}}})
}

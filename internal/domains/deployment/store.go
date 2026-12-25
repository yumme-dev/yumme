package deployment

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LockActiveApplicationForDispatch 锁定并确认应用在目标空间下处于活跃状态。
// 加锁顺序与 ClaimPending、撤销证书及停止操作一致，提交前不可放开身份锁。
// 【方言兼容】单表锁定投影，标准 SQL。
func LockActiveApplicationForDispatch(tx *gorm.DB, workspaceID, applicationID string) error {
	var application struct{ ID string }
	return tx.Table("applications").
		Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
		Where("id = ? AND workspace_id = ? AND status = 'ACTIVE'", applicationID, workspaceID).
		Take(&application).Error
}

// FrozenDeployment 是部署凭据材料化所需的最小冻结事实（状态/操作/release/
// 节点/证书 JOIN 的结果）。直接镜像发布的 registry_id 为 NULL，SELECT 侧用
// COALESCE 归一为空值，保持结构体字段形态与 Dispatch.Artifact 的公共投影一致；
// 拉取凭据在派发时按 registry_id 现行材料化，不冻结版本。
type FrozenDeployment struct {
	RegistryID, Repository, Digest, Platform, Action string
}

// FrozenDeploymentForDispatch 在 worker 凭据材料化时冻结部署事实：运行状态
// （含冻结运行位置列）、活跃操作、release、集群与已登记证书必须全部与上报
// 身份一致，即使派发命令过期或被伪造也只能读到关联 release 的冻结凭据。
// 【方言兼容】标准 JOIN 与 IN 谓词，PostgreSQL 与 MySQL 通用。关联按约定
// 收口在本文件，装配层只做授权与凭据校验编排。
func FrozenDeploymentForDispatch(tx *gorm.DB, dispatch Dispatch, worker WorkerIdentity, certificateSHA256 string) (FrozenDeployment, error) {
	var frozen FrozenDeployment
	query := tx.Table("application_runtime_states AS s").
		Select("COALESCE(CAST(r.registry_id AS TEXT), '') AS registry_id, r.repository, r.digest, r.platform, o.action").
		Joins("JOIN deployment_operations o ON o.id = s.active_operation_id AND o.workspace_id = s.workspace_id AND o.application_id = s.application_id AND o.environment_id = s.environment_id AND o.deployment_name = s.deployment_name").
		Joins("JOIN application_releases r ON r.id = o.release_id AND r.workspace_id = s.workspace_id AND r.application_id = s.application_id AND r.environment_id = s.environment_id AND r.deployment_name = s.deployment_name").
		Joins("JOIN clusters n ON n.id = s.cluster_id AND n.worker_id = s.worker_id").
		Joins("JOIN worker_certificates c ON c.cluster_id = n.id AND c.worker_id = n.worker_id").
		Where("s.workspace_id = ? AND s.application_id = ? AND s.generation = ? AND s.desired_release_id = ? AND o.id = ? AND o.active = TRUE AND o.generation = s.generation AND o.action <> 'STOP' AND s.cluster_id = ? AND s.worker_id = ? AND s.cluster_uid = ? AND n.cluster_uid = s.cluster_uid AND n.status IN ('ACTIVE','DRAINING') AND c.serial = ? AND c.certificate_sha256 = ? AND c.revoked_at IS NULL AND c.not_before <= NOW() AND c.not_after > NOW()",
			dispatch.WorkspaceID, dispatch.ApplicationID, dispatch.Generation, dispatch.ReleaseID, dispatch.OperationID,
			worker.ClusterID, worker.WorkerID, dispatch.Placement.ClusterUID,
			worker.CertificateSerial, certificateSHA256)
	if dispatch.EnvironmentID != "" {
		query = query.Where("s.environment_id = ?", dispatch.EnvironmentID)
	}
	if dispatch.DeploymentName != "" {
		query = query.Where("s.deployment_name = ?", dispatch.DeploymentName)
	}
	err := query.Take(&frozen).Error
	return frozen, err
}

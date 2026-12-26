package build

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Idempotency actions recorded in the unified idempotency_keys table by the
// build acceptance transactions.
const (
	idempotencyActionCreate    = "build.create"
	idempotencyActionCreateGit = "build.git.create"
)

// lockIdempotencyKey 对“工作空间+actor+幂等键”的组合键取事务级咨询锁，保证同一
// 幂等键的并发创建串行化后做指纹比对。【数据库专有】pg_advisory_xact_lock 与
// hashtextextended（任意长度键映射到 64 位锁空间）均为 PostgreSQL 专有；MySQL
// 切换时改用幂等键唯一索引 + 唯一冲突重读的方案替代。调用方必须持有进行中的事务。
func lockIdempotencyKey(tx *gorm.DB, key string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", key).Error
}

// lockBuildApplication serializes the per-application exclusivity check inside
// Claim: concurrent claimers (possibly on different nodes) evaluate and insert
// the occupied attempt for one application at a time, so the occupied-count
// read can never race with another claimer's attempt insert. The partial
// unique index uk_build_attempts_application_occupied remains the final
// backstop.
// PG-specific: pg_advisory_xact_lock with hashtextextended maps the
// application ID onto the 64-bit transaction-scoped lock space (released
// automatically at commit/rollback). MySQL alternative: SELECT ... FOR UPDATE
// on the owning applications row as the serialization anchor.
// The caller must hold an open transaction.
func lockBuildApplication(tx *gorm.DB, applicationID string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "build-app/"+applicationID).Error
}

// lockDispatchableBuildsForCluster 锁定集群上未终态且 attempt 租约已到期的构建，
// 供 PendingDispatch 重投（SKIP LOCKED 防止多 worker 抢同一行，两方言 8.0+/PG 通用）。
// 到期比较用数据库时钟，与租约写入时钟一致。
// 【方言兼容】EXISTS 相关子查询为标准 SQL；子查询引用外层别名 builds.id 做行级
// 关联，gorm gen 类型安全字段无法自然表达，按约定收口在本文件。
func lockDispatchableBuildsForCluster(tx *gorm.DB, clusterID string, limit int) ([]buildRecord, error) {
	var records []buildRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("cluster_id = ? AND state NOT IN ('SUCCEEDED','FAILED','CANCELED','TIMED_OUT') AND EXISTS (SELECT 1 FROM build_attempts a WHERE a.build_id = builds.id AND a.stopped_at IS NULL AND a.next_dispatch_at <= NOW())", clusterID).
		Order("created_at, id").Limit(limit).Find(&records).Error
	return records, err
}

// FrozenBuildMaterial 是构建凭据材料化所需的最小冻结事实（调用前已完成授权核验）。
type FrozenBuildMaterial struct {
	WorkspaceID, ApplicationID, RegistryID, Repository string
}

// FrozenBuildMaterialForGrant 读取构建行的冻结投影，供装配层核对派发命令未被伪造。
// 【方言兼容】单表锁定投影，标准 SQL。
func FrozenBuildMaterialForGrant(tx *gorm.DB, workspaceID, applicationID, buildID string) (FrozenBuildMaterial, error) {
	var frozen FrozenBuildMaterial
	err := tx.Table("builds").
		Select("workspace_id, application_id, registry_id, repository").
		Where("id = ? AND workspace_id = ? AND application_id = ?", buildID, workspaceID, applicationID).
		Take(&frozen).Error
	return frozen, err
}

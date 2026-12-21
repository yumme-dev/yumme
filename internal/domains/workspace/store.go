package workspace

import (
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// applyWorkspaceListScope 装配空间列表的行级授权过滤，返回 (过滤后的查询, 是否可见)。
// 规则：
//   - 非 InstanceAdmin 必须是 workspace_members 的成员；
//   - 仅返回 active 状态的工作空间；四端（页面、API、CLI、MCP）视图一致。
//
// 【方言兼容】全部为标准 SQL，PostgreSQL 与 MySQL 8 通用。
func applyWorkspaceListScope(query *gorm.DB, p authorization.Principal) (*gorm.DB, bool) {
	query = query.Model(&model.Workspace{}).Where("workspaces.status = ?", model.ResourceActive)
	if !p.InstanceAdmin {
		query = query.Where("EXISTS (SELECT 1 FROM workspace_members wm WHERE wm.workspace_id = workspaces.id AND wm.user_id = ?)", p.UserID)
	}
	return query, true
}

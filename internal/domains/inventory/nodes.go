package inventory

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"gorm.io/gorm"
)

func nodeView(value nodeRecord) NodeView {
	return NodeView{ID: value.ID, Name: value.Name, WorkerID: value.WorkerID, Status: value.Status, ClusterNodeUID: value.ClusterNodeUID, OS: value.OS, Arch: value.Arch, ConnectedAt: value.ConnectedAt, LastSeen: value.LastSeen, BuildReady: value.BuildReady, RuntimeReady: value.RuntimeReady, IngressReady: value.IngressReady, MetricsReady: value.MetricsReady, ReadinessReason: value.ReadinessReason, Capacity: value.Capacity, ConcurrencyMode: value.ConcurrencyMode, AutoCapacity: value.AutoCapacity, EffectiveCapacity: buildconcurrency.EffectiveNodeCapacity(value.ConcurrencyMode, value.AutoCapacity, value.Capacity), Revision: value.Revision}
}
func (s *Service) CreateNode(ctx context.Context, p authorization.Principal, input NodeInput) (NodeView, error) {
	input, err := validateNode(input)
	if err != nil {
		return NodeView{}, err
	}
	var result NodeView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Nodes trust the mTLS-authenticated worker's self-reported capability
		// readiness; a fresh node starts with every readiness fact cleared.
		// AUTO nodes seed AutoCapacity from the provided Capacity so the node
		// keeps its operator-assumed slot count until the first real worker
		// heartbeat reports reported_build_capacity; MANUAL nodes ignore it.
		autoCapacity := 1
		if input.ConcurrencyMode == buildconcurrency.ModeAuto {
			autoCapacity = input.Capacity
		}
		value := nodeRecord{Name: input.Name, WorkerID: input.WorkerID, Status: "ACTIVE", Capacity: input.Capacity, ConcurrencyMode: input.ConcurrencyMode, AutoCapacity: autoCapacity, Revision: 1, ReadinessReason: "等待worker上报节点能力"}
		if err := tx.Create(&value).Error; err != nil {
			return conflicting(err)
		}
		if err := audit.Record(tx, current.UserID, "instance.node.create", "node", value.ID, nil, nil); err != nil {
			return err
		}
		result = nodeView(value)
		return nil
	})
	return result, err
}
func (s *Service) UpdateNode(ctx context.Context, p authorization.Principal, id string, input UpdateNodeInput) (NodeView, error) {
	name, err := validateName(input.Name)
	if err != nil {
		return NodeView{}, err
	}
	if input.ExpectedRevision < 1 || input.Capacity < 1 || input.Capacity > 1000 || (input.Status != "ACTIVE" && input.Status != "DRAINING") || (input.ConcurrencyMode != "" && !buildconcurrency.ValidConcurrencyMode(input.ConcurrencyMode)) {
		return NodeView{}, authorization.ErrInvalid
	}
	var result NodeView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var value nodeRecord
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if value.Status == "DISABLED" {
			return invalid("已停用节点必须通过重新登记流程启用，不能复用旧证书")
		}
		// Disabling and re-enrollment belong to enrollment; a plain
		// configuration change must not revive old certificates. Every
		// management change clears the self-reported readiness facts, and the
		// real node must report again afterwards. An omitted concurrency mode
		// preserves the current one, and auto_capacity is never wiped here: it
		// keeps tracking the worker-reported value across AUTO/MANUAL switches.
		mode := value.ConcurrencyMode
		if input.ConcurrencyMode != "" {
			mode = input.ConcurrencyMode
		}
		updated := tx.Model(&nodeRecord{}).Where("id = ? AND revision = ? AND status <> 'DISABLED'", id, input.ExpectedRevision).Updates(map[string]any{"name": name, "capacity": input.Capacity, "concurrency_mode": mode, "status": input.Status, "revision": gorm.Expr("revision + 1"), "build_ready": false, "runtime_ready": false, "ingress_ready": false, "metrics_ready": false, "readiness_reason": "配置已变更，等待重新检查"})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := audit.Record(tx, current.UserID, "instance.node.update", "node", id, nil, nil); err != nil {
			return err
		}
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return err
		}
		result = nodeView(value)
		return nil
	})
	return result, err
}
func (s *Service) GetNode(ctx context.Context, p authorization.Principal, id string) (NodeView, error) {
	var result NodeView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var value nodeRecord
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		result = nodeView(value)
		return nil
	})
	return result, err
}
func (s *Service) ListNodes(ctx context.Context, p authorization.Principal, limit int, cursor string) (NodePage, error) {
	result := NodePage{Items: make([]NodeView, 0)}
	scope := "instance-nodes:" + p.UserID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		query := tx.Model(&nodeRecord{})
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var values []nodeRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&values).Error; err != nil {
			return err
		}
		if len(values) > limit {
			result.NextCursor = store.NextCursor(scope, values[limit-1].ID)
			values = values[:limit]
		}
		for _, value := range values {
			result.Items = append(result.Items, nodeView(value))
		}
		return nil
	})
	return result, err
}

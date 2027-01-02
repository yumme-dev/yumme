package inventory

import (
	"context"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"gorm.io/gorm"
)

func clusterView(value clusterRecord) ClusterView {
	return ClusterView{ID: value.ID, Name: value.Name, WorkerID: value.WorkerID, Status: value.Status, ClusterUID: value.ClusterUID, OS: value.OS, Arch: value.Arch, ConnectedAt: value.ConnectedAt, LastSeen: value.LastSeen, BuildReady: value.BuildReady, RuntimeReady: value.RuntimeReady, IngressReady: value.IngressReady, MetricsReady: value.MetricsReady, ReadinessReason: value.ReadinessReason, Capacity: value.Capacity, ConcurrencyMode: value.ConcurrencyMode, AutoCapacity: value.AutoCapacity, EffectiveCapacity: buildconcurrency.EffectiveNodeCapacity(value.ConcurrencyMode, value.AutoCapacity, value.Capacity), Revision: value.Revision}
}

func applyClusterCertState(view *ClusterView, state enrollment.ClusterCertificateState) {
	view.HasUnrevokedCertificate = state.HasUnrevoked
	view.HasActiveCertificate = state.HasValid
	view.CertificateExpired = state.HasUnrevoked && !state.HasValid && state.Expired
	view.CertificateNotYetValid = state.HasUnrevoked && !state.HasValid && !state.Expired && state.NotYetValid
}

func loadClusterViewWithCert(tx *gorm.DB, value clusterRecord) (ClusterView, error) {
	view := clusterView(value)
	states, err := enrollment.ClusterCertificateStates(tx, []string{value.ID}, time.Now().UTC())
	if err != nil {
		return ClusterView{}, err
	}
	applyClusterCertState(&view, states[value.ID])
	return view, nil
}
func (s *Service) CreateCluster(ctx context.Context, p authorization.Principal, input ClusterInput) (ClusterView, error) {
	input, err := validateCluster(input)
	if err != nil {
		return ClusterView{}, err
	}
	var result ClusterView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Clusters trust the mTLS-authenticated worker's self-reported capability
		// readiness; a fresh cluster starts with every readiness fact cleared.
		// AUTO clusters seed AutoCapacity from the provided Capacity so the
		// cluster keeps its operator-assumed slot count until the first real
		// worker heartbeat reports reported_build_capacity; MANUAL clusters
		// ignore it.
		autoCapacity := 1
		if input.ConcurrencyMode == buildconcurrency.ModeAuto {
			autoCapacity = input.Capacity
		}
		value := clusterRecord{Name: input.Name, WorkerID: input.WorkerID, Status: "ACTIVE", Capacity: input.Capacity, ConcurrencyMode: input.ConcurrencyMode, AutoCapacity: autoCapacity, Revision: 1, ReadinessReason: "等待worker上报集群能力"}
		if err := tx.Create(&value).Error; err != nil {
			return conflicting(err)
		}
		if err := audit.Record(tx, current.UserID, "instance.cluster.create", "cluster", value.ID, nil, nil); err != nil {
			return err
		}
		result = clusterView(value)
		return nil
	})
	return result, err
}
func (s *Service) UpdateCluster(ctx context.Context, p authorization.Principal, id string, input UpdateClusterInput) (ClusterView, error) {
	name, err := validateName(input.Name)
	if err != nil {
		return ClusterView{}, err
	}
	if input.ExpectedRevision < 1 || input.Capacity < 1 || input.Capacity > 1000 || (input.Status != "ACTIVE" && input.Status != "DRAINING") || (input.ConcurrencyMode != "" && !buildconcurrency.ValidConcurrencyMode(input.ConcurrencyMode)) {
		return ClusterView{}, authorization.ErrInvalid
	}
	var result ClusterView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var value clusterRecord
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if value.Status == "DISABLED" {
			return invalid("已停用集群必须通过重新登记流程启用，不能复用旧证书")
		}
		// Disabling and re-enrollment belong to enrollment; a plain
		// configuration change must not revive old certificates. Every
		// management change clears the self-reported readiness facts, and the
		// real cluster must report again afterwards. An omitted concurrency
		// mode preserves the current one, and auto_capacity is never wiped
		// here: it keeps tracking the worker-reported value across
		// AUTO/MANUAL switches.
		mode := value.ConcurrencyMode
		if input.ConcurrencyMode != "" {
			mode = input.ConcurrencyMode
		}
		updated := tx.Model(&clusterRecord{}).Where("id = ? AND revision = ? AND status <> 'DISABLED'", id, input.ExpectedRevision).Updates(map[string]any{"name": name, "capacity": input.Capacity, "concurrency_mode": mode, "status": input.Status, "revision": gorm.Expr("revision + 1"), "build_ready": false, "runtime_ready": false, "ingress_ready": false, "metrics_ready": false, "readiness_reason": "配置已变更，等待重新检查"})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := audit.Record(tx, current.UserID, "instance.cluster.update", "cluster", id, nil, nil); err != nil {
			return err
		}
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return err
		}
		var loadErr error
		result, loadErr = loadClusterViewWithCert(tx, value)
		return loadErr
	})
	return result, err
}
func (s *Service) GetCluster(ctx context.Context, p authorization.Principal, id string) (ClusterView, error) {
	var result ClusterView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var value clusterRecord
		if err := tx.First(&value, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		var loadErr error
		result, loadErr = loadClusterViewWithCert(tx, value)
		return loadErr
	})
	return result, err
}
func (s *Service) ListClusters(ctx context.Context, p authorization.Principal, limit int, cursor string) (ClusterPage, error) {
	result := ClusterPage{Clusters: make([]ClusterView, 0)}
	scope := "instance-clusters:" + p.UserID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		query := tx.Model(&clusterRecord{})
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var values []clusterRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&values).Error; err != nil {
			return err
		}
		if len(values) > limit {
			result.NextCursor = store.NextCursor(scope, values[limit-1].ID)
			values = values[:limit]
		}
		ids := make([]string, 0, len(values))
		for _, value := range values {
			ids = append(ids, value.ID)
		}
		states, err := enrollment.ClusterCertificateStates(tx, ids, time.Now().UTC())
		if err != nil {
			return err
		}
		for _, value := range values {
			view := clusterView(value)
			applyClusterCertState(&view, states[value.ID])
			result.Clusters = append(result.Clusters, view)
		}
		return nil
	})
	return result, err
}

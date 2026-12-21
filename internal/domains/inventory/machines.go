package inventory

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"gorm.io/gorm"
)

// RequireAdminForMachineBuildConfig verifies the caller is an active global
// admin and returns the runtime node ID hosting the cluster worker, so the
// transport layer can relay cluster machine build configuration over the live
// worker mTLS stream. authorization.ErrNotFound means the execution policy is
// not configured yet.
func (s *Service) RequireAdminForMachineBuildConfig(ctx context.Context, p authorization.Principal) (string, error) {
	var nodeID string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		spec, _, err := LoadExecutionPolicy(tx)
		if err != nil {
			return err
		}
		nodeID = spec.RuntimeNodeID
		return nil
	})
	return nodeID, err
}

// RecordMachineBuildConfigAudit writes one audit event for a cluster machine
// build configuration change applied via the worker mTLS stream. The relay is
// audited here instead of inside the worker stream so the actor identity and
// metadata follow the same conventions as every other instance audit entry.
func (s *Service) RecordMachineBuildConfigAudit(ctx context.Context, p authorization.Principal, machineName, buildRole, concurrencyMode string, manualConcurrency int) error {
	if machineName == "" || len(machineName) > 253 || !buildconcurrency.ValidBuildRole(buildRole) || !buildconcurrency.ValidConcurrencyMode(concurrencyMode) || manualConcurrency < 0 || manualConcurrency > buildconcurrency.MaxManualConcurrency {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "instance.machine.build_config", "cluster_machine", machineName, nil, nil, map[string]any{
			"machine_name":       machineName,
			"build_role":         buildRole,
			"concurrency_mode":   concurrencyMode,
			"manual_concurrency": manualConcurrency,
		})
	})
}

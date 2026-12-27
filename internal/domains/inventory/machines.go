package inventory

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"gorm.io/gorm"
)

// RequireAdminForMachineBuildConfig verifies the caller is an active global
// admin and returns the default environment's default runtime cluster ID
// hosting the cluster worker, so the transport layer can relay cluster machine
// build configuration over the live worker mTLS stream.
// authorization.ErrNotFound means the default environment is not configured yet.
func (s *Service) RequireAdminForMachineBuildConfig(ctx context.Context, p authorization.Principal) (string, error) {
	var clusterID string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		env, err := ResolveDefaultEnvironment(tx)
		if err != nil {
			return err
		}
		clusterID = env.DefaultClusterID
		return nil
	})
	return clusterID, err
}

// RequireAdminReadCluster verifies the caller is an active global admin with
// platform:read scope and returns the default environment's default runtime
// cluster ID for read-only cluster observers.
func (s *Service) RequireAdminReadCluster(ctx context.Context, p authorization.Principal) (string, error) {
	var clusterID string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		env, err := ResolveDefaultEnvironment(tx)
		if err != nil {
			return err
		}
		clusterID = env.DefaultClusterID
		return nil
	})
	return clusterID, err
}

// RequireAdmin verifies the caller is an active global admin without
// requiring a default environment: authorization.ErrNotFound from
// RequireAdminForMachineBuildConfig therefore means "default environment not
// configured yet", never "not an admin". Version checks and audits that must
// stay available before the platform runtime node exists rely on this gate.
func (s *Service) RequireAdmin(ctx context.Context, p authorization.Principal) error {
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		return s.access.RequireInstance(current)
	})
}

// RequireAdminRead verifies the caller is an active global admin with
// platform:read scope without requiring a default environment.
func (s *Service) RequireAdminRead(ctx context.Context, p authorization.Principal) error {
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		return s.access.RequireInstanceRead(current)
	})
}

// RecordBuildCachePruneAudit writes one audit event for a BuildKit cache
// prune applied via the worker mTLS stream. machineName empty with all=true
// denotes a cluster-wide prune and is audited under the "all" object ID.
func (s *Service) RecordBuildCachePruneAudit(ctx context.Context, p authorization.Principal, machineName string, all bool, targetCount int, totalReclaimedBytes int64) error {
	if machineName != "" && len(machineName) > 253 {
		return authorization.ErrInvalid
	}
	objectID := machineName
	if objectID == "" {
		objectID = "all"
	}
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "instance.buildkit.prune", "buildkit_cache", objectID, nil, nil, map[string]any{
			"machine_name":    machineName,
			"all":             all,
			"target_count":    targetCount,
			"reclaimed_bytes": totalReclaimedBytes,
		})
	})
}

// RecordPlatformUpgradeAudit writes one audit event for a platform
// self-upgrade triggered via the worker mTLS stream. The target version must
// be a strict release tag so audit rows never record digests or branch names
// as the upgrade target.
func (s *Service) RecordPlatformUpgradeAudit(ctx context.Context, p authorization.Principal, targetVersion, serverImage, workerImage, migrateJobName string) error {
	if !buildinfo.ValidReleaseTag(targetVersion) {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "instance.platform.upgrade", "platform_release", targetVersion, nil, nil, map[string]any{
			"target_version":   targetVersion,
			"server_image":     serverImage,
			"worker_image":     workerImage,
			"migrate_job_name": migrateJobName,
		})
	})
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

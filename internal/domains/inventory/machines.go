package inventory

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"gorm.io/gorm"
)

// clusterNodeNamePattern matches valid Kubernetes node names (RFC-1123
// subdomains), the only accepted machine name shape for node metric queries.
var clusterNodeNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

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
	return s.RecordBuildCachePruneAuditScoped(ctx, p, "", "", machineName, all, targetCount, totalReclaimedBytes)
}

func (s *Service) RecordBuildCachePruneAuditScoped(ctx context.Context, p authorization.Principal, clusterID, nodeUID, machineName string, all bool, targetCount int, totalReclaimedBytes int64) error {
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
			"cluster_id":      clusterID,
			"node_uid":        nodeUID,
			"scope":           machineScope(machineName),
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
	return s.RecordMachineBuildConfigAuditScoped(ctx, p, "", "", machineName, buildRole, concurrencyMode, manualConcurrency)
}

func (s *Service) RecordMachineBuildConfigAuditScoped(ctx context.Context, p authorization.Principal, clusterID, nodeUID, machineName, buildRole, concurrencyMode string, manualConcurrency int) error {
	if machineName == "" || len(machineName) > 253 || !buildconcurrency.ValidBuildRole(buildRole) || !buildconcurrency.ValidConcurrencyMode(concurrencyMode) || manualConcurrency < 0 || manualConcurrency > buildconcurrency.MaxManualConcurrency {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "instance.machine.build_config", "cluster_machine", machineName, nil, nil, map[string]any{
			"cluster_id":         clusterID,
			"node_uid":           nodeUID,
			"scope":              "single",
			"machine_name":       machineName,
			"build_role":         buildRole,
			"concurrency_mode":   concurrencyMode,
			"manual_concurrency": manualConcurrency,
		})
	})
}

// ResolveAdminCluster resolves and authorizes the cluster a multi-cluster
// platform operation targets, matching the platformops.Config.ResolveAdminCluster
// callback contract (Wave 1C wires it as
// func(ctx, p, clusterID) { return ResolveAdminCluster(ctx, p, clusterID, write) }
// with write=true for machine build configuration / cache pruning and
// write=false for read-only operations).
//
// An empty or whitespace clusterID keeps the historical default-cluster
// behavior by resolving the current default environment; authorization.ErrNotFound
// means it is not configured yet. A non-empty clusterID must be a valid
// resource ID (authorization.ErrInvalid otherwise) and reference an existing
// clusters row (authorization.ErrNotFound when absent). Callers without the
// required global-admin gate are rejected with authorization.ErrDenied before
// any lookup.
func (s *Service) ResolveAdminCluster(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error) {
	var resolved string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if write {
			if err := s.access.RequireInstance(current); err != nil {
				return err
			}
		} else {
			if err := s.access.RequireInstanceRead(current); err != nil {
				return err
			}
		}
		id := strings.TrimSpace(clusterID)
		if id == "" {
			env, err := ResolveDefaultEnvironment(tx)
			if err != nil {
				return err
			}
			resolved = env.DefaultClusterID
			return nil
		}
		if !store.ValidID(id) {
			return authorization.ErrInvalid
		}
		// Verify the cluster row exists so an explicit cluster_id is never
		// silently relayed to a different cluster by downstream wiring.
		var found string
		if err := tx.Raw("SELECT id FROM clusters WHERE id = ?", id).Scan(&found).Error; err != nil {
			return err
		}
		if found == "" {
			return authorization.ErrNotFound
		}
		resolved = id
		return nil
	})
	return resolved, err
}

// QueryClusterNodeMetrics returns the persisted CPU/memory/disk/network
// samples of one cluster machine for the requested trend window, authorizing
// the caller as a global admin with platform:read scope on the resolved
// cluster. window must be "" (default 1h), "1h", "6h", "24h" or "7d";
// anything else fails with authorization.ErrInvalid. A nil metricStore (node
// metrics storage disabled) degrades to an empty sample slice instead of an
// error so the console still renders the machine list.
func (s *Service) QueryClusterNodeMetrics(ctx context.Context, p authorization.Principal, metricStore victoria.NodeMetricStore, clusterID, machineName, window string) ([]victoria.NodeMetricSample, error) {
	resolved, err := s.ResolveAdminCluster(ctx, p, clusterID, false)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(machineName)
	if name == "" || len(name) > 253 || !clusterNodeNamePattern.MatchString(name) {
		return nil, authorization.ErrInvalid
	}
	var windowDuration time.Duration
	switch window {
	case "", "1h":
		windowDuration = time.Hour
	case "6h":
		windowDuration = 6 * time.Hour
	case "24h":
		windowDuration = 24 * time.Hour
	case "7d":
		windowDuration = 7 * 24 * time.Hour
	default:
		return nil, authorization.ErrInvalid
	}
	if metricStore == nil {
		return []victoria.NodeMetricSample{}, nil
	}
	now := time.Now()
	return metricStore.QueryNodeMetrics(ctx, victoria.NodeMetricQuery{
		ClusterID:   resolved,
		MachineName: name,
		Since:       now.Add(-windowDuration),
		Until:       now,
		Limit:       1000,
	})
}

func machineScope(machineName string) string {
	if machineName == "" {
		return "all"
	}
	return "single"
}

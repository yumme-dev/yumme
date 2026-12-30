// Package platformops holds the shared platform-operations orchestration
// (cluster machine listing and build configuration, system component
// observability, BuildKit cache pruning and platform self-upgrade) so the
// ConnectRPC transport and the MCP entry point share a single authorized
// implementation instead of duplicating relay, validation and audit logic.
//
// The package is deliberately decoupled from its providers: authorization and
// auditing are narrow interfaces satisfied by *inventory.Service, the worker
// relay is a struct of relay callbacks satisfied by the worker gateway
// adapter, and an optional explicit-cluster resolver lets Wave 1C wire true
// multi-cluster routing without changing this package.
package platformops

import (
	"context"
	"errors"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// InventoryAccess authorizes a platform operation and resolves the cluster it
// targets. It is satisfied by *inventory.Service.
type InventoryAccess interface {
	// RequireAdminRead verifies an active global admin with platform:read
	// scope without requiring a default environment.
	RequireAdminRead(ctx context.Context, p authorization.Principal) error
	// RequireAdminReadCluster additionally resolves the default environment's
	// runtime cluster; authorization.ErrNotFound means it is not configured
	// yet and callers degrade into a soft reason instead of an error.
	RequireAdminReadCluster(ctx context.Context, p authorization.Principal) (string, error)
	// RequireAdminForMachineBuildConfig gates machine build configuration,
	// build cache pruning and platform self-upgrade relays and resolves the
	// default runtime cluster the same way.
	RequireAdminForMachineBuildConfig(ctx context.Context, p authorization.Principal) (string, error)
}

// AuditRecorder records instance-scoped audit rows after a worker confirmed
// an operation; failures must never audit. It is satisfied by
// *inventory.Service.
type AuditRecorder interface {
	RecordMachineBuildConfigAudit(ctx context.Context, p authorization.Principal, machineName, buildRole, concurrencyMode string, manualConcurrency int) error
	RecordBuildCachePruneAudit(ctx context.Context, p authorization.Principal, machineName string, all bool, targetCount int, totalReclaimedBytes int64) error
	RecordPlatformUpgradeAudit(ctx context.Context, p authorization.Principal, targetVersion, serverImage, workerImage, migrateJobName string) error
}

// Config wires the collaborators Service needs. Access and Audit are
// required; every other knob degrades gracefully when unset.
type Config struct {
	// Access authorizes platform operations against the inventory policy.
	Access InventoryAccess
	// Audit records audit rows after worker confirmation.
	Audit AuditRecorder
	// Observer relays operations onto the worker mTLS streams and carries the
	// immutable upgrade configuration.
	Observer Observer
	// ResolveAdminCluster resolves and authorizes an explicit non-default
	// cluster ID for operations that carry cluster_id. write marks a
	// mutating operation and gates through the platform:write scope;
	// read-only operations pass write=false. Implementations must enforce
	// the same global-admin gate as the fallback they extend. When nil, any
	// non-empty cluster_id fails closed with
	// ErrClusterSelectorUnsupported so requests are never silently routed to
	// the default cluster.
	ResolveAdminCluster func(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error)
	// FetchLatestRelease returns the newest published release snapshot for
	// upgrade checks, honoring a caller-owned TTL cache. Network or parse
	// failures must degrade into an empty snapshot instead of an error.
	// When nil, upgrade checks report CheckError as in offline environments.
	FetchLatestRelease func(ctx context.Context, releasesURL string, forceRefresh bool) ReleaseSnapshot
}

// Service implements the shared platform-operations orchestration consumed by
// the transport layer and MCP. Construct one per server process (the release
// fetch cache must be shared across calls) and reuse it for every request.
type Service struct {
	access             InventoryAccess
	audit              AuditRecorder
	observer           Observer
	resolveClusterFn   func(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error)
	fetchLatestRelease func(ctx context.Context, releasesURL string, forceRefresh bool) ReleaseSnapshot
}

// NewService validates the required collaborators and returns the shared
// orchestration service. A nil Access or Audit is a wiring error and is
// reported instead of silently producing a service that fails per request.
func NewService(cfg Config) (*Service, error) {
	if cfg.Access == nil {
		return nil, errors.New("platformops: Config.Access is required")
	}
	if cfg.Audit == nil {
		return nil, errors.New("platformops: Config.Audit is required")
	}
	return &Service{
		access:             cfg.Access,
		audit:              cfg.Audit,
		observer:           cfg.Observer,
		resolveClusterFn:   cfg.ResolveAdminCluster,
		fetchLatestRelease: cfg.FetchLatestRelease,
	}, nil
}

// resolveAdminCluster authorizes an explicitly requested cluster. It fails
// closed when no resolver is wired so a non-default cluster_id can never be
// silently answered from the default (policy runtime) cluster.
func (s *Service) resolveAdminCluster(ctx context.Context, p authorization.Principal, requestedClusterID string, write bool) (string, error) {
	if s.resolveClusterFn == nil {
		return "", typed(ErrClusterSelectorUnsupported, "暂不支持指定非默认集群（cluster_id），请省略该参数或升级控制面配置。")
	}
	return s.resolveClusterFn(ctx, p, strings.TrimSpace(requestedClusterID), write)
}

// resolveReadCluster resolves the cluster a read-only operation targets. An
// empty requestedClusterID keeps the historical default-cluster behavior; a
// non-empty ID is resolved (and authorized) through ResolveAdminCluster.
func (s *Service) resolveReadCluster(ctx context.Context, p authorization.Principal, requestedClusterID string) (string, error) {
	if strings.TrimSpace(requestedClusterID) != "" {
		return s.resolveAdminCluster(ctx, p, requestedClusterID, false)
	}
	return s.access.RequireAdminReadCluster(ctx, p)
}

// resolveBuildCluster resolves the cluster a machine build configuration or
// build cache prune targets, gating through RequireAdminForMachineBuildConfig
// when the caller omits cluster_id.
func (s *Service) resolveBuildCluster(ctx context.Context, p authorization.Principal, requestedClusterID string) (string, error) {
	if strings.TrimSpace(requestedClusterID) != "" {
		return s.resolveAdminCluster(ctx, p, requestedClusterID, true)
	}
	return s.access.RequireAdminForMachineBuildConfig(ctx, p)
}

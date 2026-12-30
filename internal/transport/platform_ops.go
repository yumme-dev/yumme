package transport

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/platformops"
	"go.uber.org/zap"
)

// upgradeCacheTTL bounds how long a successful release feed snapshot is cached
// in memory before refreshing; force_refresh bypasses the cache. The TTL
// mirrors platformops.UpgradeCacheTTL, which non-transport consumers use for
// their own release caches.
const upgradeCacheTTL = platformops.UpgradeCacheTTL

// PlatformOps adapts the handler's inventory service, worker-gateway observer
// and release-feed cache into the shared platform-operations orchestration, so
// the ConnectRPC handlers below and the Wave 1C MCP wiring share a single
// authorized implementation. A shared service installed by the assembly layer
// on Observer.PlatformOps takes precedence so ConnectRPC and MCP use the exact
// same instance (multi-cluster resolution and release cache). Otherwise the
// service is built here with the inventory service as the explicit-cluster
// resolver; the release cache stays on the handler fields this method closes
// over, so per-call construction is cheap and always consistent.
func (h *InventoryHandler) PlatformOps() *platformops.Service {
	if h.Observer.PlatformOps != nil {
		return h.Observer.PlatformOps
	}
	var resolveCluster func(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error)
	if h.Service != nil {
		resolveCluster = h.Service.ResolveAdminCluster
	}
	service, err := platformops.NewService(platformops.Config{
		Access: h.Service,
		Audit:  h.Service,
		Observer: platformops.Observer{
			ReadClusterMachines:          h.Observer.ReadClusterMachines,
			ReadSystemComponents:         h.Observer.ReadSystemComponents,
			ReadSystemComponentLogs:      h.Observer.ReadSystemComponentLogs,
			ConfigureClusterMachineBuild: h.Observer.ConfigureClusterMachineBuild,
			PruneBuildCache:              h.Observer.PruneBuildCache,
			TriggerPlatformUpgrade:       h.Observer.TriggerPlatformUpgrade,
			SystemStatusEnabled:          h.Observer.SystemStatusEnabled,
			UpgradeImagePrefix:           h.Observer.UpgradeImagePrefix,
			UpgradeCheckDisabled:         h.Observer.UpgradeCheckDisabled,
			UpgradeReleasesURL:           h.Observer.UpgradeReleasesURL,
			UpgradeHTTPClient:            h.Observer.UpgradeHTTPClient,
		},
		// Multi-cluster resolution rides the inventory service's 4-arg
		// ResolveAdminCluster (write=true for mutating operations).
		ResolveAdminCluster: resolveCluster,
		FetchLatestRelease:  h.latestRelease,
	})
	if err != nil {
		// Unreachable with correct wiring (Access and Audit are both backed by
		// h.Service); guard so the handler can never nil-panic downstream.
		return nil
	}
	return service
}

// platformOpsError maps shared platform-operations errors onto Connect codes.
// Errors that do not carry a platformops sentinel come from the authorization
// or inventory layer and keep their existing inventoryError mapping.
func platformOpsError(log *zap.Logger, err error) error {
	switch {
	case errors.Is(err, platformops.ErrInvalidArgument):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, platformops.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, platformops.ErrForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, platformops.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, platformops.ErrMigrationFailed),
		errors.Is(err, platformops.ErrPreconditionFailed),
		errors.Is(err, platformops.ErrSystemStatusDisabled),
		errors.Is(err, platformops.ErrGatewayUnavailable),
		errors.Is(err, platformops.ErrClusterSelectorUnsupported):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, platformops.ErrCanceled), errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, platformops.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	default:
		return inventoryError(log, err)
	}
}

// latestRelease fetches the latest release snapshot from releasesURL, caching
// successful results for upgradeCacheTTL under h.upgradeMu; force-refresh
// bypasses the cache. Network or parse errors are never cached and never fail
// the caller's RPC; they degrade into an empty snapshot so callers surface
// CheckError instead. The network and parse contract lives in
// platformops.FetchRelease so MCP shares the exact same behavior.
func (h *InventoryHandler) latestRelease(ctx context.Context, releasesURL string, force bool) platformops.ReleaseSnapshot {
	h.upgradeMu.Lock()
	defer h.upgradeMu.Unlock()
	if !force && h.upgradeCache != nil && time.Since(h.upgradeCache.fetchedAt) < upgradeCacheTTL {
		return platformops.ReleaseSnapshot{
			Tag:         h.upgradeCache.tag,
			URL:         h.upgradeCache.url,
			PublishedAt: h.upgradeCache.publishedAt,
			FetchedAt:   h.upgradeCache.fetchedAt,
		}
	}
	snap, err := platformops.FetchRelease(ctx, h.Observer.UpgradeHTTPClient, releasesURL)
	if err == nil {
		h.upgradeCache = &releaseSnapshot{tag: snap.Tag, url: snap.URL, publishedAt: snap.PublishedAt, fetchedAt: snap.FetchedAt}
	}
	return snap
}

// PruneBuildCache relays a global admin's BuildKit cache prune onto the
// requested cluster's live worker mTLS stream, forwarding the explicit
// cluster_id and expected_node_uid instead of assuming the default cluster,
// maps worker-reported failures onto Connect error codes, and audits the
// prune after the worker confirmed it.
func (h *InventoryHandler) PruneBuildCache(ctx context.Context, r *connect.Request[platformv1.PruneBuildCacheRequest]) (*connect.Response[platformv1.PruneBuildCacheResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().PruneBuildCache(ctx, p, r.Msg)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

// CheckPlatformUpgrade reports the running platform version against the
// published release feed so offline operators can still read the current
// version and enter a target manually. Release feed failures never fail the
// RPC: they degrade into CheckError. Worker readiness follows the system
// components report of the policy runtime node.
func (h *InventoryHandler) CheckPlatformUpgrade(ctx context.Context, r *connect.Request[platformv1.CheckPlatformUpgradeRequest]) (*connect.Response[platformv1.CheckPlatformUpgradeResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().CheckPlatformUpgrade(ctx, p, r.Msg.ForceRefresh)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

// TriggerPlatformUpgrade relays a global admin's platform self-upgrade onto
// the policy runtime node's live worker mTLS stream. A failed database
// migration aborts the upgrade on the worker with the running services
// untouched; the RPC surfaces that as FailedPrecondition without auditing.
func (h *InventoryHandler) TriggerPlatformUpgrade(ctx context.Context, r *connect.Request[platformv1.TriggerPlatformUpgradeRequest]) (*connect.Response[platformv1.TriggerPlatformUpgradeResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	resp, err := h.PlatformOps().TriggerPlatformUpgrade(ctx, p, r.Msg.TargetVersion)
	if err != nil {
		return nil, platformOpsError(h.Log, err)
	}
	return connect.NewResponse(resp), nil
}

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
)

// upgradeCacheTTL bounds how long a successful release feed snapshot is cached
// in memory before refreshing; force_refresh bypasses the cache.
const upgradeCacheTTL = 10 * time.Minute

// upgradeBodyLimit caps the release feed response read to prevent oversized
// payloads from exhausting memory.
const upgradeBodyLimit = 64 << 10

// latestRelease fetches the latest release tag from releasesURL, caching
// successful results for upgradeCacheTTL under upgradeMu. Network or parse
// errors are never cached and never fail the caller's RPC; they degrade into
// an empty tag so the caller surfaces CheckError instead.
func (h *InventoryHandler) latestRelease(ctx context.Context, releasesURL string, force bool) releaseSnapshot {
	h.upgradeMu.Lock()
	defer h.upgradeMu.Unlock()
	if !force && h.upgradeCache != nil && time.Since(h.upgradeCache.fetchedAt) < upgradeCacheTTL {
		return *h.upgradeCache
	}
	client := h.Observer.UpgradeHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	snap := releaseSnapshot{fetchedAt: time.Now()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err == nil {
		req.Header.Set("User-Agent", "yumme-server")
		req.Header.Set("Accept", "application/vnd.github+json")
		var resp *http.Response
		if resp, err = client.Do(req); err == nil {
			defer resp.Body.Close()
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, upgradeBodyLimit))
			if readErr != nil {
				err = readErr
			} else if resp.StatusCode != http.StatusOK {
				err = errors.New("release endpoint status " + resp.Status)
			} else {
				var payload struct {
					TagName     string `json:"tag_name"`
					HTMLURL     string `json:"html_url"`
					PublishedAt string `json:"published_at"`
				}
				if jsonErr := json.Unmarshal(body, &payload); jsonErr != nil || payload.TagName == "" {
					err = errors.New("release payload invalid")
				} else {
					snap.tag, snap.url, snap.publishedAt = payload.TagName, payload.HTMLURL, payload.PublishedAt
				}
			}
		}
	}
	if snap.tag != "" {
		h.upgradeCache = &snap
	}
	return snap
}

// upgradeImagePrefix returns the configured platform image prefix, falling back
// to the default GHCR prefix when unset.
func (h *InventoryHandler) upgradeImagePrefix() string {
	if h.Observer.UpgradeImagePrefix != "" {
		return h.Observer.UpgradeImagePrefix
	}
	return buildinfo.DefaultPlatformImagePrefix
}

// relayWorkerError maps transport-level relay failures onto Connect codes,
// mirroring the ConfigureClusterMachineBuild contract.
func relayWorkerError(err error, fallback string) error {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New(fallback))
	}
}

// PruneBuildCache relays a global admin's BuildKit cache prune onto the policy
// runtime node's live worker mTLS stream, maps worker-reported failures onto
// Connect error codes, and audits the prune after the worker confirmed it.
func (h *InventoryHandler) PruneBuildCache(ctx context.Context, r *connect.Request[platformv1.PruneBuildCacheRequest]) (*connect.Response[platformv1.PruneBuildCacheResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	m := r.Msg
	machineName := strings.TrimSpace(m.MachineName)
	if len(machineName) > 253 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("machine_name 长度不能超过 253 字符"))
	}
	runtimeClusterID, err := h.Service.RequireAdminForMachineBuildConfig(ctx, p)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if h.Observer.PruneBuildCache == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("控制面尚未启用 worker 网关。"))
	}
	resp, err := h.Observer.PruneBuildCache(ctx, runtimeClusterID, &platformv1.WorkerBuildCachePruneRequest{MachineName: machineName, All: m.All})
	if err != nil {
		return nil, relayWorkerError(err, "运行节点的 worker 尚未在线或响应超时，请稍后重试。")
	}
	switch resp.GetErrorCode() {
	case "INVALID_ARGUMENT":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("worker 拒绝无效的清理请求："+resp.GetMessage()))
	case "NOT_FOUND":
		return nil, connect.NewError(connect.CodeNotFound, errors.New("目标机器不存在或已从集群移除："+resp.GetMessage()))
	case "FORBIDDEN":
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝清理构建缓存："+resp.GetMessage()))
	case "UNAVAILABLE":
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("worker 暂时无法清理构建缓存，请稍后重试。"))
	}
	if err := h.Service.RecordBuildCachePruneAudit(ctx, p, machineName, m.All, len(resp.GetResults()), resp.GetTotalReclaimedBytes()); err != nil {
		return nil, inventoryError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.PruneBuildCacheResponse{Results: resp.GetResults(), TotalReclaimedBytes: resp.GetTotalReclaimedBytes()}), nil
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
	if err := h.Service.RequireAdmin(ctx, p); err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if !h.Observer.SystemStatusEnabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前实例已关闭系统组件观测与自升级"))
	}
	current := buildinfo.Current()
	result := &platformv1.CheckPlatformUpgradeResponse{
		CurrentVersion: current.Version,
		CurrentCommit:  current.Commit,
		ImagePrefix:    h.upgradeImagePrefix(),
	}
	runtimeClusterID, policyErr := h.Service.RequireAdminForMachineBuildConfig(ctx, p)
	switch {
	case errors.Is(policyErr, authorization.ErrNotFound):
		result.WorkerReason = "请先接入集群并完成注册。"
	case policyErr != nil:
		return nil, inventoryError(h.Log, policyErr)
	case h.Observer.ReadSystemComponents == nil:
		result.WorkerReason = "控制面尚未启用 worker 网关。"
	default:
		if report, _ := h.Observer.ReadSystemComponents(runtimeClusterID); report != nil && report.ErrorCode == "" {
			result.WorkerReady = true
		} else {
			result.WorkerReason = "等待策略运行节点的 worker 上报系统组件状态。"
		}
	}
	if h.Observer.UpgradeCheckDisabled {
		result.CheckDisabled = true
		return connect.NewResponse(result), nil
	}
	releasesURL := h.Observer.UpgradeReleasesURL
	if releasesURL == "" {
		releasesURL = buildinfo.DefaultReleasesAPIURL
	}
	latest := h.latestRelease(ctx, releasesURL, r.Msg.ForceRefresh)
	if latest.tag == "" {
		result.CheckError = "暂时无法获取最新版本信息（实例可能处于离线环境），请稍后重试或直接手动输入目标版本。"
	} else {
		result.LatestVersion = latest.tag
		result.ReleaseUrl = latest.url
		result.PublishedAt = latest.publishedAt
		result.UpgradeAvailable = buildinfo.IsNewerRelease(current.Version, latest.tag)
	}
	return connect.NewResponse(result), nil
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
	runtimeClusterID, err := h.Service.RequireAdminForMachineBuildConfig(ctx, p)
	if err != nil {
		return nil, inventoryError(h.Log, err)
	}
	if !h.Observer.SystemStatusEnabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前实例已关闭系统自升级"))
	}
	targetVersion := strings.TrimSpace(r.Msg.TargetVersion)
	prefix := h.upgradeImagePrefix()
	serverImage, workerImage, ok := buildinfo.PlatformImages(prefix, targetVersion)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("target_version 必须是合法的发布版本号（如 v0.3.0 或 v0.3.0-rc.1）"))
	}
	if h.Observer.TriggerPlatformUpgrade == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("控制面尚未启用 worker 网关。"))
	}
	resp, err := h.Observer.TriggerPlatformUpgrade(ctx, runtimeClusterID, &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: targetVersion, ImagePrefix: prefix})
	if err != nil {
		return nil, relayWorkerError(err, "运行节点的 worker 尚未在线或响应超时，请稍后重试。")
	}
	switch resp.GetErrorCode() {
	case "INVALID_ARGUMENT":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("worker 拒绝无效的升级目标："+resp.GetMessage()))
	case "NOT_FOUND":
		return nil, connect.NewError(connect.CodeNotFound, errors.New("集群中未找到平台系统工作负载（yumme-server / yumme-worker）："+resp.GetMessage()))
	case "FORBIDDEN":
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝执行平台升级："+resp.GetMessage()))
	case "MIGRATION_FAILED":
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("数据库迁移失败，已中止升级（现网服务未受影响）："+resp.GetMessage()))
	case "UNAVAILABLE":
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("worker 暂时无法执行平台升级，请稍后重试。"))
	}
	// Worker-resolved image refs win; fall back to the locally derived refs if
	// the worker omits them, so audit rows always carry concrete images.
	appliedServerImage, appliedWorkerImage := resp.GetServerImage(), resp.GetWorkerImage()
	if appliedServerImage == "" {
		appliedServerImage = serverImage
	}
	if appliedWorkerImage == "" {
		appliedWorkerImage = workerImage
	}
	if err := h.Service.RecordPlatformUpgradeAudit(ctx, p, targetVersion, appliedServerImage, appliedWorkerImage, resp.GetMigrateJobName()); err != nil {
		return nil, inventoryError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.TriggerPlatformUpgradeResponse{
		TargetVersion:  targetVersion,
		ServerImage:    appliedServerImage,
		WorkerImage:    appliedWorkerImage,
		MigrateJobName: resp.GetMigrateJobName(),
		Message:        resp.GetMessage(),
	}), nil
}

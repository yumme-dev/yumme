package platformops

import (
	"context"
	"errors"
	"strings"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
)

// CheckPlatformUpgrade reports the running platform version against the
// published release feed so offline operators can still read the current
// version and enter a target manually. Release feed failures never fail the
// call: they degrade into CheckError. Worker readiness follows the system
// components report of the policy runtime node.
func (s *Service) CheckPlatformUpgrade(ctx context.Context, p authorization.Principal, forceRefresh bool) (*platformv1.CheckPlatformUpgradeResponse, error) {
	if err := s.access.RequireAdminRead(ctx, p); err != nil {
		return nil, err
	}
	if !s.observer.SystemStatusEnabled {
		return nil, typed(ErrSystemStatusDisabled, "当前实例已关闭系统组件观测与自升级")
	}
	current := buildinfo.Current()
	result := &platformv1.CheckPlatformUpgradeResponse{
		CurrentVersion: current.Version,
		CurrentCommit:  current.Commit,
		ImagePrefix:    s.upgradeImagePrefix(),
	}
	runtimeClusterID, policyErr := s.access.RequireAdminReadCluster(ctx, p)
	switch {
	case errors.Is(policyErr, authorization.ErrNotFound):
		result.WorkerReason = "请先接入集群并完成注册。"
	case policyErr != nil:
		return nil, policyErr
	case s.observer.ReadSystemComponents == nil:
		result.WorkerReason = "控制面尚未启用 worker 网关。"
	default:
		if report, _ := s.observer.ReadSystemComponents(runtimeClusterID); report != nil && report.ErrorCode == "" {
			result.WorkerReady = true
		} else {
			result.WorkerReason = "等待策略运行节点的 worker 上报系统组件状态。"
		}
	}
	if s.observer.UpgradeCheckDisabled {
		result.CheckDisabled = true
		return result, nil
	}
	releasesURL := s.observer.UpgradeReleasesURL
	if releasesURL == "" {
		releasesURL = buildinfo.DefaultReleasesAPIURL
	}
	var latest ReleaseSnapshot
	if s.fetchLatestRelease != nil {
		latest = s.fetchLatestRelease(ctx, releasesURL, forceRefresh)
	}
	if latest.Tag == "" {
		result.CheckError = "暂时无法获取最新版本信息（实例可能处于离线环境），请稍后重试或直接手动输入目标版本。"
	} else {
		result.LatestVersion = latest.Tag
		result.ReleaseUrl = latest.URL
		result.PublishedAt = latest.PublishedAt
		result.UpgradeAvailable = buildinfo.IsNewerRelease(current.Version, latest.Tag)
	}
	return result, nil
}

// TriggerPlatformUpgrade relays a global admin's platform self-upgrade onto
// the policy runtime node's live worker mTLS stream. A failed database
// migration aborts the upgrade on the worker with the running services
// untouched; callers surface that as a precondition failure without auditing.
func (s *Service) TriggerPlatformUpgrade(ctx context.Context, p authorization.Principal, targetVersion string) (*platformv1.TriggerPlatformUpgradeResponse, error) {
	runtimeClusterID, err := s.access.RequireAdminForMachineBuildConfig(ctx, p)
	if err != nil {
		return nil, err
	}
	if !s.observer.SystemStatusEnabled {
		return nil, typed(ErrSystemStatusDisabled, "当前实例已关闭系统自升级")
	}
	targetVersion = strings.TrimSpace(targetVersion)
	prefix := s.upgradeImagePrefix()
	serverImage, workerImage, ok := buildinfo.PlatformImages(prefix, targetVersion)
	if !ok {
		return nil, typed(ErrInvalidArgument, "target_version 必须是合法的发布版本号（如 v0.3.0 或 v0.3.0-rc.1）")
	}
	if s.observer.TriggerPlatformUpgrade == nil {
		return nil, typed(ErrGatewayUnavailable, "控制面尚未启用 worker 网关。")
	}
	resp, err := s.observer.TriggerPlatformUpgrade(ctx, runtimeClusterID, &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: targetVersion, ImagePrefix: prefix})
	if err != nil {
		return nil, relayError(err)
	}
	switch code := resp.GetErrorCode(); code {
	case "":
		// Worker confirmed the upgrade; fall through to the audit path.
	case "INVALID_ARGUMENT":
		return nil, typed(ErrInvalidArgument, "worker 拒绝无效的升级目标："+resp.GetMessage())
	case "NOT_FOUND":
		return nil, typed(ErrNotFound, "集群中未找到平台系统工作负载（yumme-server / yumme-worker）："+resp.GetMessage())
	case "FORBIDDEN":
		return nil, typed(ErrForbidden, "worker 拒绝执行平台升级："+resp.GetMessage())
	case "CONFLICT", "FAILED_PRECONDITION", "PRECONDITION_FAILED":
		return nil, typed(ErrPreconditionFailed, "worker 拒绝执行平台升级（集群状态不满足升级前置条件）："+resp.GetMessage())
	case "MIGRATION_FAILED":
		return nil, typed(ErrMigrationFailed, "数据库迁移失败，已中止升级（现网服务未受影响）："+resp.GetMessage())
	case "UNAVAILABLE":
		return nil, typed(ErrUnavailable, "worker 暂时无法执行平台升级，请稍后重试。")
	default:
		// Fail closed on any unknown non-empty error code: an unconfirmed
		// relay must never be audited as a success.
		if code != "" {
			return nil, typed(ErrUnavailable, "worker 返回了未知的失败状态（"+code+"），请稍后重试。")
		}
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
	if err := s.audit.RecordPlatformUpgradeAudit(ctx, p, targetVersion, appliedServerImage, appliedWorkerImage, resp.GetMigrateJobName()); err != nil {
		return nil, err
	}
	return &platformv1.TriggerPlatformUpgradeResponse{
		TargetVersion:  targetVersion,
		ServerImage:    appliedServerImage,
		WorkerImage:    appliedWorkerImage,
		MigrateJobName: resp.GetMigrateJobName(),
		Message:        resp.GetMessage(),
	}, nil
}

// upgradeImagePrefix returns the configured platform image prefix, falling
// back to the default GHCR prefix when unset.
func (s *Service) upgradeImagePrefix() string {
	if s.observer.UpgradeImagePrefix != "" {
		return s.observer.UpgradeImagePrefix
	}
	return buildinfo.DefaultPlatformImagePrefix
}

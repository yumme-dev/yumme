package platformops

import (
	"context"
	"errors"
	"strings"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
)

// ListClusterMachines returns the machines the worker gateway last reported
// for the requested cluster. An empty clusterID keeps the historical
// default-cluster behavior; failures of the read-only report degrade into a
// soft Reason on a successful response, mirroring the transport contract.
func (s *Service) ListClusterMachines(ctx context.Context, p authorization.Principal, requestedClusterID string) (*platformv1.ListClusterMachinesResponse, error) {
	runtimeClusterID, err := s.resolveReadCluster(ctx, p, requestedClusterID)
	result := &platformv1.ListClusterMachinesResponse{}
	if errors.Is(err, authorization.ErrNotFound) {
		result.Reason = "请先接入集群并完成注册。"
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	if s.observer.ReadClusterMachines == nil {
		result.Reason = "控制面尚未启用 worker 网关。"
		return result, nil
	}
	report, observed := s.observer.ReadClusterMachines(runtimeClusterID)
	switch {
	case report == nil:
		result.Reason = "等待策略运行节点的 worker 上报集群机器。"
	case report.ErrorCode == "FORBIDDEN":
		result.Reason = "worker 缺少 Kubernetes 节点列表的只读权限。"
	case report.ErrorCode == "UNAVAILABLE":
		result.Reason = "worker 暂时无法读取 Kubernetes 节点列表。"
	default:
		result.Machines, result.Truncated = report.Machines, report.Truncated
		result.ObservedAt = rfc3339(observed)
	}
	return result, nil
}

// ConfigureClusterMachineBuild relays a global admin's build role and
// concurrency configuration for one cluster machine onto the requested
// cluster's live worker mTLS stream, forwards the optional expected_node_uid
// optimistic-concurrency guard verbatim, maps worker-reported failures onto
// typed errors, and audits the change only after the worker confirmed it.
func (s *Service) ConfigureClusterMachineBuild(ctx context.Context, p authorization.Principal, req *platformv1.ConfigureClusterMachineBuildRequest) (*platformv1.ConfigureClusterMachineBuildResponse, error) {
	machineName := strings.TrimSpace(req.GetMachineName())
	if machineName == "" || len(machineName) > 253 {
		return nil, typed(ErrInvalidArgument, "machine_name 不能为空且长度不能超过 253 字符")
	}
	if !buildconcurrency.ValidBuildRole(req.GetBuildRole()) || !buildconcurrency.ValidConcurrencyMode(req.GetConcurrencyMode()) {
		return nil, typed(ErrInvalidArgument, "build_role 必须是 NONE/SHARED/DEDICATED，concurrency_mode 必须是 AUTO/MANUAL")
	}
	manual := int(req.GetManualConcurrency())
	if manual < 0 || manual > buildconcurrency.MaxManualConcurrency {
		return nil, typed(ErrInvalidArgument, "manual_concurrency 必须在 0..32 之间")
	}
	if req.GetBuildRole() != buildconcurrency.RoleNone && req.GetConcurrencyMode() == buildconcurrency.ModeManual && manual < 1 {
		return nil, typed(ErrInvalidArgument, "MANUAL 模式必须提供 1..32 的 manual_concurrency")
	}
	runtimeClusterID, err := s.resolveBuildCluster(ctx, p, req.GetClusterId())
	if err != nil {
		return nil, err
	}
	if s.observer.ConfigureClusterMachineBuild == nil {
		return nil, typed(ErrGatewayUnavailable, "控制面尚未启用 worker 网关。")
	}
	resp, err := s.observer.ConfigureClusterMachineBuild(ctx, runtimeClusterID, &platformv1.WorkerMachineBuildConfigRequest{
		MachineName:       machineName,
		BuildRole:         req.GetBuildRole(),
		ConcurrencyMode:   req.GetConcurrencyMode(),
		ManualConcurrency: req.GetManualConcurrency(),
		ExpectedNodeUid:   strings.TrimSpace(req.GetExpectedNodeUid()),
	})
	if err != nil {
		return nil, relayError(err)
	}
	switch code := resp.GetErrorCode(); code {
	case "":
		// Worker confirmed the change; fall through to the snapshot check.
	case "FORBIDDEN":
		return nil, typed(ErrForbidden, "worker 拒绝修改该机器的构建配置："+resp.GetMessage())
	case "NOT_FOUND":
		return nil, typed(ErrNotFound, "目标机器不存在或已从集群移除："+resp.GetMessage())
	case "INVALID_ARGUMENT":
		return nil, typed(ErrInvalidArgument, "worker 拒绝无效的构建配置："+resp.GetMessage())
	case "CONFLICT", "FAILED_PRECONDITION", "PRECONDITION_FAILED":
		return nil, typed(ErrPreconditionFailed, "worker 拒绝修改该机器的构建配置（目标机器状态已变化，请刷新后重试）："+resp.GetMessage())
	case "UNAVAILABLE":
		return nil, typed(ErrUnavailable, "worker 暂时无法应用构建配置，请稍后重试。")
	default:
		// Fail closed on any unknown non-empty error code: an unconfirmed
		// relay must never reach the audit path as a success.
		if code != "" {
			return nil, typed(ErrUnavailable, "worker 返回了未知的失败状态（"+code+"），请稍后重试。")
		}
	}
	if resp.GetMachine() == nil {
		return nil, typed(ErrUnavailable, "worker 未返回应用后的机器快照，请稍后重试。")
	}
	auditErr := error(nil)
	if scoped, ok := s.audit.(interface {
		RecordMachineBuildConfigAuditScoped(context.Context, authorization.Principal, string, string, string, string, string, int) error
	}); ok {
		auditErr = scoped.RecordMachineBuildConfigAuditScoped(ctx, p, runtimeClusterID, resp.GetMachine().GetUid(), machineName, req.GetBuildRole(), req.GetConcurrencyMode(), manual)
	} else {
		auditErr = s.audit.RecordMachineBuildConfigAudit(ctx, p, machineName, req.GetBuildRole(), req.GetConcurrencyMode(), manual)
	}
	if err := auditErr; err != nil {
		return nil, err
	}
	return &platformv1.ConfigureClusterMachineBuildResponse{Machine: resp.GetMachine()}, nil
}

// PruneBuildCache relays a global admin's BuildKit cache prune onto the
// requested cluster's live worker mTLS stream and audits the prune only
// after the worker confirmed it. An explicit cluster_id is resolved through
// the configured resolver or fails closed; it is never silently replaced by
// the default cluster.
func (s *Service) PruneBuildCache(ctx context.Context, p authorization.Principal, req *platformv1.PruneBuildCacheRequest) (*platformv1.PruneBuildCacheResponse, error) {
	machineName := strings.TrimSpace(req.GetMachineName())
	if len(machineName) > 253 {
		return nil, typed(ErrInvalidArgument, "machine_name 长度不能超过 253 字符")
	}
	runtimeClusterID, err := s.resolveBuildCluster(ctx, p, req.GetClusterId())
	if err != nil {
		return nil, err
	}
	if s.observer.PruneBuildCache == nil {
		return nil, typed(ErrGatewayUnavailable, "控制面尚未启用 worker 网关。")
	}
	resp, err := s.observer.PruneBuildCache(ctx, runtimeClusterID, &platformv1.WorkerBuildCachePruneRequest{
		MachineName:     machineName,
		All:             req.GetAll(),
		ExpectedNodeUid: strings.TrimSpace(req.GetExpectedNodeUid()),
	})
	if err != nil {
		return nil, relayError(err)
	}
	switch code := resp.GetErrorCode(); code {
	case "":
		// Worker confirmed the prune; fall through to the audit path.
	case "INVALID_ARGUMENT":
		return nil, typed(ErrInvalidArgument, "worker 拒绝无效的清理请求："+resp.GetMessage())
	case "NOT_FOUND":
		return nil, typed(ErrNotFound, "目标机器不存在或已从集群移除："+resp.GetMessage())
	case "FORBIDDEN":
		return nil, typed(ErrForbidden, "worker 拒绝清理构建缓存："+resp.GetMessage())
	case "CONFLICT", "FAILED_PRECONDITION", "PRECONDITION_FAILED":
		return nil, typed(ErrPreconditionFailed, "worker 拒绝清理构建缓存（目标机器状态已变化，请刷新后重试）："+resp.GetMessage())
	case "UNAVAILABLE":
		return nil, typed(ErrUnavailable, "worker 暂时无法清理构建缓存，请稍后重试。")
	default:
		// Fail closed on any unknown non-empty error code: an unconfirmed
		// relay must never be audited as a success.
		if code != "" {
			return nil, typed(ErrUnavailable, "worker 返回了未知的失败状态（"+code+"），请稍后重试。")
		}
	}
	auditErr := error(nil)
	if scoped, ok := s.audit.(interface {
		RecordBuildCachePruneAuditScoped(context.Context, authorization.Principal, string, string, string, bool, int, int64) error
	}); ok {
		nodeUID := ""
		if machineName != "" {
			nodeUID = strings.TrimSpace(req.GetExpectedNodeUid())
			if len(resp.GetResults()) > 0 && strings.TrimSpace(resp.GetResults()[0].GetNodeUid()) != "" {
				nodeUID = strings.TrimSpace(resp.GetResults()[0].GetNodeUid())
			}
		}
		auditErr = scoped.RecordBuildCachePruneAuditScoped(ctx, p, runtimeClusterID, nodeUID, machineName, req.GetAll(), len(resp.GetResults()), resp.GetTotalReclaimedBytes())
	} else {
		auditErr = s.audit.RecordBuildCachePruneAudit(ctx, p, machineName, req.GetAll(), len(resp.GetResults()), resp.GetTotalReclaimedBytes())
	}
	if err := auditErr; err != nil {
		return nil, err
	}
	return &platformv1.PruneBuildCacheResponse{Results: resp.GetResults(), TotalReclaimedBytes: resp.GetTotalReclaimedBytes()}, nil
}

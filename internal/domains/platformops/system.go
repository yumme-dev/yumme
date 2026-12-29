package platformops

import (
	"context"
	"errors"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// ListSystemComponents returns the platform system components the policy
// runtime node's worker last reported. The whole surface is gated by
// SystemStatusEnabled: instances that turned observation off fail closed
// with ErrSystemStatusDisabled. Report failures degrade into a soft Reason
// on a successful response, mirroring the transport contract.
func (s *Service) ListSystemComponents(ctx context.Context, p authorization.Principal, requestedClusterID string) (*platformv1.ListSystemComponentsResponse, error) {
	runtimeClusterID, err := s.resolveReadCluster(ctx, p, requestedClusterID)
	result := &platformv1.ListSystemComponentsResponse{}
	if !s.observer.SystemStatusEnabled && (err == nil || errors.Is(err, authorization.ErrNotFound)) {
		return nil, typed(ErrSystemStatusDisabled, "当前实例已关闭系统组件观测")
	}
	if errors.Is(err, authorization.ErrNotFound) {
		result.Reason = "请先接入集群并完成注册。"
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	if s.observer.ReadSystemComponents == nil {
		result.Reason = "控制面尚未启用 worker 网关。"
		return result, nil
	}
	report, observed := s.observer.ReadSystemComponents(runtimeClusterID)
	switch {
	case report == nil:
		result.Reason = "等待策略运行节点的 worker 上报系统组件状态。"
	case report.ErrorCode == "FORBIDDEN":
		result.Reason = "worker 缺少读取系统组件 Pod 列表的只读权限。"
	case report.ErrorCode == "UNAVAILABLE":
		result.Reason = "worker 暂时无法读取系统组件 Pod 列表。"
	default:
		result.Components, result.Truncated = report.Components, report.Truncated
		result.ObservedAt = rfc3339(observed)
	}
	return result, nil
}

// ReadSystemComponentLogs relays a read of one whitelisted platform system
// component's logs onto the requested cluster's live worker mTLS stream.
// Like ListSystemComponents it is gated by SystemStatusEnabled; read
// failures degrade into soft reasons instead of RPC errors.
func (s *Service) ReadSystemComponentLogs(ctx context.Context, p authorization.Principal, req *platformv1.ReadSystemComponentLogsRequest) (*platformv1.ReadSystemComponentLogsResponse, error) {
	runtimeClusterID, err := s.access.RequireAdminReadCluster(ctx, p)
	if !s.observer.SystemStatusEnabled && (err == nil || errors.Is(err, authorization.ErrNotFound)) {
		return nil, typed(ErrSystemStatusDisabled, "当前实例已关闭系统组件观测")
	}
	if errors.Is(err, authorization.ErrNotFound) {
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "请先接入集群并完成注册。"}, nil
	}
	if err != nil {
		return nil, err
	}
	if !workerprotocol.AllowedSystemNamespace(req.GetNamespace()) || !workerprotocol.ValidKubeObjectName(req.GetPodName()) {
		return nil, typed(ErrInvalidArgument, "仅允许查看平台白名单系统组件的日志")
	}
	if container := req.GetContainer(); container != "" && !workerprotocol.ValidKubeObjectName(container) {
		return nil, typed(ErrInvalidArgument, "容器名格式无效")
	}
	if s.observer.ReadSystemComponentLogs == nil {
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "控制面尚未启用 worker 网关。"}, nil
	}
	resp, err := s.observer.ReadSystemComponentLogs(ctx, runtimeClusterID, &platformv1.WorkerSystemLogRequest{
		Namespace: req.GetNamespace(),
		PodName:   req.GetPodName(),
		Container: req.GetContainer(),
		TailLines: req.GetTailLines(),
		Previous:  req.GetPrevious(),
	})
	if err != nil {
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "当前运行节点的 worker 尚未在线或读取超时，请稍后重试。"}, nil
	}
	switch code := resp.GetErrorCode(); code {
	case "":
		return &platformv1.ReadSystemComponentLogsResponse{
			Content:   string(resp.GetContent()),
			Truncated: resp.GetTruncated(),
		}, nil
	case "FORBIDDEN":
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "目标组件不在只读日志白名单内，或 worker 缺少 pods/log 只读权限。"}, nil
	case "NOT_FOUND":
		if req.GetPrevious() {
			return &platformv1.ReadSystemComponentLogsResponse{Reason: "该容器尚无上次退出的历史日志。"}, nil
		}
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "目标 Pod 或容器不存在（可能已重建，请刷新组件列表）。"}, nil
	case "UNAVAILABLE":
		return &platformv1.ReadSystemComponentLogsResponse{Reason: "暂时无法读取该组件日志，请稍后重试。"}, nil
	default:
		// Fail closed on any unknown non-empty error code instead of serving
		// the (empty) payload as if the read had succeeded.
		if code != "" {
			return &platformv1.ReadSystemComponentLogsResponse{Reason: "worker 返回了未知的失败状态（" + code + "），请稍后重试。"}, nil
		}
		return &platformv1.ReadSystemComponentLogsResponse{
			Content:   string(resp.GetContent()),
			Truncated: resp.GetTruncated(),
		}, nil
	}
}

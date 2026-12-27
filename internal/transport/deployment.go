package transport

import (
	"context"
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"go.uber.org/zap"
)

// RuntimeLogReader fetches on-demand pod logs over a cluster's active worker stream.
type RuntimeLogReader interface {
	ReadRuntimeLogs(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error)
}

type DeploymentHandler struct {
	Service     *deployment.Service
	RuntimeLogs RuntimeLogReader
	Log         *zap.Logger
}

func NewDeploymentHandler(service *deployment.Service, runtimeLogs RuntimeLogReader, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewDeploymentServiceHandler(&DeploymentHandler{Service: service, RuntimeLogs: runtimeLogs, Log: log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func deploymentError(log *zap.Logger, err error) error {
	// ErrArtifactInvalid 与 ErrVerification 同映射：手动发布统一按不可受理呈现，
	// 终态分类只供自动发布关停判定使用。
	if errors.Is(err, deployment.ErrNotReady) || errors.Is(err, deployment.ErrVerification) || errors.Is(err, deployment.ErrArtifactInvalid) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return RPCError(log, err)
}

func deploymentMessage(v deployment.Result) *platformv1.Deployment {
	r, o := v.Release, v.Operation
	return &platformv1.Deployment{
		Release: &platformv1.Release{
			Id: r.ID, WorkspaceId: r.WorkspaceID, ApplicationId: r.ApplicationID,
			EnvironmentId: r.EnvironmentID, EnvironmentSlug: r.EnvironmentSlug, DeploymentName: r.DeploymentName,
			Artifact:              &platformv1.ReleaseArtifact{Id: r.Artifact.ID, RegistryId: r.Artifact.RegistryID, Repository: r.Artifact.Repository, Digest: r.Artifact.Digest, Platform: r.Artifact.Platform, ImageRef: r.Artifact.ImageRef, Tag: r.Artifact.Tag, GitBranch: r.Artifact.GitBranch, GitCommitSha: r.Artifact.GitCommitSHA},
			RuntimeConfigRevision: r.RuntimeConfigRevision, Replicas: r.Replicas,
			Placement: &platformv1.Placement{ClusterId: r.Placement.ClusterID, PolicyRevision: r.Placement.PolicyRevision, RuntimeType: r.Placement.RuntimeType, DefaultDomain: r.Placement.DefaultDomain},
			Domains:   r.Domains, PreviousServingId: r.PreviousServingID, RollbackOf: r.RollbackOf, Source: r.Source, ActorId: r.ActorID, CreatedAt: timestamp(r.CreatedAt),
		},
		Operation: &platformv1.DeploymentOperation{Id: o.ID, WorkspaceId: o.WorkspaceID, ApplicationId: o.ApplicationID, EnvironmentId: o.EnvironmentID, EnvironmentSlug: o.EnvironmentSlug, DeploymentName: o.DeploymentName, ReleaseId: o.ReleaseID, Generation: o.Generation, Action: o.Action, State: o.State, Active: o.Active, ActorId: o.ActorID, ErrorCode: o.ErrorCode, RecoveryOf: o.RecoveryOf, CreatedAt: timestamp(o.CreatedAt), FinishedAt: optionalTimestamp(o.FinishedAt)},
	}
}

func expectedRuntime(v *platformv1.ExpectedRuntime) (deployment.Expected, error) {
	if v == nil {
		return deployment.Expected{}, authorization.ErrInvalid
	}
	return deployment.Expected{Generation: v.Generation, ServingReleaseID: v.ServingReleaseId, ConfigRevision: v.ConfigRevision}, nil
}

func (h *DeploymentHandler) PreviewDeployment(ctx context.Context, r *connect.Request[platformv1.PreviewDeploymentRequest]) (*connect.Response[platformv1.PreviewDeploymentResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	msg := r.Msg
	expected, err := expectedRuntime(msg.Expected)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	preview, err := h.Service.Preview(ctx, principal, msg.WorkspaceId, msg.ApplicationId, deployment.CreateInput{
		EnvironmentID: msg.EnvironmentId, DeploymentName: msg.DeploymentName, ArtifactID: msg.ArtifactId, ImageRef: msg.ImageRef, RegistryID: msg.RegistryId, RuntimeConfigRevision: msg.RuntimeConfigRevision, ExpectedPolicyRevision: msg.ExpectedPolicyRevision, Expected: expected,
	}, msg.TargetReleaseId)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.PreviewDeploymentResponse{
		ArtifactDigest: preview.Artifact.Digest, Platform: preview.Artifact.Platform, RuntimeConfigRevision: preview.RuntimeConfigRevision,
		Domains: preview.Domains, TlsStatus: preview.TLSStatus, ImageRef: preview.Artifact.ImageRef,
		ArtifactTag: preview.Artifact.Tag, GitBranch: preview.Artifact.GitBranch, GitCommitSha: preview.Artifact.GitCommitSHA,
	}), nil
}

func (h *DeploymentHandler) CreateDeployment(ctx context.Context, r *connect.Request[platformv1.CreateDeploymentRequest]) (*connect.Response[platformv1.CreateDeploymentResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	expected, err := expectedRuntime(r.Msg.Expected)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.CreateDeployment(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, deployment.CreateInput{EnvironmentID: r.Msg.EnvironmentId, DeploymentName: r.Msg.DeploymentName, ArtifactID: r.Msg.ArtifactId, ImageRef: r.Msg.ImageRef, RegistryID: r.Msg.RegistryId, RuntimeConfigRevision: r.Msg.RuntimeConfigRevision, ExpectedPolicyRevision: r.Msg.ExpectedPolicyRevision, Expected: expected, IdempotencyKey: r.Msg.IdempotencyKey})
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateDeploymentResponse{Deployment: deploymentMessage(v)}), nil
}

func (h *DeploymentHandler) PromoteDeployment(ctx context.Context, r *connect.Request[platformv1.PromoteDeploymentRequest]) (*connect.Response[platformv1.PromoteDeploymentResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	expected, err := expectedRuntime(r.Msg.Expected)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.PromoteDeployment(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, deployment.PromoteInput{
		SourceEnvironmentID:    r.Msg.SourceEnvironmentId,
		TargetEnvironmentID:    r.Msg.TargetEnvironmentId,
		SourceDeploymentName:   r.Msg.SourceDeploymentName,
		TargetDeploymentName:   r.Msg.TargetDeploymentName,
		SourceReleaseID:        r.Msg.SourceReleaseId,
		RuntimeConfigRevision:  r.Msg.RuntimeConfigRevision,
		ExpectedPolicyRevision: r.Msg.ExpectedPolicyRevision,
		Expected:               expected,
		IdempotencyKey:         r.Msg.IdempotencyKey,
	})
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	projected := deploymentMessage(v)
	return connect.NewResponse(&platformv1.PromoteDeploymentResponse{
		Release:   projected.Release,
		Operation: projected.Operation,
		Replayed:  v.Replayed,
	}), nil
}

func (h *DeploymentHandler) GetDeployment(ctx context.Context, r *connect.Request[platformv1.GetDeploymentRequest]) (*connect.Response[platformv1.GetDeploymentResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.Get(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.OperationId)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetDeploymentResponse{Deployment: deploymentMessage(v)}), nil
}

func (h *DeploymentHandler) ListDeployments(ctx context.Context, r *connect.Request[platformv1.ListDeploymentsRequest]) (*connect.Response[platformv1.ListDeploymentsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.ListForSlot(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName, int(r.Msg.Limit), r.Msg.Cursor)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	result := &platformv1.ListDeploymentsResponse{NextCursor: v.NextCursor}
	for _, item := range v.Items {
		result.Deployments = append(result.Deployments, deploymentMessage(item))
	}
	return connect.NewResponse(result), nil
}

func (h *DeploymentHandler) GetRuntimeStatus(ctx context.Context, r *connect.Request[platformv1.GetRuntimeStatusRequest]) (*connect.Response[platformv1.GetRuntimeStatusResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.GetStatusForSlot(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetRuntimeStatusResponse{Status: &platformv1.RuntimeStatus{WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, EnvironmentId: v.EnvironmentID, EnvironmentSlug: v.EnvironmentSlug, DeploymentName: v.DeploymentName, Generation: v.Generation, DesiredState: v.DesiredState, DesiredReleaseId: v.DesiredReleaseID, ServingReleaseId: v.ServingReleaseID, ServingGeneration: v.ServingGeneration, ServingConfigRevision: v.ServingConfigRevision, ObservedGeneration: v.ObservedGeneration, ObservedState: v.ObservedState, DesiredReplicas: v.DesiredReplicas, ReadyReplicas: v.ReadyReplicas, ActiveOperationId: v.ActiveOperationID, LastObservedAt: optionalTimestamp(v.LastObservedAt)}}), nil
}

func (h *DeploymentHandler) RollbackDeployment(ctx context.Context, r *connect.Request[platformv1.RollbackDeploymentRequest]) (*connect.Response[platformv1.RollbackDeploymentResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	expected, err := expectedRuntime(r.Msg.Expected)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.Rollback(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, deployment.RollbackInput{EnvironmentID: r.Msg.EnvironmentId, DeploymentName: r.Msg.DeploymentName, TargetReleaseID: r.Msg.TargetReleaseId, ExpectedPolicyRevision: r.Msg.ExpectedPolicyRevision, Expected: expected, IdempotencyKey: r.Msg.IdempotencyKey})
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RollbackDeploymentResponse{Deployment: deploymentMessage(v)}), nil
}

func (h *DeploymentHandler) ChangeRuntime(ctx context.Context, r *connect.Request[platformv1.ChangeRuntimeRequest]) (*connect.Response[platformv1.ChangeRuntimeResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	expected, err := expectedRuntime(r.Msg.Expected)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	input := deployment.ChangeInput{EnvironmentID: r.Msg.EnvironmentId, DeploymentName: r.Msg.DeploymentName, Expected: expected, IdempotencyKey: r.Msg.IdempotencyKey}
	var result deployment.Result
	switch r.Msg.Action {
	case deployment.Start:
		result, err = h.Service.Start(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, input)
	case deployment.Stop:
		result, err = h.Service.Stop(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, input)
	case deployment.Restart:
		result, err = h.Service.Restart(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, input)
	default:
		err = authorization.ErrInvalid
	}
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ChangeRuntimeResponse{Deployment: deploymentMessage(result)}), nil
}

// runtimeObservationTime 解析可选的 RFC3339 边界；空字符串表示不设界。
func runtimeObservationTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, authorization.ErrInvalid
	}
	return parsed, nil
}

func runtimePodsFromWorker(items []*platformv1.RuntimePodInfo) []*platformv1.RuntimePod {
	pods := make([]*platformv1.RuntimePod, 0, len(items))
	for _, pod := range items {
		if pod == nil {
			continue
		}
		pods = append(pods, &platformv1.RuntimePod{
			Name:         pod.Name,
			Uid:          pod.Uid,
			Phase:        pod.Phase,
			Ready:        pod.Ready,
			RestartCount: pod.RestartCount,
			Container:    pod.Container,
			ReleaseId:    pod.ReleaseId,
			StartedAt:    pod.StartedAt,
		})
	}
	return pods
}

func workerRuntimeLogError(code string) error {
	switch code {
	case "INVALID_ARGUMENT":
		return connect.NewError(connect.CodeInvalidArgument, errors.New("日志查询参数无效"))
	case "FORBIDDEN":
		return connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝访问目标 Pod 日志"))
	case "NOT_FOUND":
		return connect.NewError(connect.CodeNotFound, errors.New("未找到匹配的目标 Pod 或容器日志"))
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 暂不可用，无法读取运行日志"))
	}
}

func (h *DeploymentHandler) ListRuntimePods(ctx context.Context, r *connect.Request[platformv1.ListRuntimePodsRequest]) (*connect.Response[platformv1.ListRuntimePodsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	target, err := h.Service.ResolveRuntimePodTarget(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if target.NotDeployed || target.ClusterID == "" {
		return connect.NewResponse(&platformv1.ListRuntimePodsResponse{}), nil
	}
	if h.RuntimeLogs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 网关未启用"))
	}
	// Reuse the existing worker runtime-log call with tailLines=1 so listing
	// pods requires no breaking worker.proto change and discards log bytes.
	wireReq := &platformv1.WorkerRuntimeLogRequest{
		Namespace:      target.Namespace,
		DeploymentName: target.WorkloadName,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
		TailLines:      1,
	}
	resp, err := h.RuntimeLogs.ReadRuntimeLogs(ctx, target.ClusterID, wireReq)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空日志响应"))
	}
	if resp.ErrorCode == "" || (resp.ErrorCode == "NOT_FOUND" && len(resp.Pods) > 0) {
		return connect.NewResponse(&platformv1.ListRuntimePodsResponse{
			Pods: runtimePodsFromWorker(resp.Pods),
		}), nil
	}
	return nil, workerRuntimeLogError(resp.ErrorCode)
}

func (h *DeploymentHandler) GetRuntimeLogs(ctx context.Context, r *connect.Request[platformv1.GetRuntimeLogsRequest]) (*connect.Response[platformv1.GetRuntimeLogsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	target, err := h.Service.ResolveRuntimeLogTarget(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if r.Msg.TailLines < 0 || r.Msg.SinceSeconds < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tail_lines 与 since_seconds 不能为负数"))
	}
	if r.Msg.SinceTime != "" {
		if _, err := time.Parse(time.RFC3339Nano, r.Msg.SinceTime); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("since_time 必须为 RFC3339 时间"))
		}
	}
	if target.NotDeployed || target.ClusterID == "" {
		return connect.NewResponse(&platformv1.GetRuntimeLogsResponse{}), nil
	}
	if h.RuntimeLogs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 网关未启用"))
	}
	wireReq := &platformv1.WorkerRuntimeLogRequest{
		Namespace:      target.Namespace,
		DeploymentName: target.WorkloadName,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
		PodName:        r.Msg.PodName,
		Container:      r.Msg.Container,
		TailLines:      r.Msg.TailLines,
		SinceSeconds:   r.Msg.SinceSeconds,
		SinceTime:      r.Msg.SinceTime,
		Previous:       r.Msg.Previous,
		Timestamps:     true,
	}
	resp, err := h.RuntimeLogs.ReadRuntimeLogs(ctx, target.ClusterID, wireReq)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空日志响应"))
	}
	if resp.ErrorCode != "" {
		return nil, workerRuntimeLogError(resp.ErrorCode)
	}
	return connect.NewResponse(&platformv1.GetRuntimeLogsResponse{
		Content:   resp.Content,
		Truncated: resp.Truncated,
		PodName:   resp.PodName,
		PodUid:    resp.PodUid,
		Container: resp.Container,
		ReleaseId: resp.ReleaseId,
		Pods:      runtimePodsFromWorker(resp.Pods),
	}), nil
}

func (h *DeploymentHandler) GetRuntimeMetrics(ctx context.Context, r *connect.Request[platformv1.GetRuntimeMetricsRequest]) (*connect.Response[platformv1.GetRuntimeMetricsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	since, err := runtimeObservationTime(r.Msg.Since)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	until, err := runtimeObservationTime(r.Msg.Until)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	v, err := h.Service.ListRuntimeMetricsForSlot(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName, since, until)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	response := &platformv1.GetRuntimeMetricsResponse{}
	for _, item := range v {
		// Metric samples are keyed by (pod, collected_at); no stable row id.
		response.Samples = append(response.Samples, &platformv1.RuntimeMetricSample{
			WorkspaceId:           item.WorkspaceID,
			ApplicationId:         item.ApplicationID,
			ReleaseId:             item.ReleaseID,
			Generation:            item.Generation,
			PodUid:                item.PodUID,
			CpuNanoCores:          item.CPUNanoCores,
			CpuWindowMillis:       item.CPUWindowMillis,
			MemoryWorkingSetBytes: item.MemoryWorkingSetBytes,
			NetworkRxBytesPerSec:  item.NetworkRxBytesPerSec,
			NetworkTxBytesPerSec:  item.NetworkTxBytesPerSec,
			DiskReadBytesPerSec:   item.DiskReadBytesPerSec,
			DiskWriteBytesPerSec:  item.DiskWriteBytesPerSec,
			CollectedAt:           timestamp(item.CollectedAt),
		})
	}
	return connect.NewResponse(response), nil
}

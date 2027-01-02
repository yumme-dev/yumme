package transport

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"go.uber.org/zap"
)

// RuntimeLogReader fetches on-demand pod logs, pod listings, Kubernetes pod
// events, and single-pod restarts over a cluster's active worker stream.
type RuntimeLogReader interface {
	ReadRuntimeLogs(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error)
	ListRuntimePods(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error)
	ListRuntimePodEvents(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error)
	RestartRuntimePod(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error)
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
		Operation: &platformv1.DeploymentOperation{Id: o.ID, WorkspaceId: o.WorkspaceID, ApplicationId: o.ApplicationID, EnvironmentId: o.EnvironmentID, EnvironmentSlug: o.EnvironmentSlug, DeploymentName: o.DeploymentName, ReleaseId: o.ReleaseID, Generation: o.Generation, Action: o.Action, State: o.State, Active: o.Active, ActorId: o.ActorID, ErrorCode: o.ErrorCode, RecoveryOf: o.RecoveryOf, HookState: o.HookState, HookJobUid: o.HookJobUID, HookJobName: o.HookJobName, CreatedAt: timestamp(o.CreatedAt), FinishedAt: optionalTimestamp(o.FinishedAt)},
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

func runtimePodsFromWorker(items []*platformv1.RuntimePodInfo, target deployment.RuntimeLogTarget) []*platformv1.RuntimePod {
	pods := make([]*platformv1.RuntimePod, 0, len(items))
	for _, pod := range items {
		if pod == nil {
			continue
		}
		// A pod runs the current release when its image matches the desired
		// release; fall back to the serving release while a rollout is pending.
		var current bool
		switch {
		case target.DesiredReleaseID != "":
			current = pod.ReleaseId == target.DesiredReleaseID
		case target.ServingReleaseID != "":
			current = pod.ReleaseId == target.ServingReleaseID
		}
		pods = append(pods, &platformv1.RuntimePod{
			Name:                    pod.Name,
			Uid:                     pod.Uid,
			Phase:                   pod.Phase,
			Ready:                   pod.Ready,
			RestartCount:            pod.RestartCount,
			Container:               pod.Container,
			ReleaseId:               pod.ReleaseId,
			StartedAt:               pod.StartedAt,
			NodeName:                pod.NodeName,
			Zone:                    pod.Zone,
			PodIp:                   pod.PodIp,
			HostIp:                  pod.HostIp,
			Image:                   pod.Image,
			ImageId:                 pod.ImageId,
			Deleting:                pod.Deleting,
			ServingTraffic:          pod.ServingTraffic,
			Generation:              pod.Generation,
			StatusReason:            pod.StatusReason,
			StatusMessage:           pod.StatusMessage,
			LastTerminationReason:   pod.LastTerminationReason,
			LastTerminationExitCode: pod.LastTerminationExitCode,
			LastTerminatedAt:        pod.LastTerminatedAt,
			CreatedAt:               pod.CreatedAt,
			CpuRequestMilli:         pod.CpuRequestMilli,
			CpuLimitMilli:           pod.CpuLimitMilli,
			MemoryRequestMib:        pod.MemoryRequestMib,
			MemoryLimitMib:          pod.MemoryLimitMib,
			// Usage pointers stay nil when unsampled: never fabricate zeros.
			CpuUsageMilli:         pod.CpuUsageMilli,
			MemoryWorkingSetBytes: pod.MemoryWorkingSetBytes,
			MetricsCollectedAt:    pod.MetricsCollectedAt,
			Conditions:            runtimePodConditionsFromWorker(pod.Conditions),
			Containers:            runtimePodContainersFromWorker(pod.Containers),
			IsCurrentRelease:      current,
		})
	}
	return pods
}

func runtimePodConditionsFromWorker(items []*platformv1.RuntimePodCondition) []*platformv1.RuntimePodCondition {
	conditions := make([]*platformv1.RuntimePodCondition, 0, len(items))
	for _, c := range items {
		if c == nil {
			continue
		}
		conditions = append(conditions, &platformv1.RuntimePodCondition{Type: c.Type, Status: c.Status, Reason: c.Reason, Message: c.Message, LastTransitionTime: c.LastTransitionTime})
	}
	return conditions
}

func runtimePodContainersFromWorker(items []*platformv1.RuntimePodContainer) []*platformv1.RuntimePodContainer {
	containers := make([]*platformv1.RuntimePodContainer, 0, len(items))
	for _, c := range items {
		if c == nil {
			continue
		}
		containers = append(containers, &platformv1.RuntimePodContainer{Name: c.Name, Init: c.Init, Ready: c.Ready, RestartCount: c.RestartCount, Image: c.Image, ImageId: c.ImageId, State: c.State, StateReason: c.StateReason, StateMessage: c.StateMessage, LastTerminationReason: c.LastTerminationReason, LastTerminationExitCode: c.LastTerminationExitCode, LastTerminatedAt: c.LastTerminatedAt})
	}
	return containers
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

// workerRuntimePodError maps worker pod-observation error codes (pod list
// and pod events) onto Connect codes for public callers.
func workerRuntimePodError(code string) error {
	switch code {
	case "INVALID_ARGUMENT":
		return connect.NewError(connect.CodeInvalidArgument, errors.New("worker 拒绝了无效的实例观察参数"))
	case "FORBIDDEN":
		return connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝访问目标 Pod 观察数据"))
	case "NOT_FOUND":
		return connect.NewError(connect.CodeNotFound, errors.New("未找到匹配的目标 Pod"))
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 暂不可用，无法读取实例观察数据"))
	}
}

// workerRuntimePodRestartError maps worker restart error codes onto Connect
// codes; CONFLICT means the UID precondition failed (pod already replaced).
func workerRuntimePodRestartError(code string) error {
	switch code {
	case "INVALID_ARGUMENT":
		return connect.NewError(connect.CodeInvalidArgument, errors.New("worker 拒绝了无效的重启参数"))
	case "FORBIDDEN":
		return connect.NewError(connect.CodePermissionDenied, errors.New("worker 拒绝重启目标 Pod"))
	case "NOT_FOUND":
		return connect.NewError(connect.CodeNotFound, errors.New("未找到匹配的目标 Pod"))
	case "CONFLICT":
		return connect.NewError(connect.CodeAborted, errors.New("目标 Pod 已重建或不再匹配，请刷新实例列表后重试"))
	default:
		return connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 暂不可用，无法重启实例"))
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
	resp, err := h.RuntimeLogs.ListRuntimePods(ctx, target.ClusterID, &platformv1.WorkerRuntimePodsRequest{
		Namespace:      target.Namespace,
		DeploymentName: target.WorkloadName,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空实例响应"))
	}
	// Discovered pods win over a NOT_FOUND race: the worker may observe pods
	// while the workload object is momentarily absent.
	if resp.ErrorCode == "" || (resp.ErrorCode == "NOT_FOUND" && len(resp.Pods) > 0) {
		// namespace travels only on the internal worker channel and never
		// appears in any public response field.
		return connect.NewResponse(&platformv1.ListRuntimePodsResponse{
			Pods:             runtimePodsFromWorker(resp.Pods, target),
			ClusterId:        target.ClusterID,
			ClusterName:      target.ClusterName,
			WorkloadName:     target.WorkloadName,
			ServingReleaseId: target.ServingReleaseID,
			DesiredReleaseId: target.DesiredReleaseID,
		}), nil
	}
	return nil, workerRuntimePodError(resp.ErrorCode)
}

func (h *DeploymentHandler) ListRuntimePodEvents(ctx context.Context, r *connect.Request[platformv1.ListRuntimePodEventsRequest]) (*connect.Response[platformv1.ListRuntimePodEventsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	target, err := h.Service.ResolveRuntimePodTarget(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if !workerprotocol.ValidKubeObjectName(r.Msg.PodName) || r.Msg.Limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pod 名称或 limit 参数无效"))
	}
	if target.NotDeployed || target.ClusterID == "" {
		return connect.NewResponse(&platformv1.ListRuntimePodEventsResponse{}), nil
	}
	if h.RuntimeLogs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 网关未启用"))
	}
	resp, err := h.RuntimeLogs.ListRuntimePodEvents(ctx, target.ClusterID, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace:      target.Namespace,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
		PodName:        r.Msg.PodName,
		Limit:          r.Msg.Limit,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空事件响应"))
	}
	if resp.ErrorCode != "" {
		return nil, workerRuntimePodError(resp.ErrorCode)
	}
	events := make([]*platformv1.RuntimePodEvent, 0, len(resp.Events))
	for _, ev := range resp.Events {
		if ev == nil {
			continue
		}
		events = append(events, &platformv1.RuntimePodEvent{Type: ev.Type, Reason: ev.Reason, Message: ev.Message, Count: ev.Count, FirstTimestamp: ev.FirstTimestamp, LastTimestamp: ev.LastTimestamp, SourceComponent: ev.SourceComponent, InvolvedFieldPath: ev.InvolvedFieldPath})
	}
	return connect.NewResponse(&platformv1.ListRuntimePodEventsResponse{PodName: resp.PodName, PodUid: resp.PodUid, Events: events, Truncated: resp.Truncated}), nil
}

func (h *DeploymentHandler) RestartRuntimePod(ctx context.Context, r *connect.Request[platformv1.RestartRuntimePodRequest]) (*connect.Response[platformv1.RestartRuntimePodResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	target, err := h.Service.ResolveRuntimePodRestartTarget(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if !workerprotocol.ValidKubeObjectName(r.Msg.PodName) || len(r.Msg.PodUid) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pod 名称或 pod_uid 参数无效"))
	}
	if target.NotDeployed || target.ClusterID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("应用尚未部署，无运行中的实例"))
	}
	if h.RuntimeLogs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 网关未启用"))
	}
	resp, err := h.RuntimeLogs.RestartRuntimePod(ctx, target.ClusterID, &platformv1.WorkerRuntimePodRestartRequest{
		Namespace:      target.Namespace,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
		PodName:        r.Msg.PodName,
		PodUid:         r.Msg.PodUid,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空重启响应"))
	}
	if resp.ErrorCode != "" {
		return nil, workerRuntimePodRestartError(resp.ErrorCode)
	}
	// Audit after the worker accepted the restart so the trail reflects facts;
	// an audit failure must not hide the accepted operation from the caller's
	// error path, but it is still surfaced as a request failure.
	if err := h.Service.RecordRuntimePodRestartAudit(ctx, p, target, resp.PodName, resp.PodUid); err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RestartRuntimePodResponse{PodName: resp.PodName, PodUid: resp.PodUid}), nil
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
		Pods:      runtimePodsFromWorker(resp.Pods, target),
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
	v, err := h.Service.ListRuntimeMetricsForPod(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName, r.Msg.PodUid, since, until)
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

func (h *DeploymentHandler) TriggerCronJob(ctx context.Context, r *connect.Request[platformv1.TriggerCronJobRequest]) (*connect.Response[platformv1.TriggerCronJobResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	op, err := h.Service.TriggerCronJob(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.EnvironmentId, r.Msg.DeploymentName, r.Msg.IdempotencyKey)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.TriggerCronJobResponse{
		Operation: &platformv1.DeploymentOperation{
			Id:              op.ID,
			WorkspaceId:     op.WorkspaceID,
			ApplicationId:   op.ApplicationID,
			EnvironmentId:   op.EnvironmentID,
			EnvironmentSlug: op.EnvironmentSlug,
			DeploymentName:  op.DeploymentName,
			ReleaseId:       op.ReleaseID,
			Generation:      op.Generation,
			Action:          op.Action,
			State:           op.State,
			Active:          op.Active,
			ActorId:         op.ActorID,
			ErrorCode:       op.ErrorCode,
			RecoveryOf:      op.RecoveryOf,
			CreatedAt:       timestamp(op.CreatedAt),
			FinishedAt:      optionalTimestamp(op.FinishedAt),
			HookState:       op.HookState,
			HookJobUid:      op.HookJobUID,
			HookJobName:     op.HookJobName,
		},
	}), nil
}

func (h *DeploymentHandler) GetDeploymentHookLogs(ctx context.Context, r *connect.Request[platformv1.GetDeploymentHookLogsRequest]) (*connect.Response[platformv1.GetDeploymentHookLogsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if r.Msg.TailLines < 0 || r.Msg.SinceSeconds < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tail_lines 与 since_seconds 不能为负数"))
	}
	target, err := h.Service.ResolveDeploymentHookLogTarget(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, r.Msg.OperationId)
	if err != nil {
		return nil, deploymentError(h.Log, err)
	}
	if target.HookState == "" && target.HookJobUID == "" {
		return connect.NewResponse(&platformv1.GetDeploymentHookLogsResponse{
			Available:         false,
			UnavailableReason: "该发布操作未配置或尚未执行 Pre-deploy Hook。",
		}), nil
	}
	if target.ClusterID == "" {
		return connect.NewResponse(&platformv1.GetDeploymentHookLogsResponse{
			JobName:           target.HookJobName,
			JobUid:            target.HookJobUID,
			Available:         false,
			UnavailableReason: "目标集群尚未就绪，暂时无法读取 Hook 日志。",
		}), nil
	}
	if h.RuntimeLogs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 网关未启用"))
	}
	resp, err := h.RuntimeLogs.ReadRuntimeLogs(ctx, target.ClusterID, &platformv1.WorkerRuntimeLogRequest{
		Namespace:      target.Namespace,
		WorkspaceId:    target.WorkspaceID,
		ApplicationId:  target.ApplicationID,
		DeploymentSlot: target.DeploymentName,
		HookJobName:    target.HookJobName,
		HookJobUid:     target.HookJobUID,
		OperationId:    target.OperationID,
		Container:      "app",
		TailLines:      r.Msg.TailLines,
		SinceSeconds:   r.Msg.SinceSeconds,
		Timestamps:     true,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if resp == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群 worker 返回空日志响应"))
	}
	if resp.ErrorCode == "NOT_FOUND" {
		return connect.NewResponse(&platformv1.GetDeploymentHookLogsResponse{
			JobName:           target.HookJobName,
			JobUid:            target.HookJobUID,
			Available:         false,
			UnavailableReason: "Hook Job 或对应 Pod 尚未创建或已被清理，暂无可读取日志。",
		}), nil
	}
	if resp.ErrorCode != "" {
		return nil, workerRuntimeLogError(resp.ErrorCode)
	}
	expectedOpID, parseErr := strconv.ParseInt(target.OperationID, 10, 64)
	if parseErr != nil || expectedOpID <= 0 || target.HookJobUID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("节点 worker 版本不支持经校验的 Hook 日志隔离查询或返回归属不匹配"))
	}
	if resp.GetVerifiedOperationId() != expectedOpID || resp.GetVerifiedHookJobUid() != target.HookJobUID {
		// Fail closed: never expose response content when the worker lacks or
		// disagrees on the verified pre-deploy hook ownership proof.
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("节点 worker 版本不支持经校验的 Hook 日志隔离查询或返回归属不匹配"))
	}
	return connect.NewResponse(&platformv1.GetDeploymentHookLogsResponse{
		Content:   resp.Content,
		Truncated: resp.Truncated,
		JobName:   target.HookJobName,
		JobUid:    target.HookJobUID,
		PodName:   resp.PodName,
		PodUid:    resp.PodUid,
		Container: resp.Container,
		Available: true,
	}), nil
}

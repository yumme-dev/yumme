package mcp

import (
	"context"
	"strconv"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

type expectedInput struct {
	Generation       int64  `json:"generation"`
	ServingReleaseID string `json:"servingReleaseId" jsonschema:"首次发布时显式传空字符串"`
	ConfigRevision   int64  `json:"configRevision"`
}

func (e expectedInput) valid() bool {
	return e.Generation >= 0 && e.ConfigRevision >= 0 && (e.ServingReleaseID == "" || validID(e.ServingReleaseID))
}

func (e expectedInput) domain() deployment.Expected {
	return deployment.Expected{Generation: e.Generation, ServingReleaseID: e.ServingReleaseID, ConfigRevision: e.ConfigRevision}
}

// validateArtifactOrImage enforces the artifact/image mutual exclusion shared
// by deployment preview and create: a new release needs exactly one of a
// verified artifact ID or a direct image reference.
func validateArtifactOrImage(artifactID, imageRef, registryID string) bool {
	if imageRef == "" {
		return validID(artifactID) && registryID == ""
	}
	return artifactID == "" && (registryID == "" || validID(registryID))
}

type runtimeStatusInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
}

type deployPreviewInput struct {
	appTarget
	EnvironmentID          string        `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName         string        `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	ArtifactID             string        `json:"artifactId,omitempty" jsonschema:"新发布时传入已验证产物 ID；回滚预检可省略"`
	ImageRef               string        `json:"imageRef,omitempty" jsonschema:"直发镜像引用（如 nginx:1.27、ghcr.io/org/app:v1）；与 artifactId 互斥"`
	RegistryID             string        `json:"registryId,omitempty" jsonschema:"可选托管仓库凭据 ID，仅 imageRef 有效"`
	RuntimeConfigRevision  int64         `json:"runtimeConfigRevision,omitempty" jsonschema:"新发布时传入要发布的运行配置版本"`
	TargetReleaseID        string        `json:"targetReleaseId,omitempty" jsonschema:"回滚预检时传入目标历史 release ID"`
	ExpectedPolicyRevision int64         `json:"expectedPolicyRevision"`
	Expected               expectedInput `json:"expected"`
}

type deployInput struct {
	appTarget
	EnvironmentID          string        `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName         string        `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	ArtifactID             string        `json:"artifactId"`
	ImageRef               string        `json:"imageRef,omitempty" jsonschema:"直发镜像引用；与 artifactId 互斥"`
	RegistryID             string        `json:"registryId,omitempty" jsonschema:"可选托管仓库凭据 ID，仅 imageRef 有效"`
	RuntimeConfigRevision  int64         `json:"runtimeConfigRevision"`
	ExpectedPolicyRevision int64         `json:"expectedPolicyRevision"`
	Expected               expectedInput `json:"expected"`
	IdempotencyKey         string        `json:"idempotencyKey"`
}

type promoteInput struct {
	appTarget
	SourceEnvironmentID    string         `json:"sourceEnvironmentId" jsonschema:"源部署环境 ID 或标识（slug）"`
	TargetEnvironmentID    string         `json:"targetEnvironmentId" jsonschema:"目标部署环境 ID 或标识（slug）"`
	SourceDeploymentName   string         `json:"sourceDeploymentName,omitempty" jsonschema:"可选源部署标识（slug）；留空使用源环境的默认部署"`
	TargetDeploymentName   string         `json:"targetDeploymentName,omitempty" jsonschema:"可选目标部署标识（slug）；留空与源部署一致"`
	SourceReleaseID        string         `json:"sourceReleaseId,omitempty" jsonschema:"可选源发布 ID；留空表示提升源槽位当前运行中的 release"`
	RuntimeConfigRevision  int64          `json:"runtimeConfigRevision,omitempty" jsonschema:"可选目标环境运行配置版本；0 或省略表示使用目标环境最新已确认配置"`
	ExpectedPolicyRevision int64          `json:"expectedPolicyRevision,omitempty" jsonschema:"可选目标环境策略版本；0 或省略表示不校验版本"`
	Expected               *expectedInput `json:"expected,omitempty" jsonschema:"可选目标环境预期运行状态；首次提升到空目标槽位可省略"`
	IdempotencyKey         string         `json:"idempotencyKey" jsonschema:"幂等键，相同键只能重试相同请求"`
}

type deploymentGetInput struct {
	appTarget
	OperationID string `json:"operationId" jsonschema:"发布操作 ID"`
}

type deploymentListInput struct {
	appTarget
	pageInput
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
}

type rollbackInput struct {
	appTarget
	EnvironmentID          string        `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName         string        `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	TargetReleaseID        string        `json:"targetReleaseId"`
	ExpectedPolicyRevision int64         `json:"expectedPolicyRevision"`
	Expected               expectedInput `json:"expected"`
	IdempotencyKey         string        `json:"idempotencyKey"`
}

type changeInput struct {
	appTarget
	EnvironmentID  string        `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string        `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	Expected       expectedInput `json:"expected"`
	IdempotencyKey string        `json:"idempotencyKey"`
}

type runtimeLogsInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	PodName        string `json:"podName,omitempty" jsonschema:"可选 Pod 名称；留空自动选择首个可用 Pod"`
	Container      string `json:"container,omitempty" jsonschema:"可选容器名称"`
	TailLines      int32  `json:"tailLines,omitempty" jsonschema:"返回尾部行数（默认 200，最大 2000）"`
	SinceSeconds   int64  `json:"sinceSeconds,omitempty" jsonschema:"可选相对起始秒数（与 sinceTime 互斥）"`
	SinceTime      string `json:"sinceTime,omitempty" jsonschema:"可选 RFC3339 起始时间（与 sinceSeconds 互斥）"`
	Previous       bool   `json:"previous,omitempty" jsonschema:"是否读取上次重启容器的日志"`
}

type runtimePodConditionView struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

type runtimePodContainerView struct {
	Name                    string `json:"name"`
	Init                    bool   `json:"init"`
	Ready                   bool   `json:"ready"`
	RestartCount            int32  `json:"restartCount"`
	Image                   string `json:"image,omitempty"`
	ImageID                 string `json:"imageId,omitempty"`
	State                   string `json:"state,omitempty"`
	StateReason             string `json:"stateReason,omitempty"`
	StateMessage            string `json:"stateMessage,omitempty"`
	LastTerminationReason   string `json:"lastTerminationReason,omitempty"`
	LastTerminationExitCode int32  `json:"lastTerminationExitCode"`
	LastTerminatedAt        string `json:"lastTerminatedAt,omitempty"`
}

// runtimePodView is the public pod projection; namespace stays on the internal worker channel only.
type runtimePodView struct {
	Name                    string `json:"name"`
	UID                     string `json:"uid,omitempty"`
	Phase                   string `json:"phase,omitempty"`
	Ready                   bool   `json:"ready"`
	RestartCount            int32  `json:"restartCount"`
	Container               string `json:"container,omitempty"`
	ReleaseID               string `json:"releaseId,omitempty"`
	StartedAt               string `json:"startedAt,omitempty"`
	NodeName                string `json:"nodeName,omitempty"`
	Zone                    string `json:"zone,omitempty"`
	PodIP                   string `json:"podIp,omitempty"`
	HostIP                  string `json:"hostIp,omitempty"`
	Image                   string `json:"image,omitempty"`
	ImageID                 string `json:"imageId,omitempty"`
	Deleting                bool   `json:"deleting"`
	ServingTraffic          bool   `json:"servingTraffic"`
	Generation              string `json:"generation,omitempty"`
	StatusReason            string `json:"statusReason,omitempty"`
	StatusMessage           string `json:"statusMessage,omitempty"`
	LastTerminationReason   string `json:"lastTerminationReason,omitempty"`
	LastTerminationExitCode int32  `json:"lastTerminationExitCode"`
	LastTerminatedAt        string `json:"lastTerminatedAt,omitempty"`
	CreatedAt               string `json:"createdAt,omitempty"`
	CPURequestMilli         int64  `json:"cpuRequestMilli"`
	CPULimitMilli           int64  `json:"cpuLimitMilli"`
	MemoryRequestMib        int64  `json:"memoryRequestMib"`
	MemoryLimitMib          int64  `json:"memoryLimitMib"`
	// Usage pointers stay nil when unsampled; omitempty keeps them absent
	// instead of fabricating zeros.
	CPUUsageMilli         *int64                    `json:"cpuUsageMilli,omitempty"`
	MemoryWorkingSetBytes *int64                    `json:"memoryWorkingSetBytes,omitempty"`
	MetricsCollectedAt    string                    `json:"metricsCollectedAt,omitempty"`
	Conditions            []runtimePodConditionView `json:"conditions,omitempty"`
	Containers            []runtimePodContainerView `json:"containers,omitempty"`
	IsCurrentRelease      bool                      `json:"isCurrentRelease"`
}

type runtimePodsView struct {
	Pods             []runtimePodView `json:"pods"`
	ClusterID        string           `json:"clusterId,omitempty"`
	ClusterName      string           `json:"clusterName,omitempty"`
	WorkloadName     string           `json:"workloadName,omitempty"`
	ServingReleaseID string           `json:"servingReleaseId,omitempty"`
	DesiredReleaseID string           `json:"desiredReleaseId,omitempty"`
}

type runtimePodEventView struct {
	Type              string `json:"type"`
	Reason            string `json:"reason,omitempty"`
	Message           string `json:"message,omitempty"`
	Count             int32  `json:"count"`
	FirstTimestamp    string `json:"firstTimestamp,omitempty"`
	LastTimestamp     string `json:"lastTimestamp,omitempty"`
	SourceComponent   string `json:"sourceComponent,omitempty"`
	InvolvedFieldPath string `json:"involvedFieldPath,omitempty"`
}

type runtimePodEventsView struct {
	PodName   string                `json:"podName,omitempty"`
	PodUID    string                `json:"podUid,omitempty"`
	Events    []runtimePodEventView `json:"events"`
	Truncated bool                  `json:"truncated"`
}

type runtimePodsInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
}

type runtimePodEventsInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	PodName        string `json:"podName" jsonschema:"目标 Pod 名称"`
	Limit          int32  `json:"limit,omitempty" jsonschema:"可选事件条数上限"`
}

type runtimePodRestartInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	PodName        string `json:"podName" jsonschema:"目标 Pod 名称"`
	PodUID         string `json:"podUid,omitempty" jsonschema:"可选 Pod UID；提供时 worker 校验未变化才执行删除"`
}

type runtimeLogsView struct {
	Content   string           `json:"content"`
	Truncated bool             `json:"truncated"`
	PodName   string           `json:"podName,omitempty"`
	PodUID    string           `json:"podUid,omitempty"`
	Container string           `json:"container,omitempty"`
	ReleaseID string           `json:"releaseId,omitempty"`
	Pods      []runtimePodView `json:"pods"`
}

type runtimeMetricsInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	Since          string `json:"since,omitempty" jsonschema:"RFC3339 起始时间"`
	Until          string `json:"until,omitempty" jsonschema:"RFC3339 截止时间"`
	PodUID         string `json:"podUid,omitempty" jsonschema:"可选 Pod UID；留空返回整个部署槽位的采样"`
}

type releaseView struct {
	ID                 string    `json:"id"`
	WorkspaceID        string    `json:"workspaceId"`
	ApplicationID      string    `json:"applicationId"`
	EnvironmentID      string    `json:"environmentId,omitempty"`
	EnvironmentSlug    string    `json:"environmentSlug,omitempty"`
	ArtifactID         string    `json:"artifactId"`
	ArtifactDigest     string    `json:"artifactDigest"`
	ArtifactRepository string    `json:"artifactRepository"`
	ImageRef           string    `json:"imageRef,omitempty"`
	Platform           string    `json:"platform"`
	ConfigRevision     int64     `json:"configRevision"`
	PreviousServingID  string    `json:"previousServingId"`
	RollbackOf         string    `json:"rollbackOf,omitempty"`
	Source             string    `json:"source,omitempty"`
	Domains            []string  `json:"domains"`
	CreatedAt          time.Time `json:"createdAt"`
}

type deploymentView struct {
	Release         releaseView `json:"release"`
	OperationID     string      `json:"operationId"`
	EnvironmentID   string      `json:"environmentId,omitempty"`
	EnvironmentSlug string      `json:"environmentSlug,omitempty"`
	Status          string      `json:"status"`
	Action          string      `json:"action"`
	Generation      int64       `json:"generation"`
	Active          bool        `json:"active"`
	Replayed        bool        `json:"replayed,omitempty"`
	ErrorCode       string      `json:"errorCode,omitempty"`
	HookState       string      `json:"hookState,omitempty"`
	HookJobUID      string      `json:"hookJobUid,omitempty"`
	HookJobName     string      `json:"hookJobName,omitempty"`
	CreatedAt       time.Time   `json:"createdAt"`
	FinishedAt      *time.Time  `json:"finishedAt,omitempty"`
}

func safeDeployment(v deployment.Result) deploymentView {
	return deploymentView{
		Release: releaseView{
			ID:                 v.Release.ID,
			WorkspaceID:        v.Release.WorkspaceID,
			ApplicationID:      v.Release.ApplicationID,
			EnvironmentID:      v.Release.EnvironmentID,
			EnvironmentSlug:    v.Release.EnvironmentSlug,
			ArtifactID:         v.Release.Artifact.ID,
			ArtifactDigest:     v.Release.Artifact.Digest,
			ArtifactRepository: v.Release.Artifact.Repository,
			ImageRef:           v.Release.Artifact.ImageRef,
			Platform:           v.Release.Artifact.Platform,
			ConfigRevision:     v.Release.RuntimeConfigRevision,
			PreviousServingID:  v.Release.PreviousServingID,
			RollbackOf:         v.Release.RollbackOf,
			Source:             v.Release.Source,
			Domains:            v.Release.Domains,
			CreatedAt:          v.Release.CreatedAt,
		},
		OperationID:     v.Operation.ID,
		EnvironmentID:   v.Operation.EnvironmentID,
		EnvironmentSlug: v.Operation.EnvironmentSlug,
		Status:          v.Operation.State,
		Action:          v.Operation.Action,
		Generation:      v.Operation.Generation,
		Active:          v.Operation.Active,
		Replayed:        v.Replayed,
		ErrorCode:       v.Operation.ErrorCode,
		HookState:       v.Operation.HookState,
		HookJobUID:      v.Operation.HookJobUID,
		HookJobName:     v.Operation.HookJobName,
		CreatedAt:       v.Operation.CreatedAt,
		FinishedAt:      v.Operation.FinishedAt,
	}
}

// runtimePodViews projects worker pod infos into the public MCP view with
// rich fields and the current-release marker computed against the resolved
// target; namespace never participates.
func runtimePodViews(items []*platformv1.RuntimePodInfo, target deployment.RuntimeLogTarget) []runtimePodView {
	pods := make([]runtimePodView, 0, len(items))
	for _, pod := range items {
		if pod == nil {
			continue
		}
		var current bool
		switch {
		case target.DesiredReleaseID != "":
			current = pod.ReleaseId == target.DesiredReleaseID
		case target.ServingReleaseID != "":
			current = pod.ReleaseId == target.ServingReleaseID
		}
		view := runtimePodView{
			Name: pod.Name, UID: pod.Uid, Phase: pod.Phase, Ready: pod.Ready, RestartCount: pod.RestartCount,
			Container: pod.Container, ReleaseID: pod.ReleaseId, StartedAt: pod.StartedAt,
			NodeName: pod.NodeName, Zone: pod.Zone, PodIP: pod.PodIp, HostIP: pod.HostIp,
			Image: pod.Image, ImageID: pod.ImageId, Deleting: pod.Deleting, ServingTraffic: pod.ServingTraffic,
			Generation: pod.Generation, StatusReason: pod.StatusReason, StatusMessage: pod.StatusMessage,
			LastTerminationReason: pod.LastTerminationReason, LastTerminationExitCode: pod.LastTerminationExitCode,
			LastTerminatedAt: pod.LastTerminatedAt, CreatedAt: pod.CreatedAt,
			CPURequestMilli: pod.CpuRequestMilli, CPULimitMilli: pod.CpuLimitMilli,
			MemoryRequestMib: pod.MemoryRequestMib, MemoryLimitMib: pod.MemoryLimitMib,
			CPUUsageMilli: pod.CpuUsageMilli, MemoryWorkingSetBytes: pod.MemoryWorkingSetBytes,
			MetricsCollectedAt: pod.MetricsCollectedAt,
			IsCurrentRelease:   current,
		}
		for _, c := range pod.Conditions {
			if c == nil {
				continue
			}
			view.Conditions = append(view.Conditions, runtimePodConditionView{Type: c.Type, Status: c.Status, Reason: c.Reason, Message: c.Message, LastTransitionTime: c.LastTransitionTime})
		}
		for _, c := range pod.Containers {
			if c == nil {
				continue
			}
			view.Containers = append(view.Containers, runtimePodContainerView{Name: c.Name, Init: c.Init, Ready: c.Ready, RestartCount: c.RestartCount, Image: c.Image, ImageID: c.ImageId, State: c.State, StateReason: c.StateReason, StateMessage: c.StateMessage, LastTerminationReason: c.LastTerminationReason, LastTerminationExitCode: c.LastTerminationExitCode, LastTerminatedAt: c.LastTerminatedAt})
		}
		pods = append(pods, view)
	}
	return pods
}

// workerPodObservationError maps worker pod-observation error codes onto
// MCP tool error codes; CONFLICT only applies to restarts and is mapped there.
func workerPodObservationError(code string) *sdk.CallToolResult {
	switch code {
	case "INVALID_ARGUMENT":
		return toolError("INVALID_ARGUMENT", "worker 拒绝了无效的实例观察参数")
	case "FORBIDDEN":
		return toolError("PERMISSION_DENIED", "worker 拒绝访问目标 Pod 观察数据")
	case "NOT_FOUND":
		return toolError("NOT_FOUND", "未找到匹配的目标 Pod")
	default:
		return toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取实例观察数据")
	}
}

type cronTriggerInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty"`
	DeploymentName string `json:"deploymentName,omitempty"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type deploymentHookLogsInput struct {
	appTarget
	OperationID  string `json:"operationId" jsonschema:"发布操作 ID"`
	TailLines    int32  `json:"tailLines,omitempty" jsonschema:"返回尾部行数（默认 200，最大 2000）"`
	SinceSeconds int64  `json:"sinceSeconds,omitempty" jsonschema:"可选相对起始秒数"`
}

type deploymentHookLogsView struct {
	Content           string `json:"content"`
	Truncated         bool   `json:"truncated,omitempty"`
	JobName           string `json:"jobName,omitempty"`
	JobUID            string `json:"jobUid,omitempty"`
	PodName           string `json:"podName,omitempty"`
	PodUID            string `json:"podUid,omitempty"`
	Container         string `json:"container,omitempty"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailableReason,omitempty"`
}

func registerDeploymentTools(server *sdk.Server, s scope) {
	typedTool(server, "deployment_hook_logs", "按操作 ID 读取指定发布 Pre-deploy Hook Job 的容器日志（只读，不落库；不接受任意 Job 名或 UID）。", annotations(true, false, true, false), func(ctx context.Context, in deploymentHookLogsInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.OperationID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或操作 ID 无效")
		}
		if in.TailLines < 0 || in.SinceSeconds < 0 {
			return nil, toolError("INVALID_ARGUMENT", "tailLines 与 sinceSeconds 不能为负数")
		}
		target, err := s.services.Deployments.ResolveDeploymentHookLogTarget(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.OperationID)
		if err != nil {
			return nil, failure(err)
		}
		if target.HookState == "" && target.HookJobUID == "" {
			return deploymentHookLogsView{
				Available:         false,
				UnavailableReason: "该发布操作未配置或尚未执行 Pre-deploy Hook。",
			}, nil
		}
		if target.ClusterID == "" {
			return deploymentHookLogsView{
				JobName:           target.HookJobName,
				JobUID:            target.HookJobUID,
				Available:         false,
				UnavailableReason: "目标集群尚未就绪，暂时无法读取 Hook 日志。",
			}, nil
		}
		if s.services.RuntimeLogs == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 网关未启用")
		}
		resp, err := s.services.RuntimeLogs.ReadRuntimeLogs(ctx, target.ClusterID, &platformv1.WorkerRuntimeLogRequest{
			Namespace:      target.Namespace,
			WorkspaceId:    target.WorkspaceID,
			ApplicationId:  target.ApplicationID,
			DeploymentSlot: target.DeploymentName,
			HookJobName:    target.HookJobName,
			HookJobUid:     target.HookJobUID,
			OperationId:    target.OperationID,
			Container:      "app",
			TailLines:      in.TailLines,
			SinceSeconds:   in.SinceSeconds,
			Timestamps:     true,
		})
		if err != nil || resp == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取 Hook 日志")
		}
		if resp.ErrorCode == "NOT_FOUND" {
			return deploymentHookLogsView{
				JobName:           target.HookJobName,
				JobUID:            target.HookJobUID,
				Available:         false,
				UnavailableReason: "Hook Job 或对应 Pod 尚未创建或已被清理，暂无可读取日志。",
			}, nil
		}
		if resp.ErrorCode != "" {
			switch resp.ErrorCode {
			case "INVALID_ARGUMENT":
				return nil, toolError("INVALID_ARGUMENT", "日志查询参数无效")
			case "FORBIDDEN":
				return nil, toolError("PERMISSION_DENIED", "worker 拒绝访问目标 Hook Pod 日志")
			default:
				return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取 Hook 日志")
			}
		}
		expectedOpID, parseErr := strconv.ParseInt(target.OperationID, 10, 64)
		if parseErr != nil || expectedOpID <= 0 || target.HookJobUID == "" ||
			resp.GetVerifiedOperationId() != expectedOpID || resp.GetVerifiedHookJobUid() != target.HookJobUID {
			return nil, toolError("FAILED_PRECONDITION", "节点 worker 版本不支持经校验的 Hook 日志隔离查询或返回归属不匹配")
		}
		return deploymentHookLogsView{
			Content:   string(resp.Content),
			Truncated: resp.Truncated,
			JobName:   target.HookJobName,
			JobUID:    target.HookJobUID,
			PodName:   resp.PodName,
			PodUID:    resp.PodUid,
			Container: resp.Container,
			Available: true,
		}, nil
	})
	if s.services.Deployments != nil {
		typedTool(server, "deployment_cron_trigger", "Trigger a CronJob.", annotations(false, false, true, true), func(ctx context.Context, in cronTriggerInput) (any, *sdk.CallToolResult) {
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validKey(in.IdempotencyKey) {
				return nil, toolError("INVALID_ARGUMENT", "Invalid application, environment or idempotency key")
			}
			out, err := s.services.Deployments.TriggerCronJob(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.IdempotencyKey)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
	}

	typedTool(server, "runtime_status", "读取应用当前期望状态、实际观察与正在服务的 release；缺测不会当作正常。", annotations(true, false, true, false), func(ctx context.Context, in runtimeStatusInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
		}
		v, err := s.services.Deployments.GetStatusForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "runtime_logs", "按需经集群 worker 读取运行中 Pod 的日志尾部，并同步返回当前 Pod 列表。", annotations(true, false, true, false), func(ctx context.Context, in runtimeLogsInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
		}
		if in.TailLines < 0 || in.SinceSeconds < 0 {
			return nil, toolError("INVALID_ARGUMENT", "tailLines 与 sinceSeconds 不能为负数")
		}
		if in.SinceTime != "" {
			if _, err := time.Parse(time.RFC3339Nano, in.SinceTime); err != nil {
				return nil, toolError("INVALID_ARGUMENT", "sinceTime 必须为 RFC3339 时间")
			}
		}
		target, err := s.services.Deployments.ResolveRuntimeLogTarget(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		if target.NotDeployed || target.ClusterID == "" {
			return runtimeLogsView{Content: "", Pods: []runtimePodView{}}, nil
		}
		if s.services.RuntimeLogs == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 网关未启用")
		}
		resp, err := s.services.RuntimeLogs.ReadRuntimeLogs(ctx, target.ClusterID, &platformv1.WorkerRuntimeLogRequest{
			Namespace:      target.Namespace,
			DeploymentName: target.WorkloadName,
			WorkspaceId:    target.WorkspaceID,
			ApplicationId:  target.ApplicationID,
			DeploymentSlot: target.DeploymentName,
			PodName:        in.PodName,
			Container:      in.Container,
			TailLines:      in.TailLines,
			SinceSeconds:   in.SinceSeconds,
			SinceTime:      in.SinceTime,
			Previous:       in.Previous,
			Timestamps:     true,
		})
		if err != nil || resp == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取运行日志")
		}
		switch resp.ErrorCode {
		case "":
			pods := make([]runtimePodView, 0, len(resp.Pods))
			for _, pod := range resp.Pods {
				if pod == nil {
					continue
				}
				pods = append(pods, runtimePodView{
					Name:         pod.Name,
					UID:          pod.Uid,
					Phase:        pod.Phase,
					Ready:        pod.Ready,
					RestartCount: pod.RestartCount,
					Container:    pod.Container,
					ReleaseID:    pod.ReleaseId,
					StartedAt:    pod.StartedAt,
				})
			}
			return runtimeLogsView{
				Content:   string(resp.Content),
				Truncated: resp.Truncated,
				PodName:   resp.PodName,
				PodUID:    resp.PodUid,
				Container: resp.Container,
				ReleaseID: resp.ReleaseId,
				Pods:      pods,
			}, nil
		case "INVALID_ARGUMENT":
			return nil, toolError("INVALID_ARGUMENT", "日志查询参数无效")
		case "FORBIDDEN":
			return nil, toolError("PERMISSION_DENIED", "worker 拒绝访问目标 Pod 日志")
		case "NOT_FOUND":
			return nil, toolError("NOT_FOUND", "未找到匹配的目标 Pod 或容器日志")
		default:
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取运行日志")
		}
	})
	typedTool(server, "runtime_metrics", "读取指定应用保留窗口内的 CPU、内存、网络 IO 与磁盘 IO 采样，支持 since/until 时间范围筛选；可选 podUid 只看单个实例。", annotations(true, false, true, false), func(ctx context.Context, in runtimeMetricsInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
		}
		since, ok := parseOptionalTime(in.Since)
		if !ok {
			return nil, toolError("INVALID_ARGUMENT", "since 必须为 RFC3339 时间")
		}
		until, ok := parseOptionalTime(in.Until)
		if !ok {
			return nil, toolError("INVALID_ARGUMENT", "until 必须为 RFC3339 时间")
		}
		v, err := s.services.Deployments.ListRuntimeMetricsForPod(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.PodUID, since, until)
		if err != nil {
			return nil, failure(err)
		}
		return struct {
			Samples []deployment.RuntimeMetricSample `json:"samples"`
		}{v}, nil
	})
	typedTool(server, "runtime_pods", "列出指定部署槽位的运行实例（Pod），含节点、IP、镜像、状态与当前版本标记；不暴露 Kubernetes namespace。", annotations(true, false, true, false), func(ctx context.Context, in runtimePodsInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
		}
		target, err := s.services.Deployments.ResolveRuntimePodTarget(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		if target.NotDeployed || target.ClusterID == "" {
			return runtimePodsView{Pods: []runtimePodView{}}, nil
		}
		if s.services.RuntimeLogs == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 网关未启用")
		}
		resp, err := s.services.RuntimeLogs.ListRuntimePods(ctx, target.ClusterID, &platformv1.WorkerRuntimePodsRequest{
			Namespace:      target.Namespace,
			DeploymentName: target.WorkloadName,
			WorkspaceId:    target.WorkspaceID,
			ApplicationId:  target.ApplicationID,
			DeploymentSlot: target.DeploymentName,
		})
		if err != nil || resp == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取实例观察数据")
		}
		// Discovered pods win over a NOT_FOUND race, mirroring the Connect transport.
		if resp.ErrorCode != "" && !(resp.ErrorCode == "NOT_FOUND" && len(resp.Pods) > 0) {
			return nil, workerPodObservationError(resp.ErrorCode)
		}
		return runtimePodsView{
			Pods:             runtimePodViews(resp.Pods, target),
			ClusterID:        target.ClusterID,
			ClusterName:      target.ClusterName,
			WorkloadName:     target.WorkloadName,
			ServingReleaseID: target.ServingReleaseID,
			DesiredReleaseID: target.DesiredReleaseID,
		}, nil
	})
	typedTool(server, "runtime_pod_events", "读取指定运行实例（Pod）的 Kubernetes 事件列表，用于诊断重启、调度与探针失败。", annotations(true, false, true, false), func(ctx context.Context, in runtimePodEventsInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !workerprotocol.ValidKubeObjectName(in.PodName) || in.Limit < 0 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、Pod 名称或 limit 无效")
		}
		target, err := s.services.Deployments.ResolveRuntimePodTarget(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		if target.NotDeployed || target.ClusterID == "" {
			return runtimePodEventsView{Events: []runtimePodEventView{}}, nil
		}
		if s.services.RuntimeLogs == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 网关未启用")
		}
		resp, err := s.services.RuntimeLogs.ListRuntimePodEvents(ctx, target.ClusterID, &platformv1.WorkerRuntimePodEventsRequest{
			Namespace:      target.Namespace,
			WorkspaceId:    target.WorkspaceID,
			ApplicationId:  target.ApplicationID,
			DeploymentSlot: target.DeploymentName,
			PodName:        in.PodName,
			Limit:          in.Limit,
		})
		if err != nil || resp == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法读取实例事件")
		}
		if resp.ErrorCode != "" {
			return nil, workerPodObservationError(resp.ErrorCode)
		}
		events := make([]runtimePodEventView, 0, len(resp.Events))
		for _, ev := range resp.Events {
			if ev == nil {
				continue
			}
			events = append(events, runtimePodEventView{Type: ev.Type, Reason: ev.Reason, Message: ev.Message, Count: ev.Count, FirstTimestamp: ev.FirstTimestamp, LastTimestamp: ev.LastTimestamp, SourceComponent: ev.SourceComponent, InvolvedFieldPath: ev.InvolvedFieldPath})
		}
		return runtimePodEventsView{PodName: resp.PodName, PodUID: resp.PodUid, Events: events, Truncated: resp.Truncated}, nil
	})
	typedTool(server, "runtime_pod_restart", "重启单个运行实例（Pod），经 UID 前置条件防止误删已重建的实例；需 deployment:write 权限并写入审计。", annotations(false, true, false, true), func(ctx context.Context, in runtimePodRestartInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !workerprotocol.ValidKubeObjectName(in.PodName) || len(in.PodUID) > 128 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、Pod 名称或 podUid 无效")
		}
		target, err := s.services.Deployments.ResolveRuntimePodRestartTarget(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		if target.NotDeployed || target.ClusterID == "" {
			return nil, toolError("FAILED_PRECONDITION", "应用尚未部署，无运行中的实例")
		}
		if s.services.RuntimeLogs == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 网关未启用")
		}
		resp, err := s.services.RuntimeLogs.RestartRuntimePod(ctx, target.ClusterID, &platformv1.WorkerRuntimePodRestartRequest{
			Namespace:      target.Namespace,
			WorkspaceId:    target.WorkspaceID,
			ApplicationId:  target.ApplicationID,
			DeploymentSlot: target.DeploymentName,
			PodName:        in.PodName,
			PodUid:         in.PodUID,
		})
		if err != nil || resp == nil {
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法重启实例")
		}
		switch resp.ErrorCode {
		case "":
		case "INVALID_ARGUMENT":
			return nil, toolError("INVALID_ARGUMENT", "worker 拒绝了无效的重启参数")
		case "FORBIDDEN":
			return nil, toolError("PERMISSION_DENIED", "worker 拒绝重启目标 Pod")
		case "NOT_FOUND":
			return nil, toolError("NOT_FOUND", "未找到匹配的目标 Pod")
		case "CONFLICT":
			return nil, toolError("CONFLICT", "目标 Pod 已重建或不再匹配，请刷新实例列表后重试")
		default:
			return nil, toolError("UNAVAILABLE", "集群 worker 暂不可用，无法重启实例")
		}
		if err := s.services.Deployments.RecordRuntimePodRestartAudit(ctx, s.caller(ctx), target, resp.PodName, resp.PodUid); err != nil {
			return nil, failure(err)
		}
		return struct {
			PodName string `json:"podName"`
			PodUID  string `json:"podUid,omitempty"`
		}{resp.PodName, resp.PodUid}, nil
	})
	typedTool(server, "deployment_preview", "预检发布或回滚的镜像产物、运行配置、域名与 TLS 状态，不创建发布。", annotations(true, false, true, false), func(ctx context.Context, in deployPreviewInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.ExpectedPolicyRevision < 1 || !in.Expected.valid() {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、策略版本或预期运行状态无效")
		}
		if in.TargetReleaseID == "" && (!validateArtifactOrImage(in.ArtifactID, in.ImageRef, in.RegistryID) || in.RuntimeConfigRevision < 1 || in.Expected.ConfigRevision != in.RuntimeConfigRevision) {
			return nil, toolError("INVALID_ARGUMENT", "产物或配置版本无效")
		}
		if in.TargetReleaseID != "" && !validID(in.TargetReleaseID) {
			return nil, toolError("INVALID_ARGUMENT", "目标发布 ID 无效")
		}
		v, err := s.services.Deployments.Preview(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, deployment.CreateInput{
			EnvironmentID:          in.EnvironmentID,
			DeploymentName:         in.DeploymentName,
			ArtifactID:             in.ArtifactID,
			ImageRef:               in.ImageRef,
			RegistryID:             in.RegistryID,
			RuntimeConfigRevision:  in.RuntimeConfigRevision,
			ExpectedPolicyRevision: in.ExpectedPolicyRevision,
			Expected:               in.Expected.domain(),
		}, in.TargetReleaseID)
		if err != nil {
			return nil, failure(err)
		}
		return map[string]any{
			"artifactDigest":        v.Artifact.Digest,
			"imageRef":              v.Artifact.ImageRef,
			"platform":              v.Artifact.Platform,
			"runtimeConfigRevision": v.RuntimeConfigRevision,
			"domains":               v.Domains,
			"tlsStatus":             v.TLSStatus,
		}, nil
	})
	typedTool(server, "deployment_create", "使用已验证产物和固定配置版本创建发布；返回操作状态而非提前宣告上线。", annotations(false, true, true, true), func(ctx context.Context, in deployInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.RuntimeConfigRevision < 1 || in.ExpectedPolicyRevision < 1 || !in.Expected.valid() || in.Expected.ConfigRevision != in.RuntimeConfigRevision || !validKey(in.IdempotencyKey) || !validateArtifactOrImage(in.ArtifactID, in.ImageRef, in.RegistryID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、产物、版本或幂等键无效")
		}
		v, err := s.services.Deployments.CreateDeployment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, deployment.CreateInput{
			EnvironmentID:          in.EnvironmentID,
			DeploymentName:         in.DeploymentName,
			ArtifactID:             in.ArtifactID,
			ImageRef:               in.ImageRef,
			RegistryID:             in.RegistryID,
			RuntimeConfigRevision:  in.RuntimeConfigRevision,
			ExpectedPolicyRevision: in.ExpectedPolicyRevision,
			Expected:               in.Expected.domain(),
			IdempotencyKey:         in.IdempotencyKey,
		})
		if err != nil {
			return nil, failure(err)
		}
		return safeDeployment(v), nil
	})
	typedTool(server, "deployment_promote", "免重建将源环境的不可变 release 一键提升到目标环境，沿用源镜像产物与目标环境运行配置。", annotations(false, true, true, true), func(ctx context.Context, in promoteInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.SourceEnvironmentID) || !validID(in.TargetEnvironmentID) || (in.SourceReleaseID != "" && !validID(in.SourceReleaseID)) || in.RuntimeConfigRevision < 0 || in.ExpectedPolicyRevision < 0 || !validKey(in.IdempotencyKey) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、源/目标环境、版本或幂等键无效")
		}
		var expected deployment.Expected
		if in.Expected != nil {
			if !in.Expected.valid() {
				return nil, toolError("INVALID_ARGUMENT", "预期运行状态无效")
			}
			expected = in.Expected.domain()
		}
		v, err := s.services.Deployments.PromoteDeployment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, deployment.PromoteInput{
			SourceEnvironmentID:    in.SourceEnvironmentID,
			TargetEnvironmentID:    in.TargetEnvironmentID,
			SourceDeploymentName:   in.SourceDeploymentName,
			TargetDeploymentName:   in.TargetDeploymentName,
			SourceReleaseID:        in.SourceReleaseID,
			RuntimeConfigRevision:  in.RuntimeConfigRevision,
			ExpectedPolicyRevision: in.ExpectedPolicyRevision,
			Expected:               expected,
			IdempotencyKey:         in.IdempotencyKey,
		})
		if err != nil {
			return nil, failure(err)
		}
		return safeDeployment(v), nil
	})
	typedTool(server, "deployment_get", "读取指定应用的发布操作及其不可变 release。", annotations(true, false, true, false), func(ctx context.Context, in deploymentGetInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.OperationID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或操作 ID 无效")
		}
		v, err := s.services.Deployments.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.OperationID)
		if err != nil {
			return nil, failure(err)
		}
		return safeDeployment(v), nil
	})
	typedTool(server, "deployment_list", "分页列出指定应用的发布操作和 release。", annotations(true, false, true, false), func(ctx context.Context, in deploymentListInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或分页参数无效")
		}
		v, err := s.services.Deployments.ListForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.Limit, in.Cursor)
		if err != nil {
			return nil, failure(err)
		}
		items := make([]deploymentView, 0, len(v.Items))
		for _, item := range v.Items {
			items = append(items, safeDeployment(item))
		}
		return struct {
			Items      []deploymentView `json:"items"`
			NextCursor string           `json:"nextCursor,omitempty"`
		}{items, v.NextCursor}, nil
	})
	typedTool(server, "deployment_rollback", "回滚到指定应用的历史成功 release；不会回退持久数据。", annotations(false, true, true, true), func(ctx context.Context, in rollbackInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validID(in.TargetReleaseID) || in.ExpectedPolicyRevision < 1 || !in.Expected.valid() || !validKey(in.IdempotencyKey) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、目标、版本或幂等键无效")
		}
		v, err := s.services.Deployments.Rollback(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, deployment.RollbackInput{
			EnvironmentID:          in.EnvironmentID,
			DeploymentName:         in.DeploymentName,
			TargetReleaseID:        in.TargetReleaseID,
			ExpectedPolicyRevision: in.ExpectedPolicyRevision,
			Expected:               in.Expected.domain(),
			IdempotencyKey:         in.IdempotencyKey,
		})
		if err != nil {
			return nil, failure(err)
		}
		return safeDeployment(v), nil
	})
	registerChange := func(name, description string, call func(context.Context, authorization.Principal, string, string, deployment.ChangeInput) (deployment.Result, error)) {
		typedTool(server, name, description, annotations(false, true, true, true), func(ctx context.Context, in changeInput) (any, *sdk.CallToolResult) {
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !in.Expected.valid() || !validKey(in.IdempotencyKey) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、预期版本或幂等键无效")
			}
			v, err := call(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, deployment.ChangeInput{
				EnvironmentID:  in.EnvironmentID,
				DeploymentName: in.DeploymentName,
				Expected:       in.Expected.domain(),
				IdempotencyKey: in.IdempotencyKey,
			})
			if err != nil {
				return nil, failure(err)
			}
			return safeDeployment(v), nil
		})
	}
	registerChange("runtime_start", "启动指定应用服务。", s.services.Deployments.Start)
	registerChange("runtime_stop", "停止指定应用服务；保留配置和持久数据。", s.services.Deployments.Stop)
	registerChange("runtime_restart", "重启指定应用当前服务版本。", s.services.Deployments.Restart)
}

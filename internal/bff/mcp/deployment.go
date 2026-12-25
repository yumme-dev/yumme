package mcp

import (
	"context"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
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
	pageInput
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	ReleaseID      string `json:"releaseId,omitempty" jsonschema:"按来源发布 ID 筛选"`
	PodUID         string `json:"podUid,omitempty" jsonschema:"按 Pod UID 筛选"`
	Container      string `json:"container,omitempty" jsonschema:"按容器名筛选"`
	Since          string `json:"since,omitempty" jsonschema:"RFC3339 起始时间"`
	Until          string `json:"until,omitempty" jsonschema:"RFC3339 截止时间"`
}

type runtimeMetricsInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	Since          string `json:"since,omitempty" jsonschema:"RFC3339 起始时间"`
	Until          string `json:"until,omitempty" jsonschema:"RFC3339 截止时间"`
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
		CreatedAt:       v.Operation.CreatedAt,
		FinishedAt:      v.Operation.FinishedAt,
	}
}

func registerDeploymentTools(server *sdk.Server, s scope) {
	typedTool(server, "runtime_status", "读取应用当前期望状态、实际观察与正在服务的 release；缺测不会当作正常。", annotations(true, false, true, false), func(ctx context.Context, in runtimeStatusInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
		}
		v, err := s.services.Deployments.GetStatusForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "runtime_logs", "按游标及可选筛选条件读取指定应用的运行日志，返回续读位置。", annotations(true, false, true, false), func(ctx context.Context, in runtimeLogsInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或分页参数无效")
		}
		since, ok := parseOptionalTime(in.Since)
		if !ok {
			return nil, toolError("INVALID_ARGUMENT", "since 必须为 RFC3339 时间")
		}
		until, ok := parseOptionalTime(in.Until)
		if !ok {
			return nil, toolError("INVALID_ARGUMENT", "until 必须为 RFC3339 时间")
		}
		v, err := s.services.Deployments.ListRuntimeLogsForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, deployment.RuntimeLogQuery{
			DeploymentName: in.DeploymentName,
			Limit:          in.Limit,
			Cursor:         in.Cursor,
			PodUID:         in.PodUID,
			Container:      in.Container,
			ReleaseID:      in.ReleaseID,
			Since:          since,
			Until:          until,
		})
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "runtime_metrics", "读取指定应用保留窗口内的 CPU 与内存采样，支持 since/until 时间范围筛选。", annotations(true, false, true, false), func(ctx context.Context, in runtimeMetricsInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		v, err := s.services.Deployments.ListRuntimeMetricsForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, since, until)
		if err != nil {
			return nil, failure(err)
		}
		return struct {
			Samples []deployment.RuntimeMetricSample `json:"samples"`
		}{v}, nil
	})
	typedTool(server, "deployment_preview", "预检发布或回滚的镜像产物、运行配置、域名与 TLS 状态，不创建发布。", annotations(true, false, true, false), func(ctx context.Context, in deployPreviewInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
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
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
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

package mcp

import (
	"context"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/build"
)

type buildConfigSaveInput struct {
	appTarget
	ExpectedRevision int64        `json:"expectedRevision" jsonschema:"当前构建配置版本号"`
	Config           build.Config `json:"config" jsonschema:"完整构建配置"`
}

type buildInput struct {
	appTarget
	SourceSnapshotID          string          `json:"sourceSnapshotId"`
	ConfigRevision            int64           `json:"configRevision"`
	ExpectedPolicyRevision    int64           `json:"expectedPolicyRevision"`
	Overrides                 build.Overrides `json:"overrides,omitempty"`
	IdempotencyKey            string          `json:"idempotencyKey,omitempty"`
	AutoDeploy                bool            `json:"autoDeploy,omitempty"`
	RuntimeConfigRevision     int64           `json:"runtimeConfigRevision,omitempty"`
	ExpectedServingRelease    string          `json:"expectedServingRelease,omitempty" jsonschema:"首次发布时传空字符串"`
	ExpectedRuntimeGeneration *int64          `json:"expectedRuntimeGeneration,omitempty" jsonschema:"可选，开启 autoDeploy 时绑定预期运行 generation"`
}

func (v buildInput) domain() build.CreateInput {
	return build.CreateInput{
		SourceSnapshotID:          v.SourceSnapshotID,
		ConfigRevision:            v.ConfigRevision,
		ExpectedPolicyRevision:    v.ExpectedPolicyRevision,
		Overrides:                 v.Overrides,
		IdempotencyKey:            v.IdempotencyKey,
		AutoDeploy:                v.AutoDeploy,
		RuntimeConfigRevision:     v.RuntimeConfigRevision,
		ExpectedServingRelease:    v.ExpectedServingRelease,
		ExpectedRuntimeGeneration: v.ExpectedRuntimeGeneration,
	}
}

func (v buildInput) valid(requireKey bool) bool {
	if !validApp(v.appTarget) || !validID(v.SourceSnapshotID) || v.ConfigRevision < 0 || v.ExpectedPolicyRevision < 1 {
		return false
	}
	if requireKey && !validKey(v.IdempotencyKey) {
		return false
	}
	if v.ExpectedRuntimeGeneration != nil && (!v.AutoDeploy || *v.ExpectedRuntimeGeneration < 0) {
		return false
	}
	if v.AutoDeploy {
		return v.RuntimeConfigRevision > 0 && (v.ExpectedServingRelease == "" || validID(v.ExpectedServingRelease))
	}
	return v.RuntimeConfigRevision == 0 && v.ExpectedServingRelease == ""
}

type buildIDInput struct {
	appTarget
	BuildID string `json:"buildId" jsonschema:"构建 ID"`
}

type buildListInput struct {
	appTarget
	pageInput
}

type buildRetryInput struct {
	BuildID string     `json:"buildId" jsonschema:"要重试的已结束构建 ID"`
	Input   buildInput `json:"input" jsonschema:"新构建的完整参数、版本与新幂等键"`
}

type buildLogsInput struct {
	appTarget
	BuildID  string `json:"buildId" jsonschema:"构建 ID"`
	AfterSeq int64  `json:"afterSeq,omitempty" jsonschema:"日志序号游标，从 0 开始"`
	Limit    int    `json:"limit,omitempty" jsonschema:"单次读取日志块数上限，默认 16，最大 100"`
}

type artifactView struct {
	ID         string     `json:"id"`
	Repository string     `json:"repository"`
	Digest     string     `json:"digest"`
	Platform   string     `json:"platform"`
	State      string     `json:"state"`
	VerifiedAt *time.Time `json:"verifiedAt,omitempty"`
}

type buildView struct {
	ID                     string        `json:"id"`
	WorkspaceID            string        `json:"workspaceId"`
	ApplicationID          string        `json:"applicationId"`
	SourceSnapshotID       string        `json:"sourceSnapshotId"`
	Status                 string        `json:"status"`
	Stage                  string        `json:"stage"`
	DesiredState           string        `json:"desiredState"`
	ErrorCode              string        `json:"errorCode,omitempty"`
	QueueReason            string        `json:"queueReason,omitempty"`
	ConfigRevision         int64         `json:"configRevision"`
	PolicyRevision         int64         `json:"policyRevision"`
	AutoDeploy             bool          `json:"autoDeploy"`
	RuntimeConfigRevision  *int64        `json:"runtimeConfigRevision,omitempty"`
	ExpectedServingRelease string        `json:"expectedServingRelease"`
	RetryOf                *string       `json:"retryOf,omitempty"`
	CreatedAt              time.Time     `json:"createdAt"`
	FinishedAt             *time.Time    `json:"finishedAt,omitempty"`
	Artifact               *artifactView `json:"artifact,omitempty"`
}

func safeArtifact(v *build.Artifact) *artifactView {
	if v == nil {
		return nil
	}
	return &artifactView{v.ID, v.Repository, v.Digest, v.Platform, v.State, v.VerifiedAt}
}

func safeBuild(v build.View) buildView {
	return buildView{
		ID:                     v.ID,
		WorkspaceID:            v.WorkspaceID,
		ApplicationID:          v.ApplicationID,
		SourceSnapshotID:       v.SourceSnapshotID,
		Status:                 v.State,
		Stage:                  v.Stage,
		DesiredState:           v.DesiredState,
		ErrorCode:              v.ErrorCode,
		QueueReason:            v.QueueReason,
		ConfigRevision:         v.ConfigRevision,
		PolicyRevision:         v.PolicyRevision,
		AutoDeploy:             v.AutoDeploy,
		RuntimeConfigRevision:  v.RuntimeConfigRevision,
		ExpectedServingRelease: v.ExpectedServingRelease,
		RetryOf:                v.RetryOf,
		CreatedAt:              v.CreatedAt,
		FinishedAt:             v.FinishedAt,
		Artifact:               safeArtifact(v.Artifact),
	}
}

type previewView struct {
	SourceSnapshotID      string       `json:"sourceSnapshotId"`
	SourceSHA256          string       `json:"sourceSha256"`
	ConfigRevision        int64        `json:"configRevision"`
	Config                build.Config `json:"config"`
	PolicyRevision        int64        `json:"policyRevision"`
	Platform              string       `json:"platform"`
	ImageRepository       string       `json:"imageRepository"`
	Ready                 bool         `json:"ready"`
	ReadyReasons          []string     `json:"readyReasons"`
	AutoDeploy            bool         `json:"autoDeploy"`
	RuntimeConfigRevision *int64       `json:"runtimeConfigRevision,omitempty"`
}

func registerBuildTools(server *sdk.Server, s scope) {
	typedTool(server, "build_config_get", "读取指定应用的构建配置及版本。", annotations(true, false, true, false), func(ctx context.Context, in appTarget) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位无效")
		}
		v, err := s.services.Builds.GetConfig(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID)
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "build_config_save", "保存指定应用的构建配置并生成新版本。", annotations(false, true, true, false), func(ctx context.Context, in buildConfigSaveInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || in.ExpectedRevision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或版本号无效")
		}
		revision, err := s.services.Builds.SaveConfig(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.ExpectedRevision, in.Config)
		if err != nil {
			return nil, failure(err)
		}
		v, err := s.services.Builds.GetConfigRevision(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, revision)
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "build_preview", "检查已上传快照、配置和平台策略，不创建构建。", annotations(true, false, true, false), func(ctx context.Context, in buildInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !in.valid(false) {
			return nil, toolError("INVALID_ARGUMENT", "构建参数或版本无效")
		}
		v, err := s.services.Builds.CreatePreview(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.domain())
		if err != nil {
			return nil, failure(err)
		}
		reasons := []string{}
		if v.Execution.Reason != "" {
			reasons = append(reasons, v.Execution.Reason)
		}
		return previewView{v.SourceSnapshotID, v.SourceSHA256, v.ConfigRevision, v.Config, v.Execution.PolicyRevision, v.Execution.Platform, v.Execution.ImageRepository, v.Execution.Ready, reasons, v.AutoDeploy, v.RuntimeConfigRevision}, nil
	})
	typedTool(server, "build_create", "创建应用构建，受理后继续在后台运行；相同幂等键只能提交相同请求。", annotations(false, false, true, true), func(ctx context.Context, in buildInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !in.valid(true) {
			return nil, toolError("INVALID_ARGUMENT", "构建参数、版本或幂等键无效")
		}
		v, err := s.services.Builds.CreateBuild(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.domain())
		if err != nil {
			return nil, failure(err)
		}
		return safeBuild(v), nil
	})
	typedTool(server, "build_get", "读取指定应用的一次构建状态。", annotations(true, false, true, false), func(ctx context.Context, in buildIDInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validID(in.BuildID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或构建 ID 无效")
		}
		v, err := s.services.Builds.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.BuildID)
		if err != nil {
			return nil, failure(err)
		}
		return safeBuild(v), nil
	})
	typedTool(server, "build_list", "分页列出指定应用的构建。", annotations(true, false, true, false), func(ctx context.Context, in buildListInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或分页参数无效")
		}
		v, err := s.services.Builds.List(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Limit, in.Cursor)
		if err != nil {
			return nil, failure(err)
		}
		items := make([]buildView, 0, len(v.Items))
		for _, item := range v.Items {
			items = append(items, safeBuild(item))
		}
		return struct {
			Items      []buildView `json:"items"`
			NextCursor string      `json:"nextCursor,omitempty"`
		}{items, v.NextCursor}, nil
	})
	typedTool(server, "build_logs", "分页读取原始构建日志，afterSeq 从零开始；日志可能含用户输出，请勿把秘密写入日志。", annotations(true, false, true, false), func(ctx context.Context, in buildLogsInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validID(in.BuildID) || in.AfterSeq < 0 || in.Limit < 0 || in.Limit > 100 {
			return nil, toolError("INVALID_ARGUMENT", "日志参数无效，单次最多 100 块")
		}
		if in.Limit == 0 {
			in.Limit = 16
		}
		v, err := s.services.Builds.ReadLogs(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.BuildID, in.AfterSeq, in.Limit)
		if err != nil {
			return nil, failure(err)
		}
		return v, nil
	})
	typedTool(server, "build_cancel", "请求停止构建，停止需等待 worker 确认，不能提前宣告任务已停止。", annotations(false, true, true, true), func(ctx context.Context, in buildIDInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validID(in.BuildID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或构建 ID 无效")
		}
		v, err := s.services.Builds.Cancel(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.BuildID)
		if err != nil {
			return nil, failure(err)
		}
		return safeBuild(v), nil
	})
	typedTool(server, "build_retry", "重试已结束构建；使用新的幂等键和完整当前快照、配置及策略版本。", annotations(false, false, true, true), func(ctx context.Context, in buildRetryInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validID(in.BuildID) || !in.Input.valid(true) {
			return nil, toolError("INVALID_ARGUMENT", "构建 ID、版本或幂等键无效")
		}
		v, err := s.services.Builds.Retry(ctx, s.caller(ctx), in.Input.WorkspaceID, in.Input.ApplicationID, in.BuildID, in.Input.domain())
		if err != nil {
			return nil, failure(err)
		}
		return safeBuild(v), nil
	})
	typedTool(server, "build_artifact_get", "读取指定构建的镜像产物状态；未验证产物不等于可部署。", annotations(true, false, true, false), func(ctx context.Context, in buildIDInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validID(in.BuildID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或构建 ID 无效")
		}
		v, err := s.services.Builds.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.BuildID)
		if err != nil {
			return nil, failure(err)
		}
		return struct {
			BuildID  string        `json:"buildId"`
			Artifact *artifactView `json:"artifact"`
		}{v.ID, safeArtifact(v.Artifact)}, nil
	})
}

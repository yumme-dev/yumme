package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type runtimeConfigGetInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	Revision       int64  `json:"revision,omitempty" jsonschema:"可选的历史配置版本号，0 或省略表示读取最新版本"`
}

type runtimeConfigSaveInput struct {
	appTarget
	EnvironmentID  string              `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string              `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	Config         runtimeconfig.Input `json:"config" jsonschema:"完整运行配置；必须包含 expectedRevision 和 idempotencyKey"`
}

type runtimeConfigCompareInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	BaseRevision   int64  `json:"baseRevision" jsonschema:"基准配置版本号"`
	TargetRevision int64  `json:"targetRevision" jsonschema:"目标配置版本号"`
}

type runtimeConfigRestoreInput struct {
	appTarget
	EnvironmentID    string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName   string `json:"deploymentName,omitempty" jsonschema:"可选部署标识（slug）；留空使用默认部署"`
	SourceRevision   int64  `json:"sourceRevision" jsonschema:"要恢复的历史配置版本号"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"当前最新配置版本号"`
	IdempotencyKey   string `json:"idempotencyKey" jsonschema:"幂等键"`
}

type runtimeConfigView struct {
	runtimeconfig.View
	EnvironmentID string `json:"environmentId,omitempty"`
}

func safeConfig(v runtimeconfig.View) runtimeconfig.View {
	// Scrub sensitive values again at the MCP boundary without trusting downstream DTOs.
	for i := range v.Variables {
		if v.Variables[i].Sensitive {
			v.Variables[i].Value = ""
		}
	}
	for i := range v.Files {
		if v.Files[i].Sensitive {
			v.Files[i].Content = ""
		}
	}
	return v
}

func safeConfigWithEnv(v runtimeconfig.View, envID string) runtimeConfigView {
	return runtimeConfigView{View: safeConfig(v), EnvironmentID: envID}
}

func registerRuntimeConfigTools(server *sdk.Server, s scope) {
	if s.services.RuntimeConfigs == nil {
		return
	}
	typedTool(server, "runtime_config_get", "读取应用运行配置（支持指定环境、部署槽位与历史 revision），敏感值只显示已配置状态。", annotations(true, false, true, false), func(ctx context.Context, in runtimeConfigGetInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.Revision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或版本号无效")
		}
		var (
			out   runtimeconfig.View
			envID string
			err   error
		)
		if in.Revision == 0 {
			out, envID, err = s.services.RuntimeConfigs.GetForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName)
		} else {
			out, envID, err = s.services.RuntimeConfigs.GetRevisionForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.Revision)
		}
		if err != nil {
			return nil, failure(err)
		}
		return safeConfigWithEnv(out, envID), nil
	})
	typedTool(server, "runtime_config_revision_get", "读取指定运行配置历史版本。", annotations(true, false, true, false), func(ctx context.Context, in runtimeConfigGetInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.Revision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或版本号无效")
		}
		out, envID, err := s.services.RuntimeConfigs.GetRevisionForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.Revision)
		if err != nil {
			return nil, failure(err)
		}
		return safeConfigWithEnv(out, envID), nil
	})
	typedTool(server, "runtime_config_save", "保存完整运行配置版本（不自动部署）。相同幂等键只能重试相同请求。", annotations(false, true, true, false), func(ctx context.Context, in runtimeConfigSaveInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validKey(in.Config.IdempotencyKey) || in.Config.ExpectedRevision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "必须提供有效应用定位、环境标识、幂等键与非负 expectedRevision")
		}
		out, envID, err := s.services.RuntimeConfigs.SaveForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.Config)
		if err != nil {
			return nil, failure(err)
		}
		return safeConfigWithEnv(out, envID), nil
	})
	typedTool(server, "runtime_config_compare", "对比应用两个运行配置版本之间的差异（不包含敏感值明文）。", annotations(true, false, true, false), func(ctx context.Context, in runtimeConfigCompareInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.BaseRevision < 1 || in.TargetRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识或配置版本号无效")
		}
		changes, err := s.services.RuntimeConfigs.CompareForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.BaseRevision, in.TargetRevision)
		if err != nil {
			return nil, failure(err)
		}
		return map[string]any{"changes": changes}, nil
	})
	typedTool(server, "runtime_config_restore", "将历史运行配置版本恢复为新的最新配置版本（不自动部署）。", annotations(false, true, true, false), func(ctx context.Context, in runtimeConfigRestoreInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.SourceRevision < 1 || in.ExpectedRevision < 0 || !validKey(in.IdempotencyKey) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、环境标识、版本号或幂等键无效")
		}
		out, envID, err := s.services.RuntimeConfigs.RestoreRevisionForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.SourceRevision, in.ExpectedRevision, in.IdempotencyKey)
		if err != nil {
			return nil, failure(err)
		}
		return safeConfigWithEnv(out, envID), nil
	})
}

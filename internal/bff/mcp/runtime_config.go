package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type runtimeConfigGetInput struct {
	appTarget
	Revision int64 `json:"revision,omitempty" jsonschema:"可选的历史配置版本号，0 或省略表示读取最新版本"`
}

type runtimeConfigSaveInput struct {
	appTarget
	Config runtimeconfig.Input `json:"config" jsonschema:"完整运行配置；必须包含 expectedRevision 和 idempotencyKey"`
}

type runtimeConfigCompareInput struct {
	appTarget
	BaseRevision   int64 `json:"baseRevision" jsonschema:"基准配置版本号"`
	TargetRevision int64 `json:"targetRevision" jsonschema:"目标配置版本号"`
}

type runtimeConfigRestoreInput struct {
	appTarget
	SourceRevision   int64  `json:"sourceRevision" jsonschema:"要恢复的历史配置版本号"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"当前最新配置版本号"`
	IdempotencyKey   string `json:"idempotencyKey" jsonschema:"幂等键"`
}

func safeConfig(v runtimeconfig.View) runtimeconfig.View {
	// 不信任下游 DTO 对敏感值的处理，边界再次清空。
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

func registerRuntimeConfigTools(server *sdk.Server, s scope) {
	if s.services.RuntimeConfigs == nil {
		return
	}
	typedTool(server, "runtime_config_get", "读取应用运行配置（支持指定历史 revision），敏感值只显示已配置状态。", annotations(true, false, true, false), func(ctx context.Context, in runtimeConfigGetInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || in.Revision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或版本号无效")
		}
		var (
			out runtimeconfig.View
			err error
		)
		if in.Revision == 0 {
			out, err = s.services.RuntimeConfigs.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID)
		} else {
			out, err = s.services.RuntimeConfigs.GetRevision(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Revision)
		}
		if err != nil {
			return nil, failure(err)
		}
		return safeConfig(out), nil
	})
	typedTool(server, "runtime_config_save", "保存完整运行配置版本（不自动部署）。相同幂等键只能重试相同请求。", annotations(false, true, true, false), func(ctx context.Context, in runtimeConfigSaveInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || !validKey(in.Config.IdempotencyKey) || in.Config.ExpectedRevision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "必须提供有效应用定位、幂等键与非负 expectedRevision")
		}
		out, err := s.services.RuntimeConfigs.Save(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Config)
		if err != nil {
			return nil, failure(err)
		}
		return safeConfig(out), nil
	})
	typedTool(server, "runtime_config_compare", "对比应用两个运行配置版本之间的差异（不包含敏感值明文）。", annotations(true, false, true, false), func(ctx context.Context, in runtimeConfigCompareInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || in.BaseRevision < 1 || in.TargetRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或配置版本号无效")
		}
		changes, err := s.services.RuntimeConfigs.Compare(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.BaseRevision, in.TargetRevision)
		if err != nil {
			return nil, failure(err)
		}
		return map[string]any{"changes": changes}, nil
	})
	typedTool(server, "runtime_config_restore", "将历史运行配置版本恢复为新的最新配置版本（不自动部署）。", annotations(false, true, true, false), func(ctx context.Context, in runtimeConfigRestoreInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || in.SourceRevision < 1 || in.ExpectedRevision < 0 || !validKey(in.IdempotencyKey) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、版本号或幂等键无效")
		}
		out, err := s.services.RuntimeConfigs.RestoreRevision(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.SourceRevision, in.ExpectedRevision, in.IdempotencyKey)
		if err != nil {
			return nil, failure(err)
		}
		return safeConfig(out), nil
	})
}

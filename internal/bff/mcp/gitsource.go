package mcp

import (
	"context"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
)

type gitSourceGetInput struct {
	appTarget
}

type gitBuildTriggerInput struct {
	appTarget
	Branch                 string `json:"branch,omitempty" jsonschema:"可选分支覆盖；省略时使用已保存分支"`
	CommitSHA              string `json:"commitSha,omitempty" jsonschema:"可选提交 SHA 钉住"`
	AutoDeploy             bool   `json:"autoDeploy,omitempty" jsonschema:"构建成功后是否按冻结配置自动发布"`
	RuntimeConfigRevision  int64  `json:"runtimeConfigRevision,omitempty" jsonschema:"autoDeploy 时必填：要发布的运行配置版本"`
	ExpectedPolicyRevision int64  `json:"expectedPolicyRevision"`
	IdempotencyKey         string `json:"idempotencyKey,omitempty" jsonschema:"可选幂等键；省略时每次触发生成新键"`
}

func registerGitSourceTools(server *sdk.Server, s scope) {
	if s.services.GitSources == nil || s.services.Builds == nil {
		return
	}
	typedTool(server, "git_source_get", "读取指定应用已保存的 Git 仓库配置与 webhook 地址；令牌永不回传。", annotations(true, false, true, false), func(ctx context.Context, in gitSourceGetInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位无效")
		}
		v, err := s.services.GitSources.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID)
		if err != nil {
			return nil, failure(err)
		}
		if v == nil {
			return map[string]any{"configured": false}, nil
		}
		return map[string]any{"configured": true, "source": *v}, nil
	})
	typedTool(server, "git_build_trigger", "从已保存的 Git 仓库触发一次构建；worker 在派发时浅克隆仓库，控制面不拉取源码。", annotations(false, false, true, true), func(ctx context.Context, in gitBuildTriggerInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(in.appTarget) || in.ExpectedPolicyRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或策略版本无效")
		}
		if in.Branch != "" {
			if err := gitsource.ValidateBranch(in.Branch); err != nil {
				return nil, toolError("INVALID_ARGUMENT", "分支名无效")
			}
		}
		if err := gitsource.ValidateCommitSHA(in.CommitSHA); err != nil {
			return nil, toolError("INVALID_ARGUMENT", "提交 SHA 无效")
		}
		if in.AutoDeploy && in.RuntimeConfigRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "autoDeploy 需要运行配置版本")
		}
		source, err := s.services.GitSources.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID)
		if err != nil {
			return nil, failure(err)
		}
		if source == nil {
			return nil, toolError("NOT_FOUND", "尚未配置 Git 仓库")
		}
		branch := in.Branch
		if branch == "" {
			branch = source.Branch
		}
		v, err := s.services.Builds.CreateGitBuild(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, build.GitBuildInput{
			RepoURL: source.RepoURL, Branch: branch, CommitSHA: in.CommitSHA,
			AutoDeploy: in.AutoDeploy, RuntimeConfigRevision: in.RuntimeConfigRevision,
			ExpectedPolicyRevision: in.ExpectedPolicyRevision, IdempotencyKey: in.IdempotencyKey,
		})
		if err != nil {
			return nil, failure(err)
		}
		if in.CommitSHA != "" {
			if err := s.services.GitSources.RecordTrigger(ctx, in.WorkspaceID, in.ApplicationID, in.CommitSHA); err != nil {
				return nil, failure(err)
			}
		}
		return map[string]any{"buildId": v.ID, "state": v.State, "branch": branch, "repoUrl": source.RepoURL, "build": fmt.Sprintf("%v", v)}, nil
	})
}

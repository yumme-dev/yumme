package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
)

type appListInput struct {
	workspaceTarget
	pageInput
	Archived bool `json:"archived,omitempty" jsonschema:"是否列出已归档应用，默认列出活跃应用"`
}

type appGetInput struct {
	workspaceTarget
	ApplicationID   string `json:"applicationId,omitempty" jsonschema:"应用 ID，与 applicationName 二选一"`
	ApplicationName string `json:"applicationName,omitempty" jsonschema:"应用名称，与 applicationId 二选一"`
}

type appCreateInput struct {
	workspaceTarget
	Name           string `json:"name" jsonschema:"应用名称，创建后不可修改"`
	IdempotencyKey string `json:"idempotencyKey" jsonschema:"幂等键，相同键只能重试相同请求"`
	// DeployMode optionally selects IMAGE or TEMPLATE; empty keeps the SOURCE
	// default. TemplateID is required and only valid for TEMPLATE mode.
	DeployMode string `json:"deployMode,omitempty" jsonschema:"可选部署方式：SOURCE（默认）、IMAGE 或 TEMPLATE"`
	TemplateID string `json:"templateId,omitempty" jsonschema:"模板 ID；仅 TEMPLATE 部署方式必填"`
}

type appUpdateInput struct {
	appTarget
	Description      string `json:"description" jsonschema:"应用说明"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"预期版本号"`
}

type appRevisionInput struct {
	appTarget
	ExpectedRevision int64 `json:"expectedRevision" jsonschema:"预期版本号"`
}

type appDeleteVolumesInput struct {
	appTarget
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"预期版本号"`
	ConfirmationName string `json:"confirmationName" jsonschema:"须与当前应用名完全一致以确认删除持久卷"`
}

type appMemberListInput struct {
	appTarget
	pageInput
}

type appMemberSetInput struct {
	appTarget
	UserID string `json:"userId" jsonschema:"成员用户 ID"`
	Role   string `json:"role" jsonschema:"应用角色：maintainer、developer 或 viewer"`
}

type appMemberRemoveInput struct {
	appTarget
	UserID string `json:"userId" jsonschema:"成员用户 ID"`
}

type appEnvironmentEnableInput struct {
	appTarget
	EnvironmentID string `json:"environmentId" jsonschema:"目标部署环境 ID 或标识（slug）"`
}

type appDeploymentListInput struct {
	appTarget
	EnvironmentID string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
}

type appDeploymentCreateInput struct {
	appTarget
	EnvironmentID       string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	ClusterID           string `json:"clusterId,omitempty" jsonschema:"可选集群 ID；留空使用环境默认集群"`
	Slug                string `json:"slug" jsonschema:"部署标识（slug），同一环境内唯一；默认部署为 default"`
	Name                string `json:"name" jsonschema:"部署显示名称"`
	Description         string `json:"description,omitempty" jsonschema:"可选部署说明"`
	CloneFromDeployment string `json:"cloneFromDeployment,omitempty" jsonschema:"可选来源部署标识；新部署将克隆其运行配置"`
}

type appDeploymentUpdateInput struct {
	appTarget
	EnvironmentID    string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName   string `json:"deploymentName" jsonschema:"目标部署标识（slug）"`
	Name             string `json:"name" jsonschema:"新的部署显示名称"`
	Description      string `json:"description,omitempty" jsonschema:"可选部署说明"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"预期版本号"`
}

type appDeploymentDeleteInput struct {
	appTarget
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识（slug）；留空使用默认环境"`
	DeploymentName string `json:"deploymentName" jsonschema:"目标部署标识（slug）；默认部署不可删除"`
	DeleteVolumes  bool   `json:"deleteVolumes,omitempty" jsonschema:"进入等待删卷清理时是否同时删除持久卷"`
	Confirmation   string `json:"confirmation" jsonschema:"须与 deploymentName 完全一致以确认删除部署"`
}

type buildSecretListInput struct {
	appTarget
	pageInput
}

type buildSecretCreateInput struct {
	appTarget
	Name    string `json:"name" jsonschema:"构建密钥名称"`
	Purpose string `json:"purpose,omitempty" jsonschema:"用途说明"`
	Value   string `json:"value" jsonschema:"密钥值（写入后加密保存，不再返回明文）"`
}

type buildSecretReplaceInput struct {
	appTarget
	SecretID string `json:"secretId" jsonschema:"构建密钥 ID"`
	Value    string `json:"value" jsonschema:"新的密钥值"`
}

type buildSecretDeactivateInput struct {
	appTarget
	SecretID string `json:"secretId" jsonschema:"构建密钥 ID"`
}

func registerApplicationTools(server *sdk.Server, s scope) {
	if s.services.Applications != nil {
		typedTool(server, "app_list", "分页列出工作空间内的活跃应用或已归档应用。", annotations(true, false, true, false), func(ctx context.Context, in appListInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validID(in.WorkspaceID) || !validPage(in.pageInput) {
				return nil, toolError("INVALID_ARGUMENT", "工作空间 ID 或分页参数无效")
			}
			var (
				out application.Page
				err error
			)
			if in.Archived {
				out, err = s.services.Applications.ListArchived(ctx, s.caller(ctx), in.WorkspaceID, in.Limit, in.Cursor)
			} else {
				out, err = s.services.Applications.List(ctx, s.caller(ctx), in.WorkspaceID, in.Limit, in.Cursor)
			}
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_get", "读取指定应用详情和当前权限能力。", annotations(true, false, true, false), func(ctx context.Context, in appGetInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validID(in.WorkspaceID) || (in.ApplicationID == "" && in.ApplicationName == "") {
				return nil, toolError("INVALID_ARGUMENT", "必须提供 workspaceId 以及 applicationId 或 applicationName")
			}
			if in.ApplicationID != "" && !validID(in.ApplicationID) {
				return nil, toolError("INVALID_ARGUMENT", "应用 ID 无效")
			}
			out, err := s.services.Applications.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.ApplicationName)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_create", "在工作空间内创建新应用，不触发构建或部署。", annotations(false, false, true, false), func(ctx context.Context, in appCreateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validID(in.WorkspaceID) || !validKey(in.IdempotencyKey) {
				return nil, toolError("INVALID_ARGUMENT", "工作空间 ID 或幂等键无效")
			}
			out, err := s.services.Applications.Create(ctx, s.caller(ctx), in.WorkspaceID, application.CreateInput{Name: in.Name, IdempotencyKey: in.IdempotencyKey, DeployMode: in.DeployMode, TemplateID: in.TemplateID})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_update", "修改应用说明（应用名创建后不可修改）。", annotations(false, true, true, false), func(ctx context.Context, in appUpdateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或版本号无效")
			}
			out, err := s.services.Applications.Update(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, application.UpdateInput{Description: in.Description, ExpectedRevision: in.ExpectedRevision})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_archive", "归档已停止运行且无在途发布的应用。", annotations(false, true, true, false), func(ctx context.Context, in appRevisionInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或版本号无效")
			}
			if err := s.services.Applications.Archive(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.ExpectedRevision); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"archived": true, "applicationId": in.ApplicationID}, nil
		})
		typedTool(server, "app_delete", "删除已归档应用并触发集群工作负载清理（若有 PVC 会进入等待删卷确认状态）。", annotations(false, true, true, true), func(ctx context.Context, in appRevisionInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或版本号无效")
			}
			status, err := s.services.Applications.Delete(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.ExpectedRevision)
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"applicationId": in.ApplicationID, "status": status}, nil
		})
		typedTool(server, "app_delete_volumes", "输入应用名确认删除待清理应用的持久卷。", annotations(false, true, true, true), func(ctx context.Context, in appDeleteVolumesInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || in.ExpectedRevision < 1 || in.ConfirmationName == "" {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、版本号或确认名无效")
			}
			status, err := s.services.Applications.DeleteVolumes(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.ExpectedRevision, in.ConfirmationName)
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"applicationId": in.ApplicationID, "status": status}, nil
		})
		typedTool(server, "app_member_list", "分页列出应用的成员授权。", annotations(true, false, true, false), func(ctx context.Context, in appMemberListInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validPage(in.pageInput) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或分页参数无效")
			}
			out, err := s.services.Applications.ListMembers(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_member_set", "设置成员在应用内的角色（maintainer、developer 或 viewer）。", annotations(false, true, true, false), func(ctx context.Context, in appMemberSetInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或用户 ID 无效")
			}
			if err := s.services.Applications.SetMember(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.UserID, in.Role); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"updated": true, "applicationId": in.ApplicationID, "userId": in.UserID, "role": in.Role}, nil
		})
		typedTool(server, "app_member_remove", "撤销成员在指定应用的授权。", annotations(false, true, true, false), func(ctx context.Context, in appMemberRemoveInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validID(in.UserID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或用户 ID 无效")
			}
			if err := s.services.Applications.RemoveMember(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.UserID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"removed": true, "applicationId": in.ApplicationID, "userId": in.UserID}, nil
		})
		typedTool(server, "app_environments_list", "列出应用已绑定的部署环境及其运行状态、最新配置版本与在途发布状态。", annotations(true, false, true, false), func(ctx context.Context, in appTarget) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位无效")
			}
			envs, err := s.services.Applications.ListEnvironments(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID)
			if err != nil {
				return nil, failure(err)
			}
			if envs == nil {
				envs = []application.AppEnvironmentView{}
			}
			return map[string]any{"environments": envs}, nil
		})
		typedTool(server, "app_environment_enable", "为应用启用指定部署环境，生成固定域名后缀并初始化环境绑定。", annotations(false, false, true, false), func(ctx context.Context, in appEnvironmentEnableInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validID(in.EnvironmentID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
			}
			out, err := s.services.Applications.EnableEnvironment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "app_deployments_list", "列出应用在指定部署环境下的全部部署槽位及其运行状态、最新配置版本与在途发布。", annotations(true, false, true, false), func(ctx context.Context, in appDeploymentListInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或环境标识无效")
			}
			deployments, err := s.services.Applications.ListDeployments(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID)
			if err != nil {
				return nil, failure(err)
			}
			if deployments == nil {
				deployments = []application.AppDeploymentView{}
			}
			return map[string]any{"deployments": deployments}, nil
		})
		typedTool(server, "app_deployment_create", "在指定部署环境下创建新的部署槽位（可选克隆既有部署的运行配置），绑定固定集群与域名后缀。", annotations(false, false, true, false), func(ctx context.Context, in appDeploymentCreateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || !validOptionalEnv(in.ClusterID) || in.Slug == "" || in.Name == "" {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、部署标识或名称无效")
			}
			out, err := s.services.Applications.CreateDeployment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, application.CreateDeploymentInput{
				EnvironmentID:       in.EnvironmentID,
				ClusterID:           in.ClusterID,
				Slug:                in.Slug,
				Name:                in.Name,
				Description:         in.Description,
				CloneFromDeployment: in.CloneFromDeployment,
			})
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deployment": out}, nil
		})
		typedTool(server, "app_deployment_update", "修改指定部署槽位的显示名称与说明（需提供预期版本号）。", annotations(false, true, true, false), func(ctx context.Context, in appDeploymentUpdateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.DeploymentName == "" || in.Name == "" || in.ExpectedRevision < 1 {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、部署标识、名称或版本号无效")
			}
			out, err := s.services.Applications.UpdateDeployment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, application.UpdateDeploymentInput{
				EnvironmentID:    in.EnvironmentID,
				DeploymentName:   in.DeploymentName,
				Name:             in.Name,
				Description:      in.Description,
				ExpectedRevision: in.ExpectedRevision,
			})
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deployment": out}, nil
		})
		typedTool(server, "app_deployment_delete", "删除指定部署槽位（默认部署不可删除）；确认名必须与部署标识完全一致，已部署过的槽位将进入清理流程。", annotations(false, true, true, true), func(ctx context.Context, in appDeploymentDeleteInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validOptionalEnv(in.EnvironmentID) || in.DeploymentName == "" || in.Confirmation == "" {
				return nil, toolError("INVALID_ARGUMENT", "应用定位、部署标识或确认名无效")
			}
			if in.Confirmation != in.DeploymentName {
				return nil, toolError("INVALID_ARGUMENT", "确认名必须与 deploymentName 完全一致")
			}
			state, err := s.services.Applications.DeleteDeployment(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, in.DeploymentName, in.DeleteVolumes)
			if err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deploymentName": in.DeploymentName, "state": state}, nil
		})
	}
	if s.services.BuildSecrets != nil {
		typedTool(server, "build_secret_list", "分页列出应用的构建密钥元数据（不包含明文）。", annotations(true, false, true, false), func(ctx context.Context, in buildSecretListInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validPage(in.pageInput) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或分页参数无效")
			}
			out, err := s.services.BuildSecrets.List(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Limit, in.Cursor)
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "build_secret_create", "为应用创建构建密钥，值加密落库且响应不含明文。", annotations(false, false, false, false), func(ctx context.Context, in buildSecretCreateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位无效")
			}
			out, err := s.services.BuildSecrets.Create(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, buildsecret.CreateInput{Name: in.Name, Purpose: in.Purpose, Value: in.Value})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "build_secret_replace", "替换应用构建密钥的加密值（30 表基线下每密钥单行单值，原地更新）；已受理构建继续使用受理时冻结的解析值。", annotations(false, true, false, false), func(ctx context.Context, in buildSecretReplaceInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validID(in.SecretID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或密钥 ID 无效")
			}
			out, err := s.services.BuildSecrets.Replace(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.SecretID, buildsecret.ReplaceInput{Value: in.Value})
			if err != nil {
				return nil, failure(err)
			}
			return out, nil
		})
		typedTool(server, "build_secret_deactivate", "停用指定应用的构建密钥。", annotations(false, true, true, false), func(ctx context.Context, in buildSecretDeactivateInput) (any, *sdk.CallToolResult) {
			if err := s.checkAuth(ctx); err != nil {
				return nil, err
			}
			if !validApp(in.appTarget) || !validID(in.SecretID) {
				return nil, toolError("INVALID_ARGUMENT", "应用定位或密钥 ID 无效")
			}
			if err := s.services.BuildSecrets.Deactivate(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.SecretID); err != nil {
				return nil, failure(err)
			}
			return map[string]any{"deactivated": true, "secretId": in.SecretID}, nil
		})
	}
}

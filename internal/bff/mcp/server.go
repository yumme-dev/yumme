package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

type scope struct {
	principal authorization.Principal
	baseURL   string
	services  Services
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func toolError(code, message string) *sdk.CallToolResult {
	body := errorBody{Code: code, Message: message}
	text, _ := json.Marshal(body)
	return &sdk.CallToolResult{IsError: true, StructuredContent: body, Content: []sdk.Content{&sdk.TextContent{Text: string(text)}}}
}

func failure(err error) *sdk.CallToolResult {
	switch {
	case errors.Is(err, authorization.ErrUnauthenticated):
		return toolError("UNAUTHENTICATED", "身份已失效，请重新授权")
	case errors.Is(err, authorization.ErrDenied):
		return toolError("PERMISSION_DENIED", "没有执行此操作的权限")
	case errors.Is(err, authorization.ErrNotFound):
		return toolError("NOT_FOUND", "资源不存在或无权访问")
	case errors.Is(err, authorization.ErrConflict):
		return toolError("CONFLICT", "资源版本或幂等键冲突，请重新读取")
	case errors.Is(err, authorization.ErrInvalid), errors.Is(err, oauth.ErrClient),
		errors.Is(err, source.ErrContent),
		errors.Is(err, sourcearchive.ErrInvalidPath),
		errors.Is(err, sourcearchive.ErrUnsupported),
		errors.Is(err, sourcearchive.ErrSensitive),
		errors.Is(err, sourcearchive.ErrDuplicate),
		errors.Is(err, sourcearchive.ErrDockerfile),
		errors.Is(err, sourcearchive.ErrDigestMismatch),
		errors.Is(err, sourcearchive.ErrInvalidArchive):
		return toolError("INVALID_ARGUMENT", err.Error())
	case errors.Is(err, sourcearchive.ErrLimit):
		return toolError("RESOURCE_EXHAUSTED", "源码文件数量或大小超过限制")
	case errors.Is(err, source.ErrUnavailable):
		return toolError("UNAVAILABLE", source.ErrUnavailable.Error())
	case errors.Is(err, source.ErrExpired), errors.Is(err, build.ErrSourceExpired):
		return toolError("SOURCE_EXPIRED", "源码快照已过期")
	case errors.Is(err, source.ErrNotReady), errors.Is(err, build.ErrSourceInvalid):
		return toolError("SOURCE_NOT_READY", "源码快照尚不可用")
	case errors.Is(err, inventory.ErrNotReady), errors.Is(err, deployment.ErrNotReady):
		return toolError("NOT_READY", "执行资源尚未就绪，请联系管理员")
	case errors.Is(err, deployment.ErrVerification), errors.Is(err, deployment.ErrArtifactInvalid), errors.Is(err, build.ErrVerification):
		return toolError("VERIFICATION_FAILED", "产物校验未通过")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return toolError("REQUEST_INTERRUPTED", "请求中断；若写入已经受理，请使用原幂等键查询或重试")
	default:
		return toolError("INTERNAL", "服务暂时不可用，请稍后重试")
	}
}

func (s scope) checkAuth() *sdk.CallToolResult {
	if s.principal.UserID == "" || !s.principal.IsBearer() {
		return toolError("UNAUTHENTICATED", "缺少有效身份")
	}
	return nil
}

func annotations(readOnly, destructive, idempotent, openWorld bool) *sdk.ToolAnnotations {
	return &sdk.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, IdempotentHint: idempotent, OpenWorldHint: &openWorld}
}

// typedTool 使用 SDK 根据 Go 类型生成并验证禁止未知字段的 JSON Schema。
func typedTool[In any](server *sdk.Server, name, description string, ann *sdk.ToolAnnotations, h func(context.Context, In) (any, *sdk.CallToolResult)) {
	sdk.AddTool[In, any](server, &sdk.Tool{Name: name, Description: description, Annotations: ann}, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, any, error) {
		out, fail := h(ctx, in)
		if fail != nil {
			return fail, nil, nil
		}
		return nil, out, nil
	})
}

func newServer(s scope) *sdk.Server {
	server := sdk.NewServer(&sdk.Implementation{Name: "yumme", Version: "1.0.0"}, nil)
	registerWorkspaceTools(server, s)
	registerApplicationTools(server, s)
	registerRuntimeConfigTools(server, s)
	if s.services.Sources != nil {
		registerSourceTools(server, s)
	}
	if s.services.Builds != nil {
		registerBuildTools(server, s)
	}
	if s.services.Deployments != nil {
		registerDeploymentTools(server, s)
	}
	if s.services.GitSources != nil {
		registerGitSourceTools(server, s)
	}
	if s.services.Inventory != nil {
		registerCatalogTools(server, s)
	}
	registerPlatformTools(server, s)
	return server
}

type emptyInput struct{}

type pageInput struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"每页数量，上限 100"`
	Cursor string `json:"cursor,omitempty" jsonschema:"上次响应提供的分页游标"`
}

type workspaceTarget struct {
	WorkspaceID string `json:"workspaceId" jsonschema:"工作空间 ID"`
}

type appTarget struct {
	WorkspaceID   string `json:"workspaceId" jsonschema:"工作空间 ID"`
	ApplicationID string `json:"applicationId" jsonschema:"应用 ID"`
}

func validID(v string) bool { return resourceIDPattern.MatchString(v) }
func validKey(v string) bool {
	return len(v) > 0 && len(v) <= 128 && v == strings.TrimSpace(v) && !strings.ContainsAny(v, "\x00\r\n")
}
func validPage(v pageInput) bool { return v.Limit >= 0 && v.Limit <= 100 && len(v.Cursor) <= 2048 }
func validApp(v appTarget) bool  { return validID(v.WorkspaceID) && validID(v.ApplicationID) }

func parseOptionalTime(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, true
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

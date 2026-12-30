package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	backupdomain "github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/domains/platformops"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

// scope 携带单例服务器的注册期装配：baseURL 与各业务服务。每请求主体经
// context.Context 传递，不再捕获进闭包，一个服务器即可服务全部调用方。
type scope struct {
	baseURL  string
	services Services
}

// principalCtxKey is the context key carrying the authenticated principal
// for one MCP tool invocation.
type principalCtxKey struct{}

// withPrincipal stores the authenticated principal on the request context.
func withPrincipal(ctx context.Context, principal authorization.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, principal)
}

// principalFromContext resolves the authenticated principal stashed by the
// HTTP entry; ok is false for unauthenticated contexts.
func principalFromContext(ctx context.Context) (authorization.Principal, bool) {
	principal, ok := ctx.Value(principalCtxKey{}).(authorization.Principal)
	return principal, ok
}

// caller resolves the per-request principal for one tool invocation.
// typedTool enforces bearer authentication before invoking any tool callback.
func (s scope) caller(ctx context.Context) authorization.Principal {
	principal, _ := principalFromContext(ctx)
	return principal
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
	var scopeErr authorization.ScopeDeniedError
	switch {
	case errors.Is(err, authorization.ErrUnauthenticated):
		return toolError("UNAUTHENTICATED", "身份已失效，请重新授权")
	case errors.As(err, &scopeErr):
		return toolError("PERMISSION_DENIED", scopeErr.Error())
	case errors.Is(err, authorization.ErrDenied):
		return toolError("PERMISSION_DENIED", "没有执行此操作的权限")
	case errors.Is(err, authorization.ErrNotFound):
		return toolError("NOT_FOUND", "资源不存在或无权访问")
	case errors.Is(err, authorization.ErrConflict):
		return toolError("CONFLICT", "资源版本或幂等键冲突，请重新读取")
	case errors.Is(err, authorization.ErrInvalid), errors.Is(err, authscope.ErrInvalidScope), errors.Is(err, oauth.ErrClient),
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
	case errors.Is(err, backupdomain.ErrUnsupported):
		return toolError("FAILED_PRECONDITION", err.Error())
	case errors.Is(err, backupdomain.ErrBusy):
		return toolError("CONFLICT", err.Error())
	case errors.Is(err, backupdomain.ErrUnavailable):
		return toolError("UNAVAILABLE", err.Error())
	case errors.Is(err, source.ErrUnavailable):
		return toolError("UNAVAILABLE", source.ErrUnavailable.Error())
	case errors.Is(err, source.ErrExpired), errors.Is(err, build.ErrSourceExpired):
		return toolError("SOURCE_EXPIRED", "源码快照已过期")
	case errors.Is(err, source.ErrNotReady), errors.Is(err, build.ErrSourceInvalid):
		return toolError("SOURCE_NOT_READY", "源码快照尚不可用")
	case errors.Is(err, inventory.ErrNotReady), errors.Is(err, deployment.ErrNotReady):
		return toolError("NOT_READY", "执行资源尚未就绪，请联系管理员")
	case errors.Is(err, platformops.ErrInvalidArgument):
		return toolError("INVALID_ARGUMENT", err.Error())
	case errors.Is(err, platformops.ErrNotFound):
		return toolError("NOT_FOUND", err.Error())
	case errors.Is(err, platformops.ErrForbidden):
		return toolError("PERMISSION_DENIED", err.Error())
	case errors.Is(err, platformops.ErrUnavailable):
		return toolError("UNAVAILABLE", err.Error())
	case errors.Is(err, platformops.ErrMigrationFailed),
		errors.Is(err, platformops.ErrPreconditionFailed),
		errors.Is(err, platformops.ErrSystemStatusDisabled),
		errors.Is(err, platformops.ErrGatewayUnavailable),
		errors.Is(err, platformops.ErrClusterSelectorUnsupported):
		return toolError("FAILED_PRECONDITION", err.Error())
	case errors.Is(err, platformops.ErrCanceled), errors.Is(err, platformops.ErrDeadlineExceeded):
		return toolError("REQUEST_INTERRUPTED", "请求中断；若写入已经受理，请使用原幂等键查询或重试")
	case errors.Is(err, deployment.ErrVerification), errors.Is(err, deployment.ErrArtifactInvalid), errors.Is(err, build.ErrVerification):
		return toolError("VERIFICATION_FAILED", "产物校验未通过")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return toolError("REQUEST_INTERRUPTED", "请求中断；若写入已经受理，请使用原幂等键查询或重试")
	default:
		return toolError("INTERNAL", "服务暂时不可用，请稍后重试")
	}
}

func annotations(readOnly, destructive, idempotent, openWorld bool) *sdk.ToolAnnotations {
	return &sdk.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, IdempotentHint: idempotent, OpenWorldHint: &openWorld}
}

// typedTool 使用 SDK 根据 Go 类型生成并验证禁止未知字段的 JSON Schema。
// 每次调用先从 context 解析主体并闭环拒绝：缺失或无效主体直接返回
// UNAUTHENTICATED，再把主体回填进上下文交给具体工具，单一共享服务器由此
// 严格隔离并发调用方。
func typedTool[In any](server *sdk.Server, name, description string, ann *sdk.ToolAnnotations, h func(context.Context, In) (any, *sdk.CallToolResult)) {
	sdk.AddTool[In, any](server, &sdk.Tool{Name: name, Description: description, Annotations: ann}, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, any, error) {
		principal, ok := principalFromContext(ctx)
		if !ok || principal.UserID == "" || !principal.IsBearer() {
			return toolError("UNAUTHENTICATED", "缺少有效身份"), nil, nil
		}
		out, fail := h(withPrincipal(ctx, principal), in)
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
	if s.services.Backups != nil {
		registerBackupTools(server, s)
	}
	if s.services.StorageTargets != nil {
		registerStorageTools(server, s)
	}
	if s.services.SharedVariables != nil {
		registerSharedVariableTools(server, s)
	}
	if s.services.Notifications != nil {
		registerNotificationTools(server, s)
	}
	if s.services.PlatformOps != nil {
		registerPlatformOpsTools(server, s)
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

func validID(v string) bool          { return resourceIDPattern.MatchString(v) }
func validOptionalEnv(v string) bool { return v == "" || validID(v) }
func validKey(v string) bool {

	return store.ValidIdempotencyKey(v)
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

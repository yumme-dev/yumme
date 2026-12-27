package authorization

import (
	"context"
	"errors"
	"fmt"

	"github.com/casbin/casbin/v2"
	casbinmodel "github.com/casbin/casbin/v2/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

type Action string

const (
	ApplicationRead  Action = "application:read"
	ApplicationWrite Action = "application:write"
	SourceRead       Action = "source:read"
	SourceUpload     Action = "source:upload"
	BuildRead        Action = "build:read"
	BuildWrite       Action = "build:write"
	LogsRead         Action = "logs:read"
	DeploymentRead   Action = "deployment:read"
	DeploymentWrite  Action = "deployment:write"
	RuntimeRead      Action = "runtime:read"
	RuntimeWrite     Action = "runtime:write"
	ConfigRead       Action = "config:read"
	ConfigWrite      Action = "config:write"
	SecretWrite      Action = "secret:write"
	MemberWrite      Action = "member:write"
)

var applicationActions = []Action{
	ApplicationRead, ApplicationWrite, SourceRead, SourceUpload, BuildRead, BuildWrite,
	LogsRead, DeploymentRead, DeploymentWrite, RuntimeRead, RuntimeWrite, ConfigRead, ConfigWrite, SecretWrite, MemberWrite,
}

var (
	ErrUnauthenticated = errors.New("请先登录")
	ErrDenied          = errors.New("没有执行此操作的权限")
	ErrScopeDenied     = errors.New("当前凭证缺少所需权限")
	ErrNotFound        = errors.New("资源不存在或无权访问")
	ErrConflict        = errors.New("数据已变化，请刷新后重试")
	ErrInvalid         = errors.New("输入无效")
)

// ScopeDeniedError reports that a bearer credential passed role checks but does
// not carry the scope required for the requested operation.
type ScopeDeniedError struct {
	Required string
}

func (e ScopeDeniedError) Error() string {
	return fmt.Sprintf("当前凭证缺少所需权限（%s）。请在个人账户「令牌与授权」创建包含该权限的令牌，或重新登录授权。", authscope.Label(e.Required))
}

func (e ScopeDeniedError) Is(target error) bool {
	return target == ErrScopeDenied || target == ErrDenied
}

// ScopeForAction maps an application-level RBAC action onto its owning
// hierarchical credential scope.
func ScopeForAction(action Action) string {
	switch action {
	case ApplicationRead, SourceRead, BuildRead, LogsRead, DeploymentRead, RuntimeRead, ConfigRead:
		return authscope.ScopeAppRead
	case SourceUpload, BuildWrite, DeploymentWrite, RuntimeWrite:
		return authscope.ScopeAppDeploy
	case ConfigWrite:
		return authscope.ScopeAppConfig
	case SecretWrite:
		return authscope.ScopeAppSecret
	case ApplicationWrite, MemberWrite:
		return authscope.ScopeAppManage
	default:
		return ""
	}
}

// Principal is constructed by authentication. Credential limits come from the database.
type Principal struct {
	Scopes              []string
	UserID              string
	AuthVersion         int64
	InstanceAdmin       bool
	TokenID             string
	AuthKind            string
	OAuthGrantID        string
	OAuthTokenSignature string
	Audience            string
}

func (p Principal) IsBearer() bool { return p.TokenID != "" || p.AuthKind == "oauth" }

// HasScope reports whether the principal is allowed to exercise required.
// Interactive browser sessions carry no bearer scope ceiling.
func (p Principal) HasScope(required string) bool {
	if !p.IsBearer() {
		return true
	}
	return authscope.Satisfies(p.Scopes, required)
}

// HasAnyScope reports whether the principal satisfies at least one of required.
func (p Principal) HasAnyScope(required ...string) bool {
	if !p.IsBearer() {
		return true
	}
	for _, scope := range required {
		if authscope.Satisfies(p.Scopes, scope) {
			return true
		}
	}
	return false
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func FromContext(ctx context.Context) (Principal, error) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	if !ok || p.UserID == "" {
		return Principal{}, ErrUnauthenticated
	}
	return p, nil
}

type Policy struct{ enforcer *casbin.SyncedEnforcer }

// 固定角色的动作交给 Casbin；成员关系每次从事务数据库读取，不保存可能陈旧的角色缓存。
func NewPolicy() (*Policy, error) {
	m, err := casbinmodel.NewModelFromString(`[request_definition]
r = role, action
[policy_definition]
p = role, action
[policy_effect]
e = some(where (p.eft == allow))
[matchers]
m = r.role == p.role && r.action == p.action`)
	if err != nil {
		return nil, err
	}
	e, err := casbin.NewSyncedEnforcer(m)
	if err != nil {
		return nil, err
	}
	roles := map[string][]Action{
		"viewer":          {ApplicationRead, BuildRead, LogsRead, DeploymentRead, RuntimeRead, ConfigRead},
		"developer":       {ApplicationRead, SourceRead, SourceUpload, BuildRead, BuildWrite, LogsRead, DeploymentRead, DeploymentWrite, RuntimeRead, ConfigRead},
		"maintainer":      {ApplicationRead, SourceRead, SourceUpload, BuildRead, BuildWrite, LogsRead, DeploymentRead, DeploymentWrite, RuntimeRead, RuntimeWrite, ConfigRead, ConfigWrite, SecretWrite},
		"workspace_admin": applicationActions,
		"instance_admin":  applicationActions,
	}
	for role, actions := range roles {
		for _, action := range actions {
			if _, err := e.AddPolicy(role, string(action)); err != nil {
				return nil, err
			}
		}
	}
	return &Policy{enforcer: e}, nil
}

func (p *Policy) Allows(role string, action Action) bool {
	allowed, err := p.enforcer.Enforce(role, string(action))
	return err == nil && allowed
}

func (p *Policy) Capabilities(role string, principal Principal, _ string) []string {
	result := make([]string, 0)
	for _, action := range applicationActions {
		if principal.permits(action) && p.Allows(role, action) {
			result = append(result, string(action))
		}
	}
	return result
}

func (p Principal) permits(action Action) bool {
	return p.HasScope(ScopeForAction(action))
}

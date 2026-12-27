package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// catalog_list_templates / catalog_deploy_template / app_connection_get adapt
// the template catalog onto MCP. Template specs resolve through the DB-backed
// catalog domain service (skipped when not wired), and a disabled template can
// never be newly deployed.
// Connection reads stay non-sensitive: plaintext credentials only ever
// surface through the audited web reveal flow, never through MCP tools.

type catalogListTemplatesInput struct {
	Category string `json:"category,omitempty" jsonschema:"可选模板分类：DATABASE、MQ、STORAGE 或 APP；省略返回全部"`
}

type catalogVariableView struct {
	Name         string `json:"name"`
	Label        string `json:"label"`
	DefaultValue string `json:"defaultValue,omitempty"`
	Sensitive    bool   `json:"sensitive"`
	Editable     bool   `json:"editable"`
	Description  string `json:"description,omitempty"`
}

type catalogVolumeView struct {
	Name           string `json:"name"`
	MountPath      string `json:"mountPath"`
	DefaultSizeGiB int64  `json:"defaultSizeGiB"`
}

type catalogFileView struct {
	Path      string `json:"path"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

type catalogRuntimePort struct {
	Name string `json:"name"`
	Port int32  `json:"port"`
}

type catalogTemplateView struct {
	ID             string                `json:"id"`
	Name           string                `json:"name"`
	Category       string                `json:"category"`
	Summary        string                `json:"summary"`
	Description    string                `json:"description"`
	DefaultVersion string                `json:"defaultVersion"`
	Versions       []string              `json:"versions"`
	RuntimeType    string                `json:"runtimeType"`
	Port           int32                 `json:"port"`
	ExtraPorts     []catalogRuntimePort  `json:"extraPorts,omitempty"`
	Volumes        []catalogVolumeView   `json:"volumes,omitempty"`
	Files          []catalogFileView     `json:"files,omitempty"`
	Variables      []catalogVariableView `json:"variables"`
	ResourceNote   string                `json:"resourceNote,omitempty"`
	Source         string                `json:"source,omitempty"`
	Enabled        bool                  `json:"enabled"`
	Revision       int64                 `json:"revision"`
}

type catalogDeployTemplateInput struct {
	WorkspaceID    string            `json:"workspaceId" jsonschema:"工作空间 ID"`
	Name           string            `json:"name" jsonschema:"应用名称（小写字母开头，仅小写字母/数字/连字符，最长30字符，创建后不可修改）"`
	TemplateID     string            `json:"templateId" jsonschema:"模板 ID，来自 catalog_list_templates"`
	Version        string            `json:"version,omitempty" jsonschema:"可选镜像版本；省略使用模板默认版本"`
	StorageSizeGib int64             `json:"storageSizeGib,omitempty" jsonschema:"可选数据卷大小 GiB（1～100）"`
	Overrides      map[string]string `json:"overrides,omitempty" jsonschema:"可选模板变量覆盖（仅限模板允许编辑的变量）"`
	IdempotencyKey string            `json:"idempotencyKey" jsonschema:"幂等键（1～128字节），相同键重试折叠为同一次部署"`
}

type appConnectionGetInput struct {
	WorkspaceID    string `json:"workspaceId" jsonschema:"工作空间 ID"`
	ApplicationID  string `json:"applicationId" jsonschema:"应用 ID"`
	EnvironmentID  string `json:"environmentId,omitempty" jsonschema:"可选部署环境 ID 或标识；省略使用默认环境"`
	DeploymentName string `json:"deploymentName,omitempty" jsonschema:"可选部署标识；省略使用默认部署 default"`
}

type catalogTemplateCreateInput struct {
	SpecText  string `json:"specText" jsonschema:"声明式模板 spec（JSON 或 YAML，1～64KiB，写入前做完整校验）"`
	Enabled   bool   `json:"enabled,omitempty" jsonschema:"是否立即可部署（默认 false）"`
	SortOrder int64  `json:"sortOrder,omitempty" jsonschema:"可选显示排序（正整数，缺省 100）"`
}

type catalogTemplateUpdateInput struct {
	TemplateID       string `json:"templateId" jsonschema:"模板 ID"`
	SpecText         string `json:"specText" jsonschema:"新的声明式模板 spec（JSON 或 YAML）；spec 内的 id 必须与 templateId 一致"`
	SortOrder        int64  `json:"sortOrder,omitempty" jsonschema:"可选显示排序（正整数；省略保持不变）"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"乐观锁：当前 revision"`
}

type catalogTemplateSetEnabledInput struct {
	TemplateID       string `json:"templateId" jsonschema:"模板 ID"`
	Enabled          bool   `json:"enabled" jsonschema:"true 启用 / false 停用"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"乐观锁：当前 revision"`
}

type catalogTemplateDeleteInput struct {
	TemplateID       string `json:"templateId" jsonschema:"模板 ID（仅自定义模板可删除）"`
	ExpectedRevision int64  `json:"expectedRevision" jsonschema:"乐观锁：当前 revision"`
}

// connectionFieldView is one user-facing row of the connection card.
type connectionFieldView struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Value     string `json:"value,omitempty"`
	Sensitive bool   `json:"sensitive"`
}

// appConnectionView is the non-sensitive connection card; sensitive variable
// values stay masked (empty) because MCP never reveals plaintext credentials.
type appConnectionView struct {
	WorkspaceID            string                `json:"workspaceId"`
	ApplicationID          string                `json:"applicationId"`
	EnvironmentID          string                `json:"environmentId,omitempty"`
	DeploymentName         string                `json:"deploymentName,omitempty"`
	TemplateID             string                `json:"templateId,omitempty"`
	TemplateName           string                `json:"templateName,omitempty"`
	TemplateImageTemplate  string                `json:"templateImageTemplate,omitempty"`
	TemplateDefaultVersion string                `json:"templateDefaultVersion,omitempty"`
	TemplateVersions       []string              `json:"templateVersions,omitempty"`
	RuntimeType            string                `json:"runtimeType,omitempty"`
	InternalHost           string                `json:"internalHost"`
	ShortHost              string                `json:"shortHost"`
	ServicePort            int32                 `json:"servicePort,omitempty"`
	ExtraPorts             []catalogRuntimePort  `json:"extraPorts,omitempty"`
	DefaultDomain          string                `json:"defaultDomain,omitempty"`
	ConnectionURL          string                `json:"connectionUrl,omitempty"`
	ConfigRevision         int64                 `json:"configRevision"`
	ConfigConfirmed        bool                  `json:"configConfirmed"`
	Deployed               bool                  `json:"deployed"`
	ObservedState          string                `json:"observedState"`
	SecretsRevealed        bool                  `json:"secretsRevealed"`
	Fields                 []connectionFieldView `json:"fields,omitempty"`
}

// derivedIdempotencyKey appends a stage suffix to the deploy idempotency key,
// keeping the result within the 128-byte limit accepted by the domains; overlong
// keys collapse to a hash so the suffix always survives.
func derivedIdempotencyKey(key, suffix string) string {
	if len(key)+len(suffix) <= 128 {
		return key + suffix
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16]) + suffix
}

func entryMessage(item catalogdomain.Entry) catalogTemplateView {
	t := item.Spec
	view := catalogTemplateView{ID: t.ID, Name: t.Name, Category: t.Category, Summary: t.Summary, Description: t.Description, DefaultVersion: t.DefaultVersion, Versions: t.Versions, RuntimeType: t.RuntimeType, Port: t.Port, ResourceNote: t.ResourceNote, Source: item.Source, Enabled: item.Enabled, Revision: item.Revision, Variables: make([]catalogVariableView, 0, len(t.Variables))}
	for _, extra := range t.ExtraPorts {
		view.ExtraPorts = append(view.ExtraPorts, catalogRuntimePort{Name: extra.Name, Port: extra.Port})
	}
	for _, volume := range t.Volumes {
		view.Volumes = append(view.Volumes, catalogVolumeView{Name: volume.Name, MountPath: volume.MountPath, DefaultSizeGiB: volume.DefaultSizeGiB})
	}
	for _, file := range t.Files {
		view.Files = append(view.Files, catalogFileView{Path: file.Path, Sensitive: file.Sensitive})
	}
	for _, variable := range t.Variables {
		view.Variables = append(view.Variables, catalogVariableView{Name: variable.Name, Label: variable.Label, DefaultValue: variable.DefaultValue, Sensitive: variable.Sensitive, Editable: variable.Editable, Description: variable.Description})
	}
	return view
}

func registerCatalogTools(server *sdk.Server, s scope) {
	if s.services.Catalog == nil {
		return
	}
	if s.services.Inventory == nil {
		return
	}
	typedTool(server, "catalog_list_templates", "列出应用模板目录（数据库、消息队列、存储、开源应用，含运营者自定义模板），可按分类过滤；已停用模板不会返回。", annotations(true, false, true, false), func(ctx context.Context, in catalogListTemplatesInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		switch in.Category {
		case "", catalog.CategoryDatabase, catalog.CategoryMQ, catalog.CategoryStorage, catalog.CategoryApp:
		default:
			return nil, toolError("INVALID_ARGUMENT", "分类只支持 DATABASE、MQ、STORAGE 或 APP")
		}
		entries, err := s.services.Catalog.List(ctx, s.caller(ctx), in.Category, false)
		if err != nil {
			return nil, failure(err)
		}
		out := make([]catalogTemplateView, 0, len(entries))
		for _, item := range entries {
			out = append(out, entryMessage(item))
		}
		return struct {
			Templates []catalogTemplateView `json:"templates"`
		}{out}, nil
	})
	typedTool(server, "catalog_deploy_template", "按内置模板一键部署应用：创建 TEMPLATE 应用、写入已确认运行配置并受理首次部署；相同幂等键重试折叠为同一次部署。", annotations(false, true, true, true), func(ctx context.Context, in catalogDeployTemplateInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validID(in.WorkspaceID) || in.Name == "" || !validKey(in.IdempotencyKey) {
			return nil, toolError("INVALID_ARGUMENT", "工作空间 ID、应用名称或幂等键无效")
		}
		// Template specs live in the DB-backed catalog; a disabled template
		// cannot be newly deployed by anyone (deployed applications keep
		// rendering their snapshot through app_connection_get).
		item, found, err := s.services.Catalog.Lookup(ctx, in.TemplateID)
		if err != nil {
			return nil, failure(err)
		}
		if !found || !item.Enabled {
			return nil, toolError("INVALID_ARGUMENT", "模板不存在或已停用，请先通过 catalog_list_templates 查询")
		}
		caller := s.caller(ctx)
		for _, required := range []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppManage, authscope.ScopeAppConfig, authscope.ScopeAppDeploy} {
			if !caller.HasScope(required) {
				return nil, failure(authorization.ScopeDeniedError{Required: required})
			}
		}
		template := item.Spec
		workspaceSlug, err := s.services.Workspaces.Slug(ctx, s.caller(ctx), in.WorkspaceID)
		if err != nil {
			return nil, failure(err)
		}
		app, err := s.services.Applications.Create(ctx, s.caller(ctx), in.WorkspaceID, application.CreateInput{
			Name: in.Name, DeployMode: model.DeployModeTemplate, TemplateID: template.ID,
			IdempotencyKey: derivedIdempotencyKey(in.IdempotencyKey, ":app"),
		})
		if err != nil {
			return nil, failure(err)
		}
		baseDomain, err := s.services.Inventory.CurrentBaseDomain(ctx)
		if err != nil {
			return nil, failure(err)
		}
		internalHost := catalog.InternalHostForEnv(app.Name, app.EnvironmentSlug, workspaceSlug)
		defaultDomain := ""
		if template.RuntimeType == runtimeconfig.TypeHTTP && (app.DefaultDomain != "" || (baseDomain != "" && app.AddressSuffix != "")) {
			defaultDomain = app.DefaultDomain
			if defaultDomain == "" {
				defaultDomain = app.Name + "-" + app.AddressSuffix + "." + baseDomain
			}
		}
		// BuildDeployConfig is deterministic for image ref, volumes and
		// resources; freshly generated secrets are only persisted on the first
		// attempt, so an idempotent retry reuses the stored config verbatim.
		built, err := catalog.BuildDeployConfig(template, catalog.DeployOptions{
			Version: in.Version, StorageSizeGiB: in.StorageSizeGib, Overrides: in.Overrides,
			InternalHost: internalHost, DefaultDomain: defaultDomain,
		}, nil)
		if err != nil {
			return nil, toolError("INVALID_ARGUMENT", err.Error())
		}
		config, err := s.services.RuntimeConfigs.Get(ctx, s.caller(ctx), app.WorkspaceID, app.ID)
		if err != nil {
			return nil, failure(err)
		}
		if config.Revision == 0 {
			input := built.RuntimeInput
			input.ExpectedRevision = 0
			input.IdempotencyKey = derivedIdempotencyKey(in.IdempotencyKey, ":cfg")
			config, err = s.services.RuntimeConfigs.Save(ctx, s.caller(ctx), app.WorkspaceID, app.ID, input)
			if err != nil {
				return nil, failure(err)
			}
		}
		placement, err := s.services.Inventory.ResolveRuntime(ctx, s.caller(ctx), app.WorkspaceID, app.ID, 0)
		if err != nil {
			return nil, failure(err)
		}
		status, err := s.services.Deployments.GetStatus(ctx, s.caller(ctx), app.WorkspaceID, app.ID)
		if err != nil {
			return nil, failure(err)
		}
		result, err := s.services.Deployments.CreateDeployment(ctx, s.caller(ctx), app.WorkspaceID, app.ID, deployment.CreateInput{
			ImageRef: built.ImageRef, RuntimeConfigRevision: config.Revision,
			ExpectedPolicyRevision: placement.PolicyRevision,
			Expected:               deployment.Expected{Generation: status.Generation, ServingReleaseID: status.ServingReleaseID, ConfigRevision: config.Revision},
			IdempotencyKey:         derivedIdempotencyKey(in.IdempotencyKey, ":dep"),
		})
		if err != nil {
			return nil, failure(err)
		}
		return struct {
			Application application.View     `json:"application"`
			Operation   deployment.Operation `json:"operation"`
		}{app, result.Operation}, nil
	})
	typedTool(server, "app_connection_get", "读取应用连接信息（内网域名、服务端口、附加端口与默认域名）；敏感凭据保持掩码，明文只能经控制台审计揭示流程获取。", annotations(true, false, true, false), func(ctx context.Context, in appConnectionGetInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if !validApp(appTarget{WorkspaceID: in.WorkspaceID, ApplicationID: in.ApplicationID}) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位无效")
		}
		deploymentSlug := naming.NormalizeDeploymentSlug(in.DeploymentName)
		if !naming.ValidDeploymentSlug(deploymentSlug) {
			return nil, toolError("INVALID_ARGUMENT", "部署标识无效")
		}
		config, envID, err := s.services.RuntimeConfigs.GetForSlot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.EnvironmentID, deploymentSlug)
		if err != nil {
			return nil, failure(err)
		}
		app, err := s.services.Applications.Get(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, "")
		if err != nil {
			return nil, failure(err)
		}
		if !slices.Contains(app.Capabilities, "runtime:read") {
			return nil, failure(authorization.ErrDenied)
		}
		workspaceSlug, err := s.services.Workspaces.Slug(ctx, s.caller(ctx), in.WorkspaceID)
		if err != nil {
			return nil, failure(err)
		}
		slots, err := s.services.Applications.ListDeployments(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, envID)
		if err != nil {
			return nil, failure(err)
		}
		var (
			slot  application.AppDeploymentView
			found bool
		)
		for _, candidate := range slots {
			if candidate.Slug == deploymentSlug {
				slot = candidate
				found = true
				break
			}
		}
		if !found {
			return nil, failure(authorization.ErrNotFound)
		}
		internalHost := slot.InternalHost
		if internalHost == "" {
			internalHost = catalog.InternalHostFor(app.Name, slot.Slug, slot.EnvironmentSlug, workspaceSlug)
		}
		observedState := slot.ObservedState
		if observedState == "" {
			observedState = "NOT_DEPLOYED"
		}
		deployed := slot.HasDeployment()
		view := appConnectionView{
			WorkspaceID:     app.WorkspaceID,
			ApplicationID:   app.ID,
			EnvironmentID:   slot.EnvironmentID,
			DeploymentName:  slot.Slug,
			TemplateID:      app.TemplateID,
			InternalHost:    internalHost,
			ShortHost:       catalog.ShortHostFor(app.Name, slot.Slug),
			ConfigRevision:  config.Revision,
			ConfigConfirmed: config.Confirmed,
			Deployed:        deployed,
			ObservedState:   observedState,
		}
		if config.Revision > 0 {
			view.RuntimeType = config.Type
			view.ServicePort = config.Port
			for _, extra := range config.ExtraPorts {
				view.ExtraPorts = append(view.ExtraPorts, catalogRuntimePort{Name: extra.Name, Port: extra.Port})
			}
			if config.Type == runtimeconfig.TypeHTTP {
				view.DefaultDomain = slot.DefaultDomain
			}
		}
		if deployed && config.Revision > 0 {
			if config.Type == runtimeconfig.TypeTCP {
				view.ConnectionURL = fmt.Sprintf("%s:%d", view.InternalHost, config.Port)
			} else if config.Type == runtimeconfig.TypeHTTP && view.DefaultDomain != "" {
				view.ConnectionURL = "https://" + view.DefaultDomain
			}
		}
		if app.TemplateID != "" {
			item, tplFound, err := s.services.Catalog.Lookup(ctx, app.TemplateID)
			if err != nil {
				return nil, failure(err)
			}
			if tplFound {
				view.TemplateName = item.Spec.Name
				view.TemplateImageTemplate = item.Spec.ImageTemplate
				view.TemplateDefaultVersion = item.Spec.DefaultVersion
				view.TemplateVersions = slices.Clone(item.Spec.Versions)
				if deployed && config.Revision > 0 {
					vars := make(map[string]string, len(config.Variables))
					for _, variable := range config.Variables {
						vars[variable.Name] = variable.Value
					}
					info := catalog.RenderConnection(item.Spec, view.InternalHost, config.Port, view.DefaultDomain, vars, false)
					view.ConnectionURL = info.ConnectionURL
					view.SecretsRevealed = info.SecretsRevealed
					for _, field := range info.Fields {
						view.Fields = append(view.Fields, connectionFieldView{Name: field.Name, Label: field.Label, Value: field.Value, Sensitive: field.Sensitive})
					}
				}
			}
		}
		return view, nil
	})

	// The four admin tools below manage the catalog itself; instance-admin
	// authorization and optimistic revision checks live in the domain service.
	typedTool(server, "catalog_template_create", "创建自定义应用模板（实例管理员）：声明式 spec 支持 JSON 或 YAML，写入前做完整校验（含可部署性）。", annotations(false, false, false, false), func(ctx context.Context, in catalogTemplateCreateInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		item, err := s.services.Catalog.Create(ctx, s.caller(ctx), in.SpecText, in.Enabled, int32(in.SortOrder))
		if err != nil {
			return nil, failure(err)
		}
		return entryMessage(item), nil
	})
	typedTool(server, "catalog_template_update", "更新模板（实例管理员）：替换声明式 spec 与展示字段，模板 ID 不可修改，需携带 expectedRevision 乐观锁。", annotations(false, false, false, false), func(ctx context.Context, in catalogTemplateUpdateInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		item, err := s.services.Catalog.Update(ctx, s.caller(ctx), in.TemplateID, in.SpecText, int32(in.SortOrder), in.ExpectedRevision)
		if err != nil {
			return nil, failure(err)
		}
		return entryMessage(item), nil
	})
	typedTool(server, "catalog_template_set_enabled", "启用或停用模板（实例管理员）：停用后新部署立即被拒绝，已部署应用不受影响，需携带 expectedRevision。", annotations(false, false, false, false), func(ctx context.Context, in catalogTemplateSetEnabledInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		item, err := s.services.Catalog.SetEnabled(ctx, s.caller(ctx), in.TemplateID, in.Enabled, in.ExpectedRevision)
		if err != nil {
			return nil, failure(err)
		}
		return entryMessage(item), nil
	})
	typedTool(server, "catalog_template_delete", "删除自定义模板（实例管理员）：内置模板不可删除（只能停用或重置），需携带 expectedRevision。", annotations(false, true, false, false), func(ctx context.Context, in catalogTemplateDeleteInput) (any, *sdk.CallToolResult) {
		if err := s.checkAuth(ctx); err != nil {
			return nil, err
		}
		if err := s.services.Catalog.Delete(ctx, s.caller(ctx), in.TemplateID, in.ExpectedRevision); err != nil {
			return nil, failure(err)
		}
		return struct {
			Deleted bool `json:"deleted"`
		}{true}, nil
	})
}

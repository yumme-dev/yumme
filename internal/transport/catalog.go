package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"go.uber.org/zap"
)

// CatalogDeps 只声明目录服务需要的领域依赖；传输层只编排领域服务，不直接查询数据库表。
// Catalog 为空时（未装配数据库目录服务的隔离测试）回退到内置模板注册表。
type CatalogDeps struct {
	Workspaces     *workspace.Service
	Applications   *application.Service
	RuntimeConfigs *runtimeconfigdomain.Service
	Deployments    *deployment.Service
	Inventory      *inventory.Service
	Catalog        *catalogdomain.Service
}

// CatalogHandler exposes the built-in template catalog: listing templates,
// one-click template deployment as a unified TEMPLATE application, and the
// application connection card. Plaintext credentials only leave the control
// plane through RevealApplicationConnection, which requires config:write and
// records the application.connection.reveal audit event.
type CatalogHandler struct {
	deps CatalogDeps
	Log  *zap.Logger
}

func NewCatalogHandler(deps CatalogDeps, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewCatalogServiceHandler(&CatalogHandler{deps: deps, Log: log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func catalogError(log *zap.Logger, err error) error {
	if errors.Is(err, deployment.ErrNotReady) || errors.Is(err, inventory.ErrNotReady) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return RPCError(log, err)
}

// catalogSubKey appends a stage suffix to the deploy idempotency key so each
// stage (application create, config save, deployment) owns its own idempotency
// namespace; overlong keys collapse to a hash so the suffix always survives
// within the 128-byte limit enforced by the domains.
func catalogSubKey(key, suffix string) string {
	if len(key)+len(suffix) <= 128 {
		return key + suffix
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16]) + suffix
}

// catalogProbeMessage maps a runtimeconfig probe onto the shared proto probe.
func catalogProbeMessage(probe runtimeconfig.Probe) *platformv1.RuntimeProbe {
	return &platformv1.RuntimeProbe{
		Path:                probe.Path,
		InitialDelaySeconds: probe.InitialDelaySeconds,
		PeriodSeconds:       probe.PeriodSeconds,
		TimeoutSeconds:      probe.TimeoutSeconds,
		FailureThreshold:    probe.FailureThreshold,
		Readiness:           probeOverrideMessage(probe.Readiness),
		Liveness:            probeOverrideMessage(probe.Liveness),
		Startup:             probeOverrideMessage(probe.Startup),
	}
}

// builtinEntry wraps a registry template into the catalog entry view; used
// only when the DB-backed catalog service is not wired (isolated handler
// tests). Registry templates are validated at startup, so marshalling the
// canonical spec JSON cannot fail.
func builtinEntry(t catalog.Template) catalogdomain.Entry {
	data, _ := catalog.MarshalSpecJSON(t)
	return catalogdomain.Entry{ID: t.ID, Slug: t.ID, Source: catalogdomain.SourceBuiltin, Enabled: true, Revision: 1, Spec: t, SpecJSON: string(data)}
}

// catalogEntryMessage assembles the full proto template from one catalog
// entry: the declarative spec fields, the row state (source/enabled/revision/
// sort order) and the canonical spec JSON for admin round-trips.
func catalogEntryMessage(item catalogdomain.Entry) *platformv1.CatalogTemplate {
	t := item.Spec
	message := &platformv1.CatalogTemplate{Id: t.ID, Name: t.Name, Category: t.Category, Summary: t.Summary, Description: t.Description, DefaultVersion: t.DefaultVersion, Versions: t.Versions, RuntimeType: t.RuntimeType, Port: t.Port, ResourceNote: t.ResourceNote,
		DefaultResources: &platformv1.RuntimeResources{CpuRequestMilli: t.DefaultResources.CPURequestMilli, CpuLimitMilli: t.DefaultResources.CPULimitMilli, MemoryRequestMib: t.DefaultResources.MemoryRequestMiB, MemoryLimitMib: t.DefaultResources.MemoryLimitMiB},
		Source:           item.Source, Enabled: item.Enabled, Revision: item.Revision, ImageTemplate: t.ImageTemplate, ConnectionTemplate: t.ConnectionTemplate, Command: t.Command, Args: t.Args, Probe: catalogProbeMessage(t.Probe), SpecJson: item.SpecJSON, UpdatedAt: timestamp(item.UpdatedAt), SortOrder: item.SortOrder}
	if t.Backup != nil {
		message.BackupEngine = t.Backup.Engine
	}
	for _, extra := range t.ExtraPorts {
		message.ExtraPorts = append(message.ExtraPorts, &platformv1.RuntimePort{Name: extra.Name, Port: extra.Port})
	}
	for _, volume := range t.Volumes {
		message.Volumes = append(message.Volumes, &platformv1.TemplateVolumeSpec{Name: volume.Name, MountPath: volume.MountPath, DefaultSizeGib: volume.DefaultSizeGiB})
	}
	for _, variable := range t.Variables {
		message.Variables = append(message.Variables, &platformv1.TemplateVariableSpec{Name: variable.Name, Label: variable.Label, DefaultValue: variable.DefaultValue, Sensitive: variable.Sensitive, AutoGenerate: variable.AutoGenerate, Editable: variable.Editable, Description: variable.Description})
	}
	return message
}

// catalogTemplateMessage keeps the builtin-only projection used when the
// DB-backed catalog service is absent; production paths always carry entries.
func catalogTemplateMessage(t catalog.Template) *platformv1.CatalogTemplate {
	return catalogEntryMessage(builtinEntry(t))
}

func catalogOperationMessage(o deployment.Operation) *platformv1.DeploymentOperation {
	return &platformv1.DeploymentOperation{Id: o.ID, WorkspaceId: o.WorkspaceID, ApplicationId: o.ApplicationID, ReleaseId: o.ReleaseID, Generation: o.Generation, Action: o.Action, State: o.State, Active: o.Active, ActorId: o.ActorID, ErrorCode: o.ErrorCode, RecoveryOf: o.RecoveryOf, CreatedAt: timestamp(o.CreatedAt), FinishedAt: optionalTimestamp(o.FinishedAt)}
}

func catalogRuntimePorts(ports []runtimeconfig.ExtraPort) []*platformv1.RuntimePort {
	out := make([]*platformv1.RuntimePort, 0, len(ports))
	for _, extra := range ports {
		out = append(out, &platformv1.RuntimePort{Name: extra.Name, Port: extra.Port})
	}
	return out
}

// connectionMessage assembles the connection card from the runtime config view
// and (for template applications) the rendered template connection template.
// Template specs resolve through the DB-backed catalog service (falling back
// to the builtin registry only when it is not wired), so cards keep rendering
// after a template is disabled or edited.
// When reveal is false, sensitive values stay masked; when reveal is true the
// caller must have obtained the plaintext values through the audited reveal.
func connectionMessage(ctx context.Context, catalogService *catalogdomain.Service, app application.View, ws workspace.View, cfg runtimeconfig.View, baseDomain string, reveal bool, vars map[string]string) (*platformv1.ApplicationConnection, error) {
	message := &platformv1.ApplicationConnection{WorkspaceId: app.WorkspaceID, ApplicationId: app.ID, TemplateId: app.TemplateID, RuntimeType: cfg.Type, InternalHost: catalog.InternalHost(app.Name, ws.Slug), ShortHost: catalog.ShortHost(app.Name), ServicePort: cfg.Port, SecretsRevealed: reveal}
	if baseDomain != "" && app.AddressSuffix != "" && cfg.Type == runtimeconfig.TypeHTTP {
		message.DefaultDomain = app.Name + "-" + app.AddressSuffix + "." + baseDomain
	}
	message.ExtraPorts = catalogRuntimePorts(cfg.ExtraPorts)
	switch cfg.Type {
	case runtimeconfig.TypeTCP:
		message.ConnectionUrl = fmt.Sprintf("%s:%d", message.InternalHost, cfg.Port)
	case runtimeconfig.TypeHTTP:
		if message.DefaultDomain != "" {
			message.ConnectionUrl = "https://" + message.DefaultDomain
		}
	}
	if app.TemplateID != "" {
		item, found := catalogdomain.Entry{}, false
		if catalogService != nil {
			resolved, lookupFound, lookupErr := catalogService.Lookup(ctx, app.TemplateID)
			if lookupErr != nil {
				return nil, lookupErr
			}
			item, found = resolved, lookupFound
		} else if template, ok := catalog.Get(app.TemplateID); ok {
			item, found = builtinEntry(template), true
		}
		if found {
			message.TemplateName = item.Spec.Name
			info := catalog.RenderConnection(item.Spec, message.InternalHost, cfg.Port, message.DefaultDomain, vars, reveal)
			message.ConnectionUrl = info.ConnectionURL
			message.SecretsRevealed = info.SecretsRevealed
			for _, field := range info.Fields {
				message.Fields = append(message.Fields, &platformv1.ConnectionCredential{Name: field.Name, Label: field.Label, Value: field.Value, Sensitive: field.Sensitive})
			}
		}
	} else if reveal {
		// Non-template applications have no template connection card; revealed
		// runtime variables are surfaced as credential fields so operators can
		// still read the configured values after the audited reveal.
		for _, variable := range cfg.Variables {
			message.Fields = append(message.Fields, &platformv1.ConnectionCredential{Name: variable.Name, Label: variable.Name, Value: vars[variable.Name], Sensitive: variable.Sensitive})
		}
	}
	return message, nil
}

// resolveConnection loads the app, workspace, latest runtime config and base
// domain, then renders the connection card. GetApplicationConnection passes the
// masked config variables (sensitive values empty); the reveal path passes the
// decrypted values and requires config:write plus the audit event upstream.
func (h *CatalogHandler) resolveConnection(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, reveal bool, vars map[string]string, cfg runtimeconfig.View) (*platformv1.ApplicationConnection, error) {
	app, err := h.deps.Applications.Get(ctx, p, workspaceID, applicationID, "")
	if err != nil {
		return nil, err
	}
	if !slices.Contains(app.Capabilities, "runtime:read") {
		return nil, authorization.ErrDenied
	}
	ws, err := h.deps.Workspaces.Get(ctx, p, workspaceID, "")
	if err != nil {
		return nil, err
	}
	baseDomain, err := h.deps.Inventory.CurrentBaseDomain(ctx)
	if err != nil {
		return nil, err
	}
	return connectionMessage(ctx, h.deps.Catalog, app, ws, cfg, baseDomain, reveal, vars)
}

func (h *CatalogHandler) ListTemplates(ctx context.Context, req *connect.Request[platformv1.ListTemplatesRequest]) (*connect.Response[platformv1.ListTemplatesResponse], error) {
	p, authErr := authorization.FromContext(ctx)
	if authErr != nil {
		return nil, RPCError(h.Log, authErr)
	}
	switch req.Msg.Category {
	case "", catalog.CategoryDatabase, catalog.CategoryMQ, catalog.CategoryStorage, catalog.CategoryApp:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("分类只支持 DATABASE、MQ、STORAGE 或 APP"))
	}
	response := &platformv1.ListTemplatesResponse{}
	if h.deps.Catalog != nil {
		// The DB-backed catalog filters disabled entries for non-admins itself
		// and keeps the stable sort order.
		entries, err := h.deps.Catalog.List(ctx, p, req.Msg.Category, req.Msg.IncludeDisabled)
		if err != nil {
			return nil, catalogError(h.Log, err)
		}
		for _, item := range entries {
			response.Templates = append(response.Templates, catalogEntryMessage(item))
		}
		return connect.NewResponse(response), nil
	}
	for _, template := range catalog.List(req.Msg.Category) {
		response.Templates = append(response.Templates, catalogTemplateMessage(template))
	}
	return connect.NewResponse(response), nil
}

// DeployTemplate performs the four-step one-click deployment: create the
// TEMPLATE application, persist the confirmed runtime config rendered from the
// template, then preview and accept the first direct-image deployment. Each
// stage carries its own idempotency key derived from the request key, so a
// retry of the same request folds onto the original application, config and
// operation instead of creating duplicates.
func (h *CatalogHandler) DeployTemplate(ctx context.Context, req *connect.Request[platformv1.DeployTemplateRequest]) (*connect.Response[platformv1.DeployTemplateResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	msg := req.Msg
	if strings.TrimSpace(msg.WorkspaceId) == "" || strings.TrimSpace(msg.Name) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("必须提供工作空间 ID 与应用名称"))
	}
	key := msg.IdempotencyKey
	if key == "" || key != strings.TrimSpace(key) || len(key) > 128 || !utf8.ValidString(key) || strings.ContainsAny(key, "\x00\r\n") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("必须提供1～128字节的幂等键"))
	}
	// Template specs live in the DB-backed catalog; a disabled template cannot
	// be newly deployed by anyone (deployed applications keep their snapshot).
	var template catalog.Template
	if h.deps.Catalog != nil {
		item, found, err := h.deps.Catalog.Lookup(ctx, msg.TemplateId)
		if err != nil {
			return nil, catalogError(h.Log, err)
		}
		if !found || !item.Enabled {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("模板不存在或已停用"))
		}
		template = item.Spec
	} else {
		resolved, ok := catalog.Get(msg.TemplateId)
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("模板不存在"))
		}
		template = resolved
	}
	ws, err := h.deps.Workspaces.Get(ctx, p, msg.WorkspaceId, "")
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	// Step 1: the unified TEMPLATE application; created idempotently so the
	// retry path reuses the original application (with its address suffix).
	app, err := h.deps.Applications.Create(ctx, p, msg.WorkspaceId, application.CreateInput{Name: msg.Name, DeployMode: model.DeployModeTemplate, TemplateID: template.ID, IdempotencyKey: catalogSubKey(key, ":app")})
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	baseDomain, err := h.deps.Inventory.CurrentBaseDomain(ctx)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	internalHost := catalog.InternalHost(app.Name, ws.Slug)
	defaultDomain := ""
	if template.RuntimeType == runtimeconfig.TypeHTTP && baseDomain != "" && app.AddressSuffix != "" {
		defaultDomain = app.Name + "-" + app.AddressSuffix + "." + baseDomain
	}
	// BuildDeployConfig is deterministic for the image reference, volumes and
	// resources; freshly generated secrets are only persisted on the first
	// attempt, so an idempotent retry reuses the stored config verbatim.
	built, err := catalog.BuildDeployConfig(template, catalog.DeployOptions{Version: msg.Version, StorageSizeGiB: msg.StorageSizeGib, CPULimitMilli: msg.CpuLimitMilli, MemoryLimitMiB: msg.MemoryLimitMib, Overrides: msg.Overrides, InternalHost: internalHost, DefaultDomain: defaultDomain}, nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// Step 2: persist the confirmed runtime config on the first attempt; on a
	// retry the saved revision (already holding the original secrets) wins.
	cfg, err := h.deps.RuntimeConfigs.Get(ctx, p, app.WorkspaceID, app.ID)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	if cfg.Revision == 0 {
		input := built.RuntimeInput
		input.ExpectedRevision = 0
		input.IdempotencyKey = catalogSubKey(key, ":cfg")
		cfg, err = h.deps.RuntimeConfigs.Save(ctx, p, app.WorkspaceID, app.ID, input)
		if err != nil {
			return nil, catalogError(h.Log, err)
		}
	}
	// Step 3: preview resolves the frozen placement and fails cleanly (e.g. no
	// qualified node yet) while the created application and config stay
	// inspectable; the accepted deployment then revalidates under the app lock.
	policy, err := h.deps.Inventory.ResolveRuntime(ctx, p, app.WorkspaceID, app.ID, 0)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	status, err := h.deps.Deployments.GetStatus(ctx, p, app.WorkspaceID, app.ID)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	expected := deployment.Expected{Generation: status.Generation, ServingReleaseID: status.ServingReleaseID, ConfigRevision: cfg.Revision}
	deployInput := deployment.CreateInput{ImageRef: built.ImageRef, RuntimeConfigRevision: cfg.Revision, ExpectedPolicyRevision: policy.PolicyRevision, Expected: expected}
	if _, err = h.deps.Deployments.Preview(ctx, p, app.WorkspaceID, app.ID, deployInput, ""); err != nil {
		return nil, catalogError(h.Log, err)
	}
	// Step 4: accept the first deployment with its own idempotency key.
	result, err := h.deps.Deployments.CreateDeployment(ctx, p, app.WorkspaceID, app.ID, deployment.CreateInput{ImageRef: built.ImageRef, RuntimeConfigRevision: cfg.Revision, ExpectedPolicyRevision: policy.PolicyRevision, Expected: expected, IdempotencyKey: catalogSubKey(key, ":dep")})
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeployTemplateResponse{Application: applicationMessage(app), Operation: catalogOperationMessage(result.Operation)}), nil
}

func (h *CatalogHandler) GetApplicationConnection(ctx context.Context, req *connect.Request[platformv1.GetApplicationConnectionRequest]) (*connect.Response[platformv1.GetApplicationConnectionResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	// RuntimeConfigs.Get enforces config:read; sensitive variables stay masked.
	cfg, err := h.deps.RuntimeConfigs.Get(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	vars := make(map[string]string, len(cfg.Variables))
	for _, variable := range cfg.Variables {
		vars[variable.Name] = variable.Value
	}
	connection, err := h.resolveConnection(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, false, vars, cfg)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetApplicationConnectionResponse{Connection: connection}), nil
}

func (h *CatalogHandler) RevealApplicationConnection(ctx context.Context, req *connect.Request[platformv1.RevealApplicationConnectionRequest]) (*connect.Response[platformv1.RevealApplicationConnectionResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	// RevealLatestVariables enforces config:write and records the
	// application.connection.reveal audit event before any plaintext returns.
	cfg, vars, err := h.deps.RuntimeConfigs.RevealLatestVariables(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	connection, err := h.resolveConnection(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, true, vars, cfg)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RevealApplicationConnectionResponse{Connection: connection}), nil
}

// The five admin RPCs below manage the DB-backed catalog itself. Authorization
// (instance admin) and optimistic revision checks live in the domain service;
// failures map through catalogError to InvalidArgument / Aborted / NotFound.

func (h *CatalogHandler) GetTemplate(ctx context.Context, req *connect.Request[platformv1.GetTemplateRequest]) (*connect.Response[platformv1.GetTemplateResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if h.deps.Catalog == nil {
		if template, ok := catalog.Get(req.Msg.TemplateId); ok {
			return connect.NewResponse(&platformv1.GetTemplateResponse{Template: catalogTemplateMessage(template)}), nil
		}
		return nil, connect.NewError(connect.CodeNotFound, authorization.ErrNotFound)
	}
	item, err := h.deps.Catalog.Get(ctx, p, req.Msg.TemplateId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) CreateTemplate(ctx context.Context, req *connect.Request[platformv1.CreateTemplateRequest]) (*connect.Response[platformv1.CreateTemplateResponse], error) {
	if h.deps.Catalog == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	item, err := h.deps.Catalog.Create(ctx, p, req.Msg.SpecText, req.Msg.Enabled, req.Msg.SortOrder)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) UpdateTemplate(ctx context.Context, req *connect.Request[platformv1.UpdateTemplateRequest]) (*connect.Response[platformv1.UpdateTemplateResponse], error) {
	if h.deps.Catalog == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	item, err := h.deps.Catalog.Update(ctx, p, req.Msg.TemplateId, req.Msg.SpecText, req.Msg.SortOrder, req.Msg.ExpectedRevision)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpdateTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) SetTemplateEnabled(ctx context.Context, req *connect.Request[platformv1.SetTemplateEnabledRequest]) (*connect.Response[platformv1.SetTemplateEnabledResponse], error) {
	if h.deps.Catalog == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	item, err := h.deps.Catalog.SetEnabled(ctx, p, req.Msg.TemplateId, req.Msg.Enabled, req.Msg.ExpectedRevision)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SetTemplateEnabledResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) DeleteTemplate(ctx context.Context, req *connect.Request[platformv1.DeleteTemplateRequest]) (*connect.Response[platformv1.DeleteTemplateResponse], error) {
	if h.deps.Catalog == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.deps.Catalog.Delete(ctx, p, req.Msg.TemplateId, req.Msg.ExpectedRevision); err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteTemplateResponse{}), nil
}

func (h *CatalogHandler) ResetBuiltinTemplate(ctx context.Context, req *connect.Request[platformv1.ResetBuiltinTemplateRequest]) (*connect.Response[platformv1.ResetBuiltinTemplateResponse], error) {
	if h.deps.Catalog == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	item, err := h.deps.Catalog.ResetBuiltin(ctx, p, req.Msg.TemplateId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ResetBuiltinTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

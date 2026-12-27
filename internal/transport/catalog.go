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
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"go.uber.org/zap"
)

// CatalogDeps 只声明目录服务需要的领域依赖；传输层只编排领域服务，不直接查询数据库表。
type CatalogDeps struct {
	Workspaces     *workspace.Service
	Applications   *application.Service
	RuntimeConfigs *runtimeconfigdomain.Service
	Deployments    *deployment.Service
	Inventory      *inventory.Service
	Catalog        *catalogdomain.Service
}

// CatalogHandler exposes the database template catalog: listing templates,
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

func (h *CatalogHandler) principal(ctx context.Context) (authorization.Principal, error) {
	if h.deps.Catalog == nil {
		return authorization.Principal{}, connect.NewError(connect.CodeUnavailable, errors.New("目录服务未装配"))
	}
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return p, RPCError(h.Log, err)
	}
	return p, nil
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
	for _, file := range t.Files {
		// Omit default content of sensitive files from template summary views.
		content := file.Content
		if file.Sensitive {
			content = ""
		}
		message.Files = append(message.Files, &platformv1.TemplateFileSpec{Path: file.Path, Content: content, Sensitive: file.Sensitive})
	}
	for _, variable := range t.Variables {
		message.Variables = append(message.Variables, &platformv1.TemplateVariableSpec{Name: variable.Name, Label: variable.Label, DefaultValue: variable.DefaultValue, Sensitive: variable.Sensitive, AutoGenerate: variable.AutoGenerate, Editable: variable.Editable, Description: variable.Description})
	}
	return message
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

func (h *CatalogHandler) findDeploymentSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string) (application.AppDeploymentView, error) {
	normalized := naming.NormalizeDeploymentSlug(deploymentSlug)
	if !naming.ValidDeploymentSlug(normalized) {
		return application.AppDeploymentView{}, fmt.Errorf("%w: 部署标识无效", authorization.ErrInvalid)
	}
	slots, err := h.deps.Applications.ListDeployments(ctx, p, workspaceID, applicationID, envIDOrSlug)
	if err != nil {
		return application.AppDeploymentView{}, err
	}
	for _, slot := range slots {
		if slot.Slug == normalized {
			return slot, nil
		}
	}
	return application.AppDeploymentView{}, authorization.ErrNotFound
}

// connectionMessage assembles the connection card from the deployment slot,
// its runtime config view and (for template applications) the template catalog
// entry. Connection cards keep rendering template metadata even after the
// template has been disabled. Unpublished or unconfigured slots never return
// live connection URLs or credential fields; sensitive values stay masked
// unless reveal is true (audited upstream).
func connectionMessage(ctx context.Context, catalogService *catalogdomain.Service, app application.View, ws workspace.View, slot application.AppDeploymentView, cfg runtimeconfig.View, reveal bool, vars map[string]string) (*platformv1.ApplicationConnection, error) {
	internalHost := slot.InternalHost
	if internalHost == "" {
		internalHost = catalog.InternalHostFor(app.Name, slot.Slug, slot.EnvironmentSlug, ws.Slug)
	}
	shortHost := catalog.ShortHostFor(app.Name, slot.Slug)
	observedState := slot.ObservedState
	if observedState == "" {
		observedState = "NOT_DEPLOYED"
	}
	deployed := slot.HasDeployment()
	message := &platformv1.ApplicationConnection{
		WorkspaceId:     app.WorkspaceID,
		ApplicationId:   app.ID,
		EnvironmentId:   slot.EnvironmentID,
		DeploymentName:  slot.Slug,
		TemplateId:      app.TemplateID,
		InternalHost:    internalHost,
		ShortHost:       shortHost,
		ConfigRevision:  cfg.Revision,
		ConfigConfirmed: cfg.Confirmed,
		Deployed:        deployed,
		ObservedState:   observedState,
		SecretsRevealed: false,
	}
	if cfg.Revision > 0 {
		message.RuntimeType = cfg.Type
		message.ServicePort = cfg.Port
		message.ExtraPorts = catalogRuntimePorts(cfg.ExtraPorts)
		if cfg.Type == runtimeconfig.TypeHTTP {
			message.DefaultDomain = slot.DefaultDomain
		}
	}
	if deployed && cfg.Revision > 0 {
		switch cfg.Type {
		case runtimeconfig.TypeTCP:
			message.ConnectionUrl = fmt.Sprintf("%s:%d", message.InternalHost, cfg.Port)
		case runtimeconfig.TypeHTTP:
			if message.DefaultDomain != "" {
				message.ConnectionUrl = "https://" + message.DefaultDomain
			}
		}
	}
	if app.TemplateID != "" {
		item, found, err := catalogService.Lookup(ctx, app.TemplateID)
		if err != nil {
			return nil, err
		}
		if found {
			message.TemplateName = item.Spec.Name
			message.TemplateImageTemplate = item.Spec.ImageTemplate
			message.TemplateDefaultVersion = item.Spec.DefaultVersion
			message.TemplateVersions = slices.Clone(item.Spec.Versions)
			if deployed && cfg.Revision > 0 {
				info := catalog.RenderConnection(item.Spec, message.InternalHost, cfg.Port, message.DefaultDomain, vars, reveal)
				message.ConnectionUrl = info.ConnectionURL
				message.SecretsRevealed = info.SecretsRevealed
				for _, field := range info.Fields {
					message.Fields = append(message.Fields, &platformv1.ConnectionCredential{Name: field.Name, Label: field.Label, Value: field.Value, Sensitive: field.Sensitive})
				}
			}
		}
	} else if deployed && cfg.Revision > 0 && reveal {
		// Non-template applications have no template connection card; revealed
		// runtime variables are surfaced as credential fields so operators can
		// still read the configured values after the audited reveal.
		message.SecretsRevealed = true
		for _, variable := range cfg.Variables {
			message.Fields = append(message.Fields, &platformv1.ConnectionCredential{Name: variable.Name, Label: variable.Name, Value: vars[variable.Name], Sensitive: variable.Sensitive})
		}
	}
	return message, nil
}

func (h *CatalogHandler) ListTemplates(ctx context.Context, req *connect.Request[platformv1.ListTemplatesRequest]) (*connect.Response[platformv1.ListTemplatesResponse], error) {
	p, authErr := h.principal(ctx)
	if authErr != nil {
		return nil, authErr
	}
	switch req.Msg.Category {
	case "", catalog.CategoryDatabase, catalog.CategoryMQ, catalog.CategoryStorage, catalog.CategoryApp:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("分类只支持 DATABASE、MQ、STORAGE 或 APP"))
	}
	response := &platformv1.ListTemplatesResponse{}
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

// DeployTemplate performs the four-step one-click deployment: create the
// TEMPLATE application, persist the confirmed runtime config rendered from the
// template, then preview and accept the first direct-image deployment. Each
// stage carries its own idempotency key derived from the request key, so a
// retry of the same request folds onto the original application, config and
// operation instead of creating duplicates.
func (h *CatalogHandler) DeployTemplate(ctx context.Context, req *connect.Request[platformv1.DeployTemplateRequest]) (*connect.Response[platformv1.DeployTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	if strings.TrimSpace(msg.WorkspaceId) == "" || strings.TrimSpace(msg.Name) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("必须提供工作空间 ID 与应用名称"))
	}
	key := msg.IdempotencyKey

	if !store.ValidIdempotencyKey(key) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("必须提供1～128字节的幂等键"))
	}
	// Template specs live in the DB-backed catalog; a disabled template cannot
	// be newly deployed by anyone (deployed applications keep their snapshot).
	item, found, err := h.deps.Catalog.Lookup(ctx, msg.TemplateId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	if !found || !item.Enabled {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("模板不存在或已停用"))
	}
	for _, required := range []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppManage, authscope.ScopeAppConfig, authscope.ScopeAppDeploy} {
		if !p.HasScope(required) {
			return nil, catalogError(h.Log, authorization.ScopeDeniedError{Required: required})
		}
	}
	template := item.Spec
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
	internalHost := catalog.InternalHostForEnv(app.Name, app.EnvironmentSlug, ws.Slug)
	defaultDomain := ""
	if template.RuntimeType == runtimeconfig.TypeHTTP && (app.DefaultDomain != "" || (baseDomain != "" && app.AddressSuffix != "")) {
		defaultDomain = app.DefaultDomain
		if defaultDomain == "" {
			defaultDomain = app.Name + "-" + app.AddressSuffix + "." + baseDomain
		}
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
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	// RuntimeConfigs.GetForSlot enforces config:read; sensitive variables stay masked.
	cfg, envID, err := h.deps.RuntimeConfigs.GetForSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.EnvironmentId, req.Msg.DeploymentName)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	app, err := h.deps.Applications.Get(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, "")
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	if !slices.Contains(app.Capabilities, "runtime:read") {
		return nil, catalogError(h.Log, authorization.ErrDenied)
	}
	wsSlug, err := h.deps.Workspaces.Slug(ctx, p, req.Msg.WorkspaceId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	slot, err := h.findDeploymentSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, envID, req.Msg.DeploymentName)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	vars := make(map[string]string, len(cfg.Variables))
	for _, variable := range cfg.Variables {
		vars[variable.Name] = variable.Value
	}
	connection, err := connectionMessage(ctx, h.deps.Catalog, app, workspace.View{ID: req.Msg.WorkspaceId, Slug: wsSlug}, slot, cfg, false, vars)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetApplicationConnectionResponse{Connection: connection}), nil
}

func (h *CatalogHandler) RevealApplicationConnection(ctx context.Context, req *connect.Request[platformv1.RevealApplicationConnectionRequest]) (*connect.Response[platformv1.RevealApplicationConnectionResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	deploymentSlug := naming.NormalizeDeploymentSlug(req.Msg.DeploymentName)
	if !naming.ValidDeploymentSlug(deploymentSlug) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("部署标识无效"))
	}
	app, err := h.deps.Applications.Get(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, "")
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	if !slices.Contains(app.Capabilities, "runtime:read") {
		return nil, catalogError(h.Log, authorization.ErrDenied)
	}
	if p.HasScope(authscope.ScopeAppSecret) && !slices.Contains(app.Capabilities, "secret:write") {
		return nil, catalogError(h.Log, authorization.ErrDenied)
	}
	if !p.HasScope(authscope.ScopeAppSecret) {
		return nil, catalogError(h.Log, authorization.ScopeDeniedError{Required: authscope.ScopeAppSecret})
	}
	slot, err := h.findDeploymentSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.EnvironmentId, deploymentSlug)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	if !slot.HasDeployment() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("当前部署尚未发布，暂无生效的连接凭据"))
	}
	// RevealLatestVariablesForSlot enforces config:write role + app:secret scope
	// and records the application.connection.reveal audit event before plaintext returns.
	cfg, vars, err := h.deps.RuntimeConfigs.RevealLatestVariablesForSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, slot.EnvironmentID, slot.Slug)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	wsSlug, err := h.deps.Workspaces.Slug(ctx, p, req.Msg.WorkspaceId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	connection, err := connectionMessage(ctx, h.deps.Catalog, app, workspace.View{ID: req.Msg.WorkspaceId, Slug: wsSlug}, slot, cfg, true, vars)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RevealApplicationConnectionResponse{Connection: connection}), nil
}

// The five admin RPCs below manage the DB-backed catalog itself. Authorization
// (instance admin) and optimistic revision checks live in the domain service;
// failures map through catalogError to InvalidArgument / Aborted / NotFound.

func (h *CatalogHandler) GetTemplate(ctx context.Context, req *connect.Request[platformv1.GetTemplateRequest]) (*connect.Response[platformv1.GetTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	item, err := h.deps.Catalog.Get(ctx, p, req.Msg.TemplateId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) CreateTemplate(ctx context.Context, req *connect.Request[platformv1.CreateTemplateRequest]) (*connect.Response[platformv1.CreateTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	item, err := h.deps.Catalog.Create(ctx, p, req.Msg.SpecText, req.Msg.Enabled, req.Msg.SortOrder)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) UpdateTemplate(ctx context.Context, req *connect.Request[platformv1.UpdateTemplateRequest]) (*connect.Response[platformv1.UpdateTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	item, err := h.deps.Catalog.Update(ctx, p, req.Msg.TemplateId, req.Msg.SpecText, req.Msg.SortOrder, req.Msg.ExpectedRevision)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpdateTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) SetTemplateEnabled(ctx context.Context, req *connect.Request[platformv1.SetTemplateEnabledRequest]) (*connect.Response[platformv1.SetTemplateEnabledResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	item, err := h.deps.Catalog.SetEnabled(ctx, p, req.Msg.TemplateId, req.Msg.Enabled, req.Msg.ExpectedRevision)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SetTemplateEnabledResponse{Template: catalogEntryMessage(item)}), nil
}

func (h *CatalogHandler) DeleteTemplate(ctx context.Context, req *connect.Request[platformv1.DeleteTemplateRequest]) (*connect.Response[platformv1.DeleteTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.deps.Catalog.Delete(ctx, p, req.Msg.TemplateId, req.Msg.ExpectedRevision); err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteTemplateResponse{}), nil
}

func (h *CatalogHandler) ResetBuiltinTemplate(ctx context.Context, req *connect.Request[platformv1.ResetBuiltinTemplateRequest]) (*connect.Response[platformv1.ResetBuiltinTemplateResponse], error) {
	p, err := h.principal(ctx)
	if err != nil {
		return nil, err
	}
	item, err := h.deps.Catalog.ResetBuiltin(ctx, p, req.Msg.TemplateId)
	if err != nil {
		return nil, catalogError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ResetBuiltinTemplateResponse{Template: catalogEntryMessage(item)}), nil
}

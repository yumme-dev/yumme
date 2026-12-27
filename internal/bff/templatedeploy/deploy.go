package templatedeploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type Services struct {
	Catalog    *catalogdomain.Service
	Workspaces interface {
		Slug(context.Context, authorization.Principal, string) (string, error)
	}
	Applications interface {
		Create(context.Context, authorization.Principal, string, application.CreateInput) (application.View, error)
	}
	RuntimeConfigs interface {
		Get(context.Context, authorization.Principal, string, string) (runtimeconfig.View, error)
		Save(context.Context, authorization.Principal, string, string, runtimeconfig.Input) (runtimeconfig.View, error)
	}
	Inventory interface {
		CurrentBaseDomain(context.Context) (string, error)
		ResolveRuntime(context.Context, authorization.Principal, string, string, int64) (inventory.ExecutionSummary, error)
	}
	Deployments interface {
		GetStatus(context.Context, authorization.Principal, string, string) (deployment.Status, error)
		Preview(context.Context, authorization.Principal, string, string, deployment.CreateInput, string) (deployment.PreviewResult, error)
		CreateDeployment(context.Context, authorization.Principal, string, string, deployment.CreateInput) (deployment.Result, error)
	}
}

type Result struct {
	Application application.View     `json:"application"`
	Operation   deployment.Operation `json:"operation"`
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

// Deploy keeps authorization, stage keys and placement checks identical across transports.
func (d Services) Deploy(ctx context.Context, p authorization.Principal, wsID, name, templateID, key string, opts catalog.DeployOptions) (Result, error) {
	// Template specs live in the DB-backed catalog; a disabled template cannot
	// be newly deployed by anyone (deployed applications keep their snapshot).
	item, found, err := d.Catalog.Lookup(ctx, templateID)
	if err != nil {
		return Result{}, err
	}
	if !found || !item.Enabled {
		return Result{}, fmt.Errorf("%w: 模板不存在或已停用", authorization.ErrInvalid)
	}
	for _, required := range []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppManage, authscope.ScopeAppConfig, authscope.ScopeAppDeploy} {
		if !p.HasScope(required) {
			return Result{}, authorization.ScopeDeniedError{Required: required}
		}
	}
	template := item.Spec
	slug, err := d.Workspaces.Slug(ctx, p, wsID)
	if err != nil {
		return Result{}, err
	}
	if err := catalog.ValidateDeployOptions(template, opts); err != nil {
		return Result{}, fmt.Errorf("%w: %v", authorization.ErrInvalid, err)
	}
	// Step 1: the unified TEMPLATE application; created idempotently so the
	// retry path reuses the original application (with its address suffix).
	app, err := d.Applications.Create(ctx, p, wsID, application.CreateInput{Name: name, DeployMode: model.DeployModeTemplate, TemplateID: template.ID, IdempotencyKey: catalogSubKey(key, ":app")})
	if err != nil {
		return Result{}, err
	}
	baseDomain, err := d.Inventory.CurrentBaseDomain(ctx)
	if err != nil {
		return Result{}, err
	}
	internalHost := catalog.InternalHostForEnv(app.Name, app.EnvironmentSlug, slug)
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
	opts.InternalHost, opts.DefaultDomain = internalHost, defaultDomain
	built, err := catalog.BuildDeployConfig(template, opts, nil)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", authorization.ErrInvalid, err)
	}
	// Step 2: persist the confirmed runtime config on the first attempt; on a
	// retry the saved revision (already holding the original secrets) wins.
	cfg, err := d.RuntimeConfigs.Get(ctx, p, app.WorkspaceID, app.ID)
	if err != nil {
		return Result{}, err
	}
	if cfg.Revision == 0 {
		input := built.RuntimeInput
		input.ExpectedRevision = 0
		input.IdempotencyKey = catalogSubKey(key, ":cfg")
		cfg, err = d.RuntimeConfigs.Save(ctx, p, app.WorkspaceID, app.ID, input)
		if err != nil {
			return Result{}, err
		}
	}
	// Step 3: preview resolves the frozen placement and fails cleanly (e.g. no
	// qualified node yet) while the created application and config stay
	// inspectable; the accepted deployment then revalidates under the app lock.
	policy, err := d.Inventory.ResolveRuntime(ctx, p, app.WorkspaceID, app.ID, 0)
	if err != nil {
		return Result{}, err
	}
	status, err := d.Deployments.GetStatus(ctx, p, app.WorkspaceID, app.ID)
	if err != nil {
		return Result{}, err
	}
	expected := deployment.Expected{Generation: status.Generation, ServingReleaseID: status.ServingReleaseID, ConfigRevision: cfg.Revision}
	deployInput := deployment.CreateInput{ImageRef: built.ImageRef, RuntimeConfigRevision: cfg.Revision, ExpectedPolicyRevision: policy.PolicyRevision, Expected: expected}
	if _, err = d.Deployments.Preview(ctx, p, app.WorkspaceID, app.ID, deployInput, ""); err != nil {
		return Result{}, err
	}
	// Step 4: accept the first deployment with its own idempotency key.
	deployInput.IdempotencyKey = catalogSubKey(key, ":dep")
	result, err := d.Deployments.CreateDeployment(ctx, p, app.WorkspaceID, app.ID, deployInput)
	if err != nil {
		return Result{}, err
	}
	return Result{app, result.Operation}, nil
}

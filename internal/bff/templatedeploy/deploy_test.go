package templatedeploy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type stubWorkspaces struct {
	slug string
	err  error
}

func (s *stubWorkspaces) Slug(context.Context, authorization.Principal, string) (string, error) {
	return s.slug, s.err
}

type stubApplications struct {
	calls int
	input application.CreateInput
	view  application.View
	err   error
}

func (s *stubApplications) Create(_ context.Context, _ authorization.Principal, wsID string, in application.CreateInput) (application.View, error) {
	s.calls++
	s.input = in
	if s.err != nil {
		return application.View{}, s.err
	}
	v := s.view
	if v.ID == "" {
		v.ID = "200"
	}
	if v.WorkspaceID == "" {
		v.WorkspaceID = wsID
	}
	if v.Name == "" {
		v.Name = in.Name
	}
	return v, nil
}

type stubRuntimeConfigs struct {
	getView    runtimeconfig.View
	getErr     error
	saveCalls  int
	savedInput runtimeconfig.Input
	saveView   runtimeconfig.View
	saveErr    error
}

func (s *stubRuntimeConfigs) Get(context.Context, authorization.Principal, string, string) (runtimeconfig.View, error) {
	return s.getView, s.getErr
}

func (s *stubRuntimeConfigs) Save(_ context.Context, _ authorization.Principal, _, _ string, in runtimeconfig.Input) (runtimeconfig.View, error) {
	s.saveCalls++
	s.savedInput = in
	if s.saveErr != nil {
		return runtimeconfig.View{}, s.saveErr
	}
	if s.saveView.Revision != 0 {
		return s.saveView, nil
	}
	return runtimeconfig.View{Revision: 1}, nil
}

type stubInventory struct {
	baseDomain string
	policy     inventory.ExecutionSummary
	resolveErr error
}

func (s *stubInventory) CurrentBaseDomain(context.Context) (string, error) {
	return s.baseDomain, nil
}

func (s *stubInventory) ResolveRuntime(context.Context, authorization.Principal, string, string, int64) (inventory.ExecutionSummary, error) {
	return s.policy, s.resolveErr
}

type stubDeployments struct {
	status       deployment.Status
	previewCalls int
	previewErr   error
	createCalls  int
	createInput  deployment.CreateInput
	callOrder    []string
}

func (s *stubDeployments) GetStatus(context.Context, authorization.Principal, string, string) (deployment.Status, error) {
	return s.status, nil
}

func (s *stubDeployments) Preview(context.Context, authorization.Principal, string, string, deployment.CreateInput, string) (deployment.PreviewResult, error) {
	s.previewCalls++
	s.callOrder = append(s.callOrder, "preview")
	return deployment.PreviewResult{}, s.previewErr
}

func (s *stubDeployments) CreateDeployment(_ context.Context, _ authorization.Principal, _, _ string, in deployment.CreateInput) (deployment.Result, error) {
	s.createCalls++
	s.createInput = in
	s.callOrder = append(s.callOrder, "create")
	return deployment.Result{Operation: deployment.Operation{ID: "op-1", State: "QUEUED"}}, nil
}

func TestCatalogSubKey(t *testing.T) {
	if got := catalogSubKey("deploy-1", ":app"); got != "deploy-1:app" {
		t.Fatalf("short key = %q, want deploy-1:app", got)
	}
	longKey := strings.Repeat("k", 140)
	gotA := catalogSubKey(longKey, ":cfg")
	gotB := catalogSubKey(longKey, ":cfg")
	if gotA != gotB {
		t.Fatalf("long key must be deterministic: %q vs %q", gotA, gotB)
	}
	if len(gotA) > 128 || !strings.HasSuffix(gotA, ":cfg") {
		t.Fatalf("long key must stay within 128 bytes and keep suffix: %q (len=%d)", gotA, len(gotA))
	}
}

func openSeededCatalog(t *testing.T) *catalogdomain.Service {
	t.Helper()
	db := testkit.OpenDatabase(t)
	if err := db.Create(&model.User{ID: "101", Username: "tpl-admin", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	svc := catalogdomain.NewService(db, access)
	if err := svc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	return svc
}

func fullDeployPrincipal() authorization.Principal {
	return authorization.Principal{
		UserID:        "101",
		AuthVersion:   1,
		InstanceAdmin: true,
		TokenID:       "900",
		Scopes:        []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppManage, authscope.ScopeAppConfig, authscope.ScopeAppDeploy},
	}
}

func TestDeployValidationAndScopeGuards(t *testing.T) {
	cat := openSeededCatalog(t)
	ctx := context.Background()

	// Disable a builtin template to verify disabled templates cannot be deployed.
	disabledItem, found, err := cat.Lookup(ctx, "redis")
	if err != nil || !found {
		t.Fatalf("expected builtin redis template: found=%v err=%v", found, err)
	}
	adminSession := authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true}
	if _, err := cat.SetEnabled(ctx, adminSession, "redis", false, disabledItem.Revision); err != nil {
		t.Fatal(err)
	}

	t.Run("missing_and_disabled_template", func(t *testing.T) {
		apps := &stubApplications{}
		svc := Services{
			Catalog:      cat,
			Workspaces:   &stubWorkspaces{slug: "team"},
			Applications: apps,
		}
		for _, id := range []string{"does-not-exist", "redis"} {
			if _, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "cache", id, "key-1", catalog.DeployOptions{}); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("template %q error = %v, want ErrInvalid", id, err)
			}
		}
		if apps.calls != 0 {
			t.Fatalf("Applications.Create called %d times, want 0", apps.calls)
		}
	})

	t.Run("missing_required_scope", func(t *testing.T) {
		required := []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppManage, authscope.ScopeAppConfig, authscope.ScopeAppDeploy}
		for _, missing := range required {
			scopes := make([]string, 0, len(required)-1)
			for _, s := range required {
				if s != missing {
					scopes = append(scopes, s)
				}
			}
			p := fullDeployPrincipal()
			p.Scopes = scopes
			apps := &stubApplications{}
			svc := Services{
				Catalog:      cat,
				Workspaces:   &stubWorkspaces{slug: "team"},
				Applications: apps,
			}
			_, err := svc.Deploy(ctx, p, "10", "pg", "postgres", "key-scope", catalog.DeployOptions{})
			var scopeErr authorization.ScopeDeniedError
			if !errors.As(err, &scopeErr) || scopeErr.Required != missing {
				t.Fatalf("missing %s -> err = %v, want ScopeDeniedError(%s)", missing, err, missing)
			}
			if apps.calls != 0 {
				t.Fatalf("Applications.Create must not run when scope %s is missing", missing)
			}
		}
	})

	t.Run("invalid_options_fail_before_app_create", func(t *testing.T) {
		apps := &stubApplications{}
		svc := Services{
			Catalog:      cat,
			Workspaces:   &stubWorkspaces{slug: "team"},
			Applications: apps,
		}
		badOpts := []catalog.DeployOptions{
			{Version: "bad tag!"},
			{CPULimitMilli: 5},
			{StorageSizeGiB: -1},
		}
		for _, opt := range badOpts {
			if _, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "pg", "postgres", "key-bad-opt", opt); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("invalid option %+v error = %v, want ErrInvalid", opt, err)
			}
		}
		if apps.calls != 0 {
			t.Fatalf("invalid options created %d orphan apps", apps.calls)
		}
	})
}

func TestDeployOrchestration(t *testing.T) {
	cat := openSeededCatalog(t)
	ctx := context.Background()

	// Find one enabled HTTP template and one enabled TCP template from the seeded catalog.
	adminSession := authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true}
	items, err := cat.List(ctx, adminSession, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var httpID, tcpID string
	for _, item := range items {
		if httpID == "" && item.Spec.RuntimeType == runtimeconfig.TypeHTTP {
			httpID = item.Spec.ID
		}
		if tcpID == "" && item.Spec.RuntimeType == runtimeconfig.TypeTCP {
			tcpID = item.Spec.ID
		}
	}
	if httpID == "" || tcpID == "" {
		t.Fatalf("expected seeded HTTP and TCP templates, got http=%q tcp=%q", httpID, tcpID)
	}

	t.Run("http_template_derives_domain_forwards_limits_and_orders_preview_before_create", func(t *testing.T) {
		specYAML := `id: http-domain-test
name: HTTP Domain Test
category: APP
summary: Verifies derived HTTP default domain substitution
defaultVersion: "1.0"
versions: ["1.0"]
imageTemplate: docker.io/traefik/whoami:{{version}}
runtimeType: HTTP
port: 8080
probe:
  path: /
  initialDelaySeconds: 5
  periodSeconds: 10
  timeoutSeconds: 3
  failureThreshold: 3
variables:
  - name: PUBLIC_HOST
    label: Public Host
    defaultValue: "{{default_domain}}"
    editable: false
defaultResources:
  cpuRequestMilli: 50
  cpuLimitMilli: 200
  memoryRequestMiB: 64
  memoryLimitMiB: 128
`
		if _, err := cat.Create(ctx, adminSession, specYAML, true, 10); err != nil {
			t.Fatalf("create custom HTTP template: %v", err)
		}
		apps := &stubApplications{view: application.View{ID: "201", WorkspaceID: "10", Name: "web", EnvironmentSlug: "prod", AddressSuffix: "abcd"}}
		cfgs := &stubRuntimeConfigs{saveView: runtimeconfig.View{Revision: 3}}
		deps := &stubDeployments{status: deployment.Status{Generation: 2, ServingReleaseID: "rel-1"}}
		svc := Services{
			Catalog:        cat,
			Workspaces:     &stubWorkspaces{slug: "team"},
			Applications:   apps,
			RuntimeConfigs: cfgs,
			Inventory:      &stubInventory{baseDomain: "apps.example.com", policy: inventory.ExecutionSummary{PolicyRevision: 7}},
			Deployments:    deps,
		}

		res, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "web", "http-domain-test", "depkey", catalog.DeployOptions{
			CPULimitMilli:  600,
			MemoryLimitMiB: 768,
		})
		if err != nil {
			t.Fatalf("Deploy failed: %v", err)
		}
		if res.Application.ID != "201" || res.Operation.State != "QUEUED" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if apps.input.IdempotencyKey != "depkey:app" || apps.input.DeployMode != model.DeployModeTemplate || apps.input.TemplateID != "http-domain-test" {
			t.Fatalf("unexpected app create input: %+v", apps.input)
		}
		if cfgs.saveCalls != 1 || cfgs.savedInput.IdempotencyKey != "depkey:cfg" {
			t.Fatalf("unexpected config save calls=%d key=%q", cfgs.saveCalls, cfgs.savedInput.IdempotencyKey)
		}
		if cfgs.savedInput.Resources.CPULimitMilli != 600 || cfgs.savedInput.Resources.MemoryLimitMiB != 768 {
			t.Fatalf("resource overrides not forwarded: %+v", cfgs.savedInput.Resources)
		}
		foundDomain := false
		for _, v := range cfgs.savedInput.Variables {
			if v.Name == "PUBLIC_HOST" && v.Value == "web-abcd.apps.example.com" {
				foundDomain = true
			}
		}
		if !foundDomain {
			t.Fatalf("expected derived HTTP default domain in variables, got %+v", cfgs.savedInput.Variables)
		}
		if len(deps.callOrder) != 2 || deps.callOrder[0] != "preview" || deps.callOrder[1] != "create" {
			t.Fatalf("unexpected call order: %v", deps.callOrder)
		}
		if deps.createInput.IdempotencyKey != "depkey:dep" || deps.createInput.RuntimeConfigRevision != 3 || deps.createInput.ExpectedPolicyRevision != 7 {
			t.Fatalf("unexpected deploy input: %+v", deps.createInput)
		}
	})

	t.Run("tcp_template_omits_default_domain", func(t *testing.T) {
		apps := &stubApplications{view: application.View{ID: "202", WorkspaceID: "10", Name: "db", EnvironmentSlug: "prod", AddressSuffix: "efgh"}}
		cfgs := &stubRuntimeConfigs{}
		deps := &stubDeployments{}
		svc := Services{
			Catalog:        cat,
			Workspaces:     &stubWorkspaces{slug: "team"},
			Applications:   apps,
			RuntimeConfigs: cfgs,
			Inventory:      &stubInventory{baseDomain: "apps.example.com", policy: inventory.ExecutionSummary{PolicyRevision: 1}},
			Deployments:    deps,
		}

		if _, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "db", tcpID, "tcpkey", catalog.DeployOptions{}); err != nil {
			t.Fatalf("TCP deploy failed: %v", err)
		}
		if len(cfgs.savedInput.Domains) != 0 {
			t.Fatalf("TCP template must not attach HTTP domains, got %+v", cfgs.savedInput.Domains)
		}
	})

	t.Run("retry_reuses_saved_config_revision_without_resaving", func(t *testing.T) {
		apps := &stubApplications{view: application.View{ID: "203", WorkspaceID: "10", Name: "db2", EnvironmentSlug: "prod", AddressSuffix: "ijkl"}}
		cfgs := &stubRuntimeConfigs{getView: runtimeconfig.View{Revision: 4}}
		deps := &stubDeployments{}
		svc := Services{
			Catalog:        cat,
			Workspaces:     &stubWorkspaces{slug: "team"},
			Applications:   apps,
			RuntimeConfigs: cfgs,
			Inventory:      &stubInventory{policy: inventory.ExecutionSummary{PolicyRevision: 2}},
			Deployments:    deps,
		}

		if _, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "db2", tcpID, "retrykey", catalog.DeployOptions{}); err != nil {
			t.Fatalf("retry Deploy failed: %v", err)
		}
		if cfgs.saveCalls != 0 {
			t.Fatalf("expected existing config revision to skip Save, got %d calls", cfgs.saveCalls)
		}
		if deps.createInput.RuntimeConfigRevision != 4 || deps.createInput.Expected.ConfigRevision != 4 {
			t.Fatalf("expected deployment to reuse revision 4, got %+v", deps.createInput)
		}
	})

	t.Run("preview_failure_blocks_create_deployment", func(t *testing.T) {
		previewErr := errors.New("no qualified node")
		deps := &stubDeployments{previewErr: previewErr}
		svc := Services{
			Catalog:        cat,
			Workspaces:     &stubWorkspaces{slug: "team"},
			Applications:   &stubApplications{view: application.View{ID: "204", WorkspaceID: "10", Name: "db3", EnvironmentSlug: "prod", AddressSuffix: "mnop"}},
			RuntimeConfigs: &stubRuntimeConfigs{},
			Inventory:      &stubInventory{policy: inventory.ExecutionSummary{PolicyRevision: 2}},
			Deployments:    deps,
		}

		if _, err := svc.Deploy(ctx, fullDeployPrincipal(), "10", "db3", tcpID, "prevfail", catalog.DeployOptions{}); !errors.Is(err, previewErr) {
			t.Fatalf("expected preview error %v, got %v", previewErr, err)
		}
		if deps.createCalls != 0 {
			t.Fatalf("CreateDeployment must not run when Preview fails, got %d calls", deps.createCalls)
		}
	})
}

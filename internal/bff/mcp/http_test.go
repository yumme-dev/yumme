package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type fakeWorkspaces struct{}

func (*fakeWorkspaces) List(context.Context, authorization.Principal, int, string) (workspace.Page, error) {
	return workspace.Page{Items: []workspace.View{{ID: "ws_a", Slug: "alpha", Name: "空间甲"}}}, nil
}
func (*fakeWorkspaces) Get(context.Context, authorization.Principal, string, string) (workspace.View, error) {
	return workspace.View{ID: "ws_a", Slug: "alpha", Name: "空间甲"}, nil
}
func (*fakeWorkspaces) Slug(context.Context, authorization.Principal, string) (string, error) {
	return "alpha", nil
}
func (*fakeWorkspaces) Create(_ context.Context, p authorization.Principal, _ workspace.CreateInput) (workspace.View, error) {
	if !p.HasScope(authscope.ScopePlatformWrite) {
		return workspace.View{}, authorization.ScopeDeniedError{Required: authscope.ScopePlatformWrite}
	}
	return workspace.View{ID: "ws_new", Slug: "new-space", Name: "新空间"}, nil
}
func (*fakeWorkspaces) Update(context.Context, authorization.Principal, string, workspace.UpdateInput) (workspace.View, error) {
	return workspace.View{}, nil
}
func (*fakeWorkspaces) Archive(context.Context, authorization.Principal, string, int64) error {
	return nil
}
func (*fakeWorkspaces) ListMembers(context.Context, authorization.Principal, string, int, string) (workspace.MemberPage, error) {
	return workspace.MemberPage{}, nil
}
func (*fakeWorkspaces) AddMember(_ context.Context, p authorization.Principal, _, username, role string) (workspace.MemberView, error) {
	if !p.InstanceAdmin && username != "self-user" {
		return workspace.MemberView{}, authorization.ErrDenied
	}
	if username == "ghost" {
		return workspace.MemberView{}, authorization.ErrNotFound
	}
	return workspace.MemberView{UserID: "user_1", Username: username, Role: role}, nil
}
func (*fakeWorkspaces) ChangeMemberRole(context.Context, authorization.Principal, string, string, string) error {
	return nil
}
func (*fakeWorkspaces) RemoveMember(context.Context, authorization.Principal, string, string) error {
	return nil
}

type fakeApplications struct {
	mu                     sync.Mutex
	revoked                bool
	lastApp, lastWorkspace string
	enabledEnvs            map[string]application.AppEnvironmentView
	lastDeploymentsEnv     string
	lastCreateDeployment   application.CreateDeploymentInput
	lastUpdateDeployment   application.UpdateDeploymentInput
	lastDeleteEnv          string
	lastDeleteSlug         string
	lastDeleteVolumes      bool
	lastDisabledEnv        string
}

func (*fakeApplications) List(context.Context, authorization.Principal, string, int, string) (application.Page, error) {
	return application.Page{Items: []application.View{{ID: "app_a", WorkspaceID: "ws_a", Name: "test"}}}, nil
}
func (*fakeApplications) ListArchived(context.Context, authorization.Principal, string, int, string) (application.Page, error) {
	return application.Page{}, nil
}
func (f *fakeApplications) Get(_ context.Context, p authorization.Principal, ws, app, _ string) (application.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastApp = app
	f.lastWorkspace = ws
	if f.revoked || app != "app_a" || ws != "ws_a" {
		return application.View{}, authorization.ErrNotFound
	}
	caps := []string{"application:read"}
	if p.InstanceAdmin {
		caps = append(caps, "runtime:read")
	}
	return application.View{ID: app, WorkspaceID: ws, Name: "test", Capabilities: caps}, nil
}
func (*fakeApplications) Create(_ context.Context, p authorization.Principal, ws string, in application.CreateInput) (application.View, error) {
	if !p.InstanceAdmin {
		return application.View{}, authorization.ErrDenied
	}
	if !p.HasScope(authscope.ScopeAppManage) {
		return application.View{}, authorization.ScopeDeniedError{Required: authscope.ScopeAppManage}
	}
	return application.View{ID: "app_new", WorkspaceID: ws, Name: in.Name}, nil
}
func (*fakeApplications) Update(context.Context, authorization.Principal, string, string, application.UpdateInput) (application.View, error) {
	return application.View{}, nil
}
func (*fakeApplications) Archive(context.Context, authorization.Principal, string, string, int64) error {
	return nil
}
func (*fakeApplications) Delete(context.Context, authorization.Principal, string, string, int64) (string, error) {
	return "DELETED", nil
}
func (*fakeApplications) DeleteVolumes(context.Context, authorization.Principal, string, string, int64, string) (string, error) {
	return "DELETED", nil
}
func (f *fakeApplications) DisableEnvironment(_ context.Context, p authorization.Principal, _, _, env string) error {
	// App-level deployment writes are role-gated in the domain kernel; the
	// fixture has no membership model, so mirror fakeApplications.Create and
	// deny non-admin principals.
	if !p.InstanceAdmin {
		return authorization.ErrDenied
	}
	if env == "env_missing" {
		return authorization.ErrNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDisabledEnv = env
	return nil
}

func (*fakeApplications) ListMembers(context.Context, authorization.Principal, string, string, int, string) (application.MemberPage, error) {
	return application.MemberPage{}, nil
}
func (*fakeApplications) SetMember(context.Context, authorization.Principal, string, string, string, string) error {
	return nil
}
func (*fakeApplications) RemoveMember(context.Context, authorization.Principal, string, string, string) error {
	return nil
}
func (f *fakeApplications) ListEnvironments(_ context.Context, _ authorization.Principal, ws, app string) ([]application.AppEnvironmentView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ws != "ws_a" || app != "app_a" {
		return nil, authorization.ErrNotFound
	}
	out := []application.AppEnvironmentView{
		{EnvironmentID: "env_prod", EnvironmentSlug: "prod", EnvironmentName: "Production", IsDefault: true, Status: "ACTIVE", AddressSuffix: "abc123", DefaultDomain: "app-abc123.apps.example.com"},
	}
	for _, item := range f.enabledEnvs {
		out = append(out, item)
	}
	return out, nil
}
func (f *fakeApplications) EnableEnvironment(_ context.Context, p authorization.Principal, ws, app, envIDOrSlug string) (application.AppEnvironmentView, error) {
	if !p.InstanceAdmin {
		return application.AppEnvironmentView{}, authorization.ErrDenied
	}
	if ws != "ws_a" || app != "app_a" {
		return application.AppEnvironmentView{}, authorization.ErrNotFound
	}
	if envIDOrSlug == "missing" {
		return application.AppEnvironmentView{}, authorization.ErrNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enabledEnvs == nil {
		f.enabledEnvs = map[string]application.AppEnvironmentView{}
	}
	view := application.AppEnvironmentView{
		EnvironmentID:   "env_" + envIDOrSlug,
		EnvironmentSlug: envIDOrSlug,
		EnvironmentName: strings.ToUpper(envIDOrSlug),
		Status:          "ACTIVE",
		AddressSuffix:   "stg456",
		DefaultDomain:   "app-stg456." + envIDOrSlug + ".apps.example.com",
	}
	f.enabledEnvs[envIDOrSlug] = view
	return view, nil
}

func (f *fakeApplications) ListDeployments(_ context.Context, _ authorization.Principal, ws, app, envIDOrSlug string) ([]application.AppDeploymentView, error) {
	if ws != "ws_a" || app != "app_a" {
		return nil, authorization.ErrNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDeploymentsEnv = envIDOrSlug
	slug := envIDOrSlug
	if slug == "" {
		slug = "prod"
	}
	return []application.AppDeploymentView{
		{ID: "dep_default", WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, ClusterID: "cluster_1", ClusterName: "cluster-1", Slug: "default", Name: "默认部署", Status: "ACTIVE", ReadyReplicas: 1, DesiredReplicas: 1, DefaultDomain: "app-abc123.apps.example.com", Revision: 1},
		{ID: "dep_worker", WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, ClusterID: "cluster_2", ClusterName: "worker-pool", Slug: "worker", Name: "Worker", Status: "ACTIVE", DefaultDomain: "app-def456.apps.example.com", Revision: 1},
	}, nil
}
func (f *fakeApplications) CreateDeployment(_ context.Context, p authorization.Principal, ws, app string, in application.CreateDeploymentInput) (application.AppDeploymentView, error) {
	if !p.InstanceAdmin {
		return application.AppDeploymentView{}, authorization.ErrDenied
	}
	if ws != "ws_a" || app != "app_a" {
		return application.AppDeploymentView{}, authorization.ErrNotFound
	}
	if in.Slug == "" || in.Name == "" || (in.CloneFromDeployment != "" && in.CloneFromDeployment == in.Slug) {
		return application.AppDeploymentView{}, authorization.ErrInvalid
	}
	envID := in.EnvironmentID
	if envID == "" {
		envID = "env_prod"
	}
	f.mu.Lock()
	f.lastCreateDeployment = in
	f.mu.Unlock()
	return application.AppDeploymentView{ID: "dep_" + in.Slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: envID, EnvironmentSlug: "prod", ClusterID: in.ClusterID, ClusterName: "cluster-1", Slug: in.Slug, Name: in.Name, Description: in.Description, Status: "ACTIVE", Revision: 1}, nil
}
func (f *fakeApplications) UpdateDeployment(_ context.Context, p authorization.Principal, ws, app string, in application.UpdateDeploymentInput) (application.AppDeploymentView, error) {
	if !p.InstanceAdmin {
		return application.AppDeploymentView{}, authorization.ErrDenied
	}
	if ws != "ws_a" || app != "app_a" {
		return application.AppDeploymentView{}, authorization.ErrNotFound
	}
	if in.ExpectedRevision < 1 {
		return application.AppDeploymentView{}, authorization.ErrConflict
	}
	envID := in.EnvironmentID
	if envID == "" {
		envID = "env_prod"
	}
	f.mu.Lock()
	f.lastUpdateDeployment = in
	f.mu.Unlock()
	deploy := in.DeploymentName
	if deploy == "" {
		deploy = "default"
	}
	return application.AppDeploymentView{ID: "dep_" + deploy, WorkspaceID: ws, ApplicationID: app, EnvironmentID: envID, EnvironmentSlug: "prod", Slug: deploy, Name: in.Name, Description: in.Description, Status: "ACTIVE", Revision: in.ExpectedRevision + 1}, nil
}
func (f *fakeApplications) DeleteDeployment(_ context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, deleteVolumes bool) (string, error) {
	if !p.InstanceAdmin {
		return "", authorization.ErrDenied
	}
	if ws != "ws_a" || app != "app_a" {
		return "", authorization.ErrNotFound
	}
	if deploymentSlug == "default" {
		return "", authorization.ErrInvalid
	}
	f.mu.Lock()
	f.lastDeleteEnv = envIDOrSlug
	f.lastDeleteSlug = deploymentSlug
	f.lastDeleteVolumes = deleteVolumes
	f.mu.Unlock()
	if deleteVolumes {
		return "PENDING", nil
	}
	return "DELETED", nil
}

type fakeConfig struct {
	mu         sync.Mutex
	saved      map[string]runtimeconfig.Input
	lastEnv    string
	lastDeploy string
}

func (f *fakeConfig) recordSlot(env, deploy string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEnv = env
	f.lastDeploy = deploy
	if env == "" {
		return "env_prod"
	}
	return env
}
func (f *fakeConfig) Get(ctx context.Context, p authorization.Principal, ws, app string) (runtimeconfig.View, error) {
	v, _, err := f.GetForSlot(ctx, p, ws, app, "", "")
	return v, err
}
func (f *fakeConfig) GetForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string) (runtimeconfig.View, string, error) {
	resolved := f.recordSlot(env, deploy)
	rev := int64(2)
	if env == "staging" {
		rev = 7
	}
	return runtimeconfig.View{Revision: rev, Variables: []runtimeconfig.Variable{{Name: "SECRET", Value: "do-not-return", Sensitive: true, Configured: true}}, Files: []runtimeconfig.ConfigFile{{Path: "/app/secret", Content: "do-not-return", Sensitive: true, Configured: true}}}, resolved, nil
}
func (f *fakeConfig) GetRevisionForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string, rev int64) (runtimeconfig.View, string, error) {
	return runtimeconfig.View{Revision: rev}, f.recordSlot(env, deploy), nil
}
func (f *fakeConfig) Save(ctx context.Context, p authorization.Principal, ws, app string, in runtimeconfig.Input) (runtimeconfig.View, error) {
	v, _, err := f.SaveForSlot(ctx, p, ws, app, "", "", in)
	return v, err
}
func (f *fakeConfig) SaveForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string, in runtimeconfig.Input) (runtimeconfig.View, string, error) {
	resolved := f.recordSlot(env, deploy)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saved == nil {
		f.saved = map[string]runtimeconfig.Input{}
	}
	key := resolved + ":" + deploy + ":" + in.IdempotencyKey
	if prev, ok := f.saved[key]; ok && prev.Type != in.Type {
		return runtimeconfig.View{}, "", authorization.ErrConflict
	}
	f.saved[key] = in
	return runtimeconfig.View{Revision: 1}, resolved, nil
}
func (f *fakeConfig) CompareForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string, _, _ int64) ([]runtimeconfigdomain.Change, error) {
	f.recordSlot(env, deploy)
	return []runtimeconfigdomain.Change{{Field: "port", Operation: "UPDATED"}}, nil
}
func (f *fakeConfig) RestoreRevisionForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string, _, _ int64, _ string) (runtimeconfig.View, string, error) {
	return runtimeconfig.View{Revision: 3}, f.recordSlot(env, deploy), nil
}

type fakeBuild struct{ last build.CreateInput }

func (*fakeBuild) GetConfig(context.Context, authorization.Principal, string, string) (build.ConfigView, error) {
	return build.ConfigView{Revision: 1}, nil
}
func (*fakeBuild) GetConfigRevision(_ context.Context, _ authorization.Principal, _, _ string, rev int64) (build.ConfigView, error) {
	return build.ConfigView{Revision: rev}, nil
}
func (*fakeBuild) SaveConfig(context.Context, authorization.Principal, string, string, int64, build.Config) (int64, error) {
	return 2, nil
}
func (*fakeBuild) CreatePreview(context.Context, authorization.Principal, string, string, build.CreateInput) (build.Preview, error) {
	return build.Preview{}, nil
}
func (f *fakeBuild) CreateBuild(_ context.Context, _ authorization.Principal, _, _ string, v build.CreateInput) (build.View, error) {
	f.last = v
	return build.View{ID: "bld_1", State: build.Queued}, nil
}
func (*fakeBuild) CreateGitBuild(context.Context, authorization.Principal, string, string, build.GitBuildInput) (build.View, error) {
	return build.View{ID: "bld_git", State: build.Queued}, nil
}
func (*fakeBuild) Get(_ context.Context, _ authorization.Principal, _, _, id string) (build.View, error) {
	if id != "bld_1" {
		return build.View{}, authorization.ErrNotFound
	}
	return build.View{ID: id, State: build.Queued}, nil
}
func (*fakeBuild) List(context.Context, authorization.Principal, string, string, int, string) (build.Page, error) {
	return build.Page{}, nil
}
func (*fakeBuild) ReadLogs(context.Context, authorization.Principal, string, string, string, int64, int) (build.Logs, error) {
	return build.Logs{}, nil
}
func (*fakeBuild) Cancel(_ context.Context, _ authorization.Principal, _, _, id string) (build.View, error) {
	return build.View{ID: id, State: build.Canceling}, nil
}
func (f *fakeBuild) Retry(_ context.Context, _ authorization.Principal, _, _, _ string, v build.CreateInput) (build.View, error) {
	f.last = v
	return build.View{ID: "bld_retry", State: build.Queued}, nil
}

type fakeInventory struct {
	mu      sync.Mutex
	lastEnv string
}

func (f *fakeInventory) ResolveBuild(ctx context.Context, p authorization.Principal, ws, app string, rev int64) (inventory.ExecutionSummary, error) {
	return f.ResolveBuildForEnv(ctx, p, ws, app, "", rev)
}
func (f *fakeInventory) ResolveBuildForEnv(_ context.Context, _ authorization.Principal, _, _, env string, _ int64) (inventory.ExecutionSummary, error) {
	f.mu.Lock()
	f.lastEnv = env
	f.mu.Unlock()
	slug := env
	if slug == "" {
		slug = "prod"
	}
	return inventory.ExecutionSummary{PolicyRevision: 5, Platform: platform.Default, Ready: true, EnvironmentID: "env_" + slug, EnvironmentSlug: slug}, nil
}
func (f *fakeInventory) ResolveRuntime(ctx context.Context, p authorization.Principal, ws, app string, rev int64) (inventory.ExecutionSummary, error) {
	return f.ResolveRuntimeForSlot(ctx, p, ws, app, "", naming.DefaultDeploymentSlug, rev)
}
func (f *fakeInventory) ResolveRuntimeForSlot(_ context.Context, _ authorization.Principal, _, _, env, deploy string, _ int64) (inventory.ExecutionSummary, error) {
	f.mu.Lock()
	f.lastEnv = env
	f.mu.Unlock()
	slug := env
	if slug == "" {
		slug = "prod"
	}
	return inventory.ExecutionSummary{PolicyRevision: 5, Platform: platform.Default, Ready: true, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, DeploymentName: deploy}, nil
}
func (*fakeInventory) ListEnvironments(context.Context, authorization.Principal) ([]inventory.EnvironmentView, error) {
	return []inventory.EnvironmentView{
		{ID: "env_prod", Slug: "prod", Name: "Production", DefaultClusterID: "cluster_1", DefaultClusterName: "cluster-1", Clusters: []inventory.EnvironmentClusterView{{ClusterID: "cluster_1", ClusterName: "cluster-1", IsDefault: true}}, IsDefault: true, SortOrder: 10, Revision: 1},
		{ID: "env_staging", Slug: "staging", Name: "Staging", DefaultClusterID: "cluster_2", DefaultClusterName: "cluster-2", Clusters: []inventory.EnvironmentClusterView{{ClusterID: "cluster_2", ClusterName: "cluster-2", IsDefault: true}}, IsDefault: false, SortOrder: 20, Revision: 1},
	}, nil
}

// requireInstanceAdmin mirrors inventory.RequireInstance: global administrator
// membership plus platform:write scope.
func requireInstanceAdmin(p authorization.Principal) error {
	if !p.InstanceAdmin || !p.HasScope(authscope.ScopePlatformWrite) {
		return authorization.ErrDenied
	}
	return nil
}

func (*fakeInventory) CreateEnvironment(_ context.Context, p authorization.Principal, input inventory.CreateEnvironmentInput) (inventory.EnvironmentView, error) {
	if err := requireInstanceAdmin(p); err != nil {
		return inventory.EnvironmentView{}, err
	}
	if input.Slug == "" {
		return inventory.EnvironmentView{}, authorization.ErrInvalid
	}
	return inventory.EnvironmentView{ID: "env_" + input.Slug, Slug: input.Slug, Name: input.Name, DefaultClusterID: input.DefaultClusterID, RegistryID: input.RegistryID, Clusters: []inventory.EnvironmentClusterView{}, Revision: 1}, nil
}

func (*fakeInventory) UpdateEnvironment(_ context.Context, p authorization.Principal, id string, input inventory.UpdateEnvironmentInput) (inventory.EnvironmentView, error) {
	if err := requireInstanceAdmin(p); err != nil {
		return inventory.EnvironmentView{}, err
	}
	if id == "env_missing" {
		return inventory.EnvironmentView{}, authorization.ErrNotFound
	}
	return inventory.EnvironmentView{ID: id, Name: input.Name, DefaultClusterID: input.DefaultClusterID, RegistryID: input.RegistryID, Clusters: []inventory.EnvironmentClusterView{}, Revision: input.ExpectedRevision + 1}, nil
}

func (*fakeInventory) DeleteEnvironment(_ context.Context, p authorization.Principal, id string) error {
	if err := requireInstanceAdmin(p); err != nil {
		return err
	}
	if id == "env_referenced" {
		return authorization.ErrConflict
	}
	return nil
}

func (*fakeInventory) SetDefaultEnvironment(_ context.Context, p authorization.Principal, id string) (inventory.EnvironmentView, error) {
	if err := requireInstanceAdmin(p); err != nil {
		return inventory.EnvironmentView{}, err
	}
	if id == "env_missing" {
		return inventory.EnvironmentView{}, authorization.ErrNotFound
	}
	return inventory.EnvironmentView{ID: id, Slug: id, IsDefault: true, Revision: 2}, nil
}

// fakeDeployments records deployment-slot scoped calls and promotes releases for MCP unit tests.
type fakeDeployments struct {
	mu            sync.Mutex
	lastEnv       string
	lastDeploy    string
	lastPromote   deployment.PromoteInput
	lastCreate    deployment.CreateInput
	lastChange    deployment.ChangeInput
	lastRollback  deployment.RollbackInput
	lastPodUID    string
	lastAuditPod  string
	lastAuditUID  string
	auditErr      error
	restartTarget bool
}

func (f *fakeDeployments) recordSlot(env, deploy string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEnv = env
	f.lastDeploy = deploy
	if env == "" {
		return "prod"
	}
	return env
}
func (f *fakeDeployments) Preview(_ context.Context, _ authorization.Principal, _, _ string, in deployment.CreateInput, _ string) (deployment.PreviewResult, error) {
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	return deployment.PreviewResult{
		Artifact:              deployment.ArtifactSnapshot{Digest: "sha256:abc", ImageRef: in.ImageRef, Platform: "linux/amd64"},
		RuntimeConfigRevision: in.RuntimeConfigRevision,
		Domains:               []string{"app." + slug + ".apps.example.com"},
		TLSStatus:             "READY",
	}, nil
}
func (f *fakeDeployments) GetStatus(ctx context.Context, p authorization.Principal, ws, app string) (deployment.Status, error) {
	return f.GetStatusForSlot(ctx, p, ws, app, "", "")
}
func (f *fakeDeployments) GetStatusForSlot(_ context.Context, _ authorization.Principal, ws, app, env, deploy string) (deployment.Status, error) {
	slug := f.recordSlot(env, deploy)
	return deployment.Status{
		WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug,
		Generation: 4, DesiredState: "RUN", ObservedState: "RUNNING", ServingReleaseID: "rel_" + slug,
	}, nil
}
func (f *fakeDeployments) ResolveRuntimeLogTarget(_ context.Context, _ authorization.Principal, ws, app, env, deploy string) (deployment.RuntimeLogTarget, error) {
	slug := f.recordSlot(env, deploy)
	slot := deploy
	if slot == "" {
		slot = "default"
	}
	return deployment.RuntimeLogTarget{
		WorkspaceID:     ws,
		ApplicationID:   app,
		EnvironmentID:   "env_" + slug,
		EnvironmentSlug: slug,
		DeploymentName:  slot,
		ClusterID:       "cluster-1",
		Namespace:       "yumme-" + ws + "-" + slug,
		WorkloadName:    app + "-" + slot,
	}, nil
}

func (f *fakeDeployments) ResolveDeploymentHookLogTarget(_ context.Context, _ authorization.Principal, ws, app, opID string) (deployment.HookLogTarget, error) {
	return deployment.HookLogTarget{
		WorkspaceID:     ws,
		ApplicationID:   app,
		EnvironmentID:   "env_prod",
		EnvironmentSlug: "prod",
		DeploymentName:  "default",
		OperationID:     opID,
		Generation:      1,
		HookState:       deployment.HookStateSucceeded,
		HookJobUID:      "hook-job-uid-1",
		HookJobName:     "yh-0123",
		ClusterID:       "cluster-1",
		Namespace:       "prod-ws",
	}, nil
}

func (f *fakeDeployments) ResolveRuntimePodTarget(ctx context.Context, p authorization.Principal, ws, app, env, deploy string) (deployment.RuntimeLogTarget, error) {
	target, err := f.ResolveRuntimeLogTarget(ctx, p, ws, app, env, deploy)
	target.ServingReleaseID = "rel_serving"
	target.DesiredReleaseID = "rel_desired"
	return target, err
}

func (f *fakeDeployments) ResolveRuntimePodRestartTarget(ctx context.Context, p authorization.Principal, ws, app, env, deploy string) (deployment.RuntimeLogTarget, error) {
	target, err := f.ResolveRuntimePodTarget(ctx, p, ws, app, env, deploy)
	if err == nil && f.restartTarget {
		return deployment.RuntimeLogTarget{}, nil
	}
	return target, err
}

func (f *fakeDeployments) RecordRuntimePodRestartAudit(_ context.Context, _ authorization.Principal, _ deployment.RuntimeLogTarget, podName, podUID string) error {
	f.mu.Lock()
	f.lastAuditPod = podName
	f.lastAuditUID = podUID
	f.mu.Unlock()
	return f.auditErr
}

type fakeRuntimeLogs struct {
	mu          sync.Mutex
	podsReq     *platformv1.WorkerRuntimePodsRequest
	eventsReq   *platformv1.WorkerRuntimePodEventsRequest
	restartReq  *platformv1.WorkerRuntimePodRestartRequest
	restartCode string
	eventsCode  string
}

func (*fakeRuntimeLogs) ReadRuntimeLogs(_ context.Context, _ string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	return &platformv1.WorkerRuntimeLogResponse{
		Content:   []byte("hello " + req.Namespace),
		PodName:   req.DeploymentName + "-0",
		PodUid:    "pod-uid-0",
		Container: "app",
		ReleaseId: "rel-0",
		Pods: []*platformv1.RuntimePodInfo{
			{Name: req.DeploymentName + "-0", Uid: "pod-uid-0", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel-0"},
		},
	}, nil
}

func (f *fakeRuntimeLogs) ListRuntimePods(_ context.Context, _ string, req *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error) {
	f.mu.Lock()
	f.podsReq = req
	f.mu.Unlock()
	// Pod names must satisfy the kube object-name pattern even though the
	// fixture application id carries an underscore.
	podBase := strings.ReplaceAll(req.DeploymentName, "_", "-")
	usage := int64(55)
	return &platformv1.WorkerRuntimePodsResponse{
		Pods: []*platformv1.RuntimePodInfo{
			{Name: podBase + "-0", Uid: "pod-uid-0", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel_desired", NodeName: "node-a", PodIp: "10.0.0.5", CpuUsageMilli: &usage},
			{Name: podBase + "-1", Uid: "pod-uid-1", Phase: "Running", Ready: true, ReleaseId: "rel_serving"},
		},
	}, nil
}

func (f *fakeRuntimeLogs) ListRuntimePodEvents(_ context.Context, _ string, req *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error) {
	f.mu.Lock()
	f.eventsReq = req
	code := f.eventsCode
	f.mu.Unlock()
	return &platformv1.WorkerRuntimePodEventsResponse{
		PodName: req.PodName, PodUid: "pod-uid-0", ErrorCode: code, Truncated: true,
		Events: []*platformv1.RuntimePodEventInfo{{Type: "Warning", Reason: "BackOff", Message: "back-off", Count: 3}},
	}, nil
}

func (f *fakeRuntimeLogs) RestartRuntimePod(_ context.Context, _ string, req *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error) {
	f.mu.Lock()
	f.restartReq = req
	code := f.restartCode
	f.mu.Unlock()
	return &platformv1.WorkerRuntimePodRestartResponse{PodName: req.PodName, PodUid: req.PodUid, ErrorCode: code}, nil
}
func (f *fakeDeployments) ListRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app string, since, until time.Time) ([]deployment.RuntimeMetricSample, error) {
	return f.ListRuntimeMetricsForSlot(ctx, p, ws, app, "", "", since, until)
}
func (f *fakeDeployments) ListRuntimeMetricsForSlot(ctx context.Context, p authorization.Principal, ws, app, env, deploy string, since, until time.Time) ([]deployment.RuntimeMetricSample, error) {
	return f.ListRuntimeMetricsForPod(ctx, p, ws, app, env, deploy, "", since, until)
}
func (f *fakeDeployments) ListRuntimeMetricsForPod(_ context.Context, _ authorization.Principal, ws, app, env, deploy, podUID string, _, _ time.Time) ([]deployment.RuntimeMetricSample, error) {
	// Mirror the domain's oversized podUID guard so coverage tests exercise it.
	if len(podUID) > 128 {
		return nil, authorization.ErrInvalid
	}
	slug := f.recordSlot(env, deploy)
	f.mu.Lock()
	f.lastPodUID = podUID
	f.mu.Unlock()
	return []deployment.RuntimeMetricSample{{WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, ReleaseID: "rel_" + slug, PodUID: podUID, CPUNanoCores: 123}}, nil
}
func (f *fakeDeployments) CreateDeployment(_ context.Context, p authorization.Principal, ws, app string, in deployment.CreateInput) (deployment.Result, error) {
	if !p.InstanceAdmin {
		return deployment.Result{}, authorization.ErrDenied
	}
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	f.mu.Lock()
	f.lastCreate = in
	f.mu.Unlock()
	return deployment.Result{
		Release:   deployment.ReleaseView{ID: "rel_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, RuntimeConfigRevision: in.RuntimeConfigRevision, Source: "MANUAL"},
		Operation: deployment.Operation{ID: "op_" + slug, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, Action: "DEPLOY", State: "QUEUED", Generation: in.Expected.Generation + 1, Active: true},
	}, nil
}
func (f *fakeDeployments) PromoteDeployment(_ context.Context, p authorization.Principal, ws, app string, in deployment.PromoteInput) (deployment.DeployResult, error) {
	if !p.InstanceAdmin {
		return deployment.DeployResult{}, authorization.ErrDenied
	}
	if in.SourceEnvironmentID == in.TargetEnvironmentID && in.SourceDeploymentName == in.TargetDeploymentName {
		return deployment.DeployResult{}, authorization.ErrInvalid
	}
	f.mu.Lock()
	f.lastPromote = in
	f.mu.Unlock()
	return deployment.DeployResult{
		Release: deployment.ReleaseView{
			ID:                    "rel_promoted",
			WorkspaceID:           ws,
			ApplicationID:         app,
			EnvironmentID:         "env_" + in.TargetEnvironmentID,
			EnvironmentSlug:       in.TargetEnvironmentID,
			RuntimeConfigRevision: in.RuntimeConfigRevision,
			Source:                "PROMOTE",
		},
		Operation: deployment.Operation{
			ID:              "op_promoted",
			EnvironmentID:   "env_" + in.TargetEnvironmentID,
			EnvironmentSlug: in.TargetEnvironmentID,
			Action:          "DEPLOY",
			State:           "QUEUED",
			Generation:      in.Expected.Generation + 1,
			Active:          true,
		},
	}, nil
}
func (*fakeDeployments) Get(_ context.Context, _ authorization.Principal, ws, app, opID string) (deployment.Result, error) {
	return deployment.Result{Release: deployment.ReleaseView{ID: "rel_1", WorkspaceID: ws, ApplicationID: app}, Operation: deployment.Operation{ID: opID, State: "SUCCEEDED"}}, nil
}
func (f *fakeDeployments) List(ctx context.Context, p authorization.Principal, ws, app string, limit int, cursor string) (deployment.Page, error) {
	return f.ListForSlot(ctx, p, ws, app, "", "", limit, cursor)
}
func (f *fakeDeployments) ListForSlot(_ context.Context, _ authorization.Principal, ws, app, env, deploy string, _ int, _ string) (deployment.Page, error) {
	slug := f.recordSlot(env, deploy)
	return deployment.Page{Items: []deployment.Result{{
		Release:   deployment.ReleaseView{ID: "rel_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug},
		Operation: deployment.Operation{ID: "op_" + slug, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, State: "SUCCEEDED"},
	}}}, nil
}
func (f *fakeDeployments) Rollback(_ context.Context, _ authorization.Principal, ws, app string, in deployment.RollbackInput) (deployment.Result, error) {
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	f.mu.Lock()
	f.lastRollback = in
	f.mu.Unlock()
	return deployment.Result{
		Release:   deployment.ReleaseView{ID: "rel_rb_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, RollbackOf: in.TargetReleaseID},
		Operation: deployment.Operation{ID: "op_rb_" + slug, EnvironmentID: "env_" + slug, EnvironmentSlug: slug, Action: "ROLLBACK", State: "QUEUED"},
	}, nil
}
func (f *fakeDeployments) Start(_ context.Context, _ authorization.Principal, ws, app string, in deployment.ChangeInput) (deployment.Result, error) {
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	f.mu.Lock()
	f.lastChange = in
	f.mu.Unlock()
	return deployment.Result{Release: deployment.ReleaseView{ID: "rel_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug}, Operation: deployment.Operation{ID: "op_start_" + slug, Action: "START", State: "QUEUED"}}, nil
}
func (f *fakeDeployments) Stop(_ context.Context, _ authorization.Principal, ws, app string, in deployment.ChangeInput) (deployment.Result, error) {
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	f.mu.Lock()
	f.lastChange = in
	f.mu.Unlock()
	return deployment.Result{Release: deployment.ReleaseView{ID: "rel_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug}, Operation: deployment.Operation{ID: "op_stop_" + slug, Action: "STOP", State: "QUEUED"}}, nil
}
func (f *fakeDeployments) Restart(_ context.Context, _ authorization.Principal, ws, app string, in deployment.ChangeInput) (deployment.Result, error) {
	slug := f.recordSlot(in.EnvironmentID, in.DeploymentName)
	f.mu.Lock()
	f.lastChange = in
	f.mu.Unlock()
	return deployment.Result{Release: deployment.ReleaseView{ID: "rel_" + slug, WorkspaceID: ws, ApplicationID: app, EnvironmentID: "env_" + slug, EnvironmentSlug: slug}, Operation: deployment.Operation{ID: "op_restart_" + slug, Action: "RESTART", State: "QUEUED"}}, nil
}
func (*fakeInventory) CurrentBaseDomain(context.Context) (string, error) {
	return "apps.example.com", nil
}
func (*fakeInventory) ListClusters(_ context.Context, p authorization.Principal, _ int, _ string) (inventory.ClusterPage, error) {
	if !p.InstanceAdmin {
		return inventory.ClusterPage{}, authorization.ErrDenied
	}
	return inventory.ClusterPage{}, nil
}
func (*fakeInventory) GetCluster(context.Context, authorization.Principal, string) (inventory.ClusterView, error) {
	return inventory.ClusterView{}, nil
}
func (*fakeInventory) CreateCluster(context.Context, authorization.Principal, inventory.ClusterInput) (inventory.ClusterView, error) {
	return inventory.ClusterView{}, nil
}
func (*fakeInventory) UpdateCluster(context.Context, authorization.Principal, string, inventory.UpdateClusterInput) (inventory.ClusterView, error) {
	return inventory.ClusterView{}, nil
}
func (*fakeInventory) ListRegistries(context.Context, authorization.Principal, int, string) (inventory.RegistryPage, error) {
	return inventory.RegistryPage{}, nil
}
func (*fakeInventory) GetRegistry(context.Context, authorization.Principal, string) (inventory.RegistryView, error) {
	return inventory.RegistryView{}, nil
}
func (*fakeInventory) CreateRegistry(context.Context, authorization.Principal, inventory.RegistryInput) (inventory.RegistryView, error) {
	return inventory.RegistryView{}, nil
}
func (*fakeInventory) UpdateRegistry(context.Context, authorization.Principal, string, inventory.UpdateRegistryInput) (inventory.RegistryView, error) {
	return inventory.RegistryView{}, nil
}
func (*fakeInventory) VerifyRegistry(context.Context, authorization.Principal, string, int64, string) (inventory.RegistryView, inventory.RegistryProbeView, bool, error) {
	return inventory.RegistryView{}, inventory.RegistryProbeView{}, true, nil
}
func (*fakeInventory) GetSetting(_ context.Context, p authorization.Principal) (inventory.SettingView, error) {
	if !p.InstanceAdmin {
		return inventory.SettingView{}, authorization.ErrDenied
	}
	return inventory.SettingView{OAuthEnabled: true, OAuthOfflineMaxDays: 30, AuditRetentionDays: 30, Revision: 3}, nil
}
func (*fakeInventory) UpdateSetting(_ context.Context, p authorization.Principal, input inventory.SettingInput, expectedRevision int64) (inventory.SettingView, error) {
	if !p.InstanceAdmin {
		return inventory.SettingView{}, authorization.ErrDenied
	}
	if input.OAuthEnabled == nil || input.OAuthOfflineMaxDays < 1 || input.OAuthOfflineMaxDays > 30 || input.AuditRetentionDays < 1 || input.AuditRetentionDays > 36500 {
		return inventory.SettingView{}, authorization.ErrInvalid
	}
	return inventory.SettingView{OAuthEnabled: *input.OAuthEnabled, OAuthOfflineMaxDays: input.OAuthOfflineMaxDays, AuditRetentionDays: input.AuditRetentionDays, Revision: expectedRevision + 1}, nil
}
func (*fakeInventory) GetDomainTLSSecret(context.Context, authorization.Principal, string) (inventory.DomainTLSView, error) {
	return inventory.DomainTLSView{}, nil
}
func (*fakeInventory) SetDomainTLSSecret(context.Context, authorization.Principal, string, string) (inventory.DomainTLSView, error) {
	return inventory.DomainTLSView{}, nil
}

type fakeAudit struct{}

func (*fakeAudit) List(context.Context, authorization.Principal, string, int, string) (audit.Page, error) {
	return audit.Page{}, nil
}

// fakeIdentity backs the instance user-management tools; the denied flag
// simulates real-time RBAC: non-admin principals are rejected by the domain.
type fakeIdentity struct{ created int }

func (*fakeIdentity) Current(context.Context, authorization.Principal) (identity.UserView, error) {
	return identity.UserView{ID: "self", Username: "self", Status: "ACTIVE"}, nil
}
func (*fakeIdentity) ListUsers(context.Context, authorization.Principal) ([]identity.UserView, error) {
	return []identity.UserView{{ID: "user_1", Username: "alice", Status: "ACTIVE"}}, nil
}
func (*fakeIdentity) SetUserStatus(context.Context, authorization.Principal, string, string) error {
	return nil
}
func (*fakeIdentity) SetUserInstanceAdmin(context.Context, authorization.Principal, string, bool) error {
	return nil
}
func (*fakeIdentity) CreatePasswordReset(context.Context, authorization.Principal, string) (string, error) {
	return "ym_otp_reset", nil
}
func (f *fakeIdentity) CreateUser(_ context.Context, p authorization.Principal, username string, _ bool) (identity.CreatedUser, error) {
	if !p.InstanceAdmin {
		return identity.CreatedUser{}, authorization.ErrDenied
	}
	if !p.HasScope(authscope.ScopePlatformWrite) {
		return identity.CreatedUser{}, authorization.ScopeDeniedError{Required: authscope.ScopePlatformWrite}
	}
	if username == "taken" {
		return identity.CreatedUser{}, authorization.ErrConflict
	}
	f.created++
	return identity.CreatedUser{
		User:            identity.UserView{ID: fmt.Sprintf("user_new_%d", f.created), Username: username, Status: "ACTIVE", AuthVersion: 1},
		ActivationToken: "ym_act_token" + fmt.Sprint(f.created),
		ExpiresAt:       time.Now().Add(24 * time.Hour),
	}, nil
}

// fakeOIDCProviders backs the OIDC provider management tools.
type fakeOIDCProviders struct{ names []string }

func (f *fakeOIDCProviders) List(context.Context, authorization.Principal) ([]oauth.OIDCProviderView, error) {
	out := make([]oauth.OIDCProviderView, 0, len(f.names))
	for i, name := range f.names {
		out = append(out, oauth.OIDCProviderView{ID: int64(i + 1), Name: name, Issuer: "https://idp.example", ClientID: "client_1", Enabled: true})
	}
	return out, nil
}
func (f *fakeOIDCProviders) Create(_ context.Context, p authorization.Principal, in oauth.OIDCProviderInput) (oauth.OIDCProviderView, error) {
	if !p.InstanceAdmin {
		return oauth.OIDCProviderView{}, authorization.ErrDenied
	}
	if in.Name == "" {
		return oauth.OIDCProviderView{}, authorization.ErrInvalid
	}
	f.names = append(f.names, in.Name)
	return oauth.OIDCProviderView{ID: int64(len(f.names)), Name: in.Name, DisplayName: in.DisplayName, Issuer: in.Issuer, ClientID: in.ClientID, Scopes: in.Scopes, Enabled: in.Enabled, AutoProvision: in.AutoProvision}, nil
}
func (f *fakeOIDCProviders) Update(_ context.Context, p authorization.Principal, id string, in oauth.OIDCProviderUpdateInput) (oauth.OIDCProviderView, error) {
	if !p.InstanceAdmin {
		return oauth.OIDCProviderView{}, authorization.ErrDenied
	}
	if id == "missing" {
		return oauth.OIDCProviderView{}, authorization.ErrNotFound
	}
	display := ""
	if in.DisplayName != nil {
		display = *in.DisplayName
	}
	return oauth.OIDCProviderView{ID: 1, Name: "corp", DisplayName: display, Enabled: in.Enabled != nil && *in.Enabled}, nil
}
func (*fakeOIDCProviders) Delete(_ context.Context, p authorization.Principal, id string) error {
	if !p.InstanceAdmin {
		return authorization.ErrDenied
	}
	if id == "missing" {
		return authorization.ErrNotFound
	}
	return nil
}

type fakeSources struct {
	mu      sync.Mutex
	seq     int
	uploads map[string]source.Upload
	blobs   map[string][]byte
	snaps   map[string]source.Snapshot
}

func (f *fakeSources) CreateUpload(_ context.Context, p authorization.Principal, ws, app string, in source.CreateInput) (source.Upload, error) {
	if !p.HasScope(authscope.ScopeAppDeploy) {
		return source.Upload{}, authorization.ScopeDeniedError{Required: authscope.ScopeAppDeploy}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads == nil {
		f.uploads = map[string]source.Upload{}
		f.blobs = map[string][]byte{}
		f.snaps = map[string]source.Snapshot{}
	}
	f.seq++
	u := source.Upload{
		ID: fmt.Sprintf("upl_%d", f.seq), WorkspaceID: ws, ApplicationID: app, State: "PENDING",
		ExpectedSize: in.Size, ExpectedSHA256: in.SHA256, Dockerfile: in.Dockerfile,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	f.uploads[u.ID] = u
	return u, nil
}

func (f *fakeSources) PutUpload(_ context.Context, _ authorization.Principal, _, _, uploadID string, r io.Reader) (source.Upload, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return source.Upload{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.uploads[uploadID]
	if !ok {
		return source.Upload{}, authorization.ErrNotFound
	}
	u.State = "UPLOADED"
	f.uploads[uploadID] = u
	f.blobs[uploadID] = data
	return u, nil
}

func (f *fakeSources) CompleteUpload(ctx context.Context, _ authorization.Principal, ws, app, uploadID string) (source.Snapshot, error) {
	f.mu.Lock()
	u, ok := f.uploads[uploadID]
	blob := f.blobs[uploadID]
	f.mu.Unlock()
	if !ok {
		return source.Snapshot{}, authorization.ErrNotFound
	}
	if len(blob) == 0 {
		// 模拟外部 PUT 已完成场景（供 source_upload_complete 单测）。
		snap := source.Snapshot{ID: "src_1", WorkspaceID: ws, ApplicationID: app, State: "READY", SHA256: u.ExpectedSHA256, Dockerfile: u.Dockerfile}
		f.mu.Lock()
		f.snaps[snap.ID] = snap
		f.mu.Unlock()
		return snap, nil
	}
	inspected, err := sourcearchive.Inspect(ctx, bytes.NewReader(blob), sourcearchive.ArchiveOptions{Dockerfile: u.Dockerfile, ExpectedSHA256: u.ExpectedSHA256})
	if err != nil {
		return source.Snapshot{}, err
	}
	snap := source.Snapshot{
		ID: "src_inline_1", WorkspaceID: ws, ApplicationID: app, State: "READY",
		SHA256: inspected.SHA256, CompressedBytes: inspected.CompressedBytes,
		ExpandedBytes: inspected.ExpandedBytes, FileBytes: inspected.FileBytes,
		EntryCount: int64(len(inspected.Entries)), Dockerfile: inspected.Dockerfile,
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	f.mu.Lock()
	f.snaps[snap.ID] = snap
	f.mu.Unlock()
	return snap, nil
}

func (f *fakeSources) GetSnapshot(_ context.Context, _ authorization.Principal, _, _, id string) (source.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.snaps[id]
	if !ok {
		return source.Snapshot{}, authorization.ErrNotFound
	}
	return v, nil
}

func (f *fakeSources) ListSnapshots(_ context.Context, _ authorization.Principal, _, _ string, limit int, _ string, readyOnly bool) (source.SnapshotPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := make([]source.Snapshot, 0, len(f.snaps))
	for _, snap := range f.snaps {
		if readyOnly && snap.State != "READY" {
			continue
		}
		items = append(items, snap)
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return source.SnapshotPage{Items: items}, nil
}

type authRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (t authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header = req.Header.Clone()
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(r)
}

func fixture(t *testing.T, enableOAuth bool) (*httptest.Server, *fakeApplications, *fakeConfig, *fakeBuild, *fakeDeployments) {
	t.Helper()
	apps := &fakeApplications{}
	configs := &fakeConfig{}
	builds := &fakeBuild{}
	deploys := &fakeDeployments{}
	patAuth := func(_ context.Context, token, resource string) (authorization.Principal, error) {
		if resource != "https://public.example/mcp" {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		switch token {
		case "ym_pat_admin":
			return authorization.Principal{UserID: "admin", InstanceAdmin: true, TokenID: "pat_1", Audience: resource, Scopes: authscope.AllBusinessScopes()}, nil
		case "ym_pat_member":
			return authorization.Principal{UserID: "member", InstanceAdmin: false, TokenID: "pat_2", Audience: resource, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}}, nil
		default:
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
	}
	var oauthAuth Authenticate
	if enableOAuth {
		oauthAuth = func(_ context.Context, token, resource string) (authorization.Principal, error) {
			if token != "oauth_good" || resource != "https://public.example/mcp" {
				return authorization.Principal{}, authorization.ErrUnauthenticated
			}
			return authorization.Principal{UserID: "admin", InstanceAdmin: true, AuthKind: "oauth", OAuthGrantID: "grant_1", OAuthTokenSignature: "sig_1", Audience: resource, Scopes: authscope.AllBusinessScopes()}, nil
		}
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: patAuth, AuthenticateOAuth: oauthAuth}, Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   apps,
		RuntimeConfigs: configs,
		Sources:        &fakeSources{},
		Builds:         builds,
		Deployments:    deploys,
		RuntimeLogs:    &fakeRuntimeLogs{},
		Inventory:      &fakeInventory{},
		Audit:          &fakeAudit{},
		OIDCProviders:  &fakeOIDCProviders{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(h), apps, configs, builds, deploys
}

func connectClient(t *testing.T, url, token string) *sdk.ClientSession {
	t.Helper()
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: authRoundTripper{token, http.DefaultTransport}}, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("SDK initialize: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func call(t *testing.T, s *sdk.ClientSession, name string, args any) *sdk.CallToolResult {
	t.Helper()
	v, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return v
}

func contentJSON(t *testing.T, v *sdk.CallToolResult) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHTTPAuthenticatePATAndOAuthAndMetadata(t *testing.T) {
	ts, _, _, _, _ := fixture(t, true)
	defer ts.Close()
	resp, err := http.Get(ts.URL + MetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Contains(body, []byte(`"resource":"https://public.example/mcp"`)) || !bytes.Contains(body, []byte(`"workspace"`)) || !bytes.Contains(body, []byte(`"app:deploy"`)) || !bytes.Contains(body, []byte(`"offline_access"`)) {
		t.Fatalf("metadata: %d %s", resp.StatusCode, body)
	}
	for _, tc := range []struct {
		path, auth, origin string
		code               int
	}{
		{ResourcePath, "", "", 401},
		{ResourcePath, "Bearer bad", "", 401},
		{ResourcePath, "Bearer ym_pat_bad", "", 401},
		{"/mcp/apps/app_a", "Bearer oauth_good", "", 404},
		{ResourcePath + "?access_token=good", "Bearer oauth_good", "", 400},
		{ResourcePath, "Bearer ym_pat_admin", "https://evil.example", 403},
	} {
		req, _ := http.NewRequest("POST", ts.URL+tc.path, strings.NewReader("{}"))
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Errorf("%s: got %d want %d", tc.path, resp.StatusCode, tc.code)
		}
		if tc.code == 401 && !strings.Contains(resp.Header.Get("WWW-Authenticate"), MetadataPath) {
			t.Error("缺少 resource_metadata")
		}
	}
	// 未启用 OAuth 时，PAT 仍可接入 /mcp，OAuth 元数据返回 404。
	patOnly, _, _, _, _ := fixture(t, false)
	defer patOnly.Close()
	resp, err = http.Get(patOnly.URL + MetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("未启用 OAuth 元数据状态=%d", resp.StatusCode)
	}
	s := connectClient(t, patOnly.URL+ResourcePath, "ym_pat_admin")
	if got := call(t, s, "workspace_list", map[string]any{}); got.IsError || !strings.Contains(contentJSON(t, got), "ws_a") {
		t.Fatalf("PAT-only MCP 调用失败: %s", contentJSON(t, got))
	}
}

func TestSDKModularToolsSecurityAndParity(t *testing.T) {
	ts, apps, _, builds, _ := fixture(t, true)
	defer ts.Close()
	for _, token := range []string{"ym_pat_admin", "oauth_good"} {
		s := connectClient(t, ts.URL+ResourcePath, token)
		list, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]*sdk.Tool{}
		for _, tool := range list.Tools {
			seen[tool.Name] = tool
		}
		for _, name := range []string{"me_get", "workspace_list", "workspace_create", "workspace_member_add", "user_create", "app_get", "app_create", "app_environments_list", "app_environment_enable", "app_environment_disable", "environment_list", "platform_environment_create", "platform_environment_update", "platform_environment_delete", "platform_environment_set_default", "deployment_promote", "runtime_config_get", "runtime_config_save", "runtime_config_compare", "runtime_config_restore", "source_snapshot_get", "source_snapshot_list", "source_upload_create", "source_upload_complete", "source_upload_files", "build_config_save", "build_create", "build_cancel", "build_retry", "build_logs", "execution_resolve", "audit_list", "platform_cluster_list", "runtime_setting_get", "runtime_setting_update", "oidc_provider_list", "oidc_provider_create", "oidc_provider_update", "oidc_provider_delete"} {
			if seen[name] == nil {
				t.Errorf("缺少工具 %s", name)
			}
		}
		for _, name := range []string{"workspace_invitation_list", "workspace_invitation_create", "workspace_invitation_revoke", "platform_allocation_get", "platform_allocation_set", "platform_node_list", "platform_node_get", "platform_node_create", "platform_node_update", "platform_node_registration_create", "platform_node_disable", "platform_node_enable", "platform_node_qualification_list", "platform_node_qualification_register", "platform_node_qualification_revoke", "platform_settings_get", "platform_workspace_self_create_set", "platform_policy_get", "platform_policy_save", "source_preview"} {
			if seen[name] != nil {
				t.Errorf("已删除概念的工具不应再注册: %s", name)
			}
		}
		got := call(t, s, "app_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
		if got.IsError || !strings.Contains(contentJSON(t, got), "app_a") {
			t.Fatalf("app_get: %+v", got)
		}
		if apps.lastApp != "app_a" || apps.lastWorkspace != "ws_a" {
			t.Fatal("应用或空间未透传")
		}
		if got = call(t, s, "app_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "unknown": 1}); !got.IsError {
			t.Fatal("未知参数必须拒绝")
		}
		got = call(t, s, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
		if got.IsError || strings.Contains(contentJSON(t, got), "do-not-return") {
			t.Fatal("敏感配置泄漏")
		}
		got = call(t, s, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "revision": 1})
		if got.IsError || !strings.Contains(contentJSON(t, got), `"revision":1`) {
			t.Fatalf("历史运行配置查询失败: %s", contentJSON(t, got))
		}
		got = call(t, s, "execution_resolve", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
		if got.IsError || !strings.Contains(contentJSON(t, got), `"policyRevision":5`) {
			t.Fatalf("策略解析失败: %s", contentJSON(t, got))
		}
		gen := int64(3)
		in := map[string]any{
			"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "src_1",
			"configRevision": 0, "expectedPolicyRevision": 5, "overrides": map[string]any{},
			"idempotencyKey": "key-1", "autoDeploy": true, "runtimeConfigRevision": 2,
			"expectedServingRelease": "", "expectedRuntimeGeneration": gen,
		}
		if v := call(t, s, "build_create", in); v.IsError || builds.last.IdempotencyKey != "key-1" || builds.last.ExpectedRuntimeGeneration == nil || *builds.last.ExpectedRuntimeGeneration != 3 {
			t.Fatalf("创建构建参数绑定错误: %s %+v", contentJSON(t, v), builds.last)
		}
	}
	// 普通成员 PAT 在平台管理接口应收到 PERMISSION_DENIED（与页面一致，不提权）。
	memberSession := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")
	denied := call(t, memberSession, "platform_cluster_list", map[string]any{})
	if !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("普通成员越权访问平台集群未拒绝: %s", contentJSON(t, denied))
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"user_create", map[string]any{"username": "eve"}},
		{"runtime_setting_update", map[string]any{"oauthEnabled": true, "oauthOfflineMaxDays": 30, "auditRetentionDays": 30, "expectedRevision": 3}},
		{"oidc_provider_create", map[string]any{"name": "corp", "issuer": "https://idp.example", "clientId": "c1"}},
		{"oidc_provider_delete", map[string]any{"providerId": "1"}},
		{"workspace_member_add", map[string]any{"workspaceId": "ws_a", "username": "alice", "role": "member"}},
		{"app_environment_disable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "env_staging"}},
		{"platform_environment_create", map[string]any{"slug": "dev", "name": "开发", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1"}},
		{"platform_environment_update", map[string]any{"environmentId": "env_prod", "name": "n", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1", "expectedRevision": 1}},
		{"platform_environment_delete", map[string]any{"environmentId": "env_prod"}},
		{"platform_environment_set_default", map[string]any{"environmentId": "env_staging"}},
	} {
		denied = call(t, memberSession, tc.name, tc.args)
		if !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
			t.Fatalf("普通成员调用 %s 未拒绝: %s", tc.name, contentJSON(t, denied))
		}
	}
}

func TestMCPNewDomainCapabilities(t *testing.T) {
	ts, _, _, _, _ := fixture(t, true)
	defer ts.Close()
	s := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")

	// 1. user_create：全局管理员建号并拿到一次性激活令牌。
	created := call(t, s, "user_create", map[string]any{"username": "bob", "instanceAdmin": false})
	createdJSON := contentJSON(t, created)
	if created.IsError || !strings.Contains(createdJSON, `"activationToken":"ym_act_token`) || !strings.Contains(createdJSON, `"username":"bob"`) || !strings.Contains(createdJSON, `"expiresAt"`) {
		t.Fatalf("user_create 异常: %s", createdJSON)
	}
	if conflict := call(t, s, "user_create", map[string]any{"username": "taken"}); !conflict.IsError || !strings.Contains(contentJSON(t, conflict), "CONFLICT") {
		t.Fatalf("user_create 重复用户名未返回冲突: %s", contentJSON(t, conflict))
	}

	// 2. workspace_member_add：直加现有用户；未知用户返回 NOT_FOUND。
	added := call(t, s, "workspace_member_add", map[string]any{"workspaceId": "ws_a", "username": "alice", "role": "member"})
	if added.IsError || !strings.Contains(contentJSON(t, added), `"username":"alice"`) || !strings.Contains(contentJSON(t, added), `"role":"member"`) {
		t.Fatalf("workspace_member_add 异常: %s", contentJSON(t, added))
	}
	if missing := call(t, s, "workspace_member_add", map[string]any{"workspaceId": "ws_a", "username": "ghost", "role": "member"}); !missing.IsError || !strings.Contains(contentJSON(t, missing), "NOT_FOUND") {
		t.Fatalf("workspace_member_add 未知用户未拒绝: %s", contentJSON(t, missing))
	}

	// 3. OIDC 提供商 CRUD：create 后 list 可见，update/delete 生效。
	if got := call(t, s, "oidc_provider_create", map[string]any{"name": "corp", "displayName": "企业 SSO", "issuer": "https://idp.example", "clientId": "client_1", "clientSecret": "never-return", "enabled": true}); got.IsError || !strings.Contains(contentJSON(t, got), `"name":"corp"`) {
		t.Fatalf("oidc_provider_create 异常: %s", contentJSON(t, got))
	}
	listed := call(t, s, "oidc_provider_list", map[string]any{})
	if listed.IsError || !strings.Contains(contentJSON(t, listed), `"name":"corp"`) || strings.Contains(contentJSON(t, listed), "never-return") {
		t.Fatalf("oidc_provider_list 异常或泄漏密钥: %s", contentJSON(t, listed))
	}
	updated := call(t, s, "oidc_provider_update", map[string]any{"providerId": "1", "displayName": "新展示名", "enabled": false})
	if updated.IsError || !strings.Contains(contentJSON(t, updated), `"displayName":"新展示名"`) {
		t.Fatalf("oidc_provider_update 异常: %s", contentJSON(t, updated))
	}
	if missing := call(t, s, "oidc_provider_delete", map[string]any{"providerId": "missing"}); !missing.IsError || !strings.Contains(contentJSON(t, missing), "NOT_FOUND") {
		t.Fatalf("oidc_provider_delete 未知 ID 未拒绝: %s", contentJSON(t, missing))
	}

	// Read the effective policy and update it with optimistic concurrency.
	setting := call(t, s, "runtime_setting_get", map[string]any{})
	if setting.IsError || !strings.Contains(contentJSON(t, setting), `"auditRetentionDays":30`) {
		t.Fatalf("runtime_setting_get 异常: %s", contentJSON(t, setting))
	}
	updatedSetting := call(t, s, "runtime_setting_update", map[string]any{"oauthEnabled": true, "oauthOfflineMaxDays": 30, "auditRetentionDays": 60, "expectedRevision": 3})
	if updatedSetting.IsError || !strings.Contains(contentJSON(t, updatedSetting), `"revision":4`) {
		t.Fatalf("runtime_setting_update 异常: %s", contentJSON(t, updatedSetting))
	}
	if bad := call(t, s, "runtime_setting_update", map[string]any{"oauthEnabled": true, "oauthOfflineMaxDays": 30, "auditRetentionDays": 36501, "expectedRevision": 4}); !bad.IsError || !strings.Contains(contentJSON(t, bad), "INVALID_ARGUMENT") {
		t.Fatal("invalid retention accepted")
	}
	if bad := call(t, s, "runtime_setting_update", map[string]any{"oauthOfflineMaxDays": 30, "auditRetentionDays": 30, "expectedRevision": 4}); !bad.IsError || !strings.Contains(contentJSON(t, bad), "oauthEnabled") {
		t.Fatalf("missing oauthEnabled: isError=%v body=%s", bad.IsError, contentJSON(t, bad))
	}
	if bad := call(t, s, "runtime_setting_update", map[string]any{"oauthEnabled": true, "oauthOfflineMaxDays": 31, "auditRetentionDays": 30, "expectedRevision": 4}); !bad.IsError || !strings.Contains(contentJSON(t, bad), "INVALID_ARGUMENT") {
		t.Fatal("invalid oauthOfflineMaxDays accepted")
	}
}

func TestMCPSourceUploadFilesAndSessionFlow(t *testing.T) {
	ts, _, _, _, _ := fixture(t, true)
	defer ts.Close()
	s := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")

	// 1. 远程 MCP 小规模直传（utf8 + base64）并通过真实 sourcearchive.Inspect 校验。
	res := call(t, s, "source_upload_files", map[string]any{
		"workspaceId":   "ws_a",
		"applicationId": "app_a",
		"files": []map[string]any{
			{"path": "Dockerfile", "content": "FROM scratch\n"},
			{"path": "main.go", "content": "package main\nfunc main() {}\n"},
			{"path": "assets/logo.bin", "content": base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47}), "encoding": "base64"},
		},
	})
	if res.IsError || !strings.Contains(contentJSON(t, res), `"id":"src_inline_1"`) || !strings.Contains(contentJSON(t, res), `"dockerfile":"Dockerfile"`) {
		t.Fatalf("source_upload_files 失败: %s", contentJSON(t, res))
	}

	// 2. 敏感文件与非法路径在服务端被拦截。
	badSensitive := call(t, s, "source_upload_files", map[string]any{
		"workspaceId":   "ws_a",
		"applicationId": "app_a",
		"files":         []map[string]any{{"path": ".env", "content": "SECRET=1"}},
	})
	if !badSensitive.IsError || !strings.Contains(contentJSON(t, badSensitive), "INVALID_ARGUMENT") {
		t.Fatalf("敏感文件未被拦截: %s", contentJSON(t, badSensitive))
	}
	badBase64 := call(t, s, "source_upload_files", map[string]any{
		"workspaceId":   "ws_a",
		"applicationId": "app_a",
		"files":         []map[string]any{{"path": "a.bin", "content": "not-valid-base64!!!", "encoding": "base64"}},
	})
	if !badBase64.IsError || !strings.Contains(contentJSON(t, badBase64), "INVALID_ARGUMENT") {
		t.Fatalf("无效 base64 未被拦截: %s", contentJSON(t, badBase64))
	}

	// 3. 大文件上传会话：source_upload_create 返回 transferPath 与 transferUrl，source_upload_complete 返回快照。
	created := call(t, s, "source_upload_create", map[string]any{
		"workspaceId":   "ws_a",
		"applicationId": "app_a",
		"size":          1024,
		"sha256":        strings.Repeat("a", 64),
	})
	createdJSON := contentJSON(t, created)
	if created.IsError || !strings.Contains(createdJSON, `"/transfer/w/ws_a/apps/app_a/uploads/upl_2"`) || !strings.Contains(createdJSON, `"https://public.example/transfer/w/ws_a/apps/app_a/uploads/upl_2"`) {
		t.Fatalf("source_upload_create 异常: %s", createdJSON)
	}
	completed := call(t, s, "source_upload_complete", map[string]any{
		"workspaceId":   "ws_a",
		"applicationId": "app_a",
		"uploadId":      "upl_2",
	})
	if completed.IsError || !strings.Contains(contentJSON(t, completed), `"id":"src_1"`) {
		t.Fatalf("source_upload_complete 异常: %s", contentJSON(t, completed))
	}
}

func TestNewHandlerRejectsInvalidConfiguration(t *testing.T) {
	apps := &fakeApplications{}
	auth := func(context.Context, string, string) (authorization.Principal, error) {
		return authorization.Principal{}, errors.New("invalid")
	}
	for _, base := range []string{"http://public.example", "https://user:pass@example.com", "https://example.com/sub", "https://example.com?token=x"} {
		if _, err := NewHTTPHandler(Config{PublicBaseURL: base, AuthenticatePAT: auth}, Services{Applications: apps}); err == nil {
			t.Fatalf("错误接受 %s", base)
		}
	}
	if _, err := NewHTTPHandler(Config{PublicBaseURL: "https://example.com"}, Services{Applications: apps}); err == nil {
		t.Fatal("必须至少提供一种认证器")
	}
}

func TestMCPHierarchicalScopesEnforced(t *testing.T) {
	apps := &fakeApplications{}
	services := Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   apps,
		Sources:        &fakeSources{},
		Inventory:      &fakeInventory{},
		RuntimeConfigs: &fakeConfig{},
	}
	handler, err := NewHTTPHandler(Config{
		PublicBaseURL: "https://public.example",
		AuthenticatePAT: func(_ context.Context, token, audience string) (authorization.Principal, error) {
			switch token {
			case "ym_pat_ro":
				return authorization.Principal{UserID: "u1", TokenID: "t1", Audience: audience, InstanceAdmin: true, Scopes: authscope.DefaultReadOnlyScopes()}, nil
			case "ym_pat_ci":
				return authorization.Principal{UserID: "u1", TokenID: "t3", Audience: audience, InstanceAdmin: true, Scopes: []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopeAppDeploy}}, nil
			case "ym_pat_rw":
				return authorization.Principal{UserID: "u1", TokenID: "t2", Audience: audience, InstanceAdmin: true, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp, authscope.ScopePlatform}}, nil
			default:
				return authorization.Principal{}, authorization.ErrUnauthenticated
			}
		},
		AuthenticateOAuth: func(_ context.Context, token, audience string) (authorization.Principal, error) {
			if token == "oauth_ro" {
				return authorization.Principal{UserID: "u1", AuthKind: "oauth", OAuthGrantID: "g1", OAuthTokenSignature: "s1", Audience: audience, InstanceAdmin: true, Scopes: authscope.DefaultReadOnlyScopes()}, nil
			}
			return authorization.Principal{}, authorization.ErrUnauthenticated
		},
	}, services)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(handler)
	defer ts.Close()

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "read-only PAT", token: "ym_pat_ro"},
		{name: "read-only OAuth", token: "oauth_ro"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := connectClientWithTLS(t, ts.Client(), ts.URL+ResourcePath, tc.token)
			for _, readCall := range []struct {
				tool string
				args map[string]any
			}{
				{tool: "me_get", args: map[string]any{}},
				{tool: "workspace_list", args: map[string]any{}},
				{tool: "runtime_config_get", args: map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
			} {
				res := call(t, s, readCall.tool, readCall.args)
				if res.IsError {
					t.Fatalf("%s denied for %s: %s", readCall.tool, tc.name, contentJSON(t, res))
				}
			}
			for _, writeCall := range []struct {
				tool      string
				args      map[string]any
				wantScope string
			}{
				{tool: "workspace_create", args: map[string]any{"name": "Blocked", "slug": "blocked-ws"}, wantScope: authscope.ScopePlatformWrite},
				{tool: "app_create", args: map[string]any{"workspaceId": "ws_a", "name": "blocked-app", "idempotencyKey": "k1"}, wantScope: authscope.ScopeAppManage},
				{tool: "source_upload_files", args: map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "files": []map[string]any{{"path": "Dockerfile", "content": "FROM scratch\n"}}}, wantScope: authscope.ScopeAppDeploy},
				{tool: "user_create", args: map[string]any{"username": "blockeduser"}, wantScope: authscope.ScopePlatformWrite},
			} {
				res := call(t, s, writeCall.tool, writeCall.args)
				body := contentJSON(t, res)
				if !res.IsError || !strings.Contains(body, "PERMISSION_DENIED") || !strings.Contains(body, writeCall.wantScope) {
					t.Fatalf("%s was not denied with scope %s for %s: isError=%v body=%s", writeCall.tool, writeCall.wantScope, tc.name, res.IsError, body)
				}
			}
		})
	}

	ciSession := connectClientWithTLS(t, ts.Client(), ts.URL+ResourcePath, "ym_pat_ci")
	if res := call(t, ciSession, "workspace_create", map[string]any{"name": "Blocked", "slug": "blocked-ws"}); !res.IsError || !strings.Contains(contentJSON(t, res), authscope.ScopePlatformWrite) {
		t.Fatalf("CI PAT should be denied workspace_create: %s", contentJSON(t, res))
	}

	rwSession := connectClientWithTLS(t, ts.Client(), ts.URL+ResourcePath, "ym_pat_rw")
	res := call(t, rwSession, "workspace_create", map[string]any{"name": "Allowed", "slug": "allowed-ws"})
	if res.IsError {
		t.Fatalf("full PAT denied workspace_create: %s", contentJSON(t, res))
	}
}

func connectClientWithTLS(t *testing.T, client *http.Client, endpoint, token string) *sdk.ClientSession {
	t.Helper()
	httpClient := &http.Client{
		Transport: authRoundTripper{token, client.Transport},
	}
	c := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := c.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestMCPDeploymentPodTools covers the runtime_pods, runtime_pod_events, and
// runtime_pod_restart tools end to end against the fakes, plus the
// runtime_metrics podUid drilldown: success round trips, validation guards,
// worker error mapping, restart audit recording, and zero namespace leakage.
func TestMCPDeploymentPodTools(t *testing.T) {
	const baseURL = "https://public.example"
	const resource = baseURL + ResourcePath
	patAuth := func(_ context.Context, token, res string) (authorization.Principal, error) {
		if token != "ym_pat_pods" || res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{UserID: "pods-admin", InstanceAdmin: true, TokenID: "pat_pods", Audience: resource, Scopes: authscope.AllBusinessScopes()}, nil
	}
	deploys := &fakeDeployments{}
	logs := &fakeRuntimeLogs{}
	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   &fakeApplications{},
		RuntimeConfigs: &fakeConfig{},
		Sources:        &fakeSources{},
		Builds:         &fakeBuild{},
		Deployments:    deploys,
		RuntimeLogs:    logs,
		Inventory:      &fakeInventory{},
		Audit:          &fakeAudit{},
		OIDCProviders:  &fakeOIDCProviders{},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_pods")

	// runtime_pods: full projection, release pointers, current-release marks.
	res := call(t, session, "runtime_pods", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	if res.IsError {
		t.Fatalf("runtime_pods failed: %s", contentJSON(t, res))
	}
	body := contentJSON(t, res)
	for _, want := range []string{`"clusterId":"cluster-1"`, `"workloadName":"app_a-default"`, `"servingReleaseId":"rel_serving"`, `"desiredReleaseId":"rel_desired"`, `"name":"app-a-default-0"`, `"nodeName":"node-a"`, `"podIp":"10.0.0.5"`, `"cpuUsageMilli":55`, `"isCurrentRelease":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("runtime_pods missing %s in %s", want, body)
		}
	}
	if strings.Contains(body, "namespace") {
		t.Fatalf("runtime_pods leaks namespace: %s", body)
	}
	// The second pod runs the serving release while the desired differs.
	if !strings.Contains(body, `"name":"app-a-default-1"`) {
		t.Fatalf("runtime_pods missing second pod: %s", body)
	}

	// runtime_pod_events: round trip and validation guards.
	res = call(t, session, "runtime_pod_events", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0", "limit": 20})
	if res.IsError {
		t.Fatalf("runtime_pod_events failed: %s", contentJSON(t, res))
	}
	body = contentJSON(t, res)
	for _, want := range []string{`"podName":"app-a-default-0"`, `"podUid":"pod-uid-0"`, `"reason":"BackOff"`, `"truncated":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("runtime_pod_events missing %s in %s", want, body)
		}
	}
	logs.mu.Lock()
	eventsReq := logs.eventsReq
	logs.mu.Unlock()
	if eventsReq == nil || eventsReq.Limit != 20 || eventsReq.PodName != "app-a-default-0" || eventsReq.Namespace == "" || eventsReq.DeploymentSlot != "default" {
		t.Fatalf("unexpected events wire request: %+v", eventsReq)
	}
	if res := call(t, session, "runtime_pod_events", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "../evil"}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("bad pod name = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}
	if res := call(t, session, "runtime_pod_events", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0", "limit": -1}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("negative limit = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}

	// runtime_metrics podUid drilldown forwards the resolved pod UID.
	res = call(t, session, "runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podUid": "pod-uid-0"})
	if res.IsError {
		t.Fatalf("runtime_metrics failed: %s", contentJSON(t, res))
	}
	deploys.mu.Lock()
	gotPodUID := deploys.lastPodUID
	deploys.mu.Unlock()
	if gotPodUID != "pod-uid-0" {
		t.Fatalf("runtime_metrics podUid not forwarded: %q", gotPodUID)
	}
	if !strings.Contains(contentJSON(t, res), `"PodUID":"pod-uid-0"`) {
		t.Fatalf("runtime_metrics sample missing podUid: %s", contentJSON(t, res))
	}
	if res := call(t, session, "runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podUid": strings.Repeat("u", 129)}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("oversized podUid = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}

	// runtime_pod_restart: success records the audit via the domain fake.
	res = call(t, session, "runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0", "podUid": "pod-uid-0"})
	if res.IsError {
		t.Fatalf("runtime_pod_restart failed: %s", contentJSON(t, res))
	}
	body = contentJSON(t, res)
	if !strings.Contains(body, `"podName":"app-a-default-0"`) || !strings.Contains(body, `"podUid":"pod-uid-0"`) {
		t.Fatalf("restart response mismatch: %s", body)
	}
	deploys.mu.Lock()
	auditPod, auditUID := deploys.lastAuditPod, deploys.lastAuditUID
	deploys.mu.Unlock()
	if auditPod != "app-a-default-0" || auditUID != "pod-uid-0" {
		t.Fatalf("restart audit not recorded: pod=%q uid=%q", auditPod, auditUID)
	}

	// Worker error codes map onto tool error codes.
	logs.restartCode = "CONFLICT"
	if res := call(t, session, "runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0", "podUid": "stale"}); !res.IsError || !strings.Contains(contentJSON(t, res), "CONFLICT") {
		t.Fatalf("conflict restart = %s, want CONFLICT", contentJSON(t, res))
	}
	deploys.mu.Lock()
	auditPod = deploys.lastAuditPod
	deploys.mu.Unlock()
	if auditPod != "app-a-default-0" {
		t.Fatalf("conflicted restart must not record audit, last=%q", auditPod)
	}
	logs.restartCode = ""

	// Validation guards.
	if res := call(t, session, "runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "bad name!"}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("bad pod name restart = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}
	if res := call(t, session, "runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0", "podUid": strings.Repeat("u", 129)}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("oversized podUid restart = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}

	// An undeployed target surfaces FAILED_PRECONDITION.
	deploys.restartTarget = true
	if res := call(t, session, "runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app-a-default-0"}); !res.IsError || !strings.Contains(contentJSON(t, res), "FAILED_PRECONDITION") {
		t.Fatalf("undeployed restart = %s, want FAILED_PRECONDITION", contentJSON(t, res))
	}
	deploys.restartTarget = false
}

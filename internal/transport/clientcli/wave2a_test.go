package clientcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
)

// runCLIStdin mirrors runCLI but feeds standard input, which --token-stdin,
// --value-stdin and the exec pipe mode consume.
func runCLIStdin(ctx context.Context, dir, server, input string, args ...string) (string, string, error) {
	cmd := Command()
	var out, errout strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errout)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs(append([]string{"--config-dir", dir, "--server", server, "--allow-local-http"}, args...))
	err := cmd.ExecuteContext(ctx)
	return out.String(), errout.String(), err
}

// findSubcommand locates a command by its first Use word within the tree.
func findSubcommand(root *cobra.Command, path ...string) *cobra.Command {
	current := root
	for _, name := range path {
		var next *cobra.Command
		for _, child := range current.Commands() {
			if strings.Fields(child.Use)[0] == name {
				next = child
				break
			}
		}
		if next == nil {
			return nil
		}
		current = next
	}
	return current
}

// fakeServer mounts typed connect handlers behind the /api prefix the CLI
// client expects.
type fakeServer struct {
	*httptest.Server
}

func mountHandlers(t *testing.T, mounts ...struct {
	path    string
	handler http.Handler
}) *fakeServer {
	t.Helper()
	mux := http.NewServeMux()
	for _, mount := range mounts {
		mux.Handle("/api"+mount.path, http.StripPrefix("/api", mount.handler))
	}
	server := &fakeServer{Server: httptest.NewServer(mux)}
	t.Cleanup(server.Close)
	return server
}

// fakeCatalog implements CatalogService for the template command tests.
type fakeCatalog struct {
	platformv1connect.UnimplementedCatalogServiceHandler
	mu          sync.Mutex
	deployReq   *platformv1.DeployTemplateRequest
	deployCalls int
}

func (f *fakeCatalog) ListTemplates(_ context.Context, r *connect.Request[platformv1.ListTemplatesRequest]) (*connect.Response[platformv1.ListTemplatesResponse], error) {
	if r.Header().Get("Authorization") != "Bearer tpl-token" {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	return connect.NewResponse(&platformv1.ListTemplatesResponse{Templates: []*platformv1.CatalogTemplate{
		{Id: "postgres", Name: "PostgreSQL", Category: "DATABASE", RuntimeType: "TCP", Port: 5432, DefaultVersion: "16", Source: "BUILTIN", Enabled: true, Summary: "关系数据库"},
		{Id: "redis", Name: "Redis", Category: "DATABASE", RuntimeType: "TCP", Port: 6379, DefaultVersion: "7", Source: "BUILTIN", Enabled: true},
	}}), nil
}

func (f *fakeCatalog) GetTemplate(_ context.Context, r *connect.Request[platformv1.GetTemplateRequest]) (*connect.Response[platformv1.GetTemplateResponse], error) {
	if r.Msg.TemplateId != "redis" {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&platformv1.GetTemplateResponse{Template: &platformv1.CatalogTemplate{
		Id: "redis", Name: "Redis", Category: "DATABASE", RuntimeType: "TCP", Port: 6379, DefaultVersion: "7", Source: "BUILTIN", Enabled: true,
		Variables: []*platformv1.TemplateVariableSpec{{Name: "REDIS_PASSWORD", Label: "密码", Sensitive: true, AutoGenerate: true}},
	}}), nil
}

func (f *fakeCatalog) DeployTemplate(_ context.Context, r *connect.Request[platformv1.DeployTemplateRequest]) (*connect.Response[platformv1.DeployTemplateResponse], error) {
	f.mu.Lock()
	f.deployReq = r.Msg
	f.deployCalls++
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.DeployTemplateResponse{
		Application: &platformv1.Application{Id: "a9", Name: "my-cache", WorkspaceId: "w1"},
		Operation:   &platformv1.DeploymentOperation{Id: "op1", State: "SUCCEEDED"},
	}), nil
}

func TestTemplateCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "tpl-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	catalog := &fakeCatalog{}
	path, handler := platformv1connect.NewCatalogServiceHandler(catalog)
	server := mountHandlers(t, struct {
		path    string
		handler http.Handler
	}{path, handler})
	ctx := context.Background()
	dir := configDir(t)

	out, _, err := runCLI(ctx, dir, server.URL, "template", "list")
	if err != nil || !strings.Contains(out, `"id":"postgres"`) {
		t.Fatalf("template list: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "template", "list", "--output", "table")
	if err != nil {
		t.Fatalf("template list table: %v", err)
	}
	for _, want := range []string{"SLUG", "NAME", "CATEGORY", "RUNTIME", "postgres", "PostgreSQL", "DATABASE", "5432", "redis"} {
		if !strings.Contains(out, want) {
			t.Errorf("template table missing %q in %q", want, out)
		}
	}
	out, _, err = runCLI(ctx, dir, server.URL, "template", "get", "redis")
	if err != nil || !strings.Contains(out, `"REDIS_PASSWORD"`) {
		t.Fatalf("template get: %s %v", out, err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "template", "deploy", "redis"); err == nil {
		t.Fatalf("deploy without --name must fail")
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "template", "deploy", "redis", "--name", "x", "--param", "novalue"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("deploy with bad --param: %v", err)
	}
	out, _, err = runCLIStdin(ctx, dir, server.URL, "", "template", "deploy", "redis", "--name", "my-cache", "--param", "REDIS_PASSWORD=secret123", "--param", "memory=256", "--idempotency-key", "tpl-key-1")
	if err != nil || !strings.Contains(out, `"a9"`) {
		t.Fatalf("template deploy: %s %v", out, err)
	}
	if catalog.deployReq.GetWorkspaceId() != "w1" || catalog.deployReq.GetName() != "my-cache" || catalog.deployReq.GetTemplateId() != "redis" || catalog.deployReq.GetIdempotencyKey() != "tpl-key-1" {
		t.Fatalf("unexpected deploy request: %v", catalog.deployReq)
	}
	if catalog.deployReq.GetOverrides()["REDIS_PASSWORD"] != "secret123" || catalog.deployReq.GetOverrides()["memory"] != "256" || len(catalog.deployReq.GetOverrides()) != 2 {
		t.Fatalf("unexpected overrides: %v", catalog.deployReq.GetOverrides())
	}
	// --env must fail closed: exit 2 and no DeployTemplate RPC at all.
	before := catalog.deployCalls
	if _, _, err = runCLI(ctx, dir, server.URL, "template", "deploy", "redis", "--name", "x", "--env", "staging"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("deploy with --env must exit 2, got %v", err)
	}
	if catalog.deployCalls != before {
		t.Fatalf("--env must not reach DeployTemplate: %d extra calls", catalog.deployCalls-before)
	}
}

// fakeApplication serves the slot listing and application lookups the backup
// command uses to resolve --env/--deployment onto the deployment-slot ID.
type fakeApplication struct {
	platformv1connect.UnimplementedApplicationServiceHandler
	mu       sync.Mutex
	restore  *platformv1.CreateRestoreRequest
	appCalls int
}

func (f *fakeApplication) ListApplicationDeployments(_ context.Context, r *connect.Request[platformv1.ListApplicationDeploymentsRequest]) (*connect.Response[platformv1.ListApplicationDeploymentsResponse], error) {
	if r.Header().Get("Authorization") != "Bearer backup-token" {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	return connect.NewResponse(&platformv1.ListApplicationDeploymentsResponse{Deployments: []*platformv1.ApplicationDeployment{
		{Id: "9", Slug: "default", Name: "默认部署", EnvironmentId: "7", EnvironmentSlug: "prod"},
		{Id: "11", Slug: "canary", Name: "Canary", EnvironmentId: "8", EnvironmentSlug: "staging"},
	}}), nil
}

func (f *fakeApplication) GetApplication(_ context.Context, r *connect.Request[platformv1.GetApplicationRequest]) (*connect.Response[platformv1.GetApplicationResponse], error) {
	f.mu.Lock()
	f.appCalls++
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.GetApplicationResponse{Application: &platformv1.Application{Id: "a1", Name: "myapp", WorkspaceId: "w1"}}), nil
}

// fakeBackup implements BackupService and records every request.
type fakeBackup struct {
	platformv1connect.UnimplementedBackupServiceHandler
	mu       sync.Mutex
	policy   *platformv1.SaveBackupPolicyRequest
	create   *platformv1.CreateBackupRequest
	list     *platformv1.ListBackupsRequest
	delete_  *platformv1.DeleteBackupRequest
	restore  *platformv1.CreateRestoreRequest
	restores *platformv1.ListRestoresRequest
}

func (f *fakeBackup) GetBackupPolicy(_ context.Context, r *connect.Request[platformv1.GetBackupPolicyRequest]) (*connect.Response[platformv1.GetBackupPolicyResponse], error) {
	return connect.NewResponse(&platformv1.GetBackupPolicyResponse{Supported: true, Engine: "POSTGRES", Policy: &platformv1.BackupPolicy{
		Id: "p1", Enabled: true, Engine: "POSTGRES", CronExpr: "*/5 * * * *", RetentionCount: 7, StorageTargetId: "3", StorageTargetName: "cold-store", EncryptBackups: true, Revision: 4,
	}}), nil
}

func (f *fakeBackup) SaveBackupPolicy(_ context.Context, r *connect.Request[platformv1.SaveBackupPolicyRequest]) (*connect.Response[platformv1.SaveBackupPolicyResponse], error) {
	f.mu.Lock()
	f.policy = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.SaveBackupPolicyResponse{Policy: &platformv1.BackupPolicy{Id: "p1", Enabled: true, Revision: 5}}), nil
}

func (f *fakeBackup) CreateBackup(_ context.Context, r *connect.Request[platformv1.CreateBackupRequest]) (*connect.Response[platformv1.CreateBackupResponse], error) {
	f.mu.Lock()
	f.create = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.CreateBackupResponse{Backup: &platformv1.BackupRecord{Id: "b1", State: "QUEUED", Engine: "POSTGRES"}}), nil
}

func (f *fakeBackup) ListBackups(_ context.Context, r *connect.Request[platformv1.ListBackupsRequest]) (*connect.Response[platformv1.ListBackupsResponse], error) {
	f.mu.Lock()
	f.list = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.ListBackupsResponse{Backups: []*platformv1.BackupRecord{{Id: "b1", State: "SUCCEEDED", Engine: "POSTGRES", SizeBytes: 1024, IsEncrypted: true, StorageTargetName: "cold-store"}}}), nil
}

func (f *fakeBackup) DeleteBackup(_ context.Context, r *connect.Request[platformv1.DeleteBackupRequest]) (*connect.Response[platformv1.DeleteBackupResponse], error) {
	f.mu.Lock()
	f.delete_ = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.DeleteBackupResponse{}), nil
}

func (f *fakeBackup) CreateRestore(_ context.Context, r *connect.Request[platformv1.CreateRestoreRequest]) (*connect.Response[platformv1.CreateRestoreResponse], error) {
	if r.Msg.Confirmation != "myapp" {
		return nil, connect.NewError(connect.CodeInvalidArgument, nil)
	}
	f.mu.Lock()
	f.restore = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.CreateRestoreResponse{Restore: &platformv1.RestoreRecord{Id: "r1", BackupId: r.Msg.BackupId, State: "QUEUED"}}), nil
}

func (f *fakeBackup) ListRestores(_ context.Context, r *connect.Request[platformv1.ListRestoresRequest]) (*connect.Response[platformv1.ListRestoresResponse], error) {
	f.mu.Lock()
	f.restores = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.ListRestoresResponse{Restores: []*platformv1.RestoreRecord{{Id: "r1", BackupId: "b1", State: "SUCCEEDED"}}}), nil
}

func TestBackupCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "backup-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	application := &fakeApplication{}
	backup := &fakeBackup{}
	policyPath, policyHandler := platformv1connect.NewBackupServiceHandler(backup)
	appPath, appHandler := platformv1connect.NewApplicationServiceHandler(application)
	storagePath, storageHandler := platformv1connect.NewStorageTargetServiceHandler(&fakeStorageTargets{})
	server := mountHandlers(t,
		struct {
			path    string
			handler http.Handler
		}{policyPath, policyHandler},
		struct {
			path    string
			handler http.Handler
		}{appPath, appHandler},
		struct {
			path    string
			handler http.Handler
		}{storagePath, storageHandler},
	)
	ctx := context.Background()
	dir := configDir(t)

	// policy get resolves --env/--deployment slugs onto the slot ID "9".
	out, _, err := runCLI(ctx, dir, server.URL, "backup", "policy", "get", "--env", "prod", "--deployment", "default")
	if err != nil || !strings.Contains(out, `"POSTGRES"`) || !strings.Contains(out, `"supported":true`) {
		t.Fatalf("backup policy get: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "backup", "policy", "get", "--output", "table")
	if err != nil || !strings.Contains(out, "SUPPORTED") || !strings.Contains(out, "cold-store") || !strings.Contains(out, "yes") {
		t.Fatalf("backup policy get table: %s %v", out, err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "policy", "get", "--deployment", "missing"); err == nil || ExitCode(err) != 5 {
		t.Fatalf("unknown deployment slot: %v", err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "policy", "save", "--enabled", "--cron", "*/5 * * * *", "--retention", "7", "--storage-target", "3", "--encrypt", "--expected-revision", "4"); err != nil {
		t.Fatalf("backup policy save: %v", err)
	}
	if saved := backup.policy; saved.GetWorkspaceId() != "w1" || saved.GetApplicationId() != "a1" || saved.GetDeploymentId() != "9" || !saved.GetEnabled() || saved.GetCronExpr() != "*/5 * * * *" || saved.GetRetentionCount() != 7 || saved.GetStorageTargetId() != "3" || !saved.GetEncryptBackups() || saved.GetExpectedRevision() != 4 {
		t.Fatalf("unexpected save policy request: %v", saved)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "create", "--encrypt"); err != nil {
		t.Fatalf("backup create: %v", err)
	}
	if created := backup.create; created.GetDeploymentId() != "9" || created.EncryptBackups == nil || !*created.EncryptBackups {
		t.Fatalf("unexpected create backup request: %v", created)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "create"); err != nil {
		t.Fatalf("backup create without encrypt: %v", err)
	}
	if created := backup.create; created.EncryptBackups != nil || created.GetStorageTargetId() != "" {
		t.Fatalf("encrypt flag must stay unset when omitted: %v", created)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "backup", "list", "--limit", "10", "--cursor", "c1")
	if err != nil || !strings.Contains(out, `"b1"`) {
		t.Fatalf("backup list: %s %v", out, err)
	}
	if listed := backup.list; listed.GetLimit() != 10 || listed.GetCursor() != "c1" || listed.GetDeploymentId() != "9" {
		t.Fatalf("unexpected list backups request: %v", listed)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "backup", "list", "--output", "table")
	if err != nil || !strings.Contains(out, "ENCRYPTED") || !strings.Contains(out, "cold-store") {
		t.Fatalf("backup list table: %s %v", out, err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "delete", "b1"); err != nil {
		t.Fatalf("backup delete: %v", err)
	}
	if deleted := backup.delete_; deleted.GetBackupId() != "b1" || deleted.GetDeploymentId() != "9" {
		t.Fatalf("unexpected delete request: %v", deleted)
	}
	// restore requires --confirm and exits 2 without it.
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "restore", "b1"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("restore without --confirm: %v", err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "backup", "restore", "b1", "--confirm")
	if err != nil || !strings.Contains(out, `"r1"`) {
		t.Fatalf("backup restore: %s %v", out, err)
	}
	if restored := backup.restore; restored.GetBackupId() != "b1" || restored.GetDeploymentId() != "9" || restored.GetConfirmation() != "myapp" {
		t.Fatalf("unexpected restore request: %v", restored)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "backup", "restores"); err != nil {
		t.Fatalf("backup restores: %v", err)
	}
	if restores := backup.restores; restores.GetDeploymentId() != "9" {
		t.Fatalf("unexpected list restores request: %v", restores)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "backup", "targets")
	if err != nil || !strings.Contains(out, `"builtin"`) {
		t.Fatalf("backup targets: %s %v", out, err)
	}
}

// fakeStorageTargets serves both storage target listings.
type fakeStorageTargets struct {
	platformv1connect.UnimplementedStorageTargetServiceHandler
}

func (f *fakeStorageTargets) ListAvailableStorageTargets(_ context.Context, _ *connect.Request[platformv1.ListAvailableStorageTargetsRequest]) (*connect.Response[platformv1.ListAvailableStorageTargetsResponse], error) {
	return connect.NewResponse(&platformv1.ListAvailableStorageTargetsResponse{Targets: []*platformv1.StorageTargetSummary{
		{Id: "builtin", Name: "内置主存储", Provider: "RUSTFS", Status: "ACTIVE", IsBuiltin: true, EncryptionMode: "OPTIONAL", AccessKeyHint: "...abcd"},
	}}), nil
}

func (f *fakeStorageTargets) ListStorageTargets(_ context.Context, _ *connect.Request[platformv1.ListStorageTargetsRequest]) (*connect.Response[platformv1.ListStorageTargetsResponse], error) {
	return connect.NewResponse(&platformv1.ListStorageTargetsResponse{Targets: []*platformv1.StorageTarget{
		{Id: "builtin", Name: "内置主存储", Provider: "RUSTFS", Status: "ACTIVE", IsBuiltin: true, EncryptionMode: "OPTIONAL", AccessKeyHint: "...abcd"},
	}}), nil
}

// fakeGitSource implements GitSourceService and records requests.
type fakeGitSource struct {
	platformv1connect.UnimplementedGitSourceServiceHandler
	mu      sync.Mutex
	save    *platformv1.SaveGitSourceRequest
	delete  *platformv1.DeleteGitSourceRequest
	rotate  *platformv1.RotateWebhookSecretRequest
	trigger *platformv1.TriggerGitBuildRequest
}

func (f *fakeGitSource) GetGitSource(_ context.Context, _ *connect.Request[platformv1.GetGitSourceRequest]) (*connect.Response[platformv1.GetGitSourceResponse], error) {
	return connect.NewResponse(&platformv1.GetGitSourceResponse{Source: &platformv1.GitSource{
		WorkspaceId: "w1", ApplicationId: "a1", RepoUrl: "https://git.example.com/acme/app.git", Branch: "main",
		AuthType: "token", Username: "bot", HasToken: true, AutoDeploy: true, WebhookEnabled: true, LastCommitSha: "abc1234",
	}}), nil
}

func (f *fakeGitSource) SaveGitSource(_ context.Context, r *connect.Request[platformv1.SaveGitSourceRequest]) (*connect.Response[platformv1.SaveGitSourceResponse], error) {
	f.mu.Lock()
	f.save = r.Msg
	f.mu.Unlock()
	source := &platformv1.GitSource{WorkspaceId: r.Msg.WorkspaceId, ApplicationId: r.Msg.ApplicationId, RepoUrl: r.Msg.RepoUrl, Branch: r.Msg.Branch, HasToken: r.Msg.Token != nil}
	// webhook_secret only rides the creation response; the table renderer must
	// never print it.
	return connect.NewResponse(&platformv1.SaveGitSourceResponse{Source: source, WebhookSecret: "whsec-secret-value"}), nil
}

func (f *fakeGitSource) DeleteGitSource(_ context.Context, r *connect.Request[platformv1.DeleteGitSourceRequest]) (*connect.Response[platformv1.DeleteGitSourceResponse], error) {
	f.mu.Lock()
	f.delete = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.DeleteGitSourceResponse{}), nil
}

func (f *fakeGitSource) RotateWebhookSecret(_ context.Context, r *connect.Request[platformv1.RotateWebhookSecretRequest]) (*connect.Response[platformv1.RotateWebhookSecretResponse], error) {
	f.mu.Lock()
	f.rotate = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.RotateWebhookSecretResponse{Source: &platformv1.GitSource{WorkspaceId: "w1", ApplicationId: "a1"}, WebhookSecret: "whsec-rotated-value"}), nil
}

func (f *fakeGitSource) TriggerGitBuild(_ context.Context, r *connect.Request[platformv1.TriggerGitBuildRequest]) (*connect.Response[platformv1.TriggerGitBuildResponse], error) {
	f.mu.Lock()
	f.trigger = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.TriggerGitBuildResponse{Build: &platformv1.Build{Id: "build-1", State: "QUEUED"}}), nil
}

func TestGitCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "git-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	git := &fakeGitSource{}
	path, handler := platformv1connect.NewGitSourceServiceHandler(git)
	server := mountHandlers(t, struct {
		path    string
		handler http.Handler
	}{path, handler})
	ctx := context.Background()
	dir := configDir(t)

	out, _, err := runCLI(ctx, dir, server.URL, "git", "get")
	if err != nil || !strings.Contains(out, `"has_token":true`) {
		t.Fatalf("git get: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "git", "get", "--output", "table")
	if err != nil {
		t.Fatalf("git get table: %v", err)
	}
	for _, want := range []string{"REPO", "BRANCH", "HAS_TOKEN", "https://git.example.com/acme/app.git", "main", "yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("git table missing %q in %q", want, out)
		}
	}
	// save with --token-stdin as a boolean flag forwards the token read from
	// stdin but never echoes it.
	out, diag, err := runCLIStdin(ctx, dir, server.URL, "git-access-token\n", "git", "save", "--repo", "https://git.example.com/acme/app.git", "--branch", "main", "--auth-type", "token", "--username", "bot", "--token-stdin", "--auto-deploy", "--webhook-enabled")
	if err != nil {
		t.Fatalf("git save: %v", err)
	}
	// webhook_secret surfaces in the json response by server contract; the
	// access token must never appear anywhere.
	if strings.Contains(out+diag, "git-access-token") {
		t.Fatalf("access token leaked: %s %s", out, diag)
	}
	if saved := git.save; saved.GetRepoUrl() != "https://git.example.com/acme/app.git" || saved.GetBranch() != "main" || saved.GetAuthType() != "token" || saved.GetUsername() != "bot" || saved.Token == nil || *saved.Token != "git-access-token" || !saved.GetAutoDeploy() || !saved.GetWebhookEnabled() {
		t.Fatalf("unexpected save request: %v", saved)
	}
	// save without --token-stdin keeps the stored credential (Token unset).
	if _, _, err = runCLI(ctx, dir, server.URL, "git", "save", "--repo", "https://git.example.com/acme/app.git"); err != nil {
		t.Fatalf("git save without token: %v", err)
	}
	if git.save.Token != nil {
		t.Fatalf("token must stay unset: %v", git.save.Token)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "git", "delete"); err != nil {
		t.Fatalf("git delete: %v", err)
	}
	if git.delete.GetWorkspaceId() != "w1" || git.delete.GetApplicationId() != "a1" {
		t.Fatalf("unexpected delete request: %v", git.delete)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "git", "rotate-webhook"); err != nil {
		t.Fatalf("git rotate-webhook: %v", err)
	}
	if git.rotate.GetWorkspaceId() != "w1" {
		t.Fatalf("unexpected rotate request: %v", git.rotate)
	}
	// The table renderer never prints the webhook secret.
	out, _, err = runCLI(ctx, dir, server.URL, "git", "get", "--output", "table")
	if strings.Contains(out, "whsec-secret-value") || strings.Contains(out, "whsec-rotated-value") {
		t.Fatalf("webhook secret leaked in table output: %s", out)
	}
	// trigger with --disable-cache; no --registry flag may exist.
	out, _, err = runCLI(ctx, dir, server.URL, "git", "trigger", "--branch", "release", "--commit", "ABC1234", "--disable-cache", "--auto-deploy", "--idempotency-key", "gk1")
	if err != nil || !strings.Contains(out, `"build-1"`) {
		t.Fatalf("git trigger: %s %v", out, err)
	}
	if trig := git.trigger; trig.GetBranch() != "release" || trig.GetCommitSha() != "abc1234" || trig.DisableCache == nil || !*trig.DisableCache || trig.GetIdempotencyKey() != "gk1" {
		t.Fatalf("unexpected trigger request: %v", trig)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "git", "trigger"); err != nil {
		t.Fatalf("git trigger plain: %v", err)
	}
	if git.trigger.DisableCache != nil {
		t.Fatalf("disable-cache must stay unset: %v", git.trigger.DisableCache)
	}
	triggerCmd := findSubcommand(Command(), "git", "trigger")
	if triggerCmd == nil || triggerCmd.Flags().Lookup("registry") != nil {
		t.Fatal("git trigger must not expose a --registry flag")
	}
}

// fakeSharedVariables implements SharedVariableService and records requests.
type fakeSharedVariables struct {
	platformv1connect.UnimplementedSharedVariableServiceHandler
	mu      sync.Mutex
	list    *platformv1.ListSharedVariablesRequest
	upsert  *platformv1.UpsertSharedVariableRequest
	delete  *platformv1.DeleteSharedVariableRequest
	preview *platformv1.PreviewResolvedVariablesRequest
}

func (f *fakeSharedVariables) ListSharedVariables(_ context.Context, r *connect.Request[platformv1.ListSharedVariablesRequest]) (*connect.Response[platformv1.ListSharedVariablesResponse], error) {
	f.mu.Lock()
	f.list = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.ListSharedVariablesResponse{Variables: []*platformv1.SharedVariable{
		{Id: "1", ScopeType: "WORKSPACE", ScopeId: "w1", EnvironmentId: "0", Name: "IMAGE_TAG", Sensitive: false, Value: "v1", HasValue: true, ConsumerScopeMode: "ALL", Revision: 3},
		{Id: "2", ScopeType: "WORKSPACE", ScopeId: "w1", EnvironmentId: "3", Name: "API_KEY", Sensitive: true, HasValue: true, ConsumerScopeMode: "SELECTED_APPS", Revision: 2},
	}}), nil
}

func (f *fakeSharedVariables) UpsertSharedVariable(_ context.Context, r *connect.Request[platformv1.UpsertSharedVariableRequest]) (*connect.Response[platformv1.UpsertSharedVariableResponse], error) {
	f.mu.Lock()
	f.upsert = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.UpsertSharedVariableResponse{Variable: &platformv1.SharedVariable{Id: "9", Name: r.Msg.Name, ScopeType: r.Msg.ScopeType, Revision: 2}}), nil
}

func (f *fakeSharedVariables) DeleteSharedVariable(_ context.Context, r *connect.Request[platformv1.DeleteSharedVariableRequest]) (*connect.Response[platformv1.DeleteSharedVariableResponse], error) {
	f.mu.Lock()
	f.delete = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.DeleteSharedVariableResponse{}), nil
}

func (f *fakeSharedVariables) PreviewResolvedVariables(_ context.Context, r *connect.Request[platformv1.PreviewResolvedVariablesRequest]) (*connect.Response[platformv1.PreviewResolvedVariablesResponse], error) {
	f.mu.Lock()
	f.preview = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.PreviewResolvedVariablesResponse{Variables: []*platformv1.SharedVariablePreviewItem{
		{Name: "IMAGE_TAG", SourceScope: "WORKSPACE", SourceEnvironmentId: "0", PlainValue: "v1", Authorized: true},
		{Name: "API_KEY", SourceScope: "INSTANCE_ENVIRONMENT", SourceEnvironmentId: "3", Sensitive: true, Authorized: false, ShadowedBy: "API_KEY"},
	}, TotalCount: 2, Errors: []string{}}), nil
}

// fakeInventory serves environment listings and cluster machine listings.
type fakeInventory struct {
	platformv1connect.UnimplementedInventoryServiceHandler
	mu       sync.Mutex
	machines *platformv1.ListClusterMachinesRequest
}

func (f *fakeInventory) ListEnvironments(_ context.Context, _ *connect.Request[platformv1.ListEnvironmentsRequest]) (*connect.Response[platformv1.ListEnvironmentsResponse], error) {
	return connect.NewResponse(&platformv1.ListEnvironmentsResponse{Environments: []*platformv1.Environment{
		{Id: "7", Slug: "prod", Name: "生产", IsDefault: true},
		{Id: "8", Slug: "staging", Name: "预发"},
	}}), nil
}

func (f *fakeInventory) ListClusterMachines(_ context.Context, r *connect.Request[platformv1.ListClusterMachinesRequest]) (*connect.Response[platformv1.ListClusterMachinesResponse], error) {
	f.mu.Lock()
	f.machines = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.ListClusterMachinesResponse{Machines: []*platformv1.ClusterMachine{
		{Uid: "m-1", Name: "node-a", Ready: true, Schedulable: true, BuildRole: "BUILDER", EffectiveBuildConcurrency: 4, ActiveBuilds: 1, AllocatableCpuMillis: 8000, AllocatableMemoryMib: 16000},
	}}), nil
}

func TestVarCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "var-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	variables := &fakeSharedVariables{}
	inventory := &fakeInventory{}
	varPath, varHandler := platformv1connect.NewSharedVariableServiceHandler(variables)
	invPath, invHandler := platformv1connect.NewInventoryServiceHandler(inventory)
	server := mountHandlers(t,
		struct {
			path    string
			handler http.Handler
		}{varPath, varHandler},
		struct {
			path    string
			handler http.Handler
		}{invPath, invHandler},
	)
	ctx := context.Background()
	dir := configDir(t)

	out, _, err := runCLI(ctx, dir, server.URL, "var", "list")
	if err != nil || !strings.Contains(out, `"IMAGE_TAG"`) {
		t.Fatalf("var list: %s %v", out, err)
	}
	if listed := variables.list; listed.GetScopeType() != "WORKSPACE" || listed.GetScopeId() != "w1" {
		t.Fatalf("unexpected list request: %v", listed)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "list", "--scope", "instance"); err != nil {
		t.Fatalf("var list instance: %v", err)
	}
	if listed := variables.list; listed.GetScopeType() != "INSTANCE" || listed.GetScopeId() != "" {
		t.Fatalf("unexpected instance list request: %v", listed)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "list", "--scope", "bogus"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("invalid scope: %v", err)
	}
	// --env slug resolves onto the numeric environment ID via ListEnvironments.
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "list", "--env", "staging"); err != nil {
		t.Fatalf("var list --env: %v", err)
	}
	if listed := variables.list; listed.GetEnvironmentId() != "8" {
		t.Fatalf("environment slug not resolved: %v", listed)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "var", "list", "--output", "table")
	if err != nil || !strings.Contains(out, "HAS_VALUE") || !strings.Contains(out, "IMAGE_TAG") {
		t.Fatalf("var list table: %s %v", out, err)
	}
	// --value and --value-stdin are mutually exclusive, including the explicit
	// empty-string case.
	if _, _, err = runCLIStdin(ctx, dir, server.URL, "x", "var", "set", "NAME", "--value", "v", "--value-stdin"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("mutually exclusive value flags: %v", err)
	}
	if _, _, err = runCLIStdin(ctx, dir, server.URL, "x", "var", "set", "NAME", "--value", "", "--value-stdin"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("--value \"\" with --value-stdin must exit 2: %v", err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "set", "IMAGE_TAG", "--value", "v2"); err != nil {
		t.Fatalf("var set: %v", err)
	}
	if upsert := variables.upsert; upsert.GetName() != "IMAGE_TAG" || upsert.Value == nil || *upsert.Value != "v2" || upsert.GetScopeType() != "WORKSPACE" || upsert.GetScopeId() != "w1" {
		t.Fatalf("unexpected upsert request: %v", upsert)
	}
	if _, _, err = runCLIStdin(ctx, dir, server.URL, "stdin-value", "var", "set", "IMAGE_TAG", "--value-stdin", "--sensitive", "--consumer-mode", "SELECTED_APPS", "--allowed-targets", "a1,a2", "--description", "镜像标签"); err != nil {
		t.Fatalf("var set stdin: %v", err)
	}
	if upsert := variables.upsert; upsert.Value == nil || *upsert.Value != "stdin-value" || !upsert.GetSensitive() || upsert.GetConsumerScopeMode() != "SELECTED_APPS" || len(upsert.GetAllowedTargetIds()) != 2 || upsert.GetDescription() != "镜像标签" {
		t.Fatalf("unexpected stdin upsert: %v", upsert)
	}
	// --value-stdin preserves spaces, tabs and internal newlines (JVM flags,
	// JSON, PEM blocks) and trims exactly one trailing newline.
	multiline := "JVM_OPTS=-Xmx2g -XX:+UseG1GC -Dnote=hello world\nsecond line\ttabbed\n"
	if _, _, err = runCLIStdin(ctx, dir, server.URL, multiline, "var", "set", "JVM_OPTS", "--value-stdin"); err != nil {
		t.Fatalf("var set multiline stdin: %v", err)
	}
	if upsert := variables.upsert; upsert.Value == nil || *upsert.Value != "JVM_OPTS=-Xmx2g -XX:+UseG1GC -Dnote=hello world\nsecond line\ttabbed" {
		t.Fatalf("multiline value mangled: %q", upsert.GetValue())
	}
	// NUL bytes are rejected with exit 2.
	if _, _, err = runCLIStdin(ctx, dir, server.URL, "bad\x00value", "var", "set", "BROKEN", "--value-stdin"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("NUL byte value must exit 2, got %v", err)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "set", "IMAGE_TAG", "--id", "2", "--expected-revision", "7", "--description", "updated"); err != nil {
		t.Fatalf("var metadata update: %v", err)
	}
	if upsert := variables.upsert; upsert.Sensitive != nil || upsert.Value != nil {
		t.Fatalf("metadata update must omit sensitive and value: %v", upsert)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "set", "IMAGE_TAG", "--sensitive=false"); err != nil {
		t.Fatalf("var set sensitive false: %v", err)
	}
	if upsert := variables.upsert; upsert.Sensitive == nil || *upsert.Sensitive {
		t.Fatalf("explicit false must be present: %v", upsert)
	}
	// --value "" explicitly clears the stored value (non-nil empty pointer).
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "set", "IMAGE_TAG", "--value", ""); err != nil {
		t.Fatalf("var set empty value: %v", err)
	}
	if upsert := variables.upsert; upsert.Value == nil || *upsert.Value != "" {
		t.Fatalf("explicit --value \"\" must send an empty Value pointer: %v", upsert.Value)
	}
	// Omitting both flags preserves the stored value (Value stays unset).
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "set", "IMAGE_TAG"); err != nil {
		t.Fatalf("var set without value: %v", err)
	}
	if upsert := variables.upsert; upsert.Value != nil {
		t.Fatalf("omitted --value must keep Value unset: %v", upsert.Value)
	}
	if _, _, err = runCLI(ctx, dir, server.URL, "var", "delete", "2", "--scope", "workspace", "--expected-revision", "7"); err != nil {
		t.Fatalf("var delete: %v", err)
	}
	if deleted := variables.delete; deleted.GetVariableId() != "2" || deleted.GetScopeType() != "WORKSPACE" || deleted.GetScopeId() != "w1" || deleted.GetExpectedRevision() != 7 {
		t.Fatalf("unexpected delete request: %v", deleted)
	}
	// preview passes the env identifier through; the server resolves slugs.
	out, _, err = runCLI(ctx, dir, server.URL, "var", "preview", "--env", "staging", "--deployment", "canary")
	if err != nil || !strings.Contains(out, `"IMAGE_TAG"`) {
		t.Fatalf("var preview: %s %v", out, err)
	}
	if preview := variables.preview; preview.GetEnvironmentId() != "staging" || preview.GetDeploymentName() != "canary" {
		t.Fatalf("unexpected preview request: %v", preview)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "var", "preview", "--output", "table")
	if err != nil || !strings.Contains(out, "SHADOWED_BY") || !strings.Contains(out, "AUTHORIZED") {
		t.Fatalf("var preview table: %s %v", out, err)
	}
}

// fakeNotifications implements NotificationService.
type fakeNotifications struct {
	platformv1connect.UnimplementedNotificationServiceHandler
}

func (f *fakeNotifications) ListNotificationChannels(_ context.Context, _ *connect.Request[platformv1.ListNotificationChannelsRequest]) (*connect.Response[platformv1.ListNotificationChannelsResponse], error) {
	return connect.NewResponse(&platformv1.ListNotificationChannelsResponse{Channels: []*platformv1.NotificationChannel{
		{Id: "1", Name: "值班群", ChannelType: "FEISHU", Enabled: true, ScopeMode: "ALL_WORKSPACES", Events: []string{"build.failed", "deploy.failed"}, ConfigSummary: "bot@example.com"},
	}}), nil
}

func TestPlatformCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "platform-token")
	inventory := &fakeInventory{}
	storage := &fakeStorageTargets{}
	notifications := &fakeNotifications{}
	invPath, invHandler := platformv1connect.NewInventoryServiceHandler(inventory)
	storagePath, storageHandler := platformv1connect.NewStorageTargetServiceHandler(storage)
	notifPath, notifHandler := platformv1connect.NewNotificationServiceHandler(notifications)
	server := mountHandlers(t,
		struct {
			path    string
			handler http.Handler
		}{invPath, invHandler},
		struct {
			path    string
			handler http.Handler
		}{storagePath, storageHandler},
		struct {
			path    string
			handler http.Handler
		}{notifPath, notifHandler},
	)
	ctx := context.Background()
	dir := configDir(t)

	out, _, err := runCLI(ctx, dir, server.URL, "platform", "machines", "--cluster", "c1")
	if err != nil || !strings.Contains(out, `"node-a"`) {
		t.Fatalf("platform machines: %s %v", out, err)
	}
	if inventory.machines.GetClusterId() != "c1" {
		t.Fatalf("unexpected machines request: %v", inventory.machines)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "platform", "machines", "--output", "table")
	if err != nil || !strings.Contains(out, "BUILD_ROLE") || !strings.Contains(out, "node-a") {
		t.Fatalf("platform machines table: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "platform", "storage", "list")
	if err != nil || !strings.Contains(out, `"builtin"`) {
		t.Fatalf("platform storage list: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "platform", "storage", "list", "--output", "table")
	if err != nil || !strings.Contains(out, "ENCRYPTION") || !strings.Contains(out, "内置主存储") {
		t.Fatalf("platform storage table: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "platform", "notifications", "list")
	if err != nil || !strings.Contains(out, `"值班群"`) {
		t.Fatalf("platform notifications list: %s %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "platform", "notifications", "list", "--output", "table")
	if err != nil || !strings.Contains(out, "FEISHU") || !strings.Contains(out, "build.failed,deploy.failed") {
		t.Fatalf("platform notifications table: %s %v", out, err)
	}
}

// fakeBuild implements the build create/retry surface for --disable-cache.
type fakeBuild struct {
	platformv1connect.UnimplementedBuildServiceHandler
	mu    sync.Mutex
	input *platformv1.BuildInput
}

func (f *fakeBuild) CreateBuild(_ context.Context, r *connect.Request[platformv1.CreateBuildRequest]) (*connect.Response[platformv1.CreateBuildResponse], error) {
	f.mu.Lock()
	f.input = r.Msg.Input
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.CreateBuildResponse{Build: &platformv1.Build{Id: "build-1", State: "QUEUED"}}), nil
}

func (f *fakeBuild) RetryBuild(_ context.Context, r *connect.Request[platformv1.RetryBuildRequest]) (*connect.Response[platformv1.RetryBuildResponse], error) {
	f.mu.Lock()
	f.input = r.Msg.Input
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.RetryBuildResponse{Build: &platformv1.Build{Id: "build-2", State: "QUEUED"}}), nil
}

// fakeDeployment implements TriggerCronJob for the deployment command test.
type fakeDeployment struct {
	platformv1connect.UnimplementedDeploymentServiceHandler
	mu          sync.Mutex
	triggerCron *platformv1.TriggerCronJobRequest
}

func (f *fakeDeployment) TriggerCronJob(_ context.Context, r *connect.Request[platformv1.TriggerCronJobRequest]) (*connect.Response[platformv1.TriggerCronJobResponse], error) {
	f.mu.Lock()
	f.triggerCron = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&platformv1.TriggerCronJobResponse{}), nil
}

func TestBuildDisableCacheAndDeploymentTriggerCron(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "build-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	build := &fakeBuild{}
	deployment := &fakeDeployment{}
	buildPath, buildHandler := platformv1connect.NewBuildServiceHandler(build)
	deployPath, deployHandler := platformv1connect.NewDeploymentServiceHandler(deployment)
	server := mountHandlers(t,
		struct {
			path    string
			handler http.Handler
		}{buildPath, buildHandler},
		struct {
			path    string
			handler http.Handler
		}{deployPath, deployHandler},
	)
	ctx := context.Background()
	dir := configDir(t)

	if _, _, err := runCLI(ctx, dir, server.URL, "build", "create", "--snapshot", "s1", "--idempotency-key", "k1", "--disable-cache"); err != nil {
		t.Fatalf("build create --disable-cache: %v", err)
	}
	if build.input.DisableCache == nil || !*build.input.DisableCache {
		t.Fatalf("disable_cache not forwarded: %v", build.input)
	}
	if _, _, err := runCLI(ctx, dir, server.URL, "build", "create", "--snapshot", "s1", "--idempotency-key", "k1"); err != nil {
		t.Fatalf("build create: %v", err)
	}
	if build.input.DisableCache != nil {
		t.Fatalf("disable_cache must stay unset: %v", build.input)
	}
	if _, _, err := runCLI(ctx, dir, server.URL, "build", "retry", "build-0", "--idempotency-key", "k2", "--disable-cache"); err != nil {
		t.Fatalf("build retry --disable-cache: %v", err)
	}
	if build.input.DisableCache == nil || !*build.input.DisableCache {
		t.Fatalf("retry disable_cache not forwarded: %v", build.input)
	}
	// Neither build submit path may expose a --registry override flag.
	for _, path := range [][]string{{"build", "create"}, {"build", "retry"}} {
		cmd := findSubcommand(Command(), path...)
		if cmd == nil {
			t.Fatalf("command %v missing", path)
		}
		if cmd.Flags().Lookup("registry") != nil {
			t.Errorf("%v must not expose a --registry flag", path)
		}
	}
	if _, _, err := runCLI(ctx, dir, server.URL, "deployment", "trigger-cron", "--env", "staging", "--deployment", "nightly", "--idempotency-key", "cron-1"); err != nil {
		t.Fatalf("deployment trigger-cron: %v", err)
	}
	if cron := deployment.triggerCron; cron.GetWorkspaceId() != "w1" || cron.GetApplicationId() != "a1" || cron.GetEnvironmentId() != "staging" || cron.GetDeploymentName() != "nightly" || cron.GetIdempotencyKey() != "cron-1" {
		t.Fatalf("unexpected trigger cron request: %v", cron)
	}
}

func TestDisableCacheHelpWording(t *testing.T) {
	for _, path := range [][]string{{"build", "create"}, {"build", "retry"}, {"git", "trigger"}} {
		cmd := findSubcommand(Command(), path...)
		if cmd == nil || cmd.Flags().Lookup("disable-cache") == nil || cmd.Flags().Lookup("disable-cache").Usage != "本次停用镜像仓库缓存" {
			t.Fatalf("unexpected disable-cache help for %v", path)
		}
	}
}

type fakeAppCreateHandler struct {
	platformv1connect.UnimplementedApplicationServiceHandler
}

func (fakeAppCreateHandler) CreateApplication(_ context.Context, r *connect.Request[platformv1.CreateApplicationRequest]) (*connect.Response[platformv1.CreateApplicationResponse], error) {
	return connect.NewResponse(&platformv1.CreateApplicationResponse{
		Application:       &platformv1.Application{Id: "42", WorkspaceId: r.Msg.WorkspaceId, Name: r.Msg.Name},
		ConfigurationPath: "/w/team-alpha/apps/" + r.Msg.Name + "/deployments/runtime-config",
	}), nil
}

func TestAppCreateOutputsSlugConfigurationPath(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "app-token")
	t.Setenv("YUMME_WORKSPACE", "10")
	path, handler := platformv1connect.NewApplicationServiceHandler(fakeAppCreateHandler{})
	server := mountHandlers(t, struct {
		path    string
		handler http.Handler
	}{path, handler})
	out, _, err := runCLI(context.Background(), configDir(t), server.URL, "app", "create", "demo-app", "--idempotency-key", "app-create-1")
	if err != nil {
		t.Fatalf("app create failed: %v", err)
	}
	want := "/w/team-alpha/apps/demo-app/deployments/runtime-config"
	if !strings.Contains(out, want) {
		t.Fatalf("app create output missing %q:\n%s", want, out)
	}
	if strings.Contains(out, "/settings/runtime") {
		t.Fatalf("app create output still contains legacy /settings/runtime path:\n%s", out)
	}
}

type fakeHookLogsDeploymentHandler struct {
	platformv1connect.UnimplementedDeploymentServiceHandler
	req *platformv1.GetDeploymentHookLogsRequest
	res *platformv1.GetDeploymentHookLogsResponse
}

func (f *fakeHookLogsDeploymentHandler) GetDeploymentHookLogs(_ context.Context, r *connect.Request[platformv1.GetDeploymentHookLogsRequest]) (*connect.Response[platformv1.GetDeploymentHookLogsResponse], error) {
	f.req = r.Msg
	return connect.NewResponse(f.res), nil
}

func TestDeployHookLogsCommand(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "hook-token")
	t.Setenv("YUMME_WORKSPACE", "10")
	t.Setenv("YUMME_APPLICATION", "20")
	svc := &fakeHookLogsDeploymentHandler{
		res: &platformv1.GetDeploymentHookLogsResponse{
			Available: true,
			Content:   []byte("hook applied\n"),
			JobName:   "yh-0123",
			JobUid:    "uid-1",
			PodName:   "yh-0123-pod",
		},
	}
	path, handler := platformv1connect.NewDeploymentServiceHandler(svc)
	server := mountHandlers(t, struct {
		path    string
		handler http.Handler
	}{path, handler})
	out, _, err := runCLI(context.Background(), configDir(t), server.URL, "deploy", "hook-logs", "9020", "--tail", "50", "--since", "5m")
	if err != nil {
		t.Fatalf("deploy hook-logs failed: %v", err)
	}
	if !strings.Contains(out, "hook applied") || svc.req.GetOperationId() != "9020" || svc.req.GetTailLines() != 50 || svc.req.GetSinceSeconds() != 300 {
		t.Fatalf("unexpected output=%q req=%+v", out, svc.req)
	}
	jsonOut, _, err := runCLI(context.Background(), configDir(t), server.URL, "deploy", "hook-logs", "9020", "--json")
	if err != nil || !strings.Contains(jsonOut, "yh-0123") {
		t.Fatalf("deploy hook-logs --json failed: out=%q err=%v", jsonOut, err)
	}
	svc.res = &platformv1.GetDeploymentHookLogsResponse{Available: false, UnavailableReason: "Hook Pod 已清理"}
	unavailOut, _, err := runCLI(context.Background(), configDir(t), server.URL, "deploy", "hook-logs", "9020")
	if err != nil || !strings.Contains(unavailOut, "Hook Pod 已清理") {
		t.Fatalf("deploy hook-logs unavailable failed: out=%q err=%v", unavailOut, err)
	}
	if _, _, err := runCLI(context.Background(), configDir(t), server.URL, "deploy", "hook-logs", "9020", "--tail", "-1"); err == nil {
		t.Fatal("negative --tail must fail")
	}
}

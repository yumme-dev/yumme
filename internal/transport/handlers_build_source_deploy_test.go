package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

func TestSourceErrorAndTransferStatusMapping(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantCode   connect.Code
		wantStatus int
	}{
		{"expired", source.ErrExpired, connect.CodeFailedPrecondition, http.StatusConflict},
		{"not_ready", source.ErrNotReady, connect.CodeFailedPrecondition, http.StatusConflict},
		{"content", source.ErrContent, connect.CodeInvalidArgument, http.StatusBadRequest},
		{"invalid_path", sourcearchive.ErrInvalidPath, connect.CodeInvalidArgument, http.StatusBadRequest},
		{"limit", sourcearchive.ErrLimit, connect.CodeResourceExhausted, http.StatusRequestEntityTooLarge},
		{"unavailable", source.ErrUnavailable, connect.CodeUnavailable, http.StatusServiceUnavailable},
		{"unauthenticated", authorization.ErrUnauthenticated, connect.CodeUnauthenticated, http.StatusUnauthorized},
		{"denied", authorization.ErrDenied, connect.CodePermissionDenied, http.StatusForbidden},
		{"not_found", authorization.ErrNotFound, connect.CodeNotFound, http.StatusNotFound},
		{"conflict", authorization.ErrConflict, connect.CodeAborted, http.StatusConflict},
		{"unknown", errors.New("unexpected"), connect.CodeInternal, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := connect.CodeOf(SourceError(zap.NewNop(), tc.err)); got != tc.wantCode {
				t.Fatalf("SourceError code = %v, want %v", got, tc.wantCode)
			}
			rec := httptest.NewRecorder()
			writeTransferError(rec, zap.NewNop(), tc.err)
			if rec.Code != tc.wantStatus {
				t.Fatalf("writeTransferError status = %d, want %d", rec.Code, tc.wantStatus)
			}
		})
	}
}

func TestBuildHelpersAndErrorMapping(t *testing.T) {
	for _, err := range []error{build.ErrSourceExpired, build.ErrSourceInvalid, inventory.ErrNotReady} {
		if code := connect.CodeOf(buildError(zap.NewNop(), err)); code != connect.CodeFailedPrecondition {
			t.Fatalf("buildError(%v) = %v, want FailedPrecondition", err, code)
		}
	}
	if code := connect.CodeOf(buildError(zap.NewNop(), authorization.ErrInvalid)); code != connect.CodeInvalidArgument {
		t.Fatalf("buildError(ErrInvalid) = %v, want InvalidArgument", code)
	}
	if _, err := buildInput(nil); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("buildInput(nil) error = %v, want ErrInvalid", err)
	}
	if cfg := buildConfigInput(nil); cfg.Dockerfile != "" {
		t.Fatalf("buildConfigInput(nil) = %+v", cfg)
	}
	df := "Dockerfile.prod"
	in, err := buildInput(&platformv1.BuildInput{
		SourceSnapshotId: "1",
		Overrides: &platformv1.BuildOverrides{
			Dockerfile: &df,
			SecretRefs: []*platformv1.BuildSecretRef{{SecretId: "9", Name: "NPM"}},
		},
	})
	if err != nil || len(in.Overrides.SecretRefs) != 1 || in.Overrides.Dockerfile == nil || *in.Overrides.Dockerfile != "Dockerfile.prod" {
		t.Fatalf("buildInput overrides = (%+v, %v)", in, err)
	}
	retry := "prev-1"
	msg := buildMessage(build.View{
		ID: "b1", RetryOf: &retry,
		Artifact: &build.Artifact{ID: "a1", Digest: "sha256:abc", Platform: "linux/amd64"},
	})
	if msg.RetryOf != "prev-1" || msg.Artifact == nil || msg.Artifact.Id != "a1" {
		t.Fatalf("buildMessage = %+v", msg)
	}
	if _, err := runtimeObservationTime("not-a-time"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("invalid runtimeObservationTime = %v, want ErrInvalid", err)
	}
	if ts, err := runtimeObservationTime(""); err != nil || !ts.IsZero() {
		t.Fatalf("empty runtimeObservationTime = (%v, %v)", ts, err)
	}
	if ts, err := runtimeObservationTime("2026-01-01T00:00:00Z"); err != nil || ts.Year() != 2026 {
		t.Fatalf("valid runtimeObservationTime = (%v, %v)", ts, err)
	}
	if code := connect.CodeOf(deploymentError(zap.NewNop(), deployment.ErrArtifactInvalid)); code != connect.CodeFailedPrecondition {
		t.Fatalf("deploymentError(ErrArtifactInvalid) = %v, want FailedPrecondition", code)
	}
}

func TestBuildSecretGitSourceSourceBuildHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{61}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &model.User{Username: "bsd-admin", PasswordHash: "hash", InstanceAdmin: true}
	ws := &model.Workspace{Name: "BSD WS", Slug: "bsd-ws"}
	if err := db.Create(admin).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(ws).Error; err != nil {
		t.Fatal(err)
	}
	app := &model.Application{WorkspaceID: ws.ID, Name: "bsd-app", DeployMode: model.DeployModeSource}
	if err := db.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}
	ctx := authorization.WithPrincipal(context.Background(), principal)

	// BuildSecretHandler lifecycle.
	secSvc := buildsecret.NewService(db, access, box)
	if path, handler := NewBuildSecretHandler(secSvc, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewBuildSecretHandler failed")
	}
	secH := &BuildSecretHandler{Service: secSvc, Log: zap.NewNop()}
	if _, err := secH.ListBuildSecrets(context.Background(), connect.NewRequest(&platformv1.ListBuildSecretsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListBuildSecrets got %v", err)
	}
	sec, err := secH.CreateBuildSecret(ctx, connect.NewRequest(&platformv1.CreateBuildSecretRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Name: "npm_token", Purpose: "ci", Value: "val-1"}))
	if err != nil {
		t.Fatal(err)
	}
	if list, err := secH.ListBuildSecrets(ctx, connect.NewRequest(&platformv1.ListBuildSecretsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil || len(list.Msg.Secrets) != 1 {
		t.Fatalf("ListBuildSecrets = (%+v, %v)", list, err)
	}
	if _, err := secH.ReplaceBuildSecret(ctx, connect.NewRequest(&platformv1.ReplaceBuildSecretRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, SecretId: sec.Msg.Secret.Id, Value: "val-2"})); err != nil {
		t.Fatal(err)
	}
	if _, err := secH.DeactivateBuildSecret(ctx, connect.NewRequest(&platformv1.DeactivateBuildSecretRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, SecretId: sec.Msg.Secret.Id})); err != nil {
		t.Fatal(err)
	}

	// SourceHandler + TransferHandler over a real httptest TCP server so ResponseController deadlines succeed.
	memStore := testkit.NewMemoryObjectStore()
	srcSvc, err := source.NewService(db, access, source.Config{Store: memStore})
	if err != nil {
		t.Fatal(err)
	}
	if path, handler := NewSourceHandler(srcSvc, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewSourceHandler failed")
	}
	srcH := &SourceHandler{Service: srcSvc, Log: zap.NewNop()}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\nCOPY a /a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("hi"), 0600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	packed, err := sourcearchive.Archive(ctx, &archive, sourcearchive.Options{Root: root, AllowRoots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := srcH.CreateSourceUpload(ctx, connect.NewRequest(&platformv1.CreateSourceUploadRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, Size: int64(archive.Len()), Sha256: packed.SHA256, Dockerfile: "Dockerfile",
	}))
	if err != nil {
		t.Fatal(err)
	}
	transfer := TransferHandler(srcSvc, zap.NewNop())
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Auth") == "1" {
			r = r.WithContext(authorization.WithPrincipal(r.Context(), principal))
		}
		transfer.ServeHTTP(w, r)
	}))
	defer ts.Close()

	// Unauthenticated PUT/GET return 401.
	unauthPut, _ := http.NewRequest(http.MethodPut, ts.URL+upload.Msg.TransferPath, bytes.NewReader(archive.Bytes()))
	resp, err := http.DefaultClient.Do(unauthPut)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth PUT got %d, want 401", resp.StatusCode)
	}

	// Authenticated PUT succeeds with 204.
	authPut, _ := http.NewRequest(http.MethodPut, ts.URL+upload.Msg.TransferPath, bytes.NewReader(archive.Bytes()))
	authPut.Header.Set("X-Test-Auth", "1")
	resp, err = http.DefaultClient.Do(authPut)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("auth PUT got %d, want 204", resp.StatusCode)
	}
	completed, err := srcH.CompleteSourceUpload(ctx, connect.NewRequest(&platformv1.CompleteSourceUploadRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, UploadId: upload.Msg.Upload.Id,
	}))
	if err != nil || completed.Msg.Snapshot.State != "READY" {
		t.Fatalf("CompleteSourceUpload = (%+v, %v)", completed, err)
	}
	snapID := completed.Msg.Snapshot.Id
	gotSnap, err := srcH.GetSourceSnapshot(ctx, connect.NewRequest(&platformv1.GetSourceSnapshotRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, SnapshotId: snapID}))
	if err != nil || gotSnap.Msg.DownloadPath == "" {
		t.Fatalf("GetSourceSnapshot = (%+v, %v)", gotSnap, err)
	}
	listedSnaps, err := srcH.ListSourceSnapshots(ctx, connect.NewRequest(&platformv1.ListSourceSnapshotsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Limit: 10}))
	if err != nil || len(listedSnaps.Msg.Snapshots) != 1 {
		t.Fatalf("ListSourceSnapshots = (%+v, %v)", listedSnaps, err)
	}
	authGet, _ := http.NewRequest(http.MethodGet, ts.URL+gotSnap.Msg.DownloadPath, nil)
	authGet.Header.Set("X-Test-Auth", "1")
	resp, err = http.DefaultClient.Do(authGet)
	if err != nil {
		t.Fatal(err)
	}
	downloaded, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Source-SHA256") != packed.SHA256 || len(downloaded) != archive.Len() {
		t.Fatalf("snapshot GET = status %d sha %s len %d", resp.StatusCode, resp.Header.Get("X-Source-SHA256"), len(downloaded))
	}

	// BuildHandler config, preview error, list, missing get/cancel/retry.
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, cfgSvc)
	if path, handler := NewBuildHandler(buildSvc, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewBuildHandler failed")
	}
	buildH := &BuildHandler{Service: buildSvc, Log: zap.NewNop()}
	if _, err := buildH.SaveBuildConfig(ctx, connect.NewRequest(&platformv1.SaveBuildConfigRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil SaveBuildConfig got %v, want InvalidArgument", err)
	}
	savedCfg, err := buildH.SaveBuildConfig(ctx, connect.NewRequest(&platformv1.SaveBuildConfigRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, Config: &platformv1.BuildConfig{Dockerfile: "Dockerfile", Context: "."},
	}))
	if err != nil || savedCfg.Msg.Revision != 1 {
		t.Fatalf("SaveBuildConfig = (%+v, %v)", savedCfg, err)
	}
	if _, err := buildH.GetBuildConfig(ctx, connect.NewRequest(&platformv1.GetBuildConfigRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil {
		t.Fatal(err)
	}
	if _, err := buildH.ListBuilds(ctx, connect.NewRequest(&platformv1.ListBuildsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil {
		t.Fatal(err)
	}
	if _, err := buildH.GetBuild(ctx, connect.NewRequest(&platformv1.GetBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, BuildId: "9999"})); err == nil {
		t.Fatal("expected missing build GetBuild to fail")
	}
	if _, err := buildH.CancelBuild(ctx, connect.NewRequest(&platformv1.CancelBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, BuildId: "9999"})); err == nil {
		t.Fatal("expected missing build CancelBuild to fail")
	}
	if _, err := buildH.ReadBuildLogs(ctx, connect.NewRequest(&platformv1.ReadBuildLogsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, BuildId: "9999"})); err == nil {
		t.Fatal("expected missing build ReadBuildLogs to fail")
	}
	if _, err := buildH.PreviewBuild(ctx, connect.NewRequest(&platformv1.PreviewBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Input: &platformv1.BuildInput{SourceSnapshotId: snapID, ConfigRevision: 1}})); err == nil {
		t.Fatal("expected PreviewBuild without cluster/env to fail")
	}
	if _, err := buildH.CreateBuild(ctx, connect.NewRequest(&platformv1.CreateBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Input: &platformv1.BuildInput{SourceSnapshotId: snapID, ConfigRevision: 1}})); err == nil {
		t.Fatal("expected CreateBuild without cluster/env to fail")
	}
	if _, err := buildH.RetryBuild(ctx, connect.NewRequest(&platformv1.RetryBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, BuildId: "9999"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil RetryBuild input got %v, want InvalidArgument", err)
	}

	// GitSourceHandler lifecycle & validation branches.
	gitSvc := gitsource.NewService(db, access, box, "https://yumme.example")
	if path, handler := NewGitSourceHandler(gitSvc, buildSvc, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewGitSourceHandler failed")
	}
	gitH := &GitSourceHandler{Sources: gitSvc, Builds: buildSvc, Log: zap.NewNop()}
	if _, err := gitH.GetGitSource(context.Background(), connect.NewRequest(&platformv1.GetGitSourceRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon GetGitSource got %v", err)
	}
	emptyGit, err := gitH.GetGitSource(ctx, connect.NewRequest(&platformv1.GetGitSourceRequest{WorkspaceId: ws.ID, ApplicationId: app.ID}))
	if err != nil || emptyGit.Msg.Source != nil {
		t.Fatalf("unconfigured GetGitSource = (%+v, %v)", emptyGit, err)
	}
	if _, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unconfigured TriggerGitBuild got %v, want NotFound", err)
	}
	savedGit, err := gitH.SaveGitSource(ctx, connect.NewRequest(&platformv1.SaveGitSourceRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, RepoUrl: "https://github.com/org/repo.git", Branch: "main", AuthType: gitsource.AuthTypeNone, WebhookEnabled: true,
	}))
	if err != nil || savedGit.Msg.WebhookSecret == "" {
		t.Fatalf("SaveGitSource = (%+v, %v)", savedGit, err)
	}
	gotGit, err := gitH.GetGitSource(ctx, connect.NewRequest(&platformv1.GetGitSourceRequest{WorkspaceId: ws.ID, ApplicationId: app.ID}))
	if err != nil || gotGit.Msg.Source == nil || gotGit.Msg.Source.Branch != "main" {
		t.Fatalf("GetGitSource = (%+v, %v)", gotGit, err)
	}
	if _, err := gitH.RotateWebhookSecret(ctx, connect.NewRequest(&platformv1.RotateWebhookSecretRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil {
		t.Fatalf("RotateWebhookSecret: %v", err)
	}
	if _, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Branch: "bad branch!"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad branch TriggerGitBuild got %v, want InvalidArgument", err)
	}
	if _, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, CommitSha: "bad-sha"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad commit TriggerGitBuild got %v, want InvalidArgument", err)
	}
	if _, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err == nil {
		t.Fatal("expected TriggerGitBuild without cluster/env to fail")
	}
	if _, err := gitH.DeleteGitSource(ctx, connect.NewRequest(&platformv1.DeleteGitSourceRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil {
		t.Fatalf("DeleteGitSource: %v", err)
	}

	// DeploymentHandler error/validation & Get/Preview/Rollback/Change/Metrics branches.
	depSvc := deployment.NewService(db, access, cfgSvc, nil, nil)
	if path, handler := NewDeploymentHandler(depSvc, nil, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewDeploymentHandler failed")
	}
	depH := &DeploymentHandler{Service: depSvc, Log: zap.NewNop()}
	if _, err := depH.PreviewDeployment(ctx, connect.NewRequest(&platformv1.PreviewDeploymentRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil expected PreviewDeployment got %v, want InvalidArgument", err)
	}
	if _, err := depH.ChangeRuntime(ctx, connect.NewRequest(&platformv1.ChangeRuntimeRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Action: "BOGUS", Expected: &platformv1.ExpectedRuntime{}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid action ChangeRuntime got %v, want InvalidArgument", err)
	}
	if _, err := depH.RollbackDeployment(ctx, connect.NewRequest(&platformv1.RollbackDeploymentRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Expected: &platformv1.ExpectedRuntime{}})); err == nil {
		t.Fatal("expected RollbackDeployment without release to fail")
	}
	if _, err := depH.GetDeployment(ctx, connect.NewRequest(&platformv1.GetDeploymentRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, OperationId: "9999"})); err == nil {
		t.Fatal("expected missing GetDeployment to fail")
	}
	if _, err := depH.GetRuntimeMetrics(ctx, connect.NewRequest(&platformv1.GetRuntimeMetricsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID, Since: "bad-time"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad since GetRuntimeMetrics got %v, want InvalidArgument", err)
	}
	if _, err := depH.GetRuntimeMetrics(ctx, connect.NewRequest(&platformv1.GetRuntimeMetricsRequest{WorkspaceId: ws.ID, ApplicationId: app.ID})); err != nil && !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("unexpected GetRuntimeMetrics error: %v", err)
	}

	// CatalogHandler connection card paths (GetApplicationConnection and RevealApplicationConnection).
	catSvc := catalogdomain.NewService(db, access)
	if err := catSvc.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	wsSvc := workspace.NewService(db, access)
	invSvc := inventory.NewService(db, access, box)
	appSvc := application.NewService(db, access, noopRuntimeGuard{}, noopBuildHistory{})
	catH := &CatalogHandler{deps: CatalogDeps{
		Catalog:        catSvc,
		Workspaces:     wsSvc,
		Applications:   appSvc,
		RuntimeConfigs: cfgSvc,
		Inventory:      invSvc,
		Deployments:    depSvc,
	}, Log: zap.NewNop()}
	if _, err := catH.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, DeploymentName: "BAD SLUG!",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid slug RevealApplicationConnection got %v, want InvalidArgument", err)
	}
	if _, err := catH.GetApplicationConnection(context.Background(), connect.NewRequest(&platformv1.GetApplicationConnectionRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon GetApplicationConnection got %v, want Unauthenticated", err)
	}
	if _, err := catH.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID,
	})); err == nil {
		t.Fatal("expected undeployed/no-env GetApplicationConnection to return error")
	}
	if _, err := catH.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, DeploymentName: "default",
	})); err == nil {
		t.Fatal("expected undeployed/no-env RevealApplicationConnection to return error")
	}
	// Exercise NewCatalogHandler constructor and nil-catalog guard.
	if path, handler := NewCatalogHandler(CatalogDeps{}, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewCatalogHandler failed")
	}
	if _, err := (&CatalogHandler{Log: zap.NewNop()}).ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil catalog ListTemplates got %v, want Unavailable", err)
	}
}

func TestRemainingTransportHelpersAndEndpoints(t *testing.T) {
	// Backup transfer error and file extension helpers.
	for _, tc := range []struct {
		err  error
		want int
	}{
		{authorization.ErrInvalid, http.StatusUnauthorized},
		{authorization.ErrUnauthenticated, http.StatusUnauthorized},
		{authorization.ErrNotFound, http.StatusNotFound},
		{backup.ErrUnavailable, http.StatusServiceUnavailable},
		{errors.New("other"), http.StatusInternalServerError},
	} {
		rec := httptest.NewRecorder()
		writeBackupGrantError(rec, tc.err)
		if rec.Code != tc.want {
			t.Fatalf("writeBackupGrantError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
		}
	}
	if backupFileExtension(catalog.BackupEnginePostgres) != "dump" ||
		backupFileExtension(catalog.BackupEngineMySQL) != "sql.gz" ||
		backupFileExtension(catalog.BackupEngineRedis) != "redis.gz" ||
		backupFileExtension("other") != "bin" {
		t.Fatal("unexpected backupFileExtension mapping")
	}

	// Constructor smoke for OAuthAdmin and RuntimeConfig handlers.
	if path, h := NewOAuthAdminHandler(nil, zap.NewNop()); path == "" || h == nil {
		t.Fatal("NewOAuthAdminHandler failed")
	}
	if path, h := NewRuntimeConfigHandler(nil, zap.NewNop()); path == "" || h == nil {
		t.Fatal("NewRuntimeConfigHandler failed")
	}

	// Catalog operation, extra ports, and connection card rendering helpers.
	opMsg := catalogOperationMessage(deployment.Operation{ID: "op-1", State: "QUEUED"})
	if opMsg.Id != "op-1" || opMsg.State != "QUEUED" {
		t.Fatalf("catalogOperationMessage = %+v", opMsg)
	}
	ports := catalogRuntimePorts([]runtimeconfig.ExtraPort{{Name: "metrics", Port: 9090}})
	if len(ports) != 1 || ports[0].Port != 9090 {
		t.Fatalf("catalogRuntimePorts = %+v", ports)
	}

	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	catSvc := catalogdomain.NewService(db, access)
	if err := catSvc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	cardHTTP, err := connectionMessage(
		context.Background(),
		catSvc,
		application.View{ID: "1", WorkspaceID: "1", Name: "web", TemplateID: "postgres"},
		workspace.View{ID: "1", Slug: "team"},
		application.AppDeploymentView{EnvironmentID: "1", EnvironmentSlug: "prod", Slug: "default", DefaultDomain: "web.apps.example.com", ServingReleaseID: "1"},
		runtimeconfig.View{Revision: 1, Confirmed: true, Type: runtimeconfig.TypeHTTP, Port: 8080, ExtraPorts: []runtimeconfig.ExtraPort{{Name: "aux", Port: 8081}}},
		false,
		map[string]string{},
	)
	if err != nil || !cardHTTP.Deployed || cardHTTP.DefaultDomain != "web.apps.example.com" || cardHTTP.TemplateName == "" {
		t.Fatalf("connectionMessage HTTP = (%+v, %v)", cardHTTP, err)
	}
	cardTCP, err := connectionMessage(
		context.Background(),
		catSvc,
		application.View{ID: "2", WorkspaceID: "1", Name: "db"},
		workspace.View{ID: "1", Slug: "team"},
		application.AppDeploymentView{EnvironmentID: "1", EnvironmentSlug: "prod", Slug: "default", ServingReleaseID: "2"},
		runtimeconfig.View{Revision: 1, Confirmed: true, Type: runtimeconfig.TypeTCP, Port: 5432},
		false,
		nil,
	)
	if err != nil || !strings.Contains(cardTCP.ConnectionUrl, ":5432") {
		t.Fatalf("connectionMessage TCP = (%+v, %v)", cardTCP, err)
	}

	// GitWebhook helpers and method/token/payload guards.
	if got := truncateWebhookID(strings.Repeat("x", gitWebhookMaxIDLen+10)); len(got) != gitWebhookMaxIDLen {
		t.Fatalf("truncateWebhookID len = %d, want %d", len(got), gitWebhookMaxIDLen)
	}
	if truncateWebhookID("short") != "short" {
		t.Fatal("truncateWebhookID altered short string")
	}
	rec := httptest.NewRecorder()
	gitWebhookJSON(rec, http.StatusAccepted, map[string]string{"ok": "yes"})
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"ok":"yes"`) {
		t.Fatalf("gitWebhookJSON = %d %s", rec.Code, rec.Body.String())
	}
	user := &model.User{Username: "wh-user", PasswordHash: "hash", Status: model.UserActive, AuthVersion: 2}
	if err := db.Create(user).Error; err != nil {
		t.Fatal(err)
	}
	wh := &GitWebhookHandler{DB: db, Log: zap.NewNop()}
	if _, ok := wh.loadTriggerActor(context.Background(), ""); ok {
		t.Fatal("empty userID must not resolve actor")
	}
	if actor, ok := wh.loadTriggerActor(context.Background(), user.ID); !ok || actor.AuthVersion != 2 {
		t.Fatalf("loadTriggerActor = (%+v, %v)", actor, ok)
	}
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, gitsource.WebhookURLPath+"abc", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET webhook got %d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, gitsource.WebhookURLPath+"bad/token", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid webhook token got %d, want 401", rec.Code)
	}

	// DeleteApplication / DeleteApplicationVolumes auth guards and domain mapping.
	appSvc := application.NewService(db, access, noopRuntimeGuard{}, noopBuildHistory{})
	appH := &ApplicationHandler{Service: appSvc, Log: zap.NewNop()}
	if _, err := appH.DeleteApplication(context.Background(), connect.NewRequest(&platformv1.DeleteApplicationRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon DeleteApplication got %v", err)
	}
	if _, err := appH.DeleteApplicationVolumes(context.Background(), connect.NewRequest(&platformv1.DeleteApplicationVolumesRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon DeleteApplicationVolumes got %v", err)
	}
	p := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion})
	if _, err := appH.DeleteApplication(p, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: "999", ApplicationId: "999", ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing DeleteApplication got %v, want NotFound", err)
	}
	if _, err := appH.DeleteApplicationVolumes(p, connect.NewRequest(&platformv1.DeleteApplicationVolumesRequest{WorkspaceId: "999", ApplicationId: "999", ExpectedRevision: 1, Confirmation: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing DeleteApplicationVolumes got %v, want NotFound", err)
	}

	// IdentityHandler ChangePassword and CompletePasswordReset paths.
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis != "" {
		idSvc, err := identity.NewService(db, access)
		if err != nil {
			t.Fatal(err)
		}
		oidcMux := http.NewServeMux()
		oidcTS := httptest.NewUnstartedServer(nil)
		defer oidcTS.Close()
		baseURL := "http://" + oidcTS.Listener.Addr().String()
		mgr, err := session.New(session.Config{
			RedisAddress: redis, PublicBaseURL: baseURL,
			CookieKey: bytes.Repeat([]byte{3}, 32), CSRFKey: bytes.Repeat([]byte{4}, 32), AllowLocalHTTP: true,
		}, idSvc, access)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		idH := &IdentityHandler{Service: idSvc, Sessions: mgr, Log: zap.NewNop()}
		if _, err := idH.ChangePassword(context.Background(), connect.NewRequest(&platformv1.ChangePasswordRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("anon ChangePassword got %v", err)
		}
		if _, err := idH.CompletePasswordReset(context.Background(), connect.NewRequest(&platformv1.CompletePasswordResetRequest{Token: "bad-tok", NewPassword: "new-strong-password-123"})); err == nil {
			t.Fatal("expected invalid reset token to fail")
		}
		oauthSvc, err := oauth.NewService(db, access, idSvc, oauth.Config{PublicBaseURL: baseURL, HMACSecret: bytes.Repeat([]byte{5}, 32), AllowInsecureLoopback: true})
		if err != nil {
			t.Fatal(err)
		}
		oidcH := NewOIDCLogin(oauthSvc, mgr, false)
		oidcMux.HandleFunc("POST /auth/oidc/start", oidcH.Start)
		oidcMux.HandleFunc("GET "+OIDCCallbackPath, oidcH.Callback)
		wrappedOIDC := mgr.Middleware(oidcMux)
		oidcTS.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "198.51.100.10:1234"
			wrappedOIDC.ServeHTTP(w, r)
		})
		oidcTS.Start()
		csrfResp, err := http.Get(baseURL + "/auth/csrf")
		if err != nil {
			t.Fatal(err)
		}
		csrfBody, _ := io.ReadAll(csrfResp.Body)
		_ = csrfResp.Body.Close()
		csrfCookies := csrfResp.Cookies()
		csrfToken := ""
		if idx := strings.Index(string(csrfBody), `"csrfToken":"`); idx >= 0 {
			rest := string(csrfBody)[idx+len(`"csrfToken":"`):]
			if end := strings.Index(rest, `"`); end >= 0 {
				csrfToken = rest[:end]
			}
		}
		postStart := func(path, body string) (int, string) {
			req, _ := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", csrfToken)
			for _, c := range csrfCookies {
				req.AddCookie(c)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(data)
		}
		// Start without any enabled provider returns 404.
		if code, body := postStart("/auth/oidc/start", `{}`); code != http.StatusNotFound {
			t.Fatalf("Start without provider got %d (%s), want 404", code, body)
		}
		// Start with an explicit unknown provider returns 503.
		if code, body := postStart("/auth/oidc/start?provider=ghost", `{"redirect":"/apps","returnRequest":"req_0123456789abcdefghij"}`); code != http.StatusServiceUnavailable {
			t.Fatalf("Start unknown provider got %d (%s), want 503", code, body)
		}
		// Callback with malformed cookie redirects back to login.
		rec = httptest.NewRecorder()
		cb := httptest.NewRequest(http.MethodGet, OIDCCallbackPath, nil)
		cb.AddCookie(&http.Cookie{Name: oidcH.cookie("", 0).Name, Value: "no-dot"})
		oidcH.Callback(rec, cb)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("Callback malformed cookie got %d, want 303", rec.Code)
		}
		rec = httptest.NewRecorder()
		cb2 := httptest.NewRequest(http.MethodGet, OIDCCallbackPath+"?state=s&code=c", nil)
		cb2.AddCookie(&http.Cookie{Name: oidcH.cookie("", 0).Name, Value: "oidcb_x." + base64.RawURLEncoding.EncodeToString([]byte("/")) + ".missing"})
		oidcH.Callback(rec, cb2)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("Callback invalid provider got %d, want 303", rec.Code)
		}
		// Callback with invalid base64 destination redirects safely.
		rec = httptest.NewRecorder()
		cb3 := httptest.NewRequest(http.MethodGet, OIDCCallbackPath, nil)
		cb3.AddCookie(&http.Cookie{Name: oidcH.cookie("", 0).Name, Value: "oidcb_x.%%%invalid.team"})
		oidcH.Callback(rec, cb3)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("Callback invalid base64 got %d, want 303", rec.Code)
		}
		// Callback with legacy empty provider segment falls back safely.
		rec = httptest.NewRecorder()
		cb4 := httptest.NewRequest(http.MethodGet, OIDCCallbackPath, nil)
		cb4.AddCookie(&http.Cookie{Name: oidcH.cookie("", 0).Name, Value: "oidcb_x." + base64.RawURLEncoding.EncodeToString([]byte("/"))})
		oidcH.Callback(rec, cb4)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("Callback legacy cookie got %d, want 303", rec.Code)
		}
	}

	// Extra git_webhook paths: valid token shape but unknown token -> 401; oversized body -> 413.
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{71}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	gitSvc := gitsource.NewService(db, access, box, "https://yumme.example")
	whFull := NewGitWebhookHandler(gitSvc, nil, db, zap.NewNop(), nil)
	validTok := "ymwh_" + strings.Repeat("a", 32)
	rec = httptest.NewRecorder()
	whFull.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, gitsource.WebhookURLPath+validTok, strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown webhook token got %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	bigBody := bytes.NewReader(bytes.Repeat([]byte("a"), gitWebhookMaxBodyBytes+10))
	whFull.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, gitsource.WebhookURLPath+validTok, bigBody))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook body got %d, want 413", rec.Code)
	}

	// oidcLocalPath and oidcRetryPath edge cases.
	if oidcLocalPath("https://evil.example") != "/" || oidcLocalPath("//evil") != "/" || oidcLocalPath("/apps") != "/apps" {
		t.Fatal("unexpected oidcLocalPath normalization")
	}
	if !strings.Contains(oidcRetryPath("/apps"), "redirect=") || !strings.Contains(oidcRetryPath("/authorize?request_id=req_0123456789abcdefghij"), "return_request=") {
		t.Fatal("unexpected oidcRetryPath output")
	}

	// ConfigureClusterMachineBuild input validation guards.
	invH := &InventoryHandler{Log: zap.NewNop()}
	if _, err := invH.ConfigureClusterMachineBuild(context.Background(), connect.NewRequest(&platformv1.ConfigureClusterMachineBuildRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ConfigureClusterMachineBuild got %v", err)
	}
	for _, req := range []*platformv1.ConfigureClusterMachineBuildRequest{
		{MachineName: " ", BuildRole: "SHARED", ConcurrencyMode: "AUTO"},
		{MachineName: "node-1", BuildRole: "INVALID", ConcurrencyMode: "AUTO"},
		{MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "MANUAL", ManualConcurrency: 99},
		{MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "MANUAL", ManualConcurrency: 0},
	} {
		if _, err := invH.ConfigureClusterMachineBuild(p, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("invalid ConfigureClusterMachineBuild %+v got %v, want InvalidArgument", req, err)
		}
	}
}

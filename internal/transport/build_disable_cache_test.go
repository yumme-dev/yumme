package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// TestBuildInputWiresDisableCache proves the transport layer copies
// disable_cache from both the request and the overrides into the domain
// input; omitted protobuf fields stay nil/false.
func TestBuildInputWiresDisableCache(t *testing.T) {
	disabled := true
	in, err := buildInput(&platformv1.BuildInput{
		SourceSnapshotId: "1",
		DisableCache:     &disabled,
		Overrides:        &platformv1.BuildOverrides{DisableCache: &disabled},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !in.DisableCache || in.Overrides.DisableCache == nil || !*in.Overrides.DisableCache {
		t.Fatalf("buildInput disableCache = (%v, %+v)", in.DisableCache, in.Overrides.DisableCache)
	}
	plain, err := buildInput(&platformv1.BuildInput{SourceSnapshotId: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.DisableCache || plain.Overrides.DisableCache != nil {
		t.Fatalf("省略字段应为零值 = (%v, %+v)", plain.DisableCache, plain.Overrides.DisableCache)
	}
}

// TestTriggerGitBuildWiresDisableCache proves the git trigger handler carries
// the message flag into GitBuildInput and the acceptance freezes it into the
// dispatched config snapshot (the red-line counterpart: no registry_id
// override exists anywhere on the build path).
func TestTriggerGitBuildWiresDisableCache(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{71}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &model.User{Username: "gitdc-admin", PasswordHash: "hash", InstanceAdmin: true}
	ws := &model.Workspace{Name: "GitDC WS", Slug: "gitdc-ws"}
	if err := db.Create(admin).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(ws).Error; err != nil {
		t.Fatal(err)
	}
	app := &model.Application{WorkspaceID: ws.ID, Name: "gitdc-app", DeployMode: model.DeployModeSource}
	if err := db.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}
	ctx := authorization.WithPrincipal(context.Background(), principal)

	invSvc := inventory.NewService(db, access, box)
	cluster, err := invSvc.CreateCluster(ctx, principal, inventory.ClusterInput{Name: "集群", WorkerID: "worker-gitdc", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := invSvc.CreateRegistry(ctx, principal, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "org"})
	if err != nil {
		t.Fatal(err)
	}
	markClusterAndRegistryReady(t, db, cluster.ID, "cluster-gitdc", reg.ID)
	if _, err := invSvc.CreateEnvironment(ctx, principal, inventory.CreateEnvironmentInput{
		Slug: "prod", Name: "生产环境", ClusterIDs: []string{cluster.ID}, DefaultClusterID: cluster.ID,
		BuildClusterID: cluster.ID, RegistryID: reg.ID, RepositoryPrefix: "apps", IsDefault: true,
	}); err != nil {
		t.Fatal(err)
	}

	buildSvc := build.NewService(db, access, runtimeconfigdomain.NewService(db, access, box))
	gitSvc := gitsource.NewService(db, access, box, "https://yumme.example")
	if _, _, err := gitSvc.Save(ctx, principal, ws.ID, app.ID, gitsource.SaveInput{RepoURL: "https://git.example.com/x.git", Branch: "main", AuthType: "NONE"}); err != nil {
		t.Fatal(err)
	}
	gitH := &GitSourceHandler{Sources: gitSvc, Builds: buildSvc, Log: zap.NewNop()}
	disabled := true
	resp, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, DisableCache: &disabled, IdempotencyKey: "git-dc-1", ExpectedPolicyRevision: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	view, err := buildSvc.Get(ctx, principal, ws.ID, app.ID, resp.Msg.Build.Id)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Config.DisableCache {
		t.Fatalf("GIT 受理快照未冻结 disableCache=%#v", view.Config)
	}
	keep := false
	plainResp, err := gitH.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{
		WorkspaceId: ws.ID, ApplicationId: app.ID, DisableCache: &keep, IdempotencyKey: "git-dc-0", ExpectedPolicyRevision: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	plainView, err := buildSvc.Get(ctx, principal, ws.ID, app.ID, plainResp.Msg.Build.Id)
	if err != nil {
		t.Fatal(err)
	}
	if plainView.Config.DisableCache {
		t.Fatalf("显式 false 不应冻结=%#v", plainView.Config)
	}
}

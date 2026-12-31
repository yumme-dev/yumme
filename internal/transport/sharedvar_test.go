package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// sharedVariableTestEnv serves the SharedVariableHandler backed by the real
// sharedvar domain (with the runtimeconfig slot source wired exactly like the
// server assembly) over isolated schemas for an instance admin, a workspace
// administrator and a plain member.
func sharedVariableTestEnv(t *testing.T) (platformv1connect.SharedVariableServiceClient, platformv1connect.SharedVariableServiceClient, platformv1connect.SharedVariableServiceClient, *gorm.DB, func(authorization.Principal) platformv1connect.SharedVariableServiceClient) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "alice", PasswordHash: "hash"},
		&model.User{ID: "103", Username: "bob", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间", Slug: "space-a"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "admin"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "gateway"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "sidecar"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("INSERT INTO environments(id,slug,name,registry_id,is_default) VALUES(10,'prod','Production',601,TRUE)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(10,501,TRUE)").Error; err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{13}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service := sharedvar.NewService(db, access, box)
	rtService := runtimeconfig.NewService(db, access, box).WithSharedVariables(service)
	service.WithSlotVariables(rtService)
	_, handler := NewSharedVariableHandler(service, zap.NewNop())
	principal := func(p authorization.Principal) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), p)))
		}))
	}
	servers := []*httptest.Server{
		principal(authorization.Principal{UserID: "101", AuthVersion: 1}),
		principal(authorization.Principal{UserID: "102", AuthVersion: 1}),
		principal(authorization.Principal{UserID: "103", AuthVersion: 1}),
	}
	t.Cleanup(func() {
		for _, server := range servers {
			server.Close()
		}
	})
	clientFor := func(p authorization.Principal) platformv1connect.SharedVariableServiceClient {
		server := principal(p)
		t.Cleanup(func() { server.Close() })
		return platformv1connect.NewSharedVariableServiceClient(server.Client(), server.URL)
	}
	return platformv1connect.NewSharedVariableServiceClient(servers[0].Client(), servers[0].URL),
		platformv1connect.NewSharedVariableServiceClient(servers[1].Client(), servers[1].URL),
		platformv1connect.NewSharedVariableServiceClient(servers[2].Client(), servers[2].URL),
		db, clientFor
}

func TestSharedVariableRPCListUpsertDelete(t *testing.T) {
	admin, alice, bob, _, _ := sharedVariableTestEnv(t)
	ctx := context.Background()
	secret := "rpc-secret-value"

	// Members cannot list or write.
	if _, err := bob.ListSharedVariables(ctx, connect.NewRequest(&platformv1.ListSharedVariablesRequest{ScopeType: "WORKSPACE", ScopeId: "201"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member list: %v", err)
	}
	if _, err := bob.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "WORKSPACE", ScopeId: "201", Name: "VAR", Value: &secret})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member upsert: %v", err)
	}
	// The workspace administrator cannot write INSTANCE variables.
	if _, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "INSTANCE", Name: "VAR", Value: &secret})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("workspace admin instance upsert: %v", err)
	}

	// The admin creates an INSTANCE secret; the response never carries the
	// plaintext.
	created, err := admin.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "INSTANCE", Name: "GLOBAL_TOKEN", Sensitive: ptrBool(true), Value: &secret,
		ConsumerScopeMode: "SELECTED_WORKSPACES", AllowedTargetIds: []string{"201"},
	}))
	if err != nil {
		t.Fatalf("admin upsert: %v", err)
	}
	variable := created.Msg.Variable
	if variable.Id == "" || !variable.Sensitive || variable.Value != "" || !variable.HasValue || variable.Revision != 1 {
		t.Fatalf("created variable = %+v", variable)
	}
	payload, _ := json.Marshal(created.Msg)
	if strings.Contains(string(payload), secret) {
		t.Fatalf("响应泄漏明文: %s", payload)
	}

	// The workspace admin creates a workspace variable with a blank-allowlist
	// sensitive default.
	workspaceSecret, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Sensitive: ptrBool(true), Value: &secret,
	}))
	if err != nil {
		t.Fatalf("workspace upsert: %v", err)
	}
	if workspaceSecret.Msg.Variable.ConsumerScopeMode != "SELECTED_APPS" || len(workspaceSecret.Msg.Variable.AllowedTargetIds) != 0 {
		t.Fatalf("空白名单默认 = %+v", workspaceSecret.Msg.Variable)
	}

	preserved, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Description: "updated", ExpectedRevision: 1}))
	if err != nil || !preserved.Msg.Variable.Sensitive || !preserved.Msg.Variable.HasValue {
		t.Fatalf("omitted sensitivity: %v", err)
	}
	if _, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Sensitive: ptrBool(false), ExpectedRevision: 2})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("downgrade without value: %v", err)
	}
	empty := ""
	downgraded, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Sensitive: ptrBool(false), Value: &empty, ExpectedRevision: 2}))
	if err != nil || downgraded.Msg.Variable.Sensitive {
		t.Fatalf("downgrade with value: %v", err)
	}
	workspaceSecret, err = alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Sensitive: ptrBool(true), Value: &secret, ExpectedRevision: 3}))
	if err != nil {
		t.Fatal(err)
	}

	// Listing hides sensitive plaintext on every read path.
	for _, client := range []platformv1connect.SharedVariableServiceClient{admin, alice} {
		list, err := client.ListSharedVariables(ctx, connect.NewRequest(&platformv1.ListSharedVariablesRequest{ScopeType: "WORKSPACE", ScopeId: "201"}))
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(list.Msg.Variables) != 1 {
			t.Fatalf("list = %+v", list.Msg.Variables)
		}
		row := list.Msg.Variables[0]
		if row.Name != "API_KEY" || row.Value != "" || !row.HasValue {
			t.Fatalf("list row = %+v", row)
		}
		blob, _ := json.Marshal(list.Msg)
		if strings.Contains(string(blob), secret) {
			t.Fatalf("列表泄漏明文: %s", blob)
		}
	}

	// Updates enforce the optimistic revision.
	if _, err := alice.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "WORKSPACE", ScopeId: "201", Name: "API_KEY", Sensitive: ptrBool(true), ExpectedRevision: 99,
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期修订: %v", err)
	}

	// Delete rejects forged scope coordinates before authorization and
	// requires the matching revision.
	if _, err := alice.DeleteSharedVariable(ctx, connect.NewRequest(&platformv1.DeleteSharedVariableRequest{VariableId: workspaceSecret.Msg.Variable.Id, ScopeType: "WORKSPACE", ScopeId: "202", ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("伪造删除作用域: %v", err)
	}
	if _, err := alice.DeleteSharedVariable(ctx, connect.NewRequest(&platformv1.DeleteSharedVariableRequest{VariableId: variable.Id, ScopeType: "INSTANCE", ScopeId: "0", ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("空间管理员删除全局变量: %v", err)
	}
	if _, err := alice.DeleteSharedVariable(ctx, connect.NewRequest(&platformv1.DeleteSharedVariableRequest{VariableId: workspaceSecret.Msg.Variable.Id, ScopeType: "WORKSPACE", ScopeId: "201", ExpectedRevision: 4})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := alice.DeleteSharedVariable(ctx, connect.NewRequest(&platformv1.DeleteSharedVariableRequest{VariableId: workspaceSecret.Msg.Variable.Id, ScopeType: "WORKSPACE", ScopeId: "201", ExpectedRevision: 4})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("重复删除: %v", err)
	}
}

func TestSharedVariableRPCPreview(t *testing.T) {
	admin, alice, bob, _, _ := sharedVariableTestEnv(t)
	ctx := context.Background()
	// Seed an INSTANCE secret that authorizes only app 302.
	if _, err := admin.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "INSTANCE", Name: "HIDDEN", Sensitive: ptrBool(true), Value: ptrString("hush"),
		ConsumerScopeMode: "SELECTED_APPS", AllowedTargetIds: []string{"302"},
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.UpsertSharedVariable(ctx, connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "INSTANCE", Name: "PUBLIC", Value: ptrString("hello"),
	})); err != nil {
		t.Fatal(err)
	}

	// App 301's preview must not reveal HIDDEN's existence.
	preview, err := alice.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: "10", DeploymentName: "default",
	}))
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Msg.TotalCount != 1 || len(preview.Msg.Variables) != 1 || preview.Msg.Variables[0].Name != "PUBLIC" {
		t.Fatalf("零探测预览 = %+v", preview.Msg)
	}
	blob, _ := json.Marshal(preview.Msg)
	if strings.Contains(string(blob), "hush") || strings.Contains(string(blob), "HIDDEN") {
		t.Fatalf("预览泄漏: %s", blob)
	}
	// App 302 is authorized and sees the sensitive fact (never the plaintext).
	authorized, err := alice.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{
		WorkspaceId: "201", ApplicationId: "302", EnvironmentId: "10", DeploymentName: "default",
	}))
	if err != nil || authorized.Msg.TotalCount != 2 {
		t.Fatalf("授权预览 = %+v %v", authorized.Msg, err)
	}
	for _, item := range authorized.Msg.Variables {
		if item.Name == "HIDDEN" && (!item.Sensitive || item.PlainValue != "" || !item.Authorized) {
			t.Fatalf("授权敏感条目 = %+v", item)
		}
	}

	// The plain member without application membership cannot preview.
	if _, err := bob.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: "10", DeploymentName: "default",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("无成员预览: %v", err)
	}
	// Unknown applications fail closed.
	if _, err := alice.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{
		WorkspaceId: "201", ApplicationId: "999", EnvironmentId: "10", DeploymentName: "default",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未知应用预览: %v", err)
	}
	_ = admin
}

func ptrString(value string) *string { return &value }

func TestSharedVariableRPCScopeCeiling(t *testing.T) {
	// A workspace:write PAT without app:secret cannot write sensitive
	// workspace variables through the RPC surface.
	_, _, _, db, clientFor := sharedVariableTestEnv(t)
	token := model.AccessToken{UserID: "102", Name: "受限令牌", TokenHash: strings.Repeat("d", 63) + "e", AuthVersion: 1, Scopes: []string{authscope.ScopeWorkspaceWrite, authscope.ScopeAppConfig}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	limited := clientFor(authorization.Principal{UserID: "102", AuthVersion: 1, TokenID: token.ID, Scopes: token.Scopes})
	secret := "v"
	if _, err := limited.UpsertSharedVariable(context.Background(), connect.NewRequest(&platformv1.UpsertSharedVariableRequest{
		ScopeType: "WORKSPACE", ScopeId: "201", Name: "NEEDS_SECRET", Sensitive: ptrBool(true), Value: &secret,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("缺 app:secret 令牌: %v", err)
	}
}

func ptrBool(v bool) *bool { return &v }

package transport

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func TestRPCErrorMapping(t *testing.T) {
	if err := RPCError(zap.NewNop(), nil); err != nil {
		t.Fatalf("nil error mapped to %v", err)
	}
	cases := []struct {
		name      string
		err       error
		wantCode  connect.Code
		forbidSub string
	}{
		{"unauthenticated", authorization.ErrUnauthenticated, connect.CodeUnauthenticated, ""},
		{"credentials", identity.ErrCredentials, connect.CodeUnauthenticated, ""},
		{"scope_denied", authorization.ScopeDeniedError{Required: authscope.ScopePlatformWrite}, connect.CodePermissionDenied, ""},
		{"denied", authorization.ErrDenied, connect.CodePermissionDenied, ""},
		{"not_found", authorization.ErrNotFound, connect.CodeNotFound, ""},
		{"conflict", authorization.ErrConflict, connect.CodeAborted, ""},
		{"invalid", authorization.ErrInvalid, connect.CodeInvalidArgument, ""},
		{"password", security.ErrPassword, connect.CodeInvalidArgument, ""},
		{"rate_limited", session.ErrRateLimited, connect.CodeResourceExhausted, ""},
		{"session_unavailable", session.ErrUnavailable, connect.CodeUnavailable, ""},
		{"canceled", context.Canceled, connect.CodeCanceled, ""},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded, ""},
		{"pg_unique", &pgconn.PgError{Code: "23505", Detail: "secret-detail"}, connect.CodeAlreadyExists, "secret-detail"},
		{"pg_check", &pgconn.PgError{Code: "23514", Detail: "secret-detail"}, connect.CodeInvalidArgument, "secret-detail"},
		{"pg_invalid_text", &pgconn.PgError{Code: "22P02", Detail: "secret-detail"}, connect.CodeInvalidArgument, "secret-detail"},
		{"pg_numeric_range", &pgconn.PgError{Code: "22003", Detail: "secret-detail"}, connect.CodeInvalidArgument, "secret-detail"},
		{"pg_other", &pgconn.PgError{Code: "XX000", Detail: "secret-detail"}, connect.CodeInternal, "secret-detail"},
		{"unknown", errors.New("raw-internal-secret"), connect.CodeInternal, "raw-internal-secret"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := RPCError(zap.NewNop(), tc.err)
			if got := connect.CodeOf(mapped); got != tc.wantCode {
				t.Fatalf("code = %v, want %v (err=%v)", got, tc.wantCode, mapped)
			}
			if tc.forbidSub != "" && strings.Contains(mapped.Error(), tc.forbidSub) {
				t.Fatalf("mapped error leaked %q: %s", tc.forbidSub, mapped.Error())
			}
		})
	}
}

func TestStrictJSONCodec(t *testing.T) {
	codec := StrictJSONCodec{}
	if codec.Name() != "json" {
		t.Fatalf("Name() = %q, want json", codec.Name())
	}
	raw, err := codec.Marshal(&platformv1.CreateWorkspaceRequest{Name: "Team", Slug: "team"})
	if err != nil {
		t.Fatal(err)
	}
	var out platformv1.CreateWorkspaceRequest
	if err := codec.Unmarshal(raw, &out); err != nil {
		t.Fatalf("valid unmarshal failed: %v", err)
	}
	if out.Name != "Team" || out.Slug != "team" {
		t.Fatalf("unexpected decoded request: %+v", &out)
	}
	if err := codec.Unmarshal([]byte(`{"name":"Team","slug":"team","unknownField":1}`), &out); err == nil {
		t.Fatal("expected unknown JSON field to be rejected")
	}
	if _, err := codec.Marshal("not-a-proto"); err == nil {
		t.Fatal("expected non-proto Marshal to fail")
	}
	if err := codec.Unmarshal([]byte(`{}`), "not-a-proto"); err == nil {
		t.Fatal("expected non-proto Unmarshal to fail")
	}
}

func TestValidationInterceptorRejectsUnknownWireFields(t *testing.T) {
	interceptor := ValidationInterceptor()
	handler := interceptor(func(_ context.Context, _ connect.AnyRequest) (connect.AnyResponse, error) {
		return connect.NewResponse(&platformv1.CreateWorkspaceResponse{}), nil
	})

	// Clean message passes.
	if _, err := handler(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "Team", Slug: "team"})); err != nil {
		t.Fatalf("clean request rejected: %v", err)
	}

	unknownBytes := protowire.AppendTag(nil, 99, protowire.VarintType)
	unknownBytes = protowire.AppendVarint(unknownBytes, 1)

	// Top-level unknown field.
	top := &platformv1.CreateWorkspaceRequest{Name: "Team", Slug: "team"}
	top.ProtoReflect().SetUnknown(unknownBytes)
	if _, err := handler(context.Background(), connect.NewRequest(top)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("top-level unknown field got %v, want InvalidArgument", err)
	}

	// Nested message unknown field.
	nested := &platformv1.SaveBuildConfigRequest{
		WorkspaceId:   "1",
		ApplicationId: "2",
		Config:        &platformv1.BuildConfig{Dockerfile: "Dockerfile"},
	}
	nested.Config.ProtoReflect().SetUnknown(unknownBytes)
	if _, err := handler(context.Background(), connect.NewRequest(nested)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nested unknown field got %v, want InvalidArgument", err)
	}

	// Repeated message element unknown field.
	elem := &platformv1.BuildSecretRef{SecretId: "1"}
	elem.ProtoReflect().SetUnknown(unknownBytes)
	repeated := &platformv1.SaveBuildConfigRequest{
		WorkspaceId:   "1",
		ApplicationId: "2",
		Config:        &platformv1.BuildConfig{SecretRefs: []*platformv1.BuildSecretRef{elem}},
	}
	if _, err := handler(context.Background(), connect.NewRequest(repeated)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("repeated element unknown field got %v, want InvalidArgument", err)
	}

	// Map value unknown field via direct hasUnknown check (round-trip protobuf wire encoding).
	mapCheck := &platformv1.CreateEnvironmentRequest{
		Slug: "dev",
		Name: "Dev",
		ResourceDefault: func() *platformv1.ExecutionResources {
			r := &platformv1.ExecutionResources{CpuMillis: 100, MemoryMib: 128}
			raw, _ := proto.Marshal(r)
			raw = append(raw, unknownBytes...)
			var decoded platformv1.ExecutionResources
			_ = proto.Unmarshal(raw, &decoded)
			return &decoded
		}(),
	}
	if _, err := handler(context.Background(), connect.NewRequest(mapCheck)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("decoded nested unknown field got %v, want InvalidArgument", err)
	}
}

type noopRuntimeGuard struct{}

func (noopRuntimeGuard) StoppedForArchive(*gorm.DB, string, string) (bool, error) {
	return true, nil
}
func (noopRuntimeGuard) CleanupPlacements(*gorm.DB, string, string) (map[string]string, error) {
	return map[string]string{}, nil
}

type noopBuildHistory struct{}

func (noopBuildHistory) CleanupBuildClusters(*gorm.DB, string, string) ([]string, error) {
	return nil, nil
}

func TestWorkspaceAndApplicationHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	admin := &model.User{Username: "tr-admin", PasswordHash: "hash", InstanceAdmin: true}
	member := &model.User{Username: "tr-member", PasswordHash: "hash"}
	for _, u := range []*model.User{admin, member} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	wsSvc := workspace.NewService(db, access)
	appSvc := application.NewService(db, access, noopRuntimeGuard{}, noopBuildHistory{})
	wsH := &WorkspaceHandler{Service: wsSvc, Log: zap.NewNop()}
	appH := &ApplicationHandler{Service: appSvc, Log: zap.NewNop()}

	// Unauthenticated requests are rejected consistently.
	if _, err := wsH.ListWorkspaces(context.Background(), connect.NewRequest(&platformv1.ListWorkspacesRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListWorkspaces got %v, want Unauthenticated", err)
	}
	if _, err := appH.ListApplications(context.Background(), connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: "1"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListApplications got %v, want Unauthenticated", err)
	}

	ctx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true})

	// Workspace lifecycle: create, get, list, update, member add/role/remove.
	createdWS, err := wsH.CreateWorkspace(ctx, connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "Transport WS", Slug: "tr-ws", Description: "initial"}))
	if err != nil {
		t.Fatal(err)
	}
	ws := createdWS.Msg.Workspace
	if ws == nil || ws.Slug != "tr-ws" || ws.Revision != 1 {
		t.Fatalf("unexpected workspace: %+v", ws)
	}
	if _, err := wsH.CreateWorkspace(ctx, connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "Dup WS", Slug: "tr-ws"})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("duplicate workspace slug got %v, want Aborted", err)
	}
	fetchedWS, err := wsH.GetWorkspace(ctx, connect.NewRequest(&platformv1.GetWorkspaceRequest{WorkspaceId: ws.Id}))
	if err != nil || fetchedWS.Msg.Workspace.Slug != "tr-ws" {
		t.Fatalf("GetWorkspace = (%+v, %v)", fetchedWS, err)
	}
	listedWS, err := wsH.ListWorkspaces(ctx, connect.NewRequest(&platformv1.ListWorkspacesRequest{Limit: 10}))
	if err != nil || len(listedWS.Msg.Workspaces) != 1 {
		t.Fatalf("ListWorkspaces = (%+v, %v)", listedWS, err)
	}
	updatedWS, err := wsH.UpdateWorkspace(ctx, connect.NewRequest(&platformv1.UpdateWorkspaceRequest{
		WorkspaceId: ws.Id, Name: "Transport WS v2", Slug: ws.Slug, Description: "updated", ExpectedRevision: ws.Revision,
	}))
	if err != nil || updatedWS.Msg.Workspace.Name != "Transport WS v2" {
		t.Fatalf("UpdateWorkspace = (%+v, %v)", updatedWS, err)
	}
	wsRev := updatedWS.Msg.Workspace.Revision

	if _, err := wsH.AddWorkspaceMember(ctx, connect.NewRequest(&platformv1.AddWorkspaceMemberRequest{WorkspaceId: ws.Id, Username: "tr-member", Role: "member"})); err != nil {
		t.Fatalf("AddWorkspaceMember: %v", err)
	}
	members, err := wsH.ListWorkspaceMembers(ctx, connect.NewRequest(&platformv1.ListWorkspaceMembersRequest{WorkspaceId: ws.Id}))
	if err != nil || len(members.Msg.Members) != 2 {
		t.Fatalf("ListWorkspaceMembers = (%+v, %v)", members, err)
	}
	foundMember := false
	for _, m := range members.Msg.Members {
		if m.Username == "tr-member" && m.Role == "member" {
			foundMember = true
		}
	}
	if !foundMember {
		t.Fatalf("ListWorkspaceMembers missing tr-member: %+v", members.Msg.Members)
	}
	if _, err := wsH.ChangeWorkspaceMemberRole(ctx, connect.NewRequest(&platformv1.ChangeWorkspaceMemberRoleRequest{WorkspaceId: ws.Id, UserId: member.ID, Role: "admin"})); err != nil {
		t.Fatalf("ChangeWorkspaceMemberRole: %v", err)
	}
	if _, err := wsH.RemoveWorkspaceMember(ctx, connect.NewRequest(&platformv1.RemoveWorkspaceMemberRequest{WorkspaceId: ws.Id, UserId: member.ID})); err != nil {
		t.Fatalf("RemoveWorkspaceMember: %v", err)
	}

	// Application lifecycle: create, duplicate name -> AlreadyExists, get, list, update, archive.
	createdApp, err := appH.CreateApplication(ctx, connect.NewRequest(&platformv1.CreateApplicationRequest{
		WorkspaceId: ws.Id, Name: "tr-app", IdempotencyKey: "tr-app-1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	app := createdApp.Msg.Application
	if app == nil || app.Name != "tr-app" {
		t.Fatalf("unexpected app: %+v", app)
	}
	wantConfigPath := "/w/" + ws.Slug + "/apps/" + app.Name + "/deployments/runtime-config"
	if createdApp.Msg.ConfigurationPath != wantConfigPath {
		t.Fatalf("ConfigurationPath = %q, want %q", createdApp.Msg.ConfigurationPath, wantConfigPath)
	}
	if _, err := appH.CreateApplication(ctx, connect.NewRequest(&platformv1.CreateApplicationRequest{
		WorkspaceId: ws.Id, Name: "tr-app", IdempotencyKey: "tr-app-2",
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate app name got %v, want AlreadyExists", err)
	}
	gotApp, err := appH.GetApplication(ctx, connect.NewRequest(&platformv1.GetApplicationRequest{WorkspaceId: ws.Id, ApplicationId: app.Id}))
	if err != nil || gotApp.Msg.Application.Id != app.Id {
		t.Fatalf("GetApplication = (%+v, %v)", gotApp, err)
	}
	listedApps, err := appH.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: ws.Id, Limit: 10}))
	if err != nil || len(listedApps.Msg.Applications) != 1 {
		t.Fatalf("ListApplications = (%+v, %v)", listedApps, err)
	}
	updatedApp, err := appH.UpdateApplication(ctx, connect.NewRequest(&platformv1.UpdateApplicationRequest{
		WorkspaceId: ws.Id, ApplicationId: app.Id, Name: app.Name, Description: "updated app", ExpectedRevision: app.Revision,
	}))
	if err != nil || updatedApp.Msg.Application.Description != "updated app" {
		t.Fatalf("UpdateApplication = (%+v, %v)", updatedApp, err)
	}
	if _, err := appH.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{
		WorkspaceId: ws.Id, ApplicationId: app.Id, ExpectedRevision: updatedApp.Msg.Application.Revision,
	})); err != nil {
		t.Fatalf("ArchiveApplication: %v", err)
	}
	if _, err := wsH.ArchiveWorkspace(ctx, connect.NewRequest(&platformv1.ArchiveWorkspaceRequest{WorkspaceId: ws.Id, ExpectedRevision: wsRev})); err != nil {
		t.Fatalf("ArchiveWorkspace: %v", err)
	}
}

func TestCredentialErrorMarker(t *testing.T) {
	for _, tc := range []struct {
		err    error
		marker string
	}{{authorization.ErrUnauthenticated, ""}, {identity.ErrCredentials, "invalid_credentials"}, {session.ErrMFAChallengeInvalid, "invalid_credentials"}} {
		var mapped *connect.Error
		if err := RPCError(zap.NewNop(), tc.err); !errors.As(err, &mapped) || mapped.Code() != connect.CodeUnauthenticated || mapped.Meta().Get("X-Yumme-Error") != tc.marker {
			t.Fatalf("unexpected mapping for %v: %v", tc.err, err)
		}
	}
}

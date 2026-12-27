package authorization

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

func TestContextAndScopeHelpers(t *testing.T) {
	if _, err := FromContext(context.Background()); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("missing principal error = %v, want ErrUnauthenticated", err)
	}
	if _, err := FromContext(WithPrincipal(context.Background(), Principal{})); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("empty principal error = %v, want ErrUnauthenticated", err)
	}
	want := Principal{UserID: "42", AuthVersion: 2}
	got, err := FromContext(WithPrincipal(context.Background(), want))
	if err != nil || got.UserID != "42" || got.AuthVersion != 2 {
		t.Fatalf("FromContext = (%+v, %v), want %+v", got, err, want)
	}

	session := Principal{UserID: "42"}
	if !session.HasAnyScope(authscope.ScopeAppDeploy, authscope.ScopePlatformWrite) {
		t.Fatal("interactive session must satisfy HasAnyScope")
	}
	bearer := Principal{UserID: "42", TokenID: "9", Scopes: []string{authscope.ScopeWorkspaceRead}}
	if !bearer.HasAnyScope(authscope.ScopeAppRead, authscope.ScopeWorkspaceRead) {
		t.Fatal("bearer holding one requested scope must pass HasAnyScope")
	}
	if bearer.HasAnyScope(authscope.ScopeAppDeploy, authscope.ScopePlatformWrite) {
		t.Fatal("bearer missing all requested scopes must fail HasAnyScope")
	}

	for _, action := range applicationActions {
		if scope := ScopeForAction(action); scope == "" {
			t.Fatalf("ScopeForAction(%s) returned empty scope", action)
		}
	}
	if scope := ScopeForAction(Action("unknown:action")); scope != "" {
		t.Fatalf("ScopeForAction(unknown) = %q, want empty", scope)
	}
}

func TestRefreshMatrix(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access := newReplica(t, db)

	active := &model.User{Username: "auth-active", PasswordHash: "hash", AuthVersion: 2}
	disabled := &model.User{Username: "auth-disabled", PasswordHash: "hash", Status: model.UserDisabled, AuthVersion: 1}
	for _, u := range []*model.User{active, disabled} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	validPAT := &model.AccessToken{
		UserID: active.ID, Name: "valid", TokenHash: strings.Repeat("1", 64),
		AuthVersion: 2, Scopes: []string{authscope.ScopeAppRead}, ExpiresAt: time.Now().Add(time.Hour),
	}
	expiredPAT := &model.AccessToken{
		UserID: active.ID, Name: "expired", TokenHash: strings.Repeat("2", 64),
		AuthVersion: 2, Scopes: []string{authscope.ScopeAppRead},
		CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Minute),
	}
	stalePAT := &model.AccessToken{
		UserID: active.ID, Name: "stale", TokenHash: strings.Repeat("3", 64),
		AuthVersion: 1, Scopes: []string{authscope.ScopeAppRead}, ExpiresAt: time.Now().Add(time.Hour),
	}
	for _, tok := range []*model.AccessToken{validPAT, expiredPAT, stalePAT} {
		if err := db.Create(tok).Error; err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name     string
		supplied Principal
		verifier func(*gorm.DB, Principal) (Principal, error)
		wantErr  error
	}{
		{"invalid_user_id", Principal{UserID: "not-a-number", AuthVersion: 1}, nil, ErrUnauthenticated},
		{"unknown_user", Principal{UserID: "99999999", AuthVersion: 1}, nil, ErrUnauthenticated},
		{"disabled_user", Principal{UserID: disabled.ID, AuthVersion: 1}, nil, ErrUnauthenticated},
		{"stale_auth_version", Principal{UserID: active.ID, AuthVersion: 1}, nil, ErrUnauthenticated},
		{"unknown_auth_kind", Principal{UserID: active.ID, AuthVersion: 2, AuthKind: "api_key"}, nil, ErrUnauthenticated},
		{"oauth_nil_verifier", Principal{UserID: active.ID, AuthVersion: 2, AuthKind: "oauth", OAuthGrantID: "1", OAuthTokenSignature: "sig", Audience: "https://a/mcp"}, nil, ErrUnauthenticated},
		{"oauth_missing_grant", Principal{UserID: active.ID, AuthVersion: 2, AuthKind: "oauth", OAuthTokenSignature: "sig", Audience: "https://a/mcp"}, func(_ *gorm.DB, p Principal) (Principal, error) { return p, nil }, ErrUnauthenticated},
		{"oauth_verifier_mismatch", Principal{UserID: active.ID, AuthVersion: 2, AuthKind: "oauth", OAuthGrantID: "1", OAuthTokenSignature: "sig", Audience: "https://a/mcp"}, func(_ *gorm.DB, p Principal) (Principal, error) { p.Audience = "https://other/mcp"; return p, nil }, ErrUnauthenticated},
		{"oauth_valid", Principal{UserID: active.ID, AuthVersion: 2, AuthKind: "oauth", OAuthGrantID: "1", OAuthTokenSignature: "sig", Audience: "https://a/mcp"}, func(_ *gorm.DB, p Principal) (Principal, error) { p.Scopes = []string{authscope.ScopeAppRead}; return p, nil }, nil},
		{"pat_not_found", Principal{UserID: active.ID, AuthVersion: 2, TokenID: "99999999", AuthKind: "pat"}, nil, ErrUnauthenticated},
		{"pat_expired", Principal{UserID: active.ID, AuthVersion: 2, TokenID: expiredPAT.ID, AuthKind: "pat"}, nil, ErrUnauthenticated},
		{"pat_stale_version", Principal{UserID: active.ID, AuthVersion: 2, TokenID: stalePAT.ID, AuthKind: "pat"}, nil, ErrUnauthenticated},
		{"pat_valid", Principal{UserID: active.ID, AuthVersion: 2, TokenID: validPAT.ID, AuthKind: "pat", Audience: "https://a/api"}, nil, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			access.SetOAuthVerifier(tc.verifier)
			got, err := access.Refresh(db, tc.supplied)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Refresh error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected Refresh error: %v", err)
			}
			if got.UserID != active.ID || got.AuthVersion != 2 {
				t.Fatalf("unexpected refreshed principal: %+v", got)
			}
		})
	}
}

func TestWorkspaceAndApplicationAccessMatrix(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access := newReplica(t, db)

	admin := &model.User{Username: "mx-admin", PasswordHash: "hash", InstanceAdmin: true}
	wsAdmin := &model.User{Username: "mx-wsadmin", PasswordHash: "hash"}
	member := &model.User{Username: "mx-member", PasswordHash: "hash"}
	outsider := &model.User{Username: "mx-outsider", PasswordHash: "hash"}
	for _, u := range []*model.User{admin, wsAdmin, member, outsider} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	activeWS := &model.Workspace{Name: "Active", Slug: "mx-active"}
	archivedWS := &model.Workspace{Name: "Archived", Slug: "mx-archived", Status: model.ResourceArchived}
	for _, ws := range []*model.Workspace{activeWS, archivedWS} {
		if err := db.Create(ws).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: activeWS.ID, UserID: wsAdmin.ID, Role: model.WorkspaceAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: activeWS.ID, UserID: member.ID, Role: model.WorkspaceMemberRole}).Error; err != nil {
		t.Fatal(err)
	}
	appGranted := &model.Application{WorkspaceID: activeWS.ID, Name: "granted"}
	appHidden := &model.Application{WorkspaceID: activeWS.ID, Name: "hidden"}
	appArchived := &model.Application{WorkspaceID: activeWS.ID, Name: "archived", Status: model.ResourceArchived}
	for _, app := range []*model.Application{appGranted, appHidden, appArchived} {
		if err := db.Create(app).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: activeWS.ID, ApplicationID: appGranted.ID, UserID: member.ID, Role: "developer"}).Error; err != nil {
		t.Fatal(err)
	}

	adminP := Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}
	wsAdminP := Principal{UserID: wsAdmin.ID, AuthVersion: 1}
	memberP := Principal{UserID: member.ID, AuthVersion: 1}
	outsiderP := Principal{UserID: outsider.ID, AuthVersion: 1}

	if _, err := access.WorkspaceRole(db, adminP, "bad-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invalid workspace id error = %v, want ErrNotFound", err)
	}
	if _, err := access.WorkspaceRole(db, adminP, archivedWS.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archived workspace error = %v, want ErrNotFound", err)
	}
	if role, err := access.WorkspaceRole(db, adminP, activeWS.ID); err != nil || role != "instance_admin" {
		t.Fatalf("instance admin role = (%q, %v)", role, err)
	}
	if role, err := access.WorkspaceRole(db, wsAdminP, activeWS.ID); err != nil || role != "workspace_admin" {
		t.Fatalf("workspace admin role = (%q, %v)", role, err)
	}
	if role, err := access.WorkspaceRole(db, memberP, activeWS.ID); err != nil || role != "member" {
		t.Fatalf("member role = (%q, %v)", role, err)
	}
	if _, err := access.WorkspaceRole(db, outsiderP, activeWS.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider error = %v, want ErrNotFound", err)
	}

	if err := access.RequireWorkspaceAdmin(db, memberP, activeWS.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("member RequireWorkspaceAdmin = %v, want ErrDenied", err)
	}
	if err := access.RequireWorkspaceAdminRead(db, wsAdminP, activeWS.ID); err != nil {
		t.Fatalf("workspace admin RequireWorkspaceAdminRead = %v", err)
	}
	roWsAdmin := Principal{UserID: wsAdmin.ID, AuthVersion: 1, TokenID: "77", Scopes: []string{authscope.ScopeWorkspaceRead}}
	if err := access.RequireWorkspaceAdmin(db, roWsAdmin, activeWS.ID); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("read-only ws admin write = %v, want ErrScopeDenied", err)
	}

	// Application visibility and scope ordering: missing role/grant returns ErrNotFound;
	// valid role with insufficient bearer scope returns ScopeDeniedError.
	if _, _, err := access.Application(db, adminP, "bad", appGranted.ID, ApplicationRead); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invalid app workspace id = %v, want ErrNotFound", err)
	}
	if _, _, err := access.Application(db, adminP, activeWS.ID, appArchived.ID, ApplicationRead); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archived app = %v, want ErrNotFound", err)
	}
	if _, _, err := access.Application(db, memberP, activeWS.ID, appHidden.ID, ApplicationRead); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ungranted app = %v, want ErrNotFound", err)
	}
	if _, _, err := access.Application(db, memberP, activeWS.ID, appGranted.ID, DeploymentWrite); err != nil {
		t.Fatalf("developer DeploymentWrite = %v", err)
	}
	if _, _, err := access.Application(db, memberP, activeWS.ID, appGranted.ID, ConfigWrite); !errors.Is(err, ErrNotFound) {
		t.Fatalf("developer ConfigWrite = %v, want ErrNotFound", err)
	}
	roMember := Principal{UserID: member.ID, AuthVersion: 1, TokenID: "88", Scopes: []string{authscope.ScopeAppRead}}
	var scopeErr ScopeDeniedError
	if _, _, err := access.Application(db, roMember, activeWS.ID, appGranted.ID, DeploymentWrite); !errors.As(err, &scopeErr) || scopeErr.Required != authscope.ScopeAppDeploy {
		t.Fatalf("under-scoped developer deploy = %v, want ScopeDeniedError(app:deploy)", err)
	}

	// ApplicationQuery must filter rows in SQL rather than relying on callers.
	qMember, err := access.ApplicationQuery(db, memberP, activeWS.ID)
	if err != nil {
		t.Fatal(err)
	}
	var memberApps []model.Application
	if err := qMember.Find(&memberApps).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberApps) != 1 || memberApps[0].ID != appGranted.ID {
		t.Fatalf("member ApplicationQuery returned %+v, want only granted app", memberApps)
	}

	qAdmin, err := access.ApplicationQuery(db, wsAdminP, activeWS.ID)
	if err != nil {
		t.Fatal(err)
	}
	var adminApps []model.Application
	if err := qAdmin.Find(&adminApps).Error; err != nil {
		t.Fatal(err)
	}
	if len(adminApps) != 2 {
		t.Fatalf("workspace admin ApplicationQuery returned %d active apps, want 2", len(adminApps))
	}
}

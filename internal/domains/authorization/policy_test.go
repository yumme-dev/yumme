package authorization

import (
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

func TestFixedRoleMatrix(t *testing.T) {
	p, err := NewPolicy()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		role   string
		action Action
		want   bool
	}{
		{"viewer", BuildRead, true}, {"viewer", LogsRead, true}, {"viewer", SourceRead, false}, {"viewer", BuildWrite, false},
		{"developer", SourceUpload, true}, {"developer", DeploymentWrite, true}, {"developer", RuntimeWrite, false}, {"developer", ConfigWrite, false}, {"developer", SecretWrite, false},
		{"maintainer", RuntimeWrite, true}, {"maintainer", ConfigWrite, true}, {"maintainer", SecretWrite, true}, {"maintainer", MemberWrite, false}, {"maintainer", ApplicationWrite, false},
		{"workspace_admin", MemberWrite, true}, {"workspace_admin", ApplicationWrite, true}, {"instance_admin", SourceRead, true}, {"instance_admin", DeploymentWrite, true},
		{"toString", BuildRead, false}, {"*", ConfigWrite, false},
	}
	for _, tc := range cases {
		t.Run(tc.role+"/"+string(tc.action), func(t *testing.T) {
			if got := p.Allows(tc.role, tc.action); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestPrincipalCapabilitiesConsistentAcrossEntrypoints(t *testing.T) {
	p, err := NewPolicy()
	if err != nil {
		t.Fatal(err)
	}
	sessionPrincipal := Principal{UserID: "user", InstanceAdmin: true}
	patPrincipal := Principal{UserID: "user", TokenID: "pat", InstanceAdmin: true, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}}
	oauthPrincipal := Principal{UserID: "user", AuthKind: "oauth", OAuthGrantID: "1", InstanceAdmin: true, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}}
	if !patPrincipal.IsBearer() || !oauthPrincipal.IsBearer() || sessionPrincipal.IsBearer() {
		t.Fatal("Bearer 判定错误")
	}
	want := p.Capabilities("maintainer", sessionPrincipal, "app")
	gotPAT := p.Capabilities("maintainer", patPrincipal, "app")
	gotOAuth := p.Capabilities("maintainer", oauthPrincipal, "app")
	if len(want) == 0 || len(gotPAT) != len(want) || len(gotOAuth) != len(want) {
		t.Fatalf("四端能力不一致: session=%v pat=%v oauth=%v", want, gotPAT, gotOAuth)
	}
}

func TestHierarchicalScopePrincipalAndErrors(t *testing.T) {
	p, err := NewPolicy()
	if err != nil {
		t.Fatal(err)
	}
	ro := Principal{Scopes: authscope.DefaultReadOnlyScopes(), UserID: "user", TokenID: "pat", InstanceAdmin: true}
	readActions := []Action{
		ApplicationRead, SourceRead, BuildRead, LogsRead, DeploymentRead, RuntimeRead, ConfigRead,
	}
	for _, action := range readActions {
		if !ro.permits(action) {
			t.Fatalf("read-only principal should permit %s", action)
		}
	}
	writeActions := []Action{
		ApplicationWrite, SourceUpload, BuildWrite, DeploymentWrite, RuntimeWrite, ConfigWrite, SecretWrite, MemberWrite,
	}
	for _, action := range writeActions {
		if ro.permits(action) {
			t.Fatalf("read-only principal must deny %s", action)
		}
	}
	caps := p.Capabilities("instance_admin", ro, "app")
	if len(caps) != len(readActions) {
		t.Fatalf("unexpected read-only capabilities: %v", caps)
	}

	// CI/CD deploy token permits deploy actions only, not config, secrets, or management.
	ci := Principal{Scopes: []string{authscope.ScopeAppRead, authscope.ScopeAppDeploy}, UserID: "user", TokenID: "pat", InstanceAdmin: true}
	if !ci.permits(SourceUpload) || !ci.permits(BuildWrite) || !ci.permits(DeploymentWrite) || !ci.permits(RuntimeWrite) {
		t.Fatal("CI token must allow deploy actions")
	}
	if ci.permits(ConfigWrite) || ci.permits(SecretWrite) || ci.permits(ApplicationWrite) || ci.permits(MemberWrite) {
		t.Fatal("CI token must deny config, secret, and manage actions")
	}

	access := &Access{Policy: p}
	if err := access.RequireInstance(ci); !errors.Is(err, ErrScopeDenied) || !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "platform:write") {
		t.Fatalf("expected ScopeDeniedError for platform:write, got %v", err)
	}
	if err := access.RequireInstanceRead(ci); !errors.Is(err, ErrScopeDenied) || !strings.Contains(err.Error(), "platform:read") {
		t.Fatalf("expected ScopeDeniedError for platform:read, got %v", err)
	}
	platRO := Principal{Scopes: []string{authscope.ScopePlatformRead}, UserID: "user", TokenID: "pat", InstanceAdmin: true}
	if err := access.RequireInstanceRead(platRO); err != nil {
		t.Fatalf("platform:read should satisfy RequireInstanceRead: %v", err)
	}
	if err := access.RequireInstance(platRO); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("platform:read must not satisfy RequireInstance: %v", err)
	}
	nonAdminFull := Principal{Scopes: []string{authscope.ScopePlatform}, UserID: "user", TokenID: "pat", InstanceAdmin: false}
	if err := access.RequireInstance(nonAdminFull); !errors.Is(err, ErrDenied) || errors.Is(err, ErrScopeDenied) {
		t.Fatalf("non-admin must receive ErrDenied, got %v", err)
	}
}

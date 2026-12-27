package authorization

import "testing"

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
	patPrincipal := Principal{UserID: "user", TokenID: "pat", InstanceAdmin: true}
	oauthPrincipal := Principal{UserID: "user", AuthKind: "oauth", OAuthGrantID: "1", InstanceAdmin: true}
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

func TestReadOnlyPrincipalPermitsOnlyReadActions(t *testing.T) {
	p, err := NewPolicy()
	if err != nil {
		t.Fatal(err)
	}
	ro := Principal{ReadOnly: true, UserID: "user", TokenID: "pat", InstanceAdmin: true}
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
	seen := make(map[string]bool, len(caps))
	for _, cap := range caps {
		seen[cap] = true
	}
	for _, action := range readActions {
		if !seen[string(action)] {
			t.Fatalf("missing read capability %s in %v", action, caps)
		}
	}
	for _, action := range writeActions {
		if seen[string(action)] {
			t.Fatalf("write capability %s leaked into %v", action, caps)
		}
	}
}

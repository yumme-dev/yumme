package authscope

import (
	"errors"
	"slices"
	"testing"
)

func TestSatisfiesAndFositeStrategy(t *testing.T) {
	if !Satisfies([]string{ScopeApp}, ScopeAppRead) {
		t.Fatal("parent app must satisfy app:read")
	}
	if !Satisfies([]string{ScopeApp}, ScopeAppSecret) {
		t.Fatal("parent app must satisfy app:secret")
	}
	if Satisfies([]string{ScopeAppRead}, ScopeApp) {
		t.Fatal("child app:read must not satisfy parent app")
	}
	if Satisfies([]string{ScopeAppDeploy}, ScopeAppManage) {
		t.Fatal("app:deploy must not satisfy app:manage")
	}
	if Satisfies([]string{ScopeApp}, ScopePlatformRead) {
		t.Fatal("app must not satisfy platform:read")
	}
	if Satisfies([]string{ScopeApp}, "app:unknown") {
		t.Fatal("unknown scope must not be satisfied")
	}
	if Satisfies([]string{"unknown"}, ScopeAppRead) {
		t.Fatal("unknown granted scope must be ignored")
	}
	if !SatisfiesAll([]string{ScopeWorkspace, ScopeApp}, []string{ScopeWorkspaceRead, ScopeAppDeploy, ScopeAppConfig}) {
		t.Fatal("expected SatisfiesAll to pass")
	}
	if SatisfiesAll([]string{ScopeWorkspace, ScopeAppRead}, []string{ScopeWorkspaceRead, ScopeAppDeploy}) {
		t.Fatal("expected SatisfiesAll to fail when one scope is missing")
	}
	if SatisfiesAll([]string{ScopeWorkspace}, nil) {
		t.Fatal("empty required list must fail closed")
	}
	if FositeScopeStrategy([]string{ScopeApp, ScopeWorkspace}, ScopeOfflineAccess) {
		t.Fatal("offline_access must require exact match")
	}
	if !FositeScopeStrategy([]string{ScopeApp, ScopeOfflineAccess}, ScopeOfflineAccess) {
		t.Fatal("offline_access must match when explicitly present")
	}
	if !FositeScopeStrategy([]string{ScopePlatform}, ScopePlatformWrite) {
		t.Fatal("platform parent must satisfy platform:write in Fosite strategy")
	}
}

func TestCanonicalize(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
		err  bool
	}{
		{name: "empty", in: nil, err: true},
		{name: "unknown", in: []string{"app:bogus"}, err: true},
		{name: "offline only rejected", in: []string{ScopeOfflineAccess}, err: true},
		{name: "fold workspace children", in: []string{ScopeWorkspaceWrite, ScopeWorkspaceRead, ScopeWorkspaceRead}, want: []string{ScopeWorkspace}},
		{name: "drop redundant child under parent", in: []string{ScopeApp, ScopeAppRead, ScopeAppDeploy}, want: []string{ScopeApp}},
		{name: "fold all app children", in: []string{ScopeAppManage, ScopeAppSecret, ScopeAppConfig, ScopeAppDeploy, ScopeAppRead}, want: []string{ScopeApp}},
		{name: "deterministic order", in: []string{ScopePlatformRead, ScopeAppDeploy, ScopeWorkspaceRead}, want: []string{ScopeWorkspaceRead, ScopeAppDeploy, ScopePlatformRead}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Canonicalize(tc.in)
			if tc.err {
				if !errors.Is(err, ErrInvalidScope) {
					t.Fatalf("expected ErrInvalidScope, got %v (res=%v)", err, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCanonicalizeOAuthAndReadOnlySubset(t *testing.T) {
	got, err := CanonicalizeOAuth([]string{ScopeOfflineAccess, ScopeAppRead, ScopeWorkspaceWrite, ScopeWorkspaceRead, ScopeOfflineAccess})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{ScopeWorkspace, ScopeAppRead, ScopeOfflineAccess}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := CanonicalizeOAuth([]string{ScopeOfflineAccess}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("offline_access alone must fail, got %v", err)
	}
	if ro := ReadOnlySubset([]string{ScopeWorkspace, ScopeApp}); !slices.Equal(ro, DefaultReadOnlyScopes()) {
		t.Fatalf("ReadOnlySubset(ws,app) = %v", ro)
	}
	if ro := ReadOnlySubset([]string{ScopePlatform}); !slices.Equal(ro, []string{ScopePlatformRead}) {
		t.Fatalf("ReadOnlySubset(platform) = %v", ro)
	}
	if ro := ReadOnlySubset([]string{ScopeAppDeploy}); !slices.Equal(ro, []string{ScopeAppDeploy}) {
		t.Fatalf("ReadOnlySubset(app:deploy) = %v", ro)
	}
	if !HasPlatformScope([]string{ScopePlatformRead}) || !HasPlatformScope([]string{ScopePlatform}) || HasPlatformScope([]string{ScopeWorkspace, ScopeApp}) {
		t.Fatal("HasPlatformScope mismatch")
	}
	if !slices.Equal(BusinessScopes(want), []string{ScopeWorkspace, ScopeAppRead}) {
		t.Fatalf("BusinessScopes mismatch: %v", BusinessScopes(want))
	}
}

func TestLabelsAndSupportedLists(t *testing.T) {
	if len(AllBusinessScopes()) != 12 {
		t.Fatalf("expected 12 business scopes, got %d", len(AllBusinessScopes()))
	}
	if len(OAuthSupportedScopes()) != 13 {
		t.Fatalf("expected 13 OAuth scopes, got %d", len(OAuthSupportedScopes()))
	}
	for _, s := range OAuthSupportedScopes() {
		if Label(s) == s {
			t.Fatalf("missing Chinese label for %s", s)
		}
	}
	if Label("custom") != "custom" {
		t.Fatalf("unknown scope label should fall back to itself")
	}
}

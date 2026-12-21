package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// resolveProvider drives multi-provider login selection: the explicit query
// parameter wins, otherwise the first enabled provider by name; with none
// enabled the login must refuse instead of guessing.
func TestOIDCLoginResolveProvider(t *testing.T) {
	db := testkit.OpenDatabase(t)
	rootUser := &model.User{Username: "root", PasswordHash: "hash", InstanceAdmin: true}
	if err := db.Create(rootUser).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{29}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := oauth.NewService(db, access, ids, oauth.Config{PublicBaseURL: "https://yumme.example", HMACSecret: bytes.Repeat([]byte{11}, 32), Box: box})
	if err != nil {
		t.Fatal(err)
	}
	h := NewOIDCLogin(service, nil, true, true)
	empty := httptest.NewRequest("POST", "/auth/oidc/start", nil)
	if got := h.resolveProvider(empty, ""); got != "" {
		t.Fatalf("无提供方时应返回空串，得到 %q", got)
	}
	root := authorization.Principal{UserID: rootUser.ID, AuthVersion: 1}
	ctx := context.Background()
	providerIDs := map[string]string{}
	for _, name := range []string{"zeta", "alpha"} {
		view, err := service.CreateOIDCProvider(ctx, root, oauth.OIDCProviderInput{Name: name, DisplayName: name, Issuer: "https://" + name + ".example", ClientID: "yumme", ClientSecret: "s", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		providerIDs[name] = strconv.FormatInt(view.ID, 10)
	}
	if got := h.resolveProvider(empty, ""); got != "alpha" {
		t.Fatalf("缺省应选首个启用提供方 alpha，得到 %q", got)
	}
	named := httptest.NewRequest("POST", "/auth/oidc/start?provider=zeta", nil)
	if got := h.resolveProvider(named, ""); got != "zeta" {
		t.Fatalf("查询参数应优先，得到 %q", got)
	}
	if got := h.resolveProvider(empty, "zeta"); got != "zeta" {
		t.Fatalf("请求体字段应生效，得到 %q", got)
	}
	// Disabled providers never answer the login page selection.
	if _, err := service.UpdateOIDCProvider(ctx, root, providerIDs["alpha"], oauth.OIDCProviderUpdateInput{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if got := h.resolveProvider(empty, ""); got != "zeta" {
		t.Fatalf("停用提供方后应回退 zeta，得到 %q", got)
	}
}

func ptr(value bool) *bool { return &value }

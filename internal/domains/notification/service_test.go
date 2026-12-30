package notification

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// environment wires one isolated real-PostgreSQL schema with the notification
// service and an outbound policy whose resolver/allowlist lets tests reach
// loopback httptest servers and in-process fake SMTP servers.
type environment struct {
	db      *gorm.DB
	service *Service
	// blocked is the same schema wired with the fail-closed default policy.
	blocked *Service
	root    authorization.Principal
	member  authorization.Principal
}

const (
	adminUserID   = "101"
	memberUserID  = "103"
	activeSpaceA  = "201"
	activeSpaceB  = "202"
	archivedSpace = "203"
)

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: adminUserID, Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: memberUserID, Username: "member", PasswordHash: "hash"},
		&model.Workspace{ID: activeSpaceA, Name: "空间A", Slug: "space-a"},
		&model.Workspace{ID: activeSpaceB, Name: "空间B", Slug: "space-b"},
		&model.Workspace{ID: archivedSpace, Name: "归档", Slug: "archived", Status: model.ResourceArchived},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(db, access, box, loopbackPolicy(nil))
	blocked := NewService(db, access, box, nil)
	return environment{
		db: db, service: service, blocked: blocked,
		root:   authorization.Principal{UserID: adminUserID, AuthVersion: 1},
		member: authorization.Principal{UserID: memberUserID, AuthVersion: 1},
	}
}

// loopbackPolicy compiles a netguard.Config whose resolver answers canned
// hostnames with 127.0.0.1 and whose notification/SMTP allowlists unblock the
// loopback range plus plain HTTP so tests can dial httptest and fake SMTP
// servers. Extra host entries extend the hostname allowlist.
func loopbackPolicy(extraHosts []string) *netguard.Policy {
	hosts := []string{"127.0.0.1", "localhost", ".internal.test", "smtp.internal.test"}
	hosts = append(hosts, extraHosts...)
	return netguard.NewPolicy(&netguard.Config{
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeNotification: {
				PrivateHosts: hosts,
				PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
				AllowHTTP:    true,
			},
			netguard.PurposeSMTP: {
				PrivateHosts: hosts,
				PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
			},
		},
		Resolver: loopbackResolver{},
	})
}

// loopbackResolver answers every hostname with 127.0.0.1 so tests exercise
// the resolver-validated path of the guard instead of literal IPs.
type loopbackResolver struct{}

func (loopbackResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
}

// decryptedChannelConfig loads one channel row with its decryption context
// and returns the typed config for the given channel type; tests use it to
// assert exactly what was persisted.
func decryptedChannelConfig[T any](t *testing.T, env environment, id int64) T {
	t.Helper()
	var record channelRecord
	if err := env.service.db.First(&record, "id = ?", id).Error; err != nil {
		t.Fatalf("load channel %d: %v", id, err)
	}
	plain, err := env.service.box.DecryptField(record.EncryptedConfig, record.EncryptionIdentity("encrypted_config"))
	if err != nil {
		t.Fatalf("decrypt channel %d: %v", id, err)
	}
	cfg, err := decodeConfig[T](string(plain))
	if err != nil {
		t.Fatalf("decode channel %d config: %v", id, err)
	}
	return cfg
}

func mustChannelCreate(t *testing.T, env environment, input CreateChannelInput) ChannelView {
	t.Helper()
	view, err := env.service.CreateChannel(context.Background(), env.root, input)
	if err != nil {
		t.Fatalf("CreateChannel(%s): %v", input.Name, err)
	}
	return view
}

func webhookChannelConfig(t *testing.T, serverURL, secret string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"url": serverURL, "secret": secret})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestChannelLifecycle covers create/get/list/update/delete with masked
// summaries, revision conflicts and unique-name conflicts.
func TestChannelLifecycle(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	config := webhookChannelConfig(t, "https://hooks.example.com/aaa/bbb?token=hidden", "whsec-1")
	created, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "主线告警", ChannelType: TypeWebhook, Enabled: true,
		ScopeMode: ScopeAll, Events: []string{EventDeployFailed, EventDeploySucceeded},
		ConfigJSON: config,
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if created.ID == 0 || created.Revision != 1 {
		t.Fatalf("created view = %+v", created)
	}
	// The summary must never echo the URL query string that hides the token.
	if strings.Contains(created.ConfigSummary, "token=hidden") || strings.Contains(created.ConfigSummary, "whsec-1") {
		t.Fatalf("config summary leaks secrets: %s", created.ConfigSummary)
	}
	if !strings.Contains(created.ConfigSummary, "hooks.example.com") {
		t.Fatalf("config summary lost host hint: %s", created.ConfigSummary)
	}
	if len(created.Events) != 2 || created.WorkspaceIDs == nil {
		t.Fatalf("created view events/workspace ids = %+v", created)
	}

	// Duplicate name conflicts at the unique key.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "主线告警", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("duplicate name must conflict")
	}

	got, err := env.service.GetChannel(ctx, env.root, fmt.Sprintf("%d", created.ID))
	if err != nil {
		t.Fatalf("GetChannel: %v", err)
	}
	if got.ID != created.ID || got.ConfigSummary == "" || strings.Contains(got.ConfigSummary, "whsec-1") {
		t.Fatalf("GetChannel view = %+v", got)
	}

	list, err := env.service.ListChannels(ctx, env.root)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListChannels: %v %+v", err, list)
	}

	// Unknown event names and empty event lists are rejected on create.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "坏事件", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events: []string{"NOT_A_EVENT"}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("unknown event must be rejected")
	}
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "空事件", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events: []string{}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("empty event list must be rejected")
	}

	// Stale revision conflicts; a good revision updates and bumps.
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "主线告警", Enabled: false, ScopeMode: ScopeAll,
		Events: []string{EventBuildFailed}, ExpectedRevision: 99,
	}); err == nil {
		t.Fatal("stale revision must conflict")
	}
	updated, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "主线告警2", Enabled: false, ScopeMode: ScopeAll,
		Events: []string{EventBuildFailed}, ConfigJSON: "", ExpectedRevision: 1,
	})
	if err != nil {
		t.Fatalf("UpdateChannel: %v", err)
	}
	if updated.Revision != 2 || updated.Enabled || updated.Name != "主线告警2" {
		t.Fatalf("updated view = %+v", updated)
	}

	if err := env.service.DeleteChannel(ctx, env.root, fmt.Sprintf("%d", created.ID)); err != nil {
		t.Fatalf("DeleteChannel: %v", err)
	}
	if _, err := env.service.GetChannel(ctx, env.root, fmt.Sprintf("%d", created.ID)); err == nil {
		t.Fatal("deleted channel must be gone")
	}
	// Deleting again reports NOT_FOUND (the caller decides idempotence).
	if err := env.service.DeleteChannel(ctx, env.root, fmt.Sprintf("%d", created.ID)); err == nil {
		t.Fatal("second delete must report missing")
	}
}

// TestChannelAuthorization enforces the global-admin boundary: reads need
// instance read, writes need instance write.
func TestChannelAuthorization(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	config := webhookChannelConfig(t, "https://hooks.example.com/h", "")

	if _, err := env.service.ListChannels(ctx, env.member); err == nil {
		t.Fatal("member must not list channels")
	}
	if _, err := env.service.GetChannel(ctx, env.member, "1"); err == nil {
		t.Fatal("member must not get channels")
	}
	if _, err := env.service.CreateChannel(ctx, env.member, CreateChannelInput{
		Name: "越权", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("member must not create channels")
	}
	if err := env.service.DeleteChannel(ctx, env.member, "1"); err == nil {
		t.Fatal("member must not delete channels")
	}
	if _, err := env.service.TestChannel(ctx, env.member, "", TypeWebhook, config, 0); err == nil {
		t.Fatal("member must not test channels")
	}
	if _, err := env.service.ListDeliveries(ctx, env.member, "", 20, ""); err == nil {
		t.Fatal("member must not list deliveries")
	}
}

// TestScopeValidation covers the explicit scope-mode rules.
func TestScopeValidation(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	config := webhookChannelConfig(t, "https://hooks.example.com/h", "")

	// ALL_WORKSPACES must not carry a workspace list.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "all-with-list", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, WorkspaceIDs: []string{activeSpaceA}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("ALL_WORKSPACES with workspace list must be rejected")
	}
	// SELECTED_WORKSPACES validates every referenced workspace and its
	// status under a row lock inside the transaction.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "missing-ws", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events: []string{EventDeployFailed}, WorkspaceIDs: []string{"999"}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("missing workspace must be rejected")
	}
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "archived-ws", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events: []string{EventDeployFailed}, WorkspaceIDs: []string{archivedSpace}, ConfigJSON: config,
	}); err == nil {
		t.Fatal("archived workspace must be rejected")
	}
	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "selected-ok", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events: []string{EventDeployFailed}, WorkspaceIDs: []string{activeSpaceB, activeSpaceA, activeSpaceB},
		ConfigJSON: config,
	})
	// Duplicates removed, numerically sorted.
	if len(created.WorkspaceIDs) != 2 || created.WorkspaceIDs[0] != activeSpaceA || created.WorkspaceIDs[1] != activeSpaceB {
		t.Fatalf("workspace ids = %v", created.WorkspaceIDs)
	}
	// A duplicate channel name hits the unique key even across types.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name: "selected-ok", ChannelType: TypeSlack, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, "https://hooks.example.com/s", ""),
	}); err == nil {
		t.Fatal("duplicate name across types must conflict")
	}

	// Updates re-run the same lock check for the new list.
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "selected-ok", Enabled: true, ScopeMode: ScopeSelected,
		Events: []string{EventDeployFailed}, WorkspaceIDs: []string{archivedSpace},
		ExpectedRevision: created.Revision,
	}); err == nil {
		t.Fatal("update to archived workspace must be rejected")
	}
}

// TestDestinationChangeCredentialRule enforces that a changed destination
// never silently inherits stored credentials, while an unchanged destination
// may keep them by omitting config.
func TestDestinationChangeCredentialRule(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "签名钩子", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, "https://hooks.example.com/one", "whsec-old"),
	})

	// Destination unchanged: omitting the secret entirely keeps the config.
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: "",
		ExpectedRevision: created.Revision,
	}); err != nil {
		t.Fatalf("config-keeping update must pass: %v", err)
	}

	// Same destination with an explicit config but no secret key: accepted,
	// credentials not inherited across a changed destination because the
	// destination did not change.
	sameURL := webhookChannelConfig(t, "https://hooks.example.com/one", "")
	revision := created.Revision + 1
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: sameURL,
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("same-destination update without secret must pass: %v", err)
	}

	// Changed destination without any secret key: rejected.
	changedURL := webhookChannelConfig(t, "https://hooks.example.com/two", "")
	revision++
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: changedURL,
		ExpectedRevision: revision,
	}); err == nil {
		t.Fatal("changed destination without fresh secret must be rejected")
	}

	// Changed destination with an explicit new secret: accepted.
	changedWithSecret := webhookChannelConfig(t, "https://hooks.example.com/two", "whsec-new")
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: changedWithSecret,
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("changed destination with fresh secret must pass: %v", err)
	}

	// The stored config now carries the new secret only: a test send must
	// sign with whsec-new (asserted by the receiver in the sender tests).
	stored := decryptedChannelConfig[webhookConfig](t, env, created.ID)
	if stored.Secret != "whsec-new" || !strings.Contains(stored.URL, "/two") {
		t.Fatalf("stored config after destination change = %+v", stored)
	}
}

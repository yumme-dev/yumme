package notification

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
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

// TestConfigSummaryNeverLeaksWebhookPathTokens proves Slack, Discord and
// Feishu webhook URLs (which embed secret tokens inside the path) never
// leak any path bytes through ConfigSummary; the path is represented by the
// fixed "/***" placeholder only.
func TestConfigSummaryNeverLeaksWebhookPathTokens(t *testing.T) {
	cases := []struct {
		name        string
		channelType string
		config      string
		secret      string
	}{
		{"slack", TypeSlack, `{"url":"https://hooks.slack.com/services/T00000000/B00000000/SECRETxKecREt"}`, "SECRETxKecREt"},
		{"discord", TypeDiscord, `{"url":"https://discord.com/api/webhooks/1234567890/SECRETabcdEFgh"}`, "SECRETabcdEFgh"},
		{"feishu", TypeFeishu, `{"url":"https://open.feishu.cn/open-apis/bot/v2/hook/SECRETtokEN-123"}`, "SECRETtokEN-123"},
		{"webhook", TypeWebhook, `{"url":"https://hooks.example.com/services/aaa/PATHsecretToken","secret":"s1"}`, "PATHsecretToken"},
	}
	for _, tc := range cases {
		summary := configSummary(tc.channelType, tc.config)
		if strings.Contains(summary, tc.secret) {
			t.Fatalf("%s summary leaks the path token: %s", tc.name, summary)
		}
		if !strings.Contains(summary, "://") {
			t.Fatalf("%s summary lost the scheme/host hint: %s", tc.name, summary)
		}
	}
	// The path is only ever indicated by the placeholder, never by any of
	// its bytes.
	summary := configSummary(TypeSlack, `{"url":"https://hooks.slack.com/services/T000/B111/tok"}`)
	if !strings.Contains(summary, "/***") || strings.Contains(summary, "services") {
		t.Fatalf("slack summary = %s", summary)
	}
	// Query strings stay masked too.
	withQuery := configSummary(TypeWebhook, `{"url":"https://hooks.example.com/hook?token=q"}`)
	if strings.Contains(withQuery, "token=q") {
		t.Fatalf("webhook summary leaks the query string: %s", withQuery)
	}
}

// TestDraftTestChannelDeniedBeforeSend pins the auth-first ordering of
// TestChannel: a non-admin draft test returns authorization.ErrDenied and a
// non-admin saved-channel test behaves the same — and neither ever triggers
// an outbound request.
func TestDraftTestChannelDeniedBeforeSend(t *testing.T) {
	env := setup(t)
	server, captured := startCaptureServer(t, http.StatusOK)
	config := webhookChannelConfig(t, server.URL, "")
	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "越权测试渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeploySucceeded},
		ConfigJSON: config,
	})

	draftResult, err := env.service.TestChannel(context.Background(), env.member, "", TypeWebhook, config, 0)
	if err == nil || !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("member draft TestChannel = %+v, %v", draftResult, err)
	}
	savedResult, err := env.service.TestChannel(context.Background(), env.member, fmt.Sprintf("%d", created.ID), "", "", 0)
	if err == nil || !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("member saved TestChannel = %+v, %v", savedResult, err)
	}
	if hits := captured.hits(); hits != 0 {
		t.Fatalf("denied test sends triggered %d outbound requests, want 0", hits)
	}

	// The admin path still performs a real send and records the audit fact.
	result, err := env.service.TestChannel(context.Background(), env.root, fmt.Sprintf("%d", created.ID), "", "", 0)
	if err != nil || !result.OK {
		t.Fatalf("admin saved TestChannel: %v %+v", err, result)
	}
	if captured.hits() != 1 {
		t.Fatalf("admin send hits = %d, want 1", captured.hits())
	}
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
	if !strings.Contains(created.ConfigSummary, "/***") || strings.Contains(created.ConfigSummary, "aaa/bbb") {
		t.Fatalf("config summary leaked the path: %s", created.ConfigSummary)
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

	// Renaming into an existing channel name maps the unique-key violation
	// to ErrConflict instead of a raw database error.
	bystander := mustChannelCreate(t, env, CreateChannelInput{
		Name: "旁路渠道", ChannelType: TypeSlack, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: `{"url":"https://hooks.example.com/bystander"}`,
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", bystander.ID), UpdateChannelInput{
		Name: "主线告警2", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ExpectedRevision: bystander.Revision,
	}); err == nil || !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("rename into an existing name must conflict: %v", err)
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

// TestDestinationChangeCredentialRule enforces the destination-change
// credential rule: a stored credential must never be silently dropped (or
// reused) when the destination changes, while secretless channels may
// change destination without fabricating a secret.
func TestDestinationChangeCredentialRule(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "签名钩子", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, "https://hooks.example.com/one", "whsec-old"),
	})

	// Config-keeping update passes: no config replacement, no rule.
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: "",
		ExpectedRevision: created.Revision,
	}); err != nil {
		t.Fatalf("config-keeping update must pass: %v", err)
	}

	// Changed destination without a fresh secret: rejected while the stored
	// config still carries whsec-old (a signed destination can never move
	// without its signing secret).
	revision := created.Revision + 1
	changedURL := webhookChannelConfig(t, "https://hooks.example.com/two", "")
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: changedURL,
		ExpectedRevision: revision,
	}); err == nil {
		t.Fatal("changed destination without fresh secret must be rejected")
	}

	// Changed destination with an explicit fresh secret: accepted.
	changedWithSecret := webhookChannelConfig(t, "https://hooks.example.com/two", "whsec-new")
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: changedWithSecret,
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("changed destination with fresh secret must pass: %v", err)
	}
	stored := decryptedChannelConfig[webhookConfig](t, env, created.ID)
	if stored.Secret != "whsec-new" || !strings.Contains(stored.URL, "/two") {
		t.Fatalf("stored config after destination change = %+v", stored)
	}

	// Dropping the secret while keeping the destination is fine.
	revision++
	sameURLNoSecret := webhookChannelConfig(t, "https://hooks.example.com/two", "")
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventDeployFailed}, ConfigJSON: sameURLNoSecret,
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("same-destination secret drop must pass: %v", err)
	}

	if fresh := decryptedChannelConfig[webhookConfig](t, env, created.ID); fresh.Secret != "whsec-new" {
		t.Fatal("stored secret was lost")
	}

	// A secretless channel from the start behaves the same way.
	plain := mustChannelCreate(t, env, CreateChannelInput{
		Name: "无签名钩子", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, "https://hooks.example.com/alpha", ""),
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", plain.ID), UpdateChannelInput{
		Name: "无签名钩子", Enabled: true, ScopeMode: ScopeAll,
		Events:           []string{EventDeployFailed},
		ConfigJSON:       webhookChannelConfig(t, "https://hooks.example.com/beta", ""),
		ExpectedRevision: plain.Revision,
	}); err != nil {
		t.Fatalf("secretless channel destination change must pass: %v", err)
	}
}

// TestChannelStaticSSRFValidation verifies that CreateChannel and UpdateChannel
// reject loopback, localhost, link-local, RFC1918, unspecified, and non-HTTP(S)
// URLs before writing to the database under the default fail-closed policy,
// without performing any external DNS lookups.
func TestChannelStaticSSRFValidation(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	blockedURLs := []string{
		"http://127.0.0.1:18080/hook",
		"http://localhost/hook",
		"http://sub.localhost/hook",
		"http://[::1]/hook",
		"https://[::ffff:127.0.0.1]/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1/hook",
		"http://0.0.0.0/hook",
		"ftp://hooks.example.com/hook",
		"http://hooks.example.com/hook",
	}

	var beforeCount int64
	if err := env.db.Model(&channelRecord{}).Count(&beforeCount).Error; err != nil {
		t.Fatal(err)
	}

	for i, badURL := range blockedURLs {
		cfg := webhookChannelConfig(t, badURL, "")
		if _, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
			Name:        fmt.Sprintf("ssrf-create-%d", i),
			ChannelType: TypeWebhook,
			Enabled:     true,
			ScopeMode:   ScopeAll,
			Events:      []string{EventDeployFailed},
			ConfigJSON:  cfg,
		}); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("CreateChannel(%s) = %v, want ErrInvalid", badURL, err)
		}
	}

	var afterCreateCount int64
	if err := env.db.Model(&channelRecord{}).Count(&afterCreateCount).Error; err != nil {
		t.Fatal(err)
	}
	if afterCreateCount != beforeCount {
		t.Fatalf("rejected CreateChannel calls wrote rows: before=%d after=%d", beforeCount, afterCreateCount)
	}

	// Valid public HTTPS URL succeeds without DNS resolution.
	validURL := "https://hooks.example.com/valid-hook"
	created, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
		Name:        "valid-public",
		ChannelType: TypeWebhook,
		Enabled:     true,
		ScopeMode:   ScopeAll,
		Events:      []string{EventDeployFailed},
		ConfigJSON:  webhookChannelConfig(t, validURL, ""),
	})
	if err != nil {
		t.Fatalf("CreateChannel(public https) failed: %v", err)
	}

	// Updating to any blocked URL must fail and leave revision/config untouched.
	for _, badURL := range blockedURLs {
		if _, err := env.blocked.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
			Name:             created.Name,
			Enabled:          true,
			ScopeMode:        ScopeAll,
			Events:           []string{EventDeployFailed},
			ConfigJSON:       webhookChannelConfig(t, badURL, ""),
			ExpectedRevision: created.Revision,
		}); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("UpdateChannel(%s) = %v, want ErrInvalid", badURL, err)
		}
	}

	stored := decryptedChannelConfig[webhookConfig](t, env, created.ID)
	if stored.URL != validURL {
		t.Fatalf("rejected UpdateChannel mutated stored URL: got %q want %q", stored.URL, validURL)
	}
	got, err := env.blocked.GetChannel(ctx, env.root, fmt.Sprintf("%d", created.ID))
	if err != nil || got.Revision != created.Revision {
		t.Fatalf("rejected UpdateChannel changed revision: got %+v err=%v", got, err)
	}

	// Under an explicit private-network + HTTP allowlist, loopback HTTP is accepted.
	if _, err := env.service.CreateChannel(ctx, env.root, CreateChannelInput{
		Name:        "allowlisted-loopback",
		ChannelType: TypeWebhook,
		Enabled:     true,
		ScopeMode:   ScopeAll,
		Events:      []string{EventDeployFailed},
		ConfigJSON:  webhookChannelConfig(t, "http://127.0.0.1:18080/hook", ""),
	}); err != nil {
		t.Fatalf("CreateChannel with allowlisted loopback failed: %v", err)
	}

	// Raw leading/trailing CR/LF and duplicate/case-colliding keys must be rejected without writing.
	badConfigs := []struct {
		channelType string
		rawJSON     string
	}{
		{TypeWebhook, `{"url":"https://hooks.example.com/ok\n"}`},
		{TypeWebhook, `{"url":"\rhttps://hooks.example.com/ok"}`},
		{TypeFeishu, `{"url":"https://hooks.example.com/ok\r\n"}`},
		{TypeSlack, `{"url":"https://hooks.example.com/ok","URL":"https://127.0.0.1/bad"}`},
		{TypeDiscord, `{"URL":"https://hooks.example.com/ok"}`},
		{TypeWebhook, `{"url":"https://hooks.example.com/a","url":"https://hooks.example.com/b"}`},
		{TypeTelegram, `{"api_base":"https://api.telegram.org\n","chat_id":"1","token":"t"}`},
		{TypeTelegram, `{"api_base":"https://127.0.0.1/tg","chat_id":"1","token":"t"}`},
	}
	var countBeforeBad int64
	if err := env.db.Model(&channelRecord{}).Count(&countBeforeBad).Error; err != nil {
		t.Fatal(err)
	}
	for i, tc := range badConfigs {
		if _, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
			Name:        fmt.Sprintf("bad-canon-%d", i),
			ChannelType: tc.channelType,
			Enabled:     true,
			ScopeMode:   ScopeAll,
			Events:      []string{EventDeployFailed},
			ConfigJSON:  tc.rawJSON,
		}); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("CreateChannel(%s, %s) = %v, want ErrInvalid", tc.channelType, tc.rawJSON, err)
		}
	}
	var countAfterBad int64
	if err := env.db.Model(&channelRecord{}).Count(&countAfterBad).Error; err != nil {
		t.Fatal(err)
	}
	if countAfterBad != countBeforeBad {
		t.Fatalf("rejected canonicalization cases wrote rows: before=%d after=%d", countBeforeBad, countAfterBad)
	}

	// Trimmed valid URL persists the exact normalized value (never raw untrimmed whitespace).
	trimmed, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
		Name:        "trimmed-valid",
		ChannelType: TypeWebhook,
		Enabled:     true,
		ScopeMode:   ScopeAll,
		Events:      []string{EventDeployFailed},
		ConfigJSON:  `{"url":"  https://hooks.example.com/clean  "}`,
	})
	if err != nil {
		t.Fatalf("CreateChannel(trimmed valid) failed: %v", err)
	}
	storedTrimmed := decryptedChannelConfig[webhookConfig](t, env, trimmed.ID)
	if storedTrimmed.URL != "https://hooks.example.com/clean" {
		t.Fatalf("persisted URL was not normalized: got %q", storedTrimmed.URL)
	}

	// Strict EOF and per-channel JSON key allowlist (reject trailing syntax and Unicode folding aliases such as U+017F).
	baseConfigs := map[string]string{
		TypeWebhook:  `{"url":"https://hooks.example.com/base"}`,
		TypeFeishu:   `{"url":"https://hooks.example.com/base"}`,
		TypeSlack:    `{"url":"https://hooks.example.com/base"}`,
		TypeTelegram: `{"chat_id":"1","token":"t"}`,
		TypeEmail:    `{"host":"smtp.example.com","port":465,"start_tls":false,"from":"a@example.com","to":["b@example.com"]}`,
	}
	baseChannels := make(map[string]ChannelView, len(baseConfigs))
	for chType, cfg := range baseConfigs {
		ch, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
			Name:        "strict-base-" + strings.ToLower(chType),
			ChannelType: chType,
			Enabled:     true,
			ScopeMode:   ScopeAll,
			Events:      []string{EventDeployFailed},
			ConfigJSON:  cfg,
		})
		if err != nil {
			t.Fatalf("seed base channel %s: %v", chType, err)
		}
		baseChannels[chType] = ch
	}
	strictBad := []struct {
		channelType string
		rawJSON     string
	}{
		{TypeWebhook, `{"url":"https://hooks.example.com/ok"}}`},
		{TypeWebhook, `{"url":"https://hooks.example.com/ok"}]`},
		{TypeWebhook, `{"url":"https://hooks.example.com/ok","ſecret":"alias"}`},
		{TypeFeishu, `{"url":"https://hooks.example.com/ok","ſecret":"alias"}`},
		{TypeSlack, `{"url":"https://hooks.example.com/ok","secret":"extra"}`},
		{TypeEmail, `{"host":"smtp.example.com","port":465,"start_tls":false,"from":"a@example.com","to":["b@example.com"]}}`},
		{TypeTelegram, `{"chat_id":"1","token":"t","extra":1}`},
	}
	if err := env.db.Model(&channelRecord{}).Count(&countBeforeBad).Error; err != nil {
		t.Fatal(err)
	}
	for i, tc := range strictBad {
		base := baseChannels[tc.channelType]
		baseID := fmt.Sprintf("%d", base.ID)
		if _, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
			Name:        fmt.Sprintf("strict-bad-%d", i),
			ChannelType: tc.channelType,
			Enabled:     true,
			ScopeMode:   ScopeAll,
			Events:      []string{EventDeployFailed},
			ConfigJSON:  tc.rawJSON,
		}); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("CreateChannel(%s, %s) = %v, want ErrInvalid", tc.channelType, tc.rawJSON, err)
		}
		if _, err := env.blocked.UpdateChannel(ctx, env.root, baseID, UpdateChannelInput{
			Name:             base.Name,
			Enabled:          base.Enabled,
			ScopeMode:        base.ScopeMode,
			Events:           base.Events,
			ConfigJSON:       tc.rawJSON,
			ExpectedRevision: base.Revision,
		}); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("UpdateChannel replace(%s, %s) = %v, want ErrInvalid", tc.channelType, tc.rawJSON, err)
		}
		if _, err := env.blocked.TestChannel(ctx, env.root, "", tc.channelType, tc.rawJSON, 0); err == nil || !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("TestChannel draft(%s, %s) = %v, want ErrInvalid", tc.channelType, tc.rawJSON, err)
		}
	}
	if err := env.db.Model(&channelRecord{}).Count(&countAfterBad).Error; err != nil {
		t.Fatal(err)
	}
	if countAfterBad != countBeforeBad {
		t.Fatalf("strict JSON rejections wrote rows: before=%d after=%d", countBeforeBad, countAfterBad)
	}
	for chType, base := range baseChannels {
		afterRev, err := env.blocked.GetChannel(ctx, env.root, fmt.Sprintf("%d", base.ID))
		if err != nil || afterRev.Revision != base.Revision {
			t.Fatalf("rejected UpdateChannel(%s) changed revision: before=%d after=%d err=%v", chType, base.Revision, afterRev.Revision, err)
		}
	}

	// Trailing whitespace, valid UTF-8 values, and SMTP recipient arrays stay accepted.
	if _, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
		Name:        "utf8-valid-email",
		ChannelType: TypeEmail,
		Enabled:     true,
		ScopeMode:   ScopeAll,
		Events:      []string{EventDeployFailed},
		ConfigJSON:  `{"host":"smtp.example.com","port":465,"start_tls":false,"from":"ops@example.com","to":["a@example.com","b@example.com"]}   ` + "\n",
	}); err != nil {
		t.Fatalf("valid SMTP config with trailing whitespace rejected: %v", err)
	}
	if _, err := env.blocked.CreateChannel(ctx, env.root, CreateChannelInput{
		Name:        "utf8-webhook-secret",
		ChannelType: TypeWebhook,
		Enabled:     true,
		ScopeMode:   ScopeAll,
		Events:      []string{EventDeployFailed},
		ConfigJSON:  `{"url":"https://hooks.example.com/utf8","secret":"中文密钥-ok"}`,
	}); err != nil {
		t.Fatalf("valid webhook with UTF-8 secret rejected: %v", err)
	}
}

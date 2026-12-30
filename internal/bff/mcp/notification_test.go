package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"net/http/httptest"
)

// fakeNotifications mirrors the notification domain contract for MCP tool
// tests: reads return masked views, writes record the inputs, and every
// operation enforces the global-admin boundary like access.RequireInstance.
type fakeNotifications struct {
	channels      []notification.ChannelView
	deliveries    notification.DeliveryPage
	deleted       []string
	testedChannel string
	testedDraft   string
	lastCreate    notification.CreateChannelInput
	lastUpdate    struct {
		id    string
		input notification.UpdateChannelInput
	}
}

func (f *fakeNotifications) admin(p authorization.Principal) error {
	if !p.InstanceAdmin {
		return authorization.ErrDenied
	}
	return nil
}

func (f *fakeNotifications) ListChannels(_ context.Context, p authorization.Principal) ([]notification.ChannelView, error) {
	if err := f.admin(p); err != nil {
		return nil, err
	}
	return f.channels, nil
}

func (f *fakeNotifications) GetChannel(_ context.Context, p authorization.Principal, channelID string) (notification.ChannelView, error) {
	if err := f.admin(p); err != nil {
		return notification.ChannelView{}, err
	}
	for _, channel := range f.channels {
		if channel.ID == 12 && channelID == "12" {
			return channel, nil
		}
	}
	return notification.ChannelView{}, authorization.ErrNotFound
}

func (f *fakeNotifications) CreateChannel(_ context.Context, p authorization.Principal, input notification.CreateChannelInput) (notification.ChannelView, error) {
	if err := f.admin(p); err != nil {
		return notification.ChannelView{}, err
	}
	f.lastCreate = input
	created := notification.ChannelView{ID: 12, Name: input.Name, ChannelType: input.ChannelType, Enabled: input.Enabled,
		ScopeMode: input.ScopeMode, Events: input.Events, WorkspaceIDs: input.WorkspaceIDs,
		ConfigSummary: "webhook hooks.example.com（已配置签名密钥）", Revision: 1, CreatedAt: time.Unix(1700000000, 0), UpdatedAt: time.Unix(1700000000, 0)}
	f.channels = append(f.channels, created)
	return created, nil
}

func (f *fakeNotifications) UpdateChannel(_ context.Context, p authorization.Principal, channelID string, input notification.UpdateChannelInput) (notification.ChannelView, error) {
	if err := f.admin(p); err != nil {
		return notification.ChannelView{}, err
	}
	if channelID != "12" {
		return notification.ChannelView{}, authorization.ErrNotFound
	}
	f.lastUpdate.id, f.lastUpdate.input = channelID, input
	return notification.ChannelView{ID: 12, Name: input.Name, ChannelType: "WEBHOOK", Enabled: input.Enabled,
		ScopeMode: input.ScopeMode, Events: input.Events, WorkspaceIDs: input.WorkspaceIDs,
		ConfigSummary: "webhook hooks.example.com", Revision: input.ExpectedRevision + 1, UpdatedAt: time.Unix(1700000001, 0)}, nil
}

func (f *fakeNotifications) DeleteChannel(_ context.Context, p authorization.Principal, channelID string) error {
	if err := f.admin(p); err != nil {
		return err
	}
	f.deleted = append(f.deleted, channelID)
	return nil
}

func (f *fakeNotifications) TestChannel(_ context.Context, p authorization.Principal, channelID, channelType, configJSON string, _ int64) (notification.TestResult, error) {
	if err := f.admin(p); err != nil {
		return notification.TestResult{}, err
	}
	if channelID != "" {
		f.testedChannel = channelID
	} else {
		f.testedDraft = channelType + ":" + configJSON
	}
	return notification.TestResult{OK: true, Message: "测试消息已发送", TestedAt: time.Unix(1700000002, 0)}, nil
}

func (f *fakeNotifications) ListDeliveries(_ context.Context, p authorization.Principal, _ string, _ int, _ string) (notification.DeliveryPage, error) {
	if err := f.admin(p); err != nil {
		return notification.DeliveryPage{}, err
	}
	f.deliveries = notification.DeliveryPage{Items: []notification.DeliveryView{{
		ID: 7, ChannelID: 12, EventType: notification.EventDeployFailed,
		WorkspaceID: "201", State: notification.StateFailed, AttemptCount: 3,
		LastError: "目标返回 HTTP 500", CreatedAt: time.Unix(1700000003, 0),
	}}, NextCursor: ""}
	return f.deliveries, nil
}

// notificationFixture wires one MCP HTTP handler with the notification fake
// (or nil) and returns connected admin/member sessions.
func notificationFixture(t *testing.T, notifications Notifications) (*httptest.Server, *sdk.ClientSession, *sdk.ClientSession) {
	t.Helper()
	patAuth := func(_ context.Context, token, resource string) (authorization.Principal, error) {
		if resource != "https://public.example"+ResourcePath {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		switch token {
		case "ym_pat_admin":
			return authorization.Principal{UserID: "501", InstanceAdmin: true, TokenID: "701", Audience: resource, Scopes: authscope.AllBusinessScopes()}, nil
		case "ym_pat_member":
			return authorization.Principal{UserID: "502", TokenID: "702", Audience: resource, Scopes: authscope.AllBusinessScopes()}, nil
		default:
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: patAuth}, Services{Notifications: notifications})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts, connectClient(t, ts.URL+ResourcePath, "ym_pat_admin"), connectClient(t, ts.URL+ResourcePath, "ym_pat_member")
}

func TestMCPNotificationToolRegistration(t *testing.T) {
	fake := &fakeNotifications{}
	_, admin, _ := notificationFixture(t, fake)
	list, err := admin.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range list.Tools {
		seen[tool.Name] = true
	}
	for _, name := range []string{
		"notification_channel_list", "notification_channel_get", "notification_channel_create",
		"notification_channel_update", "notification_channel_delete", "notification_channel_test",
		"notification_delivery_list",
	} {
		if !seen[name] {
			t.Fatalf("缺少工具 %s", name)
		}
	}
}

// TestMCPNotificationToolsOmittedWithoutService pins the nil-service guard:
// an unwired Notifications service must not register any notification tool.
func TestMCPNotificationToolsOmittedWithoutService(t *testing.T) {
	_, admin, _ := notificationFixture(t, nil)
	list, err := admin.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if strings.HasPrefix(tool.Name, "notification_") {
			t.Fatalf("nil service still registered %s", tool.Name)
		}
	}
}

func TestMCPNotificationHappyPaths(t *testing.T) {
	fake := &fakeNotifications{}
	_, admin, member := notificationFixture(t, fake)

	// Non-admin denial before any mutation: the fake enforces the same
	// global-admin boundary as the real domain service.
	if denied := call(t, member, "notification_channel_list", map[string]any{}); !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("member notification_channel_list must be denied: %s", contentJSON(t, denied))
	}
	if denied := call(t, member, "notification_channel_create", map[string]any{
		"name": "x", "channelType": "WEBHOOK", "enabled": true, "scopeMode": "ALL_WORKSPACES",
		"events": []string{"DEPLOY_FAILED"}, "configJson": "{}",
	}); !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("member notification_channel_create must be denied: %s", contentJSON(t, denied))
	}
	if denied := call(t, member, "notification_channel_test", map[string]any{"channelId": "12"}); !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("member notification_channel_test must be denied: %s", contentJSON(t, denied))
	}
	if denied := call(t, member, "notification_delivery_list", map[string]any{}); !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("member notification_delivery_list must be denied: %s", contentJSON(t, denied))
	}

	// Create happy path: the config JSON travels but never returns.
	created := call(t, admin, "notification_channel_create", map[string]any{
		"name": "主线告警", "channelType": "WEBHOOK", "enabled": true,
		"scopeMode": "ALL_WORKSPACES", "events": []string{"DEPLOY_FAILED", "DEPLOY_SUCCEEDED"},
		"configJson": `{"url":"https://hooks.example.com/hook","secret":"whsec-1"}`,
	})
	if created.IsError || !strings.Contains(contentJSON(t, created), "hooks.example.com") {
		t.Fatalf("notification_channel_create failed: %s", contentJSON(t, created))
	}
	if body := contentJSON(t, created); strings.Contains(body, "whsec-1") {
		t.Fatalf("create response leaked the secret: %s", body)
	}
	if fake.lastCreate.ChannelType != "WEBHOOK" || fake.lastCreate.ConfigJSON == "" {
		t.Fatalf("create input lost: %+v", fake.lastCreate)
	}

	// Get + list.
	if got := call(t, admin, "notification_channel_get", map[string]any{"channelId": "12"}); got.IsError || !strings.Contains(contentJSON(t, got), "主线告警") {
		t.Fatalf("notification_channel_get failed: %s", contentJSON(t, got))
	}
	if listed := call(t, admin, "notification_channel_list", map[string]any{}); listed.IsError || !strings.Contains(contentJSON(t, listed), "主线告警") {
		t.Fatalf("notification_channel_list failed: %s", contentJSON(t, listed))
	}
	if missing := call(t, admin, "notification_channel_get", map[string]any{"channelId": "55"}); !missing.IsError || !strings.Contains(contentJSON(t, missing), "NOT_FOUND") {
		t.Fatalf("unknown channel get must be NOT_FOUND: %s", contentJSON(t, missing))
	}

	// Update happy path with the optimistic revision.
	updated := call(t, admin, "notification_channel_update", map[string]any{
		"channelId": "12", "name": "主线告警2", "enabled": false,
		"scopeMode": "SELECTED_WORKSPACES", "events": []string{"BUILD_FAILED"},
		"workspaceIds": []string{"201", "201"}, "expectedRevision": int64(1),
	})
	if updated.IsError || !strings.Contains(contentJSON(t, updated), "主线告警2") {
		t.Fatalf("notification_channel_update failed: %s", contentJSON(t, updated))
	}
	if fake.lastUpdate.input.ExpectedRevision != 1 || strings.Join(fake.lastUpdate.input.WorkspaceIDs, ",") != "201,201" {
		t.Fatalf("update input lost: %+v", fake.lastUpdate)
	}

	// Draft and saved test sends round-trip the masked result.
	tested := call(t, admin, "notification_channel_test", map[string]any{"channelId": "12", "expectedRevision": int64(2)})
	if tested.IsError || !strings.Contains(contentJSON(t, tested), `"OK":true`) {
		t.Fatalf("notification_channel_test saved failed: %s", contentJSON(t, tested))
	}
	if fake.testedChannel != "12" {
		t.Fatalf("tested channel lost: %q", fake.testedChannel)
	}
	draft := call(t, admin, "notification_channel_test", map[string]any{
		"channelType": "FEISHU", "configJson": `{"url":"https://open.feishu.example/hook"}`,
	})
	if draft.IsError || !strings.Contains(contentJSON(t, draft), "测试消息已发送") {
		t.Fatalf("notification_channel_test draft failed: %s", contentJSON(t, draft))
	}
	if fake.testedDraft != "FEISHU:"+`{"url":"https://open.feishu.example/hook"}` {
		t.Fatalf("tested draft lost: %q", fake.testedDraft)
	}

	// Deliveries listing returns the sanitized history.
	deliveries := call(t, admin, "notification_delivery_list", map[string]any{"channelId": "12", "limit": 10})
	if deliveries.IsError || !strings.Contains(contentJSON(t, deliveries), "FAILED") || !strings.Contains(contentJSON(t, deliveries), "目标返回 HTTP 500") {
		t.Fatalf("notification_delivery_list failed: %s", contentJSON(t, deliveries))
	}
	if body := contentJSON(t, deliveries); strings.Contains(body, "hooks.example") {
		t.Fatalf("delivery history leaked channel config: %s", body)
	}

	// Delete round-trip.
	if deleted := call(t, admin, "notification_channel_delete", map[string]any{"channelId": "12"}); deleted.IsError || !strings.Contains(contentJSON(t, deleted), `"deleted":true`) {
		t.Fatalf("notification_channel_delete failed: %s", contentJSON(t, deleted))
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "12" {
		t.Fatalf("delete input lost: %v", fake.deleted)
	}
}

func TestMCPNotificationArgumentGuards(t *testing.T) {
	fake := &fakeNotifications{}
	_, admin, _ := notificationFixture(t, fake)

	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"bad-channel-id", "notification_channel_get", map[string]any{"channelId": "bad/id"}},
		{"bad-create-type", "notification_channel_create", map[string]any{
			"name": "x", "channelType": "PAGER", "enabled": true, "scopeMode": "ALL_WORKSPACES",
			"events": []string{"DEPLOY_FAILED"}, "configJson": "{}",
		}},
		{"create-all-with-list", "notification_channel_create", map[string]any{
			"name": "x", "channelType": "WEBHOOK", "enabled": true, "scopeMode": "ALL_WORKSPACES",
			"events": []string{"DEPLOY_FAILED"}, "workspaceIds": []string{"201"}, "configJson": "{}",
		}},
		{"create-missing-config", "notification_channel_create", map[string]any{
			"name": "x", "channelType": "WEBHOOK", "enabled": true, "scopeMode": "ALL_WORKSPACES",
			"events": []string{"DEPLOY_FAILED"}, "configJson": "",
		}},
		{"create-bad-scope", "notification_channel_create", map[string]any{
			"name": "x", "channelType": "WEBHOOK", "enabled": true, "scopeMode": "SOME_WORKSPACES",
			"events": []string{"DEPLOY_FAILED"}, "configJson": "{}",
		}},
		{"update-no-revision", "notification_channel_update", map[string]any{
			"channelId": "12", "name": "x", "enabled": true, "scopeMode": "ALL_WORKSPACES",
			"events": []string{"DEPLOY_FAILED"}, "expectedRevision": int64(0),
		}},
		{"delete-bad-id", "notification_channel_delete", map[string]any{"channelId": "bad/id"}},
		{"test-draft-missing-config", "notification_channel_test", map[string]any{"channelType": "WEBHOOK", "configJson": ""}},
		{"test-draft-bad-type", "notification_channel_test", map[string]any{"channelType": "PAGER", "configJson": "{}"}},
		{"delivery-bad-channel", "notification_delivery_list", map[string]any{"channelId": "bad/id"}},
	}
	for _, tc := range cases {
		if res := call(t, admin, tc.tool, tc.args); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
			t.Fatalf("%s must be INVALID_ARGUMENT: %s", tc.name, contentJSON(t, res))
		}
	}
	// None of the rejected arguments ever reached the fake service.
	if fake.lastCreate.Name != "" || len(fake.deleted) != 0 || fake.testedChannel != "" {
		t.Fatalf("invalid arguments reached the service: create=%+v deleted=%v tested=%q", fake.lastCreate, fake.deleted, fake.testedChannel)
	}
}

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

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// notificationTestEnv serves the NotificationHandler backed by the real
// notification domain over an isolated schema; the admin RPC surface never
// touches other domains (channel management is instance-scoped only).
func notificationTestEnv(t *testing.T) (platformv1connect.NotificationServiceClient, platformv1connect.NotificationServiceClient) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间A", Slug: "space-a"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service := notification.NewService(db, access, box, nil)
	_, handler := NewNotificationHandler(service, zap.NewNop())
	principal := func(p authorization.Principal) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), p)))
		}))
	}
	adminServer := principal(authorization.Principal{UserID: "101", AuthVersion: 1})
	memberServer := principal(authorization.Principal{UserID: "102", AuthVersion: 1})
	t.Cleanup(func() { adminServer.Close(); memberServer.Close() })
	return platformv1connect.NewNotificationServiceClient(adminServer.Client(), adminServer.URL),
		platformv1connect.NewNotificationServiceClient(memberServer.Client(), memberServer.URL)
}

func TestNotificationChannelRPCRoundTrip(t *testing.T) {
	admin, member := notificationTestEnv(t)
	ctx := context.Background()
	config := `{"url":"https://hooks.example.com/aaa/bbb?token=hidden","secret":"whsec-1"}`

	// Member denial before any write.
	if _, err := member.ListNotificationChannels(ctx, connect.NewRequest(&platformv1.ListNotificationChannelsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member list: %v", err)
	}
	if _, err := member.CreateNotificationChannel(ctx, connect.NewRequest(&platformv1.CreateNotificationChannelRequest{Name: "越权", ChannelType: "WEBHOOK", ScopeMode: "ALL_WORKSPACES", Events: []string{"DEPLOY_FAILED"}, ConfigJson: config})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member create: %v", err)
	}

	// Create: the response carries the masked summary only.
	created, err := admin.CreateNotificationChannel(ctx, connect.NewRequest(&platformv1.CreateNotificationChannelRequest{
		Name: "主线告警", ChannelType: "WEBHOOK", Enabled: true, ScopeMode: "ALL_WORKSPACES",
		Events: []string{"DEPLOY_FAILED", "DEPLOY_SUCCEEDED"}, ConfigJson: config,
	}))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	channel := created.Msg.Channel
	if channel.Id == "" || channel.Revision != 1 || !channel.Enabled || len(channel.Events) != 2 {
		t.Fatalf("created channel = %+v", channel)
	}
	if strings.Contains(channel.ConfigSummary, "token=hidden") || strings.Contains(channel.ConfigSummary, "whsec-1") {
		t.Fatalf("config summary leaks secrets: %s", channel.ConfigSummary)
	}
	if !strings.Contains(channel.ConfigSummary, "hooks.example.com") {
		t.Fatalf("config summary lost host hint: %s", channel.ConfigSummary)
	}
	if channel.CreatedAt == "" || channel.UpdatedAt == "" {
		t.Fatalf("timestamps missing: %+v", channel)
	}

	// Validation failures map to InvalidArgument.
	if _, err = admin.CreateNotificationChannel(ctx, connect.NewRequest(&platformv1.CreateNotificationChannelRequest{
		Name: "坏事件", ChannelType: "WEBHOOK", ScopeMode: "ALL_WORKSPACES",
		Events: []string{"NOT_AN_EVENT"}, ConfigJson: config,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown event: %v", err)
	}
	if _, err = admin.CreateNotificationChannel(ctx, connect.NewRequest(&platformv1.CreateNotificationChannelRequest{
		Name: "坏类型", ChannelType: "PAGER", ScopeMode: "ALL_WORKSPACES",
		Events: []string{"DEPLOY_FAILED"}, ConfigJson: config,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown type: %v", err)
	}
	if _, err = admin.CreateNotificationChannel(ctx, connect.NewRequest(&platformv1.CreateNotificationChannelRequest{
		Name: "坏作用域", ChannelType: "WEBHOOK", ScopeMode: "ALL_WORKSPACES",
		Events: []string{"DEPLOY_FAILED"}, WorkspaceIds: []string{"201"}, ConfigJson: config,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ALL_WORKSPACES with list: %v", err)
	}

	// Get + list round-trip.
	got, err := admin.GetNotificationChannel(ctx, connect.NewRequest(&platformv1.GetNotificationChannelRequest{ChannelId: channel.Id}))
	if err != nil || got.Msg.Channel.Id != channel.Id || got.Msg.Channel.ConfigSummary == "" {
		t.Fatalf("get: %v %+v", err, got.Msg.GetChannel())
	}
	if _, err = admin.GetNotificationChannel(ctx, connect.NewRequest(&platformv1.GetNotificationChannelRequest{ChannelId: "424242"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing get: %v", err)
	}
	listed, err := admin.ListNotificationChannels(ctx, connect.NewRequest(&platformv1.ListNotificationChannelsRequest{}))
	if err != nil || len(listed.Msg.Channels) != 1 {
		t.Fatalf("list: %v %d", err, len(listed.Msg.GetChannels()))
	}

	// Update: stale revision aborts, good revision bumps.
	if _, err = admin.UpdateNotificationChannel(ctx, connect.NewRequest(&platformv1.UpdateNotificationChannelRequest{
		ChannelId: channel.Id, Name: "主线告警2", Enabled: false, ScopeMode: "ALL_WORKSPACES",
		Events: []string{"BUILD_FAILED"}, ExpectedRevision: 99,
	})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale update: %v", err)
	}
	updated, err := admin.UpdateNotificationChannel(ctx, connect.NewRequest(&platformv1.UpdateNotificationChannelRequest{
		ChannelId: channel.Id, Name: "主线告警2", Enabled: false, ScopeMode: "ALL_WORKSPACES",
		Events: []string{"BUILD_FAILED"}, ExpectedRevision: 1,
	}))
	if err != nil || updated.Msg.Channel.Revision != 2 || updated.Msg.Channel.Enabled {
		t.Fatalf("update: %v %+v", err, updated.Msg.GetChannel())
	}

	// Deliveries list is empty but reachable.
	deliveries, err := admin.ListNotificationDeliveries(ctx, connect.NewRequest(&platformv1.ListNotificationDeliveriesRequest{ChannelId: channel.Id, Limit: 10}))
	if err != nil || len(deliveries.Msg.Deliveries) != 0 {
		t.Fatalf("deliveries: %v %d", err, len(deliveries.Msg.GetDeliveries()))
	}

	// Delete removes the channel; reads report NotFound afterwards.
	if _, err = admin.DeleteNotificationChannel(ctx, connect.NewRequest(&platformv1.DeleteNotificationChannelRequest{ChannelId: channel.Id})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err = admin.GetNotificationChannel(ctx, connect.NewRequest(&platformv1.GetNotificationChannelRequest{ChannelId: channel.Id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("get after delete: %v", err)
	}

	// Member keeps being denied on every remaining read/write path.
	if _, err = member.ListNotificationDeliveries(ctx, connect.NewRequest(&platformv1.ListNotificationDeliveriesRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member deliveries: %v", err)
	}
	if _, err = member.TestNotificationChannel(ctx, connect.NewRequest(&platformv1.TestNotificationChannelRequest{ChannelType: "WEBHOOK", ConfigJson: config})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member test: %v", err)
	}
}

func TestNotificationTestChannelRPC(t *testing.T) {
	admin, _ := notificationTestEnv(t)
	ctx := context.Background()

	// The default fail-closed policy blocks loopback drafts; the RPC still
	// returns ok=false with a sanitized message instead of an RPC error.
	blocked, err := admin.TestNotificationChannel(ctx, connect.NewRequest(&platformv1.TestNotificationChannelRequest{
		ChannelType: "WEBHOOK", ConfigJson: `{"url":"https://127.0.0.1:1/hook"}`,
	}))
	if err != nil {
		t.Fatalf("blocked draft test: %v", err)
	}
	if blocked.Msg.Ok || blocked.Msg.Message == "" || blocked.Msg.TestedAt == "" {
		t.Fatalf("blocked draft result = %+v", blocked.Msg)
	}
	if strings.Contains(blocked.Msg.Message, "127.0.0.1:1") {
		t.Fatalf("test message echoes the URL: %s", blocked.Msg.Message)
	}

	// Malformed draft configs are invalid arguments.
	if _, err = admin.TestNotificationChannel(ctx, connect.NewRequest(&platformv1.TestNotificationChannelRequest{ChannelType: "WEBHOOK"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("draft without config: %v", err)
	}
	// Unknown channel IDs are not found.
	if _, err = admin.TestNotificationChannel(ctx, connect.NewRequest(&platformv1.TestNotificationChannelRequest{ChannelId: "424242"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown channel test: %v", err)
	}
}

// TestNotificationStrictUnknownFieldRejection posts a raw JSON body with an
// unknown field to the handler and expects the strict codec to reject it.
func TestNotificationStrictUnknownFieldRejection(t *testing.T) {
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{12}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service := notification.NewService(db, access, box, nil)
	_, handler := NewNotificationHandler(service, zap.NewNop())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), authorization.Principal{UserID: "101", AuthVersion: 1})))
	}))
	defer server.Close()

	body, err := json.Marshal(map[string]any{"name": "x", "channelType": "WEBHOOK", "configJson": "{}", "sneakyExtra": 1})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, server.URL+"/platform.v1.NotificationService/CreateNotificationChannel", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusOK {
		t.Fatalf("unknown wire field accepted: %d", response.StatusCode)
	}
	var errorBody struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(response.Body).Decode(&errorBody); err != nil || errorBody.Code == "" {
		t.Fatalf("unexpected error envelope: %d %v", response.StatusCode, err)
	}
}

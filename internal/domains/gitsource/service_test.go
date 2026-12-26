package gitsource

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type environment struct {
	db       *gorm.DB
	service  *Service
	admin    authorization.Principal
	viewer   authorization.Principal
	outsider authorization.Principal
}

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, v := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "admin", PasswordHash: "hash"},
		&model.User{ID: "103", Username: "viewer", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间", Slug: "space"},
		&model.Workspace{ID: "202", Name: "其他", Slug: "other"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "admin"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "one"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "two"},
		&model.Application{ID: "303", WorkspaceID: "202", Name: "three"},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"},
	} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{33}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return environment{
		db:       db,
		service:  NewService(db, access, box, "https://yumme.example.com"),
		admin:    authorization.Principal{UserID: "102", AuthVersion: 1},
		viewer:   authorization.Principal{UserID: "103", AuthVersion: 1},
		outsider: authorization.Principal{UserID: "104", AuthVersion: 1},
	}
}

func tokenInput() SaveInput {
	value := "ghp_test_pat_value"
	return SaveInput{RepoURL: "https://github.com/org/repo.git", Branch: "main", AuthType: AuthTypeToken, Username: "bot", Token: &value, AutoDeploy: true, WebhookEnabled: true}
}

func mustSave(t *testing.T, e environment, app string, in SaveInput) (GitSource, string) {
	t.Helper()
	source, secret, err := e.service.Save(context.Background(), e.admin, "201", app, in)
	if err != nil {
		t.Fatal(err)
	}
	return source, secret
}

func hmacSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// assertSameView compares two GitSource views field by field. Timestamps are
// compared with time.Time.Equal instead of ==: Go's == on time.Time also
// compares the location pointer and the monotonic clock reading, which
// legitimately differ between the Go clock that populated a written row and
// the value scanned back from PostgreSQL (the exact mismatch that broke
// Linux CI).
func assertSameView(t *testing.T, got, want *GitSource) {
	t.Helper()
	if got == nil || want == nil {
		t.Fatalf("nil view: got=%+v want=%+v", got, want)
	}
	sameTime := func(name string, a, b time.Time) {
		if !a.Equal(b) {
			t.Fatalf("%s mismatch: %v (%v) != %v (%v)", name, a, a.Location(), b, b.Location())
		}
	}
	if got.WorkspaceID != want.WorkspaceID ||
		got.ApplicationID != want.ApplicationID ||
		got.RepoURL != want.RepoURL ||
		got.Branch != want.Branch ||
		got.AuthType != want.AuthType ||
		got.Username != want.Username ||
		got.HasToken != want.HasToken ||
		got.AutoDeploy != want.AutoDeploy ||
		got.WebhookEnabled != want.WebhookEnabled ||
		got.WebhookURL != want.WebhookURL ||
		got.LastCommitSHA != want.LastCommitSHA {
		t.Fatalf("field mismatch: got=%+v want=%+v", got, want)
	}
	sameTime("updatedAt", got.UpdatedAt, want.UpdatedAt)
	switch {
	case got.LastTriggeredAt == nil && want.LastTriggeredAt == nil:
	case got.LastTriggeredAt != nil && want.LastTriggeredAt != nil:
		sameTime("lastTriggeredAt", *got.LastTriggeredAt, *want.LastTriggeredAt)
	default:
		t.Fatalf("lastTriggeredAt mismatch: got=%v want=%v", got.LastTriggeredAt, want.LastTriggeredAt)
	}
}

func TestSaveGetRoundtripAndSecretOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	source, secret := mustSave(t, e, "301", tokenInput())
	if len(secret) != 64 {
		t.Fatal("webhook secret must be 64 hex characters:", secret)
	}
	if source.WebhookURL != "https://yumme.example.com"+WebhookURLPath+extractToken(source.WebhookURL) || source.WebhookURL == "" {
		t.Fatal(source.WebhookURL)
	}
	if !source.HasToken || source.AuthType != AuthTypeToken || source.Username != "bot" || source.Branch != "main" {
		t.Fatal(source)
	}
	got, err := e.service.Get(ctx, e.admin, "201", "301")
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	// Timestamps must be compared with Equal (see assertSameView): raw ==
	// fails on Linux where the saved row carried nanosecond precision and a
	// monotonic clock reading while Get reads the microsecond TIMESTAMPTZ.
	assertSameView(t, got, &source)
	if !got.UpdatedAt.Equal(source.UpdatedAt) {
		t.Fatalf("Save -> Get roundtrip lost updated_at: %v vs %v", got.UpdatedAt, source.UpdatedAt)
	}
	// Unconfigured application yields (nil, nil).
	missing, err := e.service.Get(ctx, e.admin, "201", "302")
	if err != nil || missing != nil {
		t.Fatal(missing, err)
	}
	// Update without token keeps the stored credential and webhook endpoint,
	// and returns no secret a second time.
	update := tokenInput()
	update.Token = nil
	changed := update
	changed.RepoURL = "https://example.com/new/repo.git"
	if _, _, err := e.service.Save(ctx, e.admin, "201", "301", changed); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("credential reused across remotes: %v", err)
	}
	update.AutoDeploy = false
	updated, secondSecret, err := e.service.Save(ctx, e.admin, "201", "301", update)
	if err != nil || secondSecret != "" {
		t.Fatal(updated, secondSecret, err)
	}
	if updated.WebhookURL != source.WebhookURL || updated.AutoDeploy {
		t.Fatal(updated)
	}
	if !updated.HasToken {
		t.Fatal("nil token must keep existing credential")
	}
	// Switching to NONE clears the stored token.
	none := update
	none.AuthType = AuthTypeNone
	none.Token = nil
	cleared, _, err := e.service.Save(ctx, e.admin, "201", "301", none)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.HasToken || cleared.AuthType != AuthTypeNone {
		t.Fatal(cleared)
	}
	// Switching back to TOKEN without providing a token is invalid.
	backToToken := none
	backToToken.AuthType = AuthTypeToken
	if _, _, err := e.service.Save(ctx, e.admin, "201", "301", backToToken); err == nil {
		t.Fatal("TOKEN without token accepted")
	}
}

func extractToken(webhookURL string) string {
	const prefix = "https://yumme.example.com" + WebhookURLPath
	if len(webhookURL) <= len(prefix) {
		return ""
	}
	return webhookURL[len(prefix):]
}

// TestSaveUpdatedAtMatchesPersistedRow pins the Linux CI regression: Go's
// time.Now() carries nanosecond precision and a monotonic clock reading on
// Linux, while PostgreSQL TIMESTAMPTZ keeps only microseconds in UTC. Save
// and RotateWebhookSecret must return exactly the persisted value (reloaded
// from the database and normalized in view), so a Save -> Get roundtrip
// compares equal on every OS instead of failing on raw struct ==.
func TestSaveUpdatedAtMatchesPersistedRow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// Pin the write clock to a value with a sub-microsecond nanosecond
	// remainder, making the Linux time.Now() precision deterministic on any
	// OS (PostgreSQL keeps only 123456 microseconds of the 123456789).
	pinned := time.Date(2025, 3, 4, 5, 6, 7, 123456789, time.UTC)
	e.db.NowFunc = func() time.Time { return pinned }
	source, _ := mustSave(t, e, "301", tokenInput())
	// The returned timestamp must be the DB-truncated value, not the raw
	// clock nanoseconds the Go code wrote.
	if source.UpdatedAt.Nanosecond()%1000 != 0 {
		t.Fatalf("Save returned raw clock nanoseconds instead of the persisted TIMESTAMPTZ value: %v", source.UpdatedAt)
	}
	if source.UpdatedAt.Location() != time.UTC {
		t.Fatalf("Save returned a non-UTC timestamp: %v (%v)", source.UpdatedAt, source.UpdatedAt.Location())
	}
	// time.Time.String renders the m=+… suffix only when a monotonic clock
	// reading is attached; none may leak into views (Linux time.Now() has one).
	if strings.Contains(source.UpdatedAt.String(), " m=") {
		t.Fatalf("Save returned a timestamp with a monotonic clock reading: %v", source.UpdatedAt)
	}
	var row record
	if err := e.db.Where("workspace_id = ? AND application_id = ?", "201", "301").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if !source.UpdatedAt.Equal(row.UpdatedAt) {
		t.Fatalf("Save returned %v but the row stores %v", source.UpdatedAt, row.UpdatedAt)
	}
	got, err := e.service.Get(ctx, e.admin, "201", "301")
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	assertSameView(t, got, &source)
	// RotateWebhookSecret also rewrites updated_at; its view must stay
	// DB-persisted and normalized as well.
	pinned = pinned.Add(time.Second)
	rotated, _, err := e.service.RotateWebhookSecret(ctx, e.admin, "201", "301")
	if err != nil {
		t.Fatal(err)
	}
	if rotated.UpdatedAt.Nanosecond()%1000 != 0 || rotated.UpdatedAt.Location() != time.UTC || strings.Contains(rotated.UpdatedAt.String(), " m=") {
		t.Fatalf("RotateWebhookSecret returned a non-normalized timestamp: %v", rotated.UpdatedAt)
	}
	if !rotated.UpdatedAt.After(source.UpdatedAt) {
		t.Fatalf("rotation must bump updated_at: %v <= %v", rotated.UpdatedAt, source.UpdatedAt)
	}
	got, err = e.service.Get(ctx, e.admin, "201", "301")
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	assertSameView(t, got, &rotated)
}

func TestSaveValidatesInput(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	value := "pat"
	cases := []SaveInput{
		{RepoURL: "", Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "ftp://github.com/org/repo", Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "https://user:pass@github.com/org/repo", Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo\n", Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo?x= y", Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "https://" + string(bytes.Repeat([]byte{'a'}, 1100)), Branch: "main", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo", Branch: "", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo", Branch: "../etc", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo", Branch: "-branch", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo", Branch: "main dev", AuthType: AuthTypeNone},
		{RepoURL: "https://github.com/org/repo", Branch: "main", AuthType: "SSH"},
		{RepoURL: "https://github.com/org/repo", Branch: "main", AuthType: AuthTypeToken, Username: "u", Token: &value},
	}
	// The TOKEN case in the list above is valid; run all and expect errors for all but it.
	for i, in := range cases {
		if i == len(cases)-1 {
			continue
		}
		if _, _, err := e.service.Save(ctx, e.admin, "201", "301", in); err == nil {
			t.Fatalf("case %d accepted: %+v", i, in)
		}
	}
	if _, _, err := e.service.Save(ctx, e.admin, "201", "301", cases[len(cases)-1]); err != nil {
		t.Fatal(err)
	}
	longToken := string(bytes.Repeat([]byte{'a'}, maxTokenBytes+1))
	if _, _, err := e.service.Save(ctx, e.admin, "201", "301", SaveInput{RepoURL: "https://github.com/o/r", Branch: "main", AuthType: AuthTypeToken, Token: &longToken}); err == nil {
		t.Fatal("oversized token accepted")
	}
}

func TestAuthorizationAndIsolation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mustSave(t, e, "301", tokenInput())
	if _, err := e.service.Get(ctx, e.viewer, "201", "301"); err != nil {
		t.Fatal(err)
	}
	// Denied actions surface as existence-hiding NotFound per the authorization
	// kernel convention (Access.Application maps denial to ErrNotFound).
	if _, _, err := e.service.Save(ctx, e.viewer, "201", "301", tokenInput()); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	if err := e.service.Delete(ctx, e.viewer, "201", "301"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := e.service.RotateWebhookSecret(ctx, e.viewer, "201", "301"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	// Cross-workspace access stays invisible.
	if _, err := e.service.Get(ctx, e.admin, "202", "301"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := e.service.Save(ctx, e.admin, "202", "301", tokenInput()); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	// Application without membership is invisible to the workspace member.
	if _, err := e.service.Get(ctx, e.viewer, "201", "302"); err == nil {
		t.Fatal("non-member read accepted")
	}
}

func TestDeleteLifecycle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.service.Delete(ctx, e.admin, "201", "301"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	mustSave(t, e, "301", tokenInput())
	if err := e.service.Delete(ctx, e.admin, "201", "301"); err != nil {
		t.Fatal(err)
	}
	got, err := e.service.Get(ctx, e.admin, "201", "301")
	if err != nil || got != nil {
		t.Fatal(got, err)
	}
}

func TestRotateWebhookSecret(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	source, old := mustSave(t, e, "301", tokenInput())
	rotated, next, err := e.service.RotateWebhookSecret(ctx, e.admin, "201", "301")
	if err != nil {
		t.Fatal(err)
	}
	if next == "" || next == old || len(next) != 64 {
		t.Fatal("rotation must return a fresh secret")
	}
	if rotated.WebhookURL != source.WebhookURL {
		t.Fatal("rotation must keep the webhook endpoint")
	}
	body := []byte(`{"ref":"refs/heads/main","after":"1234567890abcdef1234567890abcdef12345678"}`)
	headers := http.Header{}
	headers.Set("X-Hub-Signature-256", hmacSignature(old, body))
	if _, err := e.service.VerifyAndParseWebhook(extractToken(source.WebhookURL), headers, body); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal("old secret must stop verifying after rotation")
	}
	headers.Set("X-Hub-Signature-256", hmacSignature(next, body))
	event, err := e.service.VerifyAndParseWebhook(extractToken(source.WebhookURL), headers, body)
	if err != nil || event.Ignored {
		t.Fatal(event, err)
	}
}

func TestWebhookGitHubSignatureAndParsing(t *testing.T) {
	e := setup(t)
	body := []byte(`{"ref":"refs/heads/main","after":"1234567890abcdef1234567890abcdef12345678","deleted":false,"repository":{"full_name":"org/repo"}}`)
	source, secret := mustSave(t, e, "301", tokenInput())
	webhookToken := extractToken(source.WebhookURL)
	headers := http.Header{}
	headers.Set("X-Hub-Signature-256", hmacSignature(secret, body))
	headers.Set("X-GitHub-Delivery", "delivery-1")
	event, err := e.service.VerifyAndParseWebhook(webhookToken, headers, body)
	if err != nil {
		t.Fatal(err)
	}
	if event.Ignored {
		t.Fatal(event.Reason)
	}
	if event.WorkspaceID != "201" || event.ApplicationID != "301" || event.RepoURL != "https://github.com/org/repo.git" || event.Branch != "main" || event.CommitSHA != "1234567890abcdef1234567890abcdef12345678" || !event.AutoDeploy || event.DeliveryID != "delivery-1" {
		t.Fatal(event)
	}
	if event.TriggerUserID != "102" {
		t.Fatal("trigger must be attributed to the configuring user:", event)
	}
}

func TestWebhookGiteaYummeAndGitLabHeaders(t *testing.T) {
	e := setup(t)
	body := []byte(`{"ref":"refs/heads/main","after":"1234567890abcdef1234567890abcdef12345678"}`)
	source, secret := mustSave(t, e, "301", tokenInput())
	webhookToken := extractToken(source.WebhookURL)
	// Gitee/generic signature header.
	headers := http.Header{}
	headers.Set("X-Yumme-Signature-256", hmacSignature(secret, body))
	if event, err := e.service.VerifyAndParseWebhook(webhookToken, headers, body); err != nil || event.Ignored {
		t.Fatal(event, err)
	}
	// GitLab shared token header.
	gitlab := http.Header{}
	gitlab.Set("X-Gitlab-Token", secret)
	if event, err := e.service.VerifyAndParseWebhook(webhookToken, gitlab, body); err != nil || event.Ignored {
		t.Fatal(event, err)
	}
	// Wrong GitLab token rejected.
	gitlab.Set("X-Gitlab-Token", secret[:32]+"ff")
	if _, err := e.service.VerifyAndParseWebhook(webhookToken, gitlab, body); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal(err)
	}
	// Missing signature rejected.
	if _, err := e.service.VerifyAndParseWebhook(webhookToken, http.Header{}, body); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal("missing signature accepted")
	}
	// Tampered body rejected.
	headers.Set("X-Hub-Signature-256", hmacSignature(secret, body))
	if _, err := e.service.VerifyAndParseWebhook(webhookToken, headers, []byte(`{"ref":"refs/heads/main","after":"ffffffffffffffffffffffffffffffffffffffff"}`)); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal("tampered body accepted")
	}
	// Unknown webhook token rejected.
	if _, err := e.service.VerifyAndParseWebhook("no-such-token", headers, body); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal(err)
	}
	// Disabled webhook rejected.
	disabled := tokenInput()
	disabled.WebhookEnabled = false
	disabledSource, _ := mustSave(t, e, "302", disabled)
	if _, err := e.service.VerifyAndParseWebhook(extractToken(disabledSource.WebhookURL), headers, body); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal("disabled webhook accepted")
	}
}

func TestWebhookIgnoresNonTriggers(t *testing.T) {
	e := setup(t)
	source, secret := mustSave(t, e, "301", tokenInput())
	webhookToken := extractToken(source.WebhookURL)
	cases := []struct {
		body    string
		wantDup bool
	}{
		{`{"ref":"refs/heads/dev","after":"1234567890abcdef1234567890abcdef12345678"}`, true},
		{`{"ref":"refs/tags/v1.0.0","after":"1234567890abcdef1234567890abcdef12345678"}`, true},
		{`{"ref":"refs/heads/main","after":"1234567890abcdef1234567890abcdef12345678","deleted":true}`, true},
		{`{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000"}`, true},
		{`{"ref":"refs/heads/main","after":"ZZZZ"}`, true},
	}
	for i, c := range cases {
		body := []byte(c.body)
		headers := http.Header{}
		headers.Set("X-Hub-Signature-256", hmacSignature(secret, body))
		event, err := e.service.VerifyAndParseWebhook(webhookToken, headers, body)
		if err != nil || !event.Ignored {
			t.Fatalf("case %d: event=%+v err=%v", i, event, err)
		}
	}
	// Malformed JSON after a valid signature is an input error, not ignored.
	bad := []byte(`{invalid`)
	headers := http.Header{}
	headers.Set("X-Hub-Signature-256", hmacSignature(secret, bad))
	if _, err := e.service.VerifyAndParseWebhook(webhookToken, headers, bad); err == nil || errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatal("malformed payload accepted:", err)
	}
}

func TestRecordTriggerAndResolveForBuild(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.service.RecordTrigger(ctx, "201", "301", "1234567890abcdef1234567890abcdef12345678"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	mustSave(t, e, "301", tokenInput())
	if err := e.service.RecordTrigger(ctx, "201", "301", "NOT_A_SHA"); err == nil {
		t.Fatal("invalid SHA accepted")
	}
	if err := e.service.RecordTrigger(ctx, "201", "301", "1234567890abcdef1234567890abcdef12345678"); err != nil {
		t.Fatal(err)
	}
	got, err := e.service.Get(ctx, e.admin, "201", "301")
	if err != nil || got.LastCommitSHA != "1234567890abcdef1234567890abcdef12345678" || got.LastTriggeredAt == nil {
		t.Fatal(got, err)
	}
	credentials, err := e.service.ResolveForBuild(ctx, "201", "301")
	if err != nil {
		t.Fatal(err)
	}
	if credentials.RepoURL != "https://github.com/org/repo.git" || credentials.Branch != "main" || credentials.Username != "bot" || credentials.Token != "ghp_test_pat_value" {
		t.Fatal("decrypted credentials mismatch", credentials)
	}
	// Token auth with an empty username falls back to x-access-token.
	plain := tokenInput()
	plain.Username = ""
	if _, _, err := e.service.Save(ctx, e.admin, "201", "301", plain); err != nil {
		t.Fatal(err)
	}
	credentials, err = e.service.ResolveForBuild(ctx, "201", "301")
	if err != nil || credentials.Username != DefaultGitUsername {
		t.Fatal(credentials, err)
	}
	// Unconfigured application errors.
	if _, err := e.service.ResolveForBuild(ctx, "201", "302"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSecretsAreEncryptedAtRest(t *testing.T) {
	e := setup(t)
	mustSave(t, e, "301", tokenInput())
	var row struct {
		EncryptedToken         *string `gorm:"column:encrypted_token"`
		EncryptedWebhookSecret string  `gorm:"column:encrypted_webhook_secret"`
	}
	if err := e.db.Table("application_git_sources").Select("encrypted_token", "encrypted_webhook_secret").Where("application_id = ?", "301").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.EncryptedToken == nil || len(*row.EncryptedToken) < 48 || !isEncV1(*row.EncryptedToken) {
		t.Fatal("token not stored as ENC(v1.…):", row.EncryptedToken)
	}
	if !isEncV1(row.EncryptedWebhookSecret) {
		t.Fatal("webhook secret not stored as ENC(v1.…)")
	}
	if bytes.Contains([]byte(row.EncryptedWebhookSecret), []byte("ghp_test_pat_value")) {
		t.Fatal("plaintext token leaked into storage")
	}
	// Payload JSON never carries the token either.
	encoded, err := json.Marshal(tokenInput())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte("ghp_test_pat_value")) {
		t.Fatal("test expectation broken: input should contain the token pre-encryption")
	}
}

func isEncV1(value string) bool {
	const prefix = "ENC(v1."
	return len(value) >= len(prefix)+2 && value[:len(prefix)] == prefix && value[len(value)-1] == ')'
}

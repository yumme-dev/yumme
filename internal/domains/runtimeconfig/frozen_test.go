package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// setupFrozen wires the full sharedvar ↔ runtimeconfig loop on top of the
// standard runtimeconfig fixture (workspace 201, app 301, env 10 'prod').
func setupFrozen(t *testing.T) (*Service, *gorm.DB, authorization.Principal, *sharedvar.Service) {
	t.Helper()
	s, db, p := setup(t)
	shared := sharedvar.NewService(db, s.access, s.box).WithSlotVariables(s)
	s.WithSharedVariables(shared)
	return s, db, p, shared
}

func saveConfirmed(t *testing.T, s *Service, p authorization.Principal, variables []runtimeconfig.VariableInput) {
	t.Helper()
	revision, _, err := s.LatestRevisionForSlot(s.db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.Variables = variables
	input.ExpectedRevision = revision
	if _, _, err := s.SaveForSlot(context.Background(), p, "201", "301", "", "default", input); err != nil {
		t.Fatal(err)
	}
}

func insertRelease(t *testing.T, db *gorm.DB, id string, revision int64) {
	t.Helper()
	deploymentID := testkit.DeploymentID(t, db, "301", "", "default")
	err := db.Exec(
		"INSERT INTO application_releases (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, runtime_config_revision, platform, placement_snapshot, domains, image_ref, source) VALUES (?, '201', '301', '10', ?, 'default', ?, 'IMAGE', '{}'::jsonb, '[]'::jsonb, 'ghcr.io/example/app:v1', 'DEPLOY')",
		id, deploymentID, revision,
	).Error
	if err != nil {
		t.Fatal(err)
	}
}

func freezeRelease(t *testing.T, s *Service, db *gorm.DB, releaseID string, revision int64) runtimeconfig.Materialized {
	t.Helper()
	var result runtimeconfig.Materialized
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = s.ResolveAndFreeze(tx, releaseID, "201", "301", "", "default", revision)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func readFrozen(t *testing.T, s *Service, db *gorm.DB, releaseID int64) runtimeconfig.Materialized {
	t.Helper()
	var result runtimeconfig.Materialized
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = s.ReadFrozenReleaseEnv(tx, releaseID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestResolveAndFreezeAndReadFrozenRoundTrip(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}, {Name: "SECRET", Value: "private", Sensitive: true}})

	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://shared"}[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_TOKEN", Sensitive: true, Value: &[]string{"tok-1"}[0], ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{"301"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: "201", Name: "WS_VAR", Value: &[]string{"ws-value"}[0]}); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)

	frozen := freezeRelease(t, s, db, "1", 1)
	for name, want := range map[string]string{"PUBLIC": "hello", "SECRET": "private", "GLOBAL_URL": "https://shared", "GLOBAL_TOKEN": "tok-1", "WS_VAR": "ws-value"} {
		if frozen.Variables[name] != want {
			t.Fatalf("冻结 %s = %q", name, frozen.Variables[name])
		}
	}
	// Effective sensitivity lives in the synchronized view: the freeze result
	// exposes variables via View.Variables (Materialized carries no separate
	// sensitive map).
	sensitiveByName := map[string]bool{}
	for _, v := range frozen.View.Variables {
		sensitiveByName[v.Name] = v.Sensitive
	}
	if !sensitiveByName["SECRET"] || !sensitiveByName["GLOBAL_TOKEN"] || sensitiveByName["PUBLIC"] {
		t.Fatalf("有效敏感性 = %#v", sensitiveByName)
	}
	// View parity: every key appears with its effective sensitivity; sensitive
	// values stay blank.
	if len(frozen.View.Variables) != 5 {
		t.Fatalf("视图变量 = %#v", frozen.View.Variables)
	}
	viewByName := map[string]runtimeconfig.Variable{}
	for _, v := range frozen.View.Variables {
		viewByName[v.Name] = v
		if !v.Configured {
			t.Fatalf("视图未标记 Configured = %#v", v)
		}
		if v.Sensitive && v.Value != "" {
			t.Fatalf("视图泄漏敏感值 = %#v", v)
		}
	}
	if viewByName["SECRET"].Value != "" || viewByName["GLOBAL_TOKEN"].Value != "" || viewByName["PUBLIC"].Value != "hello" {
		t.Fatalf("视图脱敏 = %#v", frozen.View.Variables)
	}

	// The release row carries an ENC(v1.…) snapshot plus provenance refs.
	var row struct {
		EncryptedResolvedEnv *string
		ResolvedEnvRefs      []byte `gorm:"column:resolved_env_refs;type:jsonb"`
	}
	if err := db.Table("application_releases").Select("encrypted_resolved_env", "resolved_env_refs").Where("id = ?", "1").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.EncryptedResolvedEnv == nil || !strings.HasPrefix(*row.EncryptedResolvedEnv, "ENC(v1.") {
		t.Fatalf("冻结密文 = %#v", row.EncryptedResolvedEnv)
	}
	refs := string(row.ResolvedEnvRefs)
	var parsed []sharedvar.EnvRef
	if err := json.Unmarshal(row.ResolvedEnvRefs, &parsed); err != nil {
		t.Fatal(err)
	}
	byRefName := map[string]sharedvar.EnvRef{}
	for _, ref := range parsed {
		byRefName[ref.Name] = ref
	}
	for name, wantScope := range map[string]string{"GLOBAL_TOKEN": "INSTANCE", "WS_VAR": "WORKSPACE", "PUBLIC": "APPLICATION"} {
		ref, ok := byRefName[name]
		if !ok || ref.SourceScope != wantScope || ref.Sensitive != (name == "GLOBAL_TOKEN") {
			t.Fatalf("resolved_env_refs[%s] = %#v (all: %s)", name, ref, refs)
		}
	}

	// The read path restores exactly the frozen snapshot with a synchronized
	// view.
	restored := readFrozen(t, s, db, 1)
	if restored.Variables["GLOBAL_TOKEN"] != "tok-1" || restored.Variables["PUBLIC"] != "hello" {
		t.Fatalf("回读 = %#v", restored.Variables)
	}
	if restored.Files["/app/config.json"] != "" && restored.View.Files != nil {
		t.Fatalf("文件 = %#v", restored.Files)
	}
	if len(restored.View.Variables) != 5 {
		t.Fatalf("回读视图 = %#v", restored.View.Variables)
	}
	for _, v := range restored.View.Variables {
		if v.Sensitive && v.Value != "" {
			t.Fatalf("回读视图泄漏 = %#v", v)
		}
	}
	// Provenance is shared with the backup domain's narrow interface type.
	if _, _, err := s.access.Application(db, p, "201", "301", authorization.ConfigRead); err != nil {
		t.Fatal(err)
	}
}

func TestFrozenSnapshotsStayIsolatedPerRelease(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "app"}})
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://v1"}[0]}); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)
	insertRelease(t, db, "2", 1)

	freezeRelease(t, s, db, "1", 1)
	freezeRelease(t, s, db, "2", 1)

	// Both releases share the same runtime_config_revision but each carries
	// its own frozen snapshot.
	if got := readFrozen(t, s, db, 1).Variables["GLOBAL_URL"]; got != "https://v1" {
		t.Fatalf("发布 1 = %q", got)
	}
	// The shared variable changes for future freezes only.
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://v2"}[0], ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if got := readFrozen(t, s, db, 1).Variables["GLOBAL_URL"]; got != "https://v1" {
		t.Fatalf("共享变量变化后发布 1 = %q", got)
	}
	if got := readFrozen(t, s, db, 2).Variables["GLOBAL_URL"]; got != "https://v1" {
		t.Fatalf("共享变量变化后发布 2 = %q", got)
	}
	insertRelease(t, db, "3", 1)
	if got := freezeRelease(t, s, db, "3", 1).Variables["GLOBAL_URL"]; got != "https://v2" {
		t.Fatalf("新发布 = %q", got)
	}
}

func TestMissingFrozenSnapshotFailsClosed(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}})
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://shared"}[0]}); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)

	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ReadFrozenReleaseEnv(tx, 1)
		return err
	})
	if !errors.Is(err, ErrMissingFrozenEnvSnapshot) || !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("缺失快照 = %v", err)
	}
	// Unknown releases are NotFound; invalid IDs are rejected outright.
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ReadFrozenReleaseEnv(tx, 99)
		return err
	})
	if !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未知发布 = %v", err)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ReadFrozenReleaseEnv(tx, 0)
		return err
	})
	if !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法发布 ID = %v", err)
	}
}

func TestFreezeRejectsCoordinateMismatchAndUnresolvedReferences(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}})
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://shared"}[0]}); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)

	// Revision mismatch between the release row and the request.
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 2)
		return err
	})
	if !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("修订不匹配 = %v", err)
	}
	// Forged application coordinate.
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "999", "", "default", 1)
		return err
	})
	if err == nil || errors.Is(err, authorization.ErrConflict) == false && !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("伪造应用坐标 = %v", err)
	}
	// Unresolved cross-application references fail the freeze closed. The
	// reference lives in revision 2, so the test release pins revision 2.
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "REF", Value: "${{ghost.KEY}}"}})
	insertRelease(t, db, "2", 2)
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "2", "201", "301", "", "default", 2)
		return err
	})
	if err == nil {
		t.Fatal("未解析引用必须冻结失败")
	}
}

func TestFreezeBudgetRejections(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}})
	insertRelease(t, db, "1", 1)

	// Non-sensitive bucket alone exceeds 900 KiB.
	for i := 0; i < 15; i++ {
		value := strings.Repeat("x", 65536)
		name := "KEY_" + strings.Repeat("A", i+1)
		if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: name, Value: &value}); err != nil {
			t.Fatal(err)
		}
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
		return err
	})
	if !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("900KiB 预算 = %v", err)
	}

	// Each bucket fits, the combination does not: 14 sensitive (~897 KiB) +
	// 1 plain (~64 KiB) exceeds the 950 KiB combined budget.
	for i := 0; i < 15; i++ {
		if err := db.Exec("DELETE FROM shared_variables WHERE scope_type = 'INSTANCE'").Error; err != nil {
			t.Fatal(err)
		}
		break
	}
	sensitiveValue := strings.Repeat("s", 65536)
	plainValue := strings.Repeat("p", 65536)
	for i := 0; i < 14; i++ {
		name := "SEC_" + strings.Repeat("B", i+1)
		if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: name, Sensitive: true, Value: &sensitiveValue, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{"301"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PLAIN_BIG", Value: &plainValue}); err != nil {
		t.Fatal(err)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
		return err
	})
	if !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("950KiB 组合预算 = %v", err)
	}

	// A modest set passes all budgets and still fits the ciphertext bound.
	if err := db.Exec("DELETE FROM shared_variables WHERE scope_type = 'INSTANCE'").Error; err != nil {
		t.Fatal(err)
	}
	small := "small-value"
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "SMALL", Value: &small}); err != nil {
		t.Fatal(err)
	}
	frozen := freezeRelease(t, s, db, "1", 1)
	if frozen.Variables["SMALL"] != "small-value" || frozen.Variables["PUBLIC"] != "hello" {
		t.Fatalf("预算内冻结 = %#v", frozen.Variables)
	}

	// The ciphertext bound is enforced independently (fail-safe).
	if err := checkFrozenCiphertext(47); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("密文下界 = %v", err)
	}
	if err := checkFrozenCiphertext(48); err != nil {
		t.Fatalf("合法密文 = %v", err)
	}
	if err := checkFrozenCiphertext(1400000); err != nil {
		t.Fatalf("密文上界内 = %v", err)
	}
	if err := checkFrozenCiphertext(1400001); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("密文上界 = %v", err)
	}
}

func TestFreezeWithoutSharedVariablesStillWorks(t *testing.T) {
	// A standalone runtimeconfig service (no sharedvar wiring) freezes the
	// application slot's own confirmed variables so deployment acceptance
	// keeps working before the sharedvar service is attached.
	s, db, p := setup(t)
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}, {Name: "SECRET", Value: "private", Sensitive: true}})
	insertRelease(t, db, "1", 1)

	frozen := freezeRelease(t, s, db, "1", 1)
	if len(frozen.Variables) != 2 || frozen.Variables["PUBLIC"] != "hello" || frozen.Variables["SECRET"] != "private" {
		t.Fatalf("独立冻结 = %#v", frozen.Variables)
	}
	if len(frozen.View.Variables) != 2 {
		t.Fatalf("独立视图 = %#v", frozen.View.Variables)
	}
	restored := readFrozen(t, s, db, 1)
	if restored.Variables["SECRET"] != "private" {
		t.Fatalf("独立回读 = %#v", restored.Variables)
	}
}

func TestReleaseResolvedEnvIdentity(t *testing.T) {
	if got := releaseResolvedEnvIdentity(42); got != "application_release/42/resolved_env" {
		t.Fatalf("身份 = %q", got)
	}
}

// TestResolveAndFreezeWithPrincipalGatesSecretReferences exercises the
// exported actor-aware freeze: a non-sensitive gateway variable referencing a
// sensitive sidecar variable is rejected when the actor cannot write secrets
// on the target application, and succeeds once authorized. The principal-free
// ResolveAndFreeze keeps working for internal/recovery callers.
func TestResolveAndFreezeWithPrincipalGatesSecretReferences(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()

	// Seed the sidecar app with its default slot and a confirmed secret.
	if err := db.Create(&model.Application{ID: "302", WorkspaceID: "201", Name: "sidecar"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES ('201','302','10')").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix) VALUES ('201','302','10','501','default','Default','s302d1')").Error; err != nil {
		t.Fatal(err)
	}
	sidecarInput := runtimeconfig.DefaultInput()
	sidecarInput.Confirmed = true
	sidecarInput.Variables = []runtimeconfig.VariableInput{{Name: "TARGET_SECRET", Value: "target-s3cret", Sensitive: true}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "302", "", "default", sidecarInput); err != nil {
		t.Fatal(err)
	}
	// The gateway references it through a NON-sensitive variable.
	saveConfirmed(t, s, p, []runtimeconfig.VariableInput{{Name: "STOLEN", Value: "${{sidecar.TARGET_SECRET}}"}})
	insertRelease(t, db, "1", 1)

	// Bob reads both apps but cannot write secrets on the sidecar.
	if err := db.Create(&model.User{ID: "102", Username: "bob", PasswordHash: "hash", AuthVersion: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "102", Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "302", UserID: "102", Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	bob := authorization.Principal{UserID: "102", AuthVersion: 1}

	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreezeWithPrincipal(tx, bob, "1", "201", "301", "", "default", 1)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "共享变量解析失败") {
		t.Fatalf("缺 SecretWrite 必须冻结失败: %v", err)
	}
	// The failed freeze wrote nothing: the release stays snapshot-free.
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ReadFrozenReleaseEnv(tx, 1)
		return err
	})
	if !errors.Is(err, ErrMissingFrozenEnvSnapshot) {
		t.Fatalf("失败冻结不得写快照: %v", err)
	}

	// Promote Bob to maintainer on the sidecar: the freeze now succeeds and
	// carries the referenced value with effective sensitivity.
	if err := db.Model(&model.ApplicationMember{}).Where("workspace_id = ? AND application_id = ? AND user_id = ?", "201", "302", "102").Update("role", "maintainer").Error; err != nil {
		t.Fatal(err)
	}
	frozen := func(t *testing.T) runtimeconfig.Materialized {
		t.Helper()
		var result runtimeconfig.Materialized
		if err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			result, err = s.ResolveAndFreezeWithPrincipal(tx, bob, "1", "201", "301", "", "default", 1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	authorized := frozen(t)
	if authorized.Variables["STOLEN"] != "target-s3cret" {
		t.Fatalf("授权冻结 = %#v", authorized.Variables)
	}
	for _, v := range authorized.View.Variables {
		if v.Name == "STOLEN" && (!v.Sensitive || v.Value != "") {
			t.Fatalf("授权视图 = %#v", v)
		}
	}
	if got := readFrozen(t, s, db, 1); got.Variables["STOLEN"] != "target-s3cret" {
		t.Fatalf("回读 = %#v", got.Variables)
	}

	// The principal-free internal path stays available for recovery callers.
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_URL", Value: &[]string{"https://v2"}[0]}); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "2", 1)
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "2", "201", "301", "", "default", 1)
		return err
	}); err != nil {
		t.Fatalf("内部免主体冻结 = %v", err)
	}
}

func TestCopyFrozenReleaseEnv(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	saveConfirmed(t, s, p, nil)
	original := "original"
	v, err := shared.Upsert(context.Background(), p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: "201", Name: "COPIED", Value: &original})
	if err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)
	insertRelease(t, db, "2", 1)
	insertRelease(t, db, "3", 1)
	freezeRelease(t, s, db, "1", 1)
	if err := db.Transaction(func(tx *gorm.DB) error { return s.CopyFrozenReleaseEnv(tx, "3", "2") }); !errors.Is(err, ErrMissingFrozenEnvSnapshot) {
		t.Fatalf("missing source: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return s.CopyFrozenReleaseEnv(tx, "1", "2") }); err != nil {
		t.Fatal(err)
	}
	replacement := "changed"
	v, err = shared.Upsert(context.Background(), p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: "201", Name: "COPIED", Sensitive: true, Value: &replacement, ExpectedRevision: v.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if err := shared.Delete(context.Background(), p, v.ID, sharedvar.ScopeWorkspace, "201", v.Revision); err != nil {
		t.Fatal(err)
	}
	got := readFrozen(t, s, db, 2)
	if got.Variables["COPIED"] != original {
		t.Fatalf("copy changed: %#v", got.Variables)
	}
	if err := db.Exec("UPDATE application_releases SET application_id = ? WHERE id = ?", "302", "3").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return s.CopyFrozenReleaseEnv(tx, "1", "3") }); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("mismatched coordinates: %v", err)
	}
}

type fixedFrozenResolver struct{ value sharedvar.ResolvedEnv }

func (f fixedFrozenResolver) ResolveForDeploymentSlot(*gorm.DB, sharedvar.ResolveOptions) (sharedvar.ResolvedEnv, error) {
	return f.value, nil
}

func TestFreezeRejectsMaterializedVariableLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
	}{
		{"count", func() map[string]string {
			vars := map[string]string{}
			for i := 0; i < 201; i++ {
				vars[fmt.Sprintf("V%d", i)] = "x"
			}
			return vars
		}()},
		{"expanded", map[string]string{"EXPANDED": strings.Repeat("x", (64<<10)+1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, p, _ := setupFrozen(t)
			saveConfirmed(t, s, p, nil)
			insertRelease(t, db, "1", 1)
			s.WithSharedVariables(fixedFrozenResolver{value: sharedvar.ResolvedEnv{Variables: tc.vars}})
			err := db.Transaction(func(tx *gorm.DB) error {
				_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
				return err
			})
			if !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("expected invalid: %v", err)
			}
		})
	}
}

func TestFreezeRejectsCombinedSecretBudget(t *testing.T) {
	s, db, p, _ := setupFrozen(t)
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.Files = []runtimeconfig.FileInput{{Path: "/app/secret", Content: strings.Repeat("f", 900<<10), Sensitive: true}}
	if _, _, err := s.SaveForSlot(context.Background(), p, "201", "301", "", "default", input); err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "1", 1)
	s.WithSharedVariables(fixedFrozenResolver{value: sharedvar.ResolvedEnv{Variables: map[string]string{"TOKEN": "x"}, Sensitive: map[string]bool{"TOKEN": true}}})
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
		return err
	})
	if !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected combined Secret budget error: %v", err)
	}
}

func TestFreezeAndCopyEnforceFullDispatchPayloadBudget(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()
	part := strings.Repeat("a", 8<<10)
	cmd := make([]string, 63)
	args := make([]string, 128)
	for i := range cmd {
		cmd[i] = part
	}
	for i := range args {
		args[i] = part
	}
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Confirmed = true
	input.Command = cmd
	input.Args = args
	input.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd, Args: args, TimeoutSeconds: 300}
	input.Files = []runtimeconfig.FileInput{{Path: "/app/blob", Content: strings.Repeat("f", 800<<10)}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", input); err != nil {
		t.Fatalf("save oversize worker config: %v", err)
	}
	for i := 0; i < 5; i++ {
		val := strings.Repeat("v", 60<<10)
		if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: fmt.Sprintf("SHARED_%d", i), Value: &val}); err != nil {
			t.Fatalf("upsert shared var %d: %v", i, err)
		}
	}
	insertRelease(t, db, "1", 1)
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
		return err
	})
	if !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected ResolveAndFreeze to reject oversized dispatch payload: %v", err)
	}

	// Verify a near-boundary valid config succeeds and CopyFrozenReleaseEnv
	// also enforces ValidateMaterialized (including target domains).
	near := input
	near.ExpectedRevision = 1
	near.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd[:16], Args: args[:32], TimeoutSeconds: 300}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", near); err != nil {
		t.Fatalf("save near-boundary config: %v", err)
	}
	insertRelease(t, db, "2", 2)
	freezeRelease(t, s, db, "2", 2)
	insertRelease(t, db, "3", 2)
	if err := db.Transaction(func(tx *gorm.DB) error { return s.CopyFrozenReleaseEnv(tx, "2", "3") }); err != nil {
		t.Fatalf("expected valid CopyFrozenReleaseEnv to succeed: %v", err)
	}
	// Push revision 3 strictly below the cap only before large valid HTTP
	// domains: fill a fresh HTTP release whose command+args+file leave less
	// room than 11 canonical DNS domains, then give target 11 valid domains
	// that cross MaxDispatchPayloadBytes without hitting the non-HTTP rejection.
	tight := runtimeconfig.DefaultInput()
	tight.Type = runtimeconfig.TypeHTTP
	tight.Port = 8080
	tight.Domains = nil
	tight.ExtraPorts = nil
	tight.Confirmed = true
	tight.ExpectedRevision = 2
	tight.Command = cmd
	tight.Args = args
	tight.PreDeployHook = &runtimeconfig.PreDeployHook{Command: cmd[:56], Args: args[:63], TimeoutSeconds: 300}
	tight.Files = []runtimeconfig.FileInput{{Path: "/app/blob", Content: strings.Repeat("f", 800<<10)}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", tight); err != nil {
		t.Fatalf("save tight http config: %v", err)
	}
	insertRelease(t, db, "4", 3)
	frozen4 := freezeRelease(t, s, db, "4", 3)
	slack := runtimeconfig.MaxDispatchPayloadBytes - runtimeconfig.EstimatedMaterializedDispatchBytes(frozen4)
	if slack < 0 {
		t.Fatalf("expected slack >= 0, got %d", slack)
	}
	// Each canonical domain is ~245 bytes (well within the 253-byte DNS limit),
	// so 11 domains add ~2,783 bytes to EstimatedMaterializedDispatchBytes.
	largeDomains := make([]string, runtimeconfig.MaxReleaseDomains)
	for i := range largeDomains {
		largeDomains[i] = fmt.Sprintf("d%02d-%s.%s.%s.example.com", i, strings.Repeat("a", 58), strings.Repeat("b", 58), strings.Repeat("c", 58))
	}
	extraBytes := 0
	for _, d := range largeDomains {
		extraBytes += 8 + len(d)
	}
	if slack >= extraBytes {
		t.Fatalf("expected slack %d < %d for 11 large HTTP domains", slack, extraBytes)
	}
	domainsJSON, _ := json.Marshal(largeDomains)
	insertRelease(t, db, "5", 3)
	if err := db.Exec("UPDATE application_releases SET domains = ?::jsonb WHERE id = '5'", string(domainsJSON)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return s.CopyFrozenReleaseEnv(tx, "4", "5") }); err == nil || !strings.Contains(err.Error(), "部署下发载荷超过 3.5MiB 预算") {
		t.Fatalf("expected CopyFrozenReleaseEnv budget error, got %v", err)
	}
}

func TestPreviewResolvedAndCopiedReleaseEnv(t *testing.T) {
	s, db, p, shared := setupFrozen(t)
	ctx := context.Background()

	// Seed sidecar app with a 1-byte secret.
	if err := db.Create(&model.Application{ID: "302", WorkspaceID: "201", Name: "sidecar"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES ('201','302','10')").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix) VALUES ('201','302','10','501','default','Default','s302d1')").Error; err != nil {
		t.Fatal(err)
	}
	sidecarInput := runtimeconfig.DefaultInput()
	sidecarInput.Confirmed = true
	sidecarInput.Variables = []runtimeconfig.VariableInput{{Name: "KEY", Value: "a", Sensitive: true}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "302", "", "default", sidecarInput); err != nil {
		t.Fatal(err)
	}

	// Reference shortening: raw expression exceeds 900 KiB Secret cap when
	// paired with a (900 KiB - 20 B) sensitive file, resolved value fits.
	shortInput := runtimeconfig.DefaultInput()
	shortInput.Confirmed = true
	shortInput.Files = []runtimeconfig.FileInput{{Path: "/app/secret", Content: strings.Repeat("f", (900<<10)-20), Sensitive: true}}
	shortInput.Variables = []runtimeconfig.VariableInput{{Name: "X", Value: "${{sidecar.KEY}}", Sensitive: true}}
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", shortInput); err != nil {
		t.Fatal(err)
	}

	elevenDomains := make([]string, runtimeconfig.MaxReleaseDomains)
	for i := range elevenDomains {
		elevenDomains[i] = fmt.Sprintf("r%d.example.com", i)
	}
	previewed, err := s.PreviewResolvedReleaseEnv(db, p, "201", "301", "", "default", 1, elevenDomains)
	if err != nil {
		t.Fatalf("PreviewResolvedReleaseEnv with reference shortening + 11 domains failed: %v", err)
	}
	if previewed.Variables["X"] != "a" || len(previewed.View.Domains) != 11 {
		t.Fatalf("unexpected preview result: x=%q domains=%d", previewed.Variables["X"], len(previewed.View.Domains))
	}
	twelveDomains := append(append([]string{}, elevenDomains...), "r11.example.com")
	if _, err := s.PreviewResolvedReleaseEnv(db, p, "201", "301", "", "default", 1, twelveDomains); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected PreviewResolvedReleaseEnv to reject 12 domains, got %v", err)
	}

	// Preview wrote no release rows.
	var relCount int64
	if err := db.Table("application_releases").Count(&relCount).Error; err != nil || relCount != 0 {
		t.Fatalf("PreviewResolvedReleaseEnv wrote releases: count=%d err=%v", relCount, err)
	}

	// Unauthorized actor referencing cross-app secret fails without leaking value.
	if err := db.Create(&model.User{ID: "102", Username: "bob", PasswordHash: "hash", AuthVersion: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "102", Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "302", UserID: "102", Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	bob := authorization.Principal{UserID: "102", AuthVersion: 1}
	if _, err := s.PreviewResolvedReleaseEnv(db, bob, "201", "301", "", "default", 1, elevenDomains); err == nil || strings.Contains(err.Error(), "target") {
		t.Fatalf("expected unauthorized cross-app secret preview rejection, got %v", err)
	}

	// Freeze release 1 and verify PreviewCopiedReleaseEnv matches it read-only.
	insertRelease(t, db, "1", 1)
	if _, err := s.ResolveAndFreezeWithPrincipal(db, p, "1", "201", "301", "", "default", 1); err != nil {
		t.Fatalf("freeze release 1: %v", err)
	}
	copied, err := s.PreviewCopiedReleaseEnv(db, "1", elevenDomains)
	if err != nil {
		t.Fatalf("PreviewCopiedReleaseEnv with 11 domains failed: %v", err)
	}
	if copied.Variables["X"] != "a" || len(copied.View.Domains) != 11 {
		t.Fatalf("unexpected PreviewCopiedReleaseEnv result: x=%q domains=%d", copied.Variables["X"], len(copied.View.Domains))
	}
	if _, err := s.PreviewCopiedReleaseEnv(db, "1", twelveDomains); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected PreviewCopiedReleaseEnv to reject 12 domains, got %v", err)
	}

	// Shared-layer expansion pushes Secret past 900 KiB -> preview rejects consistently.
	extra := strings.Repeat("s", 100)
	if _, err := shared.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "EXPAND_SECRET", Sensitive: true, Value: &extra, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{"301"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewResolvedReleaseEnv(db, p, "201", "301", "", "default", 1, nil); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expected shared-layer Secret expansion rejection in preview, got %v", err)
	}
}

func TestPreviewAndFreezeCiphertextExpansionParity(t *testing.T) {
	s, db, p, _ := setupFrozen(t)
	ctx := context.Background()
	makeVars := func(ch string) []runtimeconfig.VariableInput {
		val := strings.Repeat(ch, 60<<10)
		vars := make([]runtimeconfig.VariableInput, 9)
		for i := range vars {
			vars[i] = runtimeconfig.VariableInput{Name: fmt.Sprintf("V%d", i+1), Value: val}
		}
		return vars
	}

	// Double-quote expansion: 9x60 KiB '"' expands through JSON escaping and
	// Base64 past the 1,400,000-char frozen snapshot ciphertext cap.
	quoteCfg := runtimeconfig.DefaultInput()
	quoteCfg.Confirmed = true
	quoteCfg.Variables = makeVars(`"`)
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", quoteCfg); err != nil {
		t.Fatalf("save quote config: %v", err)
	}
	if _, err := s.PreviewResolvedReleaseEnv(db, p, "201", "301", "", "default", 1, nil); err == nil || !strings.Contains(err.Error(), "冻结变量快照超过数据库限制") {
		t.Fatalf("expected PreviewResolvedReleaseEnv ciphertext limit error, got %v", err)
	}
	insertRelease(t, db, "1", 1)
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.ResolveAndFreeze(tx, "1", "201", "301", "", "default", 1)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "冻结变量快照超过数据库限制") {
		t.Fatalf("expected ResolveAndFreeze ciphertext limit error, got %v", err)
	}

	// Control group: 9x60 KiB 'a' stays well under the cap and succeeds.
	letterCfg := runtimeconfig.DefaultInput()
	letterCfg.Confirmed = true
	letterCfg.ExpectedRevision = 1
	letterCfg.Variables = makeVars("a")
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", letterCfg); err != nil {
		t.Fatalf("save letter config: %v", err)
	}
	if _, err := s.PreviewResolvedReleaseEnv(db, p, "201", "301", "", "default", 2, nil); err != nil {
		t.Fatalf("expected PreviewResolvedReleaseEnv to succeed for letter control: %v", err)
	}
	insertRelease(t, db, "2", 2)
	freezeRelease(t, s, db, "2", 2)
	if _, err := s.PreviewCopiedReleaseEnv(db, "2", nil); err != nil {
		t.Fatalf("expected PreviewCopiedReleaseEnv to succeed for letter control: %v", err)
	}
}

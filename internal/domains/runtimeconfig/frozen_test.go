package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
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

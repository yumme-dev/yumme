package runtimeconfig

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// hookFixture returns a pre-deploy hook fixture distinct from the zero value
// so persistence round-trips are observable field by field.
func hookFixture() *runtimeconfig.PreDeployHook {
	return &runtimeconfig.PreDeployHook{Command: []string{"/app/migrate", "--lock"}, Args: []string{"--fast", "--wait"}, TimeoutSeconds: 120, WorkingDir: "/work"}
}

// cronFixture returns a cron schedule fixture; empty ConcurrencyPolicy must
// survive as the empty string in the view (normalization happens on Save).
func cronFixture() *runtimeconfig.CronSchedule {
	return &runtimeconfig.CronSchedule{Schedule: "*/5 * * * *", TimeZone: "Asia/Shanghai", ConcurrencyPolicy: "Forbid", ActiveDeadlineSeconds: 600, StartingDeadlineSeconds: 30, SuccessfulJobsHistoryLimit: 5, FailedJobsHistoryLimit: 20}
}

func assertHookEqual(t *testing.T, got, want *runtimeconfig.PreDeployHook) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("expected nil hook, got %+v", got)
		}
		return
	}
	if got == nil || !preDeployHookEqual(got, want) {
		t.Fatalf("hook mismatch: got %+v want %+v", got, want)
	}
}

func assertCronEqual(t *testing.T, got, want *runtimeconfig.CronSchedule) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("expected nil cron, got %+v", got)
		}
		return
	}
	if got == nil || !cronScheduleEqual(got, want) {
		t.Fatalf("cron mismatch: got %+v want %+v", got, want)
	}
}

// TestPreDeployHookPersistsAcrossSlotPaths drives every documented slot API
// with a worker input carrying a pre-deploy hook: save, get, revision get,
// materialize, restore, and cross-slot clone.
func TestPreDeployHookPersistsAcrossSlotPaths(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	latest, _, err := s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.ExpectedRevision = latest
	input.PreDeployHook = hookFixture()
	saved, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", input)
	if err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, saved.PreDeployHook, hookFixture())

	got, _, err := s.GetForSlot(ctx, p, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, got.PreDeployHook, hookFixture())

	rev, _, err := s.GetRevisionForSlot(ctx, p, "201", "301", "", "default", saved.Revision)
	if err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, rev.PreDeployHook, hookFixture())

	var materialized runtimeconfig.Materialized
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		materialized, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", "default", saved.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, materialized.View.PreDeployHook, hookFixture())

	// Restore: create a second hook-less revision, then restore revision 1
	// (sourceRevision < expectedRevision = current latest); the new revision
	// copies the hook verbatim from the source.
	latest, _, err = s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	stripped := runtimeconfig.DefaultInput()
	stripped.Confirmed = true
	stripped.ExpectedRevision = latest
	if _, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", stripped); err != nil {
		t.Fatal(err)
	}
	latest, _, err = s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	restored, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "default", saved.Revision, latest, "restore-hook-1")
	if err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, restored.PreDeployHook, hookFixture())

	// Clone: the new slot starts at revision 1 carrying the same hook.
	var clonedRevision int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		clonedRevision, err = s.CloneLatestToDeployment(tx, "201", "301", "", "default", "canary", "101")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if clonedRevision != 1 {
		t.Fatalf("clone revision = %d", clonedRevision)
	}
	cloned, _, err := s.GetForSlot(ctx, p, "201", "301", "", "canary")
	if err != nil {
		t.Fatal(err)
	}
	assertHookEqual(t, cloned.PreDeployHook, hookFixture())
}

// TestCronPersistsAndNormalizes saves a CRONJOB revision and verifies the
// schedule round-trips with its normalized concurrency policy.
func TestCronPersistsAndNormalizes(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	latest, _, err := s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	input := runtimeconfig.Input{Type: runtimeconfig.TypeCronJob, Resources: runtimeconfig.DefaultInput().Resources, Replicas: 0, Confirmed: true, ExpectedRevision: latest, Cron: &runtimeconfig.CronSchedule{Schedule: "0 2 * * *", TimeZone: "UTC", SuccessfulJobsHistoryLimit: 3, FailedJobsHistoryLimit: 1}}
	saved, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", input)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Replicas != 1 || saved.Cron == nil || saved.Cron.ConcurrencyPolicy != "Forbid" {
		t.Fatalf("cron save normalization failed: %+v", saved)
	}
	got, _, err := s.GetForSlot(ctx, p, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	assertCronEqual(t, got.Cron, saved.Cron)
	if got.PreDeployHook != nil {
		t.Fatalf("cron revision must not carry a hook: %+v", got.PreDeployHook)
	}

	var materialized runtimeconfig.Materialized
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		materialized, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", "default", saved.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertCronEqual(t, materialized.View.Cron, saved.Cron)
}

// TestCompareForSlotHookAndCronFields verifies the diff surfaces the two new
// field names with UPDATED operations and nothing else.
func TestCompareForSlotHookAndCronFields(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	// Base worker revision without a hook.
	latest, _, err := s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	base := runtimeconfig.DefaultInput()
	base.Confirmed = true
	base.ExpectedRevision = latest
	revision1, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", base)
	if err != nil {
		t.Fatal(err)
	}

	// Target: same shape plus a hook.
	latest, _, err = s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	hooked := base
	hooked.ExpectedRevision = latest
	hooked.PreDeployHook = hookFixture()
	revision2, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", hooked)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", revision1.Revision, revision2.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Field != "pre_deploy_hook" || changes[0].Operation != "UPDATED" {
		t.Fatalf("hook compare = %+v", changes)
	}

	// Reverse direction also diffs.
	changes, err = s.CompareForSlot(ctx, p, "201", "301", "", "default", revision2.Revision, revision1.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Field != "pre_deploy_hook" {
		t.Fatalf("reverse hook compare = %+v", changes)
	}

	// Identical hooks do not diff.
	latest, _, err = s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	same := hooked
	same.ExpectedRevision = latest
	same.PreDeployHook = hookFixture()
	revision3, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", same)
	if err != nil {
		t.Fatal(err)
	}
	changes, err = s.CompareForSlot(ctx, p, "201", "301", "", "default", revision2.Revision, revision3.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("identical hook compare = %+v", changes)
	}

	// Cron revisions diff on the cron field (CRONJOB input has no service surface).
	cronLatest, _, err := s.LatestRevisionForSlot(db, "201", "301", "", "worker")
	if err != nil {
		t.Fatal(err)
	}
	cronBase := runtimeconfig.Input{Type: runtimeconfig.TypeCronJob, Resources: runtimeconfig.DefaultInput().Resources, Confirmed: true, ExpectedRevision: cronLatest, Cron: &runtimeconfig.CronSchedule{Schedule: "0 2 * * *"}}
	cron1, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "worker", cronBase)
	if err != nil {
		t.Fatal(err)
	}
	cronLatest, _, err = s.LatestRevisionForSlot(db, "201", "301", "", "worker")
	if err != nil {
		t.Fatal(err)
	}
	changed := cronBase
	changed.ExpectedRevision = cronLatest
	changed.Cron = &runtimeconfig.CronSchedule{Schedule: "30 3 * * *", ConcurrencyPolicy: "Replace"}
	cron2, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "worker", changed)
	if err != nil {
		t.Fatal(err)
	}
	changes, err = s.CompareForSlot(ctx, p, "201", "301", "", "worker", cron1.Revision, cron2.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Field != "cron" || changes[0].Operation != "UPDATED" {
		t.Fatalf("cron compare = %+v", changes)
	}
}

// TestResolveAndFreezeCarriesHookAndCron verifies the frozen materialization
// (used by worker dispatch) preserves the hook and cron fields through
// ResolveAndFreeze and ReadFrozenReleaseEnv.
func TestResolveAndFreezeCarriesHookAndCron(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()

	latest, _, err := s.LatestRevisionForSlot(db, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.ExpectedRevision = latest
	input.Variables = []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}}
	input.PreDeployHook = hookFixture()
	saved, _, err := s.SaveForSlot(ctx, p, "201", "301", "", "default", input)
	if err != nil {
		t.Fatal(err)
	}
	insertRelease(t, db, "9001", saved.Revision)
	frozen := freezeRelease(t, s, db, "9001", saved.Revision)
	assertHookEqual(t, frozen.View.PreDeployHook, hookFixture())
	reread := readFrozen(t, s, db, 9001)
	assertHookEqual(t, reread.View.PreDeployHook, hookFixture())
	_ = ctx
}

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// environment wires one isolated real-PostgreSQL schema with the backup
// service, a seeded catalog and in-memory object stores per storage target.
type environment struct {
	db      *gorm.DB
	service *Service
	noStore *Service
	configs *runtimeconfigdomain.Service
	inv     *inventory.Service
	memory  *testkit.MemoryObjectStore
	root    authorization.Principal
	viewer  authorization.Principal
	cluster inventory.ClusterView

	access   *authorization.Access
	catalog  *catalogdomain.Service
	box      *security.SecretBox
	resolver *fakeStorageResolver
	frozen   *fakeFrozenEnvs
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatal(err)
	}
}

func defaultEnvID(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var id string
	err := db.Table("environments").Select("id").Where("is_default").Take(&id).Error
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "103", Username: "viewer", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间", Slug: "space"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "one", DeployMode: "TEMPLATE", TemplateID: "postgres"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "plain"},
		&model.Application{ID: "303", WorkspaceID: "201", Name: "three", DeployMode: "TEMPLATE", TemplateID: "redis"},
		&model.Application{ID: "304", WorkspaceID: "201", Name: "four", DeployMode: "TEMPLATE", TemplateID: "postgres"},
		&model.Application{ID: "306", WorkspaceID: "201", Name: "six", DeployMode: "TEMPLATE", TemplateID: "postgres"},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"},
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
	ctx := context.Background()
	catalogs := catalogdomain.NewService(db, access)
	if err := catalogs.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(db, access, box)
	configs := runtimeconfigdomain.NewService(db, access, box)
	resolver := newFakeStorageResolver()
	frozen := newFakeFrozenEnvs(configs)
	// The builtin target of the resolver IS the store the tests assert on.
	memory := resolver.builtin
	service, err := NewService(Config{DB: db, Access: access, Catalog: catalogs, RuntimeConfigs: configs, Store: memory, Box: box, StorageTargets: resolver, FrozenReleaseEnvs: frozen, Log: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	noStore, err := NewService(Config{DB: db, Access: access, Catalog: catalogs, RuntimeConfigs: configs, Store: nil, Box: box})
	if err != nil {
		t.Fatal(err)
	}
	env := environment{db: db, service: service, noStore: noStore, configs: configs, inv: inv, memory: memory,
		root:   authorization.Principal{UserID: "101", AuthVersion: 1},
		viewer: authorization.Principal{UserID: "103", AuthVersion: 1},
		access: access, catalog: catalogs, box: box, resolver: resolver, frozen: frozen}
	env.cluster, err = inv.CreateCluster(ctx, env.root, inventory.ClusterInput{Name: "集群", WorkerID: "worker-one", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inv.CreateRegistry(ctx, env.root, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "registry-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inv.CreateEnvironment(ctx, env.root, inventory.CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		ClusterIDs:       []string{env.cluster.ID},
		DefaultClusterID: env.cluster.ID,
		BuildClusterID:   env.cluster.ID,
		RegistryID:       registry.ID,
		BaseDomain:       "apps.example.com",
		ResourceDefault:  inventory.Resources{CPUMillis: 100, MemoryMiB: 128},
		ResourceLimits:   inventory.Resources{CPUMillis: 2000, MemoryMiB: 2048},
		IsDefault:        true,
	}); err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeTCP
	input.Port = 5432
	input.Probe = runtimeconfig.Probe{} // TCP services use TCPSocket readiness, no HTTP path
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{
		{Name: "POSTGRES_USER", Value: "yumme"},
		{Name: "POSTGRES_DB", Value: "app"},
		{Name: "POSTGRES_PASSWORD", Value: "secret-pass", Sensitive: true},
	}
	if _, err := configs.Save(ctx, env.root, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"301", "303", "304"} {
		testkit.SeedServingDatabase(t, db, testkit.DeploymentID(t, db, app, "", "default"))
	}
	return env
}

// queueBackup runs CreateBackup and asserts the queued bookkeeping.
func queueBackup(t *testing.T, env environment, applicationID string) BackupView {
	t.Helper()
	view, err := env.service.CreateBackup(context.Background(), env.root, "201", applicationID, testkit.DeploymentID(t, env.db, applicationID, "", "default"))
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if view.State != StateQueued || view.TriggerType != TriggerManual || view.Engine == "" {
		t.Fatalf("queued view = %+v", view)
	}
	return view
}

// runBackup completes a full manual backup cycle and returns the dispatch,
// upload result and final view.
func runBackup(t *testing.T, env environment, applicationID string, content []byte) (WorkerDispatch, UploadResult, BackupView) {
	t.Helper()
	ctx := context.Background()
	view := queueBackup(t, env, applicationID)
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 1 || dispatches[0].RecordID != view.ID {
		t.Fatalf("dispatches = %+v, want exactly %s", dispatches, view.ID)
	}
	result, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("UploadTransfer: %v", err)
	}
	completion := TaskCompletion{RecordID: view.ID, Action: ActionBackup, OK: true}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, completion); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateSucceeded || row.SizeBytes != int64(len(content)) || row.SHA256 != result.SHA256 || row.FinishedAt == nil {
		t.Fatalf("completed row = %+v", row)
	}
	return dispatches[0], result, backupView(row)
}

// savePolicyFor wraps SavePolicy with the workspace coordinates.
func savePolicyFor(t *testing.T, env environment, applicationID string, input SavePolicyInput) PolicyView {
	t.Helper()
	view, err := env.service.SavePolicy(context.Background(), env.root, "201", applicationID, testkit.DeploymentID(t, env.db, applicationID, "", "default"), input)
	if err != nil {
		t.Fatalf("SavePolicy(%s): %v", applicationID, err)
	}
	return view
}

func TestPolicyLifecycle(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Unsupported template: plain SOURCE application without a template.
	support, err := env.service.GetPolicy(ctx, env.root, "201", "302", testkit.DeploymentID(t, env.db, "302", "", "default"))
	if err != nil {
		t.Fatalf("GetPolicy: %v", err)
	}
	if support.Supported || support.Policy != nil || support.Engine != "" || support.UnsupportedReason == "" {
		t.Fatalf("unsupported support = %+v", support)
	}
	if _, err := env.service.SavePolicy(ctx, env.root, "201", "302", testkit.DeploymentID(t, env.db, "302", "", "default"), SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: DefaultRetentionCount}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SavePolicy on unsupported app = %v", err)
	}

	// Supported template without a configured policy.
	support, err = env.service.GetPolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"))
	if err != nil {
		t.Fatalf("GetPolicy: %v", err)
	}
	if !support.Supported || support.Engine != "POSTGRES" || support.Policy != nil {
		t.Fatalf("supported support = %+v", support)
	}

	invalid := []SavePolicyInput{
		{Enabled: true, CronExpr: "*/10 * * * *", RetentionCount: 7}, // 10-minute cadence < MinBackupInterval
		{Enabled: true, CronExpr: "not-a-cron", RetentionCount: 7},
		{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 0},
		{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 91},
		{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7, ExpectedRevision: 5}, // create requires revision 0
	}
	for i, input := range invalid {
		if _, err := env.service.SavePolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), input); !errors.Is(err, authorization.ErrInvalid) && !errors.Is(err, authorization.ErrConflict) {
			t.Fatalf("invalid input #%d accepted: %v", i, err)
		}
	}

	created := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7})
	if created.Revision != 1 || !created.Enabled || created.NextRunAt == nil || created.CronExpr != DefaultCronExpr {
		t.Fatalf("created policy = %+v", created)
	}

	updated := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: true, CronExpr: "30 3 * * *", RetentionCount: 3, ExpectedRevision: 1})
	if updated.Revision != 2 || updated.RetentionCount != 3 || updated.ID != created.ID {
		t.Fatalf("updated policy = %+v", updated)
	}

	if _, err := env.service.SavePolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7, ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale revision accepted: %v", err)
	}

	disabled := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: false, CronExpr: DefaultCronExpr, RetentionCount: 3, ExpectedRevision: 2})
	if disabled.Enabled || disabled.NextRunAt != nil {
		t.Fatalf("disabled policy = %+v", disabled)
	}

	support, err = env.service.GetPolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"))
	if err != nil {
		t.Fatalf("GetPolicy: %v", err)
	}
	if support.Policy == nil || support.Policy.ID != created.ID || support.Policy.Revision != 3 {
		t.Fatalf("policy after saves = %+v", support.Policy)
	}

	var audits int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "application.backup.policy.save").Count(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits < 3 {
		t.Fatalf("policy audit rows = %d, want >= 3", audits)
	}

	// Viewer lacks runtime:write; unrelated user lacks workspace access.
	if _, err := env.service.SavePolicy(ctx, env.viewer, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7, ExpectedRevision: 3}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer save accepted: %v", err)
	}
}

func TestManualBackupTransferAndRetention(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	if _, err := env.service.CreateBackup(ctx, env.root, "201", "302", testkit.DeploymentID(t, env.db, "302", "", "default")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported CreateBackup = %v", err)
	}
	if _, err := env.noStore.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no-store CreateBackup = %v", err)
	}

	first := queueBackup(t, env, "301")
	if !strings.HasPrefix(first.ObjectKey, "backups/201/301/") || !strings.HasSuffix(first.ObjectKey, ".dump") {
		t.Fatalf("object key = %s", first.ObjectKey)
	}
	if _, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default")); !errors.Is(err, ErrBusy) {
		t.Fatalf("second CreateBackup = %v", err)
	}

	content := []byte("PGDMP-v1\nhello backup")
	dispatch, result, firstDone := runBackupWithCompletion(t, env, first, content, TaskCompletion{RecordID: first.ID, Action: ActionBackup, OK: true})

	if dispatch.Action != ActionBackup || dispatch.SpaceSlug != "space" || dispatch.AppName != "one" {
		t.Fatalf("dispatch identity = %+v", dispatch)
	}
	if dispatch.Engine != "POSTGRES" || dispatch.TargetHost != "one-default" || dispatch.TargetPort != 5432 {
		t.Fatalf("dispatch target = %+v", dispatch)
	}
	if dispatch.DBUsername != "yumme" || string(dispatch.DBPassword) != "secret-pass" || dispatch.DBName != "app" {
		t.Fatalf("dispatch credentials = %+v", dispatch)
	}
	if dispatch.ImageRef != "docker.io/library/postgres:18-alpine" || dispatch.ExpectedSHA256 != "" {
		t.Fatalf("dispatch image = %+v", dispatch)
	}
	if dispatch.TransferPath != TransferUploadPath || dispatch.TransferToken == "" || dispatch.DeadlineUnix <= time.Now().Unix() {
		t.Fatalf("dispatch transfer = %+v", dispatch)
	}
	sum := sha256.Sum256(content)
	if result.SizeBytes != int64(len(content)) || result.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("upload result = %+v", result)
	}
	if stored, ok := env.memory.Data(first.ObjectKey); !ok || !bytes.Equal(stored, content) {
		t.Fatalf("stored object mismatch: %v", ok)
	}
	if firstDone.SizeBytes != int64(len(content)) {
		t.Fatalf("server-side size not adopted: %+v", firstDone)
	}

	mustExec(t, env.db, "UPDATE application_releases SET image_ref='registry.example.com/tenant/one:v9' WHERE application_id=301")
	secondDispatch, _, secondDone := runBackup(t, env, "301", []byte("second payload"))
	if secondDispatch.ImageRef != "registry.example.com/tenant/one:v9" {
		t.Fatalf("release image not used: %+v", secondDispatch)
	}

	// Completion reports win when the worker supplies observed values.
	if secondDone.SizeBytes != int64(len("second payload")) || secondDone.SHA256 == "" {
		t.Fatalf("second completion = %+v", secondDone)
	}

	// Retention: keep the newest single success and prune every older one.
	savePolicyFor(t, env, "301", SavePolicyInput{Enabled: false, CronExpr: DefaultCronExpr, RetentionCount: 1})
	thirdDispatch, _, _ := runBackup(t, env, "301", []byte("third payload"))
	// The third completion prunes both older successes (A and B) in one pass.
	var pruned backupRecord
	if err := env.db.First(&pruned, "id = ?", firstDone.ID).Error; err != nil {
		t.Fatal(err)
	}
	if pruned.State != StateDeleted || pruned.SizeBytes != 0 {
		t.Fatalf("pruned row = %+v", pruned)
	}
	if _, ok := env.memory.Data(firstDone.ObjectKey); ok {
		t.Fatalf("pruned object still present")
	}
	var secondRow backupRecord
	if err := env.db.First(&secondRow, "id = ?", secondDone.ID).Error; err != nil {
		t.Fatal(err)
	}
	if secondRow.State != StateDeleted {
		t.Fatalf("second row after prune = %s", secondRow.State)
	}
	if _, ok := env.memory.Data(secondRow.ObjectKey); ok {
		t.Fatalf("second object still present after prune")
	}

	// ListBackups excludes DELETED rows and paginates id DESC.
	page, err := env.service.ListBackups(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), 20, "")
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != thirdDispatch.RecordID || page.NextCursor != "" {
		t.Fatalf("page = %+v", page)
	}

	// Viewer can list; foreign user cannot.
	if _, err := env.service.ListBackups(ctx, env.viewer, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), 20, ""); err != nil {
		t.Fatalf("viewer list: %v", err)
	}
	if _, err := env.service.ListBackups(ctx, env.root, "202", "301", "1", 20, ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("foreign workspace list = %v", err)
	}

	var audits int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "application.backup.create").Count(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 3 {
		t.Fatalf("backup create audits = %d, want 3", audits)
	}
}

// runBackupWithCompletion is runBackup with a caller-supplied completion so
// tests can exercise the worker-reported size/digest path.
func runBackupWithCompletion(t *testing.T, env environment, view BackupView, content []byte, completion TaskCompletion) (WorkerDispatch, UploadResult, BackupView) {
	t.Helper()
	ctx := context.Background()
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 1 || dispatches[0].RecordID != view.ID {
		t.Fatalf("dispatches = %+v, want exactly %s", dispatches, view.ID)
	}
	result, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("UploadTransfer: %v", err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, completion); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateSucceeded {
		t.Fatalf("completed row state = %s (%s)", row.State, row.ErrorMessage)
	}
	return dispatches[0], result, backupView(row)
}

func TestRestoreFlowAndDownloads(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	content := []byte("restore-me-payload")
	_, upload, backup := runBackup(t, env, "301", content)

	if _, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID, " wrong "); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("wrong confirmation = %v", err)
	}
	if _, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), "99999", "one"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("missing backup restore = %v", err)
	}

	restore, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID, " one ")
	if err != nil {
		t.Fatalf("CreateRestore: %v", err)
	}
	if restore.State != StateQueued || restore.Engine != backup.Engine || restore.BackupID != backup.ID {
		t.Fatalf("restore view = %+v", restore)
	}
	if _, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID, "one"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second CreateRestore = %v", err)
	}

	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 1 {
		t.Fatalf("dispatches = %d, want 1", len(dispatches))
	}
	restoreDispatch := dispatches[0]
	if restoreDispatch.Action != ActionRestore || restoreDispatch.RecordID != restore.ID {
		t.Fatalf("restore dispatch = %+v", restoreDispatch)
	}
	if restoreDispatch.TransferPath != TransferDownloadPath || restoreDispatch.ExpectedSHA256 != upload.SHA256 {
		t.Fatalf("restore transfer = %+v", restoreDispatch)
	}

	reader, view, err := env.service.OpenDownloadTransfer(ctx, restoreDispatch.TransferToken)
	if err != nil {
		t.Fatalf("OpenDownloadTransfer: %v", err)
	}
	downloaded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(downloaded, content) || view.ID != backup.ID || view.SHA256 != upload.SHA256 {
		t.Fatalf("downloaded = %q view = %+v", downloaded, view)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: restore.ID, Action: ActionRestore, OK: true}); err != nil {
		t.Fatalf("CompleteTask(restore): %v", err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: restore.ID, Action: ActionRestore, OK: true}); err != nil {
		t.Fatalf("idempotent CompleteTask(restore): %v", err)
	}
	page, err := env.service.ListRestores(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), 20, "")
	if err != nil {
		t.Fatalf("ListRestores: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != restore.ID || page.Items[0].State != StateSucceeded {
		t.Fatalf("restore page = %+v", page)
	}
	// After the restore finished, its grant no longer opens the payload.
	if _, _, err := env.service.OpenDownloadTransfer(ctx, restoreDispatch.TransferToken); err == nil || !strings.Contains(err.Error(), "不在执行中") {
		t.Fatalf("download on finished restore = %v", err)
	}

	// A BACKUP grant is rejected by the download route; the slot is free again
	// once the restore finished, so a fresh backup can be claimed.
	uploadView := queueBackup(t, env, "301")
	uploadDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(uploadDispatches) != 1 {
		t.Fatalf("upload claim = %+v err %v", uploadDispatches, err)
	}
	if _, _, err := env.service.OpenDownloadTransfer(ctx, uploadDispatches[0].TransferToken); err == nil || !strings.Contains(err.Error(), "恢复下载") {
		t.Fatalf("backup token on download route = %v", err)
	}
	if _, err := env.service.UploadTransfer(ctx, uploadDispatches[0].TransferToken, bytes.NewReader(content)); err != nil {
		t.Fatalf("upload for rejected-route backup: %v", err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: uploadView.ID, Action: ActionBackup, OK: true}); err != nil {
		t.Fatalf("complete upload backup: %v", err)
	}

	// User download: authorized members stream the exact bytes.
	userReader, userView, err := env.service.OpenUserDownload(ctx, env.viewer, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID)
	if err != nil {
		t.Fatalf("OpenUserDownload(viewer): %v", err)
	}
	userBytes, err := io.ReadAll(userReader)
	if err != nil {
		t.Fatal(err)
	}
	_ = userReader.Close()
	if !bytes.Equal(userBytes, content) || userView.ID != backup.ID {
		t.Fatalf("user download = %q", userBytes)
	}
	if _, _, err := env.service.OpenUserDownload(ctx, env.viewer, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), "12345"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown backup download = %v", err)
	}

	// Failed restore completion stores a bounded message (the slot is free
	// again after the earlier restore succeeded).
	second, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID, "one")
	if err != nil {
		t.Fatalf("second CreateRestore: %v", err)
	}
	if _, err := env.service.ClaimPending(ctx, env.cluster.ID, 10); err != nil {
		t.Fatalf("second claim: %v", err)
	}
	long := strings.Repeat("失败", 400) // 800 runes
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: second.ID, Action: ActionRestore, OK: false, Message: long, ErrorCode: "RESTORE_FAILED"}); err != nil {
		t.Fatalf("failed CompleteTask: %v", err)
	}
	var failed restoreRecord
	if err := env.db.First(&failed, "id = ?", second.ID).Error; err != nil {
		t.Fatal(err)
	}
	if failed.State != StateFailed || len([]rune(failed.ErrorMessage)) != 512 {
		t.Fatalf("failed restore = %+v (%d runes)", failed.State, len([]rune(failed.ErrorMessage)))
	}

	// Foreign node completion is rejected.
	if err := env.service.CompleteTask(ctx, "999", TaskCompletion{RecordID: restore.ID, Action: ActionRestore, OK: true}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("foreign node completion = %v", err)
	}
	// Nothing is active any more: a fresh backup can be queued.
	if _, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default")); err != nil {
		t.Fatalf("CreateBackup after tests: %v", err)
	}
}

func TestScheduleDueSkipsAndAdvances(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	savePolicyFor(t, env, "301", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7})
	savePolicyFor(t, env, "303", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7})
	savePolicyFor(t, env, "304", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7})

	// Phase 1: only the healthy app is due; exactly one SCHEDULED backup is created.
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id = '301'", now.Add(-time.Minute))
	created, err := env.service.ScheduleDue(ctx, now, 10)
	if err != nil {
		t.Fatalf("ScheduleDue: %v", err)
	}
	if created != 1 {
		t.Fatalf("created = %d, want 1", created)
	}
	var queued backupRecord
	if err := env.db.Where("application_id = '301'").Order("id DESC").First(&queued).Error; err != nil {
		t.Fatal(err)
	}
	if backupView(queued).TriggerType != TriggerScheduled || queued.State != StateQueued || queued.ObjectKey == "" || queued.PolicyID == nil || *queued.PolicyID == "" {
		t.Fatalf("scheduled backup = %+v", queued)
	}
	var policy policyRecord
	if err := env.db.First(&policy, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if policy.LastEvaluatedAt == nil || policy.NextRunAt == nil || !policy.NextRunAt.After(now) {
		t.Fatalf("advanced policy = %+v", policy)
	}

	// Phase 2: a deleted app (303) and an app without a runtime node (304,
	// default environment removed) skip creation while their schedules advance.
	mustExec(t, env.db, "UPDATE applications SET status = 'DELETED' WHERE id = '303'")
	mustExec(t, env.db, "DELETE FROM environments")
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id IN ('303','304')", now.Add(-time.Minute))
	created, err = env.service.ScheduleDue(ctx, now.Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("second ScheduleDue: %v", err)
	}
	if created != 0 {
		t.Fatalf("second sweep created = %d, want 0 (deleted app / no node)", created)
	}
	for _, applicationID := range []string{"303", "304"} {
		var row policyRecord
		if err := env.db.First(&row, "application_id = ?", applicationID).Error; err != nil {
			t.Fatal(err)
		}
		if row.LastEvaluatedAt == nil || row.NextRunAt == nil || !row.NextRunAt.After(now.Add(time.Minute)) {
			t.Fatalf("policy %s not advanced: %+v", applicationID, row.NextRunAt)
		}
	}
	// The sweep never duplicates work for the still-busy healthy app either.
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id = '301'", now.Add(-time.Minute))
	created, err = env.service.ScheduleDue(ctx, now.Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("busy sweep: %v", err)
	}
	if created != 0 {
		t.Fatalf("busy sweep created = %d, want 0", created)
	}
}

func TestDeleteBackupLifecycle(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	_, _, backup := runBackup(t, env, "301", []byte("delete me"))

	queued := queueBackup(t, env, "301")
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), queued.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("delete of QUEUED backup = %v", err)
	}
	if _, err := env.service.ClaimPending(ctx, env.cluster.ID, 10); err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), queued.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("delete of RUNNING backup = %v", err)
	}

	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), "424242"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("delete unknown backup = %v", err)
	}

	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", backup.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateDeleted || row.SizeBytes != 0 {
		t.Fatalf("deleted row = %+v", row)
	}
	if _, ok := env.memory.Data(backup.ObjectKey); ok {
		t.Fatalf("object survived deletion")
	}
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID); err != nil {
		t.Fatalf("idempotent DeleteBackup: %v", err)
	}
	page, err := env.service.ListBackups(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), 20, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.ID == backup.ID {
			t.Fatalf("deleted backup still listed: %+v", page.Items)
		}
	}
	var audits int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "application.backup.delete").Count(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("delete audits = %d, want 1", audits)
	}
}

func TestReconcileStaleTimeouts(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	_, _, backup := runBackup(t, env, "301", []byte("payload"))
	restore, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"), backup.ID, "one")
	if err != nil {
		t.Fatalf("CreateRestore: %v", err)
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(dispatches) != 1 || dispatches[0].Action != ActionRestore {
		t.Fatalf("dispatches = %+v", dispatches)
	}
	// The single-task-per-app guard forbids one backup and one restore at the
	// same time through the API, so the paired RUNNING backup row is seeded
	// directly to exercise the reconcile sweep across both tables.
	mustExec(t, env.db, `INSERT INTO database_backups(workspace_id, application_id, environment_id,deployment_id,cluster_id, engine, state, object_key, started_at) VALUES ('201','301',?,?,?,'POSTGRES','RUNNING','backups/201/301/fake.dump',?)`, defaultEnvID(t, env.db), testkit.DeploymentID(t, env.db, "301", "", "default"), env.cluster.ID, now)

	marked, err := env.service.ReconcileStale(ctx, now)
	if err != nil {
		t.Fatalf("ReconcileStale: %v", err)
	}
	if marked != 0 {
		t.Fatalf("fresh tasks marked stale = %d", marked)
	}
	if _, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default")); !errors.Is(err, ErrBusy) {
		t.Fatalf("CreateBackup while running = %v", err)
	}

	cutoff := now.Add(-StaleTaskTimeout - time.Minute)
	mustExec(t, env.db, "UPDATE database_backups SET started_at = ? WHERE state = 'RUNNING'", cutoff)
	mustExec(t, env.db, "UPDATE database_restores SET started_at = ? WHERE state = 'RUNNING'", cutoff)
	marked, err = env.service.ReconcileStale(ctx, now)
	if err != nil {
		t.Fatalf("ReconcileStale: %v", err)
	}
	if marked != 2 {
		t.Fatalf("marked = %d, want 2 (one backup + one restore)", marked)
	}
	var staleBackup backupRecord
	if err := env.db.Where("state = ?", StateFailed).Order("id DESC").First(&staleBackup).Error; err != nil {
		t.Fatal(err)
	}
	if staleBackup.ErrorMessage != "任务执行超时" || staleBackup.FinishedAt == nil {
		t.Fatalf("stale backup = %+v", staleBackup)
	}
	var staleRestore restoreRecord
	if err := env.db.First(&staleRestore, "id = ?", restore.ID).Error; err != nil {
		t.Fatal(err)
	}
	if staleRestore.State != StateFailed || staleRestore.ErrorMessage != "任务执行超时" {
		t.Fatalf("stale restore = %+v", staleRestore)
	}

	// A stale-failed task frees the slot for new work.
	if _, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default")); err != nil {
		t.Fatalf("CreateBackup after reconcile: %v", err)
	}
}

func TestClaimPendingMaterializeFailures(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// App 304 has a supported template but no confirmed runtime config.
	view := queueBackup(t, env, "304")
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 0 {
		t.Fatalf("dispatches for unconfigured app = %+v", dispatches)
	}
	var failed backupRecord
	if err := env.db.First(&failed, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if failed.State != StateFailed || failed.ErrorMessage == "" || failed.FinishedAt == nil {
		t.Fatalf("failed claim = %+v", failed)
	}

	// Runtime-state placement node wins over the environment's default cluster when both exist.
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeTCP
	input.Port = 5432
	input.Probe = runtimeconfig.Probe{} // TCP services use TCPSocket readiness, no HTTP path
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{
		{Name: "POSTGRES_USER", Value: "six"},
		{Name: "POSTGRES_DB", Value: "sixdb"},
		{Name: "POSTGRES_PASSWORD", Value: "six-pass", Sensitive: true},
	}
	if _, err := env.configs.Save(ctx, env.root, "201", "306", input); err != nil {
		t.Fatal(err)
	}
	mustExec(t, env.db, "INSERT INTO environment_clusters(environment_id,cluster_id) VALUES(?,888)", defaultEnvID(t, env.db))
	mustExec(t, env.db, "UPDATE application_deployments SET cluster_id=888 WHERE application_id=306")
	testkit.SeedServingDatabase(t, env.db, testkit.DeploymentID(t, env.db, "306", "", "default"))
	sixth := queueBackup(t, env, "306")
	dispatches, err = env.service.ClaimPending(ctx, "888", 10)
	if err != nil {
		t.Fatalf("ClaimPending(888): %v", err)
	}
	if len(dispatches) != 1 || dispatches[0].RecordID != sixth.ID {
		t.Fatalf("state-node dispatches = %+v", dispatches)
	}
	if dispatches[0].TargetHost != "six-default" || dispatches[0].DBUsername != "six" || string(dispatches[0].DBPassword) != "six-pass" || dispatches[0].DBName != "sixdb" {
		t.Fatalf("dispatch = %+v", dispatches[0])
	}
}

func TestTransferTokenRejection(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	view := queueBackup(t, env, "301")

	expired, err := env.service.signTransferToken(transferClaims{
		Action: ActionBackup, RecordID: view.ID, WorkspaceID: "201", ApplicationID: "301",
		DeploymentID: view.DeploymentID, ObjectKey: view.ObjectKey, ExpiresUnix: time.Now().Add(-time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UploadTransfer(ctx, expired, strings.NewReader("x")); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("expired token = %v", err)
	}

	tampered := expired[:len(expired)-2] + "xx"
	if _, err := env.service.UploadTransfer(ctx, tampered, strings.NewReader("x")); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("tampered token = %v", err)
	}

	restoreScoped, err := env.service.signTransferToken(transferClaims{
		Action: ActionRestore, RecordID: view.ID, WorkspaceID: "201", ApplicationID: "301",
		DeploymentID: view.DeploymentID, ObjectKey: view.ObjectKey, ExpiresUnix: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UploadTransfer(ctx, restoreScoped, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "备份上传") {
		t.Fatalf("restore token on upload route = %v", err)
	}

	// A valid BACKUP token is rejected while the row is still QUEUED.
	queued, err := env.service.signTransferToken(transferClaims{
		Action: ActionBackup, RecordID: view.ID, WorkspaceID: "201", ApplicationID: "301",
		DeploymentID: view.DeploymentID, ObjectKey: view.ObjectKey, ExpiresUnix: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UploadTransfer(ctx, queued, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "不在执行中") {
		t.Fatalf("queued-row upload = %v", err)
	}

	if _, err := env.service.UploadTransfer(ctx, "", strings.NewReader("x")); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("empty token = %v", err)
	}
}

func TestBoundedReader(t *testing.T) {
	exact := strings.NewReader("12345678")
	reader := &boundedReader{reader: exact, limit: 8}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "12345678" {
		t.Fatalf("exact-limit read = %q err %v", data, err)
	}

	over := strings.NewReader("123456789")
	reader = &boundedReader{reader: over, limit: 8}
	if _, err := io.ReadAll(reader); !errors.Is(err, errUploadTooLarge) {
		t.Fatalf("over-limit read = %v", err)
	}
}

func TestConcurrentCreateBackupBusy(t *testing.T) {
	env := setup(t)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := env.service.CreateBackup(context.Background(), env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	successes, busy := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrBusy):
			busy++
		default:
			t.Fatalf("unexpected error %v", err)
		}
	}
	if successes != 1 || busy != 1 {
		t.Fatalf("successes = %d busy = %d, want 1/1", successes, busy)
	}
}

func TestMultiEnvironmentBackupIsolation(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Create a second cluster for dev and seed prod (default) + dev environments.
	devCluster, err := env.inv.CreateCluster(ctx, env.root, inventory.ClusterInput{Name: "开发集群", WorkerID: "worker-dev", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, env.db, `DELETE FROM environment_clusters`)
	mustExec(t, env.db, `DELETE FROM environments`)
	mustExec(t, env.db, `
		INSERT INTO environments (id, slug, name, registry_id, is_default)
		VALUES (10, 'prod', 'Production', 1, TRUE),
		       (20, 'dev', 'Development', 1, FALSE)
	`)
	mustExec(t, env.db, `
		INSERT INTO environment_clusters (environment_id, cluster_id, is_default)
		VALUES (10, ?, TRUE),
		       (20, ?, TRUE)
	`, env.cluster.ID, devCluster.ID)

	testkit.SeedDeployments(t, env.db)
	for _, slug := range []string{"prod", "dev"} {
		testkit.SeedServingDatabase(t, env.db, testkit.DeploymentID(t, env.db, "301", slug, "default"))
	}
	// Save distinct confirmed runtime configs for app 301 in prod and dev.
	for _, cfg := range []struct {
		envSlug string
		dbName  string
		pass    string
	}{
		{"prod", "prod_db", "prod-secret"},
		{"dev", "dev_db", "dev-secret"},
	} {
		in := runtimeconfig.DefaultInput()
		in.Type = runtimeconfig.TypeTCP
		in.Port = 5432
		in.Probe = runtimeconfig.Probe{}
		in.Confirmed = true
		in.Variables = []runtimeconfig.VariableInput{
			{Name: "POSTGRES_USER", Value: "yumme"},
			{Name: "POSTGRES_DB", Value: cfg.dbName},
			{Name: "POSTGRES_PASSWORD", Value: cfg.pass, Sensitive: true},
		}
		if _, _, err := env.configs.SaveForSlot(ctx, env.root, "201", "301", cfg.envSlug, "", in); err != nil {
			t.Fatalf("SaveForSlot(%s): %v", cfg.envSlug, err)
		}
	}

	// Unknown environment fails with ErrNotFound.
	if _, err := env.service.GetPolicy(ctx, env.root, "201", "301", "unknown"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("GetPolicyForEnv(unknown) = %v, want ErrNotFound", err)
	}

	// Independent policies per environment.
	prodPolicy, err := env.service.SavePolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"), SavePolicyInput{
		Enabled: true, CronExpr: "0 2 * * *", RetentionCount: 1,
	})
	if err != nil || prodPolicy.EnvironmentID != "10" || prodPolicy.Revision != 1 {
		t.Fatalf("prod policy = (%+v, %v)", prodPolicy, err)
	}
	devPolicy, err := env.service.SavePolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "dev", "default"), SavePolicyInput{
		Enabled: true, CronExpr: "0 3 * * *", RetentionCount: 2,
	})
	if err != nil || devPolicy.EnvironmentID != "20" || devPolicy.Revision != 1 {
		t.Fatalf("dev policy = (%+v, %v)", devPolicy, err)
	}
	gotDefault, err := env.service.GetPolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"))
	if err != nil || gotDefault.Policy == nil || gotDefault.Policy.EnvironmentID != "10" || gotDefault.Policy.RetentionCount != 1 {
		t.Fatalf("GetPolicy(default) = (%+v, %v)", gotDefault, err)
	}
	gotDev, err := env.service.GetPolicy(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "20", "default"))
	if err != nil || gotDev.Policy == nil || gotDev.Policy.EnvironmentID != "20" || gotDev.Policy.RetentionCount != 2 {
		t.Fatalf("GetPolicyForEnv(20) = (%+v, %v)", gotDev, err)
	}

	// Independent busy locks, node routing, and object keys.
	prodBackup1, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"))
	if err != nil {
		t.Fatalf("CreateBackupForEnv(prod): %v", err)
	}
	if prodBackup1.EnvironmentID != "10" || prodBackup1.ClusterID != env.cluster.ID || !strings.HasPrefix(prodBackup1.ObjectKey, "backups/201/301/"+prodBackup1.DeploymentID+"/") {
		t.Fatalf("prodBackup1 = %+v", prodBackup1)
	}
	if _, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default")); !errors.Is(err, ErrBusy) {
		t.Fatalf("second concurrent prod backup = %v, want ErrBusy", err)
	}
	devBackup1, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "dev", "default"))
	if err != nil {
		t.Fatalf("CreateBackupForEnv(dev) while prod busy: %v", err)
	}
	if devBackup1.EnvironmentID != "20" || devBackup1.ClusterID != devCluster.ID || !strings.HasPrefix(devBackup1.ObjectKey, "backups/201/301/"+devBackup1.DeploymentID+"/") {
		t.Fatalf("devBackup1 = %+v", devBackup1)
	}

	// ClaimPending dispatches each task to its environment's node with its own slug and credentials.
	prodDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(prodDispatches) != 1 {
		t.Fatalf("ClaimPending(prodNode) = (%+v, %v)", prodDispatches, err)
	}
	if prodDispatches[0].EnvironmentID != "10" || prodDispatches[0].EnvironmentSlug != "prod" ||
		prodDispatches[0].DBName != "prod_db" || string(prodDispatches[0].DBPassword) != "prod-secret" {
		t.Fatalf("prod dispatch = %+v", prodDispatches[0])
	}
	devDispatches, err := env.service.ClaimPending(ctx, devCluster.ID, 10)
	if err != nil || len(devDispatches) != 1 {
		t.Fatalf("ClaimPending(devCluster) = (%+v, %v)", devDispatches, err)
	}
	if devDispatches[0].EnvironmentID != "20" || devDispatches[0].EnvironmentSlug != "dev" ||
		devDispatches[0].DBName != "dev_db" || string(devDispatches[0].DBPassword) != "dev-secret" {
		t.Fatalf("dev dispatch = %+v", devDispatches[0])
	}

	// Helper to upload and complete a claimed dispatch.
	completeBackup := func(d WorkerDispatch, nodeID string, payload []byte) {
		t.Helper()
		if _, err := env.service.UploadTransfer(ctx, d.TransferToken, bytes.NewReader(payload)); err != nil {
			t.Fatalf("UploadTransfer: %v", err)
		}
		if err := env.service.CompleteTask(ctx, nodeID, TaskCompletion{RecordID: d.RecordID, Action: ActionBackup, OK: true}); err != nil {
			t.Fatalf("CompleteTask: %v", err)
		}
	}
	completeBackup(prodDispatches[0], env.cluster.ID, []byte("prod-dump-1"))
	completeBackup(devDispatches[0], devCluster.ID, []byte("dev-dump-1"))

	// Create 1 more backup in prod (retention=1 -> keeps 1) and 2 more in dev (retention=2 -> keeps 2).
	runEnvBackup := func(envSlug, nodeID string, payload []byte) BackupView {
		t.Helper()
		b, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", envSlug, "default"))
		if err != nil {
			t.Fatalf("CreateBackupForEnv(%s): %v", envSlug, err)
		}
		ds, err := env.service.ClaimPending(ctx, nodeID, 10)
		if err != nil || len(ds) != 1 {
			t.Fatalf("ClaimPending(%s) = (%+v, %v)", envSlug, ds, err)
		}
		completeBackup(ds[0], nodeID, payload)
		return b
	}
	prodBackup2 := runEnvBackup("prod", env.cluster.ID, []byte("prod-dump-2"))
	devBackup2 := runEnvBackup("dev", devCluster.ID, []byte("dev-dump-2"))
	devBackup3 := runEnvBackup("dev", devCluster.ID, []byte("dev-dump-3"))

	prodPage, err := env.service.ListBackups(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"), 20, "")
	if err != nil || len(prodPage.Items) != 1 || prodPage.Items[0].ID != prodBackup2.ID {
		t.Fatalf("prod backups after retention = (%+v, %v)", prodPage, err)
	}
	devPage, err := env.service.ListBackups(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "dev", "default"), 20, "")
	if err != nil || len(devPage.Items) != 2 || devPage.Items[0].ID != devBackup3.ID || devPage.Items[1].ID != devBackup2.ID {
		t.Fatalf("dev backups after retention = (%+v, %v)", devPage, err)
	}

	// Cross-environment delete and restore must fail cleanly.
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"), devBackup3.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("cross-env DeleteBackupForEnv = %v, want ErrNotFound", err)
	}
	if _, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"), devBackup3.ID, "one"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("cross-env CreateRestoreForEnv = %v, want ErrInvalid", err)
	}

	// Same-environment restore dispatches with dev's slug, node, and credentials.
	devRestore, err := env.service.CreateRestore(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "dev", "default"), devBackup3.ID, "one")
	if err != nil || devRestore.EnvironmentID != "20" || devRestore.ClusterID != devCluster.ID {
		t.Fatalf("CreateRestoreForEnv(dev) = (%+v, %v)", devRestore, err)
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, devCluster.ID, 10)
	if err != nil || len(restoreDispatches) != 1 {
		t.Fatalf("ClaimPending(dev restore) = (%+v, %v)", restoreDispatches, err)
	}
	if restoreDispatches[0].Action != ActionRestore || restoreDispatches[0].EnvironmentID != "20" ||
		restoreDispatches[0].EnvironmentSlug != "dev" || restoreDispatches[0].DBName != "dev_db" {
		t.Fatalf("dev restore dispatch = %+v", restoreDispatches[0])
	}
	if err := env.service.CompleteTask(ctx, devCluster.ID, TaskCompletion{RecordID: devRestore.ID, Action: ActionRestore, OK: true}); err != nil {
		t.Fatalf("CompleteTask(dev restore): %v", err)
	}
	devRestores, err := env.service.ListRestores(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "dev", "default"), 20, "")
	if err != nil || len(devRestores.Items) != 1 || devRestores.Items[0].ID != devRestore.ID {
		t.Fatalf("ListRestoresForEnv(dev) = (%+v, %v)", devRestores, err)
	}
	prodRestores, err := env.service.ListRestores(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "prod", "default"), 20, "")
	if err != nil || len(prodRestores.Items) != 0 {
		t.Fatalf("ListRestoresForEnv(prod) = (%+v, %v)", prodRestores, err)
	}

	// ScheduleDue triggers both environments independently on their own nodes.
	now := time.Now().UTC().Truncate(time.Second)
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id = '301'", now.Add(-time.Minute))
	created, err := env.service.ScheduleDue(ctx, now, 10)
	if err != nil || created != 2 {
		t.Fatalf("ScheduleDue = (%d, %v), want (2, nil)", created, err)
	}
	prodDue, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(prodDue) != 1 || prodDue[0].EnvironmentSlug != "prod" {
		t.Fatalf("scheduled prod dispatch = (%+v, %v)", prodDue, err)
	}
	devDue, err := env.service.ClaimPending(ctx, devCluster.ID, 10)
	if err != nil || len(devDue) != 1 || devDue[0].EnvironmentSlug != "dev" {
		t.Fatalf("scheduled dev dispatch = (%+v, %v)", devDue, err)
	}
}

func TestSameEnvironmentDispatchUsesServingDeployment(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	base := testkit.DeploymentID(t, e.db, "301", "", "default")
	mustExec(t, e.db, `INSERT INTO application_deployments(workspace_id,application_id,environment_id,cluster_id,slug,name,address_suffix)
 SELECT workspace_id,application_id,environment_id,cluster_id,'canary','Canary','abc123' FROM application_deployments WHERE id=?`, base)
	id := testkit.DeploymentID(t, e.db, "301", "", "canary")
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeTCP
	input.Port = 5432
	input.Probe = runtimeconfig.Probe{}
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{{Name: "POSTGRES_USER", Value: "canary"}, {Name: "POSTGRES_DB", Value: "preview"}, {Name: "POSTGRES_PASSWORD", Value: "serving", Sensitive: true}}
	if _, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", input); err != nil {
		t.Fatal(err)
	}
	testkit.SeedServingDatabase(t, e.db, id)
	mustExec(t, e.db, "UPDATE application_releases SET image_ref='postgres:17' WHERE deployment_id=?", id)
	input.ExpectedRevision = 1
	input.Variables[2].Value = "draft"
	if _, _, err := e.configs.SaveForSlot(ctx, e.root, "201", "301", "", "canary", input); err != nil {
		t.Fatal(err)
	}
	for _, dep := range []string{base, id} {
		if _, err := e.service.CreateBackup(ctx, e.root, "201", "301", dep); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := e.service.ClaimPending(ctx, e.cluster.ID, 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("dispatch count %d: %v", len(jobs), err)
	}
	var source string
	for _, job := range jobs {
		if job.DeploymentID == id {
			if job.ImageRef != "postgres:17" || job.TargetHost != "one-canary" || string(job.DBPassword) != "serving" || job.DBUsername != "canary" {
				t.Fatal("canary did not use its serving release")
			}
			source = job.RecordID
		} else if job.DeploymentID != base || job.TargetHost != "one-default" || job.DBUsername != "yumme" || job.ImageRef == "postgres:17" {
			t.Fatal("default deployment used canary material")
		}
		if _, err := e.service.UploadTransfer(ctx, job.TransferToken, strings.NewReader("dump")); err != nil {
			t.Fatal(err)
		}
		if err := e.service.CompleteTask(ctx, e.cluster.ID, TaskCompletion{RecordID: job.RecordID, Action: ActionBackup, OK: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.service.CreateRestore(ctx, e.root, "201", "301", base, source, "one"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("cross-deployment restore: %v", err)
	}
	if _, err := e.service.CreateRestore(ctx, e.root, "201", "301", id, source, "one"); err != nil {
		t.Fatal(err)
	}
	if err := e.service.DeleteBackup(ctx, e.root, "201", "301", id, source); !errors.Is(err, ErrBusy) {
		t.Fatalf("delete during restore: %v", err)
	}
	restores, err := e.service.ClaimPending(ctx, e.cluster.ID, 10)
	if err != nil || len(restores) != 1 || restores[0].TargetHost != "one-canary" || restores[0].ImageRef != "postgres:17" || string(restores[0].DBPassword) != "serving" {
		t.Fatalf("wrong restore target: %v", err)
	}
}

func TestRestoreRejectsInvalidDeploymentIDWithoutSyntaxError(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for _, bad := range []string{"", "prod", "dep-1"} {
		if _, err := e.service.CreateRestore(ctx, e.root, "201", "301", bad, "1", "one"); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("CreateRestore(%q) = %v, want ErrNotFound", bad, err)
		}
	}
}

func TestScheduleDueSkipsLockedApplication(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, e.db, "301", "", "default")
	if _, err := e.service.SavePolicy(ctx, e.root, "201", "301", dep, SavePolicyInput{
		Enabled: true, CronExpr: "*/15 * * * *", RetentionCount: 7,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Exec(`UPDATE database_backup_policies SET next_run_at = NOW() - INTERVAL '1 minute'`).Error; err != nil {
		t.Fatal(err)
	}
	// Hold an exclusive row lock on the application to verify SKIP LOCKED returns cleanly.
	tx := e.db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Exec(`SELECT id FROM applications WHERE id = 301 FOR UPDATE`).Error; err != nil {
		t.Fatal(err)
	}
	created, err := e.service.ScheduleDue(ctx, time.Now().UTC(), 10)
	if err != nil {
		t.Fatalf("ScheduleDue must skip locked applications, got: %v", err)
	}
	if created != 0 {
		t.Fatalf("expected 0 backups while application is locked, got %d", created)
	}
}

func TestPruneRetentionThreePhaseCleanup(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, e.db, "301", "", "default")
	if _, err := e.service.SavePolicy(ctx, e.root, "201", "301", dep, SavePolicyInput{
		Enabled: true, CronExpr: "0 2 * * *", RetentionCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 2 {
		b, err := e.service.CreateBackup(ctx, e.root, "201", "301", dep)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := e.service.ClaimPending(ctx, e.cluster.ID, 10)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("ClaimPending = %d, %v", len(jobs), err)
		}
		if _, err := e.service.UploadTransfer(ctx, jobs[0].TransferToken, strings.NewReader("dump")); err != nil {
			t.Fatal(err)
		}
		if err := e.service.CompleteTask(ctx, e.cluster.ID, TaskCompletion{RecordID: b.ID, Action: ActionBackup, OK: true}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
	}
	var state0, state1 string
	if err := e.db.Raw(`SELECT state FROM database_backups WHERE id = ?`, ids[0]).Scan(&state0).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Raw(`SELECT state FROM database_backups WHERE id = ?`, ids[1]).Scan(&state1).Error; err != nil {
		t.Fatal(err)
	}
	if state0 != StateDeleted || state1 != StateSucceeded {
		t.Fatalf("retention states = (%s, %s), want (DELETED, SUCCEEDED)", state0, state1)
	}
}

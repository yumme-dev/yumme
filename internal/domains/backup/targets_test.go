package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// runBackupOptions runs a full manual backup cycle with explicit create
// options and returns the dispatch, upload result and final row.
func runBackupOptions(t *testing.T, env environment, applicationID string, content []byte, input CreateBackupInput) (WorkerDispatch, UploadResult, backupRecord) {
	t.Helper()
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, applicationID, "", "default")
	view, err := env.service.CreateBackupWithOptions(ctx, env.root, "201", applicationID, dep, input)
	if err != nil {
		t.Fatalf("CreateBackupWithOptions: %v", err)
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(dispatches) != 1 || dispatches[0].RecordID != view.ID {
		t.Fatalf("ClaimPending = %+v err %v", dispatches, err)
	}
	result, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("UploadTransfer: %v", err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: view.ID, Action: ActionBackup, OK: true}); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateSucceeded {
		t.Fatalf("row = %+v (%s)", row, row.ErrorMessage)
	}
	return dispatches[0], result, row
}

func TestExternalTargetBackupLifecycle(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	seedStorageTarget(t, env.db, "401", "外部对象存储", storage.EncryptionOptional, storage.StatusActive)
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	content := []byte("external-target-payload")

	// Policy freezing the external target with encryption on.
	policy := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: false, CronExpr: DefaultCronExpr, RetentionCount: 1, StorageTargetID: "401", EncryptBackups: true})
	if policy.StorageTargetID == nil || *policy.StorageTargetID != "401" || !policy.EncryptBackups || policy.StorageTargetName != "外部对象存储" {
		t.Fatalf("policy = %+v", policy)
	}
	support, err := env.service.GetPolicy(ctx, env.root, "201", "301", dep)
	if err != nil || support.Policy == nil || support.Policy.StorageTargetName != "外部对象存储" || !support.Policy.EncryptBackups {
		t.Fatalf("GetPolicy = %+v err %v", support.Policy, err)
	}

	// Built-in alias normalization: "builtin" freezes to SQL NULL and the
	// builtin store.
	_, _, builtinRow := runBackupOptions(t, env, "301", content, CreateBackupInput{StorageTargetID: storage.BuiltinTargetID})
	if builtinRow.StorageTargetID != nil || builtinRow.IsEncrypted || builtinRow.EncryptionVersion != "" || builtinRow.CiphertextSizeBytes != 0 {
		t.Fatalf("builtin row = %+v", builtinRow)
	}
	if _, ok := env.resolver.builtin.Data(builtinRow.ObjectKey); !ok {
		t.Fatal("builtin payload missing from the builtin store")
	}
	// Manual create projects the display name through the view.
	view, err := env.service.CreateBackupWithOptions(ctx, env.root, "201", "301", dep, CreateBackupInput{})
	if err != nil || view.StorageTargetName != storage.BuiltinTargetID || view.StorageTargetID != nil {
		t.Fatalf("builtin view = %+v err %v", view, err)
	}
	page, err := env.service.ListBackups(ctx, env.root, "201", "301", dep, 20, "")
	if err != nil || len(page.Items) != 2 || page.Items[0].StorageTargetName != storage.BuiltinTargetID {
		t.Fatalf("ListBackups = %+v err %v", page, err)
	}
	// The busy slot must be free before the next run: complete the queued view.
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("ClaimPending = %+v err %v", dispatches, err)
	}
	if _, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: dispatches[0].RecordID, Action: ActionBackup, OK: true}); err != nil {
		t.Fatal(err)
	}

	// Manual run on the external target with explicit encryption: the payload
	// lands in the exact external store and the plaintext facts stay pinned.
	_, upload, row := runBackupOptions(t, env, "301", content, CreateBackupInput{StorageTargetID: "401", EncryptBackups: boolPtr(true)})
	if row.StorageTargetID == nil || *row.StorageTargetID != "401" || !row.IsEncrypted || row.EncryptionVersion != security.StreamAEADVersionV1 {
		t.Fatalf("external row = %+v", row)
	}
	stored, ok := env.resolver.external["401"].Data(row.ObjectKey)
	if !ok || bytes.Equal(stored, content) {
		t.Fatalf("external store content mismatch ok=%v equal=%v", ok, bytes.Equal(stored, content))
	}
	if row.CiphertextSizeBytes != int64(len(stored)) || row.SizeBytes != int64(len(content)) {
		t.Fatalf("size facts: plain=%d cipher=%d stored=%d", row.SizeBytes, row.CiphertextSizeBytes, len(stored))
	}
	sum := sha256.Sum256(content)
	if upload.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("upload digest = %s", upload.SHA256)
	}
	if _, ok := env.resolver.builtin.Data(row.ObjectKey); ok {
		t.Fatal("external backup leaked into the builtin store")
	}

	// The second external success pruned the older builtin success: retention
	// must resolve each pruned row's own frozen target.
	if _, ok := env.resolver.builtin.Data(builtinRow.ObjectKey); ok {
		t.Fatal("pruned builtin object survived (retention ignored the frozen target)")
	}
	var prunedRow backupRecord
	if err := env.db.First(&prunedRow, "id = ?", builtinRow.ID).Error; err != nil {
		t.Fatal(err)
	}
	if prunedRow.State != StateDeleted {
		t.Fatalf("pruned row state = %s", prunedRow.State)
	}

	// Download round-trip decrypts and verifies from the external store.
	reader, view, err := env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
	if err != nil {
		t.Fatalf("OpenUserDownload: %v", err)
	}
	downloaded, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatalf("download read: %v", err)
	}
	if !bytes.Equal(downloaded, content) || view.ID != row.ID || !view.IsEncrypted || view.StorageTargetName != "外部对象存储" || view.CiphertextSizeBytes != row.CiphertextSizeBytes {
		t.Fatalf("download view = %+v bytes = %d", view, len(downloaded))
	}

	// Delete removes the object from the exact external store.
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", dep, row.ID); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
	if _, ok := env.resolver.external["401"].Data(row.ObjectKey); ok {
		t.Fatal("object survived delete on the external store")
	}
	if env.resolver.closes == 0 {
		t.Fatal("resolved targets were never closed")
	}
}

func TestDisabledTargetRefusesWritesAllowsReads(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	seedStorageTarget(t, env.db, "403", "外部停用存储", storage.EncryptionOptional, storage.StatusActive)
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	content := []byte("disabled-target-payload")

	policy := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7, StorageTargetID: "403"})
	_, _, row := runBackupOptions(t, env, "301", content, CreateBackupInput{StorageTargetID: "403"})
	mustExec(t, env.db, "UPDATE storage_targets SET status = 'DISABLED' WHERE id = '403'")

	// New writes are refused while the target is disabled.
	if _, err := env.service.CreateBackupWithOptions(ctx, env.root, "201", "301", dep, CreateBackupInput{StorageTargetID: "403"}); !errors.Is(err, storage.ErrTargetDisabled) {
		t.Fatalf("create on disabled target = %v", err)
	}
	if _, err := env.service.SavePolicy(ctx, env.root, "201", "301", dep, SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 7, StorageTargetID: "403", ExpectedRevision: policy.Revision}); !errors.Is(err, storage.ErrTargetDisabled) {
		t.Fatalf("policy on disabled target = %v", err)
	}

	// The scheduled sweep skips the disabled target but keeps advancing.
	now := time.Now().UTC().Truncate(time.Second)
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id = '301'", now.Add(-time.Minute))
	created, err := env.service.ScheduleDue(ctx, now, 10)
	if err != nil || created != 0 {
		t.Fatalf("ScheduleDue = (%d, %v), want (0, nil)", created, err)
	}
	var policyRow policyRecord
	if err := env.db.First(&policyRow, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if policyRow.NextRunAt == nil || !policyRow.NextRunAt.After(now) {
		t.Fatalf("schedule did not advance: %+v", policyRow.NextRunAt)
	}

	// Read paths keep working: user download, restore download, deletion.
	reader, _, err := env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
	if err != nil {
		t.Fatalf("OpenUserDownload on disabled target: %v", err)
	}
	downloaded, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || !bytes.Equal(downloaded, content) {
		t.Fatalf("download = %d bytes err %v", len(downloaded), err)
	}
	restore, err := env.service.CreateRestore(ctx, env.root, "201", "301", dep, row.ID, "one")
	if err != nil {
		t.Fatalf("CreateRestore: %v", err)
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(restoreDispatches) != 1 {
		t.Fatalf("ClaimPending = %+v err %v", restoreDispatches, err)
	}
	restoreReader, _, err := env.service.OpenDownloadTransfer(ctx, restoreDispatches[0].TransferToken)
	if err != nil {
		t.Fatalf("OpenDownloadTransfer: %v", err)
	}
	restoreBytes, err := io.ReadAll(restoreReader)
	_ = restoreReader.Close()
	if err != nil || !bytes.Equal(restoreBytes, content) {
		t.Fatalf("restore download = %d bytes err %v", len(restoreBytes), err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: restore.ID, Action: ActionRestore, OK: true}); err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteBackup(ctx, env.root, "201", "301", dep, row.ID); err != nil {
		t.Fatalf("DeleteBackup on disabled target: %v", err)
	}
	if _, ok := env.resolver.external["403"].Data(row.ObjectKey); ok {
		t.Fatal("object survived delete on the disabled external store")
	}
}

func TestRequiredTargetForcesEncryption(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	seedStorageTarget(t, env.db, "404", "强制加密存储", storage.EncryptionRequired, storage.StatusActive)
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")

	// Policy with an explicit false is forced to true.
	policy := savePolicyFor(t, env, "301", SavePolicyInput{Enabled: false, CronExpr: DefaultCronExpr, RetentionCount: 90, StorageTargetID: "404", EncryptBackups: false})
	if !policy.EncryptBackups {
		t.Fatalf("REQUIRED mode did not force encryption: %+v", policy)
	}

	// Manual run without a choice encrypts; explicit false still encrypts.
	_, _, row := runBackupOptions(t, env, "301", []byte("forced-one"), CreateBackupInput{StorageTargetID: "404"})
	if !row.IsEncrypted || row.EncryptionVersion != security.StreamAEADVersionV1 {
		t.Fatalf("manual row = %+v", row)
	}
	_, _, row2 := runBackupOptions(t, env, "301", []byte("forced-two"), CreateBackupInput{StorageTargetID: "404", EncryptBackups: boolPtr(false)})
	if !row2.IsEncrypted || row2.EncryptionVersion != security.StreamAEADVersionV1 {
		t.Fatalf("manual row with explicit false = %+v", row2)
	}

	// Scheduled runs on a REQUIRED target encrypt per the policy rule.
	savePolicyFor(t, env, "301", SavePolicyInput{Enabled: true, CronExpr: DefaultCronExpr, RetentionCount: 90, StorageTargetID: "404", EncryptBackups: false, ExpectedRevision: policy.Revision})
	now := time.Now().UTC().Truncate(time.Second)
	mustExec(t, env.db, "UPDATE database_backup_policies SET next_run_at = ? WHERE application_id = '301'", now.Add(-time.Minute))
	created, err := env.service.ScheduleDue(ctx, now, 10)
	if err != nil || created != 1 {
		t.Fatalf("ScheduleDue = (%d, %v), want (1, nil)", created, err)
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("ClaimPending = %+v err %v", dispatches, err)
	}
	if _, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader([]byte("scheduled"))); err != nil {
		t.Fatal(err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: dispatches[0].RecordID, Action: ActionBackup, OK: true}); err != nil {
		t.Fatal(err)
	}
	var scheduledRow backupRecord
	if err := env.db.First(&scheduledRow, "id = ?", dispatches[0].RecordID).Error; err != nil {
		t.Fatal(err)
	}
	if !scheduledRow.IsEncrypted || scheduledRow.EncryptionVersion != security.StreamAEADVersionV1 {
		t.Fatalf("scheduled row = %+v", scheduledRow)
	}
	_ = dep
	_ = ctx
}

func TestEncryptedRoundTripSizes(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	sizes := []int{1, 100, security.StreamChunkSize, security.StreamChunkSize + 1, 2*security.StreamChunkSize + 7}
	for i, size := range sizes {
		content := bytes.Repeat([]byte{byte('a' + i)}, size)
		_, upload, row := runBackupOptions(t, env, "301", content, CreateBackupInput{EncryptBackups: boolPtr(true)})
		if !row.IsEncrypted || row.EncryptionVersion != security.StreamAEADVersionV1 || row.SizeBytes != int64(size) {
			t.Fatalf("size %d row = %+v", size, row)
		}
		sum := sha256.Sum256(content)
		if upload.SHA256 != hex.EncodeToString(sum[:]) || row.SHA256 != upload.SHA256 {
			t.Fatalf("size %d digest mismatch: %s", size, upload.SHA256)
		}
		if row.CiphertextSizeBytes <= 0 {
			t.Fatalf("size %d ciphertext size = %d", size, row.CiphertextSizeBytes)
		}
		reader, view, err := env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
		if err != nil {
			t.Fatalf("size %d open: %v", size, err)
		}
		downloaded, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("size %d download: %v", size, err)
		}
		if !bytes.Equal(downloaded, content) || view.SizeBytes != int64(size) {
			t.Fatalf("size %d round-trip mismatch: %d bytes", size, len(downloaded))
		}
	}
}

// TestEncryptedEmptyArchiveDownloadVerifies seeds a 0-byte encrypted archive
// directly (CompleteTask rejects 0-byte payloads) and proves the download
// still authenticates the empty final chunk, the trailing-bytes probe and the
// empty digest on the first Read.
func TestEncryptedEmptyArchiveDownloadVerifies(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	id, err := store.NextID(env.db, "database_backups")
	if err != nil {
		t.Fatal(err)
	}
	emptyDigest := sha256.Sum256(nil)
	objectKey := "backups/201/301/empty-" + id + ".dump"
	mustExec(t, env.db, `INSERT INTO database_backups
		(id, workspace_id, application_id, environment_id, deployment_id, cluster_id, engine, state, object_key, size_bytes, sha256, is_encrypted, encryption_version, ciphertext_size_bytes)
		VALUES (?, '201','301',?,?,?,'POSTGRES','SUCCEEDED',?,0,?,TRUE,?,?)`,
		id, defaultEnvID(t, env.db), dep, env.cluster.ID, objectKey, hex.EncodeToString(emptyDigest[:]), security.StreamAEADVersionV1, 0)
	var row backupRecord
	if err := env.db.First(&row, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	var cipher bytes.Buffer
	enc, err := security.NewStreamEncryptReader(env.box, backupStreamAAD(row.ID), bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(&cipher, enc); err != nil {
		t.Fatal(err)
	}
	env.resolver.builtin.PutRaw(row.ObjectKey, cipher.Bytes(), time.Now())

	reader, view, err := env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
	if err != nil {
		t.Fatalf("open empty archive: %v", err)
	}
	downloaded, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatalf("empty archive read: %v", err)
	}
	if len(downloaded) != 0 || view.SizeBytes != 0 || !view.IsEncrypted {
		t.Fatalf("empty archive view = %+v bytes = %d", view, len(downloaded))
	}

	// Corrupting the empty stream fails closed on the first Read.
	env.resolver.builtin.PutRaw(row.ObjectKey, append(cipher.Bytes(), 1), time.Now())
	reader, _, err = env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(reader)
	_ = reader.Close()
	if !errors.Is(err, security.ErrStreamCorrupt) {
		t.Fatalf("corrupt empty archive = %v, want ErrStreamCorrupt", err)
	}
}

func TestCorruptEncryptedArchiveFailsClosed(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	content := bytes.Repeat([]byte("corrupt-me"), 8000) // 80 KB: multi-chunk
	_, _, row := runBackupOptions(t, env, "301", content, CreateBackupInput{EncryptBackups: boolPtr(true)})

	pristine, ok := env.resolver.builtin.Data(row.ObjectKey)
	if !ok {
		t.Fatal("object missing")
	}
	cases := map[string]func([]byte) []byte{
		"bit-flip":      func(data []byte) []byte { clone := bytes.Clone(data); clone[100] ^= 0xFF; return clone },
		"truncated":     func(data []byte) []byte { return data[:len(data)-5] },
		"trailing":      func(data []byte) []byte { return append(bytes.Clone(data), 1, 2, 3) },
		"header-flip":   func(data []byte) []byte { clone := bytes.Clone(data); clone[3] ^= 0x01; return clone },
		"late-flip":     func(data []byte) []byte { clone := bytes.Clone(data); clone[70000] ^= 0xFF; return clone },
		"whole-dropped": func(data []byte) []byte { return nil },
	}
	for name, mutate := range cases {
		env.resolver.builtin.PutRaw(row.ObjectKey, mutate(pristine), time.Now())
		reader, _, err := env.service.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
		if err != nil {
			t.Fatalf("%s: open: %v", name, err)
		}
		_, err = io.ReadAll(reader)
		_ = reader.Close()
		if !errors.Is(err, security.ErrStreamCorrupt) {
			t.Fatalf("%s: read err = %v, want ErrStreamCorrupt", name, err)
		}
		env.resolver.builtin.PutRaw(row.ObjectKey, pristine, time.Now())
	}

	// A wrong instance key fails closed: the same ciphertext decrypts under a
	// different master key only into an authentication failure.
	wrongBox, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	wrongService, err := NewService(Config{DB: env.db, Access: env.access, Catalog: env.catalog, RuntimeConfigs: env.configs, Store: env.memory, Box: wrongBox, StorageTargets: env.resolver, FrozenReleaseEnvs: env.frozen})
	if err != nil {
		t.Fatal(err)
	}
	reader, _, err := wrongService.OpenUserDownload(ctx, env.root, "201", "301", dep, row.ID)
	if err != nil {
		t.Fatalf("wrong-key open: %v", err)
	}
	_, err = io.ReadAll(reader)
	_ = reader.Close()
	if !errors.Is(err, security.ErrStreamCorrupt) {
		t.Fatalf("wrong-key read err = %v, want ErrStreamCorrupt", err)
	}
}

func TestCompleteTaskNeverOverwritesProxyFacts(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	content := []byte("authoritative-payload")

	// A claimed-but-never-uploaded backup cannot complete: the proxy facts
	// are missing and worker-supplied values never substitute for them.
	fresh := queueBackup(t, env, "301")
	if _, err := env.service.ClaimPending(ctx, env.cluster.ID, 10); err != nil {
		t.Fatal(err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: fresh.ID, Action: ActionBackup, OK: true, SizeBytes: 5, SHA256: "aaaa"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("unpinned completion = %v", err)
	}
	var freshRow backupRecord
	if err := env.db.First(&freshRow, "id = ?", fresh.ID).Error; err != nil {
		t.Fatal(err)
	}
	if freshRow.State != StateRunning || freshRow.SizeBytes != 0 || freshRow.SHA256 != "" {
		t.Fatalf("unpinned row mutated: %+v", freshRow)
	}
	// Free the busy slot via the regular failure path.
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: fresh.ID, Action: ActionBackup, OK: false, Message: "failed"}); err != nil {
		t.Fatal(err)
	}

	// Upload, then try to spoof size and digest at completion time.
	view := queueBackup(t, env, "301")
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("ClaimPending = %+v err %v", dispatches, err)
	}
	result, err := env.service.UploadTransfer(ctx, dispatches[0].TransferToken, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: view.ID, Action: ActionBackup, OK: true, SizeBytes: result.SizeBytes + 1, SHA256: result.SHA256}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("spoofed size = %v", err)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateRunning || row.SizeBytes != result.SizeBytes {
		t.Fatalf("spoofed size mutated the row: %+v", row)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: view.ID, Action: ActionBackup, OK: true, SizeBytes: result.SizeBytes, SHA256: "deadbeef"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("spoofed digest = %v", err)
	}
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateRunning || row.SHA256 != result.SHA256 {
		t.Fatalf("spoofed digest mutated the row: %+v", row)
	}

	// Matching confirmation succeeds and keeps the pinned facts untouched.
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: view.ID, Action: ActionBackup, OK: true, SizeBytes: result.SizeBytes, SHA256: result.SHA256}); err != nil {
		t.Fatalf("matching completion = %v", err)
	}
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateSucceeded || row.SizeBytes != result.SizeBytes || row.SHA256 != result.SHA256 {
		t.Fatalf("completed row = %+v", row)
	}
}

func TestFrozenReleaseEnvFailClosed(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	seedNotificationChannel(t, env.db, "ops", notification.EventBackupFailed)
	countFailed := func(t *testing.T, backupID string) int64 {
		t.Helper()
		var n int64
		if err := env.db.Table("notification_deliveries").
			Where("event_type = ? AND dedup_key = ?", notification.EventBackupFailed, "backup:"+backupID+":failed").
			Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Nil FrozenReleaseEnvs: every claim fails closed with zero dynamic
	// fallback to the current variable state.
	noFrozen, err := NewService(Config{DB: env.db, Access: env.access, Catalog: env.catalog, RuntimeConfigs: env.configs, Store: env.memory, Box: env.box, StorageTargets: env.resolver})
	if err != nil {
		t.Fatal(err)
	}
	view := queueBackup(t, env, "301")
	dispatches, err := noFrozen.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 0 {
		t.Fatalf("dispatches without frozen envs = %+v", dispatches)
	}
	var row backupRecord
	if err := env.db.First(&row, "id = ?", view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateFailed || !bytes.Contains([]byte(row.ErrorMessage), []byte("冻结发布环境读取器不可用")) {
		t.Fatalf("nil-reader row = %+v (%s)", row.State, row.ErrorMessage)
	}
	if n := countFailed(t, view.ID); n != 1 {
		t.Fatalf("failClaimed outbox rows = %d, want 1", n)
	}

	// A broken frozen snapshot fails the claim with the reader's error — the
	// dynamic materialization path is never consulted.
	second := queueBackup(t, env, "301")
	env.frozen.broken[servingReleaseID(t, env.db, dep)] = true
	callsBefore := env.frozen.calls
	dispatches, err = env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	if len(dispatches) != 0 {
		t.Fatalf("dispatches with broken snapshot = %+v", dispatches)
	}
	if env.frozen.calls == callsBefore {
		t.Fatal("frozen reader was not consulted")
	}
	var brokenRow backupRecord // fresh dest: GORM would reuse row's primary key as an extra condition
	if err := env.db.First(&brokenRow, "id = ?", second.ID).Error; err != nil {
		t.Fatal(err)
	}
	if brokenRow.State != StateFailed || !bytes.Contains([]byte(brokenRow.ErrorMessage), []byte("冻结环境快照缺失")) {
		t.Fatalf("broken-snapshot row = %s (%s)", brokenRow.State, brokenRow.ErrorMessage)
	}
	if n := countFailed(t, second.ID); n != 1 {
		t.Fatalf("broken-snapshot outbox rows = %d, want 1", n)
	}
}

func TestBackupOutboxNotifications(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	dep := testkit.DeploymentID(t, env.db, "301", "", "default")
	seedNotificationChannel(t, env.db, "ops", notification.EventBackupSucceeded, notification.EventBackupFailed)
	count := func(t *testing.T, eventType, dedup string) int64 {
		t.Helper()
		var n int64
		if err := env.db.Table("notification_deliveries").
			Where("event_type = ? AND dedup_key = ?", eventType, dedup).
			Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Success emits exactly one BACKUP_SUCCEEDED delivery; the idempotent
	// replay enqueues nothing.
	_, _, row := runBackupOptions(t, env, "301", []byte("notify-me"), CreateBackupInput{})
	if n := count(t, notification.EventBackupSucceeded, "backup:"+row.ID+":succeeded"); n != 1 {
		t.Fatalf("succeeded deliveries = %d, want 1", n)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: row.ID, Action: ActionBackup, OK: true}); err != nil {
		t.Fatalf("idempotent completion = %v", err)
	}
	if n := count(t, notification.EventBackupSucceeded, "backup:"+row.ID+":succeeded"); n != 1 {
		t.Fatalf("replayed deliveries = %d, want 1", n)
	}

	// A worker-reported failure emits BACKUP_FAILED in the same transaction.
	failed := queueBackup(t, env, "301")
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 10)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("ClaimPending = %+v err %v", dispatches, err)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, TaskCompletion{RecordID: failed.ID, Action: ActionBackup, OK: false, Message: "dump 失败"}); err != nil {
		t.Fatalf("failed completion = %v", err)
	}
	if n := count(t, notification.EventBackupFailed, "backup:"+failed.ID+":failed"); n != 1 {
		t.Fatalf("failed deliveries = %d, want 1", n)
	}

	// ReconcileStale locks stale RUNNING backups, fails them and enqueues the
	// failure event in the same transaction.
	now := time.Now().UTC()
	staleDep := testkit.DeploymentID(t, env.db, "304", "", "default")
	mustExec(t, env.db, `INSERT INTO database_backups
		(workspace_id, application_id, environment_id, deployment_id, cluster_id, engine, state, object_key, started_at)
		VALUES ('201','304',?,?,?,'POSTGRES','RUNNING','backups/201/304/stale.dump',?)`,
		defaultEnvID(t, env.db), staleDep, env.cluster.ID, now.Add(-StaleTaskTimeout-time.Minute))
	var staleRow backupRecord
	if err := env.db.Where("object_key = ?", "backups/201/304/stale.dump").First(&staleRow).Error; err != nil {
		t.Fatal(err)
	}
	marked, err := env.service.ReconcileStale(ctx, now)
	if err != nil || marked != 1 {
		t.Fatalf("ReconcileStale = (%d, %v), want (1, nil)", marked, err)
	}
	if err := env.db.First(&staleRow, "id = ?", staleRow.ID).Error; err != nil {
		t.Fatal(err)
	}
	if staleRow.State != StateFailed || staleRow.ErrorMessage != "任务执行超时" || staleRow.FinishedAt == nil {
		t.Fatalf("stale row = %+v", staleRow)
	}
	if n := count(t, notification.EventBackupFailed, "backup:"+staleRow.ID+":failed"); n != 1 {
		t.Fatalf("stale deliveries = %d, want 1", n)
	}
	// A re-run finds nothing stale and never duplicates deliveries.
	marked, err = env.service.ReconcileStale(ctx, now)
	if err != nil || marked != 0 {
		t.Fatalf("second ReconcileStale = (%d, %v)", marked, err)
	}
	if n := count(t, notification.EventBackupFailed, "backup:"+staleRow.ID+":failed"); n != 1 {
		t.Fatalf("stale deliveries duplicated = %d", n)
	}
	_ = dep
}

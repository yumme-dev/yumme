package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// fakeFrozenEnvs stands in for *runtimeconfig.Service.ReadFrozenReleaseEnv
// (the real implementation lands with the shared-vars worker): it resolves the
// frozen release coordinates and materializes the same confirmed revision the
// legacy dynamic path used. `broken` simulates missing or unreadable snapshots
// and `calls` counts invocations for fail-closed assertions.
type fakeFrozenEnvs struct {
	configs *runtimeconfigdomain.Service
	broken  map[string]bool
	calls   int
}

func newFakeFrozenEnvs(configs *runtimeconfigdomain.Service) *fakeFrozenEnvs {
	return &fakeFrozenEnvs{configs: configs, broken: map[string]bool{}}
}

// ReadFrozenReleaseEnv materializes the environment frozen into one release.
func (f *fakeFrozenEnvs) ReadFrozenReleaseEnv(tx *gorm.DB, releaseID int64) (runtimeconfig.Materialized, error) {
	f.calls++
	id := strconv.FormatInt(releaseID, 10)
	if f.broken[id] {
		return runtimeconfig.Materialized{}, fmt.Errorf("发布 %s 的冻结环境快照缺失", id)
	}
	var release struct {
		WorkspaceID           string
		ApplicationID         string
		EnvironmentID         string
		DeploymentID          string
		RuntimeConfigRevision int64
	}
	if err := tx.Table("application_releases").
		Select("workspace_id, application_id, environment_id, deployment_id, runtime_config_revision").
		Where("id = ?", id).Take(&release).Error; err != nil {
		return runtimeconfig.Materialized{}, fmt.Errorf("加载发布失败: %w", err)
	}
	var deployment struct {
		Slug string
	}
	if err := tx.Table("application_deployments").Select("slug").Where("id = ?", release.DeploymentID).Take(&deployment).Error; err != nil {
		return runtimeconfig.Materialized{}, fmt.Errorf("加载部署失败: %w", err)
	}
	return f.configs.MaterializeForDeploymentSlot(tx, release.WorkspaceID, release.ApplicationID, release.EnvironmentID, deployment.Slug, release.RuntimeConfigRevision)
}

// fakeStorageResolver hands out one in-memory store per target and simulates
// the storage.Service semantics: writes refuse DISABLED targets while reads
// (restore, download, delete, retention) keep working. `closes` counts
// ResolvedTarget.Close invocations so lifecycle leaks become observable.
type fakeStorageResolver struct {
	builtin  *testkit.MemoryObjectStore
	external map[string]*testkit.MemoryObjectStore
	disabled map[string]bool
	closes   int
}

func newFakeStorageResolver() *fakeStorageResolver {
	return &fakeStorageResolver{
		builtin:  testkit.NewMemoryObjectStore(),
		external: map[string]*testkit.MemoryObjectStore{},
		disabled: map[string]bool{},
	}
}

func (r *fakeStorageResolver) storeFor(targetID *string) *testkit.MemoryObjectStore {
	if targetID == nil {
		return r.builtin
	}
	m, ok := r.external[*targetID]
	if !ok {
		m = testkit.NewMemoryObjectStore()
		r.external[*targetID] = m
	}
	return m
}

func (r *fakeStorageResolver) resolve(targetID *string, forWrite bool) (storage.ResolvedTarget, error) {
	id := storage.BuiltinTargetID
	if targetID != nil {
		id = *targetID
	}
	if forWrite && targetID != nil && r.disabled[id] {
		return storage.ResolvedTarget{}, fmt.Errorf("%w: %s", storage.ErrTargetDisabled, id)
	}
	return storage.ResolvedTarget{
		ID: id, Name: id, IsBuiltin: targetID == nil,
		Store: r.storeFor(targetID),
		Close: func() { r.closes++ },
	}, nil
}

// ResolveForWrite refuses DISABLED external targets.
func (r *fakeStorageResolver) ResolveForWrite(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID, true)
}

// ResolveForRead keeps DISABLED external targets usable (history, restore,
// cleanup stay possible).
func (r *fakeStorageResolver) ResolveForRead(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID, false)
}

// placeholderCiphertext satisfies the 48-char ENC(v1.…) CHECK constraints in
// the schema; tests never decrypt it.
func placeholderCiphertext() string {
	return "ENC(v1." + strings.Repeat("A", 40) + ")"
}

// seedStorageTarget inserts one storage_targets row with placeholder
// credentials (the backup domain reads only name/mode/status facts).
func seedStorageTarget(t *testing.T, db *gorm.DB, id, name, encryptionMode, status string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO storage_targets (id, name, provider, endpoint, bucket, encrypted_credentials, encryption_mode, status)
VALUES (?, ?, 'S3', 'https://s3.example.com', 'bucket-one', ?, ?, ?)`, id, name, placeholderCiphertext(), encryptionMode, status)
}

// seedNotificationChannel inserts one enabled channel subscribed to the given
// events so notification.EnqueueInTx produces delivery rows.
func seedNotificationChannel(t *testing.T, db *gorm.DB, name string, events ...string) {
	t.Helper()
	eventsJSON, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO notification_channels (name, channel_type, enabled, scope_mode, events, workspace_ids, encrypted_config)
VALUES (?, 'WEBHOOK', TRUE, 'ALL_WORKSPACES', ?::jsonb, '[]'::jsonb, ?)`, name, string(eventsJSON), placeholderCiphertext())
}

// servingReleaseID returns the serving release id seeded for one deployment.
func servingReleaseID(t *testing.T, db *gorm.DB, deploymentID string) string {
	t.Helper()
	var id string
	if err := db.Table("application_runtime_states").Select("serving_release_id").
		Where("deployment_id = ?", deploymentID).Take(&id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

func boolPtr(v bool) *bool { return &v }

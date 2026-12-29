package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/migrations"
	"gorm.io/gorm"
)

func TestSchemaUsesBigintIdentityAndNoForeignKeys(t *testing.T) {
	db := testkit.OpenDatabase(t)
	var invalid []string
	if err := db.Raw(`
		SELECT t.table_name
		FROM information_schema.tables t
		WHERE t.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
		AND NOT EXISTS (
			SELECT 1 FROM information_schema.columns c
			JOIN information_schema.key_column_usage k
			  ON k.table_schema = c.table_schema AND k.table_name = c.table_name AND k.column_name = c.column_name
			JOIN information_schema.table_constraints tc
			  ON tc.constraint_schema = k.constraint_schema AND tc.constraint_name = k.constraint_name
			  AND tc.table_name = k.table_name AND tc.constraint_type = 'PRIMARY KEY'
			WHERE c.table_schema = t.table_schema AND c.table_name = t.table_name
			AND c.column_name = 'id' AND c.data_type = 'bigint' AND c.is_identity = 'YES'
			AND NOT EXISTS (
				SELECT 1 FROM information_schema.key_column_usage sibling
				WHERE sibling.constraint_schema = k.constraint_schema AND sibling.constraint_name = k.constraint_name
				AND sibling.table_name = k.table_name AND sibling.column_name <> k.column_name
			)
		) ORDER BY t.table_name`).Scan(&invalid).Error; err != nil {
		t.Fatal(err)
	}
	if len(invalid) > 0 {
		t.Errorf("tables without a single-column BIGINT identity primary key: %v", invalid)
	}

	var foreignKeys int
	if err := db.Raw(`SELECT count(*) FROM information_schema.table_constraints
		WHERE table_schema = current_schema() AND constraint_type = 'FOREIGN KEY'`).Scan(&foreignKeys).Error; err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 0 {
		t.Errorf("database foreign key count = %d, want 0", foreignKeys)
	}

	// Smoke test: the database must assign increasing BIGINT ids on insert.
	var ids []int64
	if err := db.Raw(`INSERT INTO workspaces (name, slug) VALUES ('Smoke Check', 'smoke-check'), ('Smoke Check Two', 'smoke-check-two') RETURNING id`).Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] < 1 || ids[1] <= ids[0] {
		t.Errorf("database-assigned ids = %v, want two increasing positive integers", ids)
	}
}

func TestMigrationVersionIsOne(t *testing.T) {
	db := testkit.OpenDatabase(t)
	var maxVersion int64
	if err := db.Raw(`SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&maxVersion).Error; err != nil {
		t.Fatal(err)
	}
	if maxVersion != 1 {
		t.Errorf("goose max applied version = %d, want 1 (01_init.sql is the single consolidated dev baseline)", maxVersion)
	}
}

// TestNewBaselineTableSet asserts that the migrated schema contains exactly the
// 43 business tables of the new baseline (excluding goose_db_version) and none
// of the legacy or removed tables.
func TestNewBaselineTableSet(t *testing.T) {
	db := testkit.OpenDatabase(t)

	want := []string{
		// Identity & Auth (10).
		"users", "access_tokens", "one_time_tokens", "idempotency_keys",
		"oauth_clients", "oauth_grants", "oauth_sessions", "oidc_providers",
		"oidc_identity_bindings", "user_totp_credentials",
		// Audit & Instance Settings (2).
		"audit_events", "settings",
		// Workspaces & Applications (6).
		"workspaces", "workspace_members", "applications", "application_members",
		"application_cleanup_jobs", "shared_variables",
		// Clusters & Registries (3).
		"clusters", "registries", "worker_certificates",
		// Source, Git & Builds (6).
		"source_snapshots", "application_git_sources", "build_config_revisions",
		"application_build_secrets", "builds", "build_attempts",
		// Runtime Config, Releases & Operations (5).
		"runtime_config_revisions", "application_releases", "application_domain_claims",
		"deployment_operations", "application_runtime_states",
		// Deployment Environments (4).
		"environments", "environment_clusters", "application_environments", "application_deployments",
		// Template Catalog (1).
		"catalog_templates",
		// Database Backup, Restore & Storage Targets (4).
		"database_backup_policies", "database_backups", "database_restores", "storage_targets",
		// Notification Center (2).
		"notification_channels", "notification_deliveries",
	}
	slices.Sort(want)

	var got []string
	if err := db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' AND table_name <> 'goose_db_version'
		ORDER BY table_name`).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("baseline table set = %v, want exactly %d tables: %v", got, len(want), want)
	}

	removed := []string{
		"execution_nodes",
		"invitations", "managed_databases", "workers", "commands", "instance_data_keys",
		"workspace_allocations", "node_qualifications", "registry_credential_versions",
		"instance_execution_policies", "worker_credential_events", "source_uploads",
		"source_build_grants", "build_artifacts", "build_events", "build_log_chunks",
		"application_placements", "deployment_probe_evidence", "runtime_observations",
		"runtime_log_chunks", "runtime_metric_samples", "oauth_requests", "oidc_login_requests",
		"oauth_client_assertions", "password_resets", "worker_registration_tokens",
		"application_build_secret_versions", "build_secret_references",
	}
	for _, table := range removed {
		var exists bool
		if err := db.Raw(`SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists).Error; err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Errorf("legacy table %s still exists, want it removed from the baseline", table)
		}
	}
}

// TestIndexAndUniqueNamingConventions validates the idx_/uk_ naming contract in
// current_schema(): unique constraints and unique indexes start with uk_,
// non-unique indexes start with idx_, primary keys keep <table>_pkey, and no
// redundant composite unique constraint ends with ", id)".
func TestIndexAndUniqueNamingConventions(t *testing.T) {
	db := testkit.OpenDatabase(t)

	var badUniqueConstraints []string
	if err := db.Raw(`SELECT c.conname
		FROM pg_constraint c
		JOIN pg_class r ON r.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE n.nspname = current_schema() AND c.contype = 'u' AND c.conname NOT LIKE 'uk\_%'
		ORDER BY c.conname`).Scan(&badUniqueConstraints).Error; err != nil {
		t.Fatal(err)
	}
	if len(badUniqueConstraints) > 0 {
		t.Errorf("unique constraints not starting with uk_: %v", badUniqueConstraints)
	}

	var badUniqueIndexes []string
	if err := db.Raw(`SELECT i.relname
		FROM pg_index x
		JOIN pg_class i ON i.oid = x.indexrelid
		JOIN pg_class r ON r.oid = x.indrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE n.nspname = current_schema() AND x.indisunique AND NOT x.indisprimary AND i.relname NOT LIKE 'uk\_%'
		ORDER BY i.relname`).Scan(&badUniqueIndexes).Error; err != nil {
		t.Fatal(err)
	}
	if len(badUniqueIndexes) > 0 {
		t.Errorf("unique indexes not starting with uk_: %v", badUniqueIndexes)
	}

	var badIndexes []string
	if err := db.Raw(`SELECT i.relname
		FROM pg_index x
		JOIN pg_class i ON i.oid = x.indexrelid
		JOIN pg_class r ON r.oid = x.indrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE n.nspname = current_schema() AND NOT x.indisunique AND i.relname NOT LIKE 'idx\_%'
		ORDER BY i.relname`).Scan(&badIndexes).Error; err != nil {
		t.Fatal(err)
	}
	if len(badIndexes) > 0 {
		t.Errorf("non-unique indexes not starting with idx_: %v", badIndexes)
	}

	var redundantComposites []string
	if err := db.Raw(`SELECT c.conname
		FROM pg_constraint c
		JOIN pg_class r ON r.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE n.nspname = current_schema() AND c.contype = 'u'
		AND pg_get_constraintdef(c.oid) LIKE '%, id)'
		ORDER BY c.conname`).Scan(&redundantComposites).Error; err != nil {
		t.Fatal(err)
	}
	if len(redundantComposites) > 0 {
		t.Errorf("redundant composite unique constraints ending in ', id)': %v", redundantComposites)
	}

	// Shared-contract names that must exist in the baseline.
	contractNames := []string{
		// Unique constraints and partial unique indexes (uk_).
		"uk_users_username", "uk_users_email", "uk_applications_reserved_name",
		"uk_clusters_worker_id", "uk_worker_certificates_one_live_per_cluster",
		"uk_environment_clusters_pair", "uk_environment_clusters_default",
		"uk_application_deployments_key", "idx_application_deployments_ws_app_env",
		"idx_application_deployments_env_cluster",
		"uk_deployment_operations_one_active",
		"uk_deployment_operations_one_recovery", "uk_application_domain_claims_default",
		"uk_one_time_tokens_token_hash", "uk_idempotency_keys_business_key",
		"uk_settings_scope_key", "uk_build_attempts_application_occupied",
		// Non-unique indexes (idx_).
		"idx_access_tokens_user_created", "idx_one_time_tokens_target",
		"idx_one_time_tokens_expiry", "idx_worker_certificates_cluster",
		"idx_environment_clusters_cluster", "idx_builds_queue",
		"idx_builds_active", "idx_builds_cluster_active", "idx_builds_verifying",
		"idx_builds_autodeploy", "idx_builds_source_snapshot",
		"idx_build_attempts_cluster_occupancy",
		"idx_application_releases_build", "idx_application_runtime_states_cluster",
		"idx_runtime_states_stale",
	}
	for _, name := range contractNames {
		var exists bool
		if err := db.Raw(`SELECT EXISTS (
			SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?)`, name).Scan(&exists).Error; err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("contract-mandated index %s is missing", name)
		}
	}
}

// TestEncryptedColumnsUseTextNotBytea verifies that every encrypted_* column is
// stored as TEXT (ENC(v1.…)/ENC(v2.…)) with no BYTEA leftovers.
func TestEncryptedColumnsUseTextNotBytea(t *testing.T) {
	db := testkit.OpenDatabase(t)

	var bad []string
	if err := db.Raw(`SELECT table_name || '.' || column_name
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name LIKE 'encrypted%'
		AND data_type <> 'text'`).Scan(&bad).Error; err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("encrypted columns not stored as TEXT: %v", bad)
	}

	var total int64
	if err := db.Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name LIKE 'encrypted%'`).Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	// Reversible AES-256-GCM ENC(v1.…): oidc_providers, registries,
	// application_git_sources (x2), application_build_secrets,
	// notification_channels, storage_targets, shared_variables,
	// user_totp_credentials, application_releases.
	// Plus the deterministic-searchable ENC(v2.…) users.email/users.phone pair,
	// which does not start with 'encrypted' and is not counted here.
	if total != 10 {
		t.Errorf("encrypted_* column count = %d, want 10", total)
	}
}

func TestCheckConstraintsUsers(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// A normal user is accepted and defaults to ACTIVE with a NULL password hash.
	var status string
	var passwordHash sql.NullString
	if err := db.Raw(`INSERT INTO users (username) VALUES ('alice') RETURNING status, password_hash`).Row().Scan(&status, &passwordHash); err != nil {
		t.Fatalf("default user must be accepted: %v", err)
	}
	if status != "ACTIVE" || passwordHash.Valid {
		t.Errorf("default status/password_hash = %q/%v, want ACTIVE/NULL", status, passwordHash)
	}
	// Provisioned accounts may carry an Argon2id hash; activation-pending or
	// OIDC-only accounts keep NULL.
	expectAccepted(t, db, "user with a password hash",
		`INSERT INTO users (username, password_hash) VALUES ('bob', 'argon2id$example')`)
	expectAccepted(t, db, "user with a NULL password hash",
		`INSERT INTO users (username, password_hash) VALUES ('carol', NULL)`)

	// Username normalization and non-empty rules.
	expectRejected(t, db, codeCheckViolation, "empty username",
		`INSERT INTO users (username) VALUES ('')`)
	expectRejected(t, db, codeCheckViolation, "uppercase username",
		`INSERT INTO users (username) VALUES ('Alice')`)
	expectRejected(t, db, codeCheckViolation, "empty password hash",
		`INSERT INTO users (username, password_hash) VALUES ('dave', '')`)

	// Contact fields must be ENC(v2.…)-formatted ciphertext of bounded length.
	expectAccepted(t, db, "user with encrypted email and phone",
		`INSERT INTO users (username, email, phone) VALUES ('erin', ?, ?)`, encV2Fixture(), encV2Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext email",
		`INSERT INTO users (username, email) VALUES ('frank', 'frank@example.com')`)
	expectRejected(t, db, codeCheckViolation, "v1-format email",
		`INSERT INTO users (username, email) VALUES ('grace', ?)`, encV1Fixture())

	// Deterministic SIV ciphertext keeps emails searchable; duplicates are
	// rejected by uk_users_email.
	expectRejected(t, db, codeUniqueViolation, "duplicate encrypted email",
		`INSERT INTO users (username, email) VALUES ('heidi', ?)`, encV2Fixture())

	// Status and auth_version allowlists.
	expectRejected(t, db, codeCheckViolation, "unknown status",
		`INSERT INTO users (username, status) VALUES ('ivan', 'BROKEN')`)
	expectRejected(t, db, codeCheckViolation, "auth_version below one",
		`INSERT INTO users (username, auth_version) VALUES ('judy', 0)`)
}

func TestCheckConstraintsOneTimeTokens(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// All three purposes are accepted with a future expiry.
	for i, purpose := range []string{"USER_ACTIVATE", "PASSWORD_RESET", "WORKER_REGISTER"} {
		expectAccepted(t, db, "purpose "+purpose,
			`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at)
			 VALUES (?, ?, ?, now() + interval '1 hour')`, purpose, i+1, hexOf(i+1, 64))
	}

	expectRejected(t, db, codeCheckViolation, "unknown purpose",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at)
		 VALUES ('LOGIN', 1, ?, now() + interval '1 hour')`, hexOf(100, 64))
	expectRejected(t, db, codeCheckViolation, "non-hex token hash",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at)
		 VALUES ('USER_ACTIVATE', 1, ?, now() + interval '1 hour')`, strings.Repeat("g", 64))
	expectRejected(t, db, codeCheckViolation, "non-positive target",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at)
		 VALUES ('USER_ACTIVATE', 0, ?, now() + interval '1 hour')`, hexOf(101, 64))
	expectRejected(t, db, codeCheckViolation, "expiry in the past",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at)
		 VALUES ('USER_ACTIVATE', 1, ?, now() - interval '1 hour')`, hexOf(102, 64))

	// Consumed and revoked are individually fine, but never both at once.
	expectAccepted(t, db, "consumed token",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at, consumed_at)
		 VALUES ('USER_ACTIVATE', 9, ?, now() + interval '1 hour', now())`, hexOf(103, 64))
	expectAccepted(t, db, "revoked token",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at, revoked_at)
		 VALUES ('PASSWORD_RESET', 9, ?, now() + interval '1 hour', now())`, hexOf(104, 64))
	expectRejected(t, db, codeCheckViolation, "token both consumed and revoked",
		`INSERT INTO one_time_tokens (purpose, target_id, token_hash, expires_at, consumed_at, revoked_at)
		 VALUES ('WORKER_REGISTER', 9, ?, now() + interval '1 hour', now(), now())`, hexOf(105, 64))
}

func TestCheckConstraintsIdempotencyKeys(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Instance-level keys default workspace_id to 0 so the business key stays deterministic.
	var workspaceID int64
	if err := db.Raw(`INSERT INTO idempotency_keys (actor_id, action, key, fingerprint, result_id, expires_at)
		VALUES (1, 'deploy.create', 'order-1', ?, 42, now() + interval '1 hour')
		RETURNING workspace_id`, hexOf(1, 64)).Row().Scan(&workspaceID); err != nil {
		t.Fatalf("instance-level idempotency key must be accepted: %v", err)
	}
	if workspaceID != 0 {
		t.Errorf("default workspace_id = %d, want 0", workspaceID)
	}
	// Replaying the same business key is rejected by the deterministic UNIQUE.
	expectRejected(t, db, codeUniqueViolation, "duplicate instance-level business key",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (0, 1, 'deploy.create', 'order-1', ?, 43, now() + interval '1 hour')`, hexOf(1, 64))
	// The same key in another workspace does not collide.
	expectAccepted(t, db, "same key in another workspace",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, 'deploy.create', 'order-1', ?, 44, now() + interval '1 hour')`, hexOf(2, 64))

	expectRejected(t, db, codeCheckViolation, "negative workspace id",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (-1, 1, 'deploy.create', 'order-2', ?, 45, now() + interval '1 hour')`, hexOf(3, 64))
	expectRejected(t, db, codeCheckViolation, "empty action",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, '', 'order-3', ?, 46, now() + interval '1 hour')`, hexOf(4, 64))
	expectRejected(t, db, codeCheckViolation, "blank key",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, 'deploy.create', '   ', ?, 47, now() + interval '1 hour')`, hexOf(5, 64))
	expectRejected(t, db, codeCheckViolation, "non-hex fingerprint",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, 'deploy.create', 'order-4', ?, 48, now() + interval '1 hour')`, strings.Repeat("z", 64))
	expectRejected(t, db, codeCheckViolation, "non-positive result id",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, 'deploy.create', 'order-5', ?, 0, now() + interval '1 hour')`, hexOf(6, 64))
	expectRejected(t, db, codeCheckViolation, "expiry before creation",
		`INSERT INTO idempotency_keys (workspace_id, actor_id, action, key, fingerprint, result_id, expires_at)
		 VALUES (1, 1, 'deploy.create', 'order-6', ?, 49, now() - interval '1 hour')`, hexOf(7, 64))
}

func TestCheckConstraintsOidcProvidersAndInstanceSettings(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// OIDC providers accept both schemes for private clusters, reject the rest.
	expectAccepted(t, db, "https OIDC provider",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('corp', 'Corp SSO', 'https://idp.example.com', 'client-123', ?)`, encV1Fixture())
	expectAccepted(t, db, "http OIDC provider for private clusters",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('local', 'Local SSO', 'http://idp.internal:8080', 'client-456', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "issuer without a supported scheme",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('bad', 'Bad SSO', 'idp.example.com', 'client-789', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "uppercase provider name",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('Corp', 'Corp SSO', 'https://corp.example.com', 'client-abc', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext client secret",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('plain', 'Plain SSO', 'https://plain.example.com', 'client-plain', 's3cret')`)
	expectRejected(t, db, codeUniqueViolation, "duplicate issuer",
		`INSERT INTO oidc_providers (name, display_name, issuer, client_id, encrypted_client_secret)
		 VALUES ('corp-two', 'Corp SSO Two', 'https://idp.example.com', 'client-dup', ?)`, encV1Fixture())

	expectAccepted(t, db, "audit retention row", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'audit.retention_days','90')`)
	expectAccepted(t, db, "oauth enabled row", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')`)
	expectAccepted(t, db, "oauth offline cap row", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_offline_max_days','14')`)
	expectAccepted(t, db, "workspace override row 1", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('WORKSPACE',1,'audit.retention_days','30')`)
	expectAccepted(t, db, "workspace override row 2", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('WORKSPACE',2,'audit.retention_days','14')`)
	expectRejected(t, db, codeUniqueViolation, "duplicate instance setting key", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'audit.retention_days','31')`)
	expectRejected(t, db, codeUniqueViolation, "duplicate workspace setting key", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('WORKSPACE',1,'audit.retention_days','7')`)
	expectRejected(t, db, codeCheckViolation, "invalid scope type", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('GLOBAL',0,'extra.key','1')`)
	expectRejected(t, db, codeCheckViolation, "instance scope with non-zero id", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',1,'extra.key','1')`)
	expectRejected(t, db, codeCheckViolation, "workspace scope with zero id", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('WORKSPACE',0,'extra.key','1')`)
	expectRejected(t, db, codeCheckViolation, "workspace scope with negative id", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('WORKSPACE',-1,'extra.key','1')`)
	expectRejected(t, db, codeCheckViolation, "empty setting key", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'','30')`)
	expectRejected(t, db, codeCheckViolation, "overlong setting key", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,repeat('k',129),'30')`)
	expectRejected(t, db, codeCheckViolation, "overlong setting value", `INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'extra.key',repeat('v',4097))`)
	expectRejected(t, db, codeCheckViolation, "zero revision", `INSERT INTO settings(scope_type,scope_id,setting_key,value,revision) VALUES ('INSTANCE',0,'extra.rev','1',0)`)

}

func TestCheckConstraintsApplicationsAndRegistries(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// deploy_mode / template_slug pairing.
	expectAccepted(t, db, "SOURCE application without a template id",
		`INSERT INTO applications (workspace_id, name) VALUES (1, 'svc-source')`)
	expectAccepted(t, db, "IMAGE application without a template id",
		`INSERT INTO applications (workspace_id, name, deploy_mode) VALUES (1, 'svc-image', 'IMAGE')`)
	expectAccepted(t, db, "TEMPLATE application with a template id",
		`INSERT INTO applications (workspace_id, name, deploy_mode, template_slug) VALUES (1, 'svc-template', 'TEMPLATE', 'postgres')`)
	expectRejected(t, db, codeCheckViolation, "TEMPLATE application without a template id",
		`INSERT INTO applications (workspace_id, name, deploy_mode) VALUES (1, 'svc-no-template', 'TEMPLATE')`)
	expectRejected(t, db, codeCheckViolation, "SOURCE application with a template id",
		`INSERT INTO applications (workspace_id, name, deploy_mode, template_slug) VALUES (1, 'svc-bad-source', 'SOURCE', 'postgres')`)
	expectRejected(t, db, codeCheckViolation, "IMAGE application with a template id",
		`INSERT INTO applications (workspace_id, name, deploy_mode, template_slug) VALUES (1, 'svc-bad-image', 'IMAGE', 'postgres')`)
	expectRejected(t, db, codeCheckViolation, "application name with uppercase characters",
		`INSERT INTO applications (workspace_id, name) VALUES (1, 'WebApp')`)
	expectRejected(t, db, codeCheckViolation, "application name with a trailing dash",
		`INSERT INTO applications (workspace_id, name) VALUES (1, 'svc-')`)
	expectRejected(t, db, codeCheckViolation, "consecutive hyphens",
		`INSERT INTO applications (workspace_id, name) VALUES (1, 'svc--suffix')`)

	// The reserved-name unique index covers ACTIVE and ARCHIVED, is scoped per
	// workspace, and frees DELETED names.
	expectRejected(t, db, codeUniqueViolation, "archived name still reserved in the same workspace",
		`INSERT INTO applications (workspace_id, name, status) VALUES (1, 'svc-source', 'ARCHIVED')`)
	expectAccepted(t, db, "same name in another workspace",
		`INSERT INTO applications (workspace_id, name) VALUES (2, 'svc-source')`)
	expectAccepted(t, db, "deleted name freed for reuse",
		`INSERT INTO applications (workspace_id, name, status) VALUES (1, 'svc-source', 'DELETED')`)

	// Registries: http(s) URLs, optional ENC(v1) password, verified pair consistency.
	expectAccepted(t, db, "registry without credentials",
		`INSERT INTO registries (name, url) VALUES ('public', 'https://registry.example.com')`)
	expectAccepted(t, db, "registry with an encrypted password",
		`INSERT INTO registries (name, url, username, encrypted_password)
		 VALUES ('private', 'http://registry.internal:5000', 'builder', ?)`, encV1Fixture())
	expectAccepted(t, db, "registry verified at the current revision",
		`INSERT INTO registries (name, url, revision, verified_at, verified_revision)
		 VALUES ('verified', 'https://verified.example.com', 2, now(), 2)`)
	expectRejected(t, db, codeCheckViolation, "registry with an unsupported scheme",
		`INSERT INTO registries (name, url) VALUES ('ftp', 'ftp://registry.example.com')`)
	expectRejected(t, db, codeCheckViolation, "registry with a plaintext password",
		`INSERT INTO registries (name, url, encrypted_password) VALUES ('leaky', 'https://leaky.example.com', 'hunter2')`)
	expectRejected(t, db, codeCheckViolation, "verified_at without verified_revision",
		`INSERT INTO registries (name, url, verified_at) VALUES ('half', 'https://half.example.com', now())`)
	expectRejected(t, db, codeCheckViolation, "verified_revision ahead of the row revision",
		`INSERT INTO registries (name, url, revision, verified_at, verified_revision)
		 VALUES ('ahead', 'https://ahead.example.com', 1, now(), 2)`)
}

func TestCheckConstraintsSourceSnapshots(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// PENDING upload session.
	expectAccepted(t, db, "pending snapshot",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at)
		 VALUES (1, 1, ?, ?, 1024, now() + interval '24 hours')`,
		"upload_"+hexOf(1, 32)+".tar.gz", hexOf(1, 64))
	// READY verified snapshot with full statistics.
	expectAccepted(t, db, "ready snapshot",
		`INSERT INTO source_snapshots (workspace_id, application_id, state, storage_key, sha256, compressed_bytes, expanded_bytes, file_bytes, entry_count, expires_at, completed_at)
		 VALUES (1, 1, 'READY', ?, ?, 1024, 4096, 4096, 12, now() + interval '24 hours', now())`,
		"snapshot_"+hexOf(2, 32)+".tar.gz", hexOf(2, 64))

	// State machine allowlist.
	expectRejected(t, db, codeCheckViolation, "unknown snapshot state",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at, state)
		 VALUES (1, 1, ?, ?, 1024, now() + interval '24 hours', 'FINISHED')`,
		"upload_"+hexOf(3, 32)+".tar.gz", hexOf(3, 64))
	// READY requires completed_at and a positive entry count.
	expectRejected(t, db, codeCheckViolation, "ready snapshot without a completion timestamp",
		`INSERT INTO source_snapshots (workspace_id, application_id, state, storage_key, sha256, compressed_bytes, expires_at)
		 VALUES (1, 1, 'READY', ?, ?, 1024, now() + interval '24 hours')`,
		"upload_"+hexOf(4, 32)+".tar.gz", hexOf(4, 64))
	expectRejected(t, db, codeCheckViolation, "completed_at on a pending snapshot",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at, completed_at)
		 VALUES (1, 1, ?, ?, 1024, now() + interval '24 hours', now())`,
		"upload_"+hexOf(5, 32)+".tar.gz", hexOf(5, 64))
	expectRejected(t, db, codeCheckViolation, "ready snapshot without entries",
		`INSERT INTO source_snapshots (workspace_id, application_id, state, storage_key, sha256, compressed_bytes, expires_at, completed_at)
		 VALUES (1, 1, 'READY', ?, ?, 1024, now() + interval '24 hours', now())`,
		"upload_"+hexOf(6, 32)+".tar.gz", hexOf(6, 64))

	// storage_key and sha256 formats.
	expectRejected(t, db, codeCheckViolation, "malformed storage key",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at)
		 VALUES (1, 1, 'malformed.tar.gz', ?, 1024, now() + interval '24 hours')`, hexOf(7, 64))
	expectRejected(t, db, codeCheckViolation, "short sha256 digest",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at)
		 VALUES (1, 1, ?, 'deadbeef', 1024, now() + interval '24 hours')`,
		"upload_"+hexOf(8, 32)+".tar.gz")

	// Byte accounting: file_bytes cannot exceed expanded_bytes.
	expectRejected(t, db, codeCheckViolation, "file bytes beyond expanded size",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expanded_bytes, file_bytes, expires_at)
		 VALUES (1, 1, ?, ?, 1024, 100, 9999, now() + interval '24 hours')`,
		"upload_"+hexOf(9, 32)+".tar.gz", hexOf(9, 64))
	// Expiry must be in the future.
	expectRejected(t, db, codeCheckViolation, "snapshot expiry in the past",
		`INSERT INTO source_snapshots (workspace_id, application_id, storage_key, sha256, compressed_bytes, expires_at)
		 VALUES (1, 1, ?, ?, 1024, now() - interval '1 hour')`,
		"upload_"+hexOf(10, 32)+".tar.gz", hexOf(10, 64))
}

func TestCheckConstraintsBuilds(t *testing.T) {
	db := testkit.OpenDatabase(t)

	snapshotBuild := func(id int, extra string) string {
		return fmt.Sprintf(`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at%s) VALUES (%d, 1, 1, 1, 1, 5, '%s', 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour'%s)`,
			extra, id, hexOf(id, 64), extra)
	}
	gitBuild := func(id int, extra string) string {
		return fmt.Sprintf(`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_type, source_snapshot_id, git_repo_url, git_branch, git_commit_sha, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at%s) VALUES (%d, 1, 1, 1, 1, 'GIT', NULL, 'https://example.com/org/repo.git', 'main', '1a2b3c4', 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour'%s)`,
			extra, id, extra)
	}

	// Snapshot and Git origins are both accepted.
	expectAccepted(t, db, "snapshot build", snapshotBuild(101, ""))
	expectAccepted(t, db, "git build", gitBuild(102, ""))

	// Origin pairing rules.
	expectRejected(t, db, codeCheckViolation, "snapshot build without a snapshot id",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at) VALUES (103, 1, 1, 1, 1, NULL, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour')`,
		hexOf(103, 64))
	expectRejected(t, db, codeCheckViolation, "git build without a repo url",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_type, source_snapshot_id, git_repo_url, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at) VALUES (104, 1, 1, 1, 1, 'GIT', NULL, '', 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour')`)

	expectRejected(t, db, codeCheckViolation, "empty platform",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at) VALUES (106, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', '', now() + interval '1 hour')`,
		hexOf(106, 64))
	expectRejected(t, db, codeCheckViolation, "overlong platform",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at) VALUES (107, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', ?, now() + interval '1 hour')`,
		hexOf(107, 64), strings.Repeat("a", 65))
	// The widened platform rule accepts multi-segment forms.
	expectAccepted(t, db, "multi-segment platform",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at) VALUES (108, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/arm64/v8', now() + interval '1 hour')`,
		hexOf(108, 64))

	// Artifact metadata pairing.
	expectAccepted(t, db, "verified build artifact",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, artifact_digest, artifact_state, artifact_verified_at) VALUES (109, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', ?, 'VERIFIED', now())`,
		hexOf(109, 64), "sha256:"+hexOf(109, 64))
	// PRUNED is the manifest GC state: the build history row stays while the
	// registry manifest was garbage collected.
	expectAccepted(t, db, "pruned build artifact",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, artifact_digest, artifact_state) VALUES (116, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', ?, 'PRUNED')`,
		hexOf(116, 64), "sha256:"+hexOf(116, 64))
	expectRejected(t, db, codeCheckViolation, "malformed artifact digest",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, artifact_digest) VALUES (110, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 'deadbeef')`,
		hexOf(110, 64))
	expectRejected(t, db, codeCheckViolation, "unknown artifact state",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, artifact_state) VALUES (111, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 'GOLDEN')`,
		hexOf(111, 64))

	// runtime_config_revision and deployment_id must be set together.
	expectRejected(t, db, codeCheckViolation, "auto deploy without a runtime config revision",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, deployment_id) VALUES (112, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 1)`,
		hexOf(112, 64))
	expectRejected(t, db, codeCheckViolation, "runtime config revision without deployment id",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, runtime_config_revision) VALUES (116, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 1)`,
		hexOf(116, 64))
	expectRejected(t, db, codeCheckViolation, "non-positive deployment id",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, runtime_config_revision, deployment_id) VALUES (117, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 1, 0)`,
		hexOf(117, 64))

	// State allowlist.
	expectRejected(t, db, codeCheckViolation, "unknown build state",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, state) VALUES (113, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', 'BROKEN')`,
		hexOf(113, 64))

	// auto_deploy_handled defaults to false and flips independently of
	// runtime_config_revision/deployment_id so history preserves the request.
	var autoDeployHandled bool
	if err := db.Raw(`SELECT auto_deploy_handled FROM builds WHERE id = 101`).Row().Scan(&autoDeployHandled); err != nil {
		t.Fatal(err)
	}
	if autoDeployHandled {
		t.Errorf("auto_deploy_handled must default to false")
	}
	expectAccepted(t, db, "handled flag on a non-auto build",
		`INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, deadline_at, auto_deploy_handled) VALUES (115, 1, 1, 1, 1, 5, ?, 0, '{}', 1, 1, 1, 'registry.example/app', 'linux/amd64', now() + interval '1 hour', true)`,
		hexOf(115, 64))
}

func TestCheckConstraintsReleasesAndRuntimeStates(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Build-backed release with a verified digest and Git provenance.
	expectAccepted(t, db, "build-backed release",
		`INSERT INTO application_releases (workspace_id, application_id, build_id, runtime_config_revision, registry_id, repository, digest, artifact_tag, git_branch, git_commit_sha, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 1, 11, 1, 1, 'registry.example/app', ?, 'main-1a2b3c4-b11', 'main', '1a2b3c4', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 1)`,
		"sha256:"+hexOf(1, 64))
	expectRejected(t, db, codeCheckViolation, "overlong artifact tag",
		`INSERT INTO application_releases (workspace_id, application_id, build_id, runtime_config_revision, registry_id, repository, digest, artifact_tag, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 13, 1, 1, 'registry.example/app', ?, ?, 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`,
		"sha256:"+hexOf(13, 64), strings.Repeat("t", 129))
	expectRejected(t, db, codeCheckViolation, "overlong release git branch",
		`INSERT INTO application_releases (workspace_id, application_id, build_id, runtime_config_revision, registry_id, repository, digest, git_branch, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 14, 1, 1, 'registry.example/app', ?, ?, 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`,
		"sha256:"+hexOf(14, 64), strings.Repeat("b", 256))
	expectRejected(t, db, codeCheckViolation, "invalid release git commit sha",
		`INSERT INTO application_releases (workspace_id, application_id, build_id, runtime_config_revision, registry_id, repository, digest, git_commit_sha, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 15, 1, 1, 'registry.example/app', ?, 'NOT-HEX', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`,
		"sha256:"+hexOf(15, 64))
	// Direct image release without a build.
	expectAccepted(t, db, "direct image release",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 2, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 2)`)

	expectRejected(t, db, codeCheckViolation, "release with neither a build artifact nor an image ref",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 1, 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`)
	expectRejected(t, db, codeCheckViolation, "build-backed release with a malformed digest",
		`INSERT INTO application_releases (workspace_id, application_id, build_id, runtime_config_revision, repository, digest, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 12, 1, 'registry.example/app', 'deadbeef', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`)
	expectRejected(t, db, codeCheckViolation, "overlong image ref",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 1, ?, 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 3)`, strings.Repeat("i", 513))
	expectRejected(t, db, codeCheckViolation, "unknown release source",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'MIGRATE', 10, 3)`)
	// PROMOTE is the Phase 4 cross-environment promotion source.
	expectAccepted(t, db, "promoted release",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 5, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'PROMOTE', 10, 5)`)
	expectRejected(t, db, codeCheckViolation, "array placement snapshot",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 3, 1, 'nginx:1.27', 'linux/amd64', '[]', '[]', 'DEPLOY', 10, 3)`)

	// Release replicas must stay within 1..16 (ck_application_releases_replicas);
	// omitted replicas default to 1 in the accepted inserts above.
	expectAccepted(t, db, "release at the replica upper bound",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, replicas, environment_id, deployment_id) VALUES (1, 4, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 16, 10, 4)`)
	expectRejected(t, db, codeCheckViolation, "release with zero replicas",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, replicas, environment_id, deployment_id) VALUES (1, 3, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 0, 10, 3)`)
	expectRejected(t, db, codeCheckViolation, "release above the replica upper bound",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, replicas, environment_id, deployment_id) VALUES (1, 3, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 17, 10, 3)`)

	// Runtime states: all-empty placement before the first deployment.
	expectAccepted(t, db, "not-deployed runtime state",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 10, 1)`)
	// Desired/ready replica counts persist on the runtime state row.
	expectAccepted(t, db, "runtime state with replica counts",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, desired_replicas, ready_replicas, environment_id, deployment_id) VALUES (1, 9, 7, 'worker-f', 'cluster-uid-f', 1, 'HTTP', 'f.example.com', 4, 2, 10, 9)`)
	// HTTP placement freezes the default domain.
	expectAccepted(t, db, "http placement with a default domain",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, generation, serving_generation, observed_generation, observed_state, environment_id, deployment_id) VALUES (1, 2, 7, 'worker-a', 'cluster-uid-a', 1, 'HTTP', 'app.example.com', 3, 3, 2, 'RUNNING', 10, 2)`)
	// TCP placement must not carry a default domain.
	expectAccepted(t, db, "tcp placement without a default domain",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, environment_id, deployment_id) VALUES (1, 3, 7, 'worker-b', 'cluster-uid-b', 1, 'TCP', '', 10, 3)`)
	expectRejected(t, db, codeCheckViolation, "tcp placement with a default domain",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, environment_id, deployment_id) VALUES (1, 4, 7, 'worker-c', 'cluster-uid-c', 1, 'TCP', 'tcp.example.com', 10, 4)`)
	// Partial placement is rejected.
	expectRejected(t, db, codeCheckViolation, "placement missing the worker id",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, environment_id, deployment_id) VALUES (1, 5, 7, '', 'cluster-uid-d', 1, 'HTTP', 'd.example.com', 10, 5)`)
	// Generation monotonicity.
	expectRejected(t, db, codeCheckViolation, "serving generation ahead of the desired generation",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, generation, serving_generation, environment_id, deployment_id) VALUES (1, 6, 7, 'worker-e', 'cluster-uid-e', 1, 'HTTP', 'e.example.com', 2, 3, 10, 6)`)
	expectRejected(t, db, codeCheckViolation, "unknown desired state",
		`INSERT INTO application_runtime_states (workspace_id, application_id, desired_state, environment_id, deployment_id) VALUES (1, 7, 'PAUSE', 10, 7)`)
	expectRejected(t, db, codeCheckViolation, "unknown observed state",
		`INSERT INTO application_runtime_states (workspace_id, application_id, observed_state, environment_id, deployment_id) VALUES (1, 8, 'FLYING', 10, 8)`)
}

func TestCheckConstraintsCatalogTemplates(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// A valid custom row is accepted and gets the documented defaults.
	var source string
	var enabled bool
	var sortOrder int32
	var revision int64
	if err := db.Raw(`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-cache', 'APP', '{"id":"demo-cache"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'A demo template'::text))
		RETURNING source, enabled, sort_order, revision`).Row().Scan(&source, &enabled, &sortOrder, &revision); err != nil {
		t.Fatalf("valid catalog template must be accepted: %v", err)
	}
	if source != "CUSTOM" || !enabled || sortOrder != 100 || revision != 1 {
		t.Errorf("catalog template defaults = source %q enabled %v sort_order %d revision %d, want CUSTOM/true/100/1",
			source, enabled, sortOrder, revision)
	}
	// Seeded builtin rows use the BUILTIN source.
	expectAccepted(t, db, "builtin-sourced row",
		`INSERT INTO catalog_templates (slug, source, category, spec)
		VALUES ('demo-db', 'BUILTIN', 'DATABASE', '{"id":"demo-db"}'::jsonb || jsonb_build_object('category', 'DATABASE', 'name', 'Demo DB', 'summary', 'Seeded builtin'::text))`)

	// Slug is unique.
	expectRejected(t, db, codeUniqueViolation, "duplicate slug",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-cache', 'APP', '{"id":"demo-cache"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Another', 'summary', 'Another demo'::text))`)

	// Source and category allowlists.
	expectRejected(t, db, codeCheckViolation, "unknown source",
		`INSERT INTO catalog_templates (slug, source, category, spec)
		VALUES ('demo-src', 'SEED', 'APP', '{"id":"demo-src"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Bad Source', 'summary', 'Bad source'::text))`)
	expectRejected(t, db, codeCheckViolation, "unknown category",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-cat', 'CACHE', '{"id":"demo-cat"}'::jsonb || jsonb_build_object('category', 'CACHE', 'name', 'Bad Category', 'summary', 'Bad category'::text))`)

	// Slug format mirrors the workspace/application naming rule.
	expectRejected(t, db, codeCheckViolation, "slug with consecutive hyphens",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo--cache', 'APP', '{"id":"demo--cache"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'Bad slug'::text))`)
	expectRejected(t, db, codeCheckViolation, "uppercase slug",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('DemoCache', 'APP', '{"id":"democache"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'Bad slug'::text))`)
	expectRejected(t, db, codeCheckViolation, "slug with trailing hyphen",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-', 'APP', '{"id":"demo"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'Bad slug'::text))`)
	expectRejected(t, db, codeCheckViolation, "overlong slug",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES (?, 'APP', '{"id":"long"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'Bad slug'::text))`, strings.Repeat("a", 31))

	// Display field bounds.
	expectRejected(t, db, codeCheckViolation, "blank name",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-name', 'APP', '{"id":"demo-name"}'::jsonb || jsonb_build_object('category', 'APP', 'name', '   ', 'summary', 'Blank name'::text))`)
	expectRejected(t, db, codeCheckViolation, "overlong summary",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-summary', 'APP', '{"id":"demo-summary"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', ?::text))`, strings.Repeat("s", 201))

	// Spec must be a JSON object.
	expectRejected(t, db, codeCheckViolation, "array-valued spec",
		`INSERT INTO catalog_templates (slug, category, spec)
		VALUES ('demo-spec', 'APP', '[]'::jsonb)`)

	// Optimistic-lock revision stays positive.
	expectRejected(t, db, codeCheckViolation, "revision below one",
		`INSERT INTO catalog_templates (slug, category, spec, revision)
		VALUES ('demo-rev', 'APP', '{"id":"demo-rev"}'::jsonb || jsonb_build_object('category', 'APP', 'name', 'Demo Cache', 'summary', 'Bad revision'::text), 0)`)
}

func TestCheckConstraintsDatabaseBackupPolicies(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// A disabled POSTGRES policy is accepted and gets the documented defaults.
	var enabled bool
	var retention int32
	var revision int64
	if err := db.Raw(`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 1, 'POSTGRES', '0 2 * * *', 10, 1) RETURNING enabled, retention_count, revision`).Row().Scan(&enabled, &retention, &revision); err != nil {
		t.Fatalf("valid backup policy must be accepted: %v", err)
	}
	if enabled || retention != 7 || revision != 1 {
		t.Errorf("backup policy defaults = enabled %v retention %d revision %d, want false/7/1", enabled, retention, revision)
	}
	// All three engines are accepted and the schedule stays optional metadata.
	expectAccepted(t, db, "MYSQL policy",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 2, 'MYSQL', '0 */6 * * *', 10, 2)`)
	expectAccepted(t, db, "REDIS policy",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 3, 'REDIS', '*/15 * * * *', 10, 3)`)
	expectAccepted(t, db, "enabled policy with schedule metadata",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, enabled, next_run_at, last_evaluated_at, environment_id, deployment_id) VALUES (1, 4, 'POSTGRES', '30 4 1-5 * *', TRUE, now() + interval '1 hour', now() - interval '1 day', 10, 4)`)
	expectAccepted(t, db, "policy at the retention upper bound",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, retention_count, environment_id, deployment_id) VALUES (1, 5, 'POSTGRES', '0 2 * * *', 90, 10, 5)`)

	expectRejected(t, db, codeCheckViolation, "unknown engine",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 6, 'MONGODB', '0 2 * * *', 10, 6)`)
	expectRejected(t, db, codeCheckViolation, "retention below one",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, retention_count, environment_id, deployment_id) VALUES (1, 7, 'POSTGRES', '0 2 * * *', 0, 10, 7)`)
	expectRejected(t, db, codeCheckViolation, "retention above the upper bound",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, retention_count, environment_id, deployment_id) VALUES (1, 8, 'POSTGRES', '0 2 * * *', 91, 10, 8)`)
	expectRejected(t, db, codeCheckViolation, "revision below one",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, revision, environment_id, deployment_id) VALUES (1, 9, 'POSTGRES', '0 2 * * *', 0, 10, 9)`)
	// One policy per application.
	expectRejected(t, db, codeUniqueViolation, "second policy for the same application",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 1, 'MYSQL', '0 3 * * *', 10, 1)`)
}

func TestCheckConstraintsDatabaseBackups(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// A queued backup is accepted and gets the documented payload defaults.
	var objectKey, sha256, errorMessage string
	var sizeBytes int64
	if err := db.Raw(`INSERT INTO database_backups (workspace_id, application_id, policy_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 1, 1, 'POSTGRES', 'QUEUED', 10, 1)
		RETURNING object_key, size_bytes, sha256, error_message`).Row().Scan(&objectKey, &sizeBytes, &sha256, &errorMessage); err != nil {
		t.Fatalf("queued backup must be accepted: %v", err)
	}
	if objectKey != "" || sizeBytes != 0 || sha256 != "" || errorMessage != "" {
		t.Errorf("backup payload defaults = object_key %q size %d sha256 %q error %q, want empty/0/empty/empty",
			objectKey, sizeBytes, sha256, errorMessage)
	}
	// A succeeded manual backup carries the full result payload.
	expectAccepted(t, db, "succeeded manual backup",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, object_key, size_bytes, sha256, started_at, finished_at, environment_id, deployment_id) VALUES (1, 1, 2, 'MYSQL', 'SUCCEEDED', 'backups/2026/01/demo.tar.zst', 4096, ?, now(), now(), 10, 1)`,
		hexOf(2, 64))
	// DELETED is the retention tombstone: the history row stays without content.
	expectAccepted(t, db, "deleted backup tombstone",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, finished_at, environment_id, deployment_id) VALUES (1, 1, 2, 'REDIS', 'DELETED', now(), 10, 1)`)

	expectRejected(t, db, codeCheckViolation, "unknown engine",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 3, 'MONGODB', 'QUEUED', 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "unknown state",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 3, 'POSTGRES', 'ARCHIVED', 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "negative size",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, size_bytes, environment_id, deployment_id) VALUES (1, 1, 3, 'POSTGRES', 'SUCCEEDED', -1, 10, 1)`)
}

func TestCheckConstraintsDatabaseRestores(t *testing.T) {
	db := testkit.OpenDatabase(t)

	expectAccepted(t, db, "queued restore",
		`INSERT INTO database_restores (workspace_id, application_id, backup_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 1, 1, 'POSTGRES', 'QUEUED', 10, 1)`)
	expectAccepted(t, db, "succeeded restore",
		`INSERT INTO database_restores (workspace_id, application_id, backup_id, cluster_id, engine, state, started_at, finished_at, environment_id, deployment_id) VALUES (1, 1, 1, 2, 'MYSQL', 'SUCCEEDED', now(), now(), 10, 1)`)

	expectRejected(t, db, codeCheckViolation, "unknown engine",
		`INSERT INTO database_restores (workspace_id, application_id, backup_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 1, 3, 'MONGODB', 'QUEUED', 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "unknown state",
		`INSERT INTO database_restores (workspace_id, application_id, backup_id, cluster_id, engine, state, environment_id, deployment_id) VALUES (1, 1, 1, 3, 'POSTGRES', 'CANCELLED', 10, 1)`)
}

func TestCheckConstraintsNotificationCenter(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Notification channels: defaults, unique name, channel types, ENC config.
	var enabled bool
	var scopeMode, events, workspaceIDs string
	var revision int64
	if err := db.Raw(`INSERT INTO notification_channels (name, channel_type, encrypted_config)
		VALUES ('ops-webhook', 'WEBHOOK', ?)
		RETURNING enabled, scope_mode, events::text, workspace_ids::text, revision`, encV1Fixture()).Row().Scan(&enabled, &scopeMode, &events, &workspaceIDs, &revision); err != nil {
		t.Fatalf("valid notification channel must be accepted: %v", err)
	}
	if !enabled || scopeMode != "ALL_WORKSPACES" || events != "[]" || workspaceIDs != "[]" || revision != 1 {
		t.Errorf("channel defaults = enabled %v scope %q events %q ids %q revision %d, want true/ALL_WORKSPACES/[]/[]/1",
			enabled, scopeMode, events, workspaceIDs, revision)
	}
	for _, channelType := range []string{"FEISHU", "SLACK", "DISCORD", "TELEGRAM", "EMAIL"} {
		expectAccepted(t, db, "channel type "+channelType,
			`INSERT INTO notification_channels (name, channel_type, encrypted_config) VALUES (?, ?, ?)`,
			"chan-"+strings.ToLower(channelType), channelType, encV1Fixture())
	}
	expectAccepted(t, db, "selected-workspaces channel",
		`INSERT INTO notification_channels (name, channel_type, scope_mode, workspace_ids, encrypted_config)
		VALUES ('scoped', 'WEBHOOK', 'SELECTED_WORKSPACES', '[1,2]'::jsonb, ?)`, encV1Fixture())
	expectAccepted(t, db, "channel with subscribed events",
		`INSERT INTO notification_channels (name, channel_type, events, encrypted_config)
		VALUES ('events', 'WEBHOOK', '["DEPLOY_FAILED","BACKUP_FAILED"]'::jsonb, ?)`, encV1Fixture())

	expectRejected(t, db, codeUniqueViolation, "duplicate channel name",
		`INSERT INTO notification_channels (name, channel_type, encrypted_config) VALUES ('ops-webhook', 'SLACK', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "unknown channel type",
		`INSERT INTO notification_channels (name, channel_type, encrypted_config) VALUES ('dingtalk', 'DINGTALK', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "empty channel name",
		`INSERT INTO notification_channels (name, channel_type, encrypted_config) VALUES ('', 'WEBHOOK', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "unknown scope mode",
		`INSERT INTO notification_channels (name, channel_type, scope_mode, encrypted_config) VALUES ('bad-scope', 'WEBHOOK', 'ALL_APPS', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext channel config",
		`INSERT INTO notification_channels (name, channel_type, encrypted_config) VALUES ('leaky', 'WEBHOOK', 'https://hooks.example.com/abc')`)
	expectRejected(t, db, codeCheckViolation, "object events",
		`INSERT INTO notification_channels (name, channel_type, events, encrypted_config) VALUES ('obj-events', 'WEBHOOK', '{}'::jsonb, ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "object workspace ids",
		`INSERT INTO notification_channels (name, channel_type, workspace_ids, encrypted_config) VALUES ('obj-ids', 'WEBHOOK', '{}'::jsonb, ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "zero revision",
		`INSERT INTO notification_channels (name, channel_type, encrypted_config, revision) VALUES ('rev0', 'WEBHOOK', ?, 0)`, encV1Fixture())

	// Notification deliveries: state machine, dedup uniqueness, lease columns.
	var channelID int64
	if err := db.Raw(`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', 'deploy-1-failed', '{}', 'PENDING') RETURNING id`).Row().Scan(&channelID); err != nil {
		t.Fatalf("pending delivery must be accepted: %v", err)
	}
	expectAccepted(t, db, "sending delivery with claim lease",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state, claimed_by, claim_token, claim_expires_at)
		VALUES (1, 'DEPLOY_FAILED', 'deploy-2-failed', '{}', 'SENDING', 'server-a', 'token-1', now() + interval '5 minutes')`)
	expectAccepted(t, db, "succeeded delivery with sent timestamp",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, state, sent_at, attempt_count)
		VALUES (1, 'DEPLOY_FAILED', 'deploy-3-failed', 'SUCCEEDED', now(), 1)`)
	expectAccepted(t, db, "failed delivery with desensitized error",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, state, last_error, attempt_count)
		VALUES (1, 'BACKUP_FAILED', 'backup-1-failed', 'FAILED', 'connection refused', 3)`)
	expectAccepted(t, db, "delivery with coordinates",
		`INSERT INTO notification_deliveries (channel_id, event_type, workspace_id, application_id, cluster_id, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_SUCCEEDED', 1, 2, 3, 'deploy-4-succeeded', '{"deployment":"canary"}'::jsonb, 'PENDING')`)

	expectRejected(t, db, codeUniqueViolation, "duplicate channel dedup key",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', 'deploy-1-failed', '{}', 'PENDING')`)
	expectAccepted(t, db, "same dedup key on another channel",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (2, 'DEPLOY_FAILED', 'deploy-1-failed', '{}', 'PENDING')`)
	expectRejected(t, db, codeCheckViolation, "unknown delivery state",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', 'dup-state', '{}', 'RETRYING')`)
	expectRejected(t, db, codeCheckViolation, "non-positive channel id",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (0, 'DEPLOY_FAILED', 'bad-channel', '{}', 'PENDING')`)
	expectRejected(t, db, codeCheckViolation, "empty event type",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, '', 'empty-event', '{}', 'PENDING')`)
	expectRejected(t, db, codeCheckViolation, "empty dedup key",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', '', '{}', 'PENDING')`)
	expectRejected(t, db, codeCheckViolation, "negative attempt count",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state, attempt_count)
		VALUES (1, 'DEPLOY_FAILED', 'neg-attempts', '{}', 'PENDING', -1)`)
	expectRejected(t, db, codeCheckViolation, "negative workspace coordinate",
		`INSERT INTO notification_deliveries (channel_id, event_type, workspace_id, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', -1, 'neg-ws', '{}', 'PENDING')`)
	expectRejected(t, db, codeCheckViolation, "array payload",
		`INSERT INTO notification_deliveries (channel_id, event_type, dedup_key, payload, state)
		VALUES (1, 'DEPLOY_FAILED', 'array-payload', '[]'::jsonb, 'PENDING')`)

	// Contract indexes on the delivery scans.
	for _, name := range []string{"idx_notification_deliveries_due", "idx_notification_deliveries_sending_expiry", "idx_notification_deliveries_channel", "idx_notification_channels_enabled"} {
		var exists bool
		if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?)`, name).Scan(&exists).Error; err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("notification index %s is missing", name)
		}
	}
}

func TestCheckConstraintsStorageTargets(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Defaults documented in the design: OPTIONAL encryption, ACTIVE, revision 1,
	// path-style addressing and the us-east-1 region fallback.
	var pathStyle bool
	var provider, region, prefix, accessKeyHint, encryptionMode, status string
	var revision, verifiedRevision int64
	if err := db.Raw(`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials)
		VALUES ('archive-s3', 'S3', 'https://s3.us-east-1.amazonaws.com', 'yumme-backups', ?)
		RETURNING path_style, provider, region, prefix, access_key_hint, encryption_mode, status, revision, verified_revision`, encV1Fixture()).Row().Scan(
		&pathStyle, &provider, &region, &prefix, &accessKeyHint, &encryptionMode, &status, &revision, &verifiedRevision); err != nil {
		t.Fatalf("valid storage target must be accepted: %v", err)
	}
	if !pathStyle || provider != "S3" || region != "us-east-1" || prefix != "" || accessKeyHint != "" || encryptionMode != "OPTIONAL" || status != "ACTIVE" || revision != 1 || verifiedRevision != 0 {
		t.Errorf("storage target defaults = %v/%s/%s/%s/%s/%s/%s/%d/%d", pathStyle, provider, region, prefix, accessKeyHint, encryptionMode, status, revision, verifiedRevision)
	}
	for i, provider := range []string{"R2", "B2", "RUSTFS", "MINIO", "CUSTOM_S3"} {
		expectAccepted(t, db, "provider "+provider,
			`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES (?, ?, ?, ?, ?)`,
			"target-"+strings.ToLower(provider), provider, "https://storage.example.com", "bucket-"+hexOf(i+1, 8), encV1Fixture())
	}
	expectAccepted(t, db, "http endpoint for private clusters",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials)
		VALUES ('internal-minio', 'MINIO', 'http://minio.internal:9000', 'yumme', ?)`, encV1Fixture())
	expectAccepted(t, db, "verified target at the current revision",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, revision, verified_at, verified_revision)
		VALUES ('verified', 'S3', 'https://verified.example.com', 'bucket', ?, 2, now(), 2)`, encV1Fixture())
	expectAccepted(t, db, "required-encryption target",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, encryption_mode)
		VALUES ('strict', 'R2', 'https://r2.example.com', 'bucket', ?, 'REQUIRED')`, encV1Fixture())

	expectRejected(t, db, codeUniqueViolation, "duplicate target name",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES ('archive-s3', 'R2', 'https://other.example.com', 'bucket', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "unknown provider",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES ('bad-provider', 'AZURE', 'https://azure.example.com', 'bucket', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "endpoint without a supported scheme",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES ('ftp-target', 'S3', 'ftp://storage.example.com', 'bucket', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "empty bucket",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES ('empty-bucket', 'S3', 'https://s3.example.com', '', ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext credentials",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials) VALUES ('leaky', 'S3', 'https://s3.example.com', 'bucket', 'AKIAEXAMPLE')`)
	expectRejected(t, db, codeCheckViolation, "unknown encryption mode",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, encryption_mode) VALUES ('bad-mode', 'S3', 'https://s3.example.com', 'bucket', ?, 'ENFORCED')`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "unknown status",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, status) VALUES ('bad-status', 'S3', 'https://s3.example.com', 'bucket', ?, 'ARCHIVED')`, encV1Fixture())
	// Verification pair: unverified rows carry verified_revision = 0; verified rows
	// stamp both fields with the row revision as an upper bound.
	expectRejected(t, db, codeCheckViolation, "verified_at without a verified revision",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, verified_at) VALUES ('half', 'S3', 'https://half.example.com', 'bucket', ?, now())`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "verified revision without verified_at",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, verified_revision) VALUES ('half-rev', 'S3', 'https://half-rev.example.com', 'bucket', ?, 1)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "verified revision ahead of the row revision",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, revision, verified_at, verified_revision) VALUES ('ahead', 'S3', 'https://ahead.example.com', 'bucket', ?, 1, now(), 2)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "negative revision",
		`INSERT INTO storage_targets (name, provider, endpoint, bucket, encrypted_credentials, revision) VALUES ('rev-neg', 'S3', 'https://rev-neg.example.com', 'bucket', ?, 0)`, encV1Fixture())

	var exists bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_storage_targets_status')`).Scan(&exists).Error; err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Error("idx_storage_targets_status is missing")
	}
}

func TestCheckConstraintsSharedVariables(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Instance-wide plain variable: consumer_scope_mode has NO SQL default, so
	// omitting it is a NOT NULL violation (23502), never a silent fallback.
	expectRejected(t, db, codeNotNullViolation, "omitted consumer_scope_mode",
		`INSERT INTO shared_variables (scope_type, environment_id, name, sensitive, plain_value)
		VALUES ('INSTANCE', 0, 'OMITTED_MODE', false, '1')`)
	expectAccepted(t, db, "instance plain variable",
		`INSERT INTO shared_variables (scope_type, environment_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 0, 'INSTANCE_PLAIN', false, 'v1.2.3', 'ALL')`)
	expectAccepted(t, db, "workspace plain variable",
		`INSERT INTO shared_variables (scope_type, scope_id, environment_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 1, 0, 'WS_PLAIN', false, 'staging', 'ALL')`)
	expectAccepted(t, db, "per-environment override",
		`INSERT INTO shared_variables (scope_type, scope_id, environment_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 1, 10, 'WS_PLAIN', false, 'production', 'ALL')`)
	// Sensitive rows: scope-dependent authorization modes and ENC(v1) ciphertext.
	expectAccepted(t, db, "instance sensitive variable with workspace allowlist",
		`INSERT INTO shared_variables (scope_type, environment_id, name, sensitive, encrypted_value, consumer_scope_mode, allowed_target_ids)
		VALUES ('INSTANCE', 0, 'INSTANCE_SECRET', true, ?, 'SELECTED_WORKSPACES', '[1,2]'::jsonb)`, encV1Fixture())
	expectAccepted(t, db, "instance sensitive variable with app allowlist",
		`INSERT INTO shared_variables (scope_type, environment_id, name, sensitive, encrypted_value, consumer_scope_mode, allowed_target_ids)
		VALUES ('INSTANCE', 0, 'INSTANCE_SECRET_APPS', true, ?, 'SELECTED_APPS', '[3]'::jsonb)`, encV1Fixture())
	expectAccepted(t, db, "workspace sensitive variable with app allowlist",
		`INSERT INTO shared_variables (scope_type, scope_id, environment_id, name, sensitive, encrypted_value, consumer_scope_mode, allowed_target_ids)
		VALUES ('WORKSPACE', 1, 0, 'WS_SECRET', true, ?, 'SELECTED_APPS', '[5]'::jsonb)`, encV1Fixture())
	expectAccepted(t, db, "sensitive empty value stays encrypted",
		`INSERT INTO shared_variables (scope_type, environment_id, name, sensitive, encrypted_value, consumer_scope_mode)
		VALUES ('INSTANCE', 0, 'EMPTY_SECRET', true, ?, 'ALL')`, encV1Fixture())

	// Scope pairing rules.
	expectRejected(t, db, codeCheckViolation, "instance scope with non-zero id",
		`INSERT INTO shared_variables (scope_type, scope_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 1, 'BAD_INSTANCE', false, 'x', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "workspace scope with zero id",
		`INSERT INTO shared_variables (scope_type, scope_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 0, 'BAD_WS', false, 'x', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "unknown scope type",
		`INSERT INTO shared_variables (scope_type, scope_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('GLOBAL', 1, 'BAD_GLOBAL', false, 'x', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "negative environment id",
		`INSERT INTO shared_variables (scope_type, name, environment_id, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'NEG_ENV', -1, false, 'x', 'ALL')`)
	// Variable name format.
	expectRejected(t, db, codeCheckViolation, "name with a leading digit",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', '1BAD', false, 'x', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "name with a hyphen",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'BAD-NAME', false, 'x', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "overlong name",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', ?, false, 'x', 'ALL')`, strings.Repeat("A", 129))
	// Sensitivity pairing: plaintext never coexists with ciphertext, non-sensitive
	// rows never carry ciphertext and must publish to ALL.
	expectRejected(t, db, codeCheckViolation, "sensitive row with plaintext",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, encrypted_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'LEAK_PLAIN', true, 'secret', ?, 'ALL')`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "sensitive row without ciphertext",
		`INSERT INTO shared_variables (scope_type, name, sensitive, consumer_scope_mode)
		VALUES ('INSTANCE', 'NO_CIPHER', true, 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "sensitive row with plaintext ciphertext",
		`INSERT INTO shared_variables (scope_type, name, sensitive, encrypted_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'PLAIN_CIPHER', true, 'hunter2', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "non-sensitive row with ciphertext",
		`INSERT INTO shared_variables (scope_type, name, sensitive, encrypted_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'PLAIN_WITH_CIPHER', false, ?, 'ALL')`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "non-sensitive row with restricted mode",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'PLAIN_RESTRICTED', false, 'x', 'SELECTED_APPS')`)
	// Consumer scope authorization matrix for sensitive rows.
	expectRejected(t, db, codeCheckViolation, "workspace sensitive row with workspace allowlist",
		`INSERT INTO shared_variables (scope_type, scope_id, name, sensitive, encrypted_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 1, 'WS_SECRET_WS_MODE', true, ?, 'SELECTED_WORKSPACES')`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "unknown consumer scope mode",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('INSTANCE', 'UNKNOWN_MODE', false, 'x', 'INSTANCE_ONLY')`)
	expectRejected(t, db, codeUniqueViolation, "duplicate scope/environment/name",
		`INSERT INTO shared_variables (scope_type, scope_id, environment_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 1, 0, 'WS_PLAIN', false, 'other', 'ALL')`)
	expectAccepted(t, db, "same name on another workspace",
		`INSERT INTO shared_variables (scope_type, scope_id, environment_id, name, sensitive, plain_value, consumer_scope_mode)
		VALUES ('WORKSPACE', 2, 0, 'WS_PLAIN', false, 'other-space', 'ALL')`)
	expectRejected(t, db, codeCheckViolation, "negative revision",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode, revision)
		VALUES ('INSTANCE', 'REV_NEG', false, 'x', 'ALL', 0)`)
	expectRejected(t, db, codeCheckViolation, "object allowed_target_ids",
		`INSERT INTO shared_variables (scope_type, name, sensitive, plain_value, consumer_scope_mode, allowed_target_ids)
		VALUES ('INSTANCE', 'OBJ_TARGETS', false, 'x', 'ALL', '{}'::jsonb)`)

	var exists bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_shared_variables_lookup')`).Scan(&exists).Error; err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Error("idx_shared_variables_lookup is missing")
	}
}

func TestCheckConstraintsUserTOTPCredentials(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Pending enrollment: pending_expires_at set, confirmed_at NULL.
	var version int64
	var lastUsedStep int64
	if err := db.Raw(`INSERT INTO user_totp_credentials (user_id, encrypted_secret, pending_expires_at)
		VALUES (1, ?, now() + interval '10 minutes') RETURNING credential_version, last_used_step`, encV1Fixture()).Row().Scan(&version, &lastUsedStep); err != nil {
		t.Fatalf("pending TOTP enrollment must be accepted: %v", err)
	}
	if version != 1 || lastUsedStep != 0 {
		t.Errorf("TOTP defaults = version %d last_used_step %d, want 1/0", version, lastUsedStep)
	}
	// Confirmed credential: confirmed_at set, pending_expires_at NULL.
	expectAccepted(t, db, "confirmed TOTP credential",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at, credential_version)
		VALUES (2, ?, now(), 3)`, encV1Fixture())
	expectAccepted(t, db, "confirmed credential with replay guard",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at, last_used_step)
		VALUES (3, ?, now(), 9876543210)`, encV1Fixture())

	expectRejected(t, db, codeUniqueViolation, "second credential for the same user",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, pending_expires_at)
		VALUES (1, ?, now() + interval '10 minutes')`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "pending and confirmed at the same time",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, pending_expires_at, confirmed_at)
		VALUES (4, ?, now(), now())`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "neither pending nor confirmed",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret) VALUES (5, ?)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext TOTP secret",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at) VALUES (6, 'JBSWY3DPEHPK3PXP', now())`)
	expectRejected(t, db, codeCheckViolation, "non-positive user id",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at) VALUES (0, ?, now())`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "zero credential version",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at, credential_version) VALUES (7, ?, now(), 0)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "negative last used step",
		`INSERT INTO user_totp_credentials (user_id, encrypted_secret, confirmed_at, last_used_step) VALUES (8, ?, now(), -1)`, encV1Fixture())
}

func TestCheckConstraintsV040AlteredTables(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// users.totp_enabled defaults to false.
	var totpEnabled bool
	if err := db.Raw(`INSERT INTO users (username) VALUES ('totp-default') RETURNING totp_enabled`).Row().Scan(&totpEnabled); err != nil {
		t.Fatalf("user insert must be accepted: %v", err)
	}
	if totpEnabled {
		t.Error("users.totp_enabled must default to false")
	}

	// registries: provider/is_builtin pairing and cache_mode allowlist.
	expectAccepted(t, db, "custom registry",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-custom', 'https://registry.example.com', 'CUSTOM', false)`)
	expectAccepted(t, db, "docker hub registry",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-dockerhub', 'https://registry-1.docker.io', 'DOCKER_HUB', false)`)
	expectAccepted(t, db, "builtin registry",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-builtin', 'http://127.0.0.1:5000', 'BUILTIN', true)`)
	expectRejected(t, db, codeCheckViolation, "BUILTIN provider without is_builtin",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-mismatch-1', 'https://registry.example.com', 'BUILTIN', false)`)
	expectRejected(t, db, codeCheckViolation, "is_builtin without BUILTIN provider",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-mismatch-2', 'https://registry.example.com', 'GHCR', true)`)
	expectRejected(t, db, codeCheckViolation, "unknown registry provider",
		`INSERT INTO registries (name, url, provider, is_builtin) VALUES ('v040-bad-provider', 'https://registry.example.com', 'QUAY', false)`)
	expectAccepted(t, db, "registry with max cache mode",
		`INSERT INTO registries (name, url, provider, cache_mode) VALUES ('v040-cache-max', 'https://registry.example.com', 'CUSTOM', 'max')`)
	expectRejected(t, db, codeCheckViolation, "unknown cache mode",
		`INSERT INTO registries (name, url, provider, cache_mode) VALUES ('v040-cache-bad', 'https://registry.example.com', 'CUSTOM', 'aggressive')`)

	// database_backup_policies: storage target binding and encryption switch.
	expectAccepted(t, db, "policy with an external storage target",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id, storage_target_id, encrypt_backups)
		VALUES (1, 1, 'POSTGRES', '0 2 * * *', 10, 1, 1, true)`)
	expectRejected(t, db, codeCheckViolation, "policy with a zero storage target",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id, storage_target_id)
		VALUES (1, 2, 'POSTGRES', '0 2 * * *', 10, 2, 0)`)

	// database_backups: storage target freeze and encryption metadata pairing.
	var isEncrypted bool
	var encryptionVersion string
	var ciphertextSize int64
	if err := db.Raw(`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'QUEUED', 10, 1)
		RETURNING is_encrypted, encryption_version, ciphertext_size_bytes`).Row().Scan(&isEncrypted, &encryptionVersion, &ciphertextSize); err != nil {
		t.Fatalf("plain queued backup must be accepted: %v", err)
	}
	if isEncrypted || encryptionVersion != "" || ciphertextSize != 0 {
		t.Errorf("backup encryption defaults = %v/%q/%d, want false/'\"'/0", isEncrypted, encryptionVersion, ciphertextSize)
	}
	expectAccepted(t, db, "encrypted backup with metadata",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, storage_target_id, is_encrypted, encryption_version, ciphertext_size_bytes, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', 1, true, 'AES-256-GCM', 2048, 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "encrypted flag without a version",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, is_encrypted, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', true, 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "encryption version without the flag",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, encryption_version, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', 'AES-256-GCM', 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "ciphertext size without the flag",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, ciphertext_size_bytes, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', 1024, 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "negative ciphertext size",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, is_encrypted, encryption_version, ciphertext_size_bytes, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', true, 'AES-256-GCM', -1, 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "backup with a zero storage target",
		`INSERT INTO database_backups (workspace_id, application_id, cluster_id, engine, state, storage_target_id, environment_id, deployment_id)
		VALUES (1, 1, 1, 'POSTGRES', 'SUCCEEDED', 0, 10, 1)`)
	// is_encrypted is a BOOLEAN column (never named 'encrypted').
	var columnType string
	if err := db.Raw(`SELECT data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'database_backups' AND column_name = 'is_encrypted'`).Scan(&columnType).Error; err != nil {
		t.Fatal(err)
	}
	if columnType != "boolean" {
		t.Errorf("database_backups.is_encrypted data_type = %q, want boolean", columnType)
	}
	for _, name := range []string{"idx_database_backups_storage_target", "idx_database_backup_policies_storage_target"} {
		var exists bool
		if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?)`, name).Scan(&exists).Error; err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("storage target index %s is missing", name)
		}
	}

	// application_runtime_states: CRONJOB placement is accepted without a default
	// domain and rejected with one; the unbound pre-deployment branch stays valid.
	expectAccepted(t, db, "cronjob placement",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, environment_id, deployment_id)
		VALUES (1, 11, 7, 'worker-cron', 'cluster-uid-cron', 1, 'CRONJOB', 10, 11)`)
	expectRejected(t, db, codeCheckViolation, "cronjob placement with a default domain",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, environment_id, deployment_id)
		VALUES (1, 12, 7, 'worker-cron2', 'cluster-uid-cron2', 1, 'CRONJOB', 'cron.example.com', 10, 12)`)
	expectAccepted(t, db, "not-deployed runtime state stays accepted",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 13, 10, 13)`)
	expectRejected(t, db, codeCheckViolation, "unknown runtime type",
		`INSERT INTO application_runtime_states (workspace_id, application_id, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, environment_id, deployment_id)
		VALUES (1, 14, 7, 'worker-bad', 'cluster-uid-bad', 1, 'DAEMONSET', 10, 14)`)

	// application_releases: frozen resolved-env snapshot columns.
	expectAccepted(t, db, "release without a resolved env snapshot",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id)
		VALUES (1, 21, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 21)`)
	expectAccepted(t, db, "release with a resolved env snapshot",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, encrypted_resolved_env, resolved_env_refs, source, environment_id, deployment_id)
		VALUES (1, 21, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', ?, '[{"scope_type":"INSTANCE","scope_id":0,"environment_id":0,"name":"INSTANCE_PLAIN"}]'::jsonb, 'DEPLOY', 10, 21)`, encV1Fixture())
	expectRejected(t, db, codeCheckViolation, "plaintext resolved env",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, encrypted_resolved_env, source, environment_id, deployment_id)
		VALUES (1, 22, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'APP_SECRET=hunter2', 'DEPLOY', 10, 22)`)
	expectRejected(t, db, codeCheckViolation, "object resolved env refs",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, resolved_env_refs, source, environment_id, deployment_id)
		VALUES (1, 22, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', '{}'::jsonb, 'DEPLOY', 10, 22)`)
	// A full frozen env snapshot may reach the ~900 KiB / 950 KiB Kubernetes
	// Secret budget; after JSON + AES-256-GCM + Base64 the ciphertext stays within
	// the 1400000-character bound, so a ~100,000-character value must be accepted.
	expectAccepted(t, db, "large resolved env snapshot within the bound",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, encrypted_resolved_env, source, environment_id, deployment_id)
		VALUES (1, 22, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', ?, 'DEPLOY', 10, 22)`, encV1FixtureOf(100000))
	expectRejected(t, db, codeCheckViolation, "resolved env beyond the 1400000-character bound",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, encrypted_resolved_env, source, environment_id, deployment_id)
		VALUES (1, 22, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', ?, 'DEPLOY', 10, 22)`, encV1FixtureOf(1400001))

	// deployment_operations: hook barrier pairing.
	expectAccepted(t, db, "operation without hook state",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id)
		VALUES (1, 31, 1, 1, 'DEPLOY', 'QUEUED', 10, 31)`)
	expectAccepted(t, db, "operation with an armed hook job",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, hook_state, hook_job_uid, environment_id, deployment_id)
		VALUES (1, 32, 1, 1, 'DEPLOY', 'APPLYING', 'ARMED', 'hook-job-uid-1', 10, 32)`)
	expectAccepted(t, db, "operation with a succeeded hook job",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, hook_state, hook_job_uid, environment_id, deployment_id)
		VALUES (1, 31, 1, 2, 'DEPLOY', 'SUCCEEDED', 'SUCCEEDED', 'hook-job-uid-2', 10, 31)`)
	expectRejected(t, db, codeCheckViolation, "hook state without a job uid",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, hook_state, environment_id, deployment_id)
		VALUES (1, 33, 1, 1, 'DEPLOY', 'APPLYING', 'RUNNING', 10, 33)`)
	expectRejected(t, db, codeCheckViolation, "hook job uid without a hook state",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, hook_job_uid, environment_id, deployment_id)
		VALUES (1, 33, 1, 1, 'DEPLOY', 'APPLYING', 'hook-job-uid-3', 10, 33)`)
	expectRejected(t, db, codeCheckViolation, "unknown hook state",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, hook_state, hook_job_uid, environment_id, deployment_id)
		VALUES (1, 33, 1, 1, 'DEPLOY', 'APPLYING', 'WAITING', 'hook-job-uid-4', 10, 33)`)
	// Empty hook state keeps defaulting so existing write paths stay valid.
	var hookState, hookJobUID string
	if err := db.Raw(`SELECT hook_state, hook_job_uid FROM deployment_operations
		WHERE deployment_id = 31 AND generation = 1`).Row().Scan(&hookState, &hookJobUID); err != nil {
		t.Fatal(err)
	}
	if hookState != "" || hookJobUID != "" {
		t.Errorf("hook defaults = %q/%q, want ''/'\"'", hookState, hookJobUID)
	}
}

func TestCheckConstraintsClusters(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Unready cluster with defaults is accepted.
	expectAccepted(t, db, "unready cluster",
		`INSERT INTO clusters (name, worker_id) VALUES ('Primary Cluster', 'worker-primary')`)
	// Ready cluster with full readiness facts (cluster_uid, os, arch, last_seen).
	expectAccepted(t, db, "ready cluster with facts",
		`INSERT INTO clusters (name, worker_id, cluster_uid, os, arch, last_seen, runtime_ready)
		 VALUES ('Ready Cluster', 'worker-ready', 'kube-uid-1', 'linux', 'amd64', now(), TRUE)`)

	// Duplicate worker_id is rejected by uk_clusters_worker_id.
	expectRejected(t, db, codeUniqueViolation, "duplicate worker_id",
		`INSERT INTO clusters (name, worker_id) VALUES ('Duplicate Worker', 'worker-primary')`)
	// Readiness flags require cluster_uid, os, arch, and last_seen.
	expectRejected(t, db, codeCheckViolation, "ready cluster missing cluster_uid",
		`INSERT INTO clusters (name, worker_id, cluster_uid, os, arch, last_seen, runtime_ready)
		 VALUES ('Missing UID', 'worker-no-uid', '', 'linux', 'amd64', now(), TRUE)`)
	expectRejected(t, db, codeCheckViolation, "invalid cluster status",
		`INSERT INTO clusters (name, worker_id, status) VALUES ('Bad Status', 'worker-bad', 'OFFLINE')`)
}

func TestCheckConstraintsEnvironments(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// A valid environment is accepted and gets the documented defaults.
	var description, repositoryPrefix, baseDomain string
	var defaultCPU, defaultMemory, limitCPU, limitMemory int64
	var autoRecovery, isDefault bool
	var sortOrder int32
	var revision int64
	if err := db.Raw(`INSERT INTO environments (slug, name, registry_id)
		VALUES ('staging', 'Staging', 1)
		RETURNING description, repository_prefix, base_domain,
			resource_default_cpu_millis, resource_default_memory_mib,
			resource_limit_cpu_millis, resource_limit_memory_mib,
			auto_recovery_enabled, sort_order, is_default, revision`).Row().Scan(
		&description, &repositoryPrefix, &baseDomain,
		&defaultCPU, &defaultMemory, &limitCPU, &limitMemory,
		&autoRecovery, &sortOrder, &isDefault, &revision); err != nil {
		t.Fatalf("valid environment must be accepted: %v", err)
	}
	if description != "" || repositoryPrefix != "" || baseDomain != "" ||
		defaultCPU != 250 || defaultMemory != 256 || limitCPU != 2000 || limitMemory != 2048 ||
		autoRecovery || sortOrder != 100 || isDefault || revision != 1 {
		t.Errorf("environment defaults = description %q prefix %q domain %q resources %d/%d/%d/%d recovery %v sort %d default %v revision %d",
			description, repositoryPrefix, baseDomain, defaultCPU, defaultMemory, limitCPU, limitMemory,
			autoRecovery, sortOrder, isDefault, revision)
	}
	// Optional dedicated build_cluster_id is accepted.
	expectAccepted(t, db, "environment with dedicated build cluster",
		`INSERT INTO environments (slug, name, build_cluster_id, registry_id)
		 VALUES ('qa', 'QA', 2, 1)`)
	// The maximum-length slug is accepted.
	expectAccepted(t, db, "20-character slug",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES (?, 'Long Slug', 1)`, strings.Repeat("a", 20))

	// Slug uniqueness.
	expectRejected(t, db, codeUniqueViolation, "duplicate slug",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('staging', 'Another Staging', 1)`)

	// Slug format mirrors the shared naming rule.
	expectRejected(t, db, codeCheckViolation, "uppercase slug",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('Prod', 'Bad Slug', 1)`)
	expectRejected(t, db, codeCheckViolation, "slug with consecutive hyphens",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('a--b', 'Bad Slug', 1)`)
	expectRejected(t, db, codeCheckViolation, "slug with leading hyphen",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('-dev', 'Bad Slug', 1)`)
	expectRejected(t, db, codeCheckViolation, "overlong slug",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES (?, 'Bad Slug', 1)`, strings.Repeat("a", 21))

	// Display name bounds.
	expectRejected(t, db, codeCheckViolation, "blank name",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('blank-name', '   ', 1)`)
	expectRejected(t, db, codeCheckViolation, "overlong name",
		`INSERT INTO environments (slug, name, registry_id)
		 VALUES ('long-name', ?, 1)`, strings.Repeat("n", 65))

	// Resource defaults stay positive and limits bound the defaults.
	expectRejected(t, db, codeCheckViolation, "zero default cpu",
		`INSERT INTO environments (slug, name, registry_id, resource_default_cpu_millis)
		 VALUES ('zero-cpu', 'Zero CPU', 1, 0)`)
	expectRejected(t, db, codeCheckViolation, "cpu limit below the default",
		`INSERT INTO environments (slug, name, registry_id, resource_limit_cpu_millis)
		 VALUES ('low-limit', 'Low Limit', 1, 100)`)
	expectRejected(t, db, codeCheckViolation, "memory limit below the default",
		`INSERT INTO environments (slug, name, registry_id, resource_default_memory_mib, resource_limit_memory_mib)
		 VALUES ('low-mem', 'Low Memory', 1, 2048, 512)`)

	// Optimistic-lock revision stays positive.
	expectRejected(t, db, codeCheckViolation, "revision below one",
		`INSERT INTO environments (slug, name, registry_id, revision)
		 VALUES ('bad-rev', 'Bad Revision', 1, 0)`)

	// Exactly one default environment across the whole instance.
	expectAccepted(t, db, "first default environment",
		`INSERT INTO environments (slug, name, registry_id, is_default)
		 VALUES ('prod', 'Production', 1, TRUE)`)
	expectRejected(t, db, codeUniqueViolation, "second default environment",
		`INSERT INTO environments (slug, name, registry_id, is_default)
		 VALUES ('prodtwo', 'Second Default', 1, TRUE)`)
}

func TestCheckConstraintsEnvironmentClusters(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// Default cluster for environment 1 is accepted.
	expectAccepted(t, db, "default cluster for env 1",
		`INSERT INTO environment_clusters (environment_id, cluster_id, is_default) VALUES (1, 10, TRUE)`)
	// Multiple non-default clusters for the same environment are accepted.
	expectAccepted(t, db, "first non-default cluster for env 1",
		`INSERT INTO environment_clusters (environment_id, cluster_id, is_default) VALUES (1, 11, FALSE)`)
	expectAccepted(t, db, "second non-default cluster for env 1 (defaults to false)",
		`INSERT INTO environment_clusters (environment_id, cluster_id) VALUES (1, 12)`)

	// Duplicate (environment_id, cluster_id) pair is rejected by uk_environment_clusters_pair.
	expectRejected(t, db, codeUniqueViolation, "duplicate environment-cluster pair",
		`INSERT INTO environment_clusters (environment_id, cluster_id, is_default) VALUES (1, 11, FALSE)`)

	// A second default cluster for the same environment is rejected by uk_environment_clusters_default.
	expectRejected(t, db, codeUniqueViolation, "second default cluster for env 1",
		`INSERT INTO environment_clusters (environment_id, cluster_id, is_default) VALUES (1, 13, TRUE)`)

	// M:N: the same cluster can be bound (even as default) to another environment.
	expectAccepted(t, db, "same cluster as default in env 2",
		`INSERT INTO environment_clusters (environment_id, cluster_id, is_default) VALUES (2, 10, TRUE)`)
}

func TestCheckConstraintsApplicationEnvironments(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// An enabled pair is accepted and defaults to ACTIVE.
	var status string
	if err := db.Raw(`INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES (1, 1, 1) RETURNING status`).Row().Scan(&status); err != nil {
		t.Fatalf("valid application environment must be accepted: %v", err)
	}
	if status != "ACTIVE" {
		t.Errorf("application environment default status = %q, want ACTIVE", status)
	}
	// The same application may enable another environment.
	expectAccepted(t, db, "second environment for the same application",
		`INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES (1, 1, 2)`)

	// One row per (application, environment).
	expectRejected(t, db, codeUniqueViolation, "duplicate application environment",
		`INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES (1, 1, 1)`)

	// Status allowlist; DISABLED keeps the row without serving traffic.
	expectAccepted(t, db, "disabled application environment",
		`INSERT INTO application_environments (workspace_id, application_id, environment_id, status) VALUES (1, 3, 1, 'DISABLED')`)
	expectRejected(t, db, codeCheckViolation, "unknown status",
		`INSERT INTO application_environments (workspace_id, application_id, environment_id, status) VALUES (1, 4, 1, 'PAUSED')`)
}

// TestCheckConstraintsApplicationDeployments verifies the deployment-slot
// table: slug/name/suffix formats, the status and revision allowlists, the
// (application, environment, slug) uniqueness, and the column defaults.
func TestCheckConstraintsApplicationDeployments(t *testing.T) {
	db := testkit.OpenDatabase(t)

	insertBase := `INSERT INTO application_deployments
		(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
		VALUES (1, 1, 10, 1, '%s', '%s', 'a1b2c3')`
	expectAccepted(t, db, "built-in default deployment",
		fmt.Sprintf(insertBase, "default", "Default"))
	expectAccepted(t, db, "second deployment slot on the same application and environment",
		fmt.Sprintf(insertBase, "canary", "Canary"))
	expectRejected(t, db, codeUniqueViolation, "duplicate (application, environment, slug)",
		fmt.Sprintf(insertBase, "canary", "Another Canary"))
	expectAccepted(t, db, "same slug on another environment",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
			VALUES (1, 1, 1, 2, 'canary', 'Canary', 'd4e5f6')`)

	// Slug format and length (ck_application_deployments_slug).
	for _, slug := range []string{"", "Canary", "-dev", "dev-", "a--b", "a_b", strings.Repeat("a", 21)} {
		expectRejected(t, db, codeCheckViolation, fmt.Sprintf("invalid deployment slug %q", slug),
			`INSERT INTO application_deployments
				(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
				VALUES (1, 2, 10, 1, ?, 'Broken', 'a1b2c3')`, slug)
	}
	// Display name must be non-blank and at most 64 characters.
	expectRejected(t, db, codeCheckViolation, "blank deployment name",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
			VALUES (1, 2, 10, 1, 'worker', '   ', 'a1b2c3')`)
	expectRejected(t, db, codeCheckViolation, "overlong deployment name",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
			VALUES (1, 2, 10, 1, 'worker', ?, 'a1b2c3')`, strings.Repeat("n", 65))
	// Address suffix stays six lowercase alphanumeric characters.
	expectRejected(t, db, codeCheckViolation, "uppercase address suffix",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix)
			VALUES (1, 2, 10, 1, 'worker', 'Worker', 'ABC123')`)
	// Status allowlist and revision floor.
	expectRejected(t, db, codeCheckViolation, "unknown deployment status",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, status)
			VALUES (1, 2, 10, 1, 'worker', 'Worker', 'a1b2c3', 'DISABLED')`)
	expectRejected(t, db, codeCheckViolation, "revision below one",
		`INSERT INTO application_deployments
			(workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix, revision)
			VALUES (1, 2, 10, 1, 'worker', 'Worker', 'a1b2c3', 0)`)

	// Column defaults: ACTIVE status, revision 1, empty description.
	var status, description string
	var revision int64
	if err := db.Raw(`SELECT status, description, revision FROM application_deployments
		WHERE application_id = 1 AND environment_id = 10 AND slug = 'default'`).Row().Scan(&status, &description, &revision); err != nil {
		t.Fatal(err)
	}
	if status != "ACTIVE" || description != "" || revision != 1 {
		t.Errorf("application_deployments defaults: status=%q description=%q revision=%d, want ACTIVE/''/1", status, description, revision)
	}
}

// TestMultiDeploymentUniqueKeys verifies the deployment-scoped unique keys
// added for single-app multi-deployment: revision numbering, the
// single-active-operation rule, the one-runtime-state rule, the per-slot
// default-domain claim, and the per-deployment cleanup job all key on
// (application, environment, deployment_name) instead of the environment
// slot alone, so operations on one deployment never collide with another.
func TestMultiDeploymentUniqueKeys(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// runtime_config_revisions: revision numbering restarts per deployment slot.
	expectAccepted(t, db, "revision 1 of the default deployment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, revision, spec, environment_id, deployment_id) VALUES (1, 1, 1, '{}', 10, 1)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate revision 1 of the default deployment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, revision, spec, environment_id, deployment_id) VALUES (1, 1, 1, '{}', 10, 1)`)
	expectAccepted(t, db, "revision 1 of another deployment on the same environment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, deployment_name, revision, spec, environment_id, deployment_id) VALUES (1, 1, 'canary', 1, '{}', 10, 21)`)

	// deployment_operations: one active operation per (application, environment, deployment).
	expectAccepted(t, db, "active operation of the default deployment",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 1, 1, 'DEPLOY', 'QUEUED', 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "removed VERIFYING_INGRESS operation state",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 99, 1, 1, 'DEPLOY', 'VERIFYING_INGRESS', 10, 99)`)
	expectRejected(t, db, codeUniqueViolation, "second active operation of the default deployment",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 2, 2, 'DEPLOY', 'QUEUED', 10, 1)`)
	expectAccepted(t, db, "active operation of another deployment on the same environment",
		`INSERT INTO deployment_operations (workspace_id, application_id, deployment_name, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 'canary', 3, 1, 'DEPLOY', 'QUEUED', 10, 21)`)
	expectRejected(t, db, codeUniqueViolation, "second active operation of the canary deployment",
		`INSERT INTO deployment_operations (workspace_id, application_id, deployment_name, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 'canary', 4, 2, 'DEPLOY', 'QUEUED', 10, 21)`)

	// application_runtime_states: one runtime state per (application, environment, deployment).
	expectAccepted(t, db, "runtime state of the default deployment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 10, 1)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate runtime state of the default deployment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 10, 1)`)
	expectAccepted(t, db, "runtime state of another deployment on the same environment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, deployment_name, environment_id, deployment_id) VALUES (1, 1, 'canary', 10, 21)`)

	// application_domain_claims: one default-domain claim per (application, environment, deployment).
	expectAccepted(t, db, "default-domain claim of the default deployment",
		`INSERT INTO application_domain_claims (domain, workspace_id, application_id, is_default, environment_id, deployment_id) VALUES ('app.example.com', 1, 1, true, 10, 1)`)
	expectAccepted(t, db, "default-domain claim of another deployment on the same environment",
		`INSERT INTO application_domain_claims (domain, workspace_id, application_id, deployment_name, is_default, environment_id, deployment_id) VALUES ('canary.example.com', 1, 1, 'canary', true, 10, 21)`)
	expectRejected(t, db, codeUniqueViolation, "second default-domain claim of the default deployment",
		`INSERT INTO application_domain_claims (domain, workspace_id, application_id, is_default, environment_id, deployment_id) VALUES ('other.example.com', 1, 1, true, 10, 1)`)
	expectRejected(t, db, codeCheckViolation, "invalid deployment name on a domain claim",
		`INSERT INTO application_domain_claims (domain, workspace_id, application_id, deployment_name, environment_id, deployment_id) VALUES ('bad.example.com', 1, 1, 'Bad Name', 10, 21)`)

	// application_cleanup_jobs: NULL deployment_id is unique per (application, cluster)
	// and non-NULL deployment_id is unique per deployment without blocking whole-app jobs.
	expectAccepted(t, db, "whole-application cleanup job",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id) VALUES (1, 1, 1)`)
	expectAccepted(t, db, "whole-application cleanup job on second cluster",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id) VALUES (1, 1, 2)`)
	expectAccepted(t, db, "deployment-scoped cleanup job",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id, deployment_id) VALUES (1, 1, 1, 2)`)
	expectRejected(t, db, codeUniqueViolation, "second whole-application cleanup job on same cluster",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id) VALUES (1, 1, 1)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate deployment cleanup",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id, deployment_id) VALUES (1, 2, 1, 2)`)
	expectRejected(t, db, codeCheckViolation, "non-positive deployment id on cleanup job",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id, deployment_id) VALUES (1, 1, 1, 0)`)
	expectRejected(t, db, codeCheckViolation, "removed DELETED state on cleanup job",
		`INSERT INTO application_cleanup_jobs (workspace_id, application_id, cluster_id, state) VALUES (1, 1, 3, 'DELETED')`)

	// application_releases keeps history per deployment slot without a unique
	// key on the slot; both deployments accept independent release rows.
	expectAccepted(t, db, "release row of the default deployment",
		`INSERT INTO application_releases (workspace_id, application_id, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 1, 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 1)`)
	expectAccepted(t, db, "release row of another deployment on the same environment",
		`INSERT INTO application_releases (workspace_id, application_id, deployment_name, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, environment_id, deployment_id) VALUES (1, 1, 'canary', 1, 'nginx:1.27', 'linux/amd64', '{}', '[]', 'DEPLOY', 10, 21)`)
}

// TestMultiEnvironmentUniqueKeys verifies the environment-scoped unique keys
// added for single-app multi-environment deployments: revision numbering,
// the single-active-operation rule, and the one-runtime-state rule now key on
// (application, environment) instead of application alone.
func TestMultiEnvironmentUniqueKeys(t *testing.T) {
	db := testkit.OpenDatabase(t)

	// runtime_config_revisions: revision numbering restarts per environment.
	expectAccepted(t, db, "first revision of the default environment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, revision, spec, environment_id, deployment_id) VALUES (1, 1, 1, '{}', 10, 1)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate revision of the default environment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, revision, spec, environment_id, deployment_id) VALUES (1, 1, 1, '{}', 10, 1)`)
	expectAccepted(t, db, "same revision on another environment",
		`INSERT INTO runtime_config_revisions (workspace_id, application_id, environment_id, revision, spec, deployment_id) VALUES (1, 1, 1, 1, '{}', 20)`)

	// deployment_operations: one active operation per (application, environment).
	expectAccepted(t, db, "active operation on the default environment",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 1, 1, 'DEPLOY', 'QUEUED', 10, 1)`)
	expectRejected(t, db, codeUniqueViolation, "second active operation on the default environment",
		`INSERT INTO deployment_operations (workspace_id, application_id, release_id, generation, action, state, environment_id, deployment_id) VALUES (1, 1, 2, 2, 'DEPLOY', 'QUEUED', 10, 1)`)
	expectAccepted(t, db, "active operation on another environment",
		`INSERT INTO deployment_operations (workspace_id, application_id, environment_id, release_id, generation, action, state, deployment_id) VALUES (1, 1, 1, 3, 1, 'DEPLOY', 'QUEUED', 20)`)

	// application_runtime_states: one runtime state per (application, environment).
	expectAccepted(t, db, "runtime state of the default environment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 10, 1)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate runtime state of the default environment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 10, 1)`)
	expectAccepted(t, db, "runtime state of another environment",
		`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id) VALUES (1, 1, 1, 20)`)

	// database_backup_policies: one policy per (application, environment).
	expectAccepted(t, db, "backup policy on the default environment",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 1, 'POSTGRES', '0 2 * * *', 10, 1)`)
	expectAccepted(t, db, "backup policy on another environment",
		`INSERT INTO database_backup_policies (workspace_id, application_id, environment_id, engine, cron_expr, deployment_id) VALUES (1, 1, 1, 'POSTGRES', '0 2 * * *', 20)`)
	expectRejected(t, db, codeUniqueViolation, "duplicate backup policy on the default environment",
		`INSERT INTO database_backup_policies (workspace_id, application_id, engine, cron_expr, environment_id, deployment_id) VALUES (1, 1, 'MYSQL', '0 3 * * *', 10, 1)`)
}

func TestIsolatedSchemasMigrateConcurrently(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	baseCfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	admin := sql.OpenDB(stdlib.GetConnector(*baseCfg))
	admin.SetMaxOpenConns(2)
	defer func() { _ = admin.Close() }()

	const workers = 6
	schemas := make([]string, workers)
	base := time.Now().UnixNano()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := range workers {
		schema := fmt.Sprintf("yumme_goose_conc_%d_%d", base, i)
		schemas[i] = schema
		id := pgx.Identifier{schema}.Sanitize()
		if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cleanCancel()
			_, _ = admin.ExecContext(cleanCtx, "DROP SCHEMA IF EXISTS "+id+" CASCADE")
		})
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	// Prepare one connection per schema up front; each goroutine only touches
	// its own connection, so there is no shared mutable state after spawn.
	conns := make([]*sql.DB, workers)
	for i, schema := range schemas {
		cfg := baseCfg.Copy()
		cfg.RuntimeParams["search_path"] = schema
		conns[i] = sql.OpenDB(stdlib.GetConnector(*cfg))
		conns[i].SetMaxOpenConns(2)
	}
	for _, conn := range conns {
		wg.Add(1)
		go func(conn *sql.DB) {
			defer wg.Done()
			defer func() { _ = conn.Close() }()
			errs <- migrations.ApplySQL(ctx, conn)
		}(conn)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent isolated-schema migration failed: %v", err)
		}
	}
}

// SQLSTATE codes used by the acceptance/rejection assertions below.
const (
	codeCheckViolation   = "23514"
	codeUniqueViolation  = "23505"
	codeNotNullViolation = "23502"
)

// hexOf returns a zero-padded lowercase hex string of the given width seeded by
// n, usable as a fixture for digest-shaped columns (sha256, token hashes).
func hexOf(n, width int) string {
	return fmt.Sprintf("%0*x", width, n)
}

// encV1Fixture returns a placeholder ciphertext that satisfies the ENC(v1.…)
// CHECK format shared by all reversible-encrypted columns.
func encV1Fixture() string {
	return "ENC(v1." + strings.Repeat("A", 42) + ")"
}

// encV2Fixture returns a placeholder ciphertext that satisfies the ENC(v2.…)
// deterministic-searchable CHECK format (users.email / users.phone).
func encV2Fixture() string {
	return "ENC(v2." + strings.Repeat("B", 40) + ")"
}

// encV1FixtureOf returns a placeholder ENC(v1.…)-format ciphertext of exactly
// totalLen characters, usable for length-boundary CHECK assertions.
func encV1FixtureOf(totalLen int) string {
	const overhead = len("ENC(v1.)")
	if totalLen < overhead {
		totalLen = overhead
	}
	return "ENC(v1." + strings.Repeat("A", totalLen-overhead) + ")"
}

// expectAccepted runs the statement and fails the test when the database rejects it.
func expectAccepted(t *testing.T, db *gorm.DB, scenario, query string, args ...interface{}) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Errorf("%s: expected success, got %v", scenario, err)
	}
}

// expectRejected runs the statement and fails the test unless PostgreSQL rejects
// it with the given SQLSTATE code.
func expectRejected(t *testing.T, db *gorm.DB, code, scenario, query string, args ...interface{}) {
	t.Helper()
	err := db.Exec(query, args...).Error
	requirePgCode(t, err, code, scenario)
}

// requirePgCode asserts that err is a PostgreSQL error with the given SQLSTATE.
func requirePgCode(t *testing.T, err error, code, scenario string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: expected PostgreSQL %s violation, got success", scenario, code)
		return
	}
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != code {
		t.Errorf("%s: error = %v, want PostgreSQL %s", scenario, err, code)
	}
}

// Exercise the empty-database contract against PostgreSQL, including NULL-valued JSON expressions.
func TestCompactSchema(t *testing.T) {
	db := testkit.OpenDatabase(t)
	var columns int64
	if err := db.Raw("SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name <> 'goose_db_version'").Scan(&columns).Error; err != nil || columns != 652 {
		t.Fatalf("business columns: %d, %v", columns, err)
	}
	expectAccepted(t, db, "access_tokens non-empty scopes array",
		`INSERT INTO access_tokens(user_id,name,token_hash,auth_version,scopes,expires_at) VALUES (1,'tok',?,1,'["workspace:read","app:read"]'::jsonb,now()+interval '1 hour')`, hexOf(1, 64))
	for _, bad := range []string{`[]`, `{}`, `null`} {
		expectRejected(t, db, codeCheckViolation, "access_tokens invalid scopes "+bad,
			`INSERT INTO access_tokens(user_id,name,token_hash,auth_version,scopes,expires_at) VALUES (1,'bad',?,1,?::jsonb,now()+interval '1 hour')`, hexOf(2, 64), bad)
		expectRejected(t, db, codeCheckViolation, "oauth_grants invalid scopes "+bad,
			`INSERT INTO oauth_grants(user_id,oauth_client_id,resource,scopes,auth_version,expires_at) VALUES (1,1,'https://example.test/api',?::jsonb,1,now()+interval '1 hour')`, bad)
	}
	expectAccepted(t, db, "oauth_grants non-empty scopes array",
		`INSERT INTO oauth_grants(user_id,oauth_client_id,resource,scopes,auth_version,expires_at) VALUES (1,1,'https://example.test/api','["workspace:read"]'::jsonb,1,now()+interval '1 hour')`)
	for _, spec := range []string{`{"id":"demo","category":"APP","name":"Demo"}`, `{"id":"demo","category":"APP","name":true,"summary":"Demo"}`, `{"id":"demo","category":"APP","name":"Demo","summary":null}`, `{"id":"other","category":"APP","name":"Demo","summary":"Demo"}`, `{"id":"demo","category":"DATABASE","name":"Demo","summary":"Demo"}`} {
		expectRejected(t, db, codeCheckViolation, "invalid catalog identity or display text", "INSERT INTO catalog_templates(slug,category,spec) VALUES ('demo','APP',?::jsonb)", spec)
	}
	for _, name := range []string{"invalid--slug", strings.Repeat("s", 31)} {
		expectRejected(t, db, codeCheckViolation, "invalid application name", "INSERT INTO applications(workspace_id,name) VALUES (1,?)", name)
		expectRejected(t, db, codeCheckViolation, "invalid workspace slug", "INSERT INTO workspaces(name,slug) VALUES ('Demo',?)", name)
	}
	expectRejected(t, db, codeCheckViolation, "unbound environment", "INSERT INTO runtime_config_revisions(workspace_id,application_id,environment_id,deployment_id,revision,spec) VALUES(1,1,0,1,1,'{}')")
	expectRejected(t, db, codeCheckViolation, "oversized UTF-8 key", "INSERT INTO idempotency_keys(actor_id, action, key, fingerprint, result_id,expires_at) VALUES(1,'create',?,repeat('a',64),1,now()+interval '1 hour')", strings.Repeat("界", 43))
}

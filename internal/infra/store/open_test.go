package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/store/query"
	"github.com/yumme-dev/yumme/migrations"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var schemaSequence atomic.Int64

func TestOpenRejectsEmptyDatabaseURL(t *testing.T) {
	if _, err := Open(context.Background(), ""); err == nil {
		t.Fatal("空数据库配置必须拒绝")
	}
}

// 每个测试独占一个临时 schema，禁止清空 TEST_DATABASE_URL 所指数据库的既有表。
func isolatedDatabase(t *testing.T) (string, *sql.DB, *pgx.ConnConfig) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("未设置 TEST_DATABASE_URL")
	}
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	admin := sql.OpenDB(stdlib.GetConnector(*config))
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := admin.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("yumme_store_test_%d_%d", time.Now().UnixNano(), schemaSequence.Add(1))
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !strings.HasPrefix(schema, "yumme_store_test_") {
			t.Error("拒绝清理不属于本测试的 schema")
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if _, err := admin.ExecContext(cleanupCtx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("清理测试 schema: %v", err)
		}
	})
	config.RuntimeParams["search_path"] = schema
	dsn := stdlib.RegisterConnConfig(config)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(dsn) })
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return dsn, db, config
}

func openIsolatedStore(t *testing.T) *gorm.DB {
	t.Helper()
	dsn, _, _ := isolatedDatabase(t)
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close(db) })
	return db
}

func TestSQLDebugLogsOmitParametersAndDatabaseErrorDetails(t *testing.T) {
	var output bytes.Buffer
	previousLogger := logger.Default
	t.Cleanup(func() { logger.Default = previousLogger })
	logger.Default = logger.New(log.New(&output, "", 0), logger.Config{LogLevel: logger.Info})
	t.Setenv("YUMME_GORM_DEBUG", "1")
	db := openIsolatedStore(t).Debug()
	const input = "测试用敏感参数"

	var actual string
	if err := db.Raw("SELECT CAST(? AS text)", input).Scan(&actual).Error; err != nil || actual != input {
		t.Fatalf("调试日志不得改变查询结果: %v", err)
	}
	if log := output.String(); !strings.Contains(log, "CAST($1 AS text)") || strings.Contains(log, input) {
		t.Error("SQL 调试日志应保留占位符并省略参数值")
	}

	output.Reset()
	err := db.Exec("SELECT CAST(CAST(? AS text) AS integer)", input).Error
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "22P02" {
		t.Fatal("数据库错误应完整返回调用方")
	}
	if log := output.String(); !strings.Contains(log, "SQLSTATE 22P02") || strings.Contains(log, input) {
		t.Error("SQL 错误日志应保留 SQLSTATE 并省略数据库错误正文")
	}
}

func TestMigrationsAreVersionedAndRepeatable(t *testing.T) {
	_, db, _ := isolatedDatabase(t)
	ctx := context.Background()
	for range 2 {
		if err := migrations.ApplySQL(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	var count, version int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count, &version); err != nil {
		t.Fatal(err)
	}
	if count != 1 || version != 1 {
		t.Fatalf("applied %d migrations, highest version %d, want the single consolidated 30-table baseline (01_init.sql, Goose version 1)", count, version)
	}
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name <> 'goose_db_version'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 30 {
		t.Fatalf("business table count = %d, want 30", tables)
	}
}

func TestMigrationsSerializeConcurrentEntrypoints(t *testing.T) {
	_, db, _ := isolatedDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	errors := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			errors <- migrations.ApplySQL(ctx, db)
		}()
	}
	close(start)
	for range 2 {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
}

func TestBaselineRollsBackOnExistingTable(t *testing.T) {
	_, db, _ := isolatedDatabase(t)
	ctx := context.Background()
	// 基线首张表已存在时，整个基线必须失败：既不登记版本，也不能建出后续表。
	if _, err := db.ExecContext(ctx, `CREATE TABLE users(id BIGINT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.ApplySQL(ctx, db); err == nil {
		t.Fatal("基线遇到同名表时必须失败")
	}
	var applied, workspacesCreated bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id > 0 AND is_applied),
			to_regclass('workspaces') IS NOT NULL`).Scan(&applied, &workspacesCreated); err != nil {
		t.Fatal(err)
	}
	if applied || workspacesCreated {
		t.Fatal("失败的基线不能登记为已应用或留下部分结构")
	}
}

// createFixture 建立两个工作空间、各一个同名应用，供约束与事务测试复用。
// address_suffix 有格式 CHECK（6 位小写字母数字），每个应用必须带一个合法值。
func createFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, value := range []any{
		&model.User{ID: "101", Username: "alice", PasswordHash: "test-hash", Status: "ACTIVE", AuthVersion: 1},
		&model.Workspace{ID: "201", Name: "空间甲", Slug: "space-a", Status: "ACTIVE", Revision: 1},
		&model.Workspace{ID: "202", Name: "空间乙", Slug: "space-b", Status: "ACTIVE", Revision: 1},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "101", Role: "admin"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "gateway", AddressSuffix: "a1b2c3", Status: "ACTIVE", Revision: 1},
		&model.Application{ID: "302", WorkspaceID: "202", Name: "gateway", AddressSuffix: "d4e5f6", Status: "ACTIVE", Revision: 1},
	} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func requirePostgresCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != code {
		t.Fatalf("错误 = %v，期望 PostgreSQL %s", err, code)
	}
}

func TestBusinessConstraintsRemainEnforced(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	requirePostgresCode(t, db.Create(&model.Application{WorkspaceID: "201", Name: "gateway", AddressSuffix: "z9z9z9"}).Error, "23505")
	requirePostgresCode(t, db.Create(&model.User{Username: "ALICE", PasswordHash: "hash"}).Error, "23514")
	requirePostgresCode(t, db.Create(&model.User{Username: "alice", PasswordHash: "hash"}).Error, "23505")
}

func TestAccessTokenRoundTripAndUniqueness(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	token := model.AccessToken{ID: "501", UserID: "101", Name: "测试凭证", TokenHash: fingerprint("token-501"), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	var got model.AccessToken
	if err := db.First(&got, "id = ?", token.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.Name != "测试凭证" || got.AuthVersion != 1 {
		t.Fatalf("AccessToken 未正确回读: %#v", got)
	}
	requirePostgresCode(t, db.Create(&model.AccessToken{ID: "503", UserID: "101", Name: "重复摘要", TokenHash: fingerprint("token-501"), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}).Error, "23505")
}

func TestGeneratedQueryKeepsSerializationAndTransactionBoundary(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	ctx := context.Background()
	queries := query.Use(db)
	token := &model.AccessToken{ID: "502", UserID: "101", Name: "生成查询", TokenHash: fingerprint("token-502"), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := queries.AccessToken.WithContext(ctx).Create(token); err != nil {
		t.Fatal(err)
	}
	got, err := queries.AccessToken.WithContext(ctx).Where(queries.AccessToken.ID.Eq(token.ID)).First()
	if err != nil || got.Name != "生成查询" {
		t.Fatalf("生成 DAO 回读错误: %#v, %v", got, err)
	}
	rollback := errors.New("撤销事务")
	err = queries.Transaction(func(tx *query.Query) error {
		if err := tx.AuditEvent.WithContext(ctx).Create(&model.AuditEvent{ID: "601", ActorID: "101", Action: "account.token.create", ObjectType: "token", ObjectID: token.ID, Result: "SUCCESS"}); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	count, err := queries.AuditEvent.WithContext(ctx).Where(queries.AuditEvent.ID.Eq("601")).Count()
	if err != nil || count != 0 {
		t.Fatalf("生成 DAO 未保持事务边界: count=%d, %v", count, err)
	}
}

// TestConditionalOneTimeTokenConsumptionHasOneWinner 验证一次性令牌的条件消费
// 与旧邀请消费同一语义：并发竞争下只允许一个写入方成功。
func TestConditionalOneTimeTokenConsumptionHasOneWinner(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	token := model.OneTimeToken{ID: "701", Purpose: model.TokenPurposeUserActivate, TargetID: "101", TokenHash: fingerprint("activation-token"), ExpiresAt: time.Now().Add(time.Hour), CreatedBy: "101"}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int64
	var workers sync.WaitGroup
	errors := make(chan error, 2)
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			result := db.Model(&model.OneTimeToken{}).
				Where("id = ? AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at > NOW()", token.ID).
				Updates(map[string]any{"consumed_at": time.Now().UTC(), "updated_at": time.Now().UTC()})
			if result.Error != nil {
				errors <- result.Error
				return
			}
			winners.Add(result.RowsAffected)
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	if winners.Load() != 1 {
		t.Fatalf("一次性令牌消费成功次数 = %d，期望 1", winners.Load())
	}
}

// TestOneTimeTokenConstraints 验证 30 表基线的一次性令牌约束：摘要唯一、用途
// 受 CHECK 限制、终态互斥（consumed 与 revoked 不能同时成立）。
func TestOneTimeTokenConstraints(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	base := model.OneTimeToken{ID: "702", Purpose: model.TokenPurposePasswordReset, TargetID: "101", TokenHash: fingerprint("reset-token"), ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&base).Error; err != nil {
		t.Fatal(err)
	}
	requirePostgresCode(t, db.Create(&model.OneTimeToken{ID: "703", Purpose: model.TokenPurposePasswordReset, TargetID: "101", TokenHash: fingerprint("reset-token"), ExpiresAt: time.Now().Add(time.Hour)}).Error, "23505")
	requirePostgresCode(t, db.Create(&model.OneTimeToken{ID: "704", Purpose: "UNKNOWN_PURPOSE", TargetID: "101", TokenHash: fingerprint("unknown-purpose"), ExpiresAt: time.Now().Add(time.Hour)}).Error, "23514")
	now := time.Now().UTC()
	requirePostgresCode(t, db.Create(&model.OneTimeToken{ID: "705", Purpose: model.TokenPurposeWorkerRegister, TargetID: "101", TokenHash: fingerprint("terminal-token"), ExpiresAt: now.Add(time.Hour), ConsumedAt: &now, RevokedAt: &now}).Error, "23514")
}

func TestRevisionConditionalUpdateHasOneWinner(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	var winners atomic.Int64
	var workers sync.WaitGroup
	failures := make(chan error, 2)
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			result := db.Model(&model.Application{}).
				Where("workspace_id = ? AND id = ? AND revision = ?", "201", "301", 1).
				Updates(map[string]any{"description": "更新后", "revision": gorm.Expr("revision + 1")})
			if result.Error != nil {
				failures <- result.Error
				return
			}
			winners.Add(result.RowsAffected)
		}()
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if winners.Load() != 1 {
		t.Fatalf("同一 revision 更新成功次数 = %d，期望 1", winners.Load())
	}
	var application model.Application
	if err := db.First(&application, "id = ?", "301").Error; err != nil {
		t.Fatal(err)
	}
	if application.Revision != 2 {
		t.Fatalf("revision = %d，期望 2", application.Revision)
	}
}

func TestTransactionRollsBackDomainChangeAndAuditTogether(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	rollback := errors.New("主动回滚")
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Application{}).Where("id = ? AND revision = ?", "301", 1).Updates(map[string]any{"description": "未提交", "revision": 2}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.AuditEvent{ID: "602", ActorID: "101", Action: "application.update", ObjectType: "application", ObjectID: "301", Result: "SUCCESS", Metadata: map[string]any{"revision": "2"}}).Error; err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	var application model.Application
	if err := db.First(&application, "id = ?", "301").Error; err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&model.AuditEvent{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if application.Revision != 1 || application.Description != "" || count != 0 {
		t.Fatalf("回滚未完整生效: %#v, audit_count=%d", application, count)
	}
}

// TestAuditEventWritesNullActorAndObjectMetadata 验证审计事件的两个新契约：
// 空 actor 落库为 NULL（系统/worker 事件），nil metadata 落库为 '{}' 对象。
func TestAuditEventWritesNullActorAndObjectMetadata(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)
	systemEvent := model.AuditEvent{ID: "603", Action: "system.prune", ObjectType: "system", ObjectID: "run-1", Result: "SUCCESS"}
	if err := db.Create(&systemEvent).Error; err != nil {
		t.Fatal(err)
	}
	var actorID *string
	var metadata string
	if err := db.Raw("SELECT actor_id, metadata::text FROM audit_events WHERE id = ?", "603").Row().Scan(&actorID, &metadata); err != nil {
		t.Fatal(err)
	}
	if actorID != nil {
		t.Fatalf("系统事件 actor_id 必须为 NULL: %v", *actorID)
	}
	if metadata != "{}" {
		t.Fatalf("nil metadata 必须落库为 {} 对象: %s", metadata)
	}

	actorEvent := model.AuditEvent{ID: "604", ActorID: "101", Action: "workspace.update", ObjectType: "workspace", ObjectID: "201", Result: "SUCCESS", Metadata: map[string]any{"slug": "space-a"}}
	if err := db.Create(&actorEvent).Error; err != nil {
		t.Fatal(err)
	}
	var got model.AuditEvent
	if err := db.First(&got, "id = ?", "604").Error; err != nil {
		t.Fatal(err)
	}
	if got.ActorID != "101" || got.Metadata["slug"] != "space-a" {
		t.Fatalf("审计事件回读错误: actor=%q metadata=%#v", got.ActorID, got.Metadata)
	}
}

// TestInstanceSettingRoundTrip 验证分组实例配置的契约：value JSONB 对象回读、
// encrypted_secrets 空串落 NULL、group_key 唯一、revision 默认 1、nil value 落 '{}'。
func TestInstanceSettingRoundTrip(t *testing.T) {
	db := openIsolatedStore(t)
	setting := model.InstanceSetting{ID: "801", GroupKey: model.SettingGroupExecutionPolicy, Value: map[string]any{"max_parallel": "4"}}
	if err := db.Create(&setting).Error; err != nil {
		t.Fatal(err)
	}
	var encryptedSecrets *string
	var valueText string
	if err := db.Raw("SELECT encrypted_secrets, value::text FROM instance_settings WHERE id = ?", "801").Row().Scan(&encryptedSecrets, &valueText); err != nil {
		t.Fatal(err)
	}
	if encryptedSecrets != nil {
		t.Fatalf("空串 encrypted_secrets 必须落库为 NULL: %v", *encryptedSecrets)
	}
	var got model.InstanceSetting
	if err := db.First(&got, "id = ?", "801").Error; err != nil {
		t.Fatal(err)
	}
	if got.Revision != 1 || got.Value["max_parallel"] != "4" {
		t.Fatalf("实例配置回读错误: revision=%d value=%#v", got.Revision, got.Value)
	}

	// group_key 唯一；同组重复插入必须被拒绝。
	requirePostgresCode(t, db.Create(&model.InstanceSetting{ID: "802", GroupKey: model.SettingGroupExecutionPolicy, Value: map[string]any{}}).Error, "23505")

	// nil value 必须落库为 '{}' 对象（default tag 省略列，数据库默认值生效）。
	empty := model.InstanceSetting{ID: "803", GroupKey: model.SettingGroupRetention}
	if err := db.Create(&empty).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw("SELECT value::text FROM instance_settings WHERE id = ?", "803").Row().Scan(&valueText); err != nil {
		t.Fatal(err)
	}
	if valueText != "{}" {
		t.Fatalf("nil value 必须落库为 {} 对象: %s", valueText)
	}
}

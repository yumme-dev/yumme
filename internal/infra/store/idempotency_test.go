package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

// fingerprint computes the SHA-256 hex digest the callers use as the request
// payload fingerprint.
func fingerprint(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

func TestIdempotencyKeyRoundTripAndConflict(t *testing.T) {
	db := openIsolatedStore(t)
	ctx := context.Background()
	createFixture(t, db)

	// 首次查询必须未命中。
	resultID, found, err := LookupIdempotencyKey(db, "201", "101", "build.create", "req-1", fingerprint("payload-1"))
	if found || resultID != "" || err != nil {
		t.Fatalf("未登记的键必须未命中: resultID=%q found=%v err=%v", resultID, found, err)
	}

	// 登记后同一指纹命中并返回原结果 ID。
	if err := RecordIdempotencyKey(db, "201", "101", "build.create", "req-1", fingerprint("payload-1"), "901", 0); err != nil {
		t.Fatal(err)
	}
	resultID, found, err = LookupIdempotencyKey(db, "201", "101", "build.create", "req-1", fingerprint("payload-1"))
	if err != nil || !found || resultID != "901" {
		t.Fatalf("登记后必须命中: resultID=%q found=%v err=%v", resultID, found, err)
	}

	// 同键不同载荷必须冲突，且冲突错误可被 errors.Is 识别。
	_, _, err = LookupIdempotencyKey(db, "201", "101", "build.create", "req-1", fingerprint("payload-2"))
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("不同指纹必须报冲突: %v", err)
	}

	// ttl <= 0 必须回退到默认 TTL。
	var row model.IdempotencyKey
	if err := db.Where("workspace_id = 201 AND actor_id = 101 AND action = ? AND \"key\" = ?", "build.create", "req-1").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if margin := 24*time.Hour - 5*time.Minute; row.ExpiresAt.Before(time.Now().Add(margin)) {
		t.Fatalf("默认 TTL 必须约 24 小时: expires_at=%v", row.ExpiresAt)
	}

	// 未过期的键不能被清理任务删除。
	removed, err := PruneExpiredIdempotencyKeys(ctx, db, time.Now())
	if err != nil || removed != 0 {
		t.Fatalf("未过期行不能被清理: removed=%d err=%v", removed, err)
	}
}

func TestIdempotencyKeyInstanceScopeAndIsolation(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)

	// 空 workspace 必须归一化为实例哨兵 0 并落库为 0。
	if err := RecordIdempotencyKey(db, "", "101", "instance.update", "req-instance", fingerprint("instance"), "911", time.Hour); err != nil {
		t.Fatal(err)
	}
	var row model.IdempotencyKey
	if err := db.Where("action = ? AND \"key\" = ?", "instance.update", "req-instance").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.WorkspaceID != "0" {
		t.Fatalf("实例级登记的 workspace_id = %q，期望 \"0\"", row.WorkspaceID)
	}
	// 显式 "0" 与空 workspace 必须指向同一业务键。
	resultID, found, err := LookupIdempotencyKey(db, "0", "101", "instance.update", "req-instance", fingerprint("instance"))
	if err != nil || !found || resultID != "911" {
		t.Fatalf("显式 \"0\" 必须命中实例级登记: resultID=%q found=%v err=%v", resultID, found, err)
	}

	// 同一 actor/action/key 在不同空间互相独立。
	if err := RecordIdempotencyKey(db, "201", "101", "instance.update", "req-instance", fingerprint("space-a"), "912", time.Hour); err != nil {
		t.Fatal(err)
	}
	resultID, found, err = LookupIdempotencyKey(db, "201", "101", "instance.update", "req-instance", fingerprint("space-a"))
	if err != nil || !found || resultID != "912" {
		t.Fatalf("空间级登记必须独立: resultID=%q found=%v err=%v", resultID, found, err)
	}
	// 实例哨兵键不受空间级登记影响。
	resultID, found, err = LookupIdempotencyKey(db, "", "101", "instance.update", "req-instance", fingerprint("instance"))
	if err != nil || !found || resultID != "911" {
		t.Fatalf("实例哨兵必须保持独立: resultID=%q found=%v err=%v", resultID, found, err)
	}
}

func TestIdempotencyKeyExpiredRowsAreAbsentAndReusable(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)

	// 直接插入一条已过期的行，模拟 TTL 已过但清理任务还没跑。expires_check
	// 要求 expires_at > created_at，所以过期行只能靠回填 created_at 构造。
	expired := model.IdempotencyKey{WorkspaceID: "201", ActorID: "101", Action: "deploy.create", Key: "req-expired", Fingerprint: fingerprint("old"), ResultID: "921", CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Hour)}
	if err := db.Create(&expired).Error; err != nil {
		t.Fatal(err)
	}

	// 查询把过期行视为未命中，并在同一写事务里删除，避免唯一键冲突。
	resultID, found, err := LookupIdempotencyKey(db, "201", "101", "deploy.create", "req-expired", fingerprint("old"))
	if found || resultID != "" || err != nil {
		t.Fatalf("过期行必须视为未命中: resultID=%q found=%v err=%v", resultID, found, err)
	}
	var count int64
	if err := db.Model(&model.IdempotencyKey{}).Where("action = ? AND \"key\" = ?", "deploy.create", "req-expired").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("过期行必须被查询删除: count=%d err=%v", count, err)
	}

	// 过期键可直接重新登记（同键、新载荷），不需要先跑清理任务。
	if err := RecordIdempotencyKey(db, "201", "101", "deploy.create", "req-expired", fingerprint("new"), "922", time.Hour); err != nil {
		t.Fatalf("过期键必须可直接复用: %v", err)
	}
	resultID, found, err = LookupIdempotencyKey(db, "201", "101", "deploy.create", "req-expired", fingerprint("new"))
	if err != nil || !found || resultID != "922" {
		t.Fatalf("复用后必须命中新结果: resultID=%q found=%v err=%v", resultID, found, err)
	}
	_, _, err = LookupIdempotencyKey(db, "201", "101", "deploy.create", "req-expired", fingerprint("old"))
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("复用后旧指纹必须冲突: %v", err)
	}

	// RecordIdempotencyKey 自己也会先清掉同键的过期行：先插入一条同键过期行，
	// 随后登记不得被唯一约束卡住。
	if err := db.Create(&model.IdempotencyKey{WorkspaceID: "201", ActorID: "101", Action: "deploy.create", Key: "req-recycle", Fingerprint: fingerprint("stale"), ResultID: "920", CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := RecordIdempotencyKey(db, "201", "101", "deploy.create", "req-recycle", fingerprint("newest"), "923", time.Hour); err != nil {
		t.Fatalf("登记前必须先删除同键过期行: %v", err)
	}
	resultID, found, err = LookupIdempotencyKey(db, "201", "101", "deploy.create", "req-recycle", fingerprint("newest"))
	if err != nil || !found || resultID != "923" {
		t.Fatalf("覆盖登记后必须命中: resultID=%q found=%v err=%v", resultID, found, err)
	}
}

func TestPruneExpiredIdempotencyKeysRemovesOnlyExpiredRows(t *testing.T) {
	db := openIsolatedStore(t)
	ctx := context.Background()
	createFixture(t, db)

	if err := RecordIdempotencyKey(db, "201", "101", "build.cancel", "req-live", fingerprint("live"), "931", time.Hour); err != nil {
		t.Fatal(err)
	}
	// 过期行不能靠 UPDATE 回填 expires_at 构造（expires_check 要求恒大于
	// created_at），直接插入一条回填 created_at 的已过期行。
	if err := db.Create(&model.IdempotencyKey{WorkspaceID: "201", ActorID: "101", Action: "build.cancel", Key: "req-dead", Fingerprint: fingerprint("dead"), ResultID: "932", CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}

	removed, err := PruneExpiredIdempotencyKeys(ctx, db, time.Now())
	if err != nil || removed != 1 {
		t.Fatalf("清理必须只删过期行: removed=%d err=%v", removed, err)
	}
	if _, found, err := LookupIdempotencyKey(db, "201", "101", "build.cancel", "req-live", fingerprint("live")); err != nil || !found {
		t.Fatalf("未过期行必须保留: found=%v err=%v", found, err)
	}
	if _, found, err := LookupIdempotencyKey(db, "201", "101", "build.cancel", "req-dead", fingerprint("dead")); found || err != nil {
		t.Fatalf("过期行必须已删除: found=%v err=%v", found, err)
	}
}

func TestIdempotencyKeyRejectsInvalidIdentities(t *testing.T) {
	db := openIsolatedStore(t)
	valid := fingerprint("payload")
	for _, test := range []struct {
		name        string
		workspaceID string
		actorID     string
		action      string
		key         string
		fingerprint string
	}{
		{name: "missing actor", workspaceID: "201", actorID: "", action: "build.create", key: "k", fingerprint: valid},
		{name: "missing action", workspaceID: "201", actorID: "101", action: "", key: "k", fingerprint: valid},
		{name: "missing key", workspaceID: "201", actorID: "101", action: "build.create", key: "", fingerprint: valid},
		{name: "bad fingerprint", workspaceID: "201", actorID: "101", action: "build.create", key: "k", fingerprint: "deadbeef"},
		{name: "bad actor", workspaceID: "201", actorID: "abc", action: "build.create", key: "k", fingerprint: valid},
		{name: "bad workspace", workspaceID: "not-a-number", actorID: "101", action: "build.create", key: "k", fingerprint: valid},
	} {
		if _, _, err := LookupIdempotencyKey(db, test.workspaceID, test.actorID, test.action, test.key, test.fingerprint); err == nil {
			t.Errorf("%s: 查询必须拒绝非法身份", test.name)
		}
		if err := RecordIdempotencyKey(db, test.workspaceID, test.actorID, test.action, test.key, test.fingerprint, "901", 0); err == nil {
			t.Errorf("%s: 登记必须拒绝非法身份", test.name)
		}
	}
}

func TestLookupIdempotencyKeyReadOnlyPreservesExpiredRow(t *testing.T) {
	db := openIsolatedStore(t)
	createFixture(t, db)

	expired := model.IdempotencyKey{
		WorkspaceID: "201",
		ActorID:     "101",
		Action:      "deploy.promote",
		Key:         "req-ro-expired",
		Fingerprint: fingerprint("old"),
		ResultID:    "941",
		CreatedAt:   time.Now().Add(-2 * time.Hour),
		ExpiresAt:   time.Now().Add(-time.Hour),
	}
	if err := db.Create(&expired).Error; err != nil {
		t.Fatal(err)
	}
	resultID, found, err := LookupIdempotencyKeyReadOnly(db, "201", "101", "deploy.promote", "req-ro-expired", fingerprint("old"))
	if err != nil || found || resultID != "" {
		t.Fatalf("expired read-only lookup should miss: resultID=%q found=%v err=%v", resultID, found, err)
	}
	var count int64
	if err := db.Model(&model.IdempotencyKey{}).Where("action = ? AND \"key\" = ?", "deploy.promote", "req-ro-expired").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("read-only lookup must not delete expired row: count=%d err=%v", count, err)
	}

	if err := RecordIdempotencyKey(db, "201", "101", "deploy.promote", "req-ro-live", fingerprint("live"), "942", time.Hour); err != nil {
		t.Fatal(err)
	}
	resultID, found, err = LookupIdempotencyKeyReadOnly(db, "201", "101", "deploy.promote", "req-ro-live", fingerprint("live"))
	if err != nil || !found || resultID != "942" {
		t.Fatalf("live read-only lookup should hit: resultID=%q found=%v err=%v", resultID, found, err)
	}
	if _, _, err := LookupIdempotencyKeyReadOnly(db, "201", "101", "deploy.promote", "req-ro-live", fingerprint("other")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("live read-only lookup with different fingerprint must conflict: %v", err)
	}
}

func TestValidIdempotencyKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		want bool
	}{
		{name: "empty", key: "", want: false},
		{name: "simple", key: "req-1", want: true},
		{name: "ascii-128-bytes", key: strings.Repeat("a", 128), want: true},
		{name: "ascii-129-bytes", key: strings.Repeat("a", 129), want: false},
		{name: "utf8-128-bytes", key: strings.Repeat("界", 42) + "ab", want: true},
		{name: "utf8-129-bytes", key: strings.Repeat("界", 43), want: false},
		{name: "leading-space", key: " req-1", want: false},
		{name: "trailing-space", key: "req-1 ", want: false},
		{name: "contains-nul", key: "req\x001", want: false},
		{name: "contains-cr", key: "req\r1", want: false},
		{name: "contains-lf", key: "req\n1", want: false},
		{name: "invalid-utf8", key: string([]byte{0xff, 0xfe}), want: false},
	} {
		if got := ValidIdempotencyKey(tc.key); got != tc.want {
			t.Errorf("%s: ValidIdempotencyKey = %v, want %v", tc.name, got, tc.want)
		}
	}
}

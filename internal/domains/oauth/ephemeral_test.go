package oauth

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ory/fosite"
	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// newStandaloneRedis is for ephemeral-store-only tests: it skips when
// TEST_REDIS_ADDR is unset so pure unit tests can run without Redis.
func newStandaloneRedis(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("未设置 TEST_REDIS_ADDR")
	}
	client := goredis.NewClient(&goredis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestEphemeralStoreRedisRoundTrip(t *testing.T) {
	redis := newStandaloneRedis(t)
	store := newEphemeralStore(redis)
	ctx := context.Background()
	// 每次运行生成唯一令牌，避免上一轮残留键污染断言。
	token1, err := security.NewToken("t1_")
	if err != nil {
		t.Fatal(err)
	}
	token2, err := security.NewToken("t2_")
	if err != nil {
		t.Fatal(err)
	}
	jti, err := security.NewToken("jti_")
	if err != nil {
		t.Fatal(err)
	}

	if err := store.set(ctx, consentKey(token1), `{"a":1}`, consentTTL); err != nil {
		t.Fatal(err)
	}
	// 键名使用 sha256 摘要，Redis 快照或键枚举不暴露可用令牌。
	raw, err := redis.Get(ctx, consentKey(token1)).Result()
	if err != nil || raw != `{"a":1}` {
		t.Fatalf("redis 读取=%q %v", raw, err)
	}
	ttl, err := redis.TTL(ctx, consentKey(token1)).Result()
	if err != nil || ttl <= 0 || ttl > consentTTL+time.Second {
		t.Fatalf("TTL=%v err=%v", ttl, err)
	}
	// update 原子改写且保留 TTL。
	updated, err := store.update(ctx, consentKey(token1), `{"a":2}`)
	if err != nil || !updated {
		t.Fatalf("update=%v %v", updated, err)
	}
	ttl2, _ := redis.TTL(ctx, consentKey(token1)).Result()
	if ttl2 <= 0 {
		t.Fatal("update 丢失 TTL")
	}
	// update 不复活已消失的键。
	if err := redis.Del(ctx, consentKey(token1)).Err(); err != nil {
		t.Fatal(err)
	}
	if updated, err := store.update(ctx, consentKey(token1), `{"a":3}`); err != nil || updated {
		t.Fatalf("已消失键被复活: %v %v", updated, err)
	}
	// consume 原子单次消费。
	if err := store.set(ctx, consentKey(token2), "v", oidcLoginTTL); err != nil {
		t.Fatal(err)
	}
	first, err := store.consume(ctx, consentKey(token2))
	if err != nil || first != "v" {
		t.Fatalf("首次消费=%q %v", first, err)
	}
	second, err := store.consume(ctx, consentKey(token2))
	if err != nil || second != "" {
		t.Fatalf("二次消费=%q %v", second, err)
	}
	// setIfNotExists：SET NX EX 语义（client assertion JTI 复用检测）。
	claimed, err := store.setIfNotExists(ctx, assertionKey(jti), "1", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("首次 NX=%v %v", claimed, err)
	}
	if claimed, err := store.setIfNotExists(ctx, assertionKey(jti), "1", time.Minute); err != nil || claimed {
		t.Fatalf("重复 NX=%v %v", claimed, err)
	}
}

func TestEphemeralStoreMemoryFallback(t *testing.T) {
	store := newEphemeralStore(nil)
	ctx := context.Background()

	if err := store.set(ctx, consentKey("token-1"), "v1", 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if value, err := store.get(ctx, consentKey("token-1")); err != nil || value != "v1" {
		t.Fatalf("get=%q %v", value, err)
	}
	if updated, err := store.update(ctx, consentKey("token-1"), "v2"); err != nil || !updated {
		t.Fatalf("update=%v %v", updated, err)
	}
	if value, _ := store.get(ctx, consentKey("token-1")); value != "v2" {
		t.Fatalf("update 未生效: %q", value)
	}
	time.Sleep(40 * time.Millisecond)
	if value, err := store.get(ctx, consentKey("token-1")); err != nil || value != "" {
		t.Fatalf("过期后 get=%q %v", value, err)
	}
	if updated, err := store.update(ctx, consentKey("token-1"), "v3"); err != nil || updated {
		t.Fatalf("过期键被复活: %v %v", updated, err)
	}
	first, err := store.consume(ctx, consentKey("gone"))
	if err != nil || first != "" {
		t.Fatalf("缺失键消费=%q %v", first, err)
	}
	if err := store.set(ctx, oidcLoginKey("state"), "s", 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	first, err = store.consume(ctx, oidcLoginKey("state"))
	if err != nil || first != "s" {
		t.Fatalf("首次消费=%q %v", first, err)
	}
	if second, _ := store.consume(ctx, oidcLoginKey("state")); second != "" {
		t.Fatalf("二次消费=%q", second)
	}
	claimed, err := store.setIfNotExists(ctx, assertionKey("jti"), "1", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("首次 NX=%v %v", claimed, err)
	}
	if claimed, err := store.setIfNotExists(ctx, assertionKey("jti"), "1", time.Minute); err != nil || claimed {
		t.Fatalf("重复 NX=%v %v", claimed, err)
	}
}

// Client assertion JTI 检测完全在 ephemeral 存储完成，无 PG 表。
func TestClientAssertionJTIStoredInEphemeralStore(t *testing.T) {
	redis := newStandaloneRedis(t)
	e := setup(t)
	ctx := context.Background()
	// 每次运行生成唯一 JTI，避免上一轮残留键污染断言。
	live, err := security.NewToken("jti_")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.service.store.ClientAssertionJWTValid(ctx, live); err != nil {
		t.Fatalf("未知 JTI 应放行: %v", err)
	}
	if err := e.service.store.SetClientAssertionJWT(ctx, live, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := e.service.store.ClientAssertionJWTValid(ctx, live); !errors.Is(err, fosite.ErrJTIKnown) {
		t.Fatalf("已知 JTI 未拒绝: %v", err)
	}
	if err := e.service.store.SetClientAssertionJWT(ctx, live, time.Now().Add(time.Minute)); !errors.Is(err, fosite.ErrJTIKnown) {
		t.Fatalf("重复写入未拒绝: %v", err)
	}
	// 过期 JTI 不再已知。
	if err := e.service.store.SetClientAssertionJWT(ctx, "jti-stale-"+live, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := e.service.store.ClientAssertionJWTValid(ctx, "jti-stale-"+live); err != nil {
		t.Fatalf("过期 JTI 应放行: %v", err)
	}
	// JTI 以摘要形式落键。
	if _, err := redis.Get(ctx, assertionKeyPrefix+security.Digest(live)).Result(); err != nil {
		t.Fatalf("JTI 未落键: %v", err)
	}
}

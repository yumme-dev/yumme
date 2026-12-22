package transport

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/lib/clientip"
	"go.uber.org/zap"
)

// validWebhookToken builds a token matching the DB CHECK
// ^[A-Za-z0-9_-]{24,128}$ like security.NewToken("") does.
func validWebhookToken(seed string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	var builder strings.Builder
	for i := 0; len(builder.String()) < 43; i++ {
		builder.WriteByte(alphabet[(i*7+len(seed)*13+i*i)%len(alphabet)])
	}
	return builder.String()
}

// uniqueToken generates distinct valid-format tokens for the flood tests.
func uniqueToken(index int) string {
	return fmt.Sprintf("token-%06d-%s", index, strings.Repeat("x", 30))
}

// Junk token paths cannot exist in the database (the DB CHECK requires
// ^[A-Za-z0-9_-]{24,128}$), so they must be rejected before rate-limit
// accounting: 5,000 of them must leave the limiter table empty and must not
// block a legitimate webhook afterwards.
func TestJunkTokenFloodDoesNotPopulateLimiterOrBlockLegitimateWebhook(t *testing.T) {
	resolver, err := clientip.NewResolver(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Sources/Builds/DB stay nil: the malformed-token path returns before
	// any of them is touched.
	handler := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), resolver)
	for i := 0; i < 5000; i++ {
		path := gitsource.WebhookURLPath + fmt.Sprintf("junk!token#%d", i)
		request := httptest.NewRequest(http.MethodPost, path, nil)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("junk token %q must be rejected with 401, got %d", path, recorder.Code)
		}
	}
	if entries := len(handler.limits.entries); entries != 0 {
		t.Fatalf("junk flood populated the limiter table: %d entries", entries)
	}
	// A structurally valid token still gets a fresh limiter entry.
	if !handler.limits.allow(context.Background(), "203.0.113.10", validWebhookToken("legit")) {
		t.Fatal("legitimate webhook blocked by junk-token flood")
	}
}

// 5,000 distinct valid-format (but unknown) tokens must not exhaust the
// limiter table: bounded eviction keeps admitting legitimate webhooks.
func TestUnknownTokenFloodDoesNotBlockLegitimateWebhook(t *testing.T) {
	resolver, err := clientip.NewResolver(nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), resolver)
	floodIP := "192.0.2.7"
	for i := 0; i < 5000; i++ {
		handler.limits.allow(context.Background(), floodIP, uniqueToken(i))
	}
	if entries := len(handler.limits.entries); entries > maxWebhookLimiterEntries {
		t.Fatalf("limiter table exceeded its cap: %d entries", entries)
	}
	// The legitimate provider on a fresh (IP, token) pair must be admitted.
	legitimate := validWebhookToken("gitea")
	if !handler.limits.allow(context.Background(), "203.0.113.10", legitimate) {
		t.Fatal("legitimate webhook blocked after unknown-token flood")
	}
	// Same flood pair keeps being rate limited, not blocked at the table.
	if !handler.limits.allow(context.Background(), floodIP, uniqueToken(4999)) {
		t.Fatal("existing flood entry was evicted while the table had room")
	}
}

// When the table is full of fresh entries the oldest one is evicted instead
// of rejecting, so the cap is transient pressure, not a 10-minute lockout.
func TestWebhookLimiterEvictsOldestEntryWhenFull(t *testing.T) {
	limiter := newWebhookLimiter()
	for i := 0; i < maxWebhookLimiterEntries; i++ {
		if !limiter.allow(context.Background(), "203.0.113.10", uniqueToken(i)) {
			t.Fatalf("entry %d unexpectedly rejected while filling", i)
		}
	}
	if len(limiter.entries) != maxWebhookLimiterEntries {
		t.Fatalf("table cap not reached: %d", len(limiter.entries))
	}
	// The oldest entry (index 0) must be the eviction victim.
	if limiter.allow(context.Background(), "203.0.113.10", uniqueToken(maxWebhookLimiterEntries)) != true {
		t.Fatal("new entry rejected on a full table; oldest eviction missing")
	}
	if _, ok := limiter.entries[("203.0.113.10/" + uniqueToken(0))]; ok {
		t.Fatal("oldest entry was not evicted")
	}
	if len(limiter.entries) != maxWebhookLimiterEntries {
		t.Fatalf("table size drifted after eviction: %d", len(limiter.entries))
	}
}

// Untrusted X-Forwarded-For must never become the limiter key: without
// trusted proxy CIDRs the peer address counts.
func TestWebhookClientIPFallsBackToPeerAddress(t *testing.T) {
	resolver, err := clientip.NewResolver(nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), resolver)
	request := httptest.NewRequest(http.MethodPost, "/webhooks/git/x", nil)
	request.Header.Set("X-Forwarded-For", "9.9.9.9")
	if got := handler.clientIP(request); got == "9.9.9.9" {
		t.Fatal("untrusted forwarded header must not become the limiter key")
	}
	// With the peer inside a trusted CIDR, the forwarded chain is honored.
	trusted, err := clientip.NewResolver([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	proxyHandler := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), trusted)
	request.RemoteAddr = "10.0.0.5:44312"
	if got := proxyHandler.clientIP(request); got != "9.9.9.9" {
		t.Fatalf("trusted proxy chain not honored: %q", got)
	}
}

// newWebhookTestRedis returns a shared Redis client when TEST_REDIS_ADDR is
// set so the cross-replica limiter test exercises the real coordination; the
// test skips without it (same convention as the session/oauth suites).
func newWebhookTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	client := goredis.NewClient(&goredis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// randomTestIP returns a fresh TEST-NET-2 address so repeated runs and
// parallel packages never share a rate-limit key with an earlier window.
func randomTestIP(t *testing.T) string {
	t.Helper()
	var b [1]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("198.51.100.%d", 1+int(b[0])%254)
}

// uniqueRunToken returns a structurally valid webhook token unique per run:
// the shared window persists in Redis between runs, so every run counts on
// its own (IP, token) pair.
func uniqueRunToken(t *testing.T, seed string) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	token := fmt.Sprintf("%s-%x-%s", seed, b, strings.Repeat("x", 20))
	if !webhookTokenPattern.MatchString(token) {
		t.Fatalf("test token %q does not match the stored-token shape", token)
	}
	return token
}

// Two handlers playing control-plane replicas behind one Redis must enforce
// the combined fixed window: gitWebhookRatePerMinute admissions summed over
// both replicas, the next one rejected on either. The structurally-invalid
// token pre-validation must keep running before any Redis key is created.
func TestWebhookRateLimitSharedAcrossReplicas(t *testing.T) {
	client := newWebhookTestRedis(t)
	resolver, err := clientip.NewResolver(nil)
	if err != nil {
		t.Fatal(err)
	}
	replicaA := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), resolver).WithRedis(client)
	replicaB := NewGitWebhookHandler(nil, nil, nil, zap.NewNop(), resolver).WithRedis(client)
	ip := randomTestIP(t)
	token := uniqueRunToken(t, "rl")
	key := webhookRateLimitKey(ip, token)
	t.Cleanup(func() { _ = client.Del(context.Background(), key).Err() })

	// Junk tokens are rejected by the same pre-validation before the limiter,
	// so invalid-token spam must never create a Redis counter.
	junkToken := "junk!token#" + token
	request := httptest.NewRequest(http.MethodPost, gitsource.WebhookURLPath+junkToken, nil)
	request.RemoteAddr = ip + ":44300"
	recorder := httptest.NewRecorder()
	replicaA.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("junk token must be rejected with 401, got %d", recorder.Code)
	}
	if n, err := client.Exists(context.Background(), webhookRateLimitKey(ip, junkToken)).Result(); err != nil || n != 0 {
		t.Fatalf("junk token created a Redis counter: %d %v", n, err)
	}

	// gitWebhookRatePerMinute combined admissions split across both replicas;
	// the first one arms the window TTL.
	for i := 0; i < gitWebhookRatePerMinute; i++ {
		replica := replicaA
		if i%2 == 1 {
			replica = replicaB
		}
		if !replica.limits.allow(context.Background(), ip, token) {
			t.Fatalf("combined admission %d rejected early", i+1)
		}
		if i == 0 {
			pttl, err := client.PTTL(context.Background(), key).Result()
			if err != nil || pttl <= 0 || pttl > webhookRateWindow {
				t.Fatalf("first admission must arm the window TTL: %v %v", pttl, err)
			}
		}
	}
	// The 31st combined event is rejected on both replicas.
	if replicaA.limits.allow(context.Background(), ip, token) {
		t.Fatal("replica A admitted past the shared fixed window")
	}
	if replicaB.limits.allow(context.Background(), ip, token) {
		t.Fatal("replica B admitted past the shared fixed window")
	}
}

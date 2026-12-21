package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

// newRateLimitManager 构造仅用于频控测试的 Manager；cidrs 为 nil 时保持直连语义。
func newRateLimitManager(t *testing.T, cidrs []string) *Manager {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("未设置 TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := New(Config{
		RedisAddress: address, PublicBaseURL: "https://yumme.example",
		CookieKey: base64Key(), CSRFKey: base64CSRFKey(), TrustedProxyCIDRs: cidrs,
	}, service, access)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func base64Key() string     { return "MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI=" }
func base64CSRFKey() string { return "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4enoxMjM0NTY=" }

// randomAddress 返回 prefix 下随机的 IPv6 地址。频控键写在共享的 Redis 里，窗口长 15 分钟，
// 用随机来源与账号让重复运行和并行的包互不干扰，不需要（也不应该）清空别人的键。
func randomAddress(t *testing.T, prefix string) string {
	t.Helper()
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s::%x:%x", prefix, suffix[:2], suffix[2:])
}

// withPort 把 IPv6 地址写成 RemoteAddr 的形态。
func withPort(address string) string { return "[" + address + "]:5000" }

func exchangeRequest(remoteAddr string, forwardedFor ...string) context.Context {
	request := httptest.NewRequest(http.MethodPost, "/login", nil)
	request.RemoteAddr = remoteAddr
	for _, value := range forwardedFor {
		request.Header.Add("X-Forwarded-For", value)
	}
	return context.WithValue(context.Background(), exchangeKey{}, exchange{request: request, writer: httptest.NewRecorder()})
}

// 可信代理网段命中时按 X-Forwarded-For 右起第一个不可信地址计数：同一来源 21 次
// 被拒，同一代理出口后的其他来源不受牵连，反推反向代理后不得退化为全局计数器。
func TestAllowLoginCountsForwardedClientBehindTrustedProxy(t *testing.T) {
	manager := newRateLimitManager(t, []string{"fd00:a::/32"})
	proxy, client, other := withPort(randomAddress(t, "fd00:a")), randomAddress(t, "2001:db8:1"), randomAddress(t, "2001:db8:2")
	// 每次换账号，让被限流的只可能是来源这一维。
	for i := 0; i < 20; i++ {
		if err := manager.AllowLogin(exchangeRequest(proxy, client), fmt.Sprintf("用户甲%d-%s", i, client)); err != nil {
			t.Fatalf("第%d次被拒=%v", i+1, err)
		}
	}
	if err := manager.AllowLogin(exchangeRequest(proxy, client), "用户甲-新账号"+client); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("同一真实来源第21次应限流=%v", err)
	}
	// 同一代理出口、不同真实来源：不得被上面同一代理地址的计数牵连。
	if err := manager.AllowLogin(exchangeRequest(proxy, other), "用户乙"+other); err != nil {
		t.Fatalf("其他来源被牵连=%v", err)
	}
}

// 未配置可信网段时保持直连语义：转发头整体忽略，按对端地址计数。每次换账号并换转发头，
// 只有“忽略转发头”才会在第 21 次被限流；若采用转发头，每次都是新的来源，永远不会限流。
func TestAllowLoginIgnoresForwardedForWithoutTrustedProxy(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	peer := randomAddress(t, "2001:db8:3")
	for i := 0; i < 21; i++ {
		err := manager.AllowLogin(exchangeRequest(withPort(peer), randomAddress(t, "2001:db8:9")), fmt.Sprintf("用户丙%d-%s", i, peer))
		if i < 20 && err != nil {
			t.Fatalf("第%d次被拒=%v", i+1, err)
		}
		if i == 20 && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("第21次应按对端地址限流=%v", err)
		}
	}
}

// 对端不在可信网段时，即使配置了可信网段，转发头也必须忽略。
func TestAllowLoginIgnoresForwardedForFromUntrustedPeer(t *testing.T) {
	manager := newRateLimitManager(t, []string{"fd00:b::/32"})
	peer := randomAddress(t, "2001:db8:4")
	for i := 0; i < 21; i++ {
		err := manager.AllowLogin(exchangeRequest(withPort(peer), randomAddress(t, "2001:db8:9")), fmt.Sprintf("用户丁%d-%s", i, peer))
		if i < 20 && err != nil {
			t.Fatalf("第%d次被拒=%v", i+1, err)
		}
		if i == 20 && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("第21次应按不可信对端地址限流=%v", err)
		}
	}
}

// 代理把地址追加成独立的头行时，客户端自带的第一行不能决定限流键。
func TestAllowLoginUsesLastForwardedForLineBehindTrustedProxy(t *testing.T) {
	manager := newRateLimitManager(t, []string{"fd00:c::/32"})
	proxy, client := withPort(randomAddress(t, "fd00:c")), randomAddress(t, "2001:db8:5")
	for i := 0; i < 21; i++ {
		// 第一行是客户端每次伪造的新地址，第二行是代理追加的真实来源。
		err := manager.AllowLogin(exchangeRequest(proxy, randomAddress(t, "2001:db8:9"), client), fmt.Sprintf("用户戊%d-%s", i, client))
		if i < 20 && err != nil {
			t.Fatalf("第%d次被拒=%v", i+1, err)
		}
		if i == 20 && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("伪造第一行不得绕过限流=%v", err)
		}
	}
}

// 匿名端点频控独立计数，规则与登录一致。
func TestAllowEndpointLimitsPerSourceIP(t *testing.T) {
	manager := newRateLimitManager(t, []string{"fd00:d::/32"})
	proxy, client, other := withPort(randomAddress(t, "fd00:d")), randomAddress(t, "2001:db8:6"), randomAddress(t, "2001:db8:7")
	for i := 0; i < 20; i++ {
		if err := manager.AllowEndpoint(exchangeRequest(proxy, client), "authorize"); err != nil {
			t.Fatalf("第%d次被拒=%v", i+1, err)
		}
	}
	if err := manager.AllowEndpoint(exchangeRequest(proxy, client), "authorize"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("第21次应限流=%v", err)
	}
	if err := manager.AllowEndpoint(exchangeRequest(proxy, other), "authorize"); err != nil {
		t.Fatalf("其他来源被牵连=%v", err)
	}
	// 授权端点与登录分别计数：来源在端点上被限流，登录仍可进行。
	if err := manager.AllowLogin(exchangeRequest(proxy, client), "用户己"+client); err != nil {
		t.Fatalf("端点限流不应影响登录计数=%v", err)
	}
}

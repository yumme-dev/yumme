package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// mfaExchangeContext 构造无 Authorization 头的浏览器交换上下文。
func mfaExchangeContext() context.Context {
	request := httptest.NewRequest(http.MethodPost, "/api/platform.v1.IdentityService/VerifyLoginTOTP", nil)
	request.RemoteAddr = "[2001:db8:mfa::1]:5000"
	return context.WithValue(context.Background(), exchangeKey{}, exchange{request: request, writer: httptest.NewRecorder()})
}

// mfaBearerContext 构造携带 Authorization 头的上下文：访问令牌永远碰不到 MFA 挑战。
func mfaBearerContext() context.Context {
	request := httptest.NewRequest(http.MethodPost, "/api/platform.v1.IdentityService/VerifyLoginTOTP", nil)
	request.RemoteAddr = "[2001:db8:mfa::1]:5000"
	request.Header.Set("Authorization", "Bearer ym_pat_bearer-token")
	return context.WithValue(context.Background(), exchangeKey{}, exchange{request: request, writer: httptest.NewRecorder()})
}

// mfaRedisClient 直连共享测试 Redis，只用于修改本测试自己创建的键（TTL 收紧）。
func mfaRedisClient(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if !strings.Contains(address, "://") {
		address = "redis://" + address
	}
	options, err := goredis.ParseURL(address)
	if err != nil {
		t.Fatal(err)
	}
	client := goredis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestMFAChallengeIssuePeekConsumeLifecycle(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	ctx := mfaExchangeContext()
	token, err := manager.IssueMFAChallenge(ctx, "42", 7)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "ym_mfa_") || len(token) < 40 {
		t.Fatalf("挑战令牌格式异常: %q", token)
	}
	// Peek 只读取不消费：同一挑战可连续查看。
	userID, version, err := manager.PeekMFAChallenge(ctx, token)
	if err != nil || userID != "42" || version != 7 {
		t.Fatalf("首次 Peek 异常: userID=%q version=%d err=%v", userID, version, err)
	}
	if userID, version, err = manager.PeekMFAChallenge(ctx, token); err != nil || userID != "42" || version != 7 {
		t.Fatalf("Peek 消费了挑战: userID=%q version=%d err=%v", userID, version, err)
	}
	// Consume 一次性取走：第二次必须失败。
	if userID, version, err = manager.ConsumeMFAChallenge(ctx, token); err != nil || userID != "42" || version != 7 {
		t.Fatalf("Consume 异常: userID=%q version=%d err=%v", userID, version, err)
	}
	if _, _, err := manager.ConsumeMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("重复消费未被拒绝: %v", err)
	}
	if _, _, err := manager.PeekMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("消费后 Peek 未失败: %v", err)
	}
	// 已消费的挑战再记录失败也应无害返回。
	if exhausted, err := manager.FailMFAChallenge(ctx, token); err != nil || exhausted {
		t.Fatalf("已消费挑战的失败记录异常: exhausted=%v err=%v", exhausted, err)
	}
}

// 同一挑战令牌的两个并发合法提交只能有一个建立会话：Lua GET+DEL 原子完成，
// 输家拿到 ErrMFAChallengeInvalid，绝不能双双成功。
func TestConsumeMFAChallengeAtomicUnderConcurrency(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	ctx := mfaExchangeContext()
	token, err := manager.IssueMFAChallenge(ctx, "99", 3)
	if err != nil {
		t.Fatal(err)
	}
	const racers = 8
	results := make(chan error, racers)
	var start, ready, done sync.WaitGroup
	done.Add(racers)
	start.Add(1)
	ready.Add(racers)
	for i := 0; i < racers; i++ {
		go func() {
			defer done.Done()
			ready.Done()
			start.Wait()
			_, _, err := manager.ConsumeMFAChallenge(mfaExchangeContext(), token)
			results <- err
		}()
	}
	ready.Wait()
	start.Done()
	done.Wait()
	close(results)
	winners, losers := 0, 0
	for err := range results {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, ErrMFAChallengeInvalid):
			losers++
		default:
			t.Fatalf("并发消费返回了意外错误: %v", err)
		}
	}
	if winners != 1 || losers != racers-1 {
		t.Fatalf("并发双消费竞态失败: winners=%d losers=%d", winners, losers)
	}
}

// 连续 4 次错误仍在尝试窗口内；第 5 次直接删除挑战，之后 Peek/Consume 全部失效。
func TestFailMFAChallengeLockoutAfterFiveAttempts(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	ctx := mfaExchangeContext()
	token, err := manager.IssueMFAChallenge(ctx, "7", 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		exhausted, err := manager.FailMFAChallenge(ctx, token)
		if err != nil || exhausted {
			t.Fatalf("第%d次失败不应锁定: exhausted=%v err=%v", i, exhausted, err)
		}
		if _, _, err := manager.PeekMFAChallenge(ctx, token); err != nil {
			t.Fatalf("第%d次失败后挑战丢失: %v", i, err)
		}
	}
	exhausted, err := manager.FailMFAChallenge(ctx, token)
	if err != nil || !exhausted {
		t.Fatalf("第5次失败未锁定: exhausted=%v err=%v", exhausted, err)
	}
	if _, _, err := manager.PeekMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("锁定后 Peek 未失效: %v", err)
	}
	if _, _, err := manager.ConsumeMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("锁定后 Consume 未失效: %v", err)
	}
}

// 挑战 5 分钟自动过期：收紧 TTL 后 Peek 必须按无效挑战失败。
func TestMFAChallengeTTLExpiry(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	ctx := mfaExchangeContext()
	token, err := manager.IssueMFAChallenge(ctx, "13", 1)
	if err != nil {
		t.Fatal(err)
	}
	rdb := mfaRedisClient(t)
	if err := rdb.Expire(ctx, mfaKeyPrefix+security.Digest(token), 60*time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, err := manager.PeekMFAChallenge(ctx, token)
		if errors.Is(err, ErrMFAChallengeInvalid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("过期挑战未被拒绝: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Bearer 凭证与缺失浏览器交换上下文一律拒绝：MFA 挑战仅属于浏览器登录流。
func TestMFAChallengeRejectsBearerAndMissingExchange(t *testing.T) {
	manager := newRateLimitManager(t, nil)
	bearer := mfaBearerContext()
	plainCtx := context.Background()
	if err := manager.RejectBearer(bearer); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer RejectBearer 未拒绝: %v", err)
	}
	if err := manager.RejectBearer(plainCtx); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("缺失交换上下文未拒绝: %v", err)
	}
	for name, ctx := range map[string]context.Context{"bearer": bearer, "no-exchange": plainCtx} {
		t.Run(name, func(t *testing.T) {
			if _, err := manager.IssueMFAChallenge(ctx, "1", 1); !mfaRejectedErr(err) {
				t.Fatalf("Issue 未拒绝: %v", err)
			}
			if _, _, err := manager.PeekMFAChallenge(ctx, "ym_mfa_x"); !mfaRejectedErr(err) {
				t.Fatalf("Peek 未拒绝: %v", err)
			}
			if _, _, err := manager.ConsumeMFAChallenge(ctx, "ym_mfa_x"); !mfaRejectedErr(err) {
				t.Fatalf("Consume 未拒绝: %v", err)
			}
			if _, err := manager.FailMFAChallenge(ctx, "ym_mfa_x"); !mfaRejectedErr(err) {
				t.Fatalf("Fail 未拒绝: %v", err)
			}
		})
	}
	// 形态非法的令牌按无效挑战处理，不触碰 Redis。
	ctx := mfaExchangeContext()
	for _, token := range []string{"", "ym_pat_fake", "garbage", fmt.Sprintf("ym_mfa_%s", strings.Repeat("a", 200))} {
		if _, _, err := manager.PeekMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
			t.Fatalf("非法令牌 %q Peek 未拒绝: %v", token, err)
		}
		if _, _, err := manager.ConsumeMFAChallenge(ctx, token); !errors.Is(err, ErrMFAChallengeInvalid) {
			t.Fatalf("非法令牌 %q Consume 未拒绝: %v", token, err)
		}
	}
}

// mfaRejectedErr 报告错误是否属于「非浏览器请求」这一拒绝类别。
func mfaRejectedErr(err error) bool {
	return errors.Is(err, authorization.ErrDenied) || errors.Is(err, authorization.ErrUnauthenticated)
}

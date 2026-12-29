package platformops

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
)

// stubFetch injects a scriptable release feed fetcher and counts calls on
// env.fetchCalls; results are served in order (the last one repeats).
func stubFetch(env *testEnv, results []ReleaseSnapshot) (calls *int) {
	index := 0
	env.service.fetchLatestRelease = func(_ context.Context, _ string, _ bool) ReleaseSnapshot {
		env.fetchCalls++
		snap := results[min(index, len(results)-1)]
		index++
		return snap
	}
	return &env.fetchCalls
}

// TestCheckPlatformUpgradeGatesWorkerReadinessAndFeed pins authorization
// ordering, the system-status gate, worker readiness reasons and the release
// feed degradation contract.
func TestCheckPlatformUpgradeGatesWorkerReadinessAndFeed(t *testing.T) {
	t.Run("授权检查先于功能开关", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.SystemStatusEnabled = false
		env.access.adminReadErr = authorization.ErrDenied
		_, err := env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("授权错误应优先=%v", err)
		}
		env.access.adminReadErr = nil
		_, err = env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if !errors.Is(err, ErrSystemStatusDisabled) {
			t.Fatalf("关闭观测应拒绝=%v", err)
		}
	})
	t.Run("worker就绪状态分支", func(t *testing.T) {
		env := newTestEnv(t)
		env.access.readClusterErr = authorization.ErrNotFound
		resp, err := env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || resp.WorkerReady || resp.WorkerReason != "请先接入集群并完成注册。" {
			t.Fatalf("未配置策略=%#v,%v", resp, err)
		}
		env.access.readClusterErr = nil
		env.service.observer.ReadSystemComponents = nil
		resp, err = env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || resp.WorkerReason != "控制面尚未启用 worker 网关。" {
			t.Fatalf("未启用网关=%#v,%v", resp, err)
		}
		env.service.observer.ReadSystemComponents = func(string) (*platformv1.SystemComponentsReport, time.Time) {
			env.componentsCalls = append(env.componentsCalls, "hit")
			return &platformv1.SystemComponentsReport{}, time.Time{}
		}
		resp, err = env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || !resp.WorkerReady || resp.WorkerReason != "" {
			t.Fatalf("就绪=%#v,%v", resp, err)
		}
		env.service.observer.ReadSystemComponents = func(string) (*platformv1.SystemComponentsReport, time.Time) {
			env.componentsCalls = append(env.componentsCalls, "hit")
			return &platformv1.SystemComponentsReport{ErrorCode: "FORBIDDEN"}, time.Time{}
		}
		resp, err = env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || resp.WorkerReady || resp.WorkerReason != "等待策略运行节点的 worker 上报系统组件状态。" {
			t.Fatalf("等待上报=%#v,%v", resp, err)
		}
	})
	t.Run("离线检查禁用与发布源降级", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.UpgradeCheckDisabled = true
		resp, err := env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || !resp.CheckDisabled || resp.LatestVersion != "" {
			t.Fatalf("禁用检查=%#v,%v", resp, err)
		}
		if env.fetchCalls != 0 {
			t.Fatalf("禁用检查不应抓取=%d", env.fetchCalls)
		}

		// Offline: fetcher returns an empty snapshot; CheckError set and the
		// current version still readable.
		env2 := newTestEnv(t)
		stubFetch(env2, []ReleaseSnapshot{{}})
		resp, err = env2.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || resp.CheckError == "" || resp.LatestVersion != "" || resp.CurrentVersion == "" {
			t.Fatalf("离线降级=%#v,%v", resp, err)
		}

		// nil fetcher behaves like offline.
		env3 := newTestEnv(t)
		resp, err = env3.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil || resp.CheckError == "" {
			t.Fatalf("无抓取器=%#v,%v", resp, err)
		}
	})
	t.Run("发布快照透传与TTL缓存", func(t *testing.T) {
		env := newTestEnv(t)
		// The TTL cache lives in the injected fetcher; wire the real shared
		// ReleaseCache over a counting server so the exact production cache
		// contract is exercised.
		var fetches int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fetches++
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.com/v9.9.9","published_at":"2026-01-01T00:00:00Z"}`))
		}))
		t.Cleanup(server.Close)
		env.service.observer.UpgradeReleasesURL = server.URL
		cache := &ReleaseCache{}
		env.service.fetchLatestRelease = func(ctx context.Context, releasesURL string, force bool) ReleaseSnapshot {
			return cache.Fetch(ctx, server.Client(), releasesURL, force)
		}
		resp, err := env.service.CheckPlatformUpgrade(context.Background(), principal, false)
		if err != nil {
			t.Fatal(err)
		}
		if resp.LatestVersion != "v9.9.9" || resp.ReleaseUrl != "https://example.com/v9.9.9" || resp.PublishedAt != "2026-01-01T00:00:00Z" {
			t.Fatalf("发布快照=%#v", resp)
		}
		if resp.UpgradeAvailable {
			t.Fatalf("dev 版本不应提示可升级=%#v", resp)
		}
		if fetches != 1 {
			t.Fatalf("应抓取一次=%d", fetches)
		}
		// Second call without force uses the cache; force refresh re-fetches.
		if _, err = env.service.CheckPlatformUpgrade(context.Background(), principal, false); err != nil {
			t.Fatal(err)
		}
		if fetches != 1 {
			t.Fatalf("缓存未生效=%d", fetches)
		}
		if _, err = env.service.CheckPlatformUpgrade(context.Background(), principal, true); err != nil {
			t.Fatal(err)
		}
		if fetches != 2 {
			t.Fatalf("强制刷新未绕过缓存=%d", fetches)
		}

		// A comparable running version flips UpgradeAvailable.
		restore := buildinfo.Version
		buildinfo.Version = "v0.1.0"
		t.Cleanup(func() { buildinfo.Version = restore })
		resp, err = env.service.CheckPlatformUpgrade(context.Background(), principal, true)
		if err != nil || !resp.UpgradeAvailable {
			t.Fatalf("旧版本应提示可升级=%#v,%v", resp, err)
		}
	})
}

// TestTriggerPlatformUpgradeFailClosedOnUnknownWorkerCodes pins that an
// unknown non-empty worker error code fails closed with ErrUnavailable and
// records zero audit rows.
func TestTriggerPlatformUpgradeFailClosedOnUnknownWorkerCodes(t *testing.T) {
	for _, code := range []string{"RATE_LIMITED", "CODE_X"} {
		env := newTestEnv(t)
		env.service.observer.TriggerPlatformUpgrade = func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: code, Message: "worker拒绝"}, nil
		}
		_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), code) {
			t.Fatalf("未知码应失败封闭并带码=%v", err)
		}
		if len(env.audit.upgradeCalls) != 0 {
			t.Fatalf("未知码不应写审计=%#v", env.audit.upgradeCalls)
		}
	}
}

// TestTriggerPlatformUpgradeGuardsAndAudit pins validation ordering, worker
// error-code mapping (including MIGRATION_FAILED without audit) and the
// success audit with worker-resolved images.
func TestTriggerPlatformUpgradeGuardsAndAudit(t *testing.T) {
	t.Run("策略缺失优先于功能开关", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.SystemStatusEnabled = false
		env.access.buildClusterErr = authorization.ErrNotFound
		_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("策略检查应优先=%v", err)
		}
		env.access.buildClusterErr = nil
		_, err = env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, ErrSystemStatusDisabled) {
			t.Fatalf("关闭自升级应拒绝=%v", err)
		}
		if len(env.upgradeCalls) != 0 {
			t.Fatalf("不应中继=%d", len(env.upgradeCalls))
		}
	})
	t.Run("非法版本号不触发中继", func(t *testing.T) {
		env := newTestEnv(t)
		for _, target := range []string{"  ", "latest", "v0.3", "v0.3.0-beta.1"} {
			_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, target)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("%q 应拒绝=%v", target, err)
			}
		}
		if len(env.upgradeCalls) != 0 || len(env.audit.upgradeCalls) != 0 {
			t.Fatalf("非法版本不应中继或审计=%d,%d", len(env.upgradeCalls), len(env.audit.upgradeCalls))
		}
	})
	t.Run("未启用网关失败封闭", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.TriggerPlatformUpgrade = nil
		_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, ErrGatewayUnavailable) || len(env.upgradeCalls) != 0 {
			t.Fatalf("未启用网关=%v,%d", err, len(env.upgradeCalls))
		}
	})
	t.Run("worker错误码映射", func(t *testing.T) {
		for code, sentinel := range map[string]error{
			"INVALID_ARGUMENT":    ErrInvalidArgument,
			"NOT_FOUND":           ErrNotFound,
			"FORBIDDEN":           ErrForbidden,
			"CONFLICT":            ErrPreconditionFailed,
			"FAILED_PRECONDITION": ErrPreconditionFailed,
			"PRECONDITION_FAILED": ErrPreconditionFailed,
			"MIGRATION_FAILED":    ErrMigrationFailed,
			"UNAVAILABLE":         ErrUnavailable,
		} {
			env := newTestEnv(t)
			env.service.observer.TriggerPlatformUpgrade = func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
				return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: code, Message: "worker拒绝"}, nil
			}
			_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
			if !errors.Is(err, sentinel) {
				t.Fatalf("%s 未映射=%v", code, err)
			}
			if len(env.audit.upgradeCalls) != 0 {
				t.Fatalf("失败不应写审计=%#v", env.audit.upgradeCalls)
			}
		}
	})
	t.Run("中继取消与离线", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.TriggerPlatformUpgrade = func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			return nil, context.Canceled
		}
		_, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, ErrCanceled) || err.Error() != context.Canceled.Error() {
			t.Fatalf("取消应保留原文=%v", err)
		}
		env.service.observer.TriggerPlatformUpgrade = func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			return nil, errors.New("stream closed")
		}
		_, err = env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("离线=%v", err)
		}
		if len(env.audit.upgradeCalls) != 0 {
			t.Fatalf("失败不应写审计=%#v", env.audit.upgradeCalls)
		}
	})
	t.Run("成功记录worker解析的镜像", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.TriggerPlatformUpgrade = func(_ context.Context, clusterID string, req *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			env.upgradeCalls = append(env.upgradeCalls, upgradeRelayCall{clusterID, req})
			return &platformv1.WorkerPlatformUpgradeResponse{
				TargetVersion:  "v0.3.0",
				ServerImage:    "ghcr.io/yumme-dev/yumme-server:v0.3.0",
				WorkerImage:    "ghcr.io/yumme-dev/yumme-worker:v0.3.0",
				MigrateJobName: "yumme-migrate-v0-3-0",
				Message:        "升级作业已提交",
			}, nil
		}
		resp, err := env.service.TriggerPlatformUpgrade(context.Background(), principal, " v0.3.0 ")
		if err != nil {
			t.Fatal(err)
		}
		if resp.TargetVersion != "v0.3.0" || resp.ServerImage != "ghcr.io/yumme-dev/yumme-server:v0.3.0" || resp.MigrateJobName != "yumme-migrate-v0-3-0" || resp.Message != "升级作业已提交" {
			t.Fatalf("升级响应=%#v", resp)
		}
		if len(env.upgradeCalls) != 1 || env.upgradeCalls[0].req.GetTargetVersion() != "v0.3.0" || env.upgradeCalls[0].req.GetImagePrefix() != buildinfo.DefaultPlatformImagePrefix {
			t.Fatalf("中继请求=%#v", env.upgradeCalls)
		}
		if len(env.audit.upgradeCalls) != 1 || env.audit.upgradeCalls[0].targetVersion != "v0.3.0" || env.audit.upgradeCalls[0].migrateJobName != "yumme-migrate-v0-3-0" {
			t.Fatalf("升级审计=%#v", env.audit.upgradeCalls)
		}

		// Worker omitting image refs falls back to the locally derived ones so
		// audit rows always carry concrete images.
		env.audit.upgradeCalls = nil
		env.service.observer.TriggerPlatformUpgrade = func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			return &platformv1.WorkerPlatformUpgradeResponse{}, nil
		}
		if _, err = env.service.TriggerPlatformUpgrade(context.Background(), principal, "v0.3.0"); err != nil {
			t.Fatal(err)
		}
		serverImage, workerImage, ok := buildinfo.PlatformImages(buildinfo.DefaultPlatformImagePrefix, "v0.3.0")
		if !ok || env.audit.upgradeCalls[0].serverImage != serverImage || env.audit.upgradeCalls[0].workerImage != workerImage {
			t.Fatalf("本地推导镜像=%#v (want %q,%q)", env.audit.upgradeCalls, serverImage, workerImage)
		}
	})
}

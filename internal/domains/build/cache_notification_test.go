package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// seedBuildFailedChannel subscribes one webhook channel to BUILD_FAILED so
// outbox assertions can count delivery rows. EnqueueInTx only writes rows
// for enabled subscribing channels.
func seedBuildFailedChannel(t *testing.T, e environment) {
	t.Helper()
	access, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{"url": httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})).URL, "secret": ""})
	if err != nil {
		t.Fatal(err)
	}
	svc := notification.NewService(e.db, access, box, nil)
	if _, err := svc.CreateChannel(context.Background(), e.root, notification.CreateChannelInput{
		Name: "构建失败渠道", ChannelType: notification.TypeWebhook, Enabled: true,
		ScopeMode: notification.ScopeAll, Events: []string{notification.EventBuildFailed}, ConfigJSON: string(config),
	}); err != nil {
		t.Fatal(err)
	}
}

func failedDeliveryCount(t *testing.T, e environment, buildID string) int64 {
	t.Helper()
	var count int64
	if err := e.db.Table("notification_deliveries").Where("dedup_key = ?", "build:"+buildID+":failed").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// TestSaveConfigIgnoresDisableCache proves the saved application config never
// carries the per-build disable_cache flag.
func TestSaveConfigIgnoresDisableCache(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	saved := Config{Dockerfile: "Dockerfile", Context: ".", DisableCache: true}
	revision, err := e.service.SaveConfig(ctx, e.admin, "201", "301", 0, saved)
	if err != nil {
		t.Fatal(err)
	}
	config, err := e.service.GetConfig(ctx, e.admin, "201", "301")
	if err != nil {
		t.Fatal(err)
	}
	if config.Revision != revision || config.Config.DisableCache {
		t.Fatalf("保存配置不应携带 disable_cache=%#v", config.Config)
	}
}

// releaseSlot lets a claimed build reach a terminal state (STOPPED with
// desired RUN → FAILED) so its concurrency slot frees for the next claim.
func releaseSlot(t *testing.T, e environment, d Dispatch) {
	t.Helper()
	if _, err := e.service.ApplyEvent(context.Background(), e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "STOPPED", JobUID: "uid-" + d.BuildID}); err != nil {
		t.Fatal(err)
	}
}

// TestCreateBuildFreezesDisableCache proves the effective disableCache (request
// flag OR override) is frozen into the dispatched config snapshot only.
func TestCreateBuildFreezesDisableCache(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	override := true

	in := input("freeze-req")
	in.DisableCache = true
	view, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	d := claim(t, e)
	if d.BuildID != view.ID {
		t.Fatalf("认领到其他构建 %s != %s", d.BuildID, view.ID)
	}
	if !d.Config.DisableCache {
		t.Fatalf("请求标志未冻结=%#v", d.Config)
	}
	releaseSlot(t, e, d)

	other, err := e.service.CreateBuild(ctx, e.admin, "201", "302", func() CreateInput {
		cross := CreateInput{SourceSnapshotID: "402", ExpectedPolicyRevision: 1, IdempotencyKey: "freeze-ovr"}
		cross.Overrides = Overrides{DisableCache: &override}
		return cross
	}())
	if err != nil {
		t.Fatal(err)
	}
	d = claim(t, e)
	if d.BuildID != other.ID {
		t.Fatalf("认领到其他构建 %s != %s", d.BuildID, other.ID)
	}
	if !d.Config.DisableCache {
		t.Fatalf("覆盖未冻结=%#v", d.Config)
	}
	releaseSlot(t, e, d)

	plain := create(t, e, "freeze-off")
	d = claim(t, e)
	if d.BuildID != plain.ID {
		t.Fatalf("认领到其他构建 %s != %s", d.BuildID, plain.ID)
	}
	if d.Config.DisableCache {
		t.Fatalf("未请求时不应冻结=%#v", d.Config)
	}
}

// TestCreateGitBuildAndRetryFreezeDisableCache proves git acceptance and the
// retry path freeze the per-build flag the same way.
func TestCreateGitBuildAndRetryFreezeDisableCache(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	in := gitInput("git-freeze")
	in.DisableCache = true
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in); err != nil {
		t.Fatal(err)
	}
	d := claim(t, e)
	if d.Config.DisableCache != true {
		t.Fatalf("GIT 受理快照未冻结 DisableCache=%#v", d.Config)
	}

	// Retry of a failed build freezes the new request's flag into the new
	// snapshot; the original stays untouched. SOURCE_EXPIRED fires on the
	// claim path (reconcile skips queued builds); the snapshot must be valid
	// again before Retry re-validates it.
	expired := create(t, e, "retry-src")
	mustExec(t, e.db, `UPDATE source_snapshots SET expires_at=NOW()-INTERVAL '1 hour' WHERE id='401'`)
	if _, err := e.service.Claim(ctx, e.worker); err == nil {
		t.Fatal("过期源码不应被领取")
	}
	if got := get(t, e, expired.ID); got.State != Failed {
		t.Fatalf("过期源码应失败=%#v", got)
	}
	releaseSlot(t, e, d)
	mustExec(t, e.db, `UPDATE source_snapshots SET expires_at=NOW()+INTERVAL '1 hour' WHERE id='401'`)
	retryIn := input("retry-in")
	retryIn.DisableCache = true
	retried, err := e.service.Retry(ctx, e.admin, "201", "301", expired.ID, retryIn)
	if err != nil {
		t.Fatal(err)
	}
	final := claim(t, e)
	if final.BuildID != retried.ID || final.Config.DisableCache != true {
		t.Fatalf("重试快照 DisableCache=%v, 构建=%s/%s", final.Config.DisableCache, final.BuildID, retried.ID)
	}
	mustExec(t, e.db, `UPDATE source_snapshots SET expires_at=NOW()+INTERVAL '1 hour' WHERE id='401'`)
}

// TestDispatchPropagatesRegistryCacheMode proves Claim/PendingDispatch read
// registries.cache_mode as the single source of truth and fail closed to off
// for frozen disable_cache or invalid stored values.
func TestDispatchPropagatesRegistryCacheMode(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	setMode := func(mode string) {
		t.Helper()
		mustExec(t, e.db, `UPDATE registries SET cache_mode=? WHERE id=?`, mode, e.registry.ID)
	}

	setMode("max")
	view := create(t, e, "cache-max")
	d := claim(t, e)
	if d.BuildID != view.ID || d.RegistryCacheMode != buildrunner.CacheModeMax {
		t.Fatalf("Claim 缓存模式=%q, 期望 max", d.RegistryCacheMode)
	}
	releaseSlot(t, e, d)

	setMode("min")
	queued := create(t, e, "cache-min")
	dMin := claim(t, e)
	if dMin.BuildID != queued.ID {
		t.Fatalf("认领到其他构建 %s != %s", dMin.BuildID, queued.ID)
	}
	musterAttempt(t, e, dMin.AttemptID)
	items, err := e.service.PendingDispatch(ctx, e.worker, 10)
	if err != nil || len(items) == 0 {
		t.Fatalf("PendingDispatch=%v,%v", items, err)
	}
	found := false
	for _, item := range items {
		if item.AttemptID == dMin.AttemptID {
			found = true
			if item.RegistryCacheMode != buildrunner.CacheModeMin {
				t.Fatalf("PendingDispatch 缓存模式=%q, 期望 min", item.RegistryCacheMode)
			}
		}
	}
	if !found {
		t.Fatalf("PendingDispatch 未包含 attempt %s: %+v", dMin.AttemptID, items)
	}
	releaseSlot(t, e, dMin)

	// Frozen disable_cache forces off even though the registry says max.
	in := input("cache-disabled")
	in.DisableCache = true
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); err != nil {
		t.Fatal(err)
	}
	d = claim(t, e)
	if d.RegistryCacheMode != buildrunner.CacheModeOff {
		t.Fatalf("DisableCache 冻结后缓存模式=%q, 期望 off", d.RegistryCacheMode)
	}
	releaseSlot(t, e, d)

	// Invalid/missing registry row fails closed to off (invalid stored modes
	// are impossible through the registries_cache_mode_check constraint, so
	// the defense targets dangling registry references).
	missing := createForApp(t, e, "302", "402", "cache-missing")
	mustExec(t, e.db, `UPDATE builds SET registry_id=999999 WHERE id=?`, missing.ID)
	d = claim(t, e)
	if d.RegistryCacheMode != buildrunner.CacheModeOff {
		t.Fatalf("仓库缺失缓存模式=%q, 期望 off", d.RegistryCacheMode)
	}
}

// musterAttempt makes one claimed attempt dispatchable again for
// PendingDispatch (its lease was pushed into the future at claim time).
func musterAttempt(t *testing.T, e environment, attemptID string) {
	t.Helper()
	mustExec(t, e.db, `UPDATE build_attempts SET next_dispatch_at=NOW() WHERE id=?`, attemptID)
}

// TestBuildFailedNotificationOnTerminalTransitions proves BUILD_FAILED outbox
// rows are emitted transactionally on every non-canceled failure transition.
func TestBuildFailedNotificationOnTerminalTransitions(t *testing.T) {
	e := setup(t)
	seedBuildFailedChannel(t, e)
	ctx := context.Background()
	// 通知用例需要多次领取，抬高并发槽上限。
	mustExec(t, e.db, `UPDATE clusters SET capacity=10, auto_capacity=10 WHERE id=?`, e.cluster.ID)

	// 1) ApplyEvent FAILED.
	failed := create(t, e, "notif-applyevent")
	d := claim(t, e)
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "FAILED", JobUID: "uid-" + failed.ID, ErrorCode: "BUILD_EXEC_FAILED"}); err != nil {
		t.Fatal(err)
	}
	if got := failedDeliveryCount(t, e, failed.ID); got != 1 {
		t.Fatalf("ApplyEvent(FAILED) outbox 行=%d", got)
	}
	// Late duplicate on the already-terminal build must not add rows.
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 2, Kind: "STOPPED", JobUID: "uid-" + failed.ID}); err != nil {
		t.Fatal(err)
	}
	if got := failedDeliveryCount(t, e, failed.ID); got != 1 {
		t.Fatalf("终态迟到事件 outbox 行=%d", got)
	}
	var delivery struct {
		Payload map[string]any `gorm:"column:payload;serializer:json"`
	}
	if err := e.db.Table("notification_deliveries").Where("dedup_key = ?", "build:"+failed.ID+":failed").Take(&delivery).Error; err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(delivery.Payload)
	if strings.Contains(string(raw), "token") || strings.Contains(string(raw), "password") || strings.Contains(string(raw), "https://") {
		t.Fatalf("BUILD_FAILED 载荷疑似泄漏=%s", raw)
	}

	// 2) VerifyArtifact failure.
	verify := create(t, e, "notif-verify")
	d = claim(t, e)
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, verify.ID, verifier(func(_ context.Context, _ VerificationRequest) (VerificationResult, error) {
		return VerificationResult{}, ErrVerification
	})); err != nil {
		t.Fatal(err)
	}
	if got := failedDeliveryCount(t, e, verify.ID); got != 1 {
		t.Fatalf("VerifyArtifact 失败 outbox 行=%d", got)
	}

	// 3) SOURCE_EXPIRED (claim-path finish).
	exp := create(t, e, "notif-source")
	mustExec(t, e.db, `UPDATE source_snapshots SET expires_at=NOW()-INTERVAL '1 hour' WHERE id='401'`)
	now := time.Now().UTC()
	if _, err := e.service.Claim(ctx, e.worker); err == nil {
		t.Fatal("过期源码不应被领取")
	}
	mustExec(t, e.db, `UPDATE source_snapshots SET expires_at=NOW()+INTERVAL '1 hour' WHERE id='401'`)
	if got := get(t, e, exp.ID); got.State != Failed {
		t.Fatalf("SOURCE_EXPIRED 状态=%#v", got)
	}
	if got := failedDeliveryCount(t, e, exp.ID); got != 1 {
		t.Fatalf("SOURCE_EXPIRED outbox 行=%d", got)
	}

	// 4) TIMEOUT.
	timed := create(t, e, "notif-timeout")
	mustExec(t, e.db, `UPDATE builds SET created_at=?, deadline_at=? WHERE id=?`, now.Add(-2*time.Hour), now.Add(-time.Hour), timed.ID)
	if err := e.service.Reconcile(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := failedDeliveryCount(t, e, timed.ID); got != 1 {
		t.Fatalf("TIMEOUT outbox 行=%d", got)
	}

	// 5) LOST (cluster silent, two reconcile passes with a real clock).
	lost := create(t, e, "notif-lost")
	d = claim(t, e)
	mustExec(t, e.db, `UPDATE clusters SET last_seen=? WHERE id=?`, now.Add(-2*time.Minute), e.cluster.ID)
	if err := e.service.Reconcile(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := e.service.Reconcile(ctx, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := get(t, e, lost.ID); got.State != Lost {
		t.Fatalf("LOST 状态=%#v", got)
	}
	if got := failedDeliveryCount(t, e, lost.ID); got != 1 {
		t.Fatalf("LOST outbox 行=%d", got)
	}
	_ = d

	// 6) CANCELED never notifies.
	mustExec(t, e.db, `UPDATE clusters SET last_seen=NOW() WHERE id=?`, e.cluster.ID)
	canceled := create(t, e, "notif-cancel")
	if _, err := e.service.Cancel(ctx, e.admin, "201", "301", canceled.ID); err != nil {
		t.Fatal(err)
	}
	if got := failedDeliveryCount(t, e, canceled.ID); got != 0 {
		t.Fatalf("CANCELED 不应产生 outbox 行=%d", got)
	}
}

// TestEnqueueInTxRequiresTx proves EnqueueInTx refuses to run without a
// caller transaction (the outbox contract: the state transition and the
// delivery row must commit atomically).
func TestEnqueueInTxRequiresTx(t *testing.T) {
	if err := notification.EnqueueInTx(nil, notification.Event{EventType: notification.EventBuildFailed, DedupKey: "x"}); err == nil {
		t.Fatal("nil 事务应报错")
	}
}

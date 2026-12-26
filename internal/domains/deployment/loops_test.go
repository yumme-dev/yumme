package deployment

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// markAutoDeploy pins the default deployment and a confirmed revision.
func markAutoDeploy(t *testing.T, e environment, app, expectedServing string) {
	t.Helper()
	mustExec(t, e.db, "UPDATE builds SET deployment_id=(SELECT id FROM application_deployments WHERE application_id=builds.application_id AND slug='default' ORDER BY id LIMIT 1), runtime_config_revision=1, expected_serving_release=NULLIF(?::text, '')::bigint WHERE application_id=?", expectedServing, app)
}

func countRows(t *testing.T, e environment, model any, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := e.db.Model(model).Where(query, args...).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func TestAutoPublishSkipsUnverifiedOrManualBuilds(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// 默认 auto_deploy=FALSE：不发布。
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("auto_deploy=false 被发布:%d %v", published, err)
	}
	// 产物仍在 VERIFYING（真实流程中构建事件先于产物验证到达）：不发布。
	markAutoDeploy(t, e, "302", "")
	mustExec(t, e.db, "UPDATE builds SET artifact_state='VERIFYING', artifact_verified_at=NULL WHERE id='302'")
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("VERIFYING 产物被发布:%d %v", published, err)
	}
	// 构建未到 SUCCEEDED（RUNNING/VERIFYING_ARTIFACT 中间态）：即使产物已 VERIFIED 也不发布。
	mustExec(t, e.db, "UPDATE builds SET artifact_state='VERIFIED', artifact_verified_at=NOW() WHERE id='302'")
	mustExec(t, e.db, "UPDATE builds SET state='RUNNING', stage='VERIFYING_ARTIFACT' WHERE id='302'")
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("未成功构建被发布:%d %v", published, err)
	}
	if count := countRows(t, e, &releaseRecord{}, "workspace_id = ?", "201"); count != 0 {
		t.Fatal("不应产生任何 release")
	}
}

func TestAutoPublishCreatesReleaseAndOperationThenIdempotent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	markAutoDeploy(t, e, "302", "")
	published, err := e.service.AutoPublish(ctx, 10)
	if err != nil || published != 1 {
		t.Fatalf("自动发布受理失败:%d %v", published, err)
	}
	var build struct{ ID string }
	if err := e.db.Table("builds").Select("id").Where("application_id = '302'").Take(&build).Error; err != nil {
		t.Fatal(err)
	}
	var release releaseRecord
	if err := e.db.First(&release, "application_id = '302'").Error; err != nil {
		t.Fatal(err)
	}
	if text(release.BuildID) != build.ID || release.RuntimeConfigRevision != 1 || release.Source != Deploy || release.CreatedBy != "101" {
		t.Fatalf("release 绑定错误:%#v", release)
	}
	var op operationRecord
	if err := e.db.First(&op, "application_id = '302'").Error; err != nil {
		t.Fatal(err)
	}
	if op.Action != Deploy || op.State != Queued || op.DeploymentID == "" || op.CreatedBy != "101" {
		t.Fatalf("operation 受理错误:%#v", op)
	}
	// 请求幂等键已迁到共享 idempotency_keys 表（动作作用域限定本应用与默认槽位）。
	if count := countRows(t, e, &model.IdempotencyKey{}, "action = ? AND key = ?", idempotencyAction(Deploy, op.DeploymentID), "autodeploy:"+build.ID); count != 1 {
		t.Fatalf("幂等键未落库:%d", count)
	}
	// 重复扫描幂等：不再产生第二个 release/operation，也不再计数。
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("重复扫描非幂等:%d %v", published, err)
	}
	if count := countRows(t, e, &releaseRecord{}, "application_id = '302'"); count != 1 {
		t.Fatal("幂等扫描产生多个 release")
	}
	if count := countRows(t, e, &operationRecord{}, "application_id = '302'"); count != 1 {
		t.Fatal("幂等扫描产生多个 operation")
	}
}

func TestAutoPublishConcurrentRunsProduceSingleRelease(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	markAutoDeploy(t, e, "302", "")
	const n = 4
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 并发竞争下的冲突/重复都属于预期跳过，不应返回错误。
			if _, err := e.service.AutoPublish(ctx, 10); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if count := countRows(t, e, &releaseRecord{}, "application_id = '302'"); count != 1 {
		t.Fatal("并发自动发布产生多个 release")
	}
	if count := countRows(t, e, &operationRecord{}, "application_id = '302'"); count != 1 {
		t.Fatal("并发自动发布产生多个 operation")
	}
}

// insertAutoDeployBuild adds a second verified artifact for the target application.
func insertAutoDeployBuild(t *testing.T, e environment, app, expectedServing string) string {
	t.Helper()
	buildID := "1" + app
	mustExec(t, e.db, `INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, runtime_config_revision, expected_serving_release, state, artifact_state, artifact_verified_at, artifact_digest, desired_state, deadline_at, deployment_id) VALUES (?, '201', ?, '101', 1, ?, ?, 0, '{}'::jsonb, 1, ?, ?, ?, 'linux/amd64', 1, NULLIF(?::text, '')::bigint, 'SUCCEEDED', 'VERIFIED', NOW(), ?, 'RUN', NOW()+INTERVAL '1 hour', ?)`,
		buildID, app, app, strings.Repeat("c", 64), e.cluster.ID, e.registry.ID, "registry.example.com/tenant/"+app+"-extra", expectedServing, "sha256:"+strings.Repeat("e", 64), testkit.DeploymentID(t, e.db, app, "", "default"))
	return buildID
}

func TestAutoPublishExpectedServingMismatchSkipsWithoutRollback(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	serving := create(t, e, "one")
	finishHTTP(t, e, serving)
	// 另一个自动发布构建期望的 serving 与当前不一致：跳过并审计，绝不把应用回滚到该构建产物。
	artifact := insertAutoDeployBuild(t, e, "301", "999")
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("serving 期望不匹配仍发布:%d %v", published, err)
	}
	v := status(t, e)
	if v.ServingReleaseID != serving.Release.ID || v.Generation != 1 {
		t.Fatalf("跳过时改变了当前服务:%#v", v)
	}
	if count := countRows(t, e, &model.AuditEvent{}, "action = ? AND object_type = 'build'", "application.deployment.autodeploy.skip.serving_mismatch"); count != 1 {
		t.Fatal("未审计 serving 不匹配原因")
	}
	// serving 期望可经回滚/再发布恢复一致，候选保持重试不关停。
	var deployed bool
	if err := e.db.Table("builds").Select("runtime_config_revision IS NOT NULL AND NOT auto_deploy_handled").Where("id = '1301'").Take(&deployed).Error; err != nil {
		t.Fatal(err)
	}
	if !deployed {
		t.Fatal("serving 不匹配被当作永久失效关停")
	}
	// 期望修正为当前 serving 后正常发布，且记录前一个 serving。
	mustExec(t, e.db, "UPDATE builds SET expected_serving_release=? WHERE id='1301'", serving.Release.ID)
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 1 {
		t.Fatalf("serving 期望匹配未发布:%d %v", published, err)
	}
	var latest releaseRecord
	if err := e.db.Order("created_at DESC").First(&latest, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if text(latest.BuildID) != artifact || text(latest.PreviousServingID) != serving.Release.ID {
		t.Fatalf("自动发布未正确衔接 serving:%#v", latest)
	}
	if v := status(t, e); v.Generation != 2 || v.ServingReleaseID != serving.Release.ID {
		t.Fatalf("受理冒充成功:%#v", v)
	}
}

func TestAutoPublishDoesNotRestartApplicationStoppedDuringBuild(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	serving := create(t, e, "serving")
	finishHTTP(t, e, serving)
	insertAutoDeployBuild(t, e, "301", serving.Release.ID)
	mustExec(t, e.db, "UPDATE builds SET expected_runtime_generation = ? WHERE id = ?", serving.Operation.Generation, "1301")
	stopped, err := e.service.Stop(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "stop-during-build"})
	if err != nil {
		t.Fatal(err)
	}
	event := readyEvent(stopped, 1)
	event.Kind, event.Replicas, event.ReadyReplicas = "STOPPED", 0, 0
	if _, err := e.service.ApplyObservation(ctx, e.worker, event); err != nil {
		t.Fatal(err)
	}
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("构建期间停止应用后仍受理自动发布：%d %v", published, err)
	}
	if got := status(t, e); got.ObservedState != Stopped || got.Generation != stopped.Operation.Generation {
		t.Fatalf("自动发布改变了停止状态：%+v", got)
	}
	if countRows(t, e, &model.AuditEvent{}, "action = ?", "application.deployment.autodeploy.skip.stale_generation") != 1 {
		t.Fatal("缺少运行代际前移的自动发布跳过审计")
	}
}

func TestAutoPublishSkipsWhenFrozenConfigSuperseded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	markAutoDeploy(t, e, "302", "")
	cfg := runtimeconfig.DefaultInput()
	cfg.Confirmed = true
	cfg.ExpectedRevision = 1
	if _, err := e.configs.Save(ctx, e.root, "201", "302", cfg); err != nil {
		t.Fatal(err)
	}
	if published, err := e.service.AutoPublish(ctx, 10); err != nil || published != 0 {
		t.Fatalf("冻结配置被新版本取代仍发布:%d %v", published, err)
	}
	if count := countRows(t, e, &releaseRecord{}, "application_id = '302'"); count != 0 {
		t.Fatal("不应产生 release")
	}
	if count := countRows(t, e, &model.AuditEvent{}, "action = ?", "application.deployment.autodeploy.skip.stale_config"); count != 1 {
		t.Fatal("未审计配置前移原因")
	}
	// 配置被取代是永久失效：候选关停 auto_deploy 移出重试队列，不再占满批次。
	var deployed bool
	if err := e.db.Table("builds").Select("runtime_config_revision IS NOT NULL AND NOT auto_deploy_handled").Where("application_id = '302'").Take(&deployed).Error; err != nil {
		t.Fatal(err)
	}
	if deployed {
		t.Fatal("永久失效候选未移出自动发布重试队列")
	}
}

func TestAutoPublishLimitInvalid(t *testing.T) {
	e := setup(t)
	if _, err := e.service.AutoPublish(context.Background(), 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("非法 limit 未拒绝")
	}
}

func TestClaimPendingVerificationFailureBacksOffCandidate(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	create(t, e, "one")
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error { return errors.New("registry unavailable") })
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrVerification) {
		t.Fatalf("核验失败应返回 ErrVerification: %v", err)
	}
	var op operationRecord
	if err := e.db.First(&op, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	// 核验失败的操作单独退避：到期时间推后，不再每轮排在同一 worker 的队首。
	if !op.NextDispatchAt.After(time.Now().Add(40 * time.Second)) {
		t.Fatalf("核验失败未单独退避:%v", op.NextDispatchAt)
	}
	// 退避期间候选不再到期，重复领取拿不到任何任务。
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("退避中的候选不应被再次领取:%v", err)
	}
}

func TestSweepMarksStaleObservationsUnknown(t *testing.T) {
	e := setup(t)
	r := create(t, e, "one")
	finishHTTP(t, e, r)
	var before stateRecord
	if err := e.db.First(&before, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if before.ObservedState != "RUNNING" {
		t.Fatalf("前置状态错误:%#v", before)
	}
	mustExec(t, e.db, "UPDATE application_runtime_states SET last_observed_at = NOW() - INTERVAL '10 minutes' WHERE application_id='301'")
	if err := e.service.Sweep(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var after stateRecord
	if err := e.db.First(&after, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if after.ObservedState != Unknown {
		t.Fatalf("过期观察未置 UNKNOWN:%#v", after)
	}
	// 历史服务事实不被收敛抹除。
	if text(after.ServingReleaseID) != r.Release.ID {
		t.Fatalf("收敛抹除历史服务事实:%#v", after)
	}
}

func TestClaimPendingVerificationRecoversAfterMark(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "one")
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error { return errors.New("registry unavailable") })
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrVerification) {
		t.Fatalf("核验失败未拒绝: %v", err)
	}
	// 标记窗口内不可领取：候选在访问仓库之前已被推后。
	if _, err := e.service.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("标记窗口内被领取: %v", err)
	}
	// 仓库恢复后重新到期即可领取：操作未被改动，无需重新受理。
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error { return nil })
	mustExec(t, e.db, "UPDATE deployment_operations SET next_dispatch_at = NOW() WHERE id = ?", r.Operation.ID)
	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil || dispatch.OperationID != r.Operation.ID {
		t.Fatalf("恢复后未领取: %#v %v", dispatch, err)
	}
}

func TestAutoPublishDefersVerificationFailures(t *testing.T) {
	e := setup(t)
	markAutoDeploy(t, e, "302", "")
	calls := 0
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error {
		calls++
		return errors.New("registry unavailable")
	})
	if published, err := e.service.AutoPublish(context.Background(), 10); err != nil || published != 0 {
		t.Fatalf("首轮受理:%d %v", published, err)
	}
	if calls != 1 {
		t.Fatalf("首轮未访问仓库: %d", calls)
	}
	// 退避窗口内重复扫描不再访问仓库，也不重复受理。
	if published, err := e.service.AutoPublish(context.Background(), 10); err != nil || published != 0 {
		t.Fatalf("退避轮受理:%d %v", published, err)
	}
	if calls != 1 {
		t.Fatalf("退避窗口内仍访问仓库: %d", calls)
	}
	// 窗口过后恢复重试；仓库可用后正常受理并清除退避。
	e.service.publishMu.Lock()
	e.service.publishBackoff = map[string]time.Time{}
	e.service.publishMu.Unlock()
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error { return nil })
	if published, err := e.service.AutoPublish(context.Background(), 10); err != nil || published != 1 {
		t.Fatalf("恢复轮受理:%d %v", published, err)
	}
	if e.service.publishDeferred(mustBuildID(t, e)) {
		t.Fatal("成功后未清除退避")
	}
}

// mustBuildID 返回 app_two 自动发布构建的 ID（测试辅助）。
func mustBuildID(t *testing.T, e environment) string {
	t.Helper()
	var value struct{ ID string }
	if err := e.db.Table("builds").Select("id").Where("application_id = '302'").Take(&value).Error; err != nil {
		t.Fatal(err)
	}
	return value.ID
}

func TestAutoPublishDisablesArtifactInvalidCandidates(t *testing.T) {
	e := setup(t)
	markAutoDeploy(t, e, "302", "")
	e.service.verifier = verifierFunc(func(context.Context, ArtifactSnapshot) error {
		return ErrArtifactInvalid
	})
	if published, err := e.service.AutoPublish(context.Background(), 10); err != nil || published != 0 {
		t.Fatalf("受理:%d %v", published, err)
	}
	if count := countRows(t, e, &model.AuditEvent{}, "action = ?", "application.deployment.autodeploy.skip.artifact_invalid"); count != 1 {
		t.Fatal("未审计产物永久失效")
	}
	var deployed bool
	if err := e.db.Table("builds").Select("runtime_config_revision IS NOT NULL AND NOT auto_deploy_handled").Where("application_id = '302'").Take(&deployed).Error; err != nil || deployed {
		t.Fatalf("产物永久失效候选未关停: %v %v", deployed, err)
	}
}

func TestAutoPublishProcessesNewerCandidateBehindDeferredOldest(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// 最老候选 app_two 核验失败进入退避；limit=1 的下一轮应处理新候选。
	markAutoDeploy(t, e, "302", "")
	artifact := insertAutoDeployBuild(t, e, "301", "")
	// 两个候选使用数据库时钟排序，避免 GORM 写入时间与数据库时钟偏差。
	mustExec(t, e.db, "UPDATE builds SET created_at = NOW() - INTERVAL '1 minute' WHERE application_id = '302'")
	e.service.verifier = verifierFunc(func(_ context.Context, in ArtifactSnapshot) error {
		if in.ID == "302" {
			return errors.New("registry unavailable")
		}
		return nil
	})
	if published, err := e.service.AutoPublish(ctx, 1); err != nil || published != 0 {
		t.Fatalf("第一轮:%d %v", published, err)
	}
	if published, err := e.service.AutoPublish(ctx, 1); err != nil || published != 1 {
		t.Fatalf("退避中的最老候选占满名额:%d %v", published, err)
	}
	var release releaseRecord
	if err := e.db.Order("created_at DESC").First(&release, "application_id = '301'").Error; err != nil || text(release.BuildID) != artifact {
		t.Fatalf("未发布新候选: %+v %v", release, err)
	}
}

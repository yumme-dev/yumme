package deployment

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

// starvationBuildCount exceeds the old fetch-window starvation point: with the
// pre-fix scan the oldest published-but-unhandled builds permanently filled
// the (limit*autoDeployOverfetch) fetch window, so builds beyond it were
// starved forever. 71 builds with a scan limit of 1 (fetch window 4) fails
// decisively on the old behavior and proves the newest build is still picked
// up immediately under the fixed scan.
const starvationBuildCount = 71

// insertStarvationBuilds seeds count auto-deploy builds for app "302": all
// SUCCEEDED with a VERIFIED artifact, frozen config revision 1, no serving
// expectation. IDs are ascending so (created_at, id) order matches insertion
// order deterministically.
func insertStarvationBuilds(t *testing.T, e environment, count int) []string {
	t.Helper()
	ids := make([]string, 0, count)
	for i := 1; i <= count; i++ {
		id := fmt.Sprintf("9%03d", i)
		ids = append(ids, id)
		mustExec(t, e.db, `INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version, source_snapshot_id, source_sha256, config_revision, config_snapshot, policy_revision, cluster_id, registry_id, repository, platform, runtime_config_revision, expected_serving_release, state, artifact_state, artifact_verified_at, artifact_digest, desired_state, deadline_at, deployment_id) VALUES (?, '201', '302', '101', 1, ?, ?, 0, '{}'::jsonb, 1, ?, ?, ?, 'linux/amd64', 1, NULL, 'SUCCEEDED', 'VERIFIED', NOW(), ?, 'RUN', NOW()+INTERVAL '1 hour', ?)`,
			id, "302", strings.Repeat("c", 64), e.cluster.ID, e.registry.ID, "registry.example.com/tenant/302-starve-"+id, "sha256:"+strings.Repeat("e", 64), testkit.DeploymentID(t, e.db, "302", "", "default"))
	}
	return ids
}

// completeStarvationOperations simulates the lifecycle completion of accepted
// deploy operations (active op released, operation terminal) without driving
// a real observation cycle: the starvation mechanics under test live purely
// in the scan/candidate path, and keeping serving_release_id empty keeps
// every build's empty serving expectation satisfiable.
func completeStarvationOperations(t *testing.T, e environment) {
	t.Helper()
	mustExec(t, e.db, "UPDATE deployment_operations SET state='SUCCEEDED', finished_at=NOW() WHERE application_id='302' AND state IN ('QUEUED','APPLYING','WAITING_READY','RECONCILING')")
	mustExec(t, e.db, "UPDATE application_runtime_states SET active_operation_id=NULL WHERE application_id='302'")
}

// TestAutoPublishBeyondSeventyBuildsNeverStarves proves the auto-deploy scan
// no longer starves: >70 succeeded auto-deploy builds are all accepted by
// small-limit scans, and the last build is published immediately — each
// published build leaves the scan for good via MarkAutoDeployHandled instead
// of permanently occupying the fetch window.
func TestAutoPublishBeyondSeventyBuildsNeverStarves(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ids := insertStarvationBuilds(t, e, starvationBuildCount)

	published := 0
	// 200 rounds is a generous bound; the fixed scan needs exactly
	// starvationBuildCount productive rounds.
	for round := 0; round < 200; round++ {
		count, err := e.service.AutoPublish(ctx, 1)
		if err != nil {
			t.Fatalf("扫描轮 %d 失败: %v", round+1, err)
		}
		if count == 0 {
			break
		}
		if count != 1 {
			t.Fatalf("limit=1 的扫描轮发布了 %d 个候选", count)
		}
		completeStarvationOperations(t, e)
		published += count
	}
	if published != starvationBuildCount {
		t.Fatalf("只发布了 %d/%d 个构建：新构建被旧候选饿死", published, starvationBuildCount)
	}
	// The final scan round is quiet: everything consumed.
	if count, err := e.service.AutoPublish(ctx, 1); err != nil || count != 0 {
		t.Fatalf("全部消费后扫描应安静: %d %v", count, err)
	}
	// Every build produced exactly one release, including the newest one.
	for _, id := range ids {
		var release releaseRecord
		if err := e.db.First(&release, "application_id = '302' AND build_id = ?", id).Error; err != nil {
			if id == ids[len(ids)-1] {
				t.Fatalf("最后一个构建 %s 未被立即发布（饿死）: %v", id, err)
			}
			t.Fatalf("构建 %s 未产生 release: %v", id, err)
		}
	}
	var releases int64
	if err := e.db.Model(&releaseRecord{}).Where("application_id = '302'").Count(&releases).Error; err != nil {
		t.Fatal(err)
	}
	if releases != starvationBuildCount {
		t.Fatalf("release 总数=%d，期望 %d", releases, starvationBuildCount)
	}
	// Every consumed build is flagged handled and left the scan queue.
	var handled int64
	if err := e.db.Table("builds").Where("application_id = '302' AND auto_deploy_handled = TRUE").Count(&handled).Error; err != nil {
		if isUndefinedColumn(err) {
			t.Fatalf("builds.auto_deploy_handled 列缺失（wave-1 迁移未应用）: %v", err)
		}
		t.Fatal(err)
	}
	if handled != starvationBuildCount {
		t.Fatalf("已消费标记数=%d，期望 %d", handled, starvationBuildCount)
	}
}

// isUndefinedColumn reports PostgreSQL undefined-column (42703) errors.
func isUndefinedColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "42703")
}

// newTestRedis returns a shared Redis client when TEST_REDIS_ADDR is set so
// the cross-replica backoff tests exercise the real coordination; without it
// they skip and the in-process fallback paths keep running (same convention
// as the session/oauth suites).
func newTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	client := goredis.NewClient(&goredis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// replicaService derives an independent control-plane replica from the test
// environment: the same database and domain dependencies as the environment's
// service, but fresh in-process backoff state and the given shared Redis.
func replicaService(e environment, redis *goredis.Client) *Service {
	s := &Service{
		db: e.service.db, access: e.service.access, configs: e.service.configs, builds: e.service.builds, verifier: e.service.verifier,
		logs: e.service.logs, metrics: e.service.metrics,
	}
	if redis != nil {
		s.redis = redis
	}
	return s
}

// randomTestID returns a fresh identifier so repeated runs and parallel
// packages never collide on a backoff key left in the shared Redis.
func randomTestID(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("bkf-%x", b)
}

// TestPublishBackoffSharedAcrossReplicas proves the auto-deploy publish
// backoff is multi-replica safe: deferPublish on replica A is observed by
// publishDeferred on replica B sharing the same Redis, the key carries the
// backoff window as its TTL, and clearPublishBackoff clears it for both.
func TestPublishBackoffSharedAcrossReplicas(t *testing.T) {
	client := newTestRedis(t)
	e := setup(t)
	replicaB := replicaService(e, client)
	e.service.WithRedis(client) // replica A
	replicaA := e.service
	buildID := randomTestID(t)
	other := randomTestID(t)
	t.Cleanup(func() {
		_ = client.Del(context.Background(), publishBackoffKey(buildID)).Err()
		_ = client.Del(context.Background(), publishBackoffKey(other)).Err()
	})

	replicaA.deferPublish(buildID)
	if !replicaB.publishDeferred(buildID) {
		t.Fatal("replica B did not observe replica A's publish backoff")
	}
	pttl, err := client.PTTL(context.Background(), publishBackoffKey(buildID)).Result()
	if err != nil || pttl <= 0 || pttl > publishRetryBackoff {
		t.Fatalf("backoff key must carry the window TTL: %v %v", pttl, err)
	}
	// A build that was never deferred inherits no backoff.
	if replicaB.publishDeferred(other) {
		t.Fatal("an unrelated build inherited a backoff")
	}
	// Clearing on either replica lifts the window for both.
	replicaA.clearPublishBackoff(buildID)
	if replicaA.publishDeferred(buildID) || replicaB.publishDeferred(buildID) {
		t.Fatal("cleared backoff still observed")
	}
}

// TestResumeBackoffSharedAcrossReplicas proves the observation-resume claim
// is the cross-replica race: after replica A synthesizes the RECONCILE
// dispatch through the Redis SETNX claim, replica B sharing the same Redis
// stays quiet — two replicas never double-dispatch resume commands for the
// same stale application.
func TestResumeBackoffSharedAcrossReplicas(t *testing.T) {
	client := newTestRedis(t)
	e := setup(t)
	replicaB := replicaService(e, client)
	e.service.WithRedis(client) // replica A
	r := create(t, e, "resume-redis")
	finishHTTP(t, e, r)
	ctx := context.Background()
	// Stale the observation past the resume threshold (the worker-restart
	// shape) so both replicas see the same resume candidate.
	mustExec(t, e.db, "UPDATE application_runtime_states SET last_observed_at = NOW() - INTERVAL '3 minutes' WHERE workspace_id='201' AND application_id='301'")
	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Action != Reconcile || dispatch.ReleaseID != r.Release.ID {
		t.Fatalf("replica A must synthesize the resume dispatch: %+v", dispatch)
	}
	key := resumeBackoffKey(e.worker.ClusterID, r.Release.ID)
	pttl, err := client.PTTL(ctx, key).Result()
	if err != nil || pttl <= 0 || pttl > resumeBackoffWindow {
		t.Fatalf("resume claim must carry the window TTL: %v %v", pttl, err)
	}
	t.Cleanup(func() { _ = client.Del(context.Background(), key).Err() })
	// Replica B must not double-dispatch the same stale application's resume.
	if _, err := replicaB.ClaimPending(ctx, e.worker); !errors.Is(err, ErrNoPending) {
		t.Fatalf("replica B double-dispatched the resume: %v", err)
	}
	// The in-process fallback path stays consistent: with Redis unreachable
	// the replica decides from its own map — placeholder for the unit path
	// covered by TestClaimPendingSynthesizesObservationResume (no Redis).
}

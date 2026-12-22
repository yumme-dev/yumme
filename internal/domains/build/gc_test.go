package build

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

// gcDeleter records Delete calls and replays scripted results per digest.
type gcDeleter struct {
	calls   []string
	results map[string]error
}

func (d *gcDeleter) Delete(_ context.Context, registryID, repository, digest string) error {
	d.calls = append(d.calls, digestOrigin(registryID, repository, digest))
	if err, ok := d.results[digest]; ok {
		return err
	}
	return nil
}

func digestOrigin(registryID, repository, digest string) string {
	return registryID + "|" + repository + "|" + digest
}

func gcDigest(seed rune) string {
	return "sha256:" + strings.Repeat(string(seed), 64)
}

// gcSetup opens a real Postgres test schema; PruneArtifacts only needs the
// database handle, so a bare Service projection is enough here.
func gcSetup(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	return &Service{db: db}, db
}

// gcApplication inserts a minimal applications row.
func gcApplication(t *testing.T, db *gorm.DB, id int64, status string) {
	t.Helper()
	if status == "" {
		status = "ACTIVE"
	}
	mustExec(t, db, `INSERT INTO applications (id, workspace_id, name, address_suffix, status) VALUES (?, 201, ?, ?, ?)`,
		id, fmt.Sprintf("app%d", id), fmt.Sprintf("gc%04d", id), status)
}

// gcBuild inserts a minimal terminal GIT-origin build with the given artifact
// facts; created offsets control the keep-rank ordering (older first).
func gcBuild(t *testing.T, db *gorm.DB, id, applicationID, registryID int64, digest, state, artifactState string, age time.Duration) {
	t.Helper()
	mustExec(t, db, `INSERT INTO builds (id, workspace_id, application_id, actor_id, actor_auth_version,
		source_type, source_snapshot_id, git_repo_url, config_revision, config_snapshot, policy_revision,
		registry_id, repository, tag, platform, execution_snapshot, state, artifact_digest, artifact_state,
		deadline_at, created_at, updated_at)
		VALUES (?, 201, ?, 102, 1, 'GIT', NULL, 'https://example.com/org/repo.git', 0, '{}', 1,
		?, ?, ?, 'linux/amd64', '{}', ?, ?, ?, now() + interval '1 hour', ?, ?)`,
		id, applicationID, registryID, fmt.Sprintf("reg.example.com/app%d", applicationID), fmt.Sprintf("%d", id), state, digest, artifactState,
		time.Now().Add(-time.Hour+age).UTC(), time.Now().Add(-time.Hour+age).UTC())
}

// gcRelease inserts an application release pinning a build either by build_id
// (build-backed) or by the (registry, repository, digest) tuple (direct image).
func gcRelease(t *testing.T, db *gorm.DB, id int64, buildID, registryID int64, repository, digest string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO application_releases (workspace_id, application_id, build_id,
		runtime_config_revision, registry_id, repository, digest, image_ref, platform, placement_snapshot, domains, source)
		VALUES (?, 301, ?, 1, ?, ?, ?, ?, 'linux/amd64', '{}', '[]', 'DEPLOY')`,
		id, buildID, registryID, repository, digest, fmt.Sprintf("direct-%d", id))
}

func gcState(t *testing.T, db *gorm.DB, id int64) string {
	t.Helper()
	var state string
	if err := db.Raw(`SELECT artifact_state FROM builds WHERE id = ?`, id).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// TestPruneArtifactsKeepsNewestVerifiedPerApplication verifies the per-app
// keep window: with keepPerApp=2 the two newest unreferenced VERIFIED builds
// stay VERIFIED and older ones are deleted remotely and marked PRUNED.
func TestPruneArtifactsKeepsNewestVerifiedPerApplication(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcBuild(t, db, 7001, 301, 8001, gcDigest('a'), Succeeded, ArtifactVerified, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8001, gcDigest('b'), Succeeded, ArtifactVerified, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Succeeded, ArtifactVerified, 2*time.Minute)
	gcBuild(t, db, 7004, 301, 8001, gcDigest('d'), Succeeded, ArtifactVerified, 3*time.Minute)
	deleter := &gcDeleter{}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 2 {
		t.Fatalf("pruned=%d", pruned)
	}
	if gcState(t, db, 7001) != ArtifactPruned || gcState(t, db, 7002) != ArtifactPruned {
		t.Fatalf("旧构建未被修剪: %s %s", gcState(t, db, 7001), gcState(t, db, 7002))
	}
	if gcState(t, db, 7003) != ArtifactVerified || gcState(t, db, 7004) != ArtifactVerified {
		t.Fatalf("保留窗口内构建被误删: %s %s", gcState(t, db, 7003), gcState(t, db, 7004))
	}
	if len(deleter.calls) != 2 {
		t.Fatalf("远程删除次数=%d", len(deleter.calls))
	}
	want := digestOrigin("8001", "reg.example.com/app301", gcDigest('a'))
	if deleter.calls[0] != want {
		t.Fatalf("未按最旧优先删除: %v", deleter.calls)
	}
}

// TestPruneArtifactsProtectsReferencedBuilds verifies that releases pin
// builds permanently, both via build_id and via the image origin tuple, even
// when the referenced builds are older than the keep window; protected rows
// also do not consume the keep budget of unreferenced rows.
func TestPruneArtifactsProtectsReferencedBuilds(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcBuild(t, db, 7001, 301, 8001, gcDigest('a'), Succeeded, ArtifactVerified, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8001, gcDigest('b'), Succeeded, ArtifactVerified, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Succeeded, ArtifactVerified, 2*time.Minute)
	gcBuild(t, db, 7004, 301, 8001, gcDigest('d'), Succeeded, ArtifactVerified, 3*time.Minute)
	gcBuild(t, db, 7005, 301, 8001, gcDigest('e'), Succeeded, ArtifactVerified, 4*time.Minute)
	// 7001 is referenced via its build_id (current serving release).
	gcRelease(t, db, 8001, 7001, 8001, "reg.example.com/app301", gcDigest('a'))
	// 7002 is referenced via the image origin tuple only (direct image release).
	gcRelease(t, db, 8002, 0, 8001, "reg.example.com/app301", gcDigest('b'))
	deleter := &gcDeleter{}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 1 {
		t.Fatalf("pruned=%d", pruned)
	}
	if gcState(t, db, 7001) != ArtifactVerified || gcState(t, db, 7002) != ArtifactVerified {
		t.Fatalf("被发布引用的构建被误删: %s %s", gcState(t, db, 7001), gcState(t, db, 7002))
	}
	if gcState(t, db, 7003) != ArtifactPruned {
		t.Fatalf("保留窗口外未引用构建未被修剪: %s", gcState(t, db, 7003))
	}
	if gcState(t, db, 7004) != ArtifactVerified || gcState(t, db, 7005) != ArtifactVerified {
		t.Fatalf("保留窗口内构建被误删: %s %s", gcState(t, db, 7004), gcState(t, db, 7005))
	}
	if len(deleter.calls) != 1 || deleter.calls[0] != digestOrigin("8001", "reg.example.com/app301", gcDigest('c')) {
		t.Fatalf("远程删除调用=%v", deleter.calls)
	}
}

// TestPruneArtifactsPrunesResidualAndInvalidImmediately verifies that
// unusable artifacts are pruned regardless of the keep window.
func TestPruneArtifactsPrunesResidualAndInvalidImmediately(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcBuild(t, db, 7001, 301, 8001, gcDigest('a'), Failed, ArtifactResidual, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8001, gcDigest('b'), Failed, ArtifactInvalid, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Succeeded, ArtifactVerified, 2*time.Minute)
	deleter := &gcDeleter{}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 10, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 2 {
		t.Fatalf("pruned=%d", pruned)
	}
	if gcState(t, db, 7001) != ArtifactPruned || gcState(t, db, 7002) != ArtifactPruned {
		t.Fatalf("RESIDUAL/INVALID 未被立即修剪: %s %s", gcState(t, db, 7001), gcState(t, db, 7002))
	}
	if gcState(t, db, 7003) != ArtifactVerified {
		t.Fatalf("保留窗口内 VERIFIED 构建被误删: %s", gcState(t, db, 7003))
	}
}

// TestPruneArtifactsPrunesDeletedApplicationBuilds verifies that builds of a
// DELETED application are pruned immediately, unless a release still pins
// them.
func TestPruneArtifactsPrunesDeletedApplicationBuilds(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcApplication(t, db, 302, "DELETED")
	gcBuild(t, db, 7001, 302, 8001, gcDigest('a'), Succeeded, ArtifactVerified, 0*time.Minute)
	gcBuild(t, db, 7002, 302, 8001, gcDigest('b'), Succeeded, ArtifactVerified, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Succeeded, ArtifactVerified, 2*time.Minute)
	// A rollbackable release keeps the older build of the deleted application.
	gcRelease(t, db, 8001, 7001, 8001, "reg.example.com/app302", gcDigest('a'))
	deleter := &gcDeleter{}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 10, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 1 {
		t.Fatalf("pruned=%d", pruned)
	}
	if gcState(t, db, 7001) != ArtifactVerified {
		t.Fatalf("已删除应用仍被引用的构建被误删: %s", gcState(t, db, 7001))
	}
	if gcState(t, db, 7002) != ArtifactPruned {
		t.Fatalf("已删除应用的无引用构建未被修剪: %s", gcState(t, db, 7002))
	}
	if gcState(t, db, 7003) != ArtifactVerified {
		t.Fatalf("活跃应用保留窗口内构建被误删: %s", gcState(t, db, 7003))
	}
}

// TestPruneArtifactsSharedDigestMarksWithoutRemoteDelete verifies the shared
// digest rule: while another non-pruned build owns the same image origin, the
// older row is marked PRUNED WITHOUT calling the remote deleter. The newer
// owner stays inside the keep window (non-pruned) on purpose.
func TestPruneArtifactsSharedDigestMarksWithoutRemoteDelete(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	shared := gcDigest('a')
	gcBuild(t, db, 7001, 301, 8001, shared, Succeeded, ArtifactVerified, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8001, shared, Succeeded, ArtifactVerified, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Succeeded, ArtifactVerified, 2*time.Minute)
	deleter := &gcDeleter{}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 1 {
		t.Fatalf("pruned=%d", pruned)
	}
	if gcState(t, db, 7001) != ArtifactPruned {
		t.Fatalf("共享 digest 的旧行未被标记: %s", gcState(t, db, 7001))
	}
	if gcState(t, db, 7002) != ArtifactVerified || gcState(t, db, 7003) != ArtifactVerified {
		t.Fatalf("保留窗口内构建被误标: %s %s", gcState(t, db, 7002), gcState(t, db, 7003))
	}
	if len(deleter.calls) != 0 {
		t.Fatalf("共享 digest 仍被持有却发起了远程删除: %v", deleter.calls)
	}
}

// TestPruneArtifactsDeleterErrorsRetryAndSkipCleanly verifies that a
// transient deleter error leaves the row unchanged (retry next cycle) while
// ErrArtifactDeleteUnsupported skips cleanly without failing the batch.
func TestPruneArtifactsDeleterErrorsRetryAndSkipCleanly(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcBuild(t, db, 7001, 301, 8001, gcDigest('a'), Failed, ArtifactResidual, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8002, gcDigest('b'), Failed, ArtifactResidual, 1*time.Minute)
	deleter := &gcDeleter{results: map[string]error{
		gcDigest('a'): errors.New("网络暂时不可用"),
		gcDigest('b'): ErrArtifactDeleteUnsupported,
	}}
	pruned, err := s.PruneArtifacts(context.Background(), deleter, 1, 50)
	if pruned != 0 {
		t.Fatalf("pruned=%d", pruned)
	}
	if err == nil {
		t.Fatal("瞬时删除错误应记入汇总错误")
	}
	if gcState(t, db, 7001) != ArtifactResidual {
		t.Fatalf("瞬时错误后状态被改动: %s", gcState(t, db, 7001))
	}
	if gcState(t, db, 7002) != ArtifactResidual {
		t.Fatalf("不支持删除的仓库行被误标: %s", gcState(t, db, 7002))
	}

	// Retry next cycle: the unsupported registry keeps skipping permanently
	// while the transient failure now succeeds.
	deleter = &gcDeleter{results: map[string]error{gcDigest('b'): ErrArtifactDeleteUnsupported}}
	pruned, err = s.PruneArtifacts(context.Background(), deleter, 1, 50)
	if err != nil || pruned != 1 {
		t.Fatalf("重试 pruned=%d, err=%v", pruned, err)
	}
	if gcState(t, db, 7001) != ArtifactPruned || gcState(t, db, 7002) != ArtifactResidual {
		t.Fatalf("重试后状态: %s %s", gcState(t, db, 7001), gcState(t, db, 7002))
	}
}

// TestPruneArtifactsDefaultsAndExclusions verifies nil-deleter no-op, default
// parameters, and that VERIFYING/PRUNED rows are never candidates.
func TestPruneArtifactsDefaultsAndExclusions(t *testing.T) {
	s, db := gcSetup(t)
	gcApplication(t, db, 301, "ACTIVE")
	gcBuild(t, db, 7001, 301, 8001, gcDigest('a'), Succeeded, ArtifactVerifying, 0*time.Minute)
	gcBuild(t, db, 7002, 301, 8001, gcDigest('b'), Succeeded, ArtifactPruned, 1*time.Minute)
	gcBuild(t, db, 7003, 301, 8001, gcDigest('c'), Running, ArtifactVerified, 2*time.Minute)
	gcBuild(t, db, 7004, 301, 8001, gcDigest('d'), Succeeded, ArtifactVerified, 3*time.Minute)

	// nil deleter is a no-op.
	pruned, err := s.PruneArtifacts(context.Background(), nil, 1, 50)
	if err != nil || pruned != 0 {
		t.Fatalf("nil deleter=%d, %v", pruned, err)
	}
	// keepPerApp<=0 falls back to the default keep window (10): both
	// unreferenced VERIFIED builds stay; non-terminal and non-candidate rows
	// are untouched.
	deleter := &gcDeleter{}
	pruned, err = s.PruneArtifacts(context.Background(), deleter, 0, 0)
	if err != nil || pruned != 0 {
		t.Fatalf("默认参数=%d, %v", pruned, err)
	}
	if gcState(t, db, 7001) != ArtifactVerifying || gcState(t, db, 7002) != ArtifactPruned || gcState(t, db, 7003) != ArtifactVerified || gcState(t, db, 7004) != ArtifactVerified {
		t.Fatalf("排除规则失败: %s %s %s %s", gcState(t, db, 7001), gcState(t, db, 7002), gcState(t, db, 7003), gcState(t, db, 7004))
	}
	if len(deleter.calls) != 0 {
		t.Fatalf("排除行不应触发远程删除=%v", deleter.calls)
	}
}

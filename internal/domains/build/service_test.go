package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type environment struct {
	db                  *gorm.DB
	service             *Service
	inv                 *inventory.Service
	root, admin, viewer authorization.Principal
	cluster             inventory.ClusterView
	registry            inventory.RegistryView
	worker              WorkerIdentity
}

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, v := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "admin", PasswordHash: "hash"},
		&model.User{ID: "103", Username: "viewer", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间", Slug: "space"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "admin"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "one"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "two"},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"},
	} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{33}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(db, access, box)
	configs := runtimeconfig.NewService(db, access, box)
	e := environment{db: db, service: NewService(db, access, inv, configs), inv: inv, root: authorization.Principal{UserID: "101", AuthVersion: 1}, admin: authorization.Principal{UserID: "102", AuthVersion: 1}, viewer: authorization.Principal{UserID: "103", AuthVersion: 1}}
	ctx := context.Background()
	e.cluster, err = inv.CreateCluster(ctx, e.root, inventory.ClusterInput{Name: "集群", WorkerID: "worker-one", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	e.registry, err = inv.CreateRegistry(ctx, e.root, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "never-in-snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = inv.CreateEnvironment(ctx, e.root, inventory.CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		ClusterIDs:       []string{e.cluster.ID},
		DefaultClusterID: e.cluster.ID,
		BuildClusterID:   e.cluster.ID,
		RegistryID:       e.registry.ID,
		RepositoryPrefix: "apps",
		ResourceDefault:  inventory.Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:   inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024},
		IsDefault:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 只有测试显式写入 ready/verified 事实；不声称本机执行了 Linux BuildKit 或仓库验证。
	mustExec(t, db, "UPDATE clusters SET cluster_uid='cluster-uid', os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE WHERE id=?", e.cluster.ID)
	mustExec(t, db, "UPDATE registries SET verified_at=NOW(),verified_revision=revision WHERE id=?", e.registry.ID)
	mustExec(t, db, "INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (601,'a1',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", e.cluster.ID, e.cluster.WorkerID, strings.Repeat("1", 64))
	e.worker = WorkerIdentity{ClusterID: e.cluster.ID, WorkerID: e.cluster.WorkerID, CertificateSerial: "a1"}
	testkit.SeedDeployments(t, db)
	fixtureSource(t, e, "301", "401", time.Now().Add(time.Hour))
	fixtureSource(t, e, "302", "402", time.Now().Add(time.Hour))
	return e
}
func defaultEnvID(t *testing.T, e environment) string {
	t.Helper()
	env, err := e.inv.GetEnvironment(context.Background(), e.root, "prod")
	if err != nil {
		t.Fatalf("get default environment: %v", err)
	}
	return env.ID
}
func mustExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatal(err)
	}
}
func fixtureSource(t *testing.T, e environment, app, id string, expiry time.Time) {
	t.Helper()
	key := hash([]byte(id))[:32]
	digest := strings.Repeat("a", 64)
	// schema: uploads and snapshots share source_snapshots; a READY
	// row freezes its facts and carries the snapshot_ logical storage key.
	mustExec(t, e.db, `INSERT INTO source_snapshots(id,workspace_id,application_id,created_by,state,storage_key,sha256,compressed_bytes,expanded_bytes,file_bytes,entry_count,dockerfile,entries,completed_at,created_at,expires_at) VALUES (?,'201',?,'102','READY',?,?,1,1024,1,1,'Dockerfile','[{"Path":"Dockerfile","Size":1,"Directory":false}]',?,?,?)`, id, app, "snapshot_"+key+".tar.gz", digest, expiry.Add(-2*time.Hour), expiry.Add(-2*time.Hour), expiry)
}
func input(key string) CreateInput {
	return CreateInput{SourceSnapshotID: "401", ExpectedPolicyRevision: 1, IdempotencyKey: key}
}
func create(t *testing.T, e environment, key string) View {
	t.Helper()
	b, err := e.service.CreateBuild(context.Background(), e.admin, "201", "301", input(key))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func claim(t *testing.T, e environment) Dispatch {
	t.Helper()
	d, err := e.service.Claim(context.Background(), e.worker)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func get(t *testing.T, e environment, id string) View {
	t.Helper()
	b, err := e.service.Get(context.Background(), e.admin, "201", "301", id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func success(t *testing.T, e environment, d Dispatch) {
	t.Helper()
	if _, err := e.service.ApplyEvent(context.Background(), e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "SUCCEEDED", JobUID: "uid-" + d.BuildID, Digest: "sha256:" + strings.Repeat("b", 64)}); err != nil {
		t.Fatal(err)
	}
}

type verifier func(context.Context, VerificationRequest) (VerificationResult, error)

func (v verifier) Verify(ctx context.Context, r VerificationRequest) (VerificationResult, error) {
	return v(ctx, r)
}
func goodVerifier(_ context.Context, r VerificationRequest) (VerificationResult, error) {
	return VerificationResult{Repository: r.Repository, Digest: r.Digest, Platform: r.Platform}, nil
}

func TestIdempotencyConcurrentAndFingerprintConflict(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const n = 12
	var wg sync.WaitGroup
	ids := make(chan string, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("same"))
			ids <- v.ID
			errs <- err
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	id := ""
	for next := range ids {
		if id == "" {
			id = next
		}
		if id != next {
			t.Fatalf("产生多个build=%s/%s", id, next)
		}
	}
	changed := input("same")
	changed.AutoDeploy = true
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", changed); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("不同fingerprint=%v", err)
	}
	cross := input("same")
	cross.SourceSnapshotID = "402"
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "302", cross); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("actor key跨app=%v", err)
	}
	var count int64
	e.db.Model(&buildRecord{}).Count(&count)
	if count != 1 {
		t.Fatal(count)
	}
	var row buildRecord
	if err := e.db.First(&row, "id=?", id).Error; err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(row)
	if bytes.Contains(data, []byte("never-in-snapshot")) {
		t.Fatal("明文凭证泄漏")
	}
}
func TestClaimCapacityAcrossConcurrentScannersAndRestart(t *testing.T) {
	e := setup(t)
	// Distinct applications: per-app exclusivity allows at most one occupied
	// attempt per application, so only distinct apps can fill the two
	// effective node slots concurrently.
	const apps = 12
	for i := 0; i < apps; i++ {
		id := fmt.Sprintf("%d", 311+i)
		snapshot := fmt.Sprintf("%d", 411+i)
		addApplication(t, e, id, "scan"+id, snapshot)
		if _, err := e.service.CreateBuild(context.Background(), e.admin, "201", id, CreateInput{SourceSnapshotID: snapshot, ExpectedPolicyRevision: 1, IdempotencyKey: "scan-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 24)
	ds := make(chan Dispatch, 24)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := e.service.Claim(context.Background(), e.worker)
			if err == nil {
				ds <- d
			} else if !errors.Is(err, ErrNoCapacity) {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	close(ds)
	for err := range errs {
		t.Fatal(err)
	}
	count := 0
	seen := map[string]bool{}
	for d := range ds {
		count++
		if seen[d.ApplicationID] {
			t.Fatalf("同应用被并发占用=%s", d.ApplicationID)
		}
		seen[d.ApplicationID] = true
	}
	if count != 2 {
		t.Fatalf("并发占用=%d", count)
	}
	var occupancy int64
	e.db.Model(&attemptRecord{}).Where("stopped_at IS NULL").Count(&occupancy)
	if occupancy != 2 {
		t.Fatal(occupancy)
	}
	mustExec(t, e.db, "UPDATE build_attempts SET next_dispatch_at=NOW()-INTERVAL '1 minute'")
	access, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewService(e.db, access, e.inv, nil)
	items, err := restarted.PendingDispatch(context.Background(), e.worker, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("恢复=%#v %v", items, err)
	}
	for _, d := range items {
		var a attemptRecord
		if err := e.db.First(&a, "build_id=?", d.BuildID).Error; err != nil {
			t.Fatal(err)
		}
		if a.ID != d.AttemptID || a.JobName != d.JobName || a.DispatchCount != 2 {
			t.Fatalf("重投身份变化=%#v", a)
		}
	}
}
func addApplication(t *testing.T, e environment, id, name, snapshotID string) {
	t.Helper()
	if err := e.db.Create(&model.Application{ID: id, WorkspaceID: "201", Name: name}).Error; err != nil {
		t.Fatal(err)
	}
	fixtureSource(t, e, id, snapshotID, time.Now().Add(time.Hour))
}

func TestEventSequenceDedupeConflictIdentityAndLateTerminal(t *testing.T) {
	e := setup(t)
	b := create(t, e, "event")
	d := claim(t, e)
	ctx := context.Background()
	ev := Event{AttemptID: d.AttemptID, Seq: 1, Kind: "RUNNING", JobUID: "uid", Stage: "BUILDING"}
	ack, err := e.service.ApplyEvent(ctx, e.worker, ev)
	if err != nil || ack.State != Running {
		t.Fatalf("event=%#v %v", ack, err)
	}
	ack, err = e.service.ApplyEvent(ctx, e.worker, ev)
	if err != nil || !ack.Duplicate {
		t.Fatal(ack, err)
	}
	ev.Stage = "PUSHING"
	if _, err := e.service.ApplyEvent(ctx, e.worker, ev); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	ev.Seq = 3
	if _, err := e.service.ApplyEvent(ctx, e.worker, ev); !errors.Is(err, ErrSequence) {
		t.Fatal(err)
	}
	wrong := e.worker
	wrong.WorkerID = "other"
	if _, err := e.service.ApplyEvent(ctx, wrong, ev); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatal(err)
	}
	ev = Event{AttemptID: d.AttemptID, Seq: 2, Kind: "FAILED", JobUID: "wrong"}
	if _, err := e.service.ApplyEvent(ctx, e.worker, ev); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	ev.JobUID = "uid"
	if _, err := e.service.ApplyEvent(ctx, e.worker, ev); err != nil {
		t.Fatal(err)
	}
	ev = Event{AttemptID: d.AttemptID, Seq: 3, Kind: "RUNNING", JobUID: "uid"}
	if _, err := e.service.ApplyEvent(ctx, e.worker, ev); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Failed {
		t.Fatal(v)
	}
	mustExec(t, e.db, "UPDATE worker_certificates SET revoked_at=NOW() WHERE serial='a1'")
	if _, err := e.service.ApplyLog(ctx, e.worker, LogInput{AttemptID: d.AttemptID, Seq: 1, Content: []byte("x")}); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatal(err)
	}
}
func TestWorkerSuccessOnlyVerifiesAndBadPlatformFails(t *testing.T) {
	e := setup(t)
	b := create(t, e, "success")
	d := claim(t, e)
	success(t, e, d)
	if v := get(t, e, b.ID); v.State == Succeeded || v.Artifact == nil || v.Artifact.State != "VERIFYING" {
		t.Fatal(v)
	}
	wrong := verifier(func(_ context.Context, r VerificationRequest) (VerificationResult, error) {
		return VerificationResult{Repository: r.Repository, Digest: r.Digest, Platform: "linux/arm64"}, nil
	})
	if err := e.service.VerifyArtifact(context.Background(), b.ID, wrong); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Failed || v.Artifact.State != "INVALID" {
		t.Fatal(v)
	}
}
func TestCancelBeforeAndDuringVerificationCannotBecomeSuccess(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	b := create(t, e, "cancel-first")
	d := claim(t, e)
	if v, err := e.service.Cancel(ctx, e.admin, "201", "301", b.ID); err != nil || v.State != Canceling {
		t.Fatal(v, err)
	}
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(goodVerifier)); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Canceled || v.Artifact.State != "RESIDUAL" {
		t.Fatal(v)
	}
	b = create(t, e, "verify-race")
	d = claim(t, e)
	success(t, e, d)
	entered := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.service.VerifyArtifact(ctx, b.ID, verifier(func(ctx context.Context, r VerificationRequest) (VerificationResult, error) {
			close(entered)
			<-resume
			return goodVerifier(ctx, r)
		}))
	}()
	<-entered
	if v, err := e.service.Cancel(ctx, e.admin, "201", "301", b.ID); err != nil || v.State != Canceled {
		t.Fatal(v, err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Canceled || v.Artifact.State != "RESIDUAL" {
		t.Fatal(v)
	}
	b = create(t, e, "success-first")
	d = claim(t, e)
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(goodVerifier)); err != nil {
		t.Fatal(err)
	}
	if v, err := e.service.Cancel(ctx, e.admin, "201", "301", b.ID); err != nil || v.State != Succeeded {
		t.Fatal(v, err)
	}
}
func TestLostKeepsOccupancyAndLateStopNeverRewritesTerminal(t *testing.T) {
	e := setup(t)
	// AUTO 模式随心跳动态同步 auto_capacity：测试需要真实 1 槽上限时两个容量事实都要压到 1。
	mustExec(t, e.db, "UPDATE clusters SET capacity=1, auto_capacity=1")
	b := create(t, e, "lost")
	d := claim(t, e)
	create(t, e, "waiting")
	now := time.Now().UTC()
	mustExec(t, e.db, "UPDATE clusters SET last_seen=?", now.Add(-2*time.Minute))
	if err := e.service.Reconcile(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Reconciling {
		t.Fatal(v)
	}
	if err := e.service.Reconcile(context.Background(), now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Lost {
		t.Fatal(v)
	}
	var a attemptRecord
	e.db.First(&a, "id=?", d.AttemptID)
	if a.StoppedAt != nil {
		t.Fatal("LOST错误释放占用")
	}
	mustExec(t, e.db, "UPDATE clusters SET last_seen=NOW()")
	if _, err := e.service.Claim(context.Background(), e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE build_attempts SET next_dispatch_at=NOW() WHERE id=?", d.AttemptID)
	items, err := e.service.PendingDispatch(context.Background(), e.worker, 10)
	if err != nil || len(items) != 1 || items[0].Command != "CANCEL" {
		t.Fatal(items, err)
	}
	if _, err := e.service.ApplyEvent(context.Background(), e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "STOPPED"}); err != nil {
		t.Fatal(err)
	}
	e.db.First(&a, "id=?", d.AttemptID)
	if a.StoppedAt == nil {
		t.Fatal("确认停止后未释放")
	}
	if v := get(t, e, b.ID); v.State != Lost {
		t.Fatal(v)
	}
	claim(t, e)
}
func TestSourceScopeExpiryReadinessAndRevisionCAS(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	in := input("cross")
	in.SourceSnapshotID = "402"
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	fixtureSource(t, e, "301", "403", time.Now().Add(-time.Minute))
	in = input("expired")
	in.SourceSnapshotID = "403"
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, ErrSourceExpired) {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE registries SET verified_at=NULL,verified_revision=NULL")
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("unverified")); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE registries SET verified_at=NOW(),verified_revision=revision")
	mustExec(t, e.db, "UPDATE clusters SET build_ready=FALSE")
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("unready")); !errors.Is(err, inventory.ErrNotReady) {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE clusters SET build_ready=TRUE")
	if _, err := e.service.CreatePreview(ctx, e.admin, "201", "301", input("preview")); err != nil {
		t.Fatal(err)
	}
	b := create(t, e, "frozen")
	prodEnv, err := e.inv.GetEnvironment(ctx, e.root, "prod")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.inv.UpdateEnvironment(ctx, e.root, prodEnv.ID, inventory.UpdateEnvironmentInput{
		Name:             prodEnv.Name,
		ClusterIDs:       []string{e.cluster.ID},
		DefaultClusterID: e.cluster.ID,
		BuildClusterID:   e.cluster.ID,
		RegistryID:       e.registry.ID,
		RepositoryPrefix: "changed",
		ResourceDefault:  inventory.Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:   inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024},
		ExpectedRevision: prodEnv.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("stale")); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.PolicyRevision != 1 || v.Repository != "registry.example.com/tenant/apps/301" {
		t.Fatal(v)
	}
	claim(t, e)
	revision, err := e.service.SaveConfig(ctx, e.admin, "201", "301", 0, Config{Dockerfile: "Dockerfile", Context: ".", Target: "test"})
	if err != nil || revision != 1 {
		t.Fatal(revision, err)
	}
	in = input("stale-config")
	in.ExpectedPolicyRevision = 2
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
}
func TestRuntimeBindingAndOnlyBuildDoesNotRequireConfirmation(t *testing.T) {
	e := setup(t)
	create(t, e, "only-build")
	ctx := context.Background()
	in := input("deploy")
	in.AutoDeploy = true
	in.RuntimeConfigRevision = 1
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); err == nil {
		t.Fatal("缺失运行配置接受")
	}
	envID := defaultEnvID(t, e)
	mustExec(t, e.db, "INSERT INTO runtime_config_revisions (id, workspace_id, application_id, environment_id, revision, confirmed, spec, created_by, deployment_id) VALUES ('601', '201', '301', ?, 1, FALSE, '{}', '102', 1)", envID)
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE runtime_config_revisions SET confirmed=TRUE WHERE id='601'")
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, e.db, "INSERT INTO runtime_config_revisions (id, workspace_id, application_id, environment_id, revision, confirmed, spec, created_by, deployment_id) VALUES ('602', '201', '301', ?, 2, TRUE, '{}', '102', 1)", envID)
	if v := get(t, e, b.ID); v.RuntimeConfigRevision == nil || *v.RuntimeConfigRevision != 1 {
		t.Fatal(v)
	}
	in.IdempotencyKey = "stale-runtime"
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	in.RuntimeConfigRevision = 2
	if _, err := e.service.CreateBuild(ctx, e.viewer, "201", "301", in); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
}
func TestLogsProtocolLimitsPaginationAndStateIndependence(t *testing.T) {
	e := setup(t)
	b := create(t, e, "logs")
	d := claim(t, e)
	ctx := context.Background()
	in := LogInput{AttemptID: d.AttemptID, Seq: 1, Content: []byte("hello")}
	if _, err := e.service.ApplyLog(ctx, e.worker, in); err != nil {
		t.Fatal(err)
	}
	// Chunks are stored in VictoriaLogs keyed by (attempt, seq): redelivery of
	// the same chunk and last-writer-wins conflicting content both succeed
	// without touching the build/attempt rows.
	if _, err := e.service.ApplyLog(ctx, e.worker, in); err != nil {
		t.Fatal(err)
	}
	changed := in
	changed.Content = []byte("changed")
	if _, err := e.service.ApplyLog(ctx, e.worker, changed); err != nil {
		t.Fatal(err)
	}
	in.Seq = 2
	in.Content = make([]byte, MaxLogChunk+1)
	if _, err := e.service.ApplyLog(ctx, e.worker, in); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal(err)
	}
	in.Seq = 2
	in.Content = []byte("world")
	if _, err := e.service.ApplyLog(ctx, e.worker, in); err != nil {
		t.Fatal(err)
	}
	in.Seq = 3
	in.Content = []byte("gap")
	if _, err := e.service.ApplyLog(ctx, e.worker, in); err != nil {
		t.Fatal(err)
	}
	// No log sequence column remains in the baseline: skipping ahead without
	// filling intermediate seqs is accepted by the log store.
	in.Seq = 100
	in.Content = []byte("skip")
	if _, err := e.service.ApplyLog(ctx, e.worker, in); err != nil {
		t.Fatal(err)
	}
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(goodVerifier)); err != nil {
		t.Fatal(err)
	}
	// A terminal build can no longer produce chunks, so the final page reads
	// back complete; chunks arrive in seq order so the facade's (timestamp,
	// seq) sort matches the protocol order.
	logs, err := e.service.ReadLogs(ctx, e.viewer, "201", "301", b.ID, 0, 2)
	if err != nil || len(logs.Items) != 2 || logs.Complete || logs.Items[0].Content != "changed" || logs.Items[1].Content != "world" {
		t.Fatal(logs, err)
	}
	logs, err = e.service.ReadLogs(ctx, e.viewer, "201", "301", b.ID, logs.NextSeq, 3)
	if err != nil || !logs.Complete || len(logs.Items) != 2 || logs.Items[0].Content != "gap" || logs.Items[1].Content != "skip" {
		t.Fatal(logs, err)
	}
	if logs.Truncated {
		t.Fatal("truncation state is not tracked in the baseline")
	}
}
func TestPATRefreshReadScopesCancelQueuedAndStopActor(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	b := create(t, e, "queued")
	token := model.AccessToken{ID: "501", UserID: "102", Name: "token", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, Scopes: authscope.DefaultReadOnlyScopes(), ExpiresAt: time.Now().Add(time.Hour)}
	if err := e.db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	p := authorization.Principal{UserID: "102", AuthVersion: 1, TokenID: "501"}
	if _, err := e.service.Get(ctx, p, "201", "301", b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.ReadLogs(ctx, p, "201", "301", b.ID, 0, 10); err != nil {
		t.Fatal(err)
	}
	mustExec(t, e.db, "UPDATE access_tokens SET revoked_at=NOW() WHERE id='501'")
	if _, err := e.service.Get(ctx, p, "201", "301", b.ID); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatal(err)
	}
	if v, err := e.service.Cancel(ctx, e.admin, "201", "301", b.ID); err != nil || v.State != Canceled {
		t.Fatal(v, err)
	}
	b = create(t, e, "running")
	claim(t, e)
	queued := create(t, e, "will-stop")
	if err := e.service.StopActor(ctx, "102"); err != nil {
		t.Fatal(err)
	}
	if v := get(t, e, b.ID); v.State != Canceling {
		t.Fatal(v)
	}
	if v := get(t, e, queued.ID); v.State != Canceled {
		t.Fatal(v)
	}
}

// TestAutoDeployCandidatesStopAfterHandledMarking 验证自动发布候选在标记
// 已处理后不再被反复返回：没有该机制时，64 条扫描上限会被已发布完成的候选
// 永久占据，新候选永远排不进来（发布饥饿）。
func TestAutoDeployCandidatesStopAfterHandledMarking(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	envID := defaultEnvID(t, e)
	mustExec(t, e.db, "INSERT INTO runtime_config_revisions (id, workspace_id, application_id, environment_id, revision, confirmed, spec, created_by, deployment_id) VALUES ('601', '201', '301', ?, 1, TRUE, '{}', '102', 1)", envID)
	in := input("autodeploy")
	in.AutoDeploy = true
	in.RuntimeConfigRevision = 1
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	d := claim(t, e)
	success(t, e, d)
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(goodVerifier)); err != nil {
		t.Fatal(err)
	}
	// Verified successful builds with a target revision are eligible.
	candidates, err := e.service.AutoDeployCandidates(ctx, 10)
	if err != nil || len(candidates) != 1 || candidates[0].BuildID != b.ID {
		t.Fatalf("自动发布候选=%#v,%v", candidates, err)
	}
	// Processing removes the candidate but preserves the requested revision.
	if err := e.service.MarkAutoDeployHandled(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	candidates, err = e.service.AutoDeployCandidates(ctx, 10)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("标记后仍返回候选=%#v,%v", candidates, err)
	}
	var row buildRecord
	if err := e.db.First(&row, "id=?", b.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !row.AutoDeployHandled || row.RuntimeConfigRevision == nil {
		t.Fatalf("handled/hasRevision 标记=%v/%v", row.AutoDeployHandled, row.RuntimeConfigRevision != nil)
	}
	// 未知构建标记返回 ErrNotFound。
	if err := e.service.MarkAutoDeployHandled(ctx, "999999"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未知构建=%v", err)
	}
}

// TestVerifyPendingContinuesAfterFailure 验证核验批次不被单个失败产物阻塞：
// 仓库错误只汇总返回并保留该记录 VERIFYING 下轮重试，其余产物照常完成核验。
func TestVerifyPendingContinuesAfterFailure(t *testing.T) {
	e := setup(t)
	create(t, e, "first")
	first := claim(t, e)
	success(t, e, first)
	if _, err := e.service.CreateBuild(context.Background(), e.admin, "201", "302", CreateInput{SourceSnapshotID: "402", ExpectedPolicyRevision: 1, IdempotencyKey: "second"}); err != nil {
		t.Fatal(err)
	}
	second := claim(t, e)
	success(t, e, second)
	broken := verifier(func(_ context.Context, r VerificationRequest) (VerificationResult, error) {
		if r.BuildID == first.BuildID {
			return VerificationResult{}, errors.New("registry unavailable")
		}
		return goodVerifier(nil, r)
	})
	assertArtifactState := func(t *testing.T, buildID, state string) {
		t.Helper()
		var value struct{ State string }
		if err := e.db.Table("builds").Select("artifact_state AS state").Where("id = ?", buildID).Take(&value).Error; err != nil {
			t.Fatal(err)
		}
		if value.State != state {
			t.Fatalf("产物状态不符 build=%s: %s != %s", buildID, value.State, state)
		}
	}
	// 失败只汇总返回，不结束整轮：其余产物照常核验完成。
	if err := e.service.VerifyPending(context.Background(), broken, 10); err == nil {
		t.Fatal("仓库错误应汇总返回")
	}
	assertArtifactState(t, second.BuildID, "VERIFIED")
	assertArtifactState(t, first.BuildID, "VERIFYING")
	// 失败记录保留 VERIFYING 下轮重试，条件恢复后可正常核验。
	if err := e.service.VerifyPending(context.Background(), verifier(goodVerifier), 10); err != nil {
		t.Fatal(err)
	}
	assertArtifactState(t, first.BuildID, "VERIFIED")
}

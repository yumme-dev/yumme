package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

func TestSecretReferencesResolveOwnershipAndRejectInactive(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	secrets := buildsecret.NewService(e.db, e.service.access, box)
	e.service.SetSecretResolver(secrets)
	ref, err := secrets.Create(ctx, e.admin, "201", "301", buildsecret.CreateInput{Name: "npm_token", Value: "secret-plain-never-snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := secrets.Create(ctx, e.admin, "201", "302", buildsecret.CreateInput{Name: "private_token", Value: "other-app-secret"})
	if err != nil {
		t.Fatal(err)
	}
	in := input("secret-build")
	in.Overrides.SecretRefs = []SecretRef{{SecretID: ref.ID}}
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	// The frozen config snapshot carries {SecretID, Name} only: the single
	// application_build_secrets row has no versions and no reference table.
	if len(b.Config.SecretRefs) != 1 || b.Config.SecretRefs[0].Name != "npm_token" || b.Config.SecretRefs[0].SecretID != ref.ID {
		t.Fatal(b.Config)
	}
	var refs int64
	if err := e.db.Table("build_secret_references").Where("build_id=?", b.ID).Count(&refs).Error; refs != 0 {
		t.Fatalf("build_secret_references 表不得再被写入: %d %v", refs, err)
	}
	if _, err := secrets.Replace(ctx, e.admin, "201", "301", ref.ID, buildsecret.ReplaceInput{Value: "second-value"}); err != nil {
		t.Fatal(err)
	}
	// 已受理构建的冻结快照不受替换影响：引用事实只记录身份与名称。
	if old := get(t, e, b.ID); old.Config.SecretRefs[0].Name != "npm_token" {
		t.Fatal(old.Config)
	}
	in.IdempotencyKey = "cross-secret"
	in.Overrides.SecretRefs = []SecretRef{{SecretID: foreign.ID}}
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	if err := secrets.Deactivate(ctx, e.admin, "201", "301", ref.ID); err != nil {
		t.Fatal(err)
	}
	in.IdempotencyKey = "inactive-secret"
	in.Overrides.SecretRefs = []SecretRef{{SecretID: ref.ID}}
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	materials, err := secrets.Materialize(e.db, "201", "301", []buildsecret.Ref{{SecretID: ref.ID, Name: "npm_token"}})
	if err != nil {
		t.Fatal(err)
	}
	if materials[ref.ID] != "second-value" {
		t.Fatalf("材料化应读取当前值: %v", materials)
	}
	rows := []buildRecord{}
	if err := e.db.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(rows)
	if bytes.Contains(data, []byte("secret-plain")) || bytes.Contains(data, []byte("second-value")) {
		t.Fatal("build快照含秘密")
	}
}

func TestConfigVersionResponseAndPaginationRemainScoped(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	initial, err := e.service.GetConfig(ctx, e.admin, "201", "301")
	if err != nil || initial.Revision != 0 || initial.Config.Dockerfile != "" || initial.Config.Context != "." {
		t.Fatal(initial, err)
	}
	first, err := e.service.SaveConfig(ctx, e.admin, "201", "301", 0, Config{Target: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.service.SaveConfig(ctx, e.admin, "201", "301", first, Config{Target: "second"})
	if err != nil {
		t.Fatal(err)
	}
	immutable, err := e.service.GetConfigRevision(ctx, e.admin, "201", "301", first)
	if err != nil || immutable.Revision != first || immutable.Config.Target != "first" {
		t.Fatal(immutable, err)
	}
	latest, err := e.service.GetConfig(ctx, e.admin, "201", "301")
	if err != nil || latest.Revision != second || latest.Config.Target != "second" {
		t.Fatal(latest, err)
	}
	if _, err := e.service.SaveConfig(ctx, e.admin, "201", "301", first, Config{}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		in := input(strings.Repeat("p", i+1))
		in.ConfigRevision = second
		if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); err != nil {
			t.Fatal(err)
		}
	}
	page, err := e.service.List(ctx, e.viewer, "201", "301", 2, "")
	if err != nil || len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	tail, err := e.service.List(ctx, e.viewer, "201", "301", 2, page.NextCursor)
	if err != nil || len(tail.Items) != 1 || tail.Items[0].ID == page.Items[0].ID || tail.NextCursor != "" {
		t.Fatal(tail, err)
	}
	if _, err := e.service.List(ctx, e.admin, "201", "302", 2, page.NextCursor); err == nil {
		t.Fatal("游标跨app使用")
	}
}

func TestTimeoutRequiresStopAndDisabledActorNeverStarts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	queued := create(t, e, "timeout-queue")
	now := time.Now().UTC()
	mustExec(t, e.db, "UPDATE builds SET created_at=?,deadline_at=? WHERE id=?", now.Add(-2*time.Hour), now.Add(-time.Hour), queued.ID)
	if err := e.service.Reconcile(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := get(t, e, queued.ID); got.State != TimedOut {
		t.Fatal(got)
	}
	running := create(t, e, "timeout-running")
	d := claim(t, e)
	mustExec(t, e.db, "UPDATE builds SET created_at=?,deadline_at=? WHERE id=?", now.Add(-2*time.Hour), now.Add(-time.Minute), running.ID)
	if err := e.service.Reconcile(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := get(t, e, running.ID); got.State != Canceling || got.DesiredState != "CANCEL" {
		t.Fatal(got)
	}
	var a attemptRecord
	e.db.First(&a, "id=?", d.AttemptID)
	if a.StoppedAt != nil {
		t.Fatal("超时无停止证明即释放")
	}
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "STOPPED"}); err != nil {
		t.Fatal(err)
	}
	if got := get(t, e, running.ID); got.State != TimedOut {
		t.Fatal(got)
	}
	pending := create(t, e, "actor-disabled")
	mustExec(t, e.db, "UPDATE users SET status='DISABLED',auth_version=auth_version+1 WHERE id='102'")
	if _, err := e.service.Claim(ctx, e.worker); !errors.Is(err, ErrNoCapacity) {
		t.Fatal(err)
	}
	// 原用户已失效，用全局管理员观察系统取消结果。
	got, err := e.service.Get(ctx, e.root, "201", "301", pending.ID)
	if err != nil || got.State != Canceled {
		t.Fatal(got, err)
	}
	if _, err := e.service.Get(ctx, e.admin, "201", "301", pending.ID); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatal(err)
	}
}

func TestGetAttemptRecoversUIDAndRequestCancellationDoesNotCancelBuild(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	b, err := e.service.CreateBuild(ctx, e.admin, "201", "301", input("ctx"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	d := claim(t, e)
	event := Event{AttemptID: d.AttemptID, Seq: 1, Kind: "ACCEPTED", JobUID: "persisted-job-uid"}
	if _, err := e.service.ApplyEvent(context.Background(), e.worker, event); err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewService(e.db, access, e.inv, nil)
	recovered, err := restarted.GetAttempt(context.Background(), e.worker, d.AttemptID)
	if err != nil || recovered.AttemptID != d.AttemptID || recovered.JobName != d.JobName || recovered.JobUID != "persisted-job-uid" || recovered.Command != "RECONCILE" {
		t.Fatal(recovered, err)
	}
	got := get(t, e, b.ID)
	if got.DesiredState != "RUN" || got.State != Starting {
		t.Fatal(got)
	}
	mustExec(t, e.db, "UPDATE worker_certificates SET revoked_at=NOW() WHERE serial='a1'")
	if _, err := restarted.GetAttempt(context.Background(), e.worker, d.AttemptID); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatal(err)
	}
}

func TestConcurrentEventAndLogReplaysAreIdempotent(t *testing.T) {
	e := setup(t)
	create(t, e, "parallel-events")
	d := claim(t, e)
	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n*2)
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := e.service.ApplyEvent(context.Background(), e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "RUNNING", JobUID: "uid", Stage: "BUILDING"})
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := e.service.ApplyLog(context.Background(), e.worker, LogInput{AttemptID: d.AttemptID, Seq: 1, Content: []byte("same-log")})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Events and log chunks live in the VictoriaLogs facade; the memory
	// fallback deduplicates by (attempt, seq).
	events, err := e.service.logs.QueryEvents(context.Background(), victoria.EventQuery{WorkspaceID: "201", ApplicationID: "301", RefID: d.AttemptID})
	if err != nil {
		t.Fatal(err)
	}
	logs, err := e.service.logs.QueryBuildLogs(context.Background(), victoria.BuildLogQuery{WorkspaceID: "201", ApplicationID: "301", BuildID: d.BuildID})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || len(logs) != 1 {
		t.Fatalf("events=%d logs=%d", len(events), len(logs))
	}
}

func TestRetryCreatesNewIdentityAndRejectsCrossAppSource(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	b := create(t, e, "original")
	if _, err := e.service.Cancel(ctx, e.admin, "201", "301", b.ID); err != nil {
		t.Fatal(err)
	}
	next, err := e.service.Retry(ctx, e.admin, "201", "301", b.ID, input("retry"))
	if err != nil || next.ID == b.ID || next.RetryOf == nil || *next.RetryOf != b.ID {
		t.Fatal(next, err)
	}
	d := claim(t, e)
	if d.BuildID != next.ID || d.Tag != next.ID {
		t.Fatal(d)
	}
	wrongSource := input("cross-source")
	wrongSource.SourceSnapshotID = "402"
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", wrongSource); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("应用层应拒绝跨应用关联源码：%v", err)
	}
	var audits []model.AuditEvent
	if err := e.db.Where("object_id = ?", b.ID).Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) < 2 {
		t.Fatal("受理和取消缺审计")
	}
}

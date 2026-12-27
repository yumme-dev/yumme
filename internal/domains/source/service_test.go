package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

const (
	sourceAdminID      = "101"
	sourceDeveloperID  = "102"
	sourceViewerID     = "103"
	sourceSpaceID      = "201"
	sourceOtherSpaceID = "202"
	sourceAppID        = "301"
	sourceSecondAppID  = "302"
	sourceOtherAppID   = "303"
)

type environment struct {
	db        *gorm.DB
	service   *Service
	access    *authorization.Access
	objects   *testkit.MemoryObjectStore
	developer authorization.Principal
	viewer    authorization.Principal
	admin     authorization.Principal
	data      []byte
	input     CreateInput
}

func setup(t *testing.T) *environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: sourceAdminID, Username: "admin", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: sourceDeveloperID, Username: "developer", PasswordHash: "hash"},
		&model.User{ID: sourceViewerID, Username: "viewer", PasswordHash: "hash"},
		&model.Workspace{ID: sourceSpaceID, Name: "空间", Slug: "space"},
		&model.Workspace{ID: sourceOtherSpaceID, Name: "其他", Slug: "other"},
		&model.WorkspaceMember{WorkspaceID: sourceSpaceID, UserID: sourceDeveloperID, Role: "member"},
		&model.WorkspaceMember{WorkspaceID: sourceSpaceID, UserID: sourceViewerID, Role: "member"},
		&model.Application{ID: sourceAppID, WorkspaceID: sourceSpaceID, Name: "app"},
		&model.Application{ID: sourceSecondAppID, WorkspaceID: sourceSpaceID, Name: "app-two"},
		&model.Application{ID: sourceOtherAppID, WorkspaceID: sourceOtherSpaceID, Name: "other-app"},
		&model.ApplicationMember{ApplicationID: sourceAppID, WorkspaceID: sourceSpaceID, UserID: sourceDeveloperID, Role: "developer"},
		&model.ApplicationMember{ApplicationID: sourceAppID, WorkspaceID: sourceSpaceID, UserID: sourceViewerID, Role: "viewer"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	objects := testkit.NewMemoryObjectStore()
	service, err := NewService(db, access, Config{Store: objects})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Dockerfile"), []byte("FROM scratch\nCOPY hello /hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "hello"), []byte("hello"), 0755); err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	result, err := sourcearchive.Archive(context.Background(), &buffer, sourcearchive.Options{Root: directory, AllowRoots: []string{directory}})
	if err != nil {
		t.Fatal(err)
	}
	return &environment{db: db, service: service, access: access, objects: objects, developer: authorization.Principal{UserID: sourceDeveloperID, AuthVersion: 1}, viewer: authorization.Principal{UserID: sourceViewerID, AuthVersion: 1}, admin: authorization.Principal{UserID: sourceAdminID, AuthVersion: 1}, data: buffer.Bytes(), input: CreateInput{Size: result.CompressedBytes, SHA256: result.SHA256}}
}

func (e *environment) create(t *testing.T) Upload {
	t.Helper()
	value, err := e.service.CreateUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, e.input)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func (e *environment) received(t *testing.T) Upload {
	t.Helper()
	value := e.create(t)
	value, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, value.ID, bytes.NewReader(e.data))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func (e *environment) ready(t *testing.T) Snapshot {
	t.Helper()
	upload := e.received(t)
	value, err := e.service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestUploadAndCompleteRejectMalformedIDs(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const malformed = "upl_old"
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, malformed, bytes.NewReader(e.data)); !errors.Is(err, authorization.ErrNotFound) {
		t.Errorf("上传应将无效 ID 视为找不到: %v", err)
	}
	if _, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, malformed); !errors.Is(err, authorization.ErrNotFound) {
		t.Errorf("完成上传应将无效 ID 视为找不到: %v", err)
	}
}

func TestUploadCompleteImmutableSnapshotAndAudit(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	upload := e.create(t)
	if upload.State != StatePending || upload.ID == "" || !upload.ExpiresAt.After(time.Now()) {
		t.Fatalf("创建事实错误: %+v", upload)
	}
	if _, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID); !errors.Is(err, ErrNotReady) {
		t.Fatalf("未上传就完成: %v", err)
	}
	if _, err := e.service.GetSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, "999999"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未READY已可读取: %v", err)
	}
	received, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data))
	if err != nil || received.State != StateUploaded {
		t.Fatalf("接收状态: %+v %v", received, err)
	}
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("允许覆盖已接收内容: %v", err)
	}
	completed, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != StateReady || completed.SHA256 != e.input.SHA256 || completed.CompressedBytes != int64(len(e.data)) || completed.EntryCount != 2 {
		t.Fatalf("快照事实: %+v", completed)
	}
	var row snapshotRecord
	if err := e.db.First(&row, "id = ?", completed.ID).Error; err != nil {
		t.Fatal(err)
	}
	if duration := row.ExpiresAt.Sub(*row.CompletedAt); duration != SnapshotRetention {
		t.Fatalf("保留期应从完成时刻起算: %v", duration)
	}
	if row.StorageKey == "" || !storageKeyPattern.MatchString(row.StorageKey) || row.StorageKey[:8] != "snapshot" {
		t.Fatalf("READY 行应使用 snapshot_ 逻辑键: %s", row.StorageKey)
	}
	repeated, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID)
	if err != nil || repeated.ID != completed.ID {
		t.Fatalf("完成不幂等: %+v %v", repeated, err)
	}
	reader, actual, err := e.service.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, completed.ID)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(content, e.data) || actual.ID != completed.ID {
		t.Fatalf("实际内容: %v", err)
	}
	encoded, err := json.Marshal(actual)
	if err != nil || bytes.Contains(encoded, []byte(objectPrefix)) || bytes.Contains(encoded, []byte("upload_")) || bytes.Contains(encoded, []byte("StorageKey")) {
		t.Fatalf("泄漏对象存储键: %s %v", encoded, err)
	}
	var count int64
	if err := e.db.Model(&snapshotRecord{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("快照重复: %d %v", count, err)
	}
	if err := e.db.Model(&model.AuditEvent{}).Where("action = ?", "source.snapshot.complete").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("完成审计重复: %d %v", count, err)
	}
	// 只剩快照这一个对象：收包临时对象已清理，且快照不在临时前缀下。
	keys := e.objects.Keys()
	if len(keys) != 1 || !strings.HasPrefix(keys[0], objectPrefix+"upload_") || strings.HasPrefix(keys[0], partPrefix) {
		t.Fatalf("暂存未清理: %v", keys)
	}
}

type interruptedReader struct {
	content []byte
	done    bool
}

func (r *interruptedReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.ErrUnexpectedEOF
	}
	r.done = true
	return copy(p, r.content[:len(r.content)/2]), nil
}

func TestHashSizeMismatchAndInterruptedUploadCanRetry(t *testing.T) {
	for _, name := range []string{"摘要", "超量", "短读", "中断"} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			upload := e.create(t)
			var reader io.Reader
			expected := ErrContent
			switch name {
			case "摘要":
				altered := bytes.Clone(e.data)
				altered[0] ^= 1
				reader = bytes.NewReader(altered)
			case "超量":
				reader = bytes.NewReader(append(bytes.Clone(e.data), 'x'))
			case "短读":
				reader = bytes.NewReader(e.data[:len(e.data)-1])
			case "中断":
				reader = &interruptedReader{content: e.data}
				expected = io.ErrUnexpectedEOF
			}
			if _, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, reader); !errors.Is(err, expected) {
				t.Fatalf("错误: %v", err)
			}
			var stored snapshotRecord
			if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StatePending {
				t.Fatalf("失败污染状态: %+v %v", stored, err)
			}
			if keys := e.objects.Keys(); len(keys) != 0 {
				t.Fatalf("失败临时内容残留: %v", keys)
			}
			if _, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
				t.Fatalf("重传失败: %v", err)
			}
		})
	}
}

func TestCrossApplicationViewerAndTokenIsolation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ready := e.ready(t)
	for _, call := range []func() error{
		func() error {
			_, err := e.service.CreateUpload(ctx, e.viewer, sourceSpaceID, sourceAppID, e.input)
			return err
		},
		func() error {
			_, err := e.service.GetSnapshot(ctx, e.viewer, sourceSpaceID, sourceAppID, ready.ID)
			return err
		},
		func() error {
			_, _, err := e.service.OpenSnapshot(ctx, e.viewer, sourceSpaceID, sourceAppID, ready.ID)
			return err
		},
		func() error {
			_, err := e.service.GetSnapshot(ctx, e.admin, sourceSpaceID, sourceSecondAppID, ready.ID)
			return err
		},
		func() error {
			_, err := e.service.GetSnapshot(ctx, e.admin, sourceOtherSpaceID, sourceOtherAppID, ready.ID)
			return err
		},
	} {
		if err := call(); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("越权未拒绝: %v", err)
		}
	}
	token := model.AccessToken{Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, Name: "开发者令牌", UserID: e.developer.UserID, TokenHash: strings.Repeat("a", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := e.db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: e.developer.UserID, AuthVersion: 1, TokenID: token.ID}
	if _, err := e.service.GetSnapshot(ctx, principal, sourceSpaceID, sourceAppID, ready.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.CreateUpload(ctx, principal, sourceSpaceID, sourceAppID, e.input); err != nil {
		t.Fatalf("开发者 PAT 应可上传源码: %v", err)
	}
	if err := e.db.Model(&model.AccessToken{}).Where("id = ?", token.ID).Update("revoked_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.GetSnapshot(ctx, principal, sourceSpaceID, sourceAppID, ready.ID); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("撤销PAT仍可读: %v", err)
	}
}

func TestInvalidArchiveNeverBecomesReady(t *testing.T) {
	e := setup(t)
	data := []byte("not gzip but matches upload digest")
	digest := sha256.Sum256(data)
	input := CreateInput{Size: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	upload, err := e.service.CreateUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID); !errors.Is(err, sourcearchive.ErrInvalidArchive) {
		t.Fatalf("无效包已完成: %v", err)
	}
	var count int64
	if err := e.db.Model(&snapshotRecord{}).Where("state = ?", StateReady).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("产生错误快照: %d %v", count, err)
	}
}

func TestConcurrentUploadAndComplete(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	otherAccess, err := authorization.NewAccess(e.db)
	if err != nil {
		t.Fatal(err)
	}
	// 第二个服务实例共用同一个对象存储，模拟两个控制面副本。
	other, err := NewService(e.db, otherAccess, Config{Store: e.objects})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, service := range []*Service{e.service, other} {
		workers.Add(1)
		go func(service *Service) {
			defer workers.Done()
			<-start
			_, err := service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data))
			results <- err
		}(service)
	}
	close(start)
	workers.Wait()
	close(results)
	var successes, conflicts int
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, authorization.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("并发上传: %d %d", successes, conflicts)
	}
	ids := make(chan string, 2)
	results = make(chan error, 2)
	start = make(chan struct{})
	for _, service := range []*Service{e.service, other} {
		workers.Add(1)
		go func(service *Service) {
			defer workers.Done()
			<-start
			value, err := service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID)
			ids <- value.ID
			results <- err
		}(service)
	}
	close(start)
	workers.Wait()
	close(ids)
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	first := <-ids
	if second := <-ids; first == "" || first != second {
		t.Fatalf("完成不是同一快照: %s %s", first, second)
	}
}

type gatedReader struct {
	reader  io.Reader
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *gatedReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.entered); <-r.release })
	return r.reader.Read(p)
}

func TestRevocationNotBlockedByTransferAndPreventsCommit(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	reader := &gatedReader{reader: bytes.NewReader(e.data), entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, reader)
		result <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("上传未开始")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := e.access.Do(ctx, e.admin, true, func(tx *gorm.DB, principal authorization.Principal) error {
		return tx.Model(&model.User{}).Where("id = ?", e.developer.UserID).Update("auth_version", 2).Error
	})
	close(reader.release)
	if err != nil {
		t.Fatalf("撤权被长上传阻塞: %v", err)
	}
	if err := <-result; !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("撤权仍提交上传: %v", err)
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StatePending {
		t.Fatalf("撤权污染状态: %+v %v", stored, err)
	}
	// 快照不可用：撤权后归档入口先被身份复核拒绝，且不产生任何快照
	//（未撤权时也会因会话仍 PENDING 被 ErrNotReady 拒绝）。
	if _, err := e.service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("撤权后会话仍可归档: %v", err)
	}
	var snapshots int64
	if err := e.db.Model(&snapshotRecord{}).Where("state = ?", StateReady).Count(&snapshots).Error; err != nil || snapshots != 0 {
		t.Fatalf("撤权后产生快照: %d %v", snapshots, err)
	}
}

// TestSlowUploadDoesNotHoldDatabaseConnection 验证收包移出事务的核心收益：
// 慢上传期间连接池唯一连接保持空闲，其他空间的查询照常执行（池=1 使任何
// 占用都必然阻塞本用例）。
func TestSlowUploadDoesNotHoldDatabaseConnection(t *testing.T) {
	e := setup(t)
	pool, err := e.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.SetMaxOpenConns(0) })
	upload := e.create(t)
	reader := &gatedReader{reader: bytes.NewReader(e.data), entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, reader)
		result <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("上传未开始")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queryDone := make(chan error, 1)
	go func() {
		var count int64
		queryDone <- e.db.WithContext(ctx).Model(&model.Workspace{}).Count(&count).Error
	}()
	select {
	case err := <-queryDone:
		if err != nil {
			t.Fatalf("慢上传阻塞其他查询: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("其他查询在慢上传期间无法获得连接")
	}
	close(reader.release)
	if err := <-result; err != nil {
		t.Fatalf("恢复后上传失败: %v", err)
	}
	if stored := e.received(t); stored.State != StateUploaded {
		t.Fatalf("池收窄后新上传失败: %+v", stored)
	}
}

// TestCleanupSweepsOrphanPartObjects 验证收包临时对象的兜底回收：只删超过
// 寿命上限的 part 对象，活跃收包对象、名字不符的对象与已提交的快照对象不受影响。
func TestCleanupSweepsOrphanPartObjects(t *testing.T) {
	e := setup(t)
	ready := e.ready(t)
	stale := partPrefix + "part_" + strings.Repeat("a", 32)
	fresh := partPrefix + "part_" + strings.Repeat("b", 32)
	// 名字不符合收包对象模式的对象即使很旧也不能删：兜底回收只认自己生成的名字。
	foreign := partPrefix + "not-a-part-object"
	now := time.Now()
	e.objects.PutRaw(stale, []byte("half"), now.Add(-2*time.Hour))
	e.objects.PutRaw(fresh, []byte("half"), now)
	e.objects.PutRaw(foreign, []byte("keep"), now.Add(-2*time.Hour))
	if _, err := e.service.Cleanup(context.Background(), time.Now().UTC(), 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.objects.Data(stale); ok {
		t.Fatal("过期半包未回收")
	}
	if _, ok := e.objects.Data(fresh); !ok {
		t.Fatal("误删活跃收包对象")
	}
	if _, ok := e.objects.Data(foreign); !ok {
		t.Fatal("误删名字不符的对象")
	}
	var snapshot snapshotRecord
	if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, ok := e.objects.Data(objectKey(snapshot.StorageKey)); !ok {
		t.Fatal("快照对象被误删")
	}
}

// 回收上限按个数计：limit 到达后本轮停止，剩余留给下一轮。
func TestCleanupSweepRespectsLimit(t *testing.T) {
	e := setup(t)
	old := time.Now().Add(-2 * time.Hour)
	for i := 0; i < 5; i++ {
		e.objects.PutRaw(partPrefix+"part_"+strings.Repeat(string(rune('a'+i)), 32), []byte("half"), old)
	}
	removed, err := e.service.Cleanup(context.Background(), time.Now().UTC(), 2)
	if err != nil || removed != 2 {
		t.Fatalf("limit=2 应回收 2 个: removed=%d err=%v", removed, err)
	}
	if got := len(e.objects.Keys()); got != 3 {
		t.Fatalf("应剩 3 个: %d", got)
	}
}

// 存储不可用时清理必须报错并保持行不变，下一轮可重试，不能“行已删而对象残留”。
func TestCleanupKeepsRowsWhenStorageFails(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	// 同时改 created_at 与 expires_at，满足行约束 expires_at > created_at。
	expireUpload(t, e, upload.ID)
	boom := errors.New("存储故障")
	e.objects.Fail("delete", boom)
	if _, err := e.service.Cleanup(context.Background(), time.Now().UTC(), 100); !errors.Is(err, boom) {
		t.Fatalf("存储故障应让清理报错: %v", err)
	}
	var count int64
	if err := e.db.Model(&snapshotRecord{}).Where("id = ? AND state <> ?", upload.ID, StateExpired).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("对象未删成功时不得改写行状态: count=%d err=%v", count, err)
	}
	e.objects.Fail("delete", nil)
	if _, err := e.service.Cleanup(context.Background(), time.Now().UTC(), 100); err != nil {
		t.Fatal(err)
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StateExpired {
		t.Fatalf("恢复后应置 EXPIRED 完成回收: %+v %v", stored, err)
	}
}

func TestExpiryMetadata(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ready := e.ready(t)
	if err := e.db.Model(&snapshotRecord{}).Where("id = ?", ready.ID).Updates(map[string]any{"created_at": time.Now().Add(-8 * 24 * time.Hour), "expires_at": time.Now().Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	metadata, err := e.service.GetSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, ready.ID)
	if err != nil || metadata.State != StateExpired {
		t.Fatalf("过期元数据丢失: %+v %v", metadata, err)
	}
	if _, _, err := e.service.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, ready.ID); !errors.Is(err, ErrExpired) {
		t.Fatalf("可下载过期内容: %v", err)
	}
	upload := e.create(t)
	if err := e.db.Model(&snapshotRecord{}).Where("id = ?", upload.ID).Updates(map[string]any{"created_at": time.Now().Add(-time.Hour), "expires_at": time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); !errors.Is(err, ErrExpired) {
		t.Fatalf("过期会话可上传: %v", err)
	}
}

func TestUploadCommitWorksWithSingleConnection(t *testing.T) {
	e := setup(t)
	pool, err := e.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	upload, err := e.service.CreateUpload(ctx, e.developer, sourceSpaceID, sourceAppID, e.input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatalf("单连接上传提交死锁: %v", err)
	}
	if _, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID); err != nil {
		t.Fatalf("单连接完成死锁: %v", err)
	}
	if _, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID); err != nil {
		t.Fatalf("单连接幂等完成死锁: %v", err)
	}
}

// 进程在“已复制到最终键、事务提交前”崩溃：重试按摘要核实后复用同一个对象，
// 且其他用户不能接管上传会话。快照与上传共用同一个对象，Complete 不再复制。
func TestReceiveCopyCrashRecoveryAndOwnerIsolation(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil {
		t.Fatal(err)
	}
	e.objects.PutRaw(objectKey(stored.StorageKey), e.data, time.Now())
	if _, err := e.service.PutUpload(context.Background(), e.admin, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("其他用户接管上传会话: %v", err)
	}
	if _, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatalf("复制后崩溃无法恢复: %v", err)
	}
	if _, err := e.service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID); err != nil {
		t.Fatal(err)
	}
}

// 最终键上已有内容不匹配的对象（异物）时，重试必须拒绝而不是覆盖：
// 不能让已存在的未知内容被悄悄替换，也不能把异物当作本会话的内容提交。
func TestUploadRefusesForeignObjectAtFinalKey(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil {
		t.Fatal(err)
	}
	foreign := []byte("not the archive the session declared")
	key := objectKey(stored.StorageKey)
	e.objects.PutRaw(key, foreign, time.Now())
	if _, err := e.service.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); !errors.Is(err, ErrContent) {
		t.Fatalf("最终键上有异物时必须拒绝: %v", err)
	}
	if got, ok := e.objects.Data(key); !ok || !bytes.Equal(got, foreign) {
		t.Fatal("异物被覆盖或删除")
	}
	var after snapshotRecord
	if err := e.db.First(&after, "id = ?", upload.ID).Error; err != nil || after.State != StatePending {
		t.Fatalf("失败不应改变会话状态: %+v %v", after, err)
	}
	if keys := e.objects.Keys(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("临时对象应被清理，只剩异物: %v", keys)
	}
}

// 两个并发请求：一个内容错误、一个正确。错误请求失败后只清理自己的临时对象，
// 不得破坏正确请求已经提交的内容。这是上传先写临时对象、校验后再复制到最终键的原因。
func TestFailedConcurrentUploadDoesNotCorruptCommittedObject(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	upload := e.create(t)
	altered := bytes.Clone(e.data)
	altered[0] ^= 1
	bad := &gatedReader{reader: bytes.NewReader(altered), entered: make(chan struct{}), release: make(chan struct{})}
	badResult := make(chan error, 1)
	go func() {
		_, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bad)
		badResult <- err
	}()
	select {
	case <-bad.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("错误内容的上传未开始")
	}
	// 错误请求停在收包中途；正确请求完整走完并提交。
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatalf("正确内容上传失败: %v", err)
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil {
		t.Fatal(err)
	}
	close(bad.release)
	if err := <-badResult; !errors.Is(err, ErrContent) && !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("错误内容应被拒绝: %v", err)
	}
	got, ok := e.objects.Data(objectKey(stored.StorageKey))
	if !ok || !bytes.Equal(got, e.data) {
		t.Fatal("错误请求破坏了已提交的对象")
	}
	if _, err := e.service.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID); err != nil {
		t.Fatalf("已提交的上传应能完成: %v", err)
	}
}

func TestCanceledReaderNeverCommitsUploadedState(t *testing.T) {
	e := setup(t)
	upload := e.create(t)
	reader := &gatedReader{reader: bytes.NewReader(e.data), entered: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, reader)
		result <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("上传未开始")
	}
	cancel()
	close(reader.release)
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消未上报: %v", err)
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StatePending {
		t.Fatalf("取消仍已上传: %+v %v", stored, err)
	}
}

func TestInputValidationAndStorageUnavailable(t *testing.T) {
	e := setup(t)
	for _, input := range []CreateInput{{Size: -1, SHA256: e.input.SHA256}, {Size: 1, SHA256: "bad"}, {Size: 257 << 20, SHA256: e.input.SHA256}, {Size: 1, SHA256: e.input.SHA256, Dockerfile: "../Dockerfile"}, {Size: 1, SHA256: e.input.SHA256, Dockerfile: "/Dockerfile"}} {
		if _, err := e.service.CreateUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, input); err == nil {
			t.Fatalf("接受无效输入: %+v", input)
		}
	}
	if _, err := NewService(e.db, e.access, Config{}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("存在隐式根目录: %v", err)
	}
	ready := e.ready(t)
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", ready.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&snapshotRecord{}).Where("id = ?", ready.ID).Update("storage_key", "snapshot_"+strings.Repeat("0", 32)+".tar.gz").Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.service.OpenSnapshot(context.Background(), e.developer, sourceSpaceID, sourceAppID, ready.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("丢失文件假装可读: %v", err)
	}
}

// 对象存储是网络依赖，故障面比本地文件大得多：读取时的各种故障都要对外表现为
// ErrUnavailable（“请重新上传”），不暴露存储内部错误，也不让调用方拿到残缺内容。
func TestOpenSnapshotMapsObjectStoreFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("存储读取故障", func(t *testing.T) {
		e := setup(t)
		ready := e.ready(t)
		e.objects.Fail("open", errors.New("connection reset by peer 10.0.0.9:9000 AKIA-LEAK"))
		_, _, err := e.service.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, ready.ID)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("存储故障应表现为 ErrUnavailable: %v", err)
		}
		if strings.Contains(err.Error(), "10.0.0.9") || strings.Contains(err.Error(), "AKIA-LEAK") {
			t.Fatalf("泄露了存储内部错误: %v", err)
		}
	})
	t.Run("对象长度与数据库记录不一致", func(t *testing.T) {
		e := setup(t)
		ready := e.ready(t)
		var snapshot snapshotRecord
		if err := e.db.First(&snapshot, "id = ?", ready.ID).Error; err != nil {
			t.Fatal(err)
		}
		// 对象被截断或替换：长度与已验证的快照记录不符，不得当作有效归档交出。
		e.objects.PutRaw(objectKey(snapshot.StorageKey), e.data[:len(e.data)-1], time.Now())
		if _, _, err := e.service.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, ready.ID); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("长度不符的对象不得被读取: %v", err)
		}
	})
	t.Run("调用方取消不被吞成存储故障", func(t *testing.T) {
		e := setup(t)
		ready := e.ready(t)
		e.objects.Fail("open", context.Canceled)
		_, _, err := e.service.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, ready.ID)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("取消应原样上报，便于区分客户端取消与存储故障: %v", err)
		}
	})
}

// 启动时必须验证存储可用于持久化；存储不可用时服务不能构造成功。
func TestNewServiceFailsWhenObjectStoreUnavailable(t *testing.T) {
	e := setup(t)
	broken := testkit.NewMemoryObjectStore()
	boom := errors.New("桶不存在")
	broken.Fail("check", boom)
	if _, err := NewService(e.db, e.access, Config{Store: broken}); !errors.Is(err, boom) {
		t.Fatalf("存储探测失败时不应构造服务: %v", err)
	}
}

// 上传写入存储失败：不得提交会话状态，临时对象不残留，可重试。
func TestUploadStorageFailureLeavesSessionRetryable(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	upload := e.create(t)
	e.objects.Fail("put", errors.New("storage down"))
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err == nil {
		t.Fatal("存储写入失败时上传必须失败")
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StatePending {
		t.Fatalf("写入失败不得推进状态: %+v %v", stored, err)
	}
	if keys := e.objects.Keys(); len(keys) != 0 {
		t.Fatalf("写入失败不得残留对象: %v", keys)
	}
	e.objects.Fail("put", nil)
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatalf("存储恢复后应可重传: %v", err)
	}
}

// 复制到最终键失败：同样不得推进状态，且已写入的临时对象被清理。
func TestUploadCopyFailureLeavesSessionRetryable(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	upload := e.create(t)
	e.objects.Fail("copy", errors.New("copy failed"))
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("复制失败应表现为 ErrUnavailable: %v", err)
	}
	var stored snapshotRecord
	if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StatePending {
		t.Fatalf("复制失败不得推进状态: %+v %v", stored, err)
	}
	if keys := e.objects.Keys(); len(keys) != 0 {
		t.Fatalf("复制失败后临时对象应被清理: %v", keys)
	}
	e.objects.Fail("copy", nil)
	if _, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatalf("存储恢复后应可重传: %v", err)
	}
}

// 上传跨过会话到期时间，清理恰好落在到期与复制完成之间：会话行被回收之后才完成的复制
// 不能留下无人引用的最终对象，part 前缀的兜底回收也覆盖不到它。
func TestUploadFinishingAfterSessionRowCleanedLeavesNoObject(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	upload := e.create(t)
	reader := &gatedReader{reader: bytes.NewReader(e.data), entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := e.service.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, reader)
		result <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("上传未开始")
	}
	expireUpload(t, e, upload.ID)
	if removed, err := e.service.Cleanup(ctx, time.Now(), 10); err != nil || removed != 1 {
		t.Fatalf("清理应回收过期会话: removed=%d err=%v", removed, err)
	}
	close(reader.release)
	if err := <-result; !errors.Is(err, ErrExpired) {
		t.Fatalf("会话已被清理置为 EXPIRED，上传应失败为过期: %v", err)
	}
	if keys := e.objects.Keys(); len(keys) != 0 {
		t.Fatalf("会话失效后不得残留任何对象（含最终对象）: %v", keys)
	}
	var sessionRow snapshotRecord
	if err := e.db.First(&sessionRow, "id = ?", upload.ID).Error; err != nil || sessionRow.State != StateExpired {
		t.Fatalf("过期会话行应保留为 EXPIRED: %+v %v", sessionRow, err)
	}
}

// brokenStreamStore 的 Open 成功，但返回的流读到一半失败，模拟连接被重置或响应被截断。
type brokenStreamStore struct {
	*testkit.MemoryObjectStore
	failure error
}

func (s brokenStreamStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	reader, size, err := s.MemoryObjectStore.Open(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	broken := io.MultiReader(io.LimitReader(reader, 16), failingStream{err: s.failure})
	return struct {
		io.Reader
		io.Closer
	}{broken, reader}, size, nil
}

type failingStream struct{ err error }

func (f failingStream) Read([]byte) (int, error) { return 0, f.err }

// 对象存储的流在读取途中失败是存储故障，不是用户的归档损坏：必须是 ErrUnavailable，
// 客户端才会当作可重试的不可用，也不能把存储地址等底层错误文本带给客户端。
func TestObjectStreamFailureIsStorageUnavailableNotInvalidArchive(t *testing.T) {
	const leak = "read tcp 10.0.0.5:41234->10.0.0.9:9000: read: connection reset by peer"
	assertUnavailable := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, sourcearchive.ErrInvalidArchive) {
			t.Fatalf("存储流读取失败应为 ErrUnavailable: %v", err)
		}
		if strings.Contains(err.Error(), "10.0.0.9") {
			t.Fatalf("泄露了存储地址: %v", err)
		}
	}
	t.Run("完成上传时校验归档", func(t *testing.T) {
		e := setup(t)
		upload := e.received(t)
		broken, err := NewService(e.db, e.access, Config{Store: brokenStreamStore{MemoryObjectStore: e.objects, failure: errors.New(leak)}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = broken.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID)
		assertUnavailable(t, err)
		var stored snapshotRecord
		if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil || stored.State != StateUploaded {
			t.Fatalf("存储故障不得推进或破坏会话状态: %+v %v", stored, err)
		}
		// 存储恢复后同一会话仍可完成。
		if _, err := e.service.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID); err != nil {
			t.Fatalf("存储恢复后应可完成: %v", err)
		}
	})
	t.Run("复用已存在的最终对象时核对内容", func(t *testing.T) {
		e := setup(t)
		upload := e.create(t)
		var stored snapshotRecord
		if err := e.db.First(&stored, "id = ?", upload.ID).Error; err != nil {
			t.Fatal(err)
		}
		// 上次复制后、提交前进程崩溃留下了最终对象：重试要读它核对摘要。
		e.objects.PutRaw(objectKey(stored.StorageKey), e.data, time.Now())
		broken, err := NewService(e.db, e.access, Config{Store: brokenStreamStore{MemoryObjectStore: e.objects, failure: errors.New(leak)}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = broken.PutUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data))
		assertUnavailable(t, err)
	})
	t.Run("调用方取消原样透传", func(t *testing.T) {
		e := setup(t)
		upload := e.received(t)
		broken, err := NewService(e.db, e.access, Config{Store: brokenStreamStore{MemoryObjectStore: e.objects, failure: context.Canceled}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = broken.CompleteUpload(context.Background(), e.developer, sourceSpaceID, sourceAppID, upload.ID)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("取消应原样上报: %v", err)
		}
	})
}

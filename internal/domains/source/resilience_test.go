package source

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type blockingObjectStore struct {
	objectstore.Store
	openHook   func(ctx context.Context) error
	deleteHook func(ctx context.Context) error
}

func (b *blockingObjectStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if b.openHook != nil {
		if err := b.openHook(ctx); err != nil {
			return nil, 0, err
		}
	}
	return b.Store.Open(ctx, key)
}

func (b *blockingObjectStore) Delete(ctx context.Context, key string) error {
	if b.deleteHook != nil {
		if err := b.deleteHook(ctx); err != nil {
			return err
		}
	}
	return b.Store.Delete(ctx, key)
}

func TestTxStoreTimeoutAndConcurrencyIsolation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	var blockOpen atomic.Bool
	var blockDelete atomic.Bool
	var openWait sync.Mutex
	openWait.Lock()
	defer openWait.Unlock()

	var currentOpens atomic.Int32
	var maxObservedOpens atomic.Int32
	gateOpens := make(chan struct{})
	var recordConcurrency atomic.Bool

	wrapped := &blockingObjectStore{
		Store: e.objects,
		openHook: func(c context.Context) error {
			if recordConcurrency.Load() {
				cur := currentOpens.Add(1)
				for {
					prev := maxObservedOpens.Load()
					if cur <= prev || maxObservedOpens.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer currentOpens.Add(-1)
				select {
				case <-gateOpens:
				case <-c.Done():
					return c.Err()
				}
				return nil
			}
			if !blockOpen.Load() {
				return nil
			}
			<-c.Done()
			return c.Err()
		},
		deleteHook: func(c context.Context) error {
			if !blockDelete.Load() {
				return nil
			}
			<-c.Done()
			return c.Err()
		},
	}

	svc, err := NewService(e.db, e.access, Config{
		Store:              wrapped,
		TxStoreTimeout:     60 * time.Millisecond,
		MaxConcurrentOpens: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	// 先正常上传并完成快照。
	upload, err := svc.CreateUpload(ctx, e.developer, sourceSpaceID, sourceAppID, e.input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(e.data)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := svc.CompleteUpload(ctx, e.developer, sourceSpaceID, sourceAppID, upload.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 为 OpenBuildGrant 准备最小可声明构建授权。
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{41}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(e.db, e.access, box)
	node, err := inv.CreateCluster(ctx, e.admin, inventory.ClusterInput{Name: "韧性测试集群", WorkerID: "worker-resilience", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inv.CreateRegistry(ctx, e.admin, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", Username: "robot", Password: "private"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = inv.CreateEnvironment(ctx, e.admin, inventory.CreateEnvironmentInput{
		Name:             "生产环境",
		Slug:             "prod",
		IsDefault:        true,
		SortOrder:        10,
		ClusterIDs:       []string{node.ID},
		DefaultClusterID: node.ID,
		BuildClusterID:   node.ID,
		RegistryID:       registry.ID,
		ResourceDefault:  inventory.Resources{CPUMillis: 100, MemoryMiB: 128},
		ResourceLimits:   inventory.Resources{CPUMillis: 1000, MemoryMiB: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		query string
		args  []any
	}{
		{"UPDATE clusters SET cluster_uid='cluster-res-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE WHERE id=?", []any{node.ID}},
		{"UPDATE registries SET verified_at=NOW(),verified_revision=revision WHERE id=?", []any{registry.ID}},
		{"INSERT INTO worker_certificates(serial,cluster_id,worker_id,certificate_sha256,public_key_sha256,not_before,not_after) VALUES ('a1',?,?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", []any{node.ID, node.WorkerID, strings.Repeat("1", 64), strings.Repeat("2", 64)}},
	} {
		if err := e.db.Exec(item.query, item.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	buildSvc := build.NewService(e.db, e.access, inv, nil)
	created, err := buildSvc.CreateBuild(ctx, e.admin, sourceSpaceID, sourceAppID, build.CreateInput{SourceSnapshotID: snapshot.ID, ExpectedPolicyRevision: 1, IdempotencyKey: "resilience-build"})
	if err != nil {
		t.Fatal(err)
	}
	worker := build.WorkerIdentity{ClusterID: node.ID, WorkerID: node.WorkerID, CertificateSerial: "a1"}
	dispatch, err := buildSvc.Claim(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.BuildID != created.ID {
		t.Fatalf("认领的构建不匹配: %+v", dispatch)
	}
	var grant BuildGrant
	if err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var gErr error
		grant, gErr = svc.GrantForBuild(tx, box, worker, dispatch.AttemptID)
		return gErr
	}); err != nil {
		t.Fatal(err)
	}

	// 1) Open 阻塞超过 TxStoreTimeout 时，OpenSnapshot 与 OpenBuildGrant 快速返回 ErrUnavailable。
	blockOpen.Store(true)
	start := time.Now()
	if _, _, err := svc.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, snapshot.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("OpenSnapshot 阻塞超时应返回 ErrUnavailable，实际: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("OpenSnapshot 超时等待过长: %s", elapsed)
	}
	start = time.Now()
	if _, _, err := svc.OpenBuildGrant(ctx, box, grant.Token); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("OpenBuildGrant 阻塞超时应返回 ErrUnavailable，实际: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("OpenBuildGrant 超时等待过长: %s", elapsed)
	}
	blockOpen.Store(false)

	// 2) Open 快速返回后，调用方慢读超过 TxStoreTimeout（100ms > 60ms）仍可完整读出字节且不触发误取消。
	reader, _, err := svc.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, snapshot.ID)
	if err != nil {
		t.Fatalf("OpenSnapshot 正常打开失败: %v", err)
	}
	time.Sleep(110 * time.Millisecond)
	gotBytes, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err != nil || closeErr != nil || !bytes.Equal(gotBytes, e.data) {
		t.Fatalf("慢读流式归档失败: readErr=%v closeErr=%v len=%d/%d", err, closeErr, len(gotBytes), len(e.data))
	}

	// 3) 并发 6 个 OpenSnapshot 进入，同一时刻真正到达 store.Open 的并发数不得超过 MaxConcurrentOpens=2。
	recordConcurrency.Store(true)
	var wg sync.WaitGroup
	concErrs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, openErr := svc.OpenSnapshot(ctx, e.developer, sourceSpaceID, sourceAppID, snapshot.ID)
			if r != nil {
				_ = r.Close()
			}
			concErrs <- openErr
		}()
	}
	time.Sleep(25 * time.Millisecond)
	close(gateOpens)
	wg.Wait()
	close(concErrs)
	recordConcurrency.Store(false)
	for concErr := range concErrs {
		if concErr != nil {
			t.Fatalf("并发打开应全部成功，实际: %v", concErr)
		}
	}
	if maxObserved := maxObservedOpens.Load(); maxObserved > 2 {
		t.Fatalf("同一时刻进入 store.Open 的并发超过信号量上限 2，实际=%d", maxObserved)
	}

	// 4) Delete 阻塞超过 TxStoreTimeout 时，Cleanup 快速失败且数据库快照状态保持 READY。
	if err := e.db.Table("builds").Where("id = ?", created.ID).Update("state", build.Succeeded).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := e.db.Table("source_snapshots").Where("id = ?", snapshot.ID).Updates(map[string]any{"created_at": now.Add(-2 * time.Hour), "expires_at": now.Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	blockDelete.Store(true)
	start = time.Now()
	_, cleanErr := svc.Cleanup(ctx, time.Now(), 10)
	if cleanErr == nil {
		t.Fatal("Delete 阻塞超时应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Cleanup 删除超时等待过长: %s", elapsed)
	}
	blockDelete.Store(false)
	var currentState string
	if err := e.db.Table("source_snapshots").Select("state").Where("id = ?", snapshot.ID).Take(&currentState).Error; err != nil {
		t.Fatal(err)
	}
	if currentState != StateReady {
		t.Fatalf("对象存储删除失败后快照行不应被改写为 %q", currentState)
	}
}

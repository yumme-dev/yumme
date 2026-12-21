package source

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

func TestListSnapshotsOrderPaginationAndReadyFilter(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	makeSnap := func() Snapshot {
		upload := env.create(t)
		if _, err := env.service.PutUpload(ctx, env.developer, sourceSpaceID, sourceAppID, upload.ID, bytes.NewReader(env.data)); err != nil {
			t.Fatal(err)
		}
		snap, err := env.service.CompleteUpload(ctx, env.developer, sourceSpaceID, sourceAppID, upload.ID)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	first := makeSnap()
	time.Sleep(5 * time.Millisecond)
	second := makeSnap()
	// 将第一条快照设为已过期（同时满足 expires_at > created_at 约束），验证 readyOnly 过滤与未过滤全量返回。
	now := time.Now()
	if err := env.db.Table("source_snapshots").Where("id = ?", first.ID).Updates(map[string]any{"created_at": now.Add(-2 * time.Hour), "expires_at": now.Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}

	page1, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceAppID, 1, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Items) != 1 || page1.Items[0].ID != second.ID || page1.NextCursor == "" {
		t.Fatalf("第一页应返回最新快照并含游标: %+v", page1)
	}
	if len(page1.Items[0].Entries) != 0 {
		t.Fatalf("列表接口不应返回完整条目树，当前=%d", len(page1.Items[0].Entries))
	}
	page2, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceAppID, 1, page1.NextCursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 1 || page2.Items[0].ID != first.ID || page2.Items[0].State != StateExpired {
		t.Fatalf("第二页应返回已过期旧快照: %+v", page2)
	}

	readyOnly, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceAppID, 10, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(readyOnly.Items) != 1 || readyOnly.Items[0].ID != second.ID {
		t.Fatalf("readyOnly 应过滤掉已过期快照: %+v", readyOnly.Items)
	}

	// viewer 与跨应用无权访问必须拒绝。
	if _, err := env.service.ListSnapshots(ctx, env.viewer, sourceSpaceID, sourceAppID, 10, "", false); !errors.Is(err, authorization.ErrDenied) && !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("查看者不应允许读取源码快照列表，err=%v", err)
	}
	if _, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceSecondAppID, 10, "", false); !errors.Is(err, authorization.ErrDenied) && !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未授权应用不应允许读取快照列表，err=%v", err)
	}
}

// Unverified upload sessions share the snapshot table; they must never surface
// as snapshots: neither in unfiltered listings nor in single reads, while
// READY and EXPIRED snapshots stay visible.
func TestUnverifiedUploadsExcludedFromSnapshotReads(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	pending := env.create(t)    // PENDING: created but never uploaded.
	rejected := env.received(t) // UPLOADED: uploaded but never verified via CompleteUpload.
	readySnap := env.ready(t)   // READY: fully verified snapshot.
	expiredSnap := env.ready(t) // Flipped to EXPIRED below.

	now := time.Now()
	if err := env.db.Table("source_snapshots").Where("id = ?", expiredSnap.ID).Updates(map[string]any{"created_at": now.Add(-2 * time.Hour), "expires_at": now.Add(-time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}

	page, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceAppID, 10, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("unfiltered listing should only contain READY and EXPIRED snapshots: %+v", page)
	}
	states := map[string]string{}
	for _, item := range page.Items {
		states[item.ID] = item.State
	}
	if states[readySnap.ID] != StateReady || states[expiredSnap.ID] != StateExpired {
		t.Fatalf("READY and EXPIRED snapshots must stay visible: %+v", page)
	}
	if _, ok := states[pending.ID]; ok {
		t.Fatalf("PENDING upload session must not appear in the snapshot list: %+v", page)
	}
	if _, ok := states[rejected.ID]; ok {
		t.Fatalf("UPLOADED upload session must not appear in the snapshot list: %+v", page)
	}

	readyOnly, err := env.service.ListSnapshots(ctx, env.developer, sourceSpaceID, sourceAppID, 10, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(readyOnly.Items) != 1 || readyOnly.Items[0].ID != readySnap.ID {
		t.Fatalf("readyOnly listing should only return the READY snapshot: %+v", readyOnly)
	}

	for _, id := range []string{pending.ID, rejected.ID} {
		if _, err := env.service.GetSnapshot(ctx, env.developer, sourceSpaceID, sourceAppID, id); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("unverified upload %s must read as snapshot NotFound: %v", id, err)
		}
	}
	for _, id := range []string{readySnap.ID, expiredSnap.ID} {
		if _, err := env.service.GetSnapshot(ctx, env.developer, sourceSpaceID, sourceAppID, id); err != nil {
			t.Fatalf("verified snapshot %s must stay readable: %v", id, err)
		}
	}
}

package notification

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// setNextAttemptDue simulates the retry wait elapsing so the dispatcher can
// reclaim the row without sleeping in tests.
func setNextAttemptDue(t *testing.T, env environment, id int64) {
	t.Helper()
	if err := env.db.Exec("UPDATE notification_deliveries SET next_attempt_at = ? WHERE id = ?", time.Now().Add(-time.Second), id).Error; err != nil {
		t.Fatal(err)
	}
}

// claimManually reproduces the dispatcher's lease write so tests can stage
// expired leases and fencing conflicts deterministically.
func claimManually(t *testing.T, env environment, id int64, token string, expiresAt time.Time) {
	t.Helper()
	now := time.Now()
	result := env.db.Model(&deliveryRecord{}).Where("id = ?", id).Updates(map[string]any{
		"state": StateSending, "claimed_by": "stale-worker", "claim_token": token,
		"claim_expires_at": expiresAt, "updated_at": now,
	})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("manual claim: %v (%d rows)", result.Error, result.RowsAffected)
	}
}

// deliveryRow loads one outbox row for assertions.
func deliveryRow(t *testing.T, env environment, id int64) deliveryRecord {
	t.Helper()
	var record deliveryRecord
	if err := env.db.First(&record, "id = ?", id).Error; err != nil {
		t.Fatalf("load delivery %d: %v", id, err)
	}
	return record
}

func TestEnqueueInTxScopeAndDedup(t *testing.T) {
	env := setup(t)
	server, captured := startCaptureServer(t, http.StatusOK)

	allChannel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "全员渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed, EventDeploySucceeded},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	selectedChannel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "定点渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events:       []string{EventDeployFailed},
		ConfigJSON:   webhookChannelConfig(t, server.URL, ""),
		WorkspaceIDs: []string{activeSpaceA},
	})
	disabledChannel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "停用渠道", ChannelType: TypeWebhook, Enabled: false, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	if disabledChannel.Enabled {
		t.Fatal("disabled channel must be disabled")
	}
	mustChannelCreate(t, env, CreateChannelInput{
		Name: "不相关渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventBackupFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})

	// Enqueue for workspace A: both the ALL channel and the SELECTED channel
	// covering A must receive one row each.
	if err := EnqueueInTx(env.db, Event{
		EventType: EventDeployFailed, WorkspaceID: activeSpaceA,
		ApplicationID: "301", DedupKey: "deploy-1",
		Title: "部署失败", Summary: "应用 web 部署失败",
		Fields: map[string]string{"app": "web"},
	}); err != nil {
		t.Fatalf("EnqueueInTx: %v", err)
	}
	var deliveries []deliveryRecord
	if err := env.db.Order("id ASC").Find(&deliveries).Error; err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("deliveries = %d, want 2", len(deliveries))
	}
	seen := map[int64]bool{}
	for _, row := range deliveries {
		seen[row.ChannelID] = true
		if row.State != StatePending || row.DedupKey != "deploy-1" || row.EventType != EventDeployFailed {
			t.Fatalf("unexpected row %+v", row)
		}
		if row.ApplicationID == nil || *row.ApplicationID != 301 {
			t.Fatalf("application coordinate lost: %+v", row)
		}
		if row.Payload["title"] != "部署失败" {
			t.Fatalf("payload = %+v", row.Payload)
		}
	}
	if !seen[allChannel.ID] || !seen[selectedChannel.ID] {
		t.Fatalf("scope matching wrong: seen=%v", seen)
	}

	// Re-enqueueing the same dedup key is a no-op (uk + ON CONFLICT DO NOTHING).
	if err := EnqueueInTx(env.db, Event{
		EventType: EventDeployFailed, WorkspaceID: activeSpaceA,
		DedupKey: "deploy-1", Title: "部署失败重放",
	}); err != nil {
		t.Fatalf("EnqueueInTx replay: %v", err)
	}
	var count int64
	if err := env.db.Model(&deliveryRecord{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("dedup replay created rows: count=%d", count)
	}

	// A fresh dedup key enqueues again; a SELECTED channel not covering the
	// event workspace is skipped, and workspace-less events never match a
	// selected scope.
	if err := EnqueueInTx(env.db, Event{
		EventType: EventDeployFailed, WorkspaceID: activeSpaceB,
		DedupKey: "deploy-2", Title: "B 失败",
	}); err != nil {
		t.Fatalf("EnqueueInTx deploy-2: %v", err)
	}
	if err := EnqueueInTx(env.db, Event{
		EventType: EventDeployFailed, DedupKey: "deploy-3", Title: "无空间失败",
	}); err != nil {
		t.Fatalf("EnqueueInTx deploy-3: %v", err)
	}
	if err := env.db.Model(&deliveryRecord{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 4 { // deploy-1×2 + deploy-2×1 (ALL only) + deploy-3×1 (ALL only)
		t.Fatalf("count = %d, want 4", count)
	}

	// Invalid events enqueue nothing.
	if err := EnqueueInTx(env.db, Event{EventType: "NOT_AN_EVENT", DedupKey: "x"}); err == nil {
		t.Fatal("unknown event must be rejected")
	}
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: " "}); err == nil {
		t.Fatal("empty dedup key must be rejected")
	}
	if captured.hits() != 0 {
		t.Fatal("enqueueing must not send anything")
	}
}

func TestDispatchBatchSuccess(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)
	channel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "成功渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeploySucceeded},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeploySucceeded, WorkspaceID: activeSpaceA, DedupKey: "ok-1", Title: "成功"}); err != nil {
		t.Fatal(err)
	}
	processed, err := env.service.DispatchBatch(ctx, "instance-1", 10)
	if err != nil || processed != 1 {
		t.Fatalf("DispatchBatch = %d, %v", processed, err)
	}
	var row deliveryRecord
	if err := env.db.First(&row, "channel_id = ?", channel.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateSucceeded || row.SentAt == nil || row.LastError != "" {
		t.Fatalf("row after dispatch = %+v", row)
	}
	if row.ClaimedBy != "" || row.ClaimToken != "" || row.ClaimExpiresAt != nil {
		t.Fatalf("claim fields not cleared: %+v", row)
	}
	if captured.hits() != 1 {
		t.Fatalf("receiver hits = %d", captured.hits())
	}
	// The delivered payload carries the desensitized public message only,
	// with the real event type restored from the stored payload.
	_, _, body := captured.snapshot()
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil || payload["event"] != EventDeploySucceeded || payload["title"] != "成功" {
		t.Fatalf("delivered payload = %s (%v)", body, err)
	}

	// A second batch with nothing due processes nothing.
	processed, err = env.service.DispatchBatch(ctx, "instance-1", 10)
	if err != nil || processed != 0 {
		t.Fatalf("empty DispatchBatch = %d, %v", processed, err)
	}
	if _, err := env.service.DispatchBatch(ctx, "", 10); err == nil {
		t.Fatal("DispatchBatch without instanceID must fail")
	}
}

func TestDispatchBatchRetryBackoffThenFailed(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	failing, captured := startCaptureServer(t, http.StatusInternalServerError)
	mustChannelCreate(t, env, CreateChannelInput{
		Name: "重试渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventBuildFailed},
		ConfigJSON: webhookChannelConfig(t, failing.URL, ""),
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventBuildFailed, DedupKey: "build-1", Title: "构建失败"}); err != nil {
		t.Fatal(err)
	}

	// 1st attempt: back to PENDING after ~30s.
	if processed, err := env.service.DispatchBatch(ctx, "instance-1", 10); err != nil || processed != 1 {
		t.Fatalf("1st DispatchBatch = %d, %v", processed, err)
	}
	var row deliveryRecord
	if err := env.db.First(&row, "dedup_key = ?", "build-1").Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StatePending || row.AttemptCount != 1 {
		t.Fatalf("row after 1st failure = %+v", row)
	}
	if wait := time.Until(row.NextAttemptAt); wait < 25*time.Second || wait > 35*time.Second {
		t.Fatalf("first backoff = %v, want ~30s", wait)
	}
	if !strings.Contains(row.LastError, "500") || strings.Contains(row.LastError, failing.URL) {
		t.Fatalf("last_error not sanitized: %q", row.LastError)
	}

	// 2nd attempt: back to PENDING after ~120s.
	setNextAttemptDue(t, env, row.ID)
	if processed, err := env.service.DispatchBatch(ctx, "instance-1", 10); err != nil || processed != 1 {
		t.Fatalf("2nd DispatchBatch = %d, %v", processed, err)
	}
	if err := env.db.First(&row, "dedup_key = ?", "build-1").Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StatePending || row.AttemptCount != 2 {
		t.Fatalf("row after 2nd failure = %+v", row)
	}
	if wait := time.Until(row.NextAttemptAt); wait < 110*time.Second || wait > 130*time.Second {
		t.Fatalf("second backoff = %v, want ~120s", wait)
	}

	// 3rd attempt: give up as FAILED.
	setNextAttemptDue(t, env, row.ID)
	if processed, err := env.service.DispatchBatch(ctx, "instance-1", 10); err != nil || processed != 1 {
		t.Fatalf("3rd DispatchBatch = %d, %v", processed, err)
	}
	if err := env.db.First(&row, "dedup_key = ?", "build-1").Error; err != nil {
		t.Fatal(err)
	}
	if row.State != StateFailed || row.AttemptCount != 3 || row.ClaimToken != "" {
		t.Fatalf("row after 3rd failure = %+v", row)
	}
	if captured.hits() != 3 {
		t.Fatalf("receiver hits = %d, want 3", captured.hits())
	}
}

func TestDispatchBatchCrashReclaim(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)
	mustChannelCreate(t, env, CreateChannelInput{
		Name: "崩溃恢复渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "crash-1", Title: "崩溃"}); err != nil {
		t.Fatal(err)
	}
	var row deliveryRecord
	if err := env.db.First(&row, "dedup_key = ?", "crash-1").Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a worker that claimed the row and died: lease expired in the past.
	claimManually(t, env, row.ID, "dead-token", time.Now().Add(-time.Minute))

	if processed, err := env.service.DispatchBatch(ctx, "instance-2", 10); err != nil || processed != 1 {
		t.Fatalf("DispatchBatch after crash = %d, %v", processed, err)
	}
	fresh := deliveryRow(t, env, row.ID)
	if fresh.State != StateSucceeded || fresh.ClaimedBy != "" || fresh.ClaimToken != "dead-token"[0:0] { // cleared to ""
		t.Fatalf("row after reclaim = %+v", fresh)
	}
	if captured.hits() != 1 {
		t.Fatalf("receiver hits = %d", captured.hits())
	}
}

func TestDispatchBatchFencingToken(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)
	mustChannelCreate(t, env, CreateChannelInput{
		Name: "围栏渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "fence-1", Title: "围栏"}); err != nil {
		t.Fatal(err)
	}
	var row deliveryRecord
	if err := env.db.First(&row, "dedup_key = ?", "fence-1").Error; err != nil {
		t.Fatal(err)
	}
	// A stale worker claimed and its lease expired; another replica reclaims
	// the row and delivers successfully under a fresh token.
	claimManually(t, env, row.ID, "stale-token", time.Now().Add(-time.Minute))
	if processed, err := env.service.DispatchBatch(ctx, "instance-2", 10); err != nil || processed != 1 {
		t.Fatalf("DispatchBatch = %d, %v", processed, err)
	}
	fresh := deliveryRow(t, env, row.ID)
	if fresh.State != StateSucceeded {
		t.Fatalf("row after reclaim = %+v", fresh)
	}

	// A stale holder must not send after another replica reclaimed the row.
	env.service.processClaimed(ctx, claimedDelivery{record: deliveryRecord{ID: row.ID}, token: "stale-token"})
	if captured.hits() != 1 {
		t.Fatalf("stale holder sent duplicate: %d hits", captured.hits())
	}

	// The stale worker now tries to finalize its success under the old token:
	// the fencing UPDATE must not touch the reclaimed-and-delivered row.
	env.service.finalize(ctx, claimedDelivery{record: deliveryRecord{ID: row.ID}, token: "stale-token"}, true, "")
	fenced := deliveryRow(t, env, row.ID)
	if fenced.State != StateSucceeded || fenced.ClaimedBy != "" || fenced.AttemptCount != 0 || fenced.LastError != "" {
		t.Fatalf("stale worker overwrote the row: %+v", fenced)
	}
	if fenced.SentAt == nil || fresh.SentAt == nil || !fenced.SentAt.Equal(*fresh.SentAt) {
		t.Fatalf("sent_at changed by the stale finalize: %+v vs %+v", fenced.SentAt, fresh.SentAt)
	}
	// Same for a stale failure finalization with an invented attempt count.
	env.service.finalize(ctx, claimedDelivery{record: deliveryRecord{ID: row.ID}, token: "stale-token"}, false, "迟到失败")
	if after := deliveryRow(t, env, row.ID); after.State != StateSucceeded || after.AttemptCount != 0 || after.LastError != "" {
		t.Fatalf("stale failure overwrote the row: %+v", after)
	}
	if captured.hits() != 1 {
		t.Fatalf("receiver hits = %d, want 1", captured.hits())
	}
}

func TestDispatchBatchRecheckBlocksSend(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)

	// Disabled mid-flight: the lease is claimed while the channel is enabled,
	// then the channel is disabled before the dispatcher runs.
	disabledChannel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "中途停用", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "recheck-1", Title: "停用"}); err != nil {
		t.Fatal(err)
	}
	var row1 deliveryRecord
	if err := env.db.First(&row1, "dedup_key = ?", "recheck-1").Error; err != nil {
		t.Fatal(err)
	}
	claimManually(t, env, row1.ID, "worker-a", time.Now().Add(-time.Minute))
	if err := env.db.Model(&channelRecord{}).Where("id = ?", disabledChannel.ID).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if processed, err := env.service.DispatchBatch(ctx, "instance-1", 10); err != nil || processed != 1 {
		t.Fatalf("DispatchBatch (disabled) = %d, %v", processed, err)
	}
	row1 = deliveryRow(t, env, row1.ID)
	if row1.State != StateFailed || row1.AttemptCount != 0 || !strings.Contains(row1.LastError, "禁用") {
		t.Fatalf("disabled-channel row = %+v", row1)
	}

	// Unscoped mid-flight: archiving the workspace removes the subscription,
	// so the already-claimed delivery must fail without sending.
	unscopedChannel := mustChannelCreate(t, env, CreateChannelInput{
		Name: "中途收窄", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events:       []string{EventDeployFailed},
		ConfigJSON:   webhookChannelConfig(t, server.URL, ""),
		WorkspaceIDs: []string{activeSpaceB},
	})
	if unscopedChannel.WorkspaceIDs[0] != activeSpaceB {
		t.Fatalf("unscoped channel scope = %v", unscopedChannel.WorkspaceIDs)
	}
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, WorkspaceID: activeSpaceB, DedupKey: "recheck-2", Title: "收窄"}); err != nil {
		t.Fatal(err)
	}
	var row2 deliveryRecord
	if err := env.db.First(&row2, "dedup_key = ?", "recheck-2").Error; err != nil {
		t.Fatal(err)
	}
	claimManually(t, env, row2.ID, "worker-b", time.Now().Add(-time.Minute))
	if err := env.service.RemoveWorkspaceSubscriptionsInTx(env.db, activeSpaceB); err != nil {
		t.Fatal(err)
	}
	if processed, err := env.service.DispatchBatch(ctx, "instance-1", 10); err != nil || processed != 1 {
		t.Fatalf("DispatchBatch (unscoped) = %d, %v", processed, err)
	}
	row2 = deliveryRow(t, env, row2.ID)
	if row2.State != StateFailed || !strings.Contains(row2.LastError, "作用域") {
		t.Fatalf("unscoped row = %+v", row2)
	}

	// Neither staged delivery reached the receiver.
	if captured.hits() != 0 {
		t.Fatalf("receiver hits = %d, want 0", captured.hits())
	}
	_ = unscopedChannel
}

func TestRemoveWorkspaceSubscriptionsInTx(t *testing.T) {
	env := setup(t)
	server, _ := startCaptureServer(t, http.StatusOK)

	// A SELECTED channel covering A+B, one covering only A, and an ALL
	// channel that must stay untouched.
	ab := mustChannelCreate(t, env, CreateChannelInput{
		Name: "AB 渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events:       []string{EventDeployFailed},
		ConfigJSON:   webhookChannelConfig(t, server.URL, ""),
		WorkspaceIDs: []string{activeSpaceA, activeSpaceB},
	})
	aOnly := mustChannelCreate(t, env, CreateChannelInput{
		Name: "A 渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeSelected,
		Events:       []string{EventDeployFailed},
		ConfigJSON:   webhookChannelConfig(t, server.URL, ""),
		WorkspaceIDs: []string{activeSpaceA},
	})
	all := mustChannelCreate(t, env, CreateChannelInput{
		Name: "全局渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})

	// Archive workspace A.
	if err := env.service.RemoveWorkspaceSubscriptionsInTx(env.db, activeSpaceA); err != nil {
		t.Fatalf("RemoveWorkspaceSubscriptionsInTx: %v", err)
	}
	abRow := channelRow(t, env, ab.ID)
	if got := strings.Join(abRow.WorkspaceIDs, ","); got != activeSpaceB {
		t.Fatalf("AB workspace_ids = %q", got)
	}
	if abRow.ScopeMode != ScopeSelected {
		t.Fatalf("scope mode flipped: %s", abRow.ScopeMode)
	}
	if abRow.Revision != ab.Revision+1 {
		t.Fatalf("revision = %d, want %d", abRow.Revision, ab.Revision+1)
	}
	aRow := channelRow(t, env, aOnly.ID)
	// The list becomes empty but the mode never flips to ALL_WORKSPACES.
	if len(aRow.WorkspaceIDs) != 0 || aRow.ScopeMode != ScopeSelected {
		t.Fatalf("A-only channel = ids:%v mode:%s", aRow.WorkspaceIDs, aRow.ScopeMode)
	}
	if aRow.Revision != aOnly.Revision+1 {
		t.Fatalf("A-only revision = %d, want %d", aRow.Revision, aOnly.Revision+1)
	}
	allRow := channelRow(t, env, all.ID)
	if allRow.Revision != all.Revision || len(allRow.WorkspaceIDs) != 0 || allRow.ScopeMode != ScopeAll {
		t.Fatalf("ALL channel touched: %+v", allRow)
	}

	// Removing a workspace the channel never referenced is a no-op.
	if err := env.service.RemoveWorkspaceSubscriptionsInTx(env.db, "999"); err != nil {
		t.Fatal(err)
	}
	if fresh := channelRow(t, env, ab.ID); fresh.Revision != abRow.Revision {
		t.Fatalf("unrelated removal bumped revision: %d", fresh.Revision)
	}
	// Invalid IDs are rejected.
	if err := env.service.RemoveWorkspaceSubscriptionsInTx(env.db, ""); err == nil {
		t.Fatal("empty workspace id must be rejected")
	}
	// The revised subscription list still gates enqueueing: no row for A.
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, WorkspaceID: activeSpaceA, DedupKey: "after-archive"}); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := env.db.Model(&deliveryRecord{}).Where("channel_id = ?", ab.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("archived workspace still matched channel %d", ab.ID)
	}
}

// channelRow loads one channel row for assertions.
func channelRow(t *testing.T, env environment, id int64) channelRecord {
	t.Helper()
	var record channelRecord
	if err := env.db.First(&record, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return record
}

func TestListDeliveriesPagination(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, _ := startCaptureServer(t, http.StatusOK)
	mustChannelCreate(t, env, CreateChannelInput{
		Name: "分页A", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})
	for i := 0; i < 3; i++ {
		if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "page-" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}

	page, err := env.service.ListDeliveries(ctx, env.root, "", 2, "")
	if err != nil || len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	if page.Items[0].ID <= page.Items[1].ID {
		t.Fatalf("page not newest-first: %+v", page.Items)
	}
	lastPage, err := env.service.ListDeliveries(ctx, env.root, "", 2, page.NextCursor)
	if err != nil || len(lastPage.Items) != 1 || lastPage.NextCursor != "" {
		t.Fatalf("last page = %+v, %v", lastPage, err)
	}

	// A second channel adds one delivery for a later event; the channel
	// filter then narrows to that channel only.
	channelB := mustChannelCreate(t, env, CreateChannelInput{
		Name: "分页B", ChannelType: TypeFeishu, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeployFailed},
		ConfigJSON: `{"url":"https://open.feishu.example/hook"}`,
	})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "page-b"}); err != nil {
		t.Fatal(err)
	}
	filtered, err := env.service.ListDeliveries(ctx, env.root, strconv.FormatInt(channelB.ID, 10), 10, "")
	if err != nil || len(filtered.Items) != 1 || filtered.Items[0].ChannelID != channelB.ID {
		t.Fatalf("filtered = %+v, %v", filtered, err)
	}
	// Malformed cursors are rejected as invalid input.
	if _, err := env.service.ListDeliveries(ctx, env.root, "", 10, "not-a-cursor"); err == nil {
		t.Fatal("malformed cursor must be rejected")
	}
}

func TestSlowHolderSkipsSendAfterReplicaReclaims(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)
	mustChannelCreate(t, env, CreateChannelInput{Name: "slow", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll, Events: []string{EventDeployFailed}, ConfigJSON: webhookChannelConfig(t, server.URL, "")})
	if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: "slow"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Second)
	env.service.clock = func() time.Time { return now }
	claimed, err := env.service.claimDeliveries(ctx, "first", 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	release := make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); <-release; env.service.processClaimed(ctx, claimed[0]) }()
	now = now.Add(leaseTTL + time.Second)
	replica := NewService(env.service.db, env.service.access, env.service.box, env.service.policy)
	replica.clock = func() time.Time { return now }
	if n, err := replica.DispatchBatch(ctx, "second", 1); err != nil || n != 1 {
		t.Fatalf("reclaim: %d %v", n, err)
	}
	close(release)
	<-done
	if hits := captured.hits(); hits != 1 {
		t.Fatalf("outbound sends = %d, want 1", hits)
	}
}

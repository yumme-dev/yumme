package notification

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// leaseTTL bounds one send attempt; a worker that dies mid-send loses
	// the lease after this window and the row becomes claimable again.
	leaseTTL = 60 * time.Second

	// maxAttempts caps send attempts before a delivery is marked FAILED.
	maxAttempts = 3

	// Backoff after the 1st and 2nd failed attempts.
	firstRetryBackoff  = 30 * time.Second
	secondRetryBackoff = 120 * time.Second

	// defaultBatchSize bounds one DispatchBatch claim when callers pass a
	// non-positive size; maxBatchSize is the hard cap.
	defaultBatchSize = 1
	maxBatchSize     = 1

	// dedupKeyLimit bounds the idempotency key carried by one event.
	dedupKeyLimit = 512
)

// Event is the public, desensitized enqueue input. Fields must never carry
// credentials; Title/Summary/Fields are stored as the delivery payload.
type Event struct {
	EventType     string
	WorkspaceID   string
	ApplicationID string
	ClusterID     string
	DedupKey      string
	Title         string
	Summary       string
	Fields        map[string]string
}

// validateEvent enqueues nothing for empty or unknown event types or an
// empty dedup key; trimming keeps the payload bounded.
func validateEvent(ev Event) (Event, error) {
	ev.EventType = strings.TrimSpace(ev.EventType)
	if !knownEvents[ev.EventType] {
		return Event{}, invalid("未知事件名: " + ev.EventType)
	}
	ev.DedupKey = strings.TrimSpace(ev.DedupKey)
	if ev.DedupKey == "" || len(ev.DedupKey) > dedupKeyLimit {
		return Event{}, invalid("dedup_key 不能为空且不能超过 " + strconv.Itoa(dedupKeyLimit) + " 字符")
	}
	ev.Title = truncateRunes(strings.TrimSpace(ev.Title), 200)
	ev.Summary = truncateRunes(strings.TrimSpace(ev.Summary), 1000)
	if ev.Fields == nil {
		ev.Fields = map[string]string{}
	}
	return ev, nil
}

// truncateRunes bounds a string by rune count without splitting one.
func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// optionalID converts a decimal ID string into the nullable BIGINT column
// value; an empty string stores SQL NULL.
func optionalID(value string) *int64 {
	if !store.ValidID(value) {
		return nil
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

// subscribesToWorkspace reports whether the channel's scope covers one event
// workspace: ALL_WORKSPACES covers everything, SELECTED_WORKSPACES only the
// listed IDs (an event without a workspace never matches a selected scope).
func subscribesToWorkspace(record channelRecord, workspaceID string) bool {
	if record.ScopeMode == ScopeAll {
		return true
	}
	if workspaceID == "" {
		return false
	}
	for _, id := range record.WorkspaceIDs {
		if id == workspaceID {
			return true
		}
	}
	return false
}

// EnqueueInTx inserts one PENDING delivery per enabled channel that
// subscribes to the event, inside the caller's transaction (the outbox
// pattern: the event and its deliveries commit atomically). The per-channel
// dedup key makes retries and re-renders idempotent. Channels are read
// without their encrypted config so enqueueing needs no decryption keys.
func EnqueueInTx(tx *gorm.DB, ev Event) error {
	if tx == nil {
		return errors.New("notification: EnqueueInTx 需要数据库事务")
	}
	event, err := validateEvent(ev)
	if err != nil {
		return err
	}
	var channels []channelRecord
	if err := tx.Model(&channelRecord{}).
		Select("id", "channel_type", "enabled", "scope_mode", "events", "workspace_ids").
		Where("enabled = ?", true).
		Order("id ASC").Find(&channels).Error; err != nil {
		return err
	}
	rows := make([]deliveryRecord, 0, len(channels))
	for _, channel := range channels {
		subscribed := false
		for _, subscribedEvent := range channel.Events {
			if subscribedEvent == event.EventType {
				subscribed = true
				break
			}
		}
		if !subscribed {
			continue
		}
		if !subscribesToWorkspace(channel, event.WorkspaceID) {
			continue
		}
		rows = append(rows, deliveryRecord{
			ChannelID:     channel.ID,
			EventType:     event.EventType,
			WorkspaceID:   optionalID(event.WorkspaceID),
			ApplicationID: optionalID(event.ApplicationID),
			ClusterID:     optionalID(event.ClusterID),
			DedupKey:      event.DedupKey,
			Payload: map[string]any{
				"event":   event.EventType,
				"title":   event.Title,
				"summary": event.Summary,
				"fields":  event.Fields,
			},
			State:         StatePending,
			NextAttemptAt: time.Now(),
		})
	}
	if len(rows) == 0 {
		return nil
	}
	// ON CONFLICT (channel_id, dedup_key) DO NOTHING: retries and re-renders
	// never duplicate. GORM renders INSERT IGNORE on MySQL, same semantics.
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
		return conflicting(err)
	}
	return nil
}

// claimedDelivery is one lease taken by DispatchBatch.
type claimedDelivery struct {
	record deliveryRecord
	token  string
}

// DispatchBatch claims and attempts up to batchSize due deliveries. The
// claim runs in a short transaction committed BEFORE any network I/O; each
// send is preceded by a fresh channel re-check and followed by a
// fencing-token-guarded finalize, so a stale worker cannot overwrite a row
// that was reclaimed after its lease expired. Returns the number of
// deliveries processed.
func (s *Service) DispatchBatch(ctx context.Context, instanceID string, batchSize int) (int, error) {
	if instanceID == "" {
		return 0, errors.New("notification: DispatchBatch 需要 instanceID")
	}
	if batchSize < 1 {
		batchSize = defaultBatchSize
	}
	if batchSize > maxBatchSize {
		batchSize = maxBatchSize
	}
	claimed, err := s.claimDeliveries(ctx, instanceID, batchSize)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, delivery := range claimed {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		s.processClaimed(ctx, delivery)
		processed++
	}
	return processed, nil
}

// claimDeliveries runs the short claim transaction: reclaim expired SENDING
// leases, then claim due PENDING rows with FOR UPDATE SKIP LOCKED so
// concurrent replicas never double-claim. PG/MySQL 8 compatible syntax; the
// transaction commits before any send starts.
func (s *Service) claimDeliveries(ctx context.Context, instanceID string, batchSize int) ([]claimedDelivery, error) {
	var claimed []claimedDelivery
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		// Reclaim crashed leases first so they compete fairly with fresh
		// work in the same batch.
		if err := tx.Exec(
			"UPDATE notification_deliveries SET state = ?, claimed_by = '', claim_token = '', claim_expires_at = NULL, updated_at = ? "+
				"WHERE state = ? AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?",
			StatePending, now, StateSending, now).Error; err != nil {
			return err
		}
		// PG-specific: FOR UPDATE SKIP LOCKED lets concurrent replicas scan
		// the due queue without blocking each other.
		// MySQL alternative: SELECT id … FOR UPDATE SKIP LOCKED (supported
		// since MySQL 8.0) followed by the same UPDATE.
		var ids []int64
		if err := tx.Raw(
			"SELECT id FROM notification_deliveries WHERE state = ? AND next_attempt_at <= ? ORDER BY id ASC LIMIT ? FOR UPDATE SKIP LOCKED",
			StatePending, now, batchSize).Scan(&ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			token := randomClaimToken()
			expires := now.Add(leaseTTL)
			result := tx.Model(&deliveryRecord{}).Where("id = ?", id).Updates(map[string]any{
				"state": StateSending, "claimed_by": instanceID, "claim_token": token,
				"claim_expires_at": expires, "updated_at": now,
			})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				claimed = append(claimed, claimedDelivery{record: deliveryRecord{ID: id}, token: token})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// processClaimed re-checks the subscription, performs the guarded send and
// finalizes with the fencing token. Any finalization conflict (rows affected
// 0) means the lease was reclaimed mid-flight and is silently dropped.
func (s *Service) processClaimed(ctx context.Context, delivery claimedDelivery) {
	channelType, configJSON, payload, failureReason, permanent := s.recheckClaimedDelivery(ctx, delivery)
	if failureReason != "" {
		if permanent {
			// The subscription is gone (channel deleted/disabled/unscoped) —
			// the message can never become deliverable: finalize as FAILED
			// without sending and without burning retries.
			s.abandonClaimed(ctx, delivery, failureReason)
			return
		}
		// Transient check failure (e.g. database hiccup): retry with backoff.
		s.finalize(ctx, delivery, false, failureReason)
		return
	}
	message := payloadToMessage(payload)
	now := time.Now()
	result := s.db.WithContext(ctx).Model(&deliveryRecord{}).
		Where("id = ? AND state = ? AND claim_token = ? AND claim_expires_at > ?", delivery.record.ID, StateSending, delivery.token, now).
		Update("claim_expires_at", now.Add(leaseTTL))
	if result.Error != nil || result.RowsAffected != 1 {
		return
	}
	sendErr := s.sendNow(ctx, channelType, configJSON, message)
	if sendErr != nil {
		s.finalize(ctx, delivery, false, sanitizeSendError(sendErr))
		return
	}
	s.finalize(ctx, delivery, true, "")
}

// abandonClaimed marks one claimed delivery FAILED under the fencing token
// without counting an attempt: the subscription check proved the message can
// never be delivered, so retries would be pointless. The conditional UPDATE
// keeps the fence: a worker whose lease was reclaimed cannot touch the row.
func (s *Service) abandonClaimed(ctx context.Context, delivery claimedDelivery, sanitizedReason string) {
	_ = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"state": StateFailed, "last_error": sanitizedReason,
			"claimed_by": "", "claim_token": "", "claim_expires_at": nil,
			"updated_at": time.Now(),
		}
		tx.Model(&deliveryRecord{}).
			Where("id = ? AND state = ? AND claim_token = ?", delivery.record.ID, StateSending, delivery.token).
			Updates(updates)
		return nil
	})
}

// recheckClaimedDelivery re-reads the channel from the database and verifies
// it still exists, is enabled, still subscribes to the event type and still
// matches the delivery's workspace scope. It returns the fresh channel type,
// the decrypted config and the stored payload; a non-empty failureReason
// blocks the send, with permanent=true meaning the subscription is gone
// (never retryable) and permanent=false a transient error (retryable).
func (s *Service) recheckClaimedDelivery(ctx context.Context, delivery claimedDelivery) (string, string, map[string]any, string, bool) {
	var reason string
	var permanent bool
	var record channelRecord
	var payload map[string]any
	var configJSON string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var outbox deliveryRecord
		if err := tx.First(&outbox, "id = ?", delivery.record.ID).Error; err != nil {
			reason = "投递记录已被删除"
			permanent = true
			return nil
		}
		if err := tx.First(&record, "id = ?", outbox.ChannelID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				reason = "渠道已被删除"
				permanent = true
				return nil
			}
			return err
		}
		if !record.Enabled {
			reason = "渠道已被禁用"
			permanent = true
			return nil
		}
		subscribed := false
		for _, event := range record.Events {
			if event == outbox.EventType {
				subscribed = true
				break
			}
		}
		if !subscribed {
			reason = "渠道已退订该事件"
			permanent = true
			return nil
		}
		workspaceID := ""
		if outbox.WorkspaceID != nil {
			workspaceID = strconv.FormatInt(*outbox.WorkspaceID, 10)
		}
		if !subscribesToWorkspace(record, workspaceID) {
			reason = "渠道作用域已不包含该工作空间"
			permanent = true
			return nil
		}
		if len(record.EncryptedConfig) == 0 {
			reason = "渠道配置缺失"
			permanent = true
			return nil
		}
		plain, err := s.box.DecryptField(record.EncryptedConfig, record.EncryptionIdentity("encrypted_config"))
		if err != nil {
			reason = "渠道配置不可读"
			permanent = true
			return nil
		}
		payload = outbox.Payload
		configJSON = string(plain)
		return nil
	})
	if err != nil {
		return "", "", nil, "发送前检查失败（数据库错误）", false
	}
	if reason != "" {
		return "", "", nil, reason, permanent
	}
	return record.ChannelType, configJSON, payload, "", false
}

// payloadToMessage restores the public render input from the stored
// payload; unknown shapes degrade to an empty message instead of failing.
func payloadToMessage(payload map[string]any) deliveryMessage {
	message := deliveryMessage{Fields: map[string]string{}}
	if payload == nil {
		return message
	}
	if value, ok := payload["event"].(string); ok {
		message.EventType = value
	}
	if value, ok := payload["title"].(string); ok {
		message.Title = value
	}
	if value, ok := payload["summary"].(string); ok {
		message.Summary = value
	}
	if value, ok := payload["fields"].(map[string]any); ok {
		for key, field := range value {
			if text, ok := field.(string); ok {
				message.Fields[key] = text
			}
		}
	}
	return message
}

// finalize conditionally completes one claimed delivery: the UPDATE only
// matches while the row is still SENDING under our fencing claim token, so
// a worker whose lease expired and was reclaimed by another replica can no
// longer overwrite the row. Success marks SUCCEEDED; failure increments the
// attempt count and reschedules with backoff or gives up as FAILED.
func (s *Service) finalize(ctx context.Context, delivery claimedDelivery, ok bool, sanitizedReason string) {
	_ = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		clearClaims := map[string]any{
			"claimed_by": "", "claim_token": "", "claim_expires_at": nil, "updated_at": now,
		}
		if ok {
			success := map[string]any{
				"state": StateSucceeded, "sent_at": now, "last_error": "",
			}
			for key, value := range clearClaims {
				success[key] = value
			}
			tx.Model(&deliveryRecord{}).
				Where("id = ? AND state = ? AND claim_token = ?", delivery.record.ID, StateSending, delivery.token).
				Updates(success)
			return nil
		}
		// Re-read under the fence: attempt decisions need the current row.
		var record deliveryRecord
		if err := tx.First(&record, "id = ?", delivery.record.ID).Error; err != nil {
			return nil // row vanished; nothing to finalize
		}
		attempts := record.AttemptCount + 1
		if attempts >= maxAttempts {
			failure := map[string]any{
				"state": StateFailed, "attempt_count": attempts, "last_error": sanitizedReason,
			}
			for key, value := range clearClaims {
				failure[key] = value
			}
			tx.Model(&deliveryRecord{}).
				Where("id = ? AND state = ? AND claim_token = ?", delivery.record.ID, StateSending, delivery.token).
				Updates(failure)
			return nil
		}
		backoff := firstRetryBackoff
		if attempts >= 2 {
			backoff = secondRetryBackoff
		}
		retry := map[string]any{
			"state": StatePending, "attempt_count": attempts,
			"next_attempt_at": now.Add(backoff), "last_error": sanitizedReason,
		}
		for key, value := range clearClaims {
			retry[key] = value
		}
		tx.Model(&deliveryRecord{}).
			Where("id = ? AND state = ? AND claim_token = ?", delivery.record.ID, StateSending, delivery.token).
			Updates(retry)
		return nil
	})
}

// RemoveWorkspaceSubscriptionsInTx removes one workspace from every
// SELECTED_WORKSPACES subscription, inside the caller's transaction. The
// mode stays SELECTED_WORKSPACES even when the list becomes empty — the
// mode never flips automatically — and revision bumps so clients holding
// cached views re-read. Affected channel rows are locked in ascending ID
// order; channels that never referenced the workspace keep their revision.
// Exported for the workspace archive flow (Wave 1B).
func (s *Service) RemoveWorkspaceSubscriptionsInTx(tx *gorm.DB, workspaceID string) error {
	if tx == nil {
		return errors.New("notification: RemoveWorkspaceSubscriptionsInTx 需要数据库事务")
	}
	if !store.ValidID(workspaceID) {
		return invalid("工作空间 ID 无效")
	}
	// Lock affected rows in ascending ID order (consistent with the create/
	// update lock order) without touching the encrypted config column.
	var records []channelRecord
	if err := tx.Model(&channelRecord{}).
		Select("id", "scope_mode", "workspace_ids", "revision").
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("scope_mode = ?", ScopeSelected).
		Order("id ASC").Find(&records).Error; err != nil {
		return err
	}
	for _, record := range records {
		found := false
		remaining := make([]string, 0, len(record.WorkspaceIDs))
		for _, id := range record.WorkspaceIDs {
			if id == workspaceID {
				found = true
				continue
			}
			remaining = append(remaining, id)
		}
		if !found {
			continue
		}
		result := tx.Model(&channelRecord{}).Where("id = ?", record.ID).Updates(map[string]any{
			"workspace_ids": mustJSON(channelWorkspaceIDList(remaining)),
			"revision":      gorm.Expr("revision + 1"),
		})
		if result.Error != nil {
			return result.Error
		}
	}
	return nil
}

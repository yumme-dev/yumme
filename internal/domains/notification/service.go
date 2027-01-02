package notification

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Service manages notification channels and the delivery outbox. All reads
// and writes are global-administration only; authorization, audit facts and
// actor bookkeeping run inside access.Do's single transaction.
type Service struct {
	db     *gorm.DB
	access *authorization.Access
	box    *security.SecretBox
	policy *netguard.Policy
	clock  func() time.Time

	// smtpTrust optionally adds in-memory root CAs to SMTP TLS configs. It
	// stays nil in production (system roots only) and exists solely for
	// package tests to trust the self-signed certificates of in-process
	// fake SMTP servers.
	smtpTrust *x509.CertPool
}

// NewService wires the notification domain. A nil netPolicy falls back to
// the fail-closed netguard default (public HTTPS only, mandatory SMTP TLS).
func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox, netPolicy *netguard.Policy) *Service {
	if netPolicy == nil {
		netPolicy = netguard.NewPolicy(nil)
	}
	return &Service{db: db, access: access, box: box, policy: netPolicy, clock: time.Now}
}

func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }

func missing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}

func conflicting(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return authorization.ErrConflict
	}
	return err
}

// parseChannelID accepts only the canonical decimal form of a positive ID.
func parseChannelID(value string) int64 {
	if !store.ValidID(value) {
		return 0
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// validateName keeps channel names bounded and free of control characters.
func validateName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return "", invalid("名称需要 1～100 字符")
	}
	for _, r := range name {
		if r == '\n' || r == '\r' || r == '\t' {
			return "", invalid("名称不能包含控制字符")
		}
	}
	return name, nil
}

// lockWorkspacesForScope locks the referenced workspace rows in ascending ID
// order and verifies every one exists and is still ACTIVE before any
// notification_channels row is written. PG/MySQL 8 compatible: plain
// SELECT … FOR UPDATE; the caller owns the transaction.
func lockWorkspacesForScope(tx *gorm.DB, workspaceIDs []string) error {
	if len(workspaceIDs) == 0 {
		return nil
	}
	type workspaceRow struct {
		ID     string
		Status string
	}
	var rows []workspaceRow
	if err := tx.Raw("SELECT id, status FROM workspaces WHERE id IN ? ORDER BY id ASC FOR UPDATE", sliceOfInt64(workspaceIDs)).Scan(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(workspaceIDs) {
		return invalid("引用的工作空间不存在")
	}
	statuses := make(map[string]string, len(rows))
	for _, row := range rows {
		statuses[row.ID] = row.Status
	}
	for _, id := range workspaceIDs {
		if statuses[id] != "ACTIVE" {
			return invalid("引用的工作空间不是 ACTIVE 状态")
		}
	}
	return nil
}

// sliceOfInt64 converts validated decimal ID strings for the IN clause.
func sliceOfInt64(ids []string) []int64 {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		value, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, value)
	}
	return out
}

// ListChannels returns every channel ordered by ID; instance-admin read only.
// Configs are decrypted only to render the masked summary and never returned.
func (s *Service) ListChannels(ctx context.Context, p authorization.Principal) ([]ChannelView, error) {
	result := []ChannelView{}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var records []channelRecord
		if err := tx.Order("id ASC").Find(&records).Error; err != nil {
			return err
		}
		for _, record := range records {
			result = append(result, channelView(record, s.maskedSummary(record)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetChannel returns one channel view; the config stays masked.
func (s *Service) GetChannel(ctx context.Context, p authorization.Principal, channelID string) (ChannelView, error) {
	id := parseChannelID(channelID)
	if id == 0 {
		return ChannelView{}, authorization.ErrNotFound
	}
	var result ChannelView
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var record channelRecord
		if err := tx.First(&record, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		result = channelView(record, s.maskedSummary(record))
		return nil
	})
	if err != nil {
		return ChannelView{}, err
	}
	return result, nil
}

// maskedSummary decrypts the stored ciphertext to render its masked
// summary; undecryptable ciphertext degrades to a fixed label instead of
// leaking.
func (s *Service) maskedSummary(record channelRecord) string {
	plain, err := s.box.DecryptField(record.EncryptedConfig, record.EncryptionIdentity("encrypted_config"))
	if err != nil {
		return "配置不可读"
	}
	return configSummary(record.ChannelType, string(plain))
}

// CreateChannel registers one channel; the full config is validated and
// encrypted inside the transaction. When the scope selects workspaces, the
// referenced rows are locked and verified ACTIVE before the insert.
func (s *Service) CreateChannel(ctx context.Context, p authorization.Principal, input CreateChannelInput) (ChannelView, error) {
	name, err := validateName(input.Name)
	if err != nil {
		return ChannelView{}, err
	}
	if !channelTypes[input.ChannelType] {
		return ChannelView{}, invalid("不支持的渠道类型")
	}
	scopeMode, workspaceIDs, err := validateChannelScope(input.ScopeMode, input.WorkspaceIDs)
	if err != nil {
		return ChannelView{}, err
	}
	events, err := validateChannelEvents(input.Events)
	if err != nil {
		return ChannelView{}, err
	}
	configJSON, _, err := validateConfig(input.ChannelType, input.ConfigJSON, s.policy)
	if err != nil {
		return ChannelView{}, err
	}
	var result ChannelView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := lockWorkspacesForScope(tx, workspaceIDs); err != nil {
			return err
		}
		id, err := store.NextID(tx, "notification_channels")
		if err != nil {
			return err
		}
		numericID, _ := strconv.ParseInt(id, 10, 64)
		encrypted, err := s.box.EncryptField([]byte(configJSON), (&channelRecord{ID: numericID}).EncryptionIdentity("encrypted_config"))
		if err != nil {
			return err
		}
		record := channelRecord{
			ID: numericID, Name: name, ChannelType: input.ChannelType, Enabled: input.Enabled,
			ScopeMode: scopeMode, Events: events, WorkspaceIDs: workspaceIDs,
			EncryptedConfig: encrypted, Revision: 1,
		}
		if err := tx.Create(&record).Error; err != nil {
			return conflicting(err)
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "notification.channel.create", "notification_channel", id, nil, nil, map[string]any{"channel_type": input.ChannelType}); err != nil {
			return err
		}
		result = channelView(record, configSummary(input.ChannelType, configJSON))
		return nil
	})
	if err != nil {
		return ChannelView{}, err
	}
	return result, nil
}

// UpdateChannel replaces the editable fields with an optimistic revision
// lock. An empty ConfigJSON keeps the stored configuration; a non-empty one
// replaces it wholesale, and a changed destination must come with fresh
// credentials instead of silently reusing the stored ones.
func (s *Service) UpdateChannel(ctx context.Context, p authorization.Principal, channelID string, input UpdateChannelInput) (ChannelView, error) {
	id := parseChannelID(channelID)
	if id == 0 {
		return ChannelView{}, authorization.ErrNotFound
	}
	if input.ExpectedRevision < 1 {
		return ChannelView{}, invalid("缺少乐观锁版本号")
	}
	name, err := validateName(input.Name)
	if err != nil {
		return ChannelView{}, err
	}
	scopeMode, workspaceIDs, err := validateChannelScope(input.ScopeMode, input.WorkspaceIDs)
	if err != nil {
		return ChannelView{}, err
	}
	events, err := validateChannelEvents(input.Events)
	if err != nil {
		return ChannelView{}, err
	}
	newConfigJSONRaw := ""
	if strings.TrimSpace(input.ConfigJSON) != "" {
		newConfigJSONRaw = input.ConfigJSON
	}
	var result ChannelView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Lock order (workspaces → notification_channels) matches
		// CreateChannel and the workspace archive flow to avoid AB-BA
		// deadlocks with concurrent archive operations.
		if err := lockWorkspacesForScope(tx, workspaceIDs); err != nil {
			return err
		}
		var record channelRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&record, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if record.Revision != input.ExpectedRevision {
			return authorization.ErrConflict
		}
		oldConfigJSON := ""
		if len(record.EncryptedConfig) > 0 {
			plain, err := s.box.DecryptField(record.EncryptedConfig, record.EncryptionIdentity("encrypted_config"))
			if err != nil {
				return err
			}
			oldConfigJSON = string(plain)
		}
		newConfigJSON := ""
		if newConfigJSONRaw != "" {
			// Config validation needs the stored channel type, which is only
			// known after the locked read, so it runs inside the transaction.
			merged, err := preserveSameDestinationSecret(record.ChannelType, oldConfigJSON, newConfigJSONRaw)
			if err != nil {
				return err
			}
			canonical, _, err := validateConfig(record.ChannelType, merged, s.policy)
			if err != nil {
				return err
			}
			newConfigJSON = canonical
			if err := destinationChangedRequiresSecrets(record.ChannelType, oldConfigJSON, newConfigJSON); err != nil {
				return err
			}
		}
		updates := map[string]any{
			"name": name, "enabled": input.Enabled, "scope_mode": scopeMode,
			"events":        mustJSON(channelEventList(events)),
			"workspace_ids": mustJSON(channelWorkspaceIDList(workspaceIDs)),
			"revision":      gorm.Expr("revision + 1"),
		}
		updated := tx.Model(&channelRecord{}).Where("id = ? AND revision = ?", id, input.ExpectedRevision).Updates(updates)
		if updated.Error != nil {
			// A rename colliding with an existing channel name surfaces as a
			// conflict, not a raw database error.
			return conflicting(updated.Error)
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if newConfigJSON != "" {
			encrypted, err := s.box.EncryptField([]byte(newConfigJSON), record.EncryptionIdentity("encrypted_config"))
			if err != nil {
				return err
			}
			if err := tx.Model(&channelRecord{ID: id, EncryptedConfig: encrypted}).Select("EncryptedConfig").Updates(&channelRecord{ID: id, EncryptedConfig: encrypted}).Error; err != nil {
				return err
			}
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "notification.channel.update", "notification_channel", strconv.FormatInt(id, 10), nil, nil, map[string]any{"channel_type": record.ChannelType, "config_replaced": newConfigJSON != ""}); err != nil {
			return err
		}
		var fresh channelRecord
		if err := tx.Model(&channelRecord{}).Select("id", "name", "channel_type", "enabled", "scope_mode", "events", "workspace_ids", "revision", "created_at", "updated_at").First(&fresh, "id = ?", id).Error; err != nil {
			return err
		}
		summary := configSummary(record.ChannelType, oldConfigJSON)
		if newConfigJSONRaw != "" {
			summary = configSummary(record.ChannelType, newConfigJSON)
		}
		result = channelView(fresh, summary)
		return nil
	})
	if err != nil {
		return ChannelView{}, err
	}
	return result, nil
}

// DeleteChannel removes a channel and its subscriptions; delivery history
// rows are kept for audit traceability.
func (s *Service) DeleteChannel(ctx context.Context, p authorization.Principal, channelID string) error {
	id := parseChannelID(channelID)
	if id == 0 {
		return authorization.ErrNotFound
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var record channelRecord
		if err := tx.Model(&channelRecord{}).Select("id", "channel_type").Clauses(clause.Locking{Strength: "UPDATE"}).First(&record, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if err := tx.Delete(&channelRecord{}, "id = ?", id).Error; err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "notification.channel.delete", "notification_channel", strconv.FormatInt(id, 10), nil, nil, map[string]any{"channel_type": record.ChannelType})
	})
}

// TestChannel performs one real guarded send through the saved channel or an
// unsaved draft config, so admins can verify reachability before persisting.
// Authorization runs first in a short transaction, the outbound send runs
// OUTSIDE any database transaction, and the audit fact is written in a
// second short transaction afterwards — a DB connection is never held across
// network I/O and a non-admin never triggers an outbound request.
func (s *Service) TestChannel(ctx context.Context, p authorization.Principal, channelID, channelType, configJSON string, expectedRevision int64) (TestResult, error) {
	now := time.Now().UTC()
	result := TestResult{OK: false, TestedAt: now}

	if channelID != "" {
		id := parseChannelID(channelID)
		if id == 0 {
			return result, authorization.ErrNotFound
		}
		channelTypeStored, configJSONStored, err := s.loadChannelForTest(ctx, p, id, expectedRevision)
		if err != nil {
			return result, err
		}
		sendErr := s.sendNow(ctx, channelTypeStored, configJSONStored, testMessage())
		return s.finishTestChannel(ctx, p, channelID, channelTypeStored, sendErr, now)
	}

	// Draft path: authorize FIRST (its own short transaction) so a non-admin
	// can never trigger the outbound request below.
	if err := s.requireInstanceOnce(ctx, p); err != nil {
		return result, err
	}
	if strings.TrimSpace(configJSON) == "" {
		return result, invalid("草稿测试需要提供 config_json")
	}
	if !channelTypes[channelType] {
		return result, invalid("不支持的渠道类型")
	}
	// Draft test validates structure here and delegates SSRF enforcement to
	// sendNow so blocked drafts return ok=false with a sanitized netguard reason.
	validated, _, err := validateConfigStructural(channelType, configJSON)
	if err != nil {
		return result, err
	}
	sendErr := s.sendNow(ctx, channelType, validated, testMessage())
	return s.finishTestChannel(ctx, p, "", channelType, sendErr, now)
}

// loadChannelForTest authorizes, loads and decrypts one channel for a test
// send inside a short transaction that fully closes before the caller
// performs any network I/O.
func (s *Service) loadChannelForTest(ctx context.Context, p authorization.Principal, id int64, expectedRevision int64) (string, string, error) {
	var channelType, configJSON string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var record channelRecord
		if err := tx.First(&record, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if expectedRevision > 0 && record.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		if len(record.EncryptedConfig) == 0 {
			return errors.New("渠道配置缺失")
		}
		plain, err := s.box.DecryptField(record.EncryptedConfig, record.EncryptionIdentity("encrypted_config"))
		if err != nil {
			return err
		}
		channelType = record.ChannelType
		configJSON = string(plain)
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return channelType, configJSON, nil
}

// requireInstanceOnce enforces the instance-admin boundary in its own short
// transaction.
func (s *Service) requireInstanceOnce(ctx context.Context, p authorization.Principal) error {
	return s.access.Do(ctx, p, false, func(_ *gorm.DB, current authorization.Principal) error {
		return s.access.RequireInstance(current)
	})
}

// finishTestChannel records the test audit in a second short transaction and
// renders the public result; the send itself has already completed (or
// failed) outside any transaction.
func (s *Service) finishTestChannel(ctx context.Context, p authorization.Principal, channelID, channelType string, sendErr error, now time.Time) (TestResult, error) {
	if sendErr == nil {
		if err := s.recordTestAudit(ctx, p, channelID, channelType, true, ""); err != nil {
			return TestResult{OK: false, TestedAt: now}, err
		}
		return TestResult{OK: true, Message: "测试消息已发送", TestedAt: now}, nil
	}
	reason := sanitizeSendError(sendErr)
	if err := s.recordTestAudit(ctx, p, channelID, channelType, false, reason); err != nil {
		return TestResult{OK: false, TestedAt: now}, err
	}
	return TestResult{OK: false, Message: "测试发送失败: " + reason, TestedAt: now}, nil
}

// recordTestAudit writes the notification.channel.test audit fact in its own
// transaction; the metadata carries no config or secrets.
func (s *Service) recordTestAudit(ctx context.Context, p authorization.Principal, channelID, channelType string, ok bool, reason string) error {
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		metadata := map[string]any{"ok": ok, "channel_type": channelType}
		// Draft tests have no channel row yet; the audit fact keeps the stable
		// "draft" object label because object_id must be non-empty.
		objectID := channelID
		if objectID == "" {
			objectID = "draft"
		}
		if reason != "" {
			metadata["reason"] = reason
		}
		return audit.RecordWithMetadata(tx, current.UserID, "notification.channel.test", "notification_channel", objectID, nil, nil, metadata)
	})
}

// ListDeliveries pages delivery history newest first, optionally filtered by
// channel; instance-admin read only.
func (s *Service) ListDeliveries(ctx context.Context, p authorization.Principal, channelID string, limit int, cursor string) (DeliveryPage, error) {
	result := DeliveryPage{Items: []DeliveryView{}}
	id := int64(0)
	if channelID != "" {
		id = parseChannelID(channelID)
		if id == 0 {
			return result, authorization.ErrNotFound
		}
	}
	scope := "notification-deliveries"
	if id != 0 {
		scope += ":" + strconv.FormatInt(id, 10)
	}
	bound, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		query := tx.Model(&deliveryRecord{})
		if id != 0 {
			query = query.Where("channel_id = ?", id)
		}
		if after != "" {
			// Descending cursor: the next page continues strictly below
			// the last returned id (no offset scans).
			query = query.Where("id < ?", after)
		}
		var records []deliveryRecord
		if err := query.Order("id DESC").Limit(bound + 1).Find(&records).Error; err != nil {
			return err
		}
		if len(records) > bound {
			result.NextCursor = store.NextCursor(scope, strconv.FormatInt(records[bound-1].ID, 10))
			records = records[:bound]
		}
		for _, record := range records {
			result.Items = append(result.Items, deliveryView(record))
		}
		return nil
	})
	if err != nil {
		return DeliveryPage{}, err
	}
	return result, nil
}

// mustJSON marshals a small in-memory value that cannot fail.
func mustJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// randomClaimToken returns a fresh fencing token for one delivery lease.
func randomClaimToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand never fails on supported platforms; fall back to a
		// timestamp-derived token rather than an empty one.
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buf)
}

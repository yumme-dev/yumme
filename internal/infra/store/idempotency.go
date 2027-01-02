package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// DefaultIdempotencyTTL bounds how long an idempotency key keeps answering
// lookups when the caller does not pass an explicit TTL.
const DefaultIdempotencyTTL = 24 * time.Hour

// ErrIdempotencyConflict reports that the same idempotency key was already
// used with a different request payload; callers must reject the request
// instead of returning the stored result.
var ErrIdempotencyConflict = errors.New("idempotency key already used with different request payload")

// idempotencyFingerprintRe matches the SHA-256 hex digest format enforced by
// the idempotency_keys.fingerprint CHECK.
var idempotencyFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// instanceWorkspaceID maps the empty workspace to the instance-level sentinel
// "0" so the unique business key stays deterministic without NULL ambiguity
// (uk_idempotency_keys_business_key, idempotency_keys.workspace_id >= 0).
func instanceWorkspaceID(workspaceID string) string {
	if workspaceID == "" {
		return "0"
	}
	return workspaceID
}

// ValidIdempotencyKey enforces the byte limit before any request is accepted.
func ValidIdempotencyKey(key string) bool {
	return len(key) > 0 && len(key) <= 128 && utf8.ValidString(key) && key == strings.TrimSpace(key) && !strings.ContainsAny(key, "\x00\r\n")
}

// validateIdempotencyIdentity checks the business-key parts against the
// column CHECKs so callers get a precise error instead of a database failure:
// the empty workspace normalizes to the instance-level sentinel "0", other
// workspaces/actors/result ids must be positive BIGINT decimals, the key must
// fit key CHECK (1..128 bytes), and the fingerprint must be a SHA-256 hex
// digest.
func validateIdempotencyIdentity(workspaceID, actorID, action, key, fingerprint, resultID string) error {
	if workspaceID != "" && workspaceID != "0" && !ValidID(workspaceID) {
		return fmt.Errorf("idempotency workspace id %q is invalid", workspaceID)
	}
	if !ValidID(actorID) {
		return fmt.Errorf("idempotency actor id %q is invalid", actorID)
	}
	if action == "" {
		return errors.New("idempotency action is required")
	}
	if !ValidIdempotencyKey(key) {
		return fmt.Errorf("idempotency key %q must be 1..128 trimmed UTF-8 bytes without control characters", key)
	}
	if !idempotencyFingerprintRe.MatchString(fingerprint) {
		return fmt.Errorf("idempotency fingerprint %q must be a 64-character lowercase hex digest", fingerprint)
	}
	if !ValidID(resultID) {
		return fmt.Errorf("idempotency result id %q is invalid", resultID)
	}
	return nil
}

// idempotencyBusinessKeyQuery builds the shared unique business-key predicate
// (workspace_id, actor_id, action, key). Struct conditions quote every column
// with the active dialect, which also protects the reserved-ish key column.
func idempotencyBusinessKeyQuery(tx *gorm.DB, workspaceID, actorID, action, key string) *gorm.DB {
	return tx.Where(&model.IdempotencyKey{
		WorkspaceID: instanceWorkspaceID(workspaceID),
		ActorID:     actorID,
		Action:      action,
		Key:         key,
	})
}

// LookupIdempotencyKey resolves an idempotency key inside the caller's write
// transaction. It returns the stored result id and true when the same payload
// (same fingerprint) was already recorded, false when no usable row exists,
// and ErrIdempotencyConflict when the key was recorded with a different
// payload. Rows whose TTL already elapsed are treated as absent and deleted in
// the same transaction, so re-recording cannot collide with the unique
// business key before the background prune job reaches the row.
func LookupIdempotencyKey(tx *gorm.DB, workspaceID, actorID, action, key, fingerprint string) (string, bool, error) {
	return lookupIdempotencyKey(tx, workspaceID, actorID, action, key, fingerprint, true)
}

// LookupIdempotencyKeyReadOnly resolves an idempotency key without deleting
// expired rows, preserving zero-write behavior for read-only phases.
func LookupIdempotencyKeyReadOnly(tx *gorm.DB, workspaceID, actorID, action, key, fingerprint string) (string, bool, error) {
	return lookupIdempotencyKey(tx, workspaceID, actorID, action, key, fingerprint, false)
}

func lookupIdempotencyKey(tx *gorm.DB, workspaceID, actorID, action, key, fingerprint string, deleteExpired bool) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("idempotency lookup requires a transaction")
	}
	if err := validateIdempotencyIdentity(workspaceID, actorID, action, key, fingerprint, "1"); err != nil {
		return "", false, err
	}
	var row model.IdempotencyKey
	err := idempotencyBusinessKeyQuery(tx, workspaceID, actorID, action, key).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !row.ExpiresAt.After(time.Now()) {
		if deleteExpired {
			if err := tx.Delete(&model.IdempotencyKey{}, row.ID).Error; err != nil {
				return "", false, err
			}
		}
		return "", false, nil
	}
	if row.Fingerprint != fingerprint {
		return "", false, fmt.Errorf("%w: action %q key %q", ErrIdempotencyConflict, action, key)
	}
	return row.ResultID, true, nil
}

// RecordIdempotencyKey registers the result of a business mutation under an
// idempotency key in the caller's write transaction; the row commits atomically
// with the mutation it deduplicates. ttl <= 0 falls back to
// DefaultIdempotencyTTL. Any expired row sharing the business key is deleted
// first so a key can be reused after its TTL without waiting for the prune job.
func RecordIdempotencyKey(tx *gorm.DB, workspaceID, actorID, action, key, fingerprint, resultID string, ttl time.Duration) error {
	if tx == nil {
		return errors.New("idempotency record requires a transaction")
	}
	if err := validateIdempotencyIdentity(workspaceID, actorID, action, key, fingerprint, resultID); err != nil {
		return err
	}
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	now := time.Now()
	if err := idempotencyBusinessKeyQuery(tx, workspaceID, actorID, action, key).Where("expires_at <= ?", now).Delete(&model.IdempotencyKey{}).Error; err != nil {
		return err
	}
	return tx.Create(&model.IdempotencyKey{
		WorkspaceID: instanceWorkspaceID(workspaceID),
		ActorID:     actorID,
		Action:      action,
		Key:         key,
		Fingerprint: fingerprint,
		ResultID:    resultID,
		ExpiresAt:   now.Add(ttl),
	}).Error
}

// PruneExpiredIdempotencyKeys deletes every idempotency row whose TTL elapsed
// at or before now and returns the number of removed rows. It is called by the
// background cleanup loop with a plain (non-transactional) db handle.
func PruneExpiredIdempotencyKeys(ctx context.Context, db *gorm.DB, now time.Time) (int64, error) {
	if db == nil {
		return 0, errors.New("idempotency prune requires a database handle")
	}
	result := db.WithContext(ctx).Where("expires_at <= ?", now).Delete(&model.IdempotencyKey{})
	return result.RowsAffected, result.Error
}

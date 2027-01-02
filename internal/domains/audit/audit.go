package audit

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// TraceID 返回当前请求的 W3C trace_id，来自入口 OpenTelemetry 已解析/生成的
// span 上下文——响应头 X-Trace-Id 与日志 trace_id 字段同源；无 span 的上下文
// （内部任务等非 HTTP 入口）返回空串。
func TraceID(ctx context.Context) string {
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		return span.TraceID().String()
	}
	return ""
}

// Record writes one audit fact in the caller's transaction with empty
// metadata. It keeps the historical signature; an empty actorID is stored as
// SQL NULL for system and worker events, and metadata defaults to an empty
// JSON object.
func Record(tx *gorm.DB, actorID, action, objectType, objectID string, workspaceID, applicationID *string) error {
	return RecordWithResult(tx, actorID, action, objectType, objectID, "SUCCESS", workspaceID, applicationID, nil)
}

// RecordWithMetadata writes one audit fact with additional public metadata in
// the caller's transaction. The empty actorID becomes SQL NULL (system/worker
// events), and nil metadata defaults to map[string]any{} so the JSONB object
// CHECK always holds. Metadata must not carry passwords, credentials, or raw
// request bodies.
func RecordWithMetadata(tx *gorm.DB, actorID, action, objectType, objectID string, workspaceID, applicationID *string, metadata map[string]any) error {
	return RecordWithResult(tx, actorID, action, objectType, objectID, "SUCCESS", workspaceID, applicationID, metadata)
}

// RecordWithResult writes one audit fact with an explicit result string and
// additional public metadata in the caller's transaction. An empty result
// defaults to "SUCCESS", empty actorID becomes SQL NULL (system/worker events),
// and nil metadata defaults to map[string]any{} so the JSONB object CHECK
// always holds. Metadata must not carry passwords, credentials, or raw request
// bodies.
func RecordWithResult(tx *gorm.DB, actorID, action, objectType, objectID, result string, workspaceID, applicationID *string, metadata map[string]any) error {
	if result == "" {
		result = "SUCCESS"
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	return tx.Create(&model.AuditEvent{
		ActorID: actorID, Action: action, ObjectType: objectType, ObjectID: objectID,
		WorkspaceID: workspaceID, ApplicationID: applicationID, Result: result,
		Metadata: metadata, TraceID: TraceID(tx.Statement.Context),
	}).Error
}

// pruneBatchSize bounds each DELETE statement: pruning millions of expired
// rows must never hold one giant lock/transaction or produce an unbounded WAL
// burst, so the loop removes at most this many rows per statement.
const pruneBatchSize = 1000

// PruneExpired deletes audit events created strictly before the cutoff and
// returns the number of removed rows. Deletion runs in bounded batches of
// pruneBatchSize rows per statement — each an individual autocommit — until a
// batch removes fewer rows than the batch size. Retention (how far back the
// cutoff sits) belongs to the instance retention setting consumed by the
// background cleanup loop, which passes a plain (non-transactional) db handle.
//
// PG-specific: DELETE … WHERE id IN (SELECT … LIMIT n) keeps each statement's
// lock and WAL footprint bounded without re-evaluating created_at per deleted
// row. MySQL alternative: DELETE … WHERE created_at < ? LIMIT n (single-table
// LIMIT DELETE is supported there).
func PruneExpired(ctx context.Context, db *gorm.DB, cutoff time.Time) (int64, error) {
	if db == nil {
		return 0, errors.New("audit prune requires a database handle")
	}
	var removed int64
	for {
		result := db.WithContext(ctx).Exec(
			"DELETE FROM audit_events WHERE id IN (SELECT id FROM audit_events WHERE created_at < ? LIMIT ?)", cutoff, pruneBatchSize)
		if result.Error != nil {
			return removed, result.Error
		}
		removed += result.RowsAffected
		if result.RowsAffected < pruneBatchSize {
			return removed, nil
		}
		// Cooperate with cancellation between bounded batches.
		if err := ctx.Err(); err != nil {
			return removed, err
		}
	}
}

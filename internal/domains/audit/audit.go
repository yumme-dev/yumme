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
	return RecordWithMetadata(tx, actorID, action, objectType, objectID, workspaceID, applicationID, nil)
}

// RecordWithMetadata writes one audit fact with additional public metadata in
// the caller's transaction. The empty actorID becomes SQL NULL (system/worker
// events), and nil metadata defaults to map[string]any{} so the JSONB object
// CHECK always holds. Metadata must not carry passwords, credentials, or raw
// request bodies.
func RecordWithMetadata(tx *gorm.DB, actorID, action, objectType, objectID string, workspaceID, applicationID *string, metadata map[string]any) error {
	if metadata == nil {
		metadata = map[string]any{}
	}
	return tx.Create(&model.AuditEvent{
		ActorID: actorID, Action: action, ObjectType: objectType, ObjectID: objectID,
		WorkspaceID: workspaceID, ApplicationID: applicationID, Result: "SUCCESS",
		Metadata: metadata, TraceID: TraceID(tx.Statement.Context),
	}).Error
}

// PruneExpired deletes audit events created strictly before the cutoff and
// returns the number of removed rows. Retention (how far back the cutoff sits)
// belongs to the instance retention setting consumed by the background cleanup
// loop, which passes a plain (non-transactional) db handle.
func PruneExpired(ctx context.Context, db *gorm.DB, cutoff time.Time) (int64, error) {
	if db == nil {
		return 0, errors.New("audit prune requires a database handle")
	}
	result := db.WithContext(ctx).Where("created_at < ?", cutoff).Delete(&model.AuditEvent{})
	return result.RowsAffected, result.Error
}

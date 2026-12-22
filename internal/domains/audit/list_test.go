package audit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

func TestRecordWithMetadataSystemEventsAndPruneExpired(t *testing.T) {
	db := testkit.OpenDatabase(t)
	ctx := context.Background()
	space := "201"

	// RecordWithMetadata with metadata; legacy Record keeps empty-object metadata.
	if err := audit.RecordWithMetadata(db, "101", "workspace.update", "workspace", space, &space, nil, map[string]any{"slug": "space-a"}); err != nil {
		t.Fatal(err)
	}
	if err := audit.Record(db, "102", "account.token.create", "token", "501", nil, nil); err != nil {
		t.Fatal(err)
	}
	// System event: empty actor and nil metadata must both pass the helper.
	if err := audit.RecordWithMetadata(db, "", "system.prune", "system", "job-1", nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	var systemRow struct {
		ActorID  *string
		Metadata string
	}
	if err := db.Raw("SELECT actor_id, metadata::text FROM audit_events WHERE action = ?", "system.prune").Row().Scan(&systemRow.ActorID, &systemRow.Metadata); err != nil {
		t.Fatal(err)
	}
	if systemRow.ActorID != nil {
		t.Fatalf("system event actor_id must be NULL: %v", *systemRow.ActorID)
	}
	if systemRow.Metadata != "{}" {
		t.Fatalf("nil metadata must store the '{}' object: %s", systemRow.Metadata)
	}

	var withMeta model.AuditEvent
	if err := db.First(&withMeta, "action = ?", "workspace.update").Error; err != nil {
		t.Fatal(err)
	}
	if withMeta.ActorID != "101" || withMeta.Metadata["slug"] != "space-a" {
		t.Fatalf("metadata round trip mismatch: actor=%q metadata=%#v", withMeta.ActorID, withMeta.Metadata)
	}
	var legacy model.AuditEvent
	if err := db.First(&legacy, "action = ?", "account.token.create").Error; err != nil {
		t.Fatal(err)
	}
	if legacy.Metadata == nil || len(legacy.Metadata) != 0 {
		t.Fatalf("Record must default to an empty metadata object: %#v", legacy.Metadata)
	}

	// PruneExpired only removes rows created strictly before the cutoff.
	removed, err := audit.PruneExpired(ctx, db, time.Now().UTC().Add(time.Hour))
	if err != nil || removed != 3 {
		t.Fatalf("prune must remove all 3 rows: removed=%d err=%v", removed, err)
	}
	var count int64
	if err := db.Model(&model.AuditEvent{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("no rows must remain after prune: count=%d err=%v", count, err)
	}

	// A cutoff in the past keeps rows created after it.
	if err := audit.Record(db, "101", "workspace.update", "workspace", space, &space, nil); err != nil {
		t.Fatal(err)
	}
	removed, err = audit.PruneExpired(ctx, db, time.Now().UTC().Add(-time.Hour))
	if err != nil || removed != 0 {
		t.Fatalf("prune must keep rows newer than the cutoff: removed=%d err=%v", removed, err)
	}
}

func TestListAuditEventsScopeAndPagination(t *testing.T) {
	db := testkit.OpenDatabase(t)
	at := time.Now().UTC().Truncate(time.Second)
	space, other := "201", "202"
	fixtures := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "admin", PasswordHash: "hash"},
		&model.User{ID: "103", Username: "member", PasswordHash: "hash"},
		&model.Workspace{ID: space, Slug: "space-a", Name: "space-a"},
		&model.Workspace{ID: other, Slug: "space-b", Name: "space-b"},
		&model.WorkspaceMember{WorkspaceID: space, UserID: "102", Role: model.WorkspaceAdmin},
		&model.WorkspaceMember{WorkspaceID: space, UserID: "103", Role: "member"},
		&model.AuditEvent{ID: "601", WorkspaceID: &space, Action: "workspace.update", ObjectType: "workspace", ObjectID: space, ActorID: "101", Result: "SUCCESS", CreatedAt: at},
		&model.AuditEvent{ID: "602", WorkspaceID: &space, Action: "workspace.update", ObjectType: "workspace", ObjectID: space, ActorID: "101", Result: "SUCCESS", CreatedAt: at},
		&model.AuditEvent{ID: "603", WorkspaceID: &other, Action: "workspace.update", ObjectType: "workspace", ObjectID: other, ActorID: "101", Result: "SUCCESS", CreatedAt: at},
		&model.AuditEvent{ID: "604", Action: "instance.registry.verify", ObjectType: "registry", ObjectID: "1", ActorID: "101", Result: "SUCCESS", CreatedAt: at},
		&model.AuditEvent{ID: "605", WorkspaceID: &space, Action: "instance.allocation.set", ObjectType: "allocation", ObjectID: "1", ActorID: "101", Result: "SUCCESS", CreatedAt: at},
	}
	for _, row := range fixtures {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service := audit.NewService(access)
	ctx := context.Background()
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	admin := authorization.Principal{UserID: "102", AuthVersion: 1}
	member := authorization.Principal{UserID: "103", AuthVersion: 1}
	first, err := service.List(ctx, admin, space, 1, "")
	if err != nil || len(first.Events) != 1 || first.Events[0].ID != "602" || first.NextCursor == "" {
		t.Fatalf("空间第一页 = %#v, %v", first, err)
	}
	// Ordering is (created_at DESC, id DESC), matching idx_audit_events_created:
	// same-timestamp rows page newest id first.
	next, err := service.List(ctx, admin, space, 1, first.NextCursor)
	if err != nil || len(next.Events) != 1 || next.Events[0].ID != "601" || next.NextCursor != "" {
		t.Fatalf("空间末页 = %#v, %v", next, err)
	}
	global, err := service.List(ctx, root, "", 10, "")
	if err != nil || len(global.Events) != 5 {
		t.Fatalf("全局审计 = %#v, %v", global, err)
	}
	for _, forbidden := range []struct {
		principal authorization.Principal
		workspace string
	}{{admin, ""}, {admin, other}, {member, space}} {
		if _, err := service.List(ctx, forbidden.principal, forbidden.workspace, 10, ""); !errors.Is(err, authorization.ErrDenied) && !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("审计越权，身份 %s，空间 %q，错误 %v", forbidden.principal.UserID, forbidden.workspace, err)
		}
	}
	for _, cursor := range []string{"603", "evt_old"} {
		if _, err := service.List(ctx, admin, space, 10, cursor); !errors.Is(err, authorization.ErrInvalid) {
			t.Errorf("游标 %q 应被拒绝: %v", cursor, err)
		}
	}
}

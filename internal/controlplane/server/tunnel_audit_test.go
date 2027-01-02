package server

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/transport/tunnel"
)

func TestTunnelAuditorWritesRealCloseReasonsAndFilters(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", DeployMode: "IMAGE"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	auditor := tunnelAuditor{db: db}
	auditSvc := audit.NewService(access)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := context.Background()

	reasons := []string{
		"",
		"NOT_FOUND",
		"INVALID",
		"PROTOCOL_ERROR",
		"OUT_OF_ORDER",
		"DIAL_FAILED",
		"RELAY_ERROR",
		"INTEGRITY_ERROR",
	}
	for i, reason := range reasons {
		ev := tunnel.EventClosed
		if i == 0 {
			ev = tunnel.EventOpened
		}
		auditor.RecordTunnelEvent(ctx, ev, root, "201", "301", "sess-1", reason)
	}
	// Record a second NOT_FOUND event to verify cursor pagination through real writes.
	auditor.RecordTunnelEvent(ctx, tunnel.EventClosed, root, "201", "301", "sess-2", "NOT_FOUND")

	for _, want := range []string{"SUCCESS", "INVALID", "PROTOCOL_ERROR", "OUT_OF_ORDER", "DIAL_FAILED", "RELAY_ERROR", "INTEGRITY_ERROR"} {
		page, err := auditSvc.ListFiltered(ctx, root, audit.ListFilter{Result: want, Limit: 10})
		if err != nil || len(page.Events) != 1 || page.Events[0].Result != want {
			t.Fatalf("filter %s: got %+v err=%v", want, page, err)
		}
	}
	p1, err := auditSvc.ListFiltered(ctx, root, audit.ListFilter{Result: "NOT_FOUND", Limit: 1})
	if err != nil || len(p1.Events) != 1 || p1.NextCursor == "" {
		t.Fatalf("NOT_FOUND page1: got %+v err=%v", p1, err)
	}
	p2, err := auditSvc.ListFiltered(ctx, root, audit.ListFilter{Result: "NOT_FOUND", Cursor: p1.NextCursor, Limit: 1})
	if err != nil || len(p2.Events) != 1 || p2.Events[0].ID == p1.Events[0].ID || p2.NextCursor != "" {
		t.Fatalf("NOT_FOUND page2: got %+v err=%v", p2, err)
	}
}

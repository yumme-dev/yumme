package audit_test

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

func TestRecordWithResultDefaultsAndFiltering(t *testing.T) {
	db := testkit.OpenDatabase(t)
	ctx := context.Background()
	if err := db.Create(&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	svc := audit.NewService(access)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ws := "201"
	app := "301"

	if err := audit.RecordWithResult(db, "101", "deployment.recovery.failed", "deployment_operation", "op-1", "FAILED", &ws, &app, map[string]any{"error_class": "enqueue_failed"}); err != nil {
		t.Fatal(err)
	}
	if err := audit.RecordWithResult(db, "101", "deployment.recovery.default", "deployment_operation", "op-2", "", &ws, &app, nil); err != nil {
		t.Fatal(err)
	}
	if err := audit.Record(db, "101", "deployment.legacy", "deployment_operation", "op-3", &ws, &app); err != nil {
		t.Fatal(err)
	}
	if err := audit.RecordWithMetadata(db, "101", "deployment.meta", "deployment_operation", "op-4", &ws, &app, map[string]any{"k": "v"}); err != nil {
		t.Fatal(err)
	}

	failedPage, err := svc.ListFiltered(ctx, root, audit.ListFilter{Action: "deployment.recovery.failed", Result: "FAILED"})
	if err != nil {
		t.Fatal(err)
	}
	if len(failedPage.Events) != 1 || failedPage.Events[0].Result != "FAILED" || failedPage.Events[0].ObjectID != "op-1" {
		t.Fatalf("expected 1 FAILED event, got %+v", failedPage.Events)
	}
	successPage, err := svc.ListFiltered(ctx, root, audit.ListFilter{Action: "deployment.recovery.failed", Result: "SUCCESS"})
	if err != nil {
		t.Fatal(err)
	}
	if len(successPage.Events) != 0 {
		t.Fatalf("expected 0 SUCCESS events for failed recovery, got %+v", successPage.Events)
	}
	for _, action := range []string{"deployment.recovery.default", "deployment.legacy", "deployment.meta"} {
		var row model.AuditEvent
		if err := db.First(&row, "action = ?", action).Error; err != nil {
			t.Fatal(err)
		}
		if row.Result != "SUCCESS" {
			t.Fatalf("%s result = %q, want SUCCESS", action, row.Result)
		}
	}
}

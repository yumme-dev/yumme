package enrollment

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

func TestEnableDisableClusterCanonicalIDValidation(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	const clusterID = "301"

	invalidIDs := []struct {
		name string
		id   string
	}{
		{"leading_zero", "0" + clusterID},
		{"zero", "0"},
		{"negative", "-1"},
		{"non_numeric", "abc"},
		{"bigint_overflow", "999999999999999999999999"},
	}

	var disableBefore, enableBefore int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "instance.cluster.disable").Count(&disableBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "instance.cluster.enable").Count(&enableBefore).Error; err != nil {
		t.Fatal(err)
	}

	// Reject non-canonical / invalid IDs on DisableCluster while cluster is ACTIVE.
	for _, tc := range invalidIDs {
		if err := env.service.DisableCluster(ctx, env.admin, tc.id); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("DisableCluster(%s=%q): got %v, want ErrInvalid", tc.name, tc.id, err)
		}
	}
	var status string
	if err := env.db.Table("clusters").Select("status").Where("id = ?", clusterID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "ACTIVE" {
		t.Fatalf("cluster status mutated by invalid DisableCluster: got %q, want ACTIVE", status)
	}

	var disableAfter, enableAfter int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "instance.cluster.disable").Count(&disableAfter).Error; err != nil {
		t.Fatal(err)
	}
	if disableAfter != disableBefore {
		t.Fatalf("invalid DisableCluster wrote audit events: before=%d after=%d", disableBefore, disableAfter)
	}

	// Canonical DisableCluster succeeds and records canonical object_id.
	if err := env.service.DisableCluster(ctx, env.admin, clusterID); err != nil {
		t.Fatalf("DisableCluster(%q): unexpected error: %v", clusterID, err)
	}
	if err := env.db.Table("clusters").Select("status").Where("id = ?", clusterID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "DISABLED" {
		t.Fatalf("cluster status after DisableCluster: got %q, want DISABLED", status)
	}
	var disableAudit model.AuditEvent
	if err := env.db.Where("action = ?", "instance.cluster.disable").Order("id DESC").First(&disableAudit).Error; err != nil {
		t.Fatal(err)
	}
	if disableAudit.ObjectID != clusterID {
		t.Fatalf("disable audit object_id = %q, want %q", disableAudit.ObjectID, clusterID)
	}

	// Reject non-canonical / invalid IDs on EnableCluster while cluster is DISABLED.
	for _, tc := range invalidIDs {
		if err := env.service.EnableCluster(ctx, env.admin, tc.id); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("EnableCluster(%s=%q): got %v, want ErrInvalid", tc.name, tc.id, err)
		}
	}
	if err := env.db.Table("clusters").Select("status").Where("id = ?", clusterID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "DISABLED" {
		t.Fatalf("cluster status mutated by invalid EnableCluster: got %q, want DISABLED", status)
	}
	if err := env.db.Model(&model.AuditEvent{}).Where("action = ?", "instance.cluster.enable").Count(&enableAfter).Error; err != nil {
		t.Fatal(err)
	}
	if enableAfter != enableBefore {
		t.Fatalf("invalid EnableCluster wrote audit events: before=%d after=%d", enableBefore, enableAfter)
	}

	// Canonical EnableCluster succeeds and records canonical object_id.
	if err := env.service.EnableCluster(ctx, env.admin, clusterID); err != nil {
		t.Fatalf("EnableCluster(%q): unexpected error: %v", clusterID, err)
	}
	if err := env.db.Table("clusters").Select("status").Where("id = ?", clusterID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "ACTIVE" {
		t.Fatalf("cluster status after EnableCluster: got %q, want ACTIVE", status)
	}
	var enableAudit model.AuditEvent
	if err := env.db.Where("action = ?", "instance.cluster.enable").Order("id DESC").First(&enableAudit).Error; err != nil {
		t.Fatal(err)
	}
	if enableAudit.ObjectID != clusterID {
		t.Fatalf("enable audit object_id = %q, want %q", enableAudit.ObjectID, clusterID)
	}
}

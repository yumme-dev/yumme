package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
)

func TestNodeConcurrencyModesDriveEffectiveCapacity(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Legacy callers pass only Capacity: the node runs in AUTO mode and seeds
	// AutoCapacity from Capacity, so EffectiveCapacity keeps the operator's
	// assumption until the first real worker heartbeat reports capacity.
	auto, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "自动节点", WorkerID: "worker-auto", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	if auto.ConcurrencyMode != buildconcurrency.ModeAuto || auto.AutoCapacity != 2 || auto.EffectiveCapacity != 2 {
		t.Fatalf("AUTO默认与种子容量=%#v", auto)
	}

	manual, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "手动节点", WorkerID: "worker-manual", Capacity: 3, ConcurrencyMode: buildconcurrency.ModeManual})
	if err != nil {
		t.Fatal(err)
	}
	if manual.ConcurrencyMode != buildconcurrency.ModeManual || manual.AutoCapacity != 1 || manual.EffectiveCapacity != 3 {
		t.Fatalf("MANUAL容量=%#v", manual)
	}

	if _, err := env.service.CreateNode(ctx, env.root, NodeInput{Name: "错误", WorkerID: "worker-bad", Capacity: 1, ConcurrencyMode: "HALF"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法并发模式=%v", err)
	}

	// An omitted mode on update preserves the current mode and AutoCapacity.
	updated, err := env.service.UpdateNode(ctx, env.root, auto.ID, UpdateNodeInput{Name: "自动节点", Status: "ACTIVE", Capacity: 4, ExpectedRevision: 1})
	if err != nil || updated.ConcurrencyMode != buildconcurrency.ModeAuto || updated.AutoCapacity != 2 || updated.EffectiveCapacity != 2 || updated.Capacity != 4 {
		t.Fatalf("空模式保留现状=%#v,%v", updated, err)
	}

	// Switch AUTO -> MANUAL without wiping AutoCapacity: the effective slot
	// source flips to the manual Capacity.
	manualSwitch, err := env.service.UpdateNode(ctx, env.root, auto.ID, UpdateNodeInput{Name: "自动节点", Status: "ACTIVE", Capacity: 5, ConcurrencyMode: buildconcurrency.ModeManual, ExpectedRevision: 2})
	if err != nil || manualSwitch.ConcurrencyMode != buildconcurrency.ModeManual || manualSwitch.AutoCapacity != 2 || manualSwitch.EffectiveCapacity != 5 {
		t.Fatalf("切换MANUAL=%#v,%v", manualSwitch, err)
	}

	// Switch back: AUTO resolves through the preserved AutoCapacity again.
	backSwitch, err := env.service.UpdateNode(ctx, env.root, auto.ID, UpdateNodeInput{Name: "自动节点", Status: "ACTIVE", Capacity: 5, ConcurrencyMode: buildconcurrency.ModeAuto, ExpectedRevision: 3})
	if err != nil || backSwitch.ConcurrencyMode != buildconcurrency.ModeAuto || backSwitch.AutoCapacity != 2 || backSwitch.EffectiveCapacity != 2 {
		t.Fatalf("切回AUTO=%#v,%v", backSwitch, err)
	}
}

func TestMachineBuildConfigAdminGateAndAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// The platform policy is not configured yet: fail closed instead of
	// guessing a runtime node.
	if _, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.root); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未配置策略=%v", err)
	}

	node, _, _ := configure(t, env)

	if _, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取机器配置入口=%v", err)
	}
	if err := env.service.RecordMachineBuildConfigAudit(ctx, env.admin, "pool-node-1", buildconcurrency.RoleShared, buildconcurrency.ModeAuto, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写机器审计=%v", err)
	}

	runtimeNodeID, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.root)
	if err != nil || runtimeNodeID != node.ID {
		t.Fatalf("运行节点ID=%q,%v", runtimeNodeID, err)
	}

	if err := env.service.RecordMachineBuildConfigAudit(ctx, env.root, "pool-node-1", buildconcurrency.RoleDedicated, buildconcurrency.ModeManual, 4); err != nil {
		t.Fatal(err)
	}
	var event model.AuditEvent
	if err := env.db.First(&event, "action = 'instance.machine.build_config'").Error; err != nil {
		t.Fatal(err)
	}
	if event.ObjectType != "cluster_machine" || event.ObjectID != "pool-node-1" {
		t.Fatalf("审计身份=%#v", event)
	}
	if event.Metadata["build_role"] != buildconcurrency.RoleDedicated || event.Metadata["concurrency_mode"] != buildconcurrency.ModeManual || event.Metadata["manual_concurrency"] != float64(4) {
		t.Fatalf("审计元数据=%#v", event.Metadata)
	}

	if err := env.service.RecordMachineBuildConfigAudit(ctx, env.root, "pool-node-1", "WEIRD", buildconcurrency.ModeAuto, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法构建角色=%v", err)
	}
	if err := env.service.RecordMachineBuildConfigAudit(ctx, env.root, "pool-node-1", buildconcurrency.RoleShared, buildconcurrency.ModeAuto, buildconcurrency.MaxManualConcurrency+1); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("越界手动并发=%v", err)
	}
}

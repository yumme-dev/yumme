package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
)

func TestClusterConcurrencyModesDriveEffectiveCapacity(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Legacy callers pass only Capacity: the cluster runs in AUTO mode and
	// seeds AutoCapacity from Capacity, so EffectiveCapacity keeps the
	// operator's assumption until the first real worker heartbeat reports
	// capacity.
	auto, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "自动集群", WorkerID: "worker-auto", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	if auto.ConcurrencyMode != buildconcurrency.ModeAuto || auto.AutoCapacity != 2 || auto.EffectiveCapacity != 2 {
		t.Fatalf("AUTO默认与种子容量=%#v", auto)
	}

	manual, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "手动集群", WorkerID: "worker-manual", Capacity: 3, ConcurrencyMode: buildconcurrency.ModeManual})
	if err != nil {
		t.Fatal(err)
	}
	if manual.ConcurrencyMode != buildconcurrency.ModeManual || manual.AutoCapacity != 1 || manual.EffectiveCapacity != 3 {
		t.Fatalf("MANUAL容量=%#v", manual)
	}

	if _, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "错误", WorkerID: "worker-bad", Capacity: 1, ConcurrencyMode: "HALF"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法并发模式=%v", err)
	}

	// An omitted mode on update preserves the current mode and AutoCapacity.
	updated, err := env.service.UpdateCluster(ctx, env.root, auto.ID, UpdateClusterInput{Name: "自动集群", Status: "ACTIVE", Capacity: 4, ExpectedRevision: 1})
	if err != nil || updated.ConcurrencyMode != buildconcurrency.ModeAuto || updated.AutoCapacity != 2 || updated.EffectiveCapacity != 2 || updated.Capacity != 4 {
		t.Fatalf("空模式保留现状=%#v,%v", updated, err)
	}

	// Switch AUTO -> MANUAL without wiping AutoCapacity: the effective slot
	// source flips to the manual Capacity.
	manualSwitch, err := env.service.UpdateCluster(ctx, env.root, auto.ID, UpdateClusterInput{Name: "自动集群", Status: "ACTIVE", Capacity: 5, ConcurrencyMode: buildconcurrency.ModeManual, ExpectedRevision: 2})
	if err != nil || manualSwitch.ConcurrencyMode != buildconcurrency.ModeManual || manualSwitch.AutoCapacity != 2 || manualSwitch.EffectiveCapacity != 5 {
		t.Fatalf("切换MANUAL=%#v,%v", manualSwitch, err)
	}

	// Switch back: AUTO resolves through the preserved AutoCapacity again.
	backSwitch, err := env.service.UpdateCluster(ctx, env.root, auto.ID, UpdateClusterInput{Name: "自动集群", Status: "ACTIVE", Capacity: 5, ConcurrencyMode: buildconcurrency.ModeAuto, ExpectedRevision: 3})
	if err != nil || backSwitch.ConcurrencyMode != buildconcurrency.ModeAuto || backSwitch.AutoCapacity != 2 || backSwitch.EffectiveCapacity != 2 {
		t.Fatalf("切回AUTO=%#v,%v", backSwitch, err)
	}
}

func TestMachineBuildConfigAdminGateAndAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// The platform policy is not configured yet: fail closed instead of
	// guessing a runtime cluster.
	if _, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.root); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未配置策略=%v", err)
	}

	cluster, _, _ := configure(t, env)

	if _, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取机器配置入口=%v", err)
	}
	if err := env.service.RecordMachineBuildConfigAudit(ctx, env.admin, "pool-node-1", buildconcurrency.RoleShared, buildconcurrency.ModeAuto, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写机器审计=%v", err)
	}

	runtimeClusterID, err := env.service.RequireAdminForMachineBuildConfig(ctx, env.root)
	if err != nil || runtimeClusterID != cluster.ID {
		t.Fatalf("运行集群ID=%q,%v", runtimeClusterID, err)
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

func TestPlatformOpsAdminGateAndAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// RequireAdmin stays available before the execution policy exists: the
	// upgrade check must still report the current version on a fresh install.
	if err := env.service.RequireAdmin(ctx, env.root); err != nil {
		t.Fatalf("未配置策略时管理员检查=%v", err)
	}
	if err := env.service.RequireAdmin(ctx, env.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员过全局管理员门=%v", err)
	}

	// Non-admins are rejected for both new audit actions before any row write.
	if err := env.service.RecordBuildCachePruneAudit(ctx, env.admin, "pool-node-1", false, 3, 1024); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写缓存清理审计=%v", err)
	}
	if err := env.service.RecordPlatformUpgradeAudit(ctx, env.admin, "v0.3.0", "ghcr.io/yumme-dev/yumme-server:v0.3.0", "ghcr.io/yumme-dev/yumme-worker:v0.3.0", "yumme-migrate-v0-3-0"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写平台升级审计=%v", err)
	}

	// Invalid release tags and oversized machine names are rejected even for admins.
	if err := env.service.RecordPlatformUpgradeAudit(ctx, env.root, "latest", "", "", ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法版本=%v", err)
	}
	if err := env.service.RecordPlatformUpgradeAudit(ctx, env.root, "v0.3", "", "", ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("不完整版本=%v", err)
	}
	if err := env.service.RecordBuildCachePruneAudit(ctx, env.root, string(make([]byte, 254)), false, 0, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("超长机器名=%v", err)
	}

	// Single-machine prune audit row.
	if err := env.service.RecordBuildCachePruneAudit(ctx, env.root, "pool-node-1", false, 3, 2048); err != nil {
		t.Fatal(err)
	}
	var pruneEvent model.AuditEvent
	if err := env.db.First(&pruneEvent, "action = 'instance.buildkit.prune'").Error; err != nil {
		t.Fatal(err)
	}
	if pruneEvent.ObjectType != "buildkit_cache" || pruneEvent.ObjectID != "pool-node-1" {
		t.Fatalf("清理审计身份=%#v", pruneEvent)
	}
	if pruneEvent.Metadata["machine_name"] != "pool-node-1" || pruneEvent.Metadata["all"] != false || pruneEvent.Metadata["target_count"] != float64(3) || pruneEvent.Metadata["reclaimed_bytes"] != float64(2048) {
		t.Fatalf("清理审计元数据=%#v", pruneEvent.Metadata)
	}

	// Cluster-wide prune (empty machine name) is audited under "all".
	if err := env.service.RecordBuildCachePruneAudit(ctx, env.root, "", true, 5, 4096); err != nil {
		t.Fatal(err)
	}
	var allEvent model.AuditEvent
	if err := env.db.First(&allEvent, "action = 'instance.buildkit.prune' AND object_id = 'all'").Error; err != nil {
		t.Fatal(err)
	}
	if allEvent.Metadata["machine_name"] != "" || allEvent.Metadata["all"] != true {
		t.Fatalf("全量清理审计元数据=%#v", allEvent.Metadata)
	}

	// Platform upgrade audit row.
	if err := env.service.RecordPlatformUpgradeAudit(ctx, env.root, "v0.3.0-rc.1", "ghcr.io/yumme-dev/yumme-server:v0.3.0-rc.1", "ghcr.io/yumme-dev/yumme-worker:v0.3.0-rc.1", "yumme-migrate-v0-3-0-rc-1"); err != nil {
		t.Fatal(err)
	}
	var upgradeEvent model.AuditEvent
	if err := env.db.First(&upgradeEvent, "action = 'instance.platform.upgrade'").Error; err != nil {
		t.Fatal(err)
	}
	if upgradeEvent.ObjectType != "platform_release" || upgradeEvent.ObjectID != "v0.3.0-rc.1" {
		t.Fatalf("升级审计身份=%#v", upgradeEvent)
	}
	if upgradeEvent.Metadata["target_version"] != "v0.3.0-rc.1" || upgradeEvent.Metadata["server_image"] != "ghcr.io/yumme-dev/yumme-server:v0.3.0-rc.1" || upgradeEvent.Metadata["worker_image"] != "ghcr.io/yumme-dev/yumme-worker:v0.3.0-rc.1" || upgradeEvent.Metadata["migrate_job_name"] != "yumme-migrate-v0-3-0-rc-1" {
		t.Fatalf("升级审计元数据=%#v", upgradeEvent.Metadata)
	}
}

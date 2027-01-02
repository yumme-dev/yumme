package mcp

import (
	"context"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// platform_ops 工具把共享的平台运维编排（platformops.Service）暴露给全局
// 管理员：多集群机器清单与构建配置、系统组件观测、BuildKit 缓存清理与平台
// 自升级。全部校验、platform:read/write 作用域与审计规则都由领域服务在同一
// 实例上闭环（与 ConnectRPC 共用同一 Service），MCP 层只做参数格式预检。

type platformMachineListInput struct {
	// ClusterID 留空解析默认运行集群；非空按多集群解析并授权。
	ClusterID string `json:"clusterId,omitempty" jsonschema:"目标集群 ID；留空解析默认运行集群"`
}

type platformMachineBuildConfigureInput struct {
	ClusterID         string `json:"clusterId,omitempty" jsonschema:"目标集群 ID；留空解析默认运行集群"`
	MachineName       string `json:"machineName" jsonschema:"目标机器名"`
	BuildRole         string `json:"buildRole" jsonschema:"NONE | SHARED | DEDICATED"`
	ConcurrencyMode   string `json:"concurrencyMode" jsonschema:"AUTO | MANUAL"`
	ManualConcurrency int32  `json:"manualConcurrency,omitempty" jsonschema:"MANUAL 模式并发数（1..32）"`
	ExpectedNodeUID   string `json:"expectedNodeUid,omitempty" jsonschema:"乐观锁：节点 UID，不匹配时拒绝"`
}

type platformBuildCachePruneInput struct {
	ClusterID       string `json:"clusterId,omitempty" jsonschema:"目标集群 ID；留空解析默认运行集群"`
	MachineName     string `json:"machineName,omitempty" jsonschema:"目标机器名；all 置真时留空清理全部机器"`
	All             bool   `json:"all,omitempty" jsonschema:"清理集群全部机器的构建缓存"`
	ExpectedNodeUID string `json:"expectedNodeUid,omitempty" jsonschema:"单机路径的乐观锁：节点 UID"`
}

type platformSystemComponentLogsInput struct {
	Namespace string `json:"namespace" jsonschema:"平台白名单系统命名空间"`
	PodName   string `json:"podName" jsonschema:"系统组件 Pod 名"`
	Container string `json:"container,omitempty" jsonschema:"容器名；留空取主容器"`
	TailLines int32  `json:"tailLines,omitempty" jsonschema:"尾部行数上限"`
	Previous  bool   `json:"previous,omitempty" jsonschema:"读取上次退出的历史日志"`
}

type platformUpgradeCheckInput struct {
	ForceRefresh bool `json:"forceRefresh,omitempty" jsonschema:"绕过 10 分钟发布缓存强制刷新"`
}

type platformUpgradeTriggerInput struct {
	TargetVersion string `json:"targetVersion" jsonschema:"目标版本（如 v0.4.0）；迁移失败时运行服务不受影响"`
}

// registerPlatformOpsTools wires the seven platform-operations tools onto the
// shared platformops.Service. The caller guarantees s.services.PlatformOps is
// non-nil (newServer gates registration); every tool delegates authorization,
// validation and auditing to the domain so ConnectRPC and MCP behave
// identically.
func registerPlatformOpsTools(server *sdk.Server, s scope) {
	typedTool(server, "platform_machine_list", "列出目标集群的机器清单与最新节点用量（仅全局管理员，platform:read）；clusterId 留空解析默认运行集群。", annotations(true, false, true, false), func(ctx context.Context, in platformMachineListInput) (any, *sdk.CallToolResult) {
		resp, err := s.services.PlatformOps.ListClusterMachines(ctx, s.caller(ctx), in.ClusterID)
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_machine_build_configure", "配置一台集群机器的构建角色与并发（仅全局管理员，platform:write；worker 确认后才写审计）；expectedNodeUid 不匹配时拒绝。", annotations(false, true, true, false), func(ctx context.Context, in platformMachineBuildConfigureInput) (any, *sdk.CallToolResult) {
		if strings.TrimSpace(in.MachineName) == "" || len(in.MachineName) > 253 {
			return nil, toolError("INVALID_ARGUMENT", "machine_name 不能为空且长度不能超过 253 字符")
		}
		if in.ManualConcurrency < 0 || in.ManualConcurrency > 32 {
			return nil, toolError("INVALID_ARGUMENT", "manual_concurrency 必须在 0..32 之间")
		}
		resp, err := s.services.PlatformOps.ConfigureClusterMachineBuild(ctx, s.caller(ctx), &platformv1.ConfigureClusterMachineBuildRequest{
			ClusterId: in.ClusterID, MachineName: in.MachineName, BuildRole: in.BuildRole,
			ConcurrencyMode: in.ConcurrencyMode, ManualConcurrency: in.ManualConcurrency,
			ExpectedNodeUid: in.ExpectedNodeUID,
		})
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_system_component_list", "列出默认运行集群的平台系统组件状态、工作负载副本数与实时资源负载（CPU/内存/网络/磁盘 IO，仅全局管理员，platform:read）；未采集或不可用指标留空不伪造 0，实例关闭系统观测时拒绝。", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
		resp, err := s.services.PlatformOps.ListSystemComponents(ctx, s.caller(ctx), "")
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_system_component_logs", "读取一个白名单系统组件的日志（仅全局管理员，platform:read）；仅允许平台白名单命名空间。", annotations(true, false, true, false), func(ctx context.Context, in platformSystemComponentLogsInput) (any, *sdk.CallToolResult) {
		resp, err := s.services.PlatformOps.ReadSystemComponentLogs(ctx, s.caller(ctx), &platformv1.ReadSystemComponentLogsRequest{
			Namespace: in.Namespace, PodName: in.PodName, Container: in.Container,
			TailLines: in.TailLines, Previous: in.Previous,
		})
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_build_cache_prune", "清理集群机器的 BuildKit 构建缓存（仅全局管理员，platform:write；worker 确认后才写审计）；单机路径可带 expectedNodeUid 乐观锁。", annotations(false, true, true, false), func(ctx context.Context, in platformBuildCachePruneInput) (any, *sdk.CallToolResult) {
		if !in.All && strings.TrimSpace(in.MachineName) == "" {
			return nil, toolError("INVALID_ARGUMENT", "machine_name 与 all 必须二选一")
		}
		resp, err := s.services.PlatformOps.PruneBuildCache(ctx, s.caller(ctx), &platformv1.PruneBuildCacheRequest{
			ClusterId: in.ClusterID, MachineName: in.MachineName, All: in.All, ExpectedNodeUid: in.ExpectedNodeUID,
		})
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_upgrade_check", "对照发布源检查平台新版本（仅全局管理员）；离线环境降级为仅报告当前版本。", annotations(true, false, true, true), func(ctx context.Context, in platformUpgradeCheckInput) (any, *sdk.CallToolResult) {
		resp, err := s.services.PlatformOps.CheckPlatformUpgrade(ctx, s.caller(ctx), in.ForceRefresh)
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
	typedTool(server, "platform_upgrade_trigger", "触发平台自升级到目标版本（仅全局管理员）；迁移失败时中止且运行服务不受影响。", annotations(false, true, false, true), func(ctx context.Context, in platformUpgradeTriggerInput) (any, *sdk.CallToolResult) {
		if strings.TrimSpace(in.TargetVersion) == "" {
			return nil, toolError("INVALID_ARGUMENT", "target_version 不能为空")
		}
		resp, err := s.services.PlatformOps.TriggerPlatformUpgrade(ctx, s.caller(ctx), in.TargetVersion)
		if err != nil {
			return nil, failure(err)
		}
		return resp, nil
	})
}

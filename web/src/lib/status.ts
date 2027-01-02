// 集中管理控制台全部状态文案与语义色调，消除界面裸露后端英文枚举。

import type { RuntimePod } from "../gen/platform/v1/deployment_pb";

export type StatusTone = "success" | "info" | "warning" | "danger" | "neutral";

export type StatusMeta = {
  label: string;
  tone: StatusTone;
  pulse?: boolean;
};

export function runtimeStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "RUNNING":
      return { label: "运行中", tone: "success" };
    case "PENDING":
    case "STARTING":
      return { label: "启动中", tone: "info", pulse: true };
    case "STOPPING":
      return { label: "正在停止", tone: "warning", pulse: true };
    case "STOPPED":
      return { label: "已停止", tone: "neutral" };
    case "UNHEALTHY":
    case "FAILED":
      return { label: "运行异常", tone: "danger" };
    case "UNKNOWN":
      return { label: "状态未知", tone: "warning" };
    case "NOT_DEPLOYED":
    case "":
    case undefined:
      return { label: "尚未部署", tone: "neutral" };
    default:
      return { label: state, tone: "neutral" };
  }
}

export function desiredStateLabel(state?: string): string {
  switch (state) {
    case "RUN":
      return "期望运行";
    case "STOP":
      return "期望停止";
    case "":
    case undefined:
      return "未设置";
    default:
      return state;
  }
}

export function runtimeTypeLabel(type?: string): string {
  switch (type) {
    case "HTTP":
      return "HTTP 服务";
    case "TCP":
      return "内网服务";
    case "WORKER":
      return "后台进程";
    case "CRONJOB":
      return "定时任务";
    default:
      return "未配置形态";
  }
}

export function deployModeLabel(mode?: string): string {
  switch (mode) {
    case "IMAGE":
      return "镜像部署";
    case "TEMPLATE":
      return "模板部署";
    case "SOURCE":
    default:
      return "源码部署";
  }
}

export function catalogCategoryLabel(category?: string): string {
  switch (category) {
    case "DATABASE":
      return "数据库";
    case "MQ":
      return "消息队列";
    case "STORAGE":
      return "对象存储";
    case "APP":
      return "应用与观测";
    default:
      return category || "其他";
  }
}

export function buildStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "SUCCEEDED":
      return { label: "镜像构建成功", tone: "success" };
    case "QUEUED":
      return { label: "排队中", tone: "info", pulse: true };
    case "STARTING":
      return { label: "启动中", tone: "info", pulse: true };
    case "RUNNING":
      return { label: "构建中", tone: "info", pulse: true };
    case "RECONCILING":
      return { label: "核对结果中", tone: "info", pulse: true };
    case "CANCELING":
      return { label: "正在取消", tone: "warning", pulse: true };
    case "CANCELED":
      return { label: "已取消", tone: "neutral" };
    case "FAILED":
      return { label: "构建失败", tone: "danger" };
    case "TIMED_OUT":
      return { label: "已超时", tone: "danger" };
    case "LOST":
      return { label: "执行失联", tone: "danger" };
    default:
      return { label: state || "未知", tone: "neutral" };
  }
}

export function buildQueueReasonLabel(reason: string): string {
  switch (reason) {
    case "APP_BUSY":
      return "同应用构建中，排队等待";
    case "CAPACITY_BUSY":
      return "构建槽位已满，排队等待";
    case "NODE_NOT_READY":
      return "构建节点未就绪";
    default:
      return reason;
  }
}

export function buildStopReasonLabel(reason: string): string {
  switch (reason) {
    case "SUPERSEDED":
      return "已被新提交覆盖";
    case "TIMEOUT":
      return "已超时取消";
    case "ACTOR_INELIGIBLE":
      return "发起人权限已变更";
    case "LOST":
      return "执行失联";
    default:
      return reason;
  }
}

export function clusterMachineBuildRoleMeta(role: string): StatusMeta {
  switch (role) {
    case "DEDICATED":
      return { label: "专用构建节点", tone: "info" };
    case "SHARED":
      return { label: "混合构建节点", tone: "success" };
    case "NONE":
      return { label: "仅运行应用", tone: "neutral" };
    default:
      return { label: role || "未上报", tone: "neutral" };
  }
}

export function deploymentStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "SUCCEEDED":
      return { label: "操作成功", tone: "success" };
    case "QUEUED":
      return { label: "排队中", tone: "info", pulse: true };
    case "APPLYING":
      return { label: "应用变更中", tone: "info", pulse: true };
    case "WAITING_READY":
      return { label: "等待实例就绪", tone: "info", pulse: true };
    case "RECONCILING":
      return { label: "核对结果中", tone: "info", pulse: true };
    case "FAILED":
      return { label: "操作失败", tone: "danger" };
    case "SUPERSEDED":
      return { label: "已被新操作替代", tone: "neutral" };
    default:
      return { label: state || "未知", tone: "neutral" };
  }
}

export function deploymentActionLabel(action?: string): string {
  switch (action) {
    case "DEPLOY":
      return "部署发布";
    case "ROLLBACK":
      return "回滚版本";
    case "START":
      return "启动应用";
    case "STOP":
      return "停止应用";
    case "RESTART":
      return "重启应用";
    default:
      return action || "发布操作";
  }
}

export function artifactStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "VERIFIED":
      return { label: "已验证产物", tone: "success" };
    case "PENDING":
      return { label: "校验中", tone: "info", pulse: true };
    case "FAILED":
      return { label: "校验失败", tone: "danger" };
    default:
      return { label: state || "未知", tone: "neutral" };
  }
}

export function snapshotStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "READY":
      return { label: "可用", tone: "success" };
    case "EXPIRED":
      return { label: "已过期", tone: "neutral" };
    default:
      return { label: state || "未知", tone: "neutral" };
  }
}

export function nodeStatusMeta(status?: string): StatusMeta {
  switch (status) {
    case "ACTIVE":
      return { label: "接收任务", tone: "success" };
    case "DRAINING":
      return { label: "排空中", tone: "warning" };
    case "DISABLED":
      return { label: "已停用", tone: "neutral" };
    default:
      return { label: status || "未知", tone: "neutral" };
  }
}

export function activeStatusMeta(status?: string): StatusMeta {
  if (status === "ACTIVE") return { label: "正常", tone: "success" };
  if (status === "DISABLED") return { label: "已停用", tone: "neutral" };
  return { label: status || "未知", tone: "neutral" };
}

export function secretStatusMeta(status?: string): StatusMeta {
  if (status === "ACTIVE") return { label: "启用中", tone: "success" };
  if (status === "DISABLED" || status === "INACTIVE") return { label: "已停用", tone: "neutral" };
  return { label: status || "未知", tone: "neutral" };
}

export function hookStateMeta(state?: string): StatusMeta {
  switch (state) {
    case "ARMED":
      return { label: "待执行（已创建）", tone: "info", pulse: true };
    case "RUNNING":
      return { label: "执行中", tone: "info", pulse: true };
    case "SUCCEEDED":
      return { label: "执行成功", tone: "success" };
    case "FAILED":
      return { label: "执行失败", tone: "danger" };
    default:
      return { label: state || "未执行", tone: "neutral" };
  }
}

export function hookErrorLabel(code?: string): string {
  switch (code) {
    case "PRE_DEPLOY_HOOK_FAILED":
      return "钩子命令执行失败";
    case "PRE_DEPLOY_HOOK_TIMEOUT":
      return "钩子执行超时";
    case "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN":
      return "钩子 Job 失联或被删除，执行结果未知";
    default:
      return code || "";
  }
}

export function auditResultMeta(result?: string): StatusMeta {
  switch (result) {
    case "SUCCESS":
      return { label: "成功", tone: "success" };
    case "OK":
      return { label: "成功（历史）", tone: "success" };
    case "DENIED":
    case "DENIED_UPGRADE":
    case "DENIED_ORIGIN":
    case "DENIED_UNAUTHENTICATED":
      return { label: "已拒绝", tone: "warning" };
    case "DENIED_PORT":
      return { label: "端口无效被拒", tone: "warning" };
    case "DENIED_DEPLOYMENT":
      return { label: "部署标识无效被拒", tone: "warning" };
    case "DENIED_SCOPE":
      return { label: "缺少权限范围被拒", tone: "warning" };
    case "DENIED_CAPACITY":
      return { label: "超出容量被拒", tone: "warning" };
    case "REAUTH_DENIED":
      return { label: "重新鉴权拒绝", tone: "warning" };
    case "CLOSED":
      return { label: "已关闭", tone: "neutral" };
    case "DISCONNECTED":
      return { label: "已断开", tone: "neutral" };
    case "IDLE_TIMEOUT":
      return { label: "空闲超时", tone: "warning" };
    case "BACKPRESSURE":
      return { label: "背压断开", tone: "warning" };
    case "SHUTDOWN":
      return { label: "服务关闭", tone: "neutral" };
    case "WORKER_OFFLINE":
      return { label: "节点离线", tone: "warning" };
    case "OPEN_FAILED":
      return { label: "打开失败", tone: "danger" };
    case "BROKEN":
      return { label: "连接中断", tone: "danger" };
    case "FAILED":
      return { label: "失败", tone: "danger" };
    case "ERROR":
      return { label: "错误", tone: "danger" };
    case "NOT_FOUND":
      return { label: "目标不存在", tone: "warning" };
    case "FORBIDDEN":
      return { label: "节点拒绝访问", tone: "warning" };
    case "UNAVAILABLE":
      return { label: "节点不可用", tone: "warning" };
    case "RESOURCE_EXHAUSTED":
      return { label: "节点资源耗尽", tone: "warning" };
    case "INVALID_ARGUMENT":
      return { label: "参数无效", tone: "warning" };
    case "DEADLINE_EXCEEDED":
      return { label: "连接超时", tone: "warning" };
    case "INTERNAL":
      return { label: "节点内部错误", tone: "danger" };
    case "CANCELED":
      return { label: "已取消", tone: "neutral" };
    case "INVALID":
      return { label: "请求无效", tone: "warning" };
    case "PROTOCOL_ERROR":
      return { label: "协议错误", tone: "danger" };
    case "OUT_OF_ORDER":
      return { label: "消息乱序", tone: "danger" };
    case "DIAL_FAILED":
      return { label: "拨号失败", tone: "danger" };
    case "RELAY_ERROR":
      return { label: "中继错误", tone: "danger" };
    case "INTEGRITY_ERROR":
      return { label: "完整性校验失败", tone: "danger" };
    default:
      if (result && /^DENIED_\d{3}$/.test(result)) {
        return { label: `已拒绝（${result.slice(7)}）`, tone: "warning" };
      }
      return { label: result || "已记录", tone: "neutral" };
  }
}

const auditActionMap: Record<string, string> = {
  "account.totp.setup.begin": "开始设置双重认证",
  "account.totp.enable": "启用双重认证",
  "account.totp.disable": "停用双重认证",
  "instance.user.totp.reset": "重置用户双重认证",
  "instance.admin.totp.reset": "重置管理员双重认证",
  "notification.channel.create": "创建通知渠道",
  "notification.channel.update": "更新通知渠道",
  "notification.channel.delete": "删除通知渠道",
  "notification.channel.test": "测试通知渠道",
  "storage.target.create": "创建对象存储",
  "storage.target.update": "更新对象存储",
  "storage.target.delete": "删除对象存储",
  "storage.target.test": "测试对象存储",
  "instance.shared_variable.upsert": "保存实例共享变量",
  "instance.shared_variable.delete": "删除实例共享变量",
  "workspace.shared_variable.upsert": "保存空间共享变量",
  "workspace.shared_variable.delete": "删除空间共享变量",
  "instance.registry.delete": "删除输出仓库",
  "application.cronjob.trigger": "触发定时任务",
  "tunnel.opened": "打开隧道",
  "tunnel.denied": "拒绝隧道",
  "tunnel.closed": "关闭隧道",

  "account.login": "登录控制台",
  "account.logout": "退出登录",
  "account.activate": "激活账户",
  "account.contact.update": "更新账户联系方式",
  "account.password.change": "修改登录密码",
  "account.password.reset": "重置账户密码",
  "account.token.create": "创建个人访问令牌",
  "account.token.revoke": "撤销个人访问令牌",
  "account.oauth.authorize": "授权 OAuth 应用",
  "account.oauth.revoke": "撤销 OAuth 授权",
  "account.oidc.login": "OIDC 单点登录",
  "account.oidc.provision": "OIDC 自动开通账户",
  "workspace.create": "创建工作空间",
  "workspace.update": "更新工作空间资料",
  "workspace.archive": "归档工作空间",
  "workspace.member.add": "添加空间成员",
  "workspace.member.role": "变更空间成员角色",
  "workspace.member.remove": "移出空间成员",
  "application.create": "创建应用",
  "application.update": "更新应用资料",
  "application.archive": "归档应用",
  "application.delete": "删除应用",
  "application.volumes.delete": "删除应用持久卷",
  "application.cleanup.request": "请求清理应用资源",
  "application.cleanup.volumes.request": "请求清理应用持久卷",
  "application.cleanup.failed": "应用资源清理失败",
  "application.member.set": "设置应用权限",
  "application.member.remove": "移除应用权限",
  "application.config.save": "保存运行配置",
  "application.config.restore": "恢复历史运行配置",
  "application.build_config.save": "保存构建配置",
  "application.connection.reveal": "查看应用连接信息",
  "application.terminal": "打开容器终端",
  "application.environment.enable": "启用应用环境",
  "application.environment.disable": "停用应用环境",
  "application.build-secret.create": "创建构建密钥",
  "application.build-secret.replace": "替换构建密钥",
  "application.build-secret.deactivate": "停用构建密钥",
  "application.backup.policy.save": "保存备份策略",
  "application.backup.download": "授权下载数据库备份",
  "application.backup.create": "创建数据库备份",
  "application.backup.delete": "删除数据库备份",
  "application.backup.restore": "恢复数据库备份",
  "application.runtime.start": "启动应用",
  "application.runtime.stop": "停止应用",
  "application.runtime.restart": "重启应用",
  "application.runtime.reconcile": "对账应用运行状态",
  "application.runtime.pod_restart": "重建单个实例",
  "application.deployment.create": "创建部署",
  "application.deployment.update": "更新部署",
  "application.deployment.delete": "删除部署",
  "application.deployment.deploy": "发布部署",
  "application.deployment.rollback": "回滚发布",
  "application.deployment.start": "启动应用部署",
  "application.deployment.stop": "停止应用部署",
  "application.deployment.restart": "重启应用部署",
  "application.deployment.reconcile": "对账应用部署",
  "application.deployment.recovery": "恢复失败部署",
  "application.deployment.succeeded": "部署执行成功",
  "application.deployment.failed": "部署执行失败",
  "application.deployment.superseded": "部署被新操作覆盖",
  "deployment.recovery.failed": "自动恢复入队失败",
  "runtime_config.save": "保存运行配置",
  "runtime_config.restore": "恢复历史运行配置",
  "runtime.change": "执行应用启停/重启",
  "source.upload.create": "创建源码上传会话",
  "source.upload.receive": "接收源码归档包",
  "source.upload.complete": "完成源码校验",
  "source.snapshot.complete": "完成源码快照校验",
  "git_source.save": "保存 Git 仓库配置",
  "git_source.delete": "删除 Git 仓库配置",
  "git_source.rotate_secret": "轮换 Git Webhook 密钥",
  "build.config.save": "保存构建配置",
  "build.secret.create": "创建构建密钥",
  "build.secret.replace": "替换构建密钥",
  "build.secret.deactivate": "停用构建密钥",
  "build.create": "创建构建",
  "build.create_git": "从 Git 触发构建",
  "build.cancel": "取消构建",
  "build.retry": "重试构建",
  "build.superseded": "构建被新提交覆盖",
  "build.claim": "领取构建任务",
  "build.actor_ineligible": "构建发起人权限失效",
  "build.actor_stop": "发起人终止构建",
  "build.queue_timeout": "构建排队超时",
  "build.source_expired": "构建源码已过期",
  "build.timeout_requested": "请求超时取消构建",
  "build.artifact.verify": "校验构建镜像产物",
  "deployment.create": "创建部署发布",
  "deployment.rollback": "回滚发布版本",
  "deployment.promote": "跨环境/跨部署晋级",
  "catalog.template.create": "创建模板",
  "catalog.template.update": "更新模板",
  "catalog.template.enable": "启用模板",
  "catalog.template.disable": "禁用模板",
  "catalog.template.delete": "删除模板",
  "catalog.template.reset": "重置内置模板",
  "instance.initialize": "初始化实例",
  "instance.setting.update": "更新平台运行时设置",
  "instance.environment.create": "创建运行环境",
  "instance.environment.update": "更新运行环境",
  "instance.environment.delete": "删除运行环境",
  "instance.environment.set_default": "设为默认运行环境",
  "instance.cluster.create": "登记集群",
  "instance.cluster.update": "更新集群",
  "instance.cluster.disable": "停用集群",
  "instance.cluster.enable": "启用集群",
  "instance.cluster.registration.create": "创建集群注册令牌",
  "instance.cluster.certificate.revoke": "吊销集群证书",
  "instance.cluster.cert.register": "登记集群证书",
  "instance.cluster.cert.rotate": "轮换集群证书",
  "instance.registry.create": "添加输出仓库",
  "instance.registry.update": "更新输出仓库",
  "instance.registry.verify": "验证仓库连接",
  "instance.registry.probe": "探测输出仓库",
  "instance.registry.probe.failed": "探测输出仓库失败",
  "instance.domain.tls.set": "配置域名 TLS",
  "instance.buildkit.prune": "清理构建缓存",
  "instance.platform.upgrade": "触发平台自升级",
  "instance.machine.build_config": "修改节点构建配置",
  "instance.policy.save": "更新平台执行策略",
  "instance.user.create": "创建用户",
  "instance.user.status": "更新用户状态",
  "instance.user.admin": "更新全局管理员身份",
  "instance.user.password-reset": "发起用户密码重置",
  "instance.oidc.bind": "绑定 OIDC 身份",
  "instance.oidc.provider.create": "添加 OIDC 提供方",
  "instance.oidc.provider.update": "更新 OIDC 提供方",
  "instance.oidc.provider.delete": "删除 OIDC 提供方",
  "instance.oauth.client.register": "登记 OAuth 客户端",
  "instance.oauth.client.status": "更新 OAuth 客户端状态",
  "instance.oauth_client.register": "登记 OAuth 客户端",
  "instance.oauth_client.status": "更新 OAuth 客户端状态",
};

export const auditActionOptions: Array<{ value: string; label: string }> = Object.entries(auditActionMap).map(
  ([value, label]) => ({ value, label }),
);

export function auditActionLabel(action: string): string {
  const mapped = auditActionMap[action];
  if (mapped) return mapped;
  if (action.startsWith("application.deployment.autodeploy.skip.")) {
    return "跳过自动部署";
  }
  if (action.startsWith("build.event.")) {
    return "记录构建事件";
  }
  if (action.startsWith("build.reconcile.")) {
    return "核对构建状态";
  }
  return action;
}

const auditObjectTypeMap: Record<string, string> = {
  notification_channel: "通知渠道",
  storage_target: "对象存储",
  shared_variable: "共享变量",
  deployment: "部署",
  tunnel: "隧道",
  user: "用户",
  access_token: "访问令牌",
  workspace: "工作空间",
  application: "应用",
  application_environment: "应用环境",
  application_cleanup_job: "清理任务",
  application_domain_claim: "域名归属",
  build: "构建",
  build_secret: "构建密钥",
  "build-secret": "构建密钥",
  buildkit_cache: "构建缓存",
  catalog_template: "应用模板",
  source_upload: "源码上传",
  source_snapshot: "源码快照",
  git_source: "Git 仓库",
  runtime_config: "运行配置",
  deployment_operation: "发布操作",
  application_deployment: "应用部署",
  runtime_pod: "运行实例",
  database_backup: "数据库备份",
  database_backup_policy: "备份策略",
  database_restore: "备份恢复",
  environment: "运行环境",
  cluster: "集群",
  cluster_machine: "集群节点",
  registry: "输出仓库",
  registry_connection: "输出仓库",
  instance_setting: "运行时设置",
  oauth_client: "OAuth 客户端",
  oauth_grant: "OAuth 授权",
  oidc_provider: "OIDC 提供方",
  platform_release: "平台版本",
};

export function auditObjectTypeLabel(objectType: string): string {
  return auditObjectTypeMap[objectType] ?? objectType;
}

// K8s reasons/phases that are unambiguously failing; surface the raw reason in danger tone
// so operators can triage quickly.
const RUNTIME_POD_ERROR_REASONS = new Set([
  "CrashLoopBackOff",
  "ImagePullBackOff",
  "ErrImagePull",
  "OOMKilled",
  "Failed",
  "Error",
  "CreateContainerConfigError",
  "RunContainerError",
  "InvalidImageName",
  "Unschedulable",
]);

// Pod status precedence: terminating > ready > explicit failure > starting > other not-ready,
// matching the pod table badge semantics.
export function runtimePodStatusMeta(
  pod: Pick<RuntimePod, "ready" | "phase" | "deleting" | "statusReason">,
): StatusMeta {
  if (pod.deleting) return { label: "终止中", tone: "neutral" };
  if (pod.ready) return { label: "运行中", tone: "success" };
  const reason = pod.statusReason.trim();
  const phase = pod.phase.trim();
  if (RUNTIME_POD_ERROR_REASONS.has(reason)) return { label: reason, tone: "danger" };
  if (RUNTIME_POD_ERROR_REASONS.has(phase)) return { label: phase, tone: "danger" };
  if (
    reason.startsWith("Init:") ||
    phase === "Pending" ||
    phase === "ContainerCreating" ||
    phase === "PodInitializing"
  ) {
    return { label: "启动中", tone: "info", pulse: true };
  }
  return { label: reason || phase || "未就绪", tone: "warning" };
}

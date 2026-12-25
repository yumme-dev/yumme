// 集中管理控制台全部状态文案与语义色调，消除界面裸露后端英文枚举。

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
      return "开源应用";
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
    case "VERIFYING_INGRESS":
      return { label: "验证访问入口", tone: "info", pulse: true };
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

export function auditResultMeta(result?: string): StatusMeta {
  switch (result) {
    case "SUCCESS":
      return { label: "成功", tone: "success" };
    case "DENIED":
      return { label: "已拒绝", tone: "warning" };
    case "FAILED":
    case "ERROR":
      return { label: "失败", tone: "danger" };
    default:
      return { label: result || "已记录", tone: "neutral" };
  }
}

const auditActionMap: Record<string, string> = {
  "account.login": "登录控制台",
  "account.logout": "退出登录",
  "account.password.change": "修改登录密码",
  "account.password.reset": "重置账户密码",
  "account.token.create": "创建个人访问令牌",
  "account.token.revoke": "撤销个人访问令牌",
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
  "application.member.set": "设置应用权限",
  "application.member.remove": "移除应用权限",
  "application.config.save": "保存运行配置",
  "application.config.restore": "恢复历史运行配置",
  "application.build_config.save": "保存构建配置",
  "runtime_config.save": "保存运行配置",
  "runtime_config.restore": "恢复历史运行配置",
  "source.upload.create": "创建源码上传会话",
  "source.upload.receive": "接收源码归档包",
  "source.upload.complete": "完成源码校验",
  "source.snapshot.complete": "完成源码快照校验",
  "build.config.save": "保存构建配置",
  "build.secret.create": "创建构建密钥",
  "build.secret.replace": "替换构建密钥",
  "build.secret.deactivate": "停用构建密钥",
  "build.create": "创建构建",
  "build.cancel": "取消构建",
  "build.retry": "重试构建",
  "deployment.create": "创建部署发布",
  "deployment.rollback": "回滚发布版本",
  "runtime.change": "执行应用启停/重启",
  "application.deployment.create": "创建部署",
  "application.deployment.update": "更新部署",
  "application.deployment.delete": "删除部署",
  "instance.cluster.create": "登记集群",
  "instance.cluster.update": "更新集群",
  "instance.cluster.disable": "停用集群",
  "instance.cluster.enable": "启用集群",
  "instance.registry.create": "添加输出仓库",
  "instance.registry.update": "更新输出仓库",
  "instance.registry.verify": "验证仓库连接",
  "instance.policy.save": "更新平台执行策略",
  "instance.user.status": "更新用户状态",
  "instance.user.admin": "更新全局管理员身份",
  "instance.user.password-reset": "发起用户密码重置",
  "instance.oauth.client.register": "登记 OAuth 客户端",
  "instance.oauth.client.status": "更新 OAuth 客户端状态",
  "instance.oauth_client.register": "登记 OAuth 客户端",
  "instance.oauth_client.status": "更新 OAuth 客户端状态",
};

export function auditActionLabel(action: string): string {
  return auditActionMap[action] ?? action;
}

const auditObjectTypeMap: Record<string, string> = {
  user: "用户",
  workspace: "工作空间",
  application: "应用",
  build: "构建",
  build_secret: "构建密钥",
  source_upload: "源码上传",
  source_snapshot: "源码快照",
  runtime_config: "运行配置",
  deployment_operation: "发布操作",
  application_deployment: "应用部署",
  cluster: "集群",
  registry_connection: "输出仓库",
  execution_policy: "平台策略",
  oauth_client: "OAuth 客户端",
};

export function auditObjectTypeLabel(objectType: string): string {
  return auditObjectTypeMap[objectType] ?? objectType;
}

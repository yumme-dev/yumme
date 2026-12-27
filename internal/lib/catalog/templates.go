package catalog

import "github.com/yumme-dev/yumme/internal/lib/runtimeconfig"

// registry holds the 10 curated built-in templates in stable display order.
// Every entry must render a deployment-ready runtimeconfig.Input through
// BuildDeployConfig without further adjustment; this invariant is asserted by
// the package tests for each template individually.
var registry = []Template{
	{
		ID:             "postgres",
		Name:           "PostgreSQL",
		Category:       CategoryDatabase,
		Summary:        "可靠的关系型数据库，适合业务主库与事务型负载。",
		Description:    "单实例 PostgreSQL，数据持久化到 PVC，通过内部 ClusterIP 端口提供服务，不暴露公网。",
		DefaultVersion: "18-alpine",
		Versions:       []string{"18-alpine", "17-alpine", "16-alpine"},
		ImageTemplate:  "docker.io/library/postgres:{{version}}",
		RuntimeType:    runtimeconfig.TypeTCP,
		Port:           5432,
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/var/lib/postgresql/data", DefaultSizeGiB: 2}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 250, CPULimitMilli: 1000, MemoryRequestMiB: 256, MemoryLimitMiB: 512,
		},
		Variables: []VariableSpec{
			{Name: "POSTGRES_USER", Label: "超级用户名", DefaultValue: "yumme", Editable: true, Description: "初始化数据库的超级用户名。"},
			{Name: "POSTGRES_DB", Label: "默认数据库", DefaultValue: "app", Editable: true, Description: "初始化时创建的默认数据库。"},
			{Name: "POSTGRES_PASSWORD", Label: "超级用户密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密码。"},
			{Name: "PGDATA", Label: "数据目录", DefaultValue: "/var/lib/postgresql/data/pgdata", Description: "固定指向子目录 pgdata，避免卷根目录的 lost+found 干扰初始化。"},
		},
		Backup: &BackupSpec{
			Engine:      BackupEnginePostgres,
			UsernameVar: "POSTGRES_USER",
			PasswordVar: "POSTGRES_PASSWORD",
			DatabaseVar: "POSTGRES_DB",
			Port:        5432,
		},
		ConnectionTemplate: "postgresql://{{POSTGRES_USER}}:{{POSTGRES_PASSWORD}}@{{host}}:{{port}}/{{POSTGRES_DB}}",
	},
	{
		ID:             "redis",
		Name:           "Redis",
		Category:       CategoryDatabase,
		Summary:        "高性能内存键值数据库，开启 AOF 持久化。",
		Description:    "单实例 Redis，启用 AOF 追加持久化并通过 requirepass 保护，适合缓存、队列与会话场景。",
		DefaultVersion: "8-alpine",
		Versions:       []string{"8-alpine", "7-alpine"},
		ImageTemplate:  "docker.io/library/redis:{{version}}",
		RuntimeType:    runtimeconfig.TypeTCP,
		Port:           6379,
		Command:        []string{"sh", "-c"},
		Args:           []string{`exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"`},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/data", DefaultSizeGiB: 1}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 256,
		},
		Variables: []VariableSpec{
			{Name: "REDIS_PASSWORD", Label: "访问密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密码，用于 requirepass。"},
		},
		Backup: &BackupSpec{
			Engine:      BackupEngineRedis,
			PasswordVar: "REDIS_PASSWORD",
			Port:        6379,
		},
		ConnectionTemplate: "redis://:{{REDIS_PASSWORD}}@{{host}}:{{port}}/0",
	},
	{
		ID:             "mysql",
		Name:           "MySQL",
		Category:       CategoryDatabase,
		Summary:        "广泛使用的关系型数据库，适合传统业务负载。",
		Description:    "单实例 MySQL，创建业务用户与默认数据库，数据持久化到 PVC，仅在内网提供服务。",
		DefaultVersion: "8.4",
		Versions:       []string{"8.4", "8.0"},
		ImageTemplate:  "docker.io/library/mysql:{{version}}",
		RuntimeType:    runtimeconfig.TypeTCP,
		Port:           3306,
		Probe:          runtimeconfig.Probe{InitialDelaySeconds: 15},
		Volumes: []VolumeSpec{{Name: "data", MountPath: "/var/lib/mysql", DefaultSizeGiB: 2}},
		Files: []FileSpec{
			{
				Path:    "/etc/mysql/conf.d/yumme.cnf",
				Content: "[mysqld]\nperformance_schema = OFF\ninnodb_buffer_pool_size = 32M\ninnodb_log_buffer_size = 8M\nmax_connections = 50\ntable_open_cache = 200\n",
			},
		},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 250, CPULimitMilli: 1000, MemoryRequestMiB: 256, MemoryLimitMiB: 512,
		},
		Variables: []VariableSpec{
			{Name: "MYSQL_USER", Label: "业务用户名", DefaultValue: "yumme", Editable: true, Description: "初始化创建的业务账号。"},
			{Name: "MYSQL_DATABASE", Label: "默认数据库", DefaultValue: "app", Editable: true, Description: "初始化时创建并授权给业务账号的数据库。"},
			{Name: "MYSQL_PASSWORD", Label: "业务用户密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密码。"},
			{Name: "MYSQL_ROOT_PASSWORD", Label: "root 密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机 root 密码。"},
		},
		Backup: &BackupSpec{
			Engine:          BackupEngineMySQL,
			UsernameVar:     "MYSQL_USER",
			PasswordVar:     "MYSQL_PASSWORD",
			DatabaseVar:     "MYSQL_DATABASE",
			RootPasswordVar: "MYSQL_ROOT_PASSWORD",
			Port:            3306,
		},
		ConnectionTemplate: "mysql://{{MYSQL_USER}}:{{MYSQL_PASSWORD}}@{{host}}:{{port}}/{{MYSQL_DATABASE}}",
		ResourceNote:       "默认挂载轻量配置 /etc/mysql/conf.d/yumme.cnf（关闭 performance_schema、innodb_buffer_pool_size=32M、innodb_log_buffer_size=8M、max_connections=50、table_open_cache=200），适合个人项目与小流量场景；更高并发或大表负载可在「运行配置 → 配置文件」中按需调大参数并适当提升内存配额。",
	},
	{
		ID:             "kafka",
		Name:           "Apache Kafka",
		Category:       CategoryMQ,
		Summary:        "高吞吐分布式消息队列，以 KRaft 单节点模式运行。",
		Description:    "单节点 Kafka（KRaft 模式，无需 ZooKeeper），内部副本因子固定为 1，适合开发与轻量事件流场景。",
		DefaultVersion: "3.9.0",
		Versions:       []string{"3.9.0", "3.8.1"},
		ImageTemplate:  "docker.io/apache/kafka:{{version}}",
		RuntimeType:    runtimeconfig.TypeTCP,
		Port:           9092,
		Probe:          runtimeconfig.Probe{InitialDelaySeconds: 20},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/tmp/kraft-combined-logs", DefaultSizeGiB: 2}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 250, CPULimitMilli: 1000, MemoryRequestMiB: 384, MemoryLimitMiB: 768,
		},
		Variables: []VariableSpec{
			{Name: "KAFKA_NODE_ID", Label: "节点 ID", DefaultValue: "1", Description: "KRaft 单节点固定为 1。"},
			{Name: "KAFKA_PROCESS_ROLES", Label: "进程角色", DefaultValue: "broker,controller", Description: "单节点同时承担 broker 与 controller 角色。"},
			{Name: "KAFKA_LISTENERS", Label: "监听地址", DefaultValue: "PLAINTEXT://:9092,CONTROLLER://:9093", Description: "业务与控制器监听端口。"},
			{Name: "KAFKA_ADVERTISED_LISTENERS", Label: "广播地址", DefaultValue: "PLAINTEXT://{{host}}:9092", Description: "部署时替换为应用内网域名，客户端通过该地址访问。"},
			{Name: "KAFKA_CONTROLLER_LISTENER_NAMES", Label: "控制器监听名", DefaultValue: "CONTROLLER", Description: "控制器监听名称。"},
			{Name: "KAFKA_LISTENER_SECURITY_PROTOCOL_MAP", Label: "监听协议映射", DefaultValue: "CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT", Description: "内外监听均使用 PLAINTEXT，依赖内网隔离。"},
			{Name: "KAFKA_CONTROLLER_QUORUM_VOTERS", Label: "仲裁投票者", DefaultValue: "1@localhost:9093", Description: "单节点仲裁配置。"},
			{Name: "KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR", Label: "偏移主题副本数", DefaultValue: "1", Description: "单节点固定为 1。"},
			{Name: "KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR", Label: "事务日志副本数", DefaultValue: "1", Description: "单节点固定为 1。"},
			{Name: "KAFKA_TRANSACTION_STATE_LOG_MIN_ISR", Label: "事务日志最小 ISR", DefaultValue: "1", Description: "单节点固定为 1。"},
			{Name: "KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS", Label: "消费组重平衡延迟", DefaultValue: "0", Description: "缩短小规模场景的首轮分配等待。"},
			{Name: "KAFKA_HEAP_OPTS", Label: "JVM 堆参数", DefaultValue: "-Xmx256m -Xms128m", Description: "默认堆参数与内存限制匹配。"},
		},
		ConnectionTemplate: "{{host}}:{{port}}",
		ResourceNote:       "以 KRaft 单节点模式运行，内部副本因子固定为 1，适合开发与轻量场景；更高吞吐请上调资源限制。",
	},
	{
		ID:             "pulsar",
		Name:           "Apache Pulsar",
		Category:       CategoryMQ,
		Summary:        "云原生消息队列，以单机模式运行并开放管理端口。",
		Description:    "单机模式 Pulsar（broker + BookKeeper + ZooKeeper 合一），同时暴露 6650 业务端口与 8080 管理端口。",
		DefaultVersion: "4.0.4",
		Versions:       []string{"4.0.4", "3.3.5"},
		ImageTemplate:  "docker.io/apachepulsar/pulsar:{{version}}",
		RuntimeType:    runtimeconfig.TypeTCP,
		Port:           6650,
		ExtraPorts:     []runtimeconfig.ExtraPort{{Name: "admin", Port: 8080}},
		Probe:          runtimeconfig.Probe{InitialDelaySeconds: 30},
		Command:        []string{"bin/pulsar", "standalone"},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/pulsar/data", DefaultSizeGiB: 4}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 500, CPULimitMilli: 2000, MemoryRequestMiB: 1024, MemoryLimitMiB: 1536,
		},
		Variables: []VariableSpec{
			{Name: "PULSAR_MEM", Label: "JVM 内存参数", DefaultValue: "-Xms512m -Xmx768m -XX:MaxDirectMemorySize=256m", Description: "默认堆与堆外内存参数，与资源限制匹配。"},
		},
		ConnectionTemplate: "pulsar://{{host}}:{{port}}",
		ResourceNote:       "Apache Pulsar 单机模式基于 JVM，建议节点至少预留 1 GiB 可用内存。",
	},
	{
		ID:             "rustfs",
		Name:           "RustFS",
		Category:       CategoryStorage,
		Summary:        "Rust 实现的 S3 兼容对象存储，附带 Web 控制台。",
		Description:    "单实例 RustFS，提供 S3 兼容 API（9000）与内网控制台（9001），数据持久化到 PVC。",
		DefaultVersion: "latest",
		Versions:       []string{"latest"},
		ImageTemplate:  "docker.io/rustfs/rustfs:{{version}}",
		RuntimeType:    runtimeconfig.TypeHTTP,
		Port:           9000,
		Probe:          runtimeconfig.Probe{Path: "/health", InitialDelaySeconds: 2, PeriodSeconds: 5, TimeoutSeconds: 2, FailureThreshold: 3},
		ExtraPorts:     []runtimeconfig.ExtraPort{{Name: "console", Port: 9001}},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/data", DefaultSizeGiB: 5}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512,
		},
		Variables: []VariableSpec{
			{Name: "RUSTFS_ACCESS_KEY", Label: "Access Key", DefaultValue: "yumme", Editable: true, Description: "S3 API 访问密钥 ID。"},
			{Name: "RUSTFS_SECRET_KEY", Label: "Secret Key", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密钥。"},
			{Name: "RUSTFS_CONSOLE_ENABLE", Label: "启用控制台", DefaultValue: "true", Description: "固定开启内网控制台（9001 端口）。"},
		},
		ConnectionTemplate: "http://{{host}}:{{port}}",
	},
	{
		ID:             "grafana",
		Name:           "Grafana",
		Category:       CategoryApp,
		Summary:        "可视化监控面板，通过域名直接访问。",
		Description:    "单实例 Grafana，内置管理员账号自动生成，绑定默认域名后经 HTTPS 访问。",
		DefaultVersion: "11.6.0",
		Versions:       []string{"11.6.0", "11.5.2"},
		ImageTemplate:  "docker.io/grafana/grafana:{{version}}",
		RuntimeType:    runtimeconfig.TypeHTTP,
		Port:           3000,
		Probe:          runtimeconfig.Probe{Path: "/api/health", InitialDelaySeconds: 10, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/var/lib/grafana", DefaultSizeGiB: 2}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512,
		},
		Variables: []VariableSpec{
			{Name: "GF_SECURITY_ADMIN_USER", Label: "管理员用户名", DefaultValue: "admin", Editable: true, Description: "Grafana 初始管理员账号。"},
			{Name: "GF_SECURITY_ADMIN_PASSWORD", Label: "管理员密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密码。"},
		},
		ConnectionTemplate: "https://{{default_domain}}",
	},
	{
		ID:             "victoriametrics",
		Name:           "VictoriaMetrics",
		Category:       CategoryApp,
		Summary:        "高性价比时序数据库，适合长期指标存储。",
		Description:    "单实例 VictoriaMetrics，保留 30 天指标数据，数据持久化到 PVC。",
		DefaultVersion: "v1.115.0",
		Versions:       []string{"v1.115.0", "v1.110.0"},
		ImageTemplate:  "docker.io/victoriametrics/victoria-metrics:{{version}}",
		RuntimeType:    runtimeconfig.TypeHTTP,
		Port:           8428,
		Probe:          runtimeconfig.Probe{Path: "/health", InitialDelaySeconds: 5, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
		Args:           []string{"-storageDataPath=/storage", "-retentionPeriod=30d"},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/storage", DefaultSizeGiB: 5}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512,
		},
		Variables:          []VariableSpec{},
		ConnectionTemplate: "http://{{host}}:{{port}}",
	},
	{
		ID:             "victorialogs",
		Name:           "VictoriaLogs",
		Category:       CategoryApp,
		Summary:        "开箱即用的日志数据库，适合集中式日志检索。",
		Description:    "单实例 VictoriaLogs，保留 14 天日志数据，数据持久化到 PVC。",
		DefaultVersion: "v1.20.0-victorialogs",
		Versions:       []string{"v1.20.0-victorialogs", "v1.18.0-victorialogs"},
		ImageTemplate:  "docker.io/victoriametrics/victoria-logs:{{version}}",
		RuntimeType:    runtimeconfig.TypeHTTP,
		Port:           9428,
		Probe:          runtimeconfig.Probe{Path: "/health", InitialDelaySeconds: 5, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
		Args:           []string{"-storageDataPath=/victoria-logs-data", "-retentionPeriod=14d"},
		Volumes:        []VolumeSpec{{Name: "data", MountPath: "/victoria-logs-data", DefaultSizeGiB: 5}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512,
		},
		Variables:          []VariableSpec{},
		ConnectionTemplate: "http://{{host}}:{{port}}",
	},
	{
		ID:             "gitea",
		Name:           "Gitea",
		Category:       CategoryApp,
		Summary:        "轻量级自托管 Git 代码托管服务，内置 SQLite 与 HTTPS 访问。",
		Description:    "单实例 Gitea（rootless 镜像 + 内置 SQLite），启动时自动初始化配置、数据库迁移与初始管理员账号，仅通过 HTTPS 访问并关闭内置 SSH。",
		DefaultVersion: "1.25.4-rootless",
		Versions:       []string{"1.25.4-rootless", "1.24.6-rootless"},
		ImageTemplate:  "docker.io/gitea/gitea:{{version}}",
		RuntimeType:    runtimeconfig.TypeHTTP,
		Port:           3000,
		Probe:          runtimeconfig.Probe{Path: "/api/healthz", InitialDelaySeconds: 15, PeriodSeconds: 10, TimeoutSeconds: 3, FailureThreshold: 3},
		Command:        []string{"sh", "-ec"},
		Args: []string{`mkdir -p "$(dirname "$GITEA_APP_INI")" /var/lib/gitea/data /var/lib/gitea/git/repositories /var/lib/gitea/log
if [ ! -f "$GITEA_APP_INI" ]; then
  touch "$GITEA_APP_INI"
  chmod 600 "$GITEA_APP_INI"
fi
if [ -z "${GITEA__security__SECRET_KEY:-}" ] && ! grep -Eq '^[[:space:]]*SECRET_KEY[[:space:]]*=' "$GITEA_APP_INI"; then
  v="$(gitea generate secret SECRET_KEY)"
  export GITEA__security__SECRET_KEY="$v"
fi
if [ -z "${GITEA__security__INTERNAL_TOKEN:-}" ] && ! grep -Eq '^[[:space:]]*INTERNAL_TOKEN[[:space:]]*=' "$GITEA_APP_INI"; then
  v="$(gitea generate secret INTERNAL_TOKEN)"
  export GITEA__security__INTERNAL_TOKEN="$v"
fi
if [ -z "${GITEA__oauth2__JWT_SECRET:-}" ] && ! grep -Eq '^[[:space:]]*JWT_SECRET[[:space:]]*=' "$GITEA_APP_INI"; then
  v="$(gitea generate secret JWT_SECRET)"
  export GITEA__oauth2__JWT_SECRET="$v"
fi
if [ -z "${GITEA__server__LFS_JWT_SECRET:-}" ] && ! grep -Eq '^[[:space:]]*LFS_JWT_SECRET[[:space:]]*=' "$GITEA_APP_INI"; then
  v="$(gitea generate secret LFS_JWT_SECRET)"
  export GITEA__server__LFS_JWT_SECRET="$v"
fi
if command -v environment-to-ini >/dev/null 2>&1; then
  environment-to-ini -o "$GITEA_APP_INI"
else
  /usr/local/bin/docker-setup.sh
fi
gitea -c "$GITEA_APP_INI" migrate
if [ ! -f /var/lib/gitea/data/.yumme-admin-initialized ]; then
  out="$(gitea -c "$GITEA_APP_INI" admin user create --username="$GITEA_ADMIN_USER" --password="$GITEA_ADMIN_PASSWORD" --email="$GITEA_ADMIN_EMAIL" --admin --must-change-password=false 2>&1)" || {
    case "$out" in
      *"already exists"*) ;;
      *) printf '%s\n' "$out" >&2; exit 1 ;;
    esac
  }
  touch /var/lib/gitea/data/.yumme-admin-initialized
fi
if command -v dumb-init >/dev/null 2>&1; then
  exec dumb-init -- gitea -c "$GITEA_APP_INI" web
fi
exec gitea -c "$GITEA_APP_INI" web`},
		Volumes: []VolumeSpec{{Name: "data", MountPath: "/var/lib/gitea", DefaultSizeGiB: 5}},
		DefaultResources: runtimeconfig.Resources{
			CPURequestMilli: 200, CPULimitMilli: 1000, MemoryRequestMiB: 256, MemoryLimitMiB: 512,
		},
		Variables: []VariableSpec{
			{Name: "GITEA_ADMIN_USER", Label: "管理员用户名", DefaultValue: "gitea-admin", Editable: true, Description: "首次启动自动创建的初始管理员账号（不可使用 Gitea 保留名如 admin）。"},
			{Name: "GITEA_ADMIN_EMAIL", Label: "管理员邮箱", DefaultValue: "admin@example.com", Editable: true, Description: "初始管理员账号使用的邮箱地址（须符合标准域名格式）。"},
			{Name: "GITEA_ADMIN_PASSWORD", Label: "管理员密码", Sensitive: true, AutoGenerate: true, Description: "部署时自动生成的 24 位随机密码，用于初始管理员登录。"},
			{Name: "GITEA_WORK_DIR", Label: "工作目录", DefaultValue: "/var/lib/gitea", Description: "Gitea 数据与仓库持久化根目录。"},
			{Name: "GITEA_CUSTOM", Label: "自定义目录", DefaultValue: "/var/lib/gitea/custom", Description: "固定指向持久卷内子目录。"},
			{Name: "GITEA_APP_INI", Label: "配置文件路径", DefaultValue: "/var/lib/gitea/custom/conf/app.ini", Description: "将 app.ini 持久化到数据卷，重启或升级后保留密钥与配置。"},
			{Name: "GITEA__database__DB_TYPE", Label: "数据库类型", DefaultValue: "sqlite3", Description: "单实例默认使用内置 SQLite 数据库。"},
			{Name: "GITEA__database__PATH", Label: "SQLite 路径", DefaultValue: "/var/lib/gitea/data/gitea.db", Description: "SQLite 数据库文件保存在持久卷内。"},
			{Name: "GITEA__repository__ROOT", Label: "仓库根目录", DefaultValue: "/var/lib/gitea/git/repositories", Description: "Git 仓库数据保存在持久卷内。"},
			{Name: "GITEA__server__DOMAIN", Label: "站点域名", DefaultValue: "{{default_domain}}", Description: "部署时替换为应用默认域名。"},
			{Name: "GITEA__server__ROOT_URL", Label: "站点根地址", DefaultValue: "https://{{default_domain}}/", Description: "部署时替换为应用默认 HTTPS 根地址。"},
			{Name: "GITEA__server__HTTP_PORT", Label: "HTTP 端口", DefaultValue: "3000", Description: "容器内 Web 服务监听端口。"},
			{Name: "GITEA__server__DISABLE_SSH", Label: "关闭内置 SSH", DefaultValue: "true", Description: "仅通过 HTTPS 入口访问，关闭内置 SSH 服务。"},
			{Name: "GITEA__security__INSTALL_LOCK", Label: "锁定安装向导", DefaultValue: "true", Description: "跳过首次 Web 安装页，启动即用。"},
			{Name: "GITEA__service__DISABLE_REGISTRATION", Label: "关闭自助注册", DefaultValue: "true", Description: "默认关闭公网自助注册，仅管理员创建用户；如需开放可在运行配置中改为 false。"},
		},
		ConnectionTemplate: "https://{{default_domain}}",
		ResourceNote:       "使用官方 rootless 镜像与内置 SQLite，仅启用 HTTPS 访问并关闭内置 SSH；大仓库或多人并发推送建议调高内存与存储配额。",
	},
}

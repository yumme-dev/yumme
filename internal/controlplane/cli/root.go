// Package cli 装配控制面服务和实例管理命令。
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/yumme-dev/yumme/internal/controlplane/server"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"github.com/yumme-dev/yumme/internal/lib/observability"
	"github.com/yumme-dev/yumme/internal/lib/startupconfig"
	"golang.org/x/term"
)

func Execute(ctx context.Context, args []string, assets fs.FS) error {
	settings, err := startupconfig.Load(args)
	if err != nil {
		return err
	}
	command := NewRoot(assets, settings)
	command.SetArgs(args)
	return command.ExecuteContext(ctx)
}

func NewRoot(assets fs.FS, settings map[string]any) *cobra.Command {
	root, _ := newRootWithConfig(assets, settings)
	return root
}

func newRootWithConfig(assets fs.FS, settings map[string]any) (*cobra.Command, *viper.Viper) {
	root, config := startupconfig.NewCommand("yumme-server", "Yumme 控制面", settings)
	root.Version = buildinfo.String()
	config.SetDefault("database-url", "postgres://demo:demo@localhost:5432/demo?sslmode=disable")
	config.SetDefault("redis-addr", "localhost:6379")
	config.SetDefault("public-addr", "127.0.0.1:8080")
	config.SetDefault("admin-addr", "127.0.0.1:8082")
	config.SetDefault("worker-addr", "127.0.0.1:8443")
	root.PersistentFlags().String("database-url", config.GetString("database-url"), "PostgreSQL 连接地址")
	_ = config.BindPFlag("database-url", root.PersistentFlags().Lookup("database-url"))
	migrate := &cobra.Command{Use: "migrate", Short: "执行带锁的版本化数据库迁移", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		db, err := store.Open(cmd.Context(), config.GetString("database-url"))
		if err != nil {
			return err
		}
		defer store.Close(db)
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "数据库迁移完成")
		return err
	}}
	admin := &cobra.Command{Use: "admin", Short: "本机实例管理"}
	var username string
	var passwordStdin bool
	initAdmin := &cobra.Command{Use: "init", Short: "在本机创建唯一首位全局管理员", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		password, err := readPassword(cmd, passwordStdin)
		if err != nil {
			return err
		}
		db, err := store.Open(cmd.Context(), config.GetString("database-url"))
		if err != nil {
			return err
		}
		defer store.Close(db)
		access, err := authorization.NewAccess(db)
		if err != nil {
			return err
		}
		service, err := identity.NewService(db, access)
		if err != nil {
			return err
		}
		user, err := service.InitializeAdmin(cmd.Context(), username, password)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(user)
	}}
	initAdmin.Flags().StringVar(&username, "username", "", "管理员用户名")
	initAdmin.Flags().BoolVar(&passwordStdin, "password-stdin", false, "从标准输入读取密码，避免命令历史或进程参数泄露")
	_ = initAdmin.MarkFlagRequired("username")
	admin.AddCommand(initAdmin, newBootstrapClusterCommand(config), newAdminHtpasswdCommand(), NewAdminResetTOTPCommand())
	serve := &cobra.Command{Use: "serve", Short: "启动正式产品控制面", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		obs, err := observability.Start(cmd.Context(), observability.Options{ServiceName: "yumme-control-plane", OTLPEndpoint: config.GetString("otel-endpoint"), MetricsPull: config.GetBool("metrics-pull"), LogLevel: config.GetString("log-level")})
		if err != nil {
			return err
		}
		// 退出时冲刷遥测；带超时的 ctx 必须在退出那一刻创建，进程长期运行后
		// 提前创建的 ctx 早已过期，Shutdown 会全部失败。
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = obs.Shutdown(shutdownCtx)
		}()
		product, err := server.Open(cmd.Context(), server.Config{DatabaseURL: config.GetString("database-url"), RedisAddress: config.GetString("redis-addr"), PublicBaseURL: config.GetString("public-base-url"), MasterKey: config.GetString("master-key"), ObjectStoreEndpoint: config.GetString("object-store-endpoint"), ObjectStoreBucket: config.GetString("object-store-bucket"), ObjectStoreRegion: config.GetString("object-store-region"), ObjectStoreAccessKey: config.GetString("object-store-access-key"), ObjectStoreSecretKey: config.GetString("object-store-secret-key"), VictoriaLogsURL: config.GetString("victoria-logs-url"), VictoriaMetricsURL: config.GetString("victoria-metrics-url"), VictoriaToken: config.GetString("victoria-token"), WorkerCACertificatePath: config.GetString("worker-ca-cert"), WorkerCAPrivateKeyPath: config.GetString("worker-ca-key"), AllowLocalHTTP: config.GetBool("allow-local-http"), BehindTLSProxy: config.GetBool("behind-tls-proxy"), DisableSystemStatus: config.GetBool("disable-system-status"), UpgradeImagePrefix: config.GetString("upgrade-image-prefix"), UpgradeCheckDisabled: config.GetBool("disable-upgrade-check"), TrustedProxyCIDRs: config.GetStringSlice("trusted-proxy-cidrs"), OutboundAllowPrivateCIDRs: config.GetStringSlice("outbound-allow-private-cidrs"), OutboundAllowHosts: config.GetStringSlice("outbound-allow-hosts"), Obs: obs}, assets)
		if err != nil {
			return err
		}
		defer product.Close()
		var workerServer *http.Server
		if product.WorkerHandler != nil {
			if config.GetString("worker-cert") == "" || config.GetString("worker-key") == "" {
				return errors.New("启用 worker CA 时必须配置 worker HTTPS 服务端证书和私钥")
			}
			tlsConfig, err := product.WorkerTLSConfig()
			if err != nil {
				return err
			}
			// Hot-reload the worker server certificate: the reloader stats
			// the cert/key files on handshakes past its TTL and serves the
			// renewed pair without restarting the listener; startup fails
			// fast on a missing or invalid pair.
			reloader, err := server.NewCertReloader(config.GetString("worker-cert"), config.GetString("worker-key"))
			if err != nil {
				return err
			}
			tlsConfig.GetCertificate = reloader.GetCertificate
			workerServer = &http.Server{Addr: config.GetString("worker-addr"), Handler: obs.HTTPHandler("yumme-worker-gateway", product.WorkerHandler), TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
		} else if config.GetString("worker-cert") != "" || config.GetString("worker-key") != "" {
			return errors.New("配置 worker HTTPS 证书时必须同时配置 worker CA")
		}
		// 业务超时预算在路由层（/transfer 传输自带 10 分钟截止，其余 30s），
		// 服务器级只保留慢速连接的头部与空闲防护。
		httpServer := &http.Server{Addr: config.GetString("public-addr"), Handler: obs.HTTPHandler("yumme-control-plane", product.Handler), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
		adminServer := &http.Server{Addr: config.GetString("admin-addr"), Handler: product.AdminHandler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
		errorsChannel := make(chan error, 3)
		go func() { errorsChannel <- httpServer.ListenAndServe() }()
		go func() { errorsChannel <- adminServer.ListenAndServe() }()
		if workerServer != nil {
			go func() {
				// Empty cert/key paths: TLSConfig.GetCertificate supplies the
				// live certificate dynamically on every handshake, so renewed
				// files are picked up without restarting the listener.
				errorsChannel <- workerServer.ListenAndServeTLS("", "")
			}()
		}
		var runErr error
		select {
		case err := <-errorsChannel:
			if !errors.Is(err, http.ErrServerClosed) {
				runErr = err
			}
		case <-cmd.Context().Done():
		}
		// 优雅退出顺序：先翻转就绪探针（负载均衡立即停止引流），再终结终端
		// 会话（浏览器 WebSocket 关闭 + CLOSE 命令仍经存活 worker 流送达），
		// 然后关网关，最后三个监听并发 Shutdown。终端 CLOSE 若晚于网关关闭
		// 就送不出去；三监听并发共享同一 10s 预算，一条慢速 /transfer 流不再
		// 拖住 admin/worker 监听的退出。
		product.MarkDraining()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		product.CloseTerminals()
		if product.WorkerGateway != nil {
			product.WorkerGateway.Close()
		}
		var shutdownWG sync.WaitGroup
		var workerErr, publicErr, adminErr error
		if workerServer != nil {
			shutdownWG.Add(1)
			go func() {
				defer shutdownWG.Done()
				workerErr = workerServer.Shutdown(shutdown)
			}()
		}
		shutdownWG.Add(1)
		go func() {
			defer shutdownWG.Done()
			publicErr = httpServer.Shutdown(shutdown)
		}()
		shutdownWG.Add(1)
		go func() {
			defer shutdownWG.Done()
			adminErr = adminServer.Shutdown(shutdown)
		}()
		shutdownWG.Wait()
		return errors.Join(runErr, workerErr, publicErr, adminErr)
	}}
	for _, flag := range []struct{ name, description string }{
		{"redis-addr", "Redis 地址或 redis(s) URL"}, {"public-addr", "HTTP 监听地址"}, {"public-base-url", "明确的公开站点根 URL，不从请求头推断"},
		{"object-store-endpoint", "S3 兼容对象存储（默认 RustFS）的 API 根地址，保存源码归档；必须 HTTPS，--allow-local-http 仅放行回环地址"},
		{"object-store-bucket", "保存源码归档的桶，必须预先创建"},
		{"object-store-region", "签名区域，默认 us-east-1（RustFS 不校验）"},
		{"object-store-access-key", "对象存储访问密钥 ID（推荐使用环境变量）"},
		{"object-store-secret-key", "对象存储访问密钥（推荐使用环境变量）"},
		{"victoria-logs-url", "VictoriaLogs HTTP 根地址；构建/运行日志与事件写入外部存储，留空时使用进程内内存存储（重启即失）"},
		{"victoria-metrics-url", "VictoriaMetrics HTTP 根地址；运行时指标写入外部存储，留空时使用进程内内存存储（重启即失）"},
		{"victoria-token", "VictoriaLogs/VictoriaMetrics 可选共享 Bearer 令牌（推荐使用环境变量）"},
		{"upgrade-image-prefix", "平台自升级镜像仓库前缀（留空为默认 ghcr.io/yumme-dev）"},
		{"worker-ca-cert", "独立worker签发CA证书路径（留空禁用登记）"},
		{"worker-ca-key", "独立worker签发CA私钥路径，仅本进程可读"},
		{"worker-addr", "worker 专用 HTTPS 监听地址（默认127.0.0.1:8443）"},
		{"worker-cert", "worker 监听器服务端 TLS 证书路径"},
		{"worker-key", "worker 监听器服务端 TLS 私钥路径"},
		{"admin-addr", "管理监听地址：/healthz、/readyz 与 /metrics，默认只绑回环，公网不可达（默认127.0.0.1:8082）"},
	} {
		serve.Flags().String(flag.name, config.GetString(flag.name), flag.description)
		_ = config.BindPFlag(flag.name, serve.Flags().Lookup(flag.name))
	}
	// Keep the root out of generated help text even when MASTER_KEY is set.
	serve.Flags().String("master-key", "", "Base64 编码的 32 字节实例主密钥，推荐使用 MASTER_KEY 环境变量")
	_ = config.BindPFlag("master-key", serve.Flags().Lookup("master-key"))
	serve.Flags().Bool("allow-local-http", false, "仅开发时允许回环地址HTTP，生产必须HTTPS")
	_ = config.BindPFlag("allow-local-http", serve.Flags().Lookup("allow-local-http"))
	serve.Flags().Bool("metrics-pull", config.GetBool("metrics-pull"), "在管理端口暴露 /metrics 供 Prometheus 抓取（pull 通道）")
	_ = config.BindPFlag("metrics-pull", serve.Flags().Lookup("metrics-pull"))
	serve.Flags().Bool("behind-tls-proxy", false, "公网入口由可信反向代理终止HTTPS（docs/operations.md §4），应用收到代理转发请求")
	_ = config.BindPFlag("behind-tls-proxy", serve.Flags().Lookup("behind-tls-proxy"))
	serve.Flags().Bool("disable-system-status", false, "关闭「全局管理 → 系统状态」预设只读观测（托管控制面版适用；自部署默认开启）")
	_ = config.BindPFlag("disable-system-status", serve.Flags().Lookup("disable-system-status"))
	serve.Flags().Bool("disable-upgrade-check", false, "关闭平台新版本在线检查（离线部署适用；不影响手动触发的升级）")
	_ = config.BindPFlag("disable-upgrade-check", serve.Flags().Lookup("disable-upgrade-check"))
	serve.Flags().StringSlice("trusted-proxy-cidrs", nil, "可信反向代理网段（CIDR，逗号分隔或可重复）：命中时登录与匿名端点频控按 X-Forwarded-For 右起第一个不可信地址计数")
	_ = config.BindPFlag("trusted-proxy-cidrs", serve.Flags().Lookup("trusted-proxy-cidrs"))
	// 出口私网例外按用途隔离（storage/notification/smtp/registry）：默认只放行公网
	// HTTPS，登记条目仅解封对应用途的私网地址/主机，格式 <purpose>=<cidr|host>。
	serve.Flags().StringSlice("outbound-allow-private-cidrs", nil, "出口私网网段例外（逗号分隔或可重复，格式 <purpose>=<cidr>，purpose 取 storage/notification/smtp/registry）：仅解封对应用途的私网目标")
	_ = config.BindPFlag("outbound-allow-private-cidrs", serve.Flags().Lookup("outbound-allow-private-cidrs"))
	serve.Flags().StringSlice("outbound-allow-hosts", nil, "出口私网主机例外（逗号分隔或可重复，格式 <purpose>=<host>，支持精确主机或 .后缀 / *.后缀）：仅解封对应用途的私网主机")
	_ = config.BindPFlag("outbound-allow-hosts", serve.Flags().Lookup("outbound-allow-hosts"))
	versionCmd := &cobra.Command{Use: "version", Short: "输出控制面版本信息", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), buildinfo.String())
		return err
	}}
	root.AddCommand(migrate, admin, serve, versionCmd)
	root.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	return root, config
}

func readPassword(cmd *cobra.Command, fromStdin bool) (string, error) {
	if fromStdin {
		reader := bufio.NewReader(io.LimitReader(cmd.InOrStdin(), 130))
		value, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r"), nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("非交互终端请使用 --password-stdin，不支持明文密码参数")
	}
	_, _ = fmt.Fprint(cmd.ErrOrStderr(), "管理员密码（不会回显）：")
	value, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(cmd.ErrOrStderr(), "再次输入密码：")
	confirmation, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", err
	}
	if string(value) != string(confirmation) {
		return "", errors.New("两次密码不一致")
	}
	return string(value), nil
}

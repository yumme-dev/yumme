package clientcli

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func (a *clientApp) statusCommand() *cobra.Command {
	var envID, deploymentName string
	cmd := &cobra.Command{Use: "status", Short: "查看当前目录关联应用的运行状态", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		return c.runtimeStatus(cmd, ws, app, envID, deploymentName)
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	return cmd
}

func (a *clientApp) metricsCommand() *cobra.Command {
	var since, until, envID, deploymentName, pod string
	cmd := &cobra.Command{Use: "metrics", Short: "读取当前目录关联应用的 CPU、内存、网络 IO 与磁盘 IO 采样", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		podUID := pod
		if podUID != "" {
			// Resolve a pod name into its UID for the metrics drilldown; an
			// unmatched value is passed through as a UID unchanged.
			listRes, err := c.deployment.ListRuntimePods(cmd.Context(), auth(c.token, &platformv1.ListRuntimePodsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName}))
			if err != nil {
				return rpcError(err)
			}
			for _, p := range listRes.Msg.GetPods() {
				if p.GetName() == pod && p.GetUid() != "" {
					podUID = p.GetUid()
					break
				}
			}
		}
		res, err := c.deployment.GetRuntimeMetrics(cmd.Context(), auth(c.token, &platformv1.GetRuntimeMetricsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName, PodUid: podUID, Since: since, Until: until}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, res.Msg)
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 起始时间")
	cmd.Flags().StringVar(&until, "until", "", "RFC3339 截止时间")
	cmd.Flags().StringVar(&pod, "pod", "", "可选 Pod 名称或 UID；留空返回整个部署槽位的采样")
	return cmd
}

// podsCommand groups the pod-level observation commands: the default listing,
// Kubernetes event inspection, and single-pod restart.
func (a *clientApp) podsCommand() *cobra.Command {
	var envID, deploymentName string
	cmd := &cobra.Command{Use: "pods", Short: "查看当前目录关联应用的运行实例（Pod）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		res, err := c.deployment.ListRuntimePods(cmd.Context(), auth(c.token, &platformv1.ListRuntimePodsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, res.Msg)
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")

	var eventsEnv, eventsDeployment string
	var eventsLimit int32
	events := &cobra.Command{Use: "events POD_NAME", Short: "读取指定运行实例的 Kubernetes 事件", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		res, err := c.deployment.ListRuntimePodEvents(cmd.Context(), auth(c.token, &platformv1.ListRuntimePodEventsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: eventsEnv, DeploymentName: eventsDeployment, PodName: args[0], Limit: eventsLimit}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, res.Msg)
	}}
	events.Flags().Int32Var(&eventsLimit, "limit", 0, "事件条数上限；0 由服务端决定")
	events.Flags().StringVar(&eventsEnv, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	events.Flags().StringVar(&eventsDeployment, "deployment", "", "目标部署标识（slug）；留空使用默认部署")

	var restartEnv, restartDeployment, podUID string
	restart := &cobra.Command{Use: "restart POD_NAME", Short: "重启单个运行实例（Pod）", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		res, err := c.deployment.RestartRuntimePod(cmd.Context(), auth(c.token, &platformv1.RestartRuntimePodRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: restartEnv, DeploymentName: restartDeployment, PodName: args[0], PodUid: podUID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, res.Msg)
	}}
	restart.Flags().StringVar(&podUID, "uid", "", "可选 Pod UID；提供时仅当实例未被重建才执行")
	restart.Flags().StringVar(&restartEnv, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	restart.Flags().StringVar(&restartDeployment, "deployment", "", "目标部署标识（slug）；留空使用默认部署")

	cmd.AddCommand(events, restart)
	return cmd
}

func (a *clientApp) currentProject() (*apiClient, string, string, error) {
	c, p, err := a.client()
	if err != nil {
		return nil, "", "", err
	}
	dir, err := projectDirectory(".")
	if err != nil {
		return nil, "", "", configError(err)
	}
	ws, app, err := a.projectTarget(p, dir)
	return c, ws, app, err
}

func (c *apiClient) runtimeStatus(cmd *cobra.Command, ws, app, envID, deploymentName string) error {
	res, err := c.deployment.GetRuntimeStatus(cmd.Context(), auth(c.token, &platformv1.GetRuntimeStatusRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName}))
	if err != nil {
		return rpcError(err)
	}
	return output(cmd, res.Msg)
}

func parseSinceFlag(raw string) (int64, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, "", nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return 0, ts.UTC().Format(time.RFC3339Nano), nil
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs > 0 {
		return secs, "", nil
	}
	if dur, err := time.ParseDuration(raw); err == nil && dur > 0 {
		secs := int64(math.Ceil(dur.Seconds()))
		if secs < 1 {
			secs = 1
		}
		return secs, "", nil
	}
	return 0, "", fail("INVALID_ARGUMENT", 2, false, "--since 必须为 RFC3339 时间、正整数秒数或时长（如 5m）")
}

func lastLogTimestamp(content []byte) (time.Time, bool) {
	lines := bytes.Split(content, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(string(lines[i]))
		if line == "" {
			continue
		}
		token := line
		if idx := strings.IndexAny(line, " \t"); idx >= 0 {
			token = line[:idx]
		}
		if ts, err := time.Parse(time.RFC3339Nano, token); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func (a *clientApp) logsCommand() *cobra.Command {
	var buildID, podName, container, since, envID, deploymentName string
	var tail int32
	var previous, follow, asJSON bool
	cmd := &cobra.Command{Use: "logs", Short: "读取当前目录关联应用的日志", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		// 旧版默认输出原始日志文本；--json 与显式 --output json 输出完整响应。
		if cmd.Flags().Changed("output") && outputFormat(cmd) == "json" {
			asJSON = true
		}
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		if buildID != "" {
			if podName != "" || container != "" || since != "" || previous || envID != "" || deploymentName != "" {
				return fail("INVALID_ARGUMENT", 2, false, "环境、Pod、容器、时间与 --previous 选项用于运行日志")
			}
			return a.buildLogs(cmd, c, ws, app, buildID, 0, tail, follow)
		}
		if tail < 0 {
			return fail("INVALID_ARGUMENT", 2, false, "--tail 不能为负数")
		}
		sinceSeconds, sinceTime, err := parseSinceFlag(since)
		if err != nil {
			return err
		}
		for {
			reqTime := time.Now().UTC()
			res, err := c.deployment.GetRuntimeLogs(cmd.Context(), auth(c.token, &platformv1.GetRuntimeLogsRequest{
				WorkspaceId:    ws,
				ApplicationId:  app,
				EnvironmentId:  envID,
				DeploymentName: deploymentName,
				PodName:        podName,
				Container:      container,
				TailLines:      tail,
				SinceSeconds:   sinceSeconds,
				SinceTime:      sinceTime,
				Previous:       previous,
			}))
			if err != nil {
				return rpcError(err)
			}
			if asJSON {
				if !follow || len(res.Msg.Content) > 0 {
					if err := output(cmd, res.Msg); err != nil {
						return err
					}
				}
			} else if len(res.Msg.Content) > 0 {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), string(res.Msg.Content)); err != nil {
					return err
				}
			}
			if !follow {
				return nil
			}
			if ts, ok := lastLogTimestamp(res.Msg.Content); ok {
				sinceTime = ts.Add(time.Nanosecond).UTC().Format(time.RFC3339Nano)
				sinceSeconds = 0
			} else if sinceTime == "" || len(res.Msg.Content) > 0 {
				sinceTime = reqTime.Format(time.RFC3339Nano)
				sinceSeconds = 0
			}
			if err := waitContext(cmd, 2*time.Second); err != nil {
				return err
			}
			c, err = a.clientForServer(c.base)
			if err != nil {
				return err
			}
		}
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	cmd.Flags().StringVar(&buildID, "build", "", "查看指定构建的日志")
	cmd.Flags().StringVar(&podName, "pod", "", "目标 Pod 名称；留空自动选择首个可用 Pod")
	cmd.Flags().StringVar(&container, "container", "", "目标容器名称")
	cmd.Flags().Int32Var(&tail, "tail", 200, "返回的尾部日志行数")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 起始时间、整数秒数或时长（如 5m）")
	cmd.Flags().BoolVar(&previous, "previous", false, "读取上次重启容器的日志")
	cmd.Flags().BoolVar(&follow, "follow", false, "每 2 秒轮询增量运行日志")
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 格式输出完整响应（含 pods 列表）")
	return cmd
}

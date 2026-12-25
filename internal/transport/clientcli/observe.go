package clientcli

import (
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
	var since, until, envID, deploymentName string
	cmd := &cobra.Command{Use: "metrics", Short: "读取当前目录关联应用的 CPU 与内存采样", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		res, err := c.deployment.GetRuntimeMetrics(cmd.Context(), auth(c.token, &platformv1.GetRuntimeMetricsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName, Since: since, Until: until}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, res.Msg)
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 起始时间")
	cmd.Flags().StringVar(&until, "until", "", "RFC3339 截止时间")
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

func (a *clientApp) logsCommand() *cobra.Command {
	var buildID, cursor, since, until, releaseID, envID, deploymentName string
	var limit int32
	var follow bool
	cmd := &cobra.Command{Use: "logs", Short: "读取当前目录关联应用的日志", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, ws, app, err := a.currentProject()
		if err != nil {
			return err
		}
		if buildID != "" {
			if since != "" || until != "" || releaseID != "" || envID != "" || deploymentName != "" {
				return fail("INVALID_ARGUMENT", 2, false, "环境、时间与发布筛选选项用于运行日志")
			}
			if cursor != "" {
				return fail("INVALID_ARGUMENT", 2, false, "--cursor 用于运行日志；按序号续读构建日志请使用 yumme build logs --after")
			}
			return a.buildLogs(cmd, c, ws, app, buildID, 0, limit, follow)
		}
		for {
			res, err := c.deployment.GetRuntimeLogs(cmd.Context(), auth(c.token, &platformv1.GetRuntimeLogsRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName, Cursor: cursor, Limit: limit, Since: since, Until: until, ReleaseId: releaseID}))
			if err != nil {
				return rpcError(err)
			}
			if !follow || len(res.Msg.Chunks) > 0 {
				if err := output(cmd, res.Msg); err != nil || !follow {
					return err
				}
			}
			next := res.Msg.GetResumeCursor()
			if len(res.Msg.Chunks) > 0 && (next == "" || next == cursor) {
				return fail("INVALID_RESPONSE", 1, false, "控制面未返回新的续读游标")
			}
			if next != "" {
				cursor = next
			}
			if res.Msg.GetNextCursor() == "" {
				if err := waitContext(cmd, time.Second); err != nil {
					return err
				}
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
	cmd.Flags().StringVar(&cursor, "cursor", "", "从返回的运行日志游标继续读取")
	cmd.Flags().StringVar(&releaseID, "release", "", "按来源发布 ID 筛选运行日志")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 起始时间")
	cmd.Flags().StringVar(&until, "until", "", "RFC3339 截止时间")
	cmd.Flags().Int32Var(&limit, "limit", 100, "单次读取的日志块数")
	cmd.Flags().BoolVar(&follow, "follow", false, "连续读取 JSON 行")
	return cmd
}

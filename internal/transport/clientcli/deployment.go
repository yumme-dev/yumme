package clientcli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

type expectedFlags struct {
	generation, config, policy int64
	serving, key               string
}

func (f *expectedFlags) bind(cmd *cobra.Command, policy bool) {
	cmd.Flags().Int64Var(&f.generation, "expected-generation", 0, "预期运行 generation")
	cmd.Flags().Int64Var(&f.config, "expected-config-revision", 0, "预期配置版本")
	cmd.Flags().StringVar(&f.serving, "expected-serving-release", "", "预期正在服务的 release ID；首次部署可为空")
	cmd.Flags().StringVar(&f.key, "idempotency-key", "", "重试沿用同一键与输入")
	_ = cmd.MarkFlagRequired("expected-generation")
	_ = cmd.MarkFlagRequired("expected-config-revision")
	_ = cmd.MarkFlagRequired("expected-serving-release")
	if policy {
		cmd.Flags().Int64Var(&f.policy, "policy-revision", 0, "预期执行策略版本")
		_ = cmd.MarkFlagRequired("policy-revision")
	}
}
func (f expectedFlags) expected() *platformv1.ExpectedRuntime {
	return &platformv1.ExpectedRuntime{Generation: f.generation, ServingReleaseId: f.serving, ConfigRevision: f.config}
}
func (a *clientApp) deploymentCommand() *cobra.Command {
	root, envID, deployName := a.deploySourceCommand()
	status := &cobra.Command{Use: "status", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		return c.runtimeStatus(cmd, w, id, *envID, *deployName)
	}}
	get := &cobra.Command{Use: "get OPERATION_ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		r, e := c.deployment.GetDeployment(cmd.Context(), auth(c.token, &platformv1.GetDeploymentRequest{WorkspaceId: w, ApplicationId: id, OperationId: args[0]}))
		if e != nil {
			return rpcError(e)
		}
		return output(cmd, r.Msg)
	}}
	var limit int32
	var cursor string
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		r, e := c.deployment.ListDeployments(cmd.Context(), auth(c.token, &platformv1.ListDeploymentsRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, DeploymentName: *deployName, Limit: limit, Cursor: cursor}))
		if e != nil {
			return rpcError(e)
		}
		return output(cmd, r.Msg)
	}}
	list.Flags().Int32Var(&limit, "limit", 50, "分页大小")
	list.Flags().StringVar(&cursor, "cursor", "", "分页游标")
	var f expectedFlags
	var runtimeRevision int64
	var createImage, createRegistry string
	create := &cobra.Command{Use: "create [ARTIFACT_ID]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if createImage != "" && len(args) > 0 {
			return fail("INVALID_ARGUMENT", 2, false, "--image 与位置参数 ARTIFACT_ID 只能提供一个")
		}
		if createImage == "" && len(args) == 0 {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 ARTIFACT_ID 或 --image 镜像引用")
		}
		if createRegistry != "" && createImage == "" {
			return fail("INVALID_ARGUMENT", 2, false, "--registry 仅在与 --image 一起使用时有效")
		}
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		key, e := mutationKey(cmd, f.key)
		if e != nil {
			return e
		}
		var artifactID string
		if len(args) > 0 {
			artifactID = args[0]
		}
		r, e := c.deployment.CreateDeployment(cmd.Context(), auth(c.token, &platformv1.CreateDeploymentRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, DeploymentName: *deployName, ArtifactId: artifactID, ImageRef: createImage, RegistryId: createRegistry, RuntimeConfigRevision: runtimeRevision, ExpectedPolicyRevision: f.policy, Expected: f.expected(), IdempotencyKey: key}))
		if e != nil {
			return rpcError(e)
		}
		return output(cmd, r.Msg)
	}}
	f.bind(create, true)
	create.Flags().Int64Var(&runtimeRevision, "runtime-revision", 0, "要发布的运行配置版本")
	_ = create.MarkFlagRequired("runtime-revision")
	create.Flags().StringVar(&createImage, "image", "", "直接发布的 OCI 镜像引用，替代 ARTIFACT_ID")
	create.Flags().StringVar(&createRegistry, "registry", "", "托管镜像仓库 ID，为私有镜像提供拉取凭据；仅与 --image 搭配")
	var rb expectedFlags
	rollback := &cobra.Command{Use: "rollback RELEASE_ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		key, e := mutationKey(cmd, rb.key)
		if e != nil {
			return e
		}
		r, e := c.deployment.RollbackDeployment(cmd.Context(), auth(c.token, &platformv1.RollbackDeploymentRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, DeploymentName: *deployName, TargetReleaseId: args[0], ExpectedPolicyRevision: rb.policy, Expected: rb.expected(), IdempotencyKey: key}))
		if e != nil {
			return rpcError(e)
		}
		return output(cmd, r.Msg)
	}}
	rb.bind(rollback, true)
	var pv expectedFlags
	var previewArtifact, previewTargetRelease string
	var previewImage, previewRegistry string
	var previewRuntimeRev int64
	preview := &cobra.Command{Use: "preview", Short: "预检发布或回滚，不创建发布", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		r, e := c.deployment.PreviewDeployment(cmd.Context(), auth(c.token, &platformv1.PreviewDeploymentRequest{
			WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, DeploymentName: *deployName, ArtifactId: previewArtifact, RuntimeConfigRevision: previewRuntimeRev,
			TargetReleaseId: previewTargetRelease, ImageRef: previewImage, RegistryId: previewRegistry,
			ExpectedPolicyRevision: pv.policy, Expected: pv.expected(),
		}))
		if e != nil {
			return rpcError(e)
		}
		return output(cmd, r.Msg)
	}}
	pv.bind(preview, true)
	preview.Flags().StringVar(&previewArtifact, "artifact", "", "新发布预检的产物 ID")
	preview.Flags().Int64Var(&previewRuntimeRev, "runtime-revision", 0, "新发布预检的运行配置版本")
	preview.Flags().StringVar(&previewTargetRelease, "target-release", "", "回滚预检的目标 release ID")
	preview.Flags().StringVar(&previewImage, "image", "", "直接发布预检的 OCI 镜像引用，替代 --artifact")
	preview.Flags().StringVar(&previewRegistry, "registry", "", "托管镜像仓库 ID，为私有镜像提供拉取凭据；仅与 --image 搭配")
	var hookTail int32
	var hookSince string
	var hookJSON bool
	hookLogs := &cobra.Command{Use: "hook-logs OPERATION_ID", Short: "按操作 ID 读取发布 Pre-deploy Hook 日志", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if hookTail < 0 {
			return fail("INVALID_ARGUMENT", 2, false, "--tail 不能为负数")
		}
		sinceSeconds, sinceTime, err := parseSinceFlag(hookSince)
		if err != nil {
			return err
		}
		if sinceTime != "" {
			return fail("INVALID_ARGUMENT", 2, false, "hook-logs 仅支持相对时长（如 5m 或整数秒）")
		}
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		r, e := c.deployment.GetDeploymentHookLogs(cmd.Context(), auth(c.token, &platformv1.GetDeploymentHookLogsRequest{
			WorkspaceId:   w,
			ApplicationId: id,
			OperationId:   args[0],
			TailLines:     hookTail,
			SinceSeconds:  sinceSeconds,
		}))
		if e != nil {
			return rpcError(e)
		}
		if hookJSON || (cmd.Flags().Changed("output") && outputFormat(cmd) == "json") {
			return output(cmd, r.Msg)
		}
		if !r.Msg.GetAvailable() {
			reason := r.Msg.GetUnavailableReason()
			if reason == "" {
				reason = "暂无可用 Hook 日志。"
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), reason)
			return err
		}
		if len(r.Msg.GetContent()) > 0 {
			_, err = fmt.Fprint(cmd.OutOrStdout(), string(r.Msg.GetContent()))
			return err
		}
		return nil
	}}
	hookLogs.Flags().Int32Var(&hookTail, "tail", 200, "返回的尾部日志行数")
	hookLogs.Flags().StringVar(&hookSince, "since", "", "整数秒数或相对时长（如 5m）")
	hookLogs.Flags().BoolVar(&hookJSON, "json", false, "以 JSON 格式输出完整响应")
	root.AddCommand(status, get, list, preview, create, rollback, hookLogs)
	for _, action := range []string{"start", "stop", "restart"} {
		action := action
		var eflags expectedFlags
		cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			c, p, e := a.client()
			if e != nil {
				return e
			}
			w, id, e := requireTarget(p)
			if e != nil {
				return e
			}
			key, e := mutationKey(cmd, eflags.key)
			if e != nil {
				return e
			}
			actions := map[string]string{"start": "START", "stop": "STOP", "restart": "RESTART"}
			r, e := c.deployment.ChangeRuntime(cmd.Context(), auth(c.token, &platformv1.ChangeRuntimeRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, DeploymentName: *deployName, Action: actions[action], Expected: eflags.expected(), IdempotencyKey: key}))
			if e != nil {
				return rpcError(e)
			}
			return output(cmd, r.Msg)
		}}
		eflags.bind(cmd, false)
		root.AddCommand(cmd)
	}
	return root
}

// promoteCommand wires `yumme promote` to DeploymentService.PromoteDeployment,
// promoting an immutable release from --from to --to without rebuilding.
func (a *clientApp) promoteCommand() *cobra.Command {
	var appFlag, fromEnv, toEnv, fromDeployment, toDeployment, releaseID, idempotencyKey, expectedServing string
	var runtimeRevision, policyRevision, expectedGeneration, expectedConfig int64
	cmd := &cobra.Command{
		Use:   "promote",
		Short: "免重建将源环境的不可变 release 一键提升到目标环境",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			from := strings.TrimSpace(fromEnv)
			to := strings.TrimSpace(toEnv)
			if from == "" || to == "" {
				return fail("INVALID_ARGUMENT", 2, false, "必须同时提供 --from 和 --to 环境标识")
			}
			if from == to {
				return fail("INVALID_ARGUMENT", 2, false, "源环境与目标环境不能相同")
			}
			c, p, err := a.client()
			if err != nil {
				return err
			}
			if appFlag != "" {
				if cmd.Flags().Changed("application") {
					if flagApp, _ := cmd.Flags().GetString("application"); flagApp != "" && flagApp != appFlag {
						return fail("INVALID_ARGUMENT", 2, false, "--app 与 --application 不一致")
					}
				}
				p.Application = appFlag
			}
			var ws, app string
			if p.Workspace != "" && p.Application != "" {
				ws, app = p.Workspace, p.Application
			} else if root, dirErr := projectDirectory("."); dirErr == nil {
				if bound, ok := p.Projects[root]; ok {
					if p.Workspace == "" {
						p.Workspace = bound.Workspace
					}
					if p.Application == "" {
						p.Application = bound.Application
					}
				}
				ws, app, err = requireTarget(p)
			} else {
				ws, app, err = requireTarget(p)
			}
			if err != nil {
				return err
			}
			key, err := mutationKey(cmd, idempotencyKey)
			if err != nil {
				return err
			}
			r, err := c.deployment.PromoteDeployment(cmd.Context(), auth(c.token, &platformv1.PromoteDeploymentRequest{
				WorkspaceId:            ws,
				ApplicationId:          app,
				SourceEnvironmentId:    from,
				TargetEnvironmentId:    to,
				SourceDeploymentName:   strings.TrimSpace(fromDeployment),
				TargetDeploymentName:   strings.TrimSpace(toDeployment),
				SourceReleaseId:        strings.TrimSpace(releaseID),
				RuntimeConfigRevision:  runtimeRevision,
				ExpectedPolicyRevision: policyRevision,
				Expected: &platformv1.ExpectedRuntime{
					Generation:       expectedGeneration,
					ServingReleaseId: expectedServing,
					ConfigRevision:   expectedConfig,
				},
				IdempotencyKey: key,
			}))
			if err != nil {
				return rpcError(err)
			}
			return output(cmd, r.Msg)
		},
	}
	cmd.Flags().StringVar(&appFlag, "app", "", "应用 ID（与 --application 等效）")
	cmd.Flags().StringVar(&fromEnv, "from", "", "源部署环境 ID 或标识（slug）")
	cmd.Flags().StringVar(&toEnv, "to", "", "目标部署环境 ID 或标识（slug）")
	cmd.Flags().StringVar(&fromDeployment, "from-deployment", "", "可选源部署标识（slug）；留空使用源环境的默认部署")
	cmd.Flags().StringVar(&toDeployment, "to-deployment", "", "可选目标部署标识（slug）；留空与源部署一致")
	cmd.Flags().StringVar(&releaseID, "release", "", "可选源发布 ID；留空表示提升源环境当前运行中的 release")
	cmd.Flags().Int64Var(&runtimeRevision, "runtime-revision", 0, "可选目标环境运行配置版本；0 表示使用最新已确认配置")
	cmd.Flags().Int64Var(&policyRevision, "policy-revision", 0, "可选目标环境策略版本；0 表示不校验")
	cmd.Flags().Int64Var(&expectedGeneration, "expected-generation", 0, "目标环境预期运行 generation")
	cmd.Flags().Int64Var(&expectedConfig, "expected-config-revision", 0, "目标环境预期配置版本")
	cmd.Flags().StringVar(&expectedServing, "expected-serving-release", "", "目标环境预期正在服务的 release ID")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "重试沿用同一键与输入")
	_ = cmd.MarkFlagRequired("from")
	_ = cmd.MarkFlagRequired("to")
	return cmd
}

// deploymentResourceCommand exposes `yumme deployment` for managing the
// application deployment slots (immutable environment/cluster bindings):
// list, create, update, and delete. Table output by default, --json for raw.
func (a *clientApp) deploymentResourceCommand() *cobra.Command {
	root := &cobra.Command{
		Use:     "deployment",
		Aliases: []string{"deployments"},
		Short:   "管理应用的部署槽位（列表、创建、修改、删除）",
	}
	var envID string
	root.PersistentFlags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	var asJSON bool
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.application.ListApplicationDeployments(cmd.Context(), auth(c.token, &platformv1.ListApplicationDeploymentsRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: envID}))
		if err != nil {
			return rpcError(err)
		}
		// 旧版默认输出表格；--json 与显式 --output json 输出原始 JSON，
		// --output table 与默认行为一致。
		if asJSON || (cmd.Flags().Changed("output") && outputFormat(cmd) == "json") {
			return output(cmd, r.Msg)
		}
		return printDeploymentTable(cmd, r.Msg.GetDeployments())
	}}
	list.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出原始结果")
	var slug, name, description, clusterID, cloneFrom string
	create := &cobra.Command{Use: "create", Short: "在指定环境下创建新的部署槽位", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(slug) == "" || strings.TrimSpace(name) == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 --slug 和 --name")
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.application.CreateApplicationDeployment(cmd.Context(), auth(c.token, &platformv1.CreateApplicationDeploymentRequest{
			WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, ClusterId: clusterID,
			Slug: strings.TrimSpace(slug), Name: strings.TrimSpace(name), Description: description, CloneFromDeployment: strings.TrimSpace(cloneFrom),
		}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	create.Flags().StringVar(&slug, "slug", "", "部署标识（slug），同一环境内唯一；默认部署为 default")
	create.Flags().StringVar(&name, "name", "", "部署显示名称")
	create.Flags().StringVar(&description, "description", "", "可选部署说明")
	create.Flags().StringVar(&clusterID, "cluster", "", "可选集群 ID；留空使用环境默认集群")
	create.Flags().StringVar(&cloneFrom, "clone-from", "", "可选来源部署标识；新部署将克隆其运行配置")
	_ = create.MarkFlagRequired("slug")
	_ = create.MarkFlagRequired("name")
	var updateName, updateDescription string
	var revision int64
	update := &cobra.Command{Use: "update", Short: "修改部署槽位的显示名称与说明", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(slug) == "" || strings.TrimSpace(updateName) == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 --slug 和 --name")
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.application.UpdateApplicationDeployment(cmd.Context(), auth(c.token, &platformv1.UpdateApplicationDeploymentRequest{
			WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, DeploymentName: strings.TrimSpace(slug),
			Name: strings.TrimSpace(updateName), Description: updateDescription, ExpectedRevision: revision,
		}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	update.Flags().StringVar(&slug, "slug", "", "目标部署标识（slug）")
	update.Flags().StringVar(&updateName, "name", "", "新的部署显示名称")
	update.Flags().StringVar(&updateDescription, "description", "", "可选部署说明")
	update.Flags().Int64Var(&revision, "revision", 0, "预期版本号")
	_ = update.MarkFlagRequired("slug")
	_ = update.MarkFlagRequired("name")
	_ = update.MarkFlagRequired("revision")
	var deleteVolumes bool
	deleteCmd := &cobra.Command{Use: "delete", Short: "删除指定部署槽位（默认部署不可删除）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(slug) == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 --slug")
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.application.DeleteApplicationDeployment(cmd.Context(), auth(c.token, &platformv1.DeleteApplicationDeploymentRequest{
			WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, DeploymentName: strings.TrimSpace(slug), DeleteVolumes: deleteVolumes,
		}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	deleteCmd.Flags().StringVar(&slug, "slug", "", "目标部署标识（slug）")
	deleteCmd.Flags().BoolVar(&deleteVolumes, "delete-volumes", false, "进入等待删卷清理时同时删除持久卷")
	_ = deleteCmd.MarkFlagRequired("slug")
	var cronEnv, cronDeployment, cronKey string
	triggerCron := &cobra.Command{Use: "trigger-cron", Short: "手动触发一次定时任务", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		key, err := mutationKey(cmd, cronKey)
		if err != nil {
			return err
		}
		r, err := c.deployment.TriggerCronJob(cmd.Context(), auth(c.token, &platformv1.TriggerCronJobRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: strings.TrimSpace(cronEnv), DeploymentName: strings.TrimSpace(cronDeployment), IdempotencyKey: key}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	triggerCron.Flags().StringVar(&cronEnv, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	triggerCron.Flags().StringVar(&cronDeployment, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	triggerCron.Flags().StringVar(&cronKey, "idempotency-key", "", "重试沿用同一键与输入")
	root.AddCommand(list, create, update, deleteCmd, triggerCron)
	return root
}

// printDeploymentTable renders the deployment slots as a fixed-column table:
// slug, name, cluster, status, replicas, and the public domain (falling back
// to the internal host when no default domain exists).
func printDeploymentTable(cmd *cobra.Command, deployments []*platformv1.ApplicationDeployment) error {
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "SLUG\tNAME\tCLUSTER\tSTATUS\tREPLICAS\tDOMAIN"); err != nil {
		return err
	}
	for _, d := range deployments {
		domain := d.GetDefaultDomain()
		if domain == "" {
			domain = d.GetInternalHost()
		}
		cluster := d.GetClusterName()
		if cluster == "" {
			cluster = d.GetClusterId()
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\n", d.GetSlug(), d.GetName(), cluster, d.GetStatus(), d.GetReadyReplicas(), d.GetDesiredReplicas(), domain); err != nil {
			return err
		}
	}
	return tw.Flush()
}

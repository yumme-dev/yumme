package clientcli

import (
	"strings"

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
	root, envID := a.deploySourceCommand()
	status := &cobra.Command{Use: "status", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, e := a.client()
		if e != nil {
			return e
		}
		w, id, e := requireTarget(p)
		if e != nil {
			return e
		}
		return c.runtimeStatus(cmd, w, id, *envID)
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
		r, e := c.deployment.ListDeployments(cmd.Context(), auth(c.token, &platformv1.ListDeploymentsRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, Limit: limit, Cursor: cursor}))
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
		r, e := c.deployment.CreateDeployment(cmd.Context(), auth(c.token, &platformv1.CreateDeploymentRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, ArtifactId: artifactID, ImageRef: createImage, RegistryId: createRegistry, RuntimeConfigRevision: runtimeRevision, ExpectedPolicyRevision: f.policy, Expected: f.expected(), IdempotencyKey: key}))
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
		r, e := c.deployment.RollbackDeployment(cmd.Context(), auth(c.token, &platformv1.RollbackDeploymentRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, TargetReleaseId: args[0], ExpectedPolicyRevision: rb.policy, Expected: rb.expected(), IdempotencyKey: key}))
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
			WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, ArtifactId: previewArtifact, RuntimeConfigRevision: previewRuntimeRev,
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
	root.AddCommand(status, get, list, preview, create, rollback)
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
			r, e := c.deployment.ChangeRuntime(cmd.Context(), auth(c.token, &platformv1.ChangeRuntimeRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: *envID, Action: actions[action], Expected: eflags.expected(), IdempotencyKey: key}))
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
	var appFlag, fromEnv, toEnv, releaseID, idempotencyKey, expectedServing string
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

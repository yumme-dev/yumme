package clientcli

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

var cliGitCommitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// detectLocalGitInfo reads the current branch and HEAD commit SHA from root on
// a best-effort basis so CLI snapshot deployments carry Git provenance onto the
// resulting image version. Non-Git directories or missing git binaries return
// empty strings without failing the deploy.
func detectLocalGitInfo(ctx context.Context, root string) (branch, commitSHA string) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	run := func(args ...string) (string, bool) {
		cmd := exec.CommandContext(probeCtx, "git", append([]string{"-C", root}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}
	inside, ok := run("rev-parse", "--is-inside-work-tree")
	if !ok || inside != "true" {
		return "", ""
	}
	if sha, ok := run("rev-parse", "HEAD"); ok {
		lower := strings.ToLower(sha)
		if cliGitCommitRE.MatchString(lower) {
			commitSHA = lower
		}
	}
	if rawBranch, ok := run("rev-parse", "--abbrev-ref", "HEAD"); ok && rawBranch != "" && rawBranch != "HEAD" {
		if len(rawBranch) <= 255 && utf8.ValidString(rawBranch) && !strings.ContainsAny(rawBranch, " \t\r\n\x00") && !strings.Contains(rawBranch, "..") && !strings.HasPrefix(rawBranch, "-") {
			branch = rawBranch
		}
	}
	return branch, commitSHA
}

type deploySourceOptions struct {
	dryRun, buildOnly, noWait bool
	timeout                   time.Duration
	imageRef, registryID      string
	envID, deploymentName     string
}

type deploySourcePreview struct {
	WorkspaceID   string                       `json:"workspace_id"`
	ApplicationID string                       `json:"application_id"`
	GitBranch     string                       `json:"git_branch,omitempty"`
	GitCommitSHA  string                       `json:"git_commit_sha,omitempty"`
	Execution     *platformv1.ExecutionSummary `json:"execution"`
	sourcePreview
}

func (a *clientApp) deploySourceCommand() (*cobra.Command, *string, *string) {
	var options deploySourceOptions
	cmd := &cobra.Command{Use: "deploy [目录]", Short: "从本地目录构建发布，或管理已有发布", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if options.timeout <= 0 {
				return fail("INVALID_ARGUMENT", 2, false, "等待时限必须大于零")
			}
			if options.imageRef != "" {
				if len(args) > 0 {
					return fail("INVALID_ARGUMENT", 2, false, "使用 --image 直接部署镜像时不要传入本地源码目录")
				}
				if options.buildOnly {
					return fail("INVALID_ARGUMENT", 2, false, "--image 与 --build-only 不能同时使用")
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), options.timeout)
				defer cancel()
				cmd.SetContext(ctx)
				a.ctx = ctx
				return a.deployImage(cmd, options)
			}
			if options.registryID != "" {
				return fail("INVALID_ARGUMENT", 2, false, "--registry 仅在与 --image 一起使用时有效")
			}
			directory := "."
			if len(args) != 0 {
				directory = args[0]
			}
			root, err := projectDirectory(directory)
			if err != nil {
				return configError(err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), options.timeout)
			defer cancel()
			cmd.SetContext(ctx)
			a.ctx = ctx
			return a.deploySource(cmd, root, options)
		},
	}
	cmd.PersistentFlags().StringVar(&options.envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.PersistentFlags().StringVar(&options.deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	cmd.Flags().StringVar(&options.imageRef, "image", "", "直接部署的 OCI 镜像引用（如 ghcr.io/owner/app:sha-abc1234），跳过源码上传与构建")
	cmd.Flags().StringVar(&options.registryID, "registry", "", "托管镜像仓库 ID，为私有镜像提供拉取凭据；仅与 --image 搭配")
	cmd.Flags().BoolVar(&options.dryRun, "dry-run", false, "预览文件、构建方式和目标，部署时检查运行配置，不上传")
	cmd.Flags().BoolVar(&options.buildOnly, "build-only", false, "构建并验证镜像，不发布")
	cmd.Flags().BoolVar(&options.noWait, "no-wait", false, "构建受理后返回，由控制面继续处理")
	cmd.Flags().DurationVar(&options.timeout, "timeout", 75*time.Minute, "客户端等待时限；到期不取消服务端任务")
	return cmd, &options.envID, &options.deploymentName
}

// deployImage directly deploys an external OCI image without uploading or
// building source. Target resolution prefers --workspace/--application flags or
// YUMME_WORKSPACE/YUMME_APPLICATION env vars so CI runners do not need a local
// directory binding.
func (a *clientApp) deployImage(cmd *cobra.Command, options deploySourceOptions) error {
	ctx := cmd.Context()
	c, profile, err := a.client()
	if err != nil {
		return err
	}
	var ws, app string
	if a.v.GetString("workspace") != "" || a.v.GetString("application") != "" {
		ws, app, err = a.projectTarget(profile, "")
	} else if root, dirErr := projectDirectory("."); dirErr == nil {
		ws, app, err = a.projectTarget(profile, root)
	} else {
		ws, app, err = requireTarget(profile)
	}
	if err != nil {
		return err
	}
	resolved, err := c.inventory.ResolveExecution(ctx, auth(c.token, &platformv1.ResolveExecutionRequest{WorkspaceId: ws, ApplicationId: app, Runtime: true, EnvironmentId: options.envID, DeploymentName: options.deploymentName}))
	if err != nil {
		return rpcError(err)
	}
	execution := resolved.Msg.GetSummary()
	if execution == nil {
		return fail("INVALID_RESPONSE", 1, false, "未返回执行策略")
	}
	if !execution.GetReady() || execution.GetPolicyRevision() < 1 {
		return fail("DEPLOYMENT_NOT_READY", 6, false, "运行条件未就绪。"+execution.GetReason())
	}
	expected, err := c.deploymentExpected(ctx, ws, app, options.envID, options.deploymentName)
	if err != nil {
		return err
	}
	preview, err := c.deployment.PreviewDeployment(ctx, auth(c.token, &platformv1.PreviewDeploymentRequest{
		WorkspaceId: ws, ApplicationId: app, EnvironmentId: options.envID, DeploymentName: options.deploymentName, ImageRef: options.imageRef, RegistryId: options.registryID,
		RuntimeConfigRevision: expected.GetConfigRevision(), ExpectedPolicyRevision: execution.GetPolicyRevision(), Expected: expected,
	}))
	if err != nil {
		return rpcError(err)
	}
	if options.dryRun {
		return output(cmd, preview.Msg)
	}
	key, err := newKey()
	if err != nil {
		return err
	}
	created, err := c.deployment.CreateDeployment(ctx, auth(c.token, &platformv1.CreateDeploymentRequest{
		WorkspaceId: ws, ApplicationId: app, EnvironmentId: options.envID, DeploymentName: options.deploymentName, ImageRef: options.imageRef, RegistryId: options.registryID,
		RuntimeConfigRevision: expected.GetConfigRevision(), ExpectedPolicyRevision: execution.GetPolicyRevision(),
		Expected: expected, IdempotencyKey: key,
	}))
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "镜像 %s，发布请求幂等键 %s。请先核对发布列表。\n", options.imageRef, key)
		return rpcError(err)
	}
	deployment := created.Msg.GetDeployment()
	if deployment.GetOperation().GetId() == "" {
		return fail("INVALID_RESPONSE", 1, false, "未返回发布操作 ID")
	}
	if options.noWait {
		return output(cmd, created.Msg)
	}
	deployment, err = a.waitDeployment(cmd, c.base, ws, app, deployment)
	if err != nil {
		return err
	}
	return output(cmd, &platformv1.GetDeploymentResponse{Deployment: deployment})
}

func (a *clientApp) deploySource(cmd *cobra.Command, root string, options deploySourceOptions) error {
	ctx := cmd.Context()
	c, profile, err := a.client()
	if err != nil {
		return err
	}
	ws, app, err := a.projectTarget(profile, root)
	if err != nil {
		return err
	}
	configResponse, err := c.build.GetBuildConfig(ctx, auth(c.token, &platformv1.GetBuildConfigRequest{WorkspaceId: ws, ApplicationId: app}))
	if err != nil {
		return rpcError(err)
	}
	config := configResponse.Msg.GetConfig()
	if config == nil {
		return fail("INVALID_RESPONSE", 1, false, "未返回应用构建配置")
	}
	resolved, err := c.inventory.ResolveExecution(ctx, auth(c.token, &platformv1.ResolveExecutionRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: options.envID, DeploymentName: options.deploymentName}))
	if err != nil {
		return rpcError(err)
	}
	execution := resolved.Msg.GetSummary()
	if execution == nil {
		return fail("INVALID_RESPONSE", 1, false, "未返回构建执行策略")
	}
	gitBranch, gitCommit := detectLocalGitInfo(ctx, root)
	archiveOptions := sourcearchive.Options{Root: root, AllowRoots: []string{root}, Context: config.GetContext(), Dockerfile: config.GetDockerfile()}
	if options.dryRun {
		preview, err := sourcearchive.Preview(ctx, archiveOptions)
		if err != nil {
			return configError(err)
		}
		if !options.buildOnly {
			if _, err := c.deploymentExpected(ctx, ws, app, options.envID, options.deploymentName); err != nil {
				return err
			}
		}
		writeExcludedSummary(cmd.ErrOrStderr(), preview.Excluded)
		return output(cmd, deploySourcePreview{WorkspaceID: ws, ApplicationID: app, GitBranch: gitBranch, GitCommitSHA: gitCommit, Execution: execution, sourcePreview: sourcePreview{BuildMethod: previewBuildMethod(preview), Result: preview}})
	}
	if !execution.GetReady() || execution.GetPolicyRevision() < 1 {
		return fail("BUILD_NOT_READY", 6, false, "构建条件未就绪。"+execution.GetReason())
	}

	input := &platformv1.BuildInput{
		ConfigRevision: configResponse.Msg.GetRevision(), ExpectedPolicyRevision: execution.GetPolicyRevision(),
		GitBranch: gitBranch, GitCommitSha: gitCommit,
	}
	var expected *platformv1.ExpectedRuntime
	if !options.buildOnly {
		expected, err = c.deploymentExpected(ctx, ws, app, options.envID, options.deploymentName)
		if err != nil {
			return err
		}
		if options.noWait {
			input.AutoDeploy = true
			input.RuntimeConfigRevision = expected.GetConfigRevision()
			input.ExpectedServingRelease = expected.GetServingReleaseId()
			input.ExpectedRuntimeGeneration = &expected.Generation
		}
	}
	uploaded, err := c.uploadSource(ctx, cmd.ErrOrStderr(), ws, app, archiveOptions)
	if err != nil {
		return err
	}
	input.SourceSnapshotId = uploaded.GetSnapshot().GetId()
	dockerfile, contextRoot := uploaded.GetSnapshot().GetDockerfile(), "."
	// 本机归档只包含选定上下文，归档内的 Dockerfile 路径已相对该上下文。
	input.Overrides = &platformv1.BuildOverrides{Context: &contextRoot, Dockerfile: &dockerfile}
	preview, err := c.build.PreviewBuild(ctx, auth(c.token, &platformv1.PreviewBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: input}))
	if err != nil {
		return rpcError(err)
	}
	if !preview.Msg.GetPreview().GetExecution().GetReady() {
		return fail("BUILD_NOT_READY", 6, false, "构建预检未通过。"+preview.Msg.GetPreview().GetExecution().GetReason())
	}
	input.IdempotencyKey, err = newKey()
	if err != nil {
		return err
	}
	created, err := c.build.CreateBuild(ctx, auth(c.token, &platformv1.CreateBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: input}))
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "源码快照 %s，构建请求幂等键 %s。请先核对构建列表。\n", input.SourceSnapshotId, input.IdempotencyKey)
		return rpcError(err)
	}
	currentBuild := created.Msg.GetBuild()
	if currentBuild.GetId() == "" {
		return fail("INVALID_RESPONSE", 1, false, "未返回构建 ID")
	}
	if options.noWait {
		return output(cmd, created.Msg)
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "构建已受理。可用 yumme build get %s --workspace %s --application %s 查看进度。\n", currentBuild.GetId(), ws, app)
	currentBuild, err = a.waitSourceBuild(cmd, c.base, ws, app, currentBuild)
	if err != nil {
		return err
	}
	if options.buildOnly {
		return output(cmd, &platformv1.GetBuildResponse{Build: currentBuild})
	}
	// Freeze the pre-build runtime and config revisions so concurrent changes are rejected.
	return a.releaseSource(cmd, c.base, ws, app, options.envID, options.deploymentName, currentBuild, execution.GetPolicyRevision(), expected)
}

func (c *apiClient) deploymentExpected(ctx context.Context, ws, app, envID, deploymentName string) (*platformv1.ExpectedRuntime, error) {
	config, err := c.runtime.GetRuntimeConfig(ctx, auth(c.token, &platformv1.GetRuntimeConfigRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName}))
	if err != nil {
		return nil, rpcError(err)
	}
	if config.Msg.GetConfig().GetRevision() < 1 || !config.Msg.GetConfig().GetConfirmed() {
		return nil, fail("RUNTIME_CONFIG_UNCONFIRMED", 6, false, "当前部署实例的运行配置尚未确认。请打开应用 → 部署与运行 → 运行配置，核对服务类型和端口，点击「保存并确认配置」后重试。")
	}
	state, err := c.deployment.GetRuntimeStatus(ctx, auth(c.token, &platformv1.GetRuntimeStatusRequest{WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName}))
	if err != nil {
		return nil, rpcError(err)
	}
	if state.Msg.GetStatus() == nil {
		return nil, fail("INVALID_RESPONSE", 1, false, "未返回应用运行状态")
	}
	status := state.Msg.GetStatus()
	return &platformv1.ExpectedRuntime{Generation: status.GetGeneration(), ServingReleaseId: status.GetServingReleaseId(), ConfigRevision: config.Msg.GetConfig().GetRevision()}, nil
}

func (a *clientApp) waitSourceBuild(cmd *cobra.Command, base, ws, app string, build *platformv1.Build) (*platformv1.Build, error) {
	id := build.GetId()
	for {
		switch build.GetState() {
		case "SUCCEEDED":
			if build.GetArtifact().GetId() == "" || build.GetArtifact().GetState() != "VERIFIED" {
				return nil, fail("INVALID_RESPONSE", 1, false, "构建返回成功但缺少已验证产物")
			}
			return build, nil
		case "FAILED", "CANCELED", "TIMED_OUT", "LOST":
			return nil, fail("BUILD_FAILED", 1, false, fmt.Sprintf("构建 %s 结束于 %s（%s）", id, build.GetState(), build.GetErrorCode()))
		}
		if err := waitContext(cmd, 2*time.Second); err != nil {
			return nil, err
		}
		c, err := a.clientForServer(base)
		if err != nil {
			return nil, err
		}
		r, err := c.build.GetBuild(cmd.Context(), auth(c.token, &platformv1.GetBuildRequest{WorkspaceId: ws, ApplicationId: app, BuildId: id}))
		if err != nil {
			return nil, rpcError(err)
		}
		build = r.Msg.GetBuild()
		if build.GetId() != id {
			return nil, fail("INVALID_RESPONSE", 1, false, "未返回当前构建")
		}
	}
}

func (a *clientApp) releaseSource(cmd *cobra.Command, base, ws, app, envID, deploymentName string, build *platformv1.Build, policy int64, expected *platformv1.ExpectedRuntime) error {
	c, err := a.clientForServer(base)
	if err != nil {
		return err
	}
	key, err := newKey()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	created, err := c.deployment.CreateDeployment(ctx, auth(c.token, &platformv1.CreateDeploymentRequest{
		WorkspaceId: ws, ApplicationId: app, EnvironmentId: envID, DeploymentName: deploymentName, ArtifactId: build.GetArtifact().GetId(), RuntimeConfigRevision: expected.GetConfigRevision(),
		ExpectedPolicyRevision: policy, Expected: expected, IdempotencyKey: key,
	}))
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "已验证产物 %s，发布请求幂等键 %s。请先核对发布列表。\n", build.GetArtifact().GetId(), key)
		return rpcError(err)
	}
	deployment := created.Msg.GetDeployment()
	if deployment.GetOperation().GetId() == "" {
		return fail("INVALID_RESPONSE", 1, false, "未返回发布操作 ID")
	}
	deployment, err = a.waitDeployment(cmd, base, ws, app, deployment)
	if err != nil {
		return err
	}
	return output(cmd, &platformv1.GetDeploymentResponse{Deployment: deployment})
}

// waitDeployment polls the deployment operation until it reaches a terminal
// state; the acceptance hint goes to stderr.
func (a *clientApp) waitDeployment(cmd *cobra.Command, base, ws, app string, deployment *platformv1.Deployment) (*platformv1.Deployment, error) {
	id := deployment.GetOperation().GetId()
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "发布已受理。可用 yumme deploy get %s --workspace %s --application %s 查看进度。\n", id, ws, app)
	ctx := cmd.Context()
	for {
		switch operation := deployment.GetOperation(); operation.GetState() {
		case "SUCCEEDED":
			return deployment, nil
		case "FAILED", "SUPERSEDED":
			return nil, fail("DEPLOYMENT_FAILED", 1, false, fmt.Sprintf("发布 %s 结束于 %s（%s）", id, operation.GetState(), operation.GetErrorCode()))
		}
		if err := waitContext(cmd, 2*time.Second); err != nil {
			return nil, err
		}
		c, err := a.clientForServer(base)
		if err != nil {
			return nil, err
		}
		result, err := c.deployment.GetDeployment(ctx, auth(c.token, &platformv1.GetDeploymentRequest{WorkspaceId: ws, ApplicationId: app, OperationId: id}))
		if err != nil {
			return nil, rpcError(err)
		}
		deployment = result.Msg.GetDeployment()
		if deployment.GetOperation().GetId() != id {
			return nil, fail("INVALID_RESPONSE", 1, false, "未返回当前发布操作")
		}
	}
}

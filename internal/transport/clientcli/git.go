package clientcli

import (
	"strings"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// gitCommand manages the per-application connected git repository:
// `yumme git get|save|delete|rotate-webhook|trigger`. Tokens are write-only;
// reads report has_token only, and webhook secrets surface only in --output
// json as the server contract returns them.
func (a *clientApp) gitCommand() *cobra.Command {
	root := &cobra.Command{Use: "git", Short: "Git 仓库接入：读取、保存、删除、轮换 webhook、触发构建"}

	get := &cobra.Command{Use: "get", Short: "查看当前应用的 Git 仓库接入", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.gitsource.GetGitSource(cmd.Context(), auth(c.token, &platformv1.GetGitSourceRequest{WorkspaceId: w, ApplicationId: app}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}

	var repo, branch, authType, username, tokenStdin string
	var autoDeploy, webhookEnabled bool
	save := &cobra.Command{Use: "save", Short: "保存或更新 Git 仓库接入", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		repoURL := strings.TrimSpace(repo)
		if repoURL == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 --repo 仓库地址")
		}
		input := &platformv1.SaveGitSourceRequest{
			WorkspaceId: w, ApplicationId: app, RepoUrl: repoURL,
			Branch: strings.TrimSpace(branch), AuthType: strings.TrimSpace(authType), Username: strings.TrimSpace(username),
			AutoDeploy: autoDeploy, WebhookEnabled: webhookEnabled,
		}
		if cmd.Flags().Changed("token-stdin") {
			token, err := readStdinSecret(cmd, "Git 访问令牌")
			if err != nil {
				return err
			}
			input.Token = &token
		}
		r, err := c.gitsource.SaveGitSource(cmd.Context(), auth(c.token, input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	save.Flags().StringVar(&repo, "repo", "", "Git 仓库地址")
	save.Flags().StringVar(&branch, "branch", "", "跟踪分支")
	save.Flags().StringVar(&authType, "auth-type", "", "认证方式：none、password 或 token")
	save.Flags().StringVar(&username, "username", "", "认证用户名")
	save.Flags().StringVar(&tokenStdin, "token-stdin", "", "从标准输入读取访问令牌；传任意非空值启用（如 --token-stdin=1）")
	save.Flags().BoolVar(&autoDeploy, "auto-deploy", false, "推送后自动构建部署")
	save.Flags().BoolVar(&webhookEnabled, "webhook-enabled", false, "启用 webhook 推送事件")
	_ = save.MarkFlagRequired("repo")

	deleteCmd := &cobra.Command{Use: "delete", Short: "删除当前应用的 Git 仓库接入", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.gitsource.DeleteGitSource(cmd.Context(), auth(c.token, &platformv1.DeleteGitSourceRequest{WorkspaceId: w, ApplicationId: app}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}

	rotate := &cobra.Command{Use: "rotate-webhook", Short: "轮换 webhook 密钥", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.gitsource.RotateWebhookSecret(cmd.Context(), auth(c.token, &platformv1.RotateWebhookSecretRequest{WorkspaceId: w, ApplicationId: app}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}

	var triggerBranch, triggerCommit, triggerKey string
	var triggerAutoDeploy, disableCache bool
	var runtimeRevision, policyRevision int64
	trigger := &cobra.Command{Use: "trigger", Short: "手动触发一次 Git 构建", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		input := &platformv1.TriggerGitBuildRequest{
			WorkspaceId: w, ApplicationId: app,
			Branch: strings.TrimSpace(triggerBranch), CommitSha: strings.ToLower(strings.TrimSpace(triggerCommit)),
			AutoDeploy: triggerAutoDeploy, RuntimeConfigRevision: runtimeRevision, ExpectedPolicyRevision: policyRevision,
		}
		key, err := mutationKey(cmd, triggerKey)
		if err != nil {
			return err
		}
		input.IdempotencyKey = key
		if cmd.Flags().Changed("disable-cache") {
			input.DisableCache = &disableCache
		}
		r, err := c.gitsource.TriggerGitBuild(cmd.Context(), auth(c.token, input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	trigger.Flags().StringVar(&triggerBranch, "branch", "", "构建分支；留空使用接入配置的分支")
	trigger.Flags().StringVar(&triggerCommit, "commit", "", "构建提交 SHA；留空使用分支最新提交")
	trigger.Flags().BoolVar(&triggerAutoDeploy, "auto-deploy", false, "构建成功后部署")
	trigger.Flags().BoolVar(&disableCache, "disable-cache", false, "跳过本次构建的 BuildKit 缓存")
	trigger.Flags().Int64Var(&runtimeRevision, "runtime-revision", 0, "要发布的运行配置版本；0 表示使用最新已确认配置")
	trigger.Flags().Int64Var(&policyRevision, "policy-revision", 0, "预期执行策略版本")
	trigger.Flags().StringVar(&triggerKey, "idempotency-key", "", "重试沿用同一键与输入")

	root.AddCommand(get, save, deleteCmd, rotate, trigger)
	return root
}

// readStdinSecret reads one trimmed secret line from stdin without echoing or
// logging it; embedded whitespace is rejected because tokens cannot contain it.
func readStdinSecret(cmd *cobra.Command, label string) (string, error) {
	data, err := readBounded(cmd.InOrStdin(), 64<<10)
	if err != nil {
		return "", fail("INVALID_ARGUMENT", 2, false, "读取"+label+"失败")
	}
	secret := strings.Trim(string(data), "\r\n")
	if secret == "" {
		return "", fail("INVALID_ARGUMENT", 2, false, label+"不能为空")
	}
	if strings.ContainsAny(secret, " \t\r\n") {
		return "", fail("INVALID_ARGUMENT", 2, false, label+"格式无效")
	}
	return secret, nil
}

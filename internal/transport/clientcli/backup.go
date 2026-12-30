package clientcli

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// slotSelector carries the --env/--deployment flags shared by every backup
// subcommand; each command instance binds its own copy.
type slotSelector struct {
	env        string
	deployment string
}

func (s *slotSelector) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&s.env, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&s.deployment, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
}

// resolveDeploymentID maps the --env/--deployment slot flags onto the
// immutable deployment-slot ID that BackupService expects: deployment list
// returns both slugs and the numeric ID per slot.
func (c *apiClient) resolveDeploymentID(ctx context.Context, p profile, selector slotSelector) (string, error) {
	w, app, err := requireTarget(p)
	if err != nil {
		return "", err
	}
	r, err := c.application.ListApplicationDeployments(ctx, auth(c.token, &platformv1.ListApplicationDeploymentsRequest{WorkspaceId: w, ApplicationId: app, EnvironmentId: strings.TrimSpace(selector.env)}))
	if err != nil {
		return "", rpcError(err)
	}
	want := strings.TrimSpace(selector.deployment)
	if want == "" {
		want = "default"
	}
	for _, slot := range r.Msg.GetDeployments() {
		if slot.GetSlug() == want {
			return slot.GetId(), nil
		}
	}
	return "", fail("NOT_FOUND", 5, false, "部署槽位 "+want+" 不存在；可用 yumme deployment list 查看已有槽位")
}

// backupCommand exposes `yumme backup` for database backup policies, manual
// backups, restores, and selectable storage targets.
func (a *clientApp) backupCommand() *cobra.Command {
	root := &cobra.Command{Use: "backup", Short: "数据库备份与恢复：策略、备份、恢复、存储目标"}
	policy := &cobra.Command{Use: "policy", Short: "备份策略"}

	var policyFlags slotSelector
	var enabled, encrypt bool
	var cronExpr string
	var retention int32
	var storageTarget string
	var expectedRevision int64
	policyGet := &cobra.Command{Use: "get", Short: "读取当前部署槽位的备份策略与引擎支持", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, policyFlags)
		if err != nil {
			return err
		}
		r, err := c.backup.GetBackupPolicy(cmd.Context(), auth(c.token, &platformv1.GetBackupPolicyRequest{WorkspaceId: w, ApplicationId: app, DeploymentId: deploymentID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	policyFlags.bind(policyGet)
	policySave := &cobra.Command{Use: "save", Short: "保存备份策略", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, policyFlags)
		if err != nil {
			return err
		}
		input := &platformv1.SaveBackupPolicyRequest{WorkspaceId: w, ApplicationId: app, Enabled: enabled, CronExpr: strings.TrimSpace(cronExpr), RetentionCount: retention, ExpectedRevision: expectedRevision, DeploymentId: deploymentID, StorageTargetId: strings.TrimSpace(storageTarget), EncryptBackups: encrypt}
		r, err := c.backup.SaveBackupPolicy(cmd.Context(), auth(c.token, input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	policySave.Flags().BoolVar(&enabled, "enabled", false, "启用定时备份")
	policySave.Flags().StringVar(&cronExpr, "cron", "", "定时表达式（标准 5 字段 cron）")
	policySave.Flags().Int32Var(&retention, "retention", 0, "保留份数")
	policySave.Flags().StringVar(&storageTarget, "storage-target", "", "备份存储目标 ID；留空使用内置主存储")
	policySave.Flags().BoolVar(&encrypt, "encrypt", false, "该策略产出的备份加密")
	policySave.Flags().Int64Var(&expectedRevision, "expected-revision", 0, "预期策略版本；0 表示新建")
	policyFlags.bind(policySave)
	policy.AddCommand(policyGet, policySave)

	var createFlags slotSelector
	var createTarget string
	var createEncrypt bool
	create := &cobra.Command{Use: "create", Short: "立即创建一次手动备份", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, createFlags)
		if err != nil {
			return err
		}
		input := &platformv1.CreateBackupRequest{WorkspaceId: w, ApplicationId: app, DeploymentId: deploymentID, StorageTargetId: strings.TrimSpace(createTarget)}
		if cmd.Flags().Changed("encrypt") {
			input.EncryptBackups = &createEncrypt
		}
		r, err := c.backup.CreateBackup(cmd.Context(), auth(c.token, input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	create.Flags().StringVar(&createTarget, "storage-target", "", "本次备份的存储目标 ID；留空使用内置主存储")
	create.Flags().BoolVar(&createEncrypt, "encrypt", false, "是否加密本次备份；留空跟随目标默认")
	createFlags.bind(create)

	var listFlags slotSelector
	var listLimit int32
	var listCursor string
	list := &cobra.Command{Use: "list", Short: "列出备份记录", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, listFlags)
		if err != nil {
			return err
		}
		r, err := c.backup.ListBackups(cmd.Context(), auth(c.token, &platformv1.ListBackupsRequest{WorkspaceId: w, ApplicationId: app, Limit: listLimit, Cursor: listCursor, DeploymentId: deploymentID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	list.Flags().Int32Var(&listLimit, "limit", 50, "分页大小")
	list.Flags().StringVar(&listCursor, "cursor", "", "分页游标")
	listFlags.bind(list)

	var deleteFlags slotSelector
	deleteCmd := &cobra.Command{Use: "delete BACKUP_ID", Short: "删除指定备份记录", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, deleteFlags)
		if err != nil {
			return err
		}
		r, err := c.backup.DeleteBackup(cmd.Context(), auth(c.token, &platformv1.DeleteBackupRequest{WorkspaceId: w, ApplicationId: app, BackupId: args[0], DeploymentId: deploymentID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	deleteFlags.bind(deleteCmd)

	var restoreFlags slotSelector
	var confirm bool
	restore := &cobra.Command{Use: "restore BACKUP_ID", Short: "恢复指定备份到当前部署槽位（覆盖数据）", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !confirm {
			return fail("INVALID_ARGUMENT", 2, false, "恢复会覆盖目标部署槽位的数据；必须显式提供 --confirm")
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, restoreFlags)
		if err != nil {
			return err
		}
		// 服务端要求 confirmation 与应用名称完全一致；CLI 以 --confirm 表达意图后
		// 代为携带应用名，避免把应用名当作第二个标志位。
		application, err := c.application.GetApplication(cmd.Context(), auth(c.token, &platformv1.GetApplicationRequest{WorkspaceId: w, ApplicationId: app}))
		if err != nil {
			return rpcError(err)
		}
		r, err := c.backup.CreateRestore(cmd.Context(), auth(c.token, &platformv1.CreateRestoreRequest{WorkspaceId: w, ApplicationId: app, BackupId: args[0], Confirmation: application.Msg.GetApplication().GetName(), DeploymentId: deploymentID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	restore.Flags().BoolVar(&confirm, "confirm", false, "确认覆盖目标部署槽位的数据")
	restoreFlags.bind(restore)

	var restoresFlags slotSelector
	var restoresLimit int32
	var restoresCursor string
	restores := &cobra.Command{Use: "restores", Short: "列出恢复记录", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		deploymentID, err := c.resolveDeploymentID(cmd.Context(), p, restoresFlags)
		if err != nil {
			return err
		}
		r, err := c.backup.ListRestores(cmd.Context(), auth(c.token, &platformv1.ListRestoresRequest{WorkspaceId: w, ApplicationId: app, Limit: restoresLimit, Cursor: restoresCursor, DeploymentId: deploymentID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	restores.Flags().Int32Var(&restoresLimit, "limit", 50, "分页大小")
	restores.Flags().StringVar(&restoresCursor, "cursor", "", "分页游标")
	restoresFlags.bind(restores)

	targets := &cobra.Command{Use: "targets", Short: "列出可用于备份的存储目标", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.storage.ListAvailableStorageTargets(cmd.Context(), auth(c.token, &platformv1.ListAvailableStorageTargetsRequest{}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}

	root.AddCommand(policy, create, list, deleteCmd, restore, restores, targets)
	return root
}

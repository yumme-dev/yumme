package clientcli

import (
	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// platformCommand groups read-only platform-management helpers that global
// admins otherwise reach through the console: cluster machines, storage
// targets, and notification channels.
func (a *clientApp) platformCommand() *cobra.Command {
	root := &cobra.Command{Use: "platform", Short: "平台管理只读助手：集群机器、存储目标、通知渠道"}

	var cluster string
	machines := &cobra.Command{Use: "machines", Short: "查看集群机器清单", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.inventory.ListClusterMachines(cmd.Context(), auth(c.token, &platformv1.ListClusterMachinesRequest{ClusterId: cluster}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	machines.Flags().StringVar(&cluster, "cluster", "", "集群 ID；留空使用默认集群")

	storage := &cobra.Command{Use: "storage", Short: "备份存储目标"}
	storageList := &cobra.Command{Use: "list", Short: "列出备份存储目标（含内置主存储）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.storage.ListStorageTargets(cmd.Context(), auth(c.token, &platformv1.ListStorageTargetsRequest{}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	storage.AddCommand(storageList)

	notifications := &cobra.Command{Use: "notifications", Short: "通知渠道"}
	notificationsList := &cobra.Command{Use: "list", Short: "列出通知渠道", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.notification.ListNotificationChannels(cmd.Context(), auth(c.token, &platformv1.ListNotificationChannelsRequest{}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	notifications.AddCommand(notificationsList)

	root.AddCommand(machines, storage, notifications)
	return root
}

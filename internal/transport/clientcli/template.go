package clientcli

import (
	"strings"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// templateCommand exposes the one-click catalog: `yumme template list|get|deploy`.
// Deploy always renders against the instance default environment because
// CatalogService.DeployTemplate has no environment selector.
func (a *clientApp) templateCommand() *cobra.Command {
	root := &cobra.Command{Use: "template", Aliases: []string{"templates"}, Short: "模板目录：浏览与一键部署应用模板"}
	var category string
	var includeDisabled bool
	list := &cobra.Command{Use: "list", Short: "列出模板目录", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.catalog.ListTemplates(cmd.Context(), auth(c.token, &platformv1.ListTemplatesRequest{Category: category, IncludeDisabled: includeDisabled}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	list.Flags().StringVar(&category, "category", "", "按分类筛选：DATABASE、MQ、STORAGE、APP")
	list.Flags().BoolVar(&includeDisabled, "include-disabled", false, "包含已停用的模板")

	get := &cobra.Command{Use: "get TEMPLATE_SLUG", Short: "查看模板详情", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, _, err := a.client()
		if err != nil {
			return err
		}
		r, err := c.catalog.GetTemplate(cmd.Context(), auth(c.token, &platformv1.GetTemplateRequest{TemplateId: args[0]}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}

	var deployName, deployEnv, idempotencyKey string
	var params []string
	deploy := &cobra.Command{Use: "deploy TEMPLATE_SLUG", Short: "一键部署模板为应用并发布", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(deployName)
		if name == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须提供 --name 应用名称")
		}
		if strings.TrimSpace(deployEnv) != "" {
			// CatalogService.DeployTemplate 没有环境选择字段；宁可拒绝也不要把
			// 显式指定的目标静默落到实例默认（生产）环境。
			return fail("INVALID_ARGUMENT", 2, false, "模板一键部署当前固定使用实例默认环境，暂不支持指定 --env")
		}
		overrides := make(map[string]string, len(params))
		for _, param := range params {
			key, value, found := strings.Cut(param, "=")
			key = strings.TrimSpace(key)
			if !found || key == "" {
				return fail("INVALID_ARGUMENT", 2, false, "--param 格式为 key=value")
			}
			overrides[key] = value
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, err := requireWorkspace(p)
		if err != nil {
			return err
		}
		key, err := mutationKey(cmd, idempotencyKey)
		if err != nil {
			return err
		}
		r, err := c.catalog.DeployTemplate(cmd.Context(), auth(c.token, &platformv1.DeployTemplateRequest{
			WorkspaceId: w, Name: name, TemplateId: args[0], Overrides: overrides, IdempotencyKey: key,
		}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	deploy.Flags().StringVar(&deployName, "name", "", "新应用名称")
	deploy.Flags().StringVar(&deployEnv, "env", "", "目标环境标识；模板一键部署暂不支持指定环境，提供即拒绝")
	deploy.Flags().StringArrayVar(&params, "param", nil, "模板变量覆盖，格式 key=value，可重复")
	deploy.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "重试沿用同一键与输入")
	_ = deploy.MarkFlagRequired("name")

	root.AddCommand(list, get, deploy)
	return root
}

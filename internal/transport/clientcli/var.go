package clientcli

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

const (
	varScopeInstance  = "instance"
	varScopeWorkspace = "workspace"
)

// varScopeType validates the --scope flag onto the API scope_type values.
func varScopeType(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", varScopeWorkspace:
		return "WORKSPACE", nil
	case varScopeInstance:
		return "INSTANCE", nil
	default:
		return "", fail("INVALID_ARGUMENT", 2, false, "--scope 只支持 instance 或 workspace")
	}
}

// resolveEnvironmentIdentifier maps an environment slug or ID onto the numeric
// environment ID the shared-variable list/upsert contracts require; empty
// stays empty. Preview resolves slugs server-side and passes through.
func (c *apiClient) resolveEnvironmentIdentifier(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return "", nil
	}
	r, err := c.inventory.ListEnvironments(ctx, auth(c.token, &platformv1.ListEnvironmentsRequest{}))
	if err != nil {
		return "", rpcError(err)
	}
	for _, environment := range r.Msg.GetEnvironments() {
		if environment.GetSlug() == identifier || environment.GetId() == identifier {
			return environment.GetId(), nil
		}
	}
	return "", fail("NOT_FOUND", 5, false, "环境 "+identifier+" 不存在；可用 yumme env list 查看已配置环境")
}

// varCommand manages instance- and workspace-scoped shared variables:
// `yumme var list|set|delete|preview`. Sensitive values are write-only and
// never echoed back; they are read from --value or standard input.
func (a *clientApp) varCommand() *cobra.Command {
	root := &cobra.Command{Use: "var", Aliases: []string{"vars", "variable", "variables"}, Short: "共享变量：实例与工作空间两层作用域"}

	var listScope, listEnv string
	list := &cobra.Command{Use: "list", Short: "列出共享变量", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		scopeType, err := varScopeType(listScope)
		if err != nil {
			return err
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		scopeID := ""
		if scopeType == "WORKSPACE" {
			scopeID, err = requireWorkspace(p)
			if err != nil {
				return err
			}
		}
		envID, err := c.resolveEnvironmentIdentifier(cmd.Context(), listEnv)
		if err != nil {
			return err
		}
		r, err := c.sharedvar.ListSharedVariables(cmd.Context(), auth(c.token, &platformv1.ListSharedVariablesRequest{ScopeType: scopeType, ScopeId: scopeID, EnvironmentId: envID}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	list.Flags().StringVar(&listScope, "scope", varScopeWorkspace, "作用域：instance 或 workspace")
	list.Flags().StringVar(&listEnv, "env", "", "按覆盖环境筛选（ID 或 slug）；留空列出全部")

	var setScope, setEnv, setValue, consumerMode, allowedTargets, description string
	var valueStdin, sensitive bool
	var expectedRevision int64
	var variableID string
	set := &cobra.Command{Use: "set NAME", Short: "创建或更新共享变量", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fail("INVALID_ARGUMENT", 2, false, "变量名不能为空")
		}
		if cmd.Flags().Changed("value") && valueStdin {
			return fail("INVALID_ARGUMENT", 2, false, "--value 与 --value-stdin 只能提供一个")
		}
		scopeType, err := varScopeType(setScope)
		if err != nil {
			return err
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		scopeID := ""
		if scopeType == "WORKSPACE" {
			scopeID, err = requireWorkspace(p)
			if err != nil {
				return err
			}
		}
		envID, err := c.resolveEnvironmentIdentifier(cmd.Context(), setEnv)
		if err != nil {
			return err
		}
		input := &platformv1.UpsertSharedVariableRequest{
			ScopeType: scopeType, ScopeId: scopeID, EnvironmentId: envID, Name: name,
			ConsumerScopeMode: strings.TrimSpace(consumerMode), Description: description,
			ExpectedRevision: expectedRevision, VariableId: strings.TrimSpace(variableID),
		}
		if cmd.Flags().Changed("sensitive") {
			input.Sensitive = &sensitive
		}
		switch {
		case valueStdin:
			value, err := readStdinVariableValue(cmd)
			if err != nil {
				return err
			}
			input.Value = &value
		case cmd.Flags().Changed("value"):
			// 显式 --value（含空串）必须覆盖已存值；完全省略才保留原值。
			input.Value = &setValue
		}
		for _, target := range strings.Split(allowedTargets, ",") {
			if trimmed := strings.TrimSpace(target); trimmed != "" {
				input.AllowedTargetIds = append(input.AllowedTargetIds, trimmed)
			}
		}
		r, err := c.sharedvar.UpsertSharedVariable(cmd.Context(), auth(c.token, input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	set.Flags().StringVar(&setScope, "scope", varScopeWorkspace, "作用域：instance 或 workspace")
	set.Flags().StringVar(&setEnv, "env", "", "环境覆盖（ID 或 slug）；留空作用于全部环境")
	set.Flags().StringVar(&setValue, "value", "", "变量值；未提供时保留已存值")
	set.Flags().BoolVar(&valueStdin, "value-stdin", false, "从标准输入读取变量值")
	set.Flags().BoolVar(&sensitive, "sensitive", false, "敏感变量：值加密存储且不再返回")
	set.Flags().StringVar(&consumerMode, "consumer-mode", "", "消费范围：ALL、SELECTED_WORKSPACES 或 SELECTED_APPS")
	set.Flags().StringVar(&allowedTargets, "allowed-targets", "", "授权目标列表，逗号分隔的工作空间或应用 ID")
	set.Flags().StringVar(&description, "description", "", "说明")
	set.Flags().Int64Var(&expectedRevision, "expected-revision", 0, "预期版本号；0 表示新建")
	set.Flags().StringVar(&variableID, "id", "", "按变量 ID 定位已有行（替代完整作用域键）")

	var deleteScope string
	var deleteRevision int64
	deleteCmd := &cobra.Command{Use: "delete VARIABLE_ID", Short: "删除共享变量", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		scopeType, err := varScopeType(deleteScope)
		if err != nil {
			return err
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		scopeID := ""
		if scopeType == "WORKSPACE" {
			scopeID, err = requireWorkspace(p)
			if err != nil {
				return err
			}
		}
		r, err := c.sharedvar.DeleteSharedVariable(cmd.Context(), auth(c.token, &platformv1.DeleteSharedVariableRequest{VariableId: args[0], ScopeType: scopeType, ScopeId: scopeID, ExpectedRevision: deleteRevision}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	deleteCmd.Flags().StringVar(&deleteScope, "scope", varScopeWorkspace, "作用域：instance 或 workspace")
	deleteCmd.Flags().Int64Var(&deleteRevision, "expected-revision", 0, "预期版本号；必须与存储版本一致")

	var previewEnv, previewDeployment string
	preview := &cobra.Command{Use: "preview", Short: "预览当前部署槽位的变量解析结果", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.sharedvar.PreviewResolvedVariables(cmd.Context(), auth(c.token, &platformv1.PreviewResolvedVariablesRequest{WorkspaceId: w, ApplicationId: app, EnvironmentId: strings.TrimSpace(previewEnv), DeploymentName: strings.TrimSpace(previewDeployment)}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	preview.Flags().StringVar(&previewEnv, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	preview.Flags().StringVar(&previewDeployment, "deployment", "", "目标部署标识（slug）；留空使用默认部署")

	root.AddCommand(list, set, deleteCmd, preview)
	return root
}

// readStdinVariableValue reads one shared-variable value from standard input:
// bounded at 64KiB, it trims exactly one trailing "\r\n" or "\n", rejects NUL
// bytes and invalid UTF-8, and preserves internal spaces, tabs and newlines
// (JVM flags, JSON payloads, PEM certificates). Unlike readStdinSecret it does
// not collapse whitespace.
func readStdinVariableValue(cmd *cobra.Command) (string, error) {
	data, err := readBounded(cmd.InOrStdin(), 64<<10)
	if err != nil {
		return "", fail("INVALID_ARGUMENT", 2, false, "读取变量值失败")
	}
	value := string(data)
	if strings.HasSuffix(value, "\r\n") {
		value = strings.TrimSuffix(value, "\r\n")
	} else {
		value = strings.TrimSuffix(value, "\n")
	}
	if strings.ContainsRune(value, '\x00') {
		return "", fail("INVALID_ARGUMENT", 2, false, "变量值不能包含 NUL 字节")
	}
	if !utf8.ValidString(value) {
		return "", fail("INVALID_ARGUMENT", 2, false, "变量值必须是有效的 UTF-8 文本")
	}
	return value, nil
}

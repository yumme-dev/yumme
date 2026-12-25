package clientcli

import (
	"errors"
	"os"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func (a *clientApp) runtimeConfigCommand() *cobra.Command {
	var envID, deploymentName string
	root := &cobra.Command{Use: "runtime-config", Short: "读取或保存应用运行配置（保存不会部署）"}
	root.PersistentFlags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	root.PersistentFlags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	var revision int64
	get := &cobra.Command{Use: "get", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.runtime.GetRuntimeConfig(cmd.Context(), auth(c.token, &platformv1.GetRuntimeConfigRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, DeploymentName: deploymentName, Revision: revision}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	get.Flags().Int64Var(&revision, "revision", 0, "指定历史配置版本，0 为当前")
	var file, key string
	save := &cobra.Command{Use: "save", Short: "从 JSON 文件或标准输入保存完整配置", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		if file == "" {
			return fail("INVALID_ARGUMENT", 2, false, "必须使用 --file 指定 JSON 文件，或使用 - 从标准输入读取")
		}
		var data []byte
		if file == "-" {
			data, err = readBounded(cmd.InOrStdin(), 4<<20)
		} else {
			var f *os.File
			f, err = os.Open(file)
			if err == nil {
				defer f.Close()
				data, err = readBounded(f, 4<<20)
			}
		}
		if err != nil {
			return configError(errors.New("读取配置失败或内容过大"))
		}
		var input platformv1.SaveRuntimeConfigRequest
		if err = (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(data, &input); err != nil {
			return fail("INVALID_ARGUMENT", 2, false, "运行配置 JSON 格式错误或含未知字段")
		}
		if (input.WorkspaceId != "" && input.WorkspaceId != w) || (input.ApplicationId != "" && input.ApplicationId != id) {
			return fail("INVALID_ARGUMENT", 2, false, "配置中的资源身份与命令上下文不一致")
		}
		input.WorkspaceId = w
		input.ApplicationId = id
		if envID != "" && input.EnvironmentId != "" && envID != input.EnvironmentId {
			return fail("INVALID_ARGUMENT", 2, false, "配置中的环境标识与 --env 不一致")
		}
		if envID != "" {
			input.EnvironmentId = envID
		}
		if deploymentName != "" && input.DeploymentName != "" && deploymentName != input.DeploymentName {
			return fail("INVALID_ARGUMENT", 2, false, "配置中的部署标识与 --deployment 不一致")
		}
		if deploymentName != "" {
			input.DeploymentName = deploymentName
		}
		if key != "" && input.IdempotencyKey != "" && key != input.IdempotencyKey {
			return fail("INVALID_ARGUMENT", 2, false, "幂等键不一致")
		}
		if key == "" {
			key = input.IdempotencyKey
		}
		input.IdempotencyKey, err = mutationKey(cmd, key)
		if err != nil {
			return err
		}
		r, err := c.runtime.SaveRuntimeConfig(cmd.Context(), auth(c.token, &input))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	save.Flags().StringVar(&file, "file", "", "配置 JSON 路径或 -；敏感配置请使用安全管道")
	save.Flags().StringVar(&key, "idempotency-key", "", "固定幂等键")
	var baseRev, targetRev int64
	compare := &cobra.Command{Use: "compare", Short: "对比两个运行配置版本差异", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.runtime.CompareRuntimeConfigs(cmd.Context(), auth(c.token, &platformv1.CompareRuntimeConfigsRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, DeploymentName: deploymentName, BaseRevision: baseRev, TargetRevision: targetRev}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	compare.Flags().Int64Var(&baseRev, "base", 0, "基准版本号")
	compare.Flags().Int64Var(&targetRev, "target", 0, "目标版本号")
	_ = compare.MarkFlagRequired("base")
	_ = compare.MarkFlagRequired("target")
	var sourceRev, expectedRev int64
	var restoreKey string
	restore := &cobra.Command{Use: "restore", Short: "恢复历史运行配置为新版本（不会自动部署）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		k, err := mutationKey(cmd, restoreKey)
		if err != nil {
			return err
		}
		r, err := c.runtime.RestoreRuntimeConfig(cmd.Context(), auth(c.token, &platformv1.RestoreRuntimeConfigRequest{WorkspaceId: w, ApplicationId: id, EnvironmentId: envID, DeploymentName: deploymentName, SourceRevision: sourceRev, ExpectedRevision: expectedRev, IdempotencyKey: k}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	restore.Flags().Int64Var(&sourceRev, "source-revision", 0, "要恢复的历史配置版本号")
	restore.Flags().Int64Var(&expectedRev, "expected-revision", 0, "当前最新配置版本号")
	restore.Flags().StringVar(&restoreKey, "idempotency-key", "", "固定幂等键")
	_ = restore.MarkFlagRequired("source-revision")
	_ = restore.MarkFlagRequired("expected-revision")
	root.AddCommand(get, save, compare, restore)
	return root
}

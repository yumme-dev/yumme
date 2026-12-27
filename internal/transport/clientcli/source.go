package clientcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

func transferURL(base, relative string) (string, error) {
	u, err := url.Parse(relative)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !strings.HasPrefix(u.Path, "/transfer/") || strings.HasPrefix(relative, "//") || strings.Contains(relative, "\\") || u.RawPath != "" {
		return "", errors.New("上传地址必须是本实例的相对传输路径")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", errors.New("上传地址路径无效")
		}
	}
	return base + u.Path, nil
}

// sourcePreview 在本机预览结果之外给出预判的构建方式。服务端受理构建时按已验证的源码快照
// 与应用构建配置重新确定并冻结，预览只用于让用户在上传前知道会发生什么。
type sourcePreview struct {
	BuildMethod string `json:"buildMethod"`
	sourcearchive.Result
}

// maxIgnoreExclusionLines caps how many .gitignore/.dockerignore exclusions
// are printed verbatim to stderr; platform/security exclusions are always
// printed in full so users see every sensitive or implicit drop.
var maxIgnoreExclusionLines = 20

func formatExcludedPath(item sourcearchive.Exclusion) string {
	if item.Directory && !strings.HasSuffix(item.Path, "/") {
		return item.Path + "/"
	}
	return item.Path
}

func writeExcludedSummary(w io.Writer, excluded []sourcearchive.Exclusion) {
	if w == nil || len(excluded) == 0 {
		return
	}
	var platformExcluded, ignoreExcluded []sourcearchive.Exclusion
	for _, item := range excluded {
		if strings.HasPrefix(item.Reason, "平台排除") {
			platformExcluded = append(platformExcluded, item)
		} else {
			ignoreExcluded = append(ignoreExcluded, item)
		}
	}
	_, _ = fmt.Fprintf(w, "源码打包已排除 %d 项（目录以 / 结尾，不会上传到构建环境）：\n", len(excluded))
	if len(platformExcluded) > 0 {
		_, _ = fmt.Fprintf(w, "  [安全与平台规则 - 共 %d 项，为保护敏感数据已自动排除，无法通过忽略规则取消]\n", len(platformExcluded))
		for _, item := range platformExcluded {
			_, _ = fmt.Fprintf(w, "    - %s（%s）\n", formatExcludedPath(item), item.Reason)
		}
	}
	if len(ignoreExcluded) > 0 {
		_, _ = fmt.Fprintf(w, "  [忽略规则 - 共 %d 项，来自 .gitignore / .dockerignore]\n", len(ignoreExcluded))
		limit := maxIgnoreExclusionLines
		if limit <= 0 || limit > len(ignoreExcluded) {
			limit = len(ignoreExcluded)
		}
		for _, item := range ignoreExcluded[:limit] {
			_, _ = fmt.Fprintf(w, "    - %s（%s）\n", formatExcludedPath(item), item.Reason)
		}
		if omitted := len(ignoreExcluded) - limit; omitted > 0 {
			_, _ = fmt.Fprintf(w, "    ... 其余 %d 项未展开，可执行 yumme deploy --dry-run 或 yumme source preview 查看完整排除清单\n", omitted)
		}
	}
	_, _ = fmt.Fprintln(w, "提示：以上排除的路径不会进入构建环境；若构建报缺少文件或目录，请先核对上述排除清单（敏感数据请勿放入源码目录，改由应用运行配置或构建密钥注入）。")
}

// previewBuildMethod 与服务端规则一致：有 Dockerfile 使用它，没有则交给 Railpack。
func previewBuildMethod(result sourcearchive.Result) string {
	if result.Dockerfile != "" {
		return "DOCKERFILE"
	}
	return "RAILPACK"
}

func (a *clientApp) sourceCommand() *cobra.Command {
	root := &cobra.Command{Use: "source", Short: "本机源码预览、上传与快照查询"}
	var sourceRoot, contextPath, dockerfile string
	var allowRoots []string
	root.PersistentFlags().StringVar(&sourceRoot, "root", ".", "本机授权根目录")
	root.PersistentFlags().StringSliceVar(&allowRoots, "allow-root", nil, "明确允许读取的根目录，可重复")
	root.PersistentFlags().StringVar(&contextPath, "context", ".", "相对根目录的构建上下文")
	root.PersistentFlags().StringVar(&dockerfile, "dockerfile", "", "相对根目录的 Dockerfile 路径；留空时使用上下文根目录的 Dockerfile，没有则作为纯源码交给服务端 Railpack 构建")
	options := func() (sourcearchive.Options, error) {
		if len(allowRoots) == 0 {
			return sourcearchive.Options{}, errors.New("必须使用 --allow-root 明确授权本机目录")
		}
		return sourcearchive.Options{Root: sourceRoot, AllowRoots: allowRoots, Context: contextPath, Dockerfile: dockerfile}, nil
	}
	preview := &cobra.Command{Use: "preview", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		o, err := options()
		if err != nil {
			return configError(err)
		}
		r, err := sourcearchive.Preview(cmd.Context(), o)
		if err != nil {
			return configError(err)
		}
		writeExcludedSummary(cmd.ErrOrStderr(), r.Excluded)
		return output(cmd, sourcePreview{BuildMethod: previewBuildMethod(r), Result: r})
	}}
	upload := &cobra.Command{Use: "upload", Short: "重新校验并上传快照，不触发构建", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		o, err := options()
		if err != nil {
			return configError(err)
		}
		if _, err = sourcearchive.Preview(cmd.Context(), o); err != nil {
			return configError(err)
		}
		completed, err := c.uploadSource(cmd.Context(), cmd.ErrOrStderr(), w, id, o)
		if err != nil {
			return err
		}
		return output(cmd, completed)
	}}
	get := &cobra.Command{Use: "get SNAPSHOT_ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, id, err := requireTarget(p)
		if err != nil {
			return err
		}
		r, err := c.source.GetSourceSnapshot(cmd.Context(), auth(c.token, &platformv1.GetSourceSnapshotRequest{WorkspaceId: w, ApplicationId: id, SnapshotId: args[0]}))
		if err != nil {
			return rpcError(err)
		}
		return output(cmd, r.Msg)
	}}
	root.AddCommand(preview, upload, get)
	return root
}

func (c *apiClient) uploadSource(ctx context.Context, stderr io.Writer, w, id string, o sourcearchive.Options) (*platformv1.CompleteSourceUploadResponse, error) {
	f, err := os.CreateTemp("", "yumme-source-*.tar.gz")
	if err != nil {
		return nil, fail("LOCAL_IO", 1, false, "无法创建本机临时文件")
	}
	name := f.Name()
	defer func() { _ = f.Close(); _ = os.Remove(name) }()
	if err = f.Chmod(0600); err != nil {
		return nil, fail("LOCAL_IO", 1, false, "无法保护本机临时文件")
	}
	result, err := sourcearchive.Archive(ctx, f, o)
	if err != nil {
		return nil, configError(err)
	}
	writeExcludedSummary(stderr, result.Excluded)
	if err = f.Sync(); err != nil {
		return nil, fail("LOCAL_IO", 1, false, "源码归档写入失败")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return nil, fail("LOCAL_IO", 1, false, "源码归档读取失败")
	}
	created, err := c.source.CreateSourceUpload(ctx, auth(c.token, &platformv1.CreateSourceUploadRequest{WorkspaceId: w, ApplicationId: id, Size: result.CompressedBytes, Sha256: result.SHA256, Dockerfile: result.Dockerfile}))
	if err != nil {
		return nil, rpcError(err)
	}
	if created.Msg.Upload == nil || created.Msg.Upload.Id == "" {
		return nil, fail("INVALID_RESPONSE", 1, false, "服务端未返回上传会话")
	}
	target, err := transferURL(c.base, created.Msg.TransferPath)
	if err != nil {
		return nil, fail("INVALID_RESPONSE", 1, false, "服务端返回了不可信的传输路径")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, f)
	if err != nil {
		return nil, fail("REQUEST_FAILED", 1, false, "无法创建上传请求")
	}
	req.ContentLength = result.CompressedBytes
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("Authorization", "Bearer "+c.token)
	client := newHTTPClient()
	client.Timeout = 10 * time.Minute
	res, err := client.Do(req)
	if err != nil {
		return nil, fail("UNAVAILABLE", 7, true, "上传中断；请检查上传状态后重试")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return nil, fail("UPLOAD_FAILED", 1, false, fmt.Sprintf("源码上传失败，HTTP %d", res.StatusCode))
	}
	completed, err := c.source.CompleteSourceUpload(ctx, auth(c.token, &platformv1.CompleteSourceUploadRequest{WorkspaceId: w, ApplicationId: id, UploadId: created.Msg.Upload.Id}))
	if err != nil {
		return nil, rpcError(err)
	}
	if completed.Msg.Snapshot == nil || completed.Msg.Snapshot.Id == "" {
		return nil, fail("INVALID_RESPONSE", 1, false, "服务端未返回源码快照")
	}
	return completed.Msg, nil
}

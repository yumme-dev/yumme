package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

const (
	maxInlineFiles      = 200
	maxInlineTotalBytes = 2 << 20
	maxInlineTarBytes   = 3 << 20
)

type snapshotGetInput struct {
	appTarget
	SnapshotID string `json:"snapshotId" jsonschema:"源码快照 ID"`
}

type snapshotListInput struct {
	appTarget
	pageInput
	ReadyOnly bool `json:"readyOnly,omitempty" jsonschema:"仅列出 READY 状态的源码快照"`
}

type uploadCreateInput struct {
	appTarget
	Size       int64  `json:"size" jsonschema:"压缩包 .tar.gz 的字节数（上限 256 MiB）"`
	SHA256     string `json:"sha256" jsonschema:"压缩包的 64 位十六进制 SHA-256 摘要"`
	Dockerfile string `json:"dockerfile,omitempty" jsonschema:"可选，相对归档根目录的 Dockerfile 路径；留空时由构建自动选择 Dockerfile 或 Railpack"`
}

type uploadCompleteInput struct {
	appTarget
	UploadID string `json:"uploadId" jsonschema:"已通过 PUT 上传完成的上传会话 ID"`
}

type inlineSourceFile struct {
	Path       string `json:"path" jsonschema:"相对项目根目录的文件路径（使用正斜杠，如 main.go、src/index.ts）"`
	Content    string `json:"content" jsonschema:"文件内容（默认 UTF-8 文本；encoding=base64 时为标准 Base64）"`
	Encoding   string `json:"encoding,omitempty" jsonschema:"内容编码：utf8（默认）或 base64"`
	Executable bool   `json:"executable,omitempty" jsonschema:"是否设置可执行权限（0755）"`
}

type uploadFilesInput struct {
	appTarget
	Dockerfile string             `json:"dockerfile,omitempty" jsonschema:"可选，相对归档根目录的 Dockerfile 路径；留空时根目录有 Dockerfile 自动使用，否则走 Railpack"`
	Files      []inlineSourceFile `json:"files" jsonschema:"要直接打包上传的文件列表（最多 200 个文件、原始内容总计上限 2 MiB）"`
}

type uploadView struct {
	ID             string    `json:"id"`
	WorkspaceID    string    `json:"workspaceId"`
	ApplicationID  string    `json:"applicationId"`
	State          string    `json:"state"`
	ExpectedSize   int64     `json:"expectedSize"`
	ExpectedSHA256 string    `json:"expectedSha256"`
	Dockerfile     string    `json:"dockerfile"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

type uploadCreateView struct {
	Upload       uploadView `json:"upload"`
	TransferPath string     `json:"transferPath"`
	TransferURL  string     `json:"transferUrl,omitempty"`
}

type snapshotView struct {
	ID              string    `json:"id"`
	WorkspaceID     string    `json:"workspaceId"`
	ApplicationID   string    `json:"applicationId"`
	State           string    `json:"state"`
	SHA256          string    `json:"sha256"`
	CompressedBytes int64     `json:"compressedBytes"`
	ExpandedBytes   int64     `json:"expandedBytes"`
	FileBytes       int64     `json:"fileBytes"`
	EntryCount      int64     `json:"entryCount"`
	Dockerfile      string    `json:"dockerfile"`
	CreatedAt       time.Time `json:"createdAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

func toSnapshotView(v source.Snapshot) snapshotView {
	return snapshotView{
		ID:              v.ID,
		WorkspaceID:     v.WorkspaceID,
		ApplicationID:   v.ApplicationID,
		State:           v.State,
		SHA256:          v.SHA256,
		CompressedBytes: v.CompressedBytes,
		ExpandedBytes:   v.ExpandedBytes,
		FileBytes:       v.FileBytes,
		EntryCount:      v.EntryCount,
		Dockerfile:      v.Dockerfile,
		CreatedAt:       v.CreatedAt,
		ExpiresAt:       v.ExpiresAt,
	}
}

func registerSourceTools(server *sdk.Server, s scope) {
	typedTool(server, "source_snapshot_get", "读取指定应用已上传源码快照的摘要；不读取原始源码或主机文件。", annotations(true, false, true, false), func(ctx context.Context, in snapshotGetInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.SnapshotID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或快照 ID 无效")
		}
		v, err := s.services.Sources.GetSnapshot(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.SnapshotID)
		if err != nil {
			return nil, failure(err)
		}
		return toSnapshotView(v), nil
	})

	typedTool(server, "source_snapshot_list", "分页列出应用的源码快照（新到旧，含状态、摘要、大小与过期时间）；不读取原始源码。", annotations(true, false, true, false), func(ctx context.Context, in snapshotListInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或分页参数无效")
		}
		page, err := s.services.Sources.ListSnapshots(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.Limit, in.Cursor, in.ReadyOnly)
		if err != nil {
			return nil, failure(err)
		}
		items := make([]snapshotView, 0, len(page.Items))
		for _, item := range page.Items {
			items = append(items, toSnapshotView(item))
		}
		return map[string]any{"snapshots": items, "nextCursor": page.NextCursor}, nil
	})

	typedTool(server, "source_upload_create", "为大文件源码归档（.tar.gz）创建上传会话，返回 transferPath/transferUrl；调用方随后使用同一 Bearer 凭证 HTTP PUT 归档内容，再调用 source_upload_complete 生成快照。上传会话 ID 即源码快照 ID。", annotations(false, false, false, false), func(ctx context.Context, in uploadCreateInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || in.Size <= 0 || strings.TrimSpace(in.SHA256) == "" {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、压缩包大小或 SHA-256 无效")
		}
		v, err := s.services.Sources.CreateUpload(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, source.CreateInput{
			Size:       in.Size,
			SHA256:     strings.TrimSpace(in.SHA256),
			Dockerfile: in.Dockerfile,
		})
		if err != nil {
			return nil, failure(err)
		}
		transferPath := "/transfer/w/" + v.WorkspaceID + "/apps/" + v.ApplicationID + "/uploads/" + v.ID
		transferURL := ""
		if s.baseURL != "" {
			transferURL = s.baseURL + transferPath
		}
		return uploadCreateView{
			Upload: uploadView{
				ID:             v.ID,
				WorkspaceID:    v.WorkspaceID,
				ApplicationID:  v.ApplicationID,
				State:          v.State,
				ExpectedSize:   v.ExpectedSize,
				ExpectedSHA256: v.ExpectedSHA256,
				Dockerfile:     v.Dockerfile,
				ExpiresAt:      v.ExpiresAt,
			},
			TransferPath: transferPath,
			TransferURL:  transferURL,
		}, nil
	})

	typedTool(server, "source_upload_complete", "完成已通过 PUT /transfer/... 上传的源码会话，服务端校验归档后生成不可变源码快照。", annotations(false, false, true, false), func(ctx context.Context, in uploadCompleteInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.UploadID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或上传会话 ID 无效")
		}
		v, err := s.services.Sources.CompleteUpload(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.UploadID)
		if err != nil {
			return nil, failure(err)
		}
		return toSnapshotView(v), nil
	})

	typedTool(server, "source_upload_files", "直接提交小规模源码文件列表（最多 200 个文件、总计 2 MiB，支持 utf8/base64），由服务端在内存中按安全规则打包并生成源码快照，无需本地 CLI；更大项目请使用 CLI 或 source_upload_create + HTTP PUT + source_upload_complete。", annotations(false, false, false, false), func(ctx context.Context, in uploadFilesInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || len(in.Files) == 0 {
			return nil, toolError("INVALID_ARGUMENT", "必须提供有效应用定位与至少一个文件")
		}
		if len(in.Files) > maxInlineFiles {
			return nil, toolError("RESOURCE_EXHAUSTED", "单次直传最多支持 200 个文件，大项目请使用 CLI 或 source_upload_create")
		}
		memFiles := make([]sourcearchive.MemoryFile, 0, len(in.Files))
		var totalBytes int64
		for _, item := range in.Files {
			var content []byte
			switch strings.ToLower(strings.TrimSpace(item.Encoding)) {
			case "", "utf8", "utf-8":
				content = []byte(item.Content)
			case "base64":
				decoded, err := base64.StdEncoding.DecodeString(item.Content)
				if err != nil {
					return nil, toolError("INVALID_ARGUMENT", "文件 "+item.Path+" 的 base64 内容无效")
				}
				content = decoded
			default:
				return nil, toolError("INVALID_ARGUMENT", "不支持的 encoding，仅支持 utf8 或 base64")
			}
			totalBytes += int64(len(content))
			if totalBytes > maxInlineTotalBytes {
				return nil, toolError("RESOURCE_EXHAUSTED", "单次直传文件总大小超过 2 MiB，大项目请使用 CLI 或 source_upload_create")
			}
			memFiles = append(memFiles, sourcearchive.MemoryFile{
				Path:       item.Path,
				Content:    content,
				Executable: item.Executable,
			})
		}
		var archiveBuf bytes.Buffer
		archived, err := sourcearchive.ArchiveMemory(ctx, &archiveBuf, memFiles, in.Dockerfile, sourcearchive.Limits{
			MaxCompressedBytes: maxInlineTarBytes,
			MaxExpandedBytes:   maxInlineTarBytes,
			MaxEntries:         maxInlineFiles * 4,
		})
		if err != nil {
			return nil, failure(err)
		}
		upload, err := s.services.Sources.CreateUpload(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, source.CreateInput{
			Size:       archived.CompressedBytes,
			SHA256:     archived.SHA256,
			Dockerfile: archived.Dockerfile,
		})
		if err != nil {
			return nil, failure(err)
		}
		if _, err := s.services.Sources.PutUpload(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, upload.ID, bytes.NewReader(archiveBuf.Bytes())); err != nil {
			return nil, failure(err)
		}
		snapshot, err := s.services.Sources.CompleteUpload(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, upload.ID)
		if err != nil {
			return nil, failure(err)
		}
		return toSnapshotView(snapshot), nil
	})
}

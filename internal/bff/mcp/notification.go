package mcp

import (
	"context"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/notification"
)

// notification 工具把通知中心渠道管理与投递历史暴露给全局管理员；渠道配置
// 只在 create/update/test 传入，任何返回都只带脱敏摘要，绝不回显密钥。

type notificationChannelIDInput struct {
	ChannelID string `json:"channelId" jsonschema:"通知渠道 ID"`
}

type notificationChannelCreateInput struct {
	Name         string   `json:"name" jsonschema:"渠道名称（1-100 字符，全局唯一）"`
	ChannelType  string   `json:"channelType" jsonschema:"渠道类型：WEBHOOK | FEISHU | SLACK | DISCORD | TELEGRAM | EMAIL"`
	Enabled      bool     `json:"enabled" jsonschema:"是否启用"`
	ScopeMode    string   `json:"scopeMode" jsonschema:"作用范围：ALL_WORKSPACES 或 SELECTED_WORKSPACES"`
	Events       []string `json:"events" jsonschema:"订阅事件列表：DEPLOY_SUCCEEDED | DEPLOY_FAILED | BUILD_FAILED | BACKUP_SUCCEEDED | BACKUP_FAILED"`
	WorkspaceIDs []string `json:"workspaceIds,omitempty" jsonschema:"SELECTED_WORKSPACES 作用域下的工作空间 ID 列表"`
	ConfigJSON   string   `json:"configJson" jsonschema:"渠道配置 JSON 对象（按渠道类型校验，服务端加密落库且不再返回）"`
}

type notificationChannelUpdateInput struct {
	ChannelID        string   `json:"channelId" jsonschema:"目标通知渠道 ID"`
	Name             string   `json:"name" jsonschema:"渠道名称"`
	Enabled          bool     `json:"enabled" jsonschema:"是否启用"`
	ScopeMode        string   `json:"scopeMode" jsonschema:"作用范围：ALL_WORKSPACES 或 SELECTED_WORKSPACES"`
	Events           []string `json:"events" jsonschema:"订阅事件列表（整体替换）"`
	WorkspaceIDs     []string `json:"workspaceIds,omitempty" jsonschema:"SELECTED_WORKSPACES 作用域下的工作空间 ID 列表"`
	ConfigJSON       string   `json:"configJson,omitempty" jsonschema:"留空保持已存配置；提供 JSON 对象则整体替换（目标变更时必须显式提供新凭据）"`
	ExpectedRevision int64    `json:"expectedRevision" jsonschema:"乐观锁：当前 revision"`
}

type notificationChannelTestInput struct {
	ChannelID        string `json:"channelId,omitempty" jsonschema:"测试已保存渠道时传渠道 ID；留空则测试下方草稿配置"`
	ConfigJSON       string `json:"configJson,omitempty" jsonschema:"草稿配置 JSON 对象（channelId 留空时必填）"`
	ChannelType      string `json:"channelType,omitempty" jsonschema:"草稿配置对应的渠道类型（channelId 留空时必填）"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty" jsonschema:"可选；非 0 时校验已保存渠道的当前 revision"`
}

type notificationDeliveryListInput struct {
	ChannelID string `json:"channelId,omitempty" jsonschema:"留空列出全部渠道的投递历史"`
	pageInput
}

func registerNotificationTools(server *sdk.Server, s scope) {
	if s.services.Notifications == nil {
		return
	}
	typedTool(server, "notification_channel_list", "列出实例全部通知渠道（仅全局管理员）；配置只返回脱敏摘要。", annotations(true, false, true, false), func(ctx context.Context, _ emptyInput) (any, *sdk.CallToolResult) {
		channels, err := s.services.Notifications.ListChannels(ctx, s.caller(ctx))
		if err != nil {
			return nil, failure(err)
		}
		if channels == nil {
			channels = []notification.ChannelView{}
		}
		return map[string]any{"channels": channels}, nil
	})
	typedTool(server, "notification_channel_get", "读取一个通知渠道的定义与脱敏配置摘要（仅全局管理员）。", annotations(true, false, true, false), func(ctx context.Context, in notificationChannelIDInput) (any, *sdk.CallToolResult) {
		if !validID(in.ChannelID) {
			return nil, toolError("INVALID_ARGUMENT", "渠道 ID 无效")
		}
		out, err := s.services.Notifications.GetChannel(ctx, s.caller(ctx), in.ChannelID)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "notification_channel_create", "创建通知渠道；配置 JSON 按渠道类型校验并加密落库，创建后不再返回明文。", annotations(false, false, true, false), func(ctx context.Context, in notificationChannelCreateInput) (any, *sdk.CallToolResult) {
		if strings.TrimSpace(in.Name) == "" || !validNotificationChannelType(in.ChannelType) || strings.TrimSpace(in.ConfigJSON) == "" {
			return nil, toolError("INVALID_ARGUMENT", "名称、渠道类型或配置 JSON 无效")
		}
		if !validNotificationScope(in.ScopeMode, in.WorkspaceIDs) {
			return nil, toolError("INVALID_ARGUMENT", "作用范围或工作空间列表无效")
		}
		out, err := s.services.Notifications.CreateChannel(ctx, s.caller(ctx), notification.CreateChannelInput{
			Name: in.Name, ChannelType: in.ChannelType, Enabled: in.Enabled,
			ScopeMode: in.ScopeMode, Events: in.Events, WorkspaceIDs: in.WorkspaceIDs,
			ConfigJSON: in.ConfigJSON,
		})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "notification_channel_update", "更新通知渠道（乐观锁）；configJson 留空保持已存配置，提供则整体替换且目标变更时必须显式提供新凭据。", annotations(false, true, true, false), func(ctx context.Context, in notificationChannelUpdateInput) (any, *sdk.CallToolResult) {
		if !validID(in.ChannelID) || strings.TrimSpace(in.Name) == "" || in.ExpectedRevision < 1 {
			return nil, toolError("INVALID_ARGUMENT", "渠道 ID、名称或乐观锁版本号无效")
		}
		if !validNotificationScope(in.ScopeMode, in.WorkspaceIDs) {
			return nil, toolError("INVALID_ARGUMENT", "作用范围或工作空间列表无效")
		}
		out, err := s.services.Notifications.UpdateChannel(ctx, s.caller(ctx), in.ChannelID, notification.UpdateChannelInput{
			Name: in.Name, Enabled: in.Enabled, ScopeMode: in.ScopeMode,
			Events: in.Events, WorkspaceIDs: in.WorkspaceIDs, ConfigJSON: in.ConfigJSON,
			ExpectedRevision: in.ExpectedRevision,
		})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "notification_channel_delete", "删除通知渠道（投递历史保留）；重复删除返回 NOT_FOUND 之外按幂等处理。", annotations(false, true, true, false), func(ctx context.Context, in notificationChannelIDInput) (any, *sdk.CallToolResult) {
		if !validID(in.ChannelID) {
			return nil, toolError("INVALID_ARGUMENT", "渠道 ID 无效")
		}
		if err := s.services.Notifications.DeleteChannel(ctx, s.caller(ctx), in.ChannelID); err != nil {
			return nil, failure(err)
		}
		return map[string]any{"deleted": true, "channelId": in.ChannelID}, nil
	})
	typedTool(server, "notification_channel_test", "对已保存渠道或未保存草稿执行一次真实测试发送，返回可达性结果；全程脱敏。", annotations(false, false, false, false), func(ctx context.Context, in notificationChannelTestInput) (any, *sdk.CallToolResult) {
		if in.ChannelID != "" {
			if !validID(in.ChannelID) {
				return nil, toolError("INVALID_ARGUMENT", "渠道 ID 无效")
			}
		} else {
			if !validNotificationChannelType(in.ChannelType) || strings.TrimSpace(in.ConfigJSON) == "" {
				return nil, toolError("INVALID_ARGUMENT", "草稿测试需要渠道类型与配置 JSON")
			}
		}
		out, err := s.services.Notifications.TestChannel(ctx, s.caller(ctx), in.ChannelID, in.ChannelType, in.ConfigJSON, in.ExpectedRevision)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "notification_delivery_list", "分页列出通知投递历史（新到旧，含状态、尝试次数与脱敏错误信息）。", annotations(true, false, true, false), func(ctx context.Context, in notificationDeliveryListInput) (any, *sdk.CallToolResult) {
		if in.ChannelID != "" && !validID(in.ChannelID) {
			return nil, toolError("INVALID_ARGUMENT", "渠道 ID 无效")
		}
		if !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "分页参数无效")
		}
		out, err := s.services.Notifications.ListDeliveries(ctx, s.caller(ctx), in.ChannelID, in.Limit, in.Cursor)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
}

// validNotificationChannelType mirrors the domain's channel whitelist at the
// MCP argument layer.
func validNotificationChannelType(channelType string) bool {
	switch channelType {
	case notification.TypeWebhook, notification.TypeFeishu, notification.TypeSlack,
		notification.TypeDiscord, notification.TypeTelegram, notification.TypeEmail:
		return true
	default:
		return false
	}
}

// validNotificationScope enforces ALL_WORKSPACES-without-list and
// SELECTED_WORKSPACES-with-list at the MCP argument layer.
func validNotificationScope(scopeMode string, workspaceIDs []string) bool {
	switch scopeMode {
	case notification.ScopeAll:
		return len(workspaceIDs) == 0
	case notification.ScopeSelected:
		return true
	default:
		return false
	}
}

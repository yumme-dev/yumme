// Package notification implements the notification center: channel
// management, the transactional delivery outbox and the multi-replica lease
// dispatcher. Channel credentials (webhook URLs and secrets, Telegram bot
// tokens, SMTP accounts) live only in the encrypted_config column as
// AES-256-GCM ciphertext; every read returns a masked, secret-free summary
// and every outbound send crosses the netguard trust boundary.
package notification

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
)

// Channel types supported at v0.4.0.
const (
	TypeWebhook  = "WEBHOOK"
	TypeFeishu   = "FEISHU"
	TypeSlack    = "SLACK"
	TypeDiscord  = "DISCORD"
	TypeTelegram = "TELEGRAM"
	TypeEmail    = "EMAIL"
)

// Events a channel can subscribe to at v0.4.0. The events column stays an
// open JSONB array so later releases can extend the whitelist without DDL.
const (
	EventDeploySucceeded = "DEPLOY_SUCCEEDED"
	EventDeployFailed    = "DEPLOY_FAILED"
	EventBuildFailed     = "BUILD_FAILED"
	EventBackupSucceeded = "BACKUP_SUCCEEDED"
	EventBackupFailed    = "BACKUP_FAILED"
)

// Scope modes: ALL_WORKSPACES subscribes every workspace; SELECTED_WORKSPACES
// subscribes only the listed workspace IDs. Archiving a workspace removes its
// ID from the list but never flips the mode.
const (
	ScopeAll      = "ALL_WORKSPACES"
	ScopeSelected = "SELECTED_WORKSPACES"
)

// Delivery states of the transactional outbox.
const (
	StatePending   = "PENDING"
	StateSending   = "SENDING"
	StateSucceeded = "SUCCEEDED"
	StateFailed    = "FAILED"
)

var channelTypes = map[string]bool{
	TypeWebhook: true, TypeFeishu: true, TypeSlack: true,
	TypeDiscord: true, TypeTelegram: true, TypeEmail: true,
}

var knownEvents = map[string]bool{
	EventDeploySucceeded: true, EventDeployFailed: true, EventBuildFailed: true,
	EventBackupSucceeded: true, EventBackupFailed: true,
}

var scopeModes = map[string]bool{ScopeAll: true, ScopeSelected: true}

// httpSendTimeout bounds every guarded outbound send. A variable so tests
// can shorten it when proving that hanging servers cannot stall senders.
var httpSendTimeout = 10 * time.Second

// configJSONLimit bounds the plaintext channel configuration; the ciphertext
// column CHECK tops out far above this after base64 expansion.
const configJSONLimit = 16 * 1024

// channelRecord maps notification_channels. EncryptedConfig holds the whole
// channel-type-specific configuration as ENC(v1.…) ciphertext, encrypted and
// decrypted manually through the SecretBox (same convention as
// inventory.registryRecord and oauth.oidcProviderRecord): writes encrypt with
// the resource identity below before the row reaches the database, reads
// decrypt explicitly — the column never carries plaintext and never leaves
// this package; views only carry the masked summary.
type channelRecord struct {
	ID           int64    `gorm:"column:id;primaryKey;autoIncrement"`
	Name         string   `gorm:"column:name"`
	ChannelType  string   `gorm:"column:channel_type"`
	Enabled      bool     `gorm:"column:enabled"`
	ScopeMode    string   `gorm:"column:scope_mode"`
	Events       []string `gorm:"column:events;type:jsonb;serializer:json"`
	WorkspaceIDs []string `gorm:"column:workspace_ids;type:jsonb;serializer:json"`
	// EncryptedConfig is only ever the ENC(v1.…) ciphertext of the config.
	EncryptedConfig string    `gorm:"column:encrypted_config"`
	Revision        int64     `gorm:"column:revision"`
	CreatedAt       time.Time `gorm:"column:created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at"`
	CreatedBy       *string   `gorm:"column:created_by;default:null"`
	UpdatedBy       *string   `gorm:"column:updated_by;default:null"`
}

// EncryptionIdentity binds the encrypted_config ciphertext to the exact
// channel row: a ciphertext copied from another channel fails to decrypt.
func (r channelRecord) EncryptionIdentity(column string) string {
	if column != "encrypted_config" {
		return ""
	}
	return "notification_channels:" + strconv.FormatInt(r.ID, 10) + ":encrypted_config"
}

func (channelRecord) TableName() string { return "notification_channels" }

// deliveryRecord maps notification_deliveries, the transactional outbox and
// delivery history. Payload stays public and desensitized (no secrets).
type deliveryRecord struct {
	ID             int64          `gorm:"column:id;primaryKey;autoIncrement"`
	ChannelID      int64          `gorm:"column:channel_id"`
	EventType      string         `gorm:"column:event_type"`
	WorkspaceID    *int64         `gorm:"column:workspace_id;default:null"`
	ApplicationID  *int64         `gorm:"column:application_id;default:null"`
	ClusterID      *int64         `gorm:"column:cluster_id;default:null"`
	DedupKey       string         `gorm:"column:dedup_key"`
	Payload        map[string]any `gorm:"column:payload;type:jsonb;serializer:json;default:'{}'"`
	State          string         `gorm:"column:state"`
	AttemptCount   int32          `gorm:"column:attempt_count"`
	NextAttemptAt  time.Time      `gorm:"column:next_attempt_at"`
	ClaimedBy      string         `gorm:"column:claimed_by"`
	ClaimToken     string         `gorm:"column:claim_token"`
	ClaimExpiresAt *time.Time     `gorm:"column:claim_expires_at;default:null"`
	LastError      string         `gorm:"column:last_error"`
	SentAt         *time.Time     `gorm:"column:sent_at;default:null"`
	CreatedAt      time.Time      `gorm:"column:created_at"`
	UpdatedAt      time.Time      `gorm:"column:updated_at"`
	CreatedBy      *string        `gorm:"column:created_by;default:null"`
	UpdatedBy      *string        `gorm:"column:updated_by;default:null"`
}

func (deliveryRecord) TableName() string { return "notification_deliveries" }

// ChannelView is the public read view of one notification channel. The
// configuration never appears here, only the masked ConfigSummary.
type ChannelView struct {
	ID            int64
	Name          string
	ChannelType   string
	Enabled       bool
	ScopeMode     string
	Events        []string
	WorkspaceIDs  []string
	ConfigSummary string
	Revision      int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// DeliveryView is the public read view of one outbox delivery.
type DeliveryView struct {
	ID            int64
	ChannelID     int64
	EventType     string
	WorkspaceID   string
	ApplicationID string
	ClusterID     string
	State         string
	AttemptCount  int32
	LastError     string
	SentAt        *time.Time
	CreatedAt     time.Time
}

// DeliveryPage is one cursor-paginated delivery listing (id DESC).
type DeliveryPage struct {
	Items      []DeliveryView
	NextCursor string
}

// TestResult reports one guarded test send.
type TestResult struct {
	OK       bool
	Message  string
	TestedAt time.Time
}

// CreateChannelInput carries one new channel; ConfigJSON is a required JSON
// object with channel-type-specific keys.
type CreateChannelInput struct {
	Name         string
	ChannelType  string
	Enabled      bool
	ScopeMode    string
	Events       []string
	WorkspaceIDs []string
	ConfigJSON   string
}

// UpdateChannelInput replaces the editable fields wholesale. ConfigJSON empty
// keeps the stored configuration; a JSON object replaces it.
type UpdateChannelInput struct {
	Name             string
	Enabled          bool
	ScopeMode        string
	Events           []string
	WorkspaceIDs     []string
	ConfigJSON       string
	ExpectedRevision int64
}

// Per-channel-type configuration structs. Values are desensitized before they
// ever reach a view, a log or an error message.

type webhookConfig struct {
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

type feishuConfig struct {
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

type slackConfig struct {
	URL string `json:"url"`
}

type discordConfig struct {
	URL string `json:"url"`
}

type telegramConfig struct {
	APIBase string `json:"api_base,omitempty"` // defaults to https://api.telegram.org
	ChatID  string `json:"chat_id"`
	Token   string `json:"token"`
}

type emailConfig struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	StartTLS bool     `json:"start_tls"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
}

func defaultTelegramAPIBase() string { return "https://api.telegram.org" }

func allowedConfigKeys(channelType string) map[string]bool {
	switch channelType {
	case TypeWebhook, TypeFeishu:
		return map[string]bool{"url": true, "secret": true}
	case TypeSlack, TypeDiscord:
		return map[string]bool{"url": true}
	case TypeTelegram:
		return map[string]bool{"api_base": true, "chat_id": true, "token": true}
	case TypeEmail:
		return map[string]bool{"host": true, "port": true, "start_tls": true, "username": true, "password": true, "from": true, "to": true}
	default:
		return nil
	}
}

// parseConfigObject decodes strict JSON object text, rejecting duplicate or
// non-canonical keys (including Unicode folding aliases such as U+017F),
// unknown fields for channelType, and any trailing syntax or tokens other
// than io.EOF so the validated typed config always matches what gets persisted.
func parseConfigObject(channelType, configJSON string) (map[string]any, error) {
	if strings.TrimSpace(configJSON) == "" {
		return nil, invalid("配置不能为空")
	}
	if len(configJSON) > configJSONLimit {
		return nil, invalid("配置超过大小限制")
	}
	allowed := allowedConfigKeys(channelType)
	if allowed == nil {
		return nil, invalid("不支持的渠道类型")
	}
	decoder := json.NewDecoder(strings.NewReader(configJSON))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, invalid("配置必须是合法的 JSON 对象")
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, invalid("配置必须是合法的 JSON 对象")
	}
	raw := make(map[string]any)
	seen := make(map[string]bool)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, invalid("配置必须是合法的 JSON 对象")
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, invalid("配置键名必须是字符串")
		}
		if !allowed[key] {
			return nil, invalid("配置包含不支持或非规范的字段：" + key)
		}
		if seen[key] {
			return nil, invalid("配置包含重复字段：" + key)
		}
		seen[key] = true
		var val any
		if err := decoder.Decode(&val); err != nil {
			return nil, invalid("配置必须是合法的 JSON 对象")
		}
		raw[key] = val
	}
	endToken, err := decoder.Token()
	if err != nil {
		return nil, invalid("配置必须是合法的 JSON 对象")
	}
	if endDelim, ok := endToken.(json.Delim); !ok || endDelim != '}' {
		return nil, invalid("配置必须是合法的 JSON 对象")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("配置必须是一个合法的 JSON 对象")
	}
	return raw, nil
}

// decodeConfig unmarshals strict JSON object text into one typed config
// struct, rejecting unknown keys so a mistyped secret name cannot silently
// vanish.
func decodeConfig[T any](configJSON string) (T, error) {
	var out T
	decoder := json.NewDecoder(strings.NewReader(configJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		return out, invalid("配置结构与所选渠道类型不匹配")
	}
	return out, nil
}

func marshalCanonical(cfg any) (string, error) {
	canonical, err := json.Marshal(cfg)
	if err != nil {
		return "", invalid("配置无法序列化")
	}
	return string(canonical), nil
}

// validateConfig validates the full plaintext config for channelType. When
// policy is provided via validateConfigWithOptions, webhook URLs also pass
// static netguard SSRF checks (without DNS resolution). The returned canonical
// JSON is serialized from the normalized typed struct so stored bytes always
// match the validated target.
func validateConfig(channelType, configJSON string, policy *netguard.Policy) (string, any, error) {
	return validateConfigWithOptions(channelType, configJSON, policy, true)
}

func validateConfigStructural(channelType, configJSON string) (string, any, error) {
	return validateConfigWithOptions(channelType, configJSON, nil, false)
}

func validateConfigWithOptions(channelType, configJSON string, policy *netguard.Policy, checkNetguard bool) (string, any, error) {
	if _, err := parseConfigObject(channelType, configJSON); err != nil {
		return "", nil, err
	}
	switch channelType {
	case TypeWebhook:
		cfg, err := decodeConfig[webhookConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		normalizedURL, err := validateWebhookLikeURL(cfg.URL, policy, checkNetguard)
		if err != nil {
			return "", nil, err
		}
		cfg.URL = normalizedURL
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	case TypeFeishu:
		cfg, err := decodeConfig[feishuConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		normalizedURL, err := validateWebhookLikeURL(cfg.URL, policy, checkNetguard)
		if err != nil {
			return "", nil, err
		}
		cfg.URL = normalizedURL
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	case TypeSlack:
		cfg, err := decodeConfig[slackConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		normalizedURL, err := validateWebhookLikeURL(cfg.URL, policy, checkNetguard)
		if err != nil {
			return "", nil, err
		}
		cfg.URL = normalizedURL
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	case TypeDiscord:
		cfg, err := decodeConfig[discordConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		normalizedURL, err := validateWebhookLikeURL(cfg.URL, policy, checkNetguard)
		if err != nil {
			return "", nil, err
		}
		cfg.URL = normalizedURL
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	case TypeTelegram:
		cfg, err := decodeConfig[telegramConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		if cfg.APIBase == "" {
			cfg.APIBase = defaultTelegramAPIBase()
		}
		normalizedBase, err := validateWebhookLikeURL(cfg.APIBase, policy, checkNetguard)
		if err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(cfg.ChatID) == "" {
			return "", nil, invalid("Telegram 配置缺少 chat_id")
		}
		if strings.TrimSpace(cfg.Token) == "" {
			return "", nil, invalid("Telegram 配置缺少 bot token")
		}
		if len(cfg.Token) > 256 {
			return "", nil, invalid("Telegram bot token 过长")
		}
		cfg.ChatID = strings.TrimSpace(cfg.ChatID)
		cfg.Token = strings.TrimSpace(cfg.Token)
		cfg.APIBase = strings.TrimRight(normalizedBase, "/")
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	case TypeEmail:
		cfg, err := decodeConfig[emailConfig](configJSON)
		if err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(cfg.Host) == "" {
			return "", nil, invalid("SMTP 配置缺少主机")
		}
		if cfg.Port < 1 || cfg.Port > 65535 {
			return "", nil, invalid("SMTP 端口必须在 1-65535 之间")
		}
		if (cfg.Username == "") != (cfg.Password == "") {
			return "", nil, invalid("SMTP 账号与密码必须同时提供或同时留空")
		}
		if err := validateEmailAddress(cfg.From); err != nil {
			return "", nil, err
		}
		if len(cfg.To) == 0 {
			return "", nil, invalid("SMTP 配置至少需要一个收件人")
		}
		for _, to := range cfg.To {
			if err := validateEmailAddress(to); err != nil {
				return "", nil, err
			}
		}
		cfg.Host = strings.ToLower(strings.TrimSpace(cfg.Host))
		cfg.From = strings.TrimSpace(cfg.From)
		for i := range cfg.To {
			cfg.To[i] = strings.TrimSpace(cfg.To[i])
		}
		canonical, err := marshalCanonical(cfg)
		if err != nil {
			return "", nil, err
		}
		return canonical, cfg, nil
	default:
		return "", nil, invalid("不支持的渠道类型")
	}
}

// validateWebhookLikeURL rejects CR/LF in the raw input before trimming,
// enforces structural validity, and (when checkNetguard is true on persistence
// paths) checks the static netguard SSRF policy without DNS resolution.
// Outbound sends and draft test sends continue to run full DNS-resolved
// netguard checks inside sendNow. Error messages never echo the raw URL.
func validateWebhookLikeURL(rawURL string, policy *netguard.Policy, checkNetguard bool) (string, error) {
	if strings.ContainsAny(rawURL, "\r\n") {
		return "", invalid("URL 不能包含换行")
	}
	trimmed := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" {
		return "", invalid("URL 缺少主机或无法解析")
	}
	if parsed.User != nil {
		return "", invalid("URL 不能内嵌账号密码")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return "", invalid("URL 只支持 http/https")
	}
	if checkNetguard {
		if _, err := policy.ValidateURLStatic(netguard.PurposeNotification, trimmed); err != nil {
			return "", invalid("URL 未通过安全策略校验：" + err.Error())
		}
	}
	return trimmed, nil
}

// validateEmailAddress enforces minimal addressing hygiene and rejects
// CR/LF header injection.
func validateEmailAddress(address string) error {
	address = strings.TrimSpace(address)
	if address == "" || len(address) > 254 {
		return invalid("邮箱地址无效")
	}
	if strings.ContainsAny(address, "\r\n \t") || strings.Count(address, "@") != 1 {
		return invalid("邮箱地址无效")
	}
	local, domain, _ := strings.Cut(address, "@")
	if local == "" || domain == "" || !strings.Contains(domain, ".") {
		return invalid("邮箱地址无效")
	}
	return nil
}

// destinationOf extracts the credential-relevant target of a stored config:
// the webhook-like URL (query and fragment stripped), the Telegram API host,
// or the SMTP server host. Two configs with the same destination may reuse
// credentials; a changed destination must never inherit them silently.
func destinationOf(channelType, configJSON string) string {
	switch channelType {
	case TypeWebhook:
		cfg, err := decodeConfig[webhookConfig](configJSON)
		if err != nil {
			return ""
		}
		return stripURLTarget(cfg.URL)
	case TypeFeishu:
		cfg, err := decodeConfig[feishuConfig](configJSON)
		if err != nil {
			return ""
		}
		return stripURLTarget(cfg.URL)
	case TypeSlack:
		cfg, err := decodeConfig[slackConfig](configJSON)
		if err != nil {
			return ""
		}
		return stripURLTarget(cfg.URL)
	case TypeDiscord:
		cfg, err := decodeConfig[discordConfig](configJSON)
		if err != nil {
			return ""
		}
		return stripURLTarget(cfg.URL)
	case TypeTelegram:
		cfg, err := decodeConfig[telegramConfig](configJSON)
		if err != nil {
			return ""
		}
		base := cfg.APIBase
		if base == "" {
			base = defaultTelegramAPIBase()
		}
		if parsed, err := url.Parse(base); err == nil {
			return strings.ToLower(parsed.Host)
		}
		return ""
	case TypeEmail:
		cfg, err := decodeConfig[emailConfig](configJSON)
		if err != nil {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(cfg.Host))
	default:
		return ""
	}
}

// stripURLTarget normalizes an URL to scheme://host[:port]/path so a query
// or fragment tweak still counts as the same destination, while any host or
// path change counts as a new one.
func stripURLTarget(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	target := parsed.Scheme + "://" + strings.ToLower(parsed.Host) + parsed.EscapedPath()
	return strings.TrimRight(target, "/")
}

// secretPresentIn reports whether the raw JSON object carries a non-empty
// value for a secret-ish key.
func secretPresentIn(raw map[string]any, key string) bool {
	value, ok := raw[key]
	if !ok || value == nil {
		return false
	}
	text, ok := value.(string)
	return ok && strings.TrimSpace(text) != ""
}

// configSecretKeys lists the credential keys per channel type whose stored
// value must not silently carry over to a changed destination.
var configSecretKeys = map[string]string{
	TypeWebhook:  "secret",
	TypeFeishu:   "secret",
	TypeTelegram: "token",
	TypeEmail:    "password",
}

// destinationChangedRequiresSecrets enforces the destination-change
// credential rule: only when the stored config carried a credential may a
// changed destination demand a fresh one. Secretless webhooks and
// unauthenticated SMTP relays change destination freely; a signed webhook
// cannot silently drop its signing secret while moving to a new target.
func destinationChangedRequiresSecrets(channelType, oldConfigJSON, newConfigJSON string) error {
	oldDestination := destinationOf(channelType, oldConfigJSON)
	newDestination := destinationOf(channelType, newConfigJSON)
	if oldDestination == "" || oldDestination == newDestination {
		return nil
	}
	key := configSecretKeys[channelType]
	if key == "" {
		return nil
	}
	newRaw, err := parseConfigObject(channelType, newConfigJSON)
	if err != nil {
		return err
	}
	oldRaw, err := parseConfigObject(channelType, oldConfigJSON)
	if err != nil {
		// The old config is unreadable (destinationOf would already have
		// failed for the same reason); there is no stored credential to
		// protect, so the change is allowed.
		return nil
	}
	if secretPresentIn(oldRaw, key) && !secretPresentIn(newRaw, key) {
		return invalid("目标地址已变更，必须显式提供新的凭据，不能沿用旧凭据")
	}
	return nil
}

// configSummary renders the masked, secret-free summary returned by every
// read: host/path hints, recipient counts, token suffixes — never a raw URL,
// query string, token or password.
func configSummary(channelType, configJSON string) string {
	const masked = "***"
	switch channelType {
	case TypeWebhook:
		cfg, err := decodeConfig[webhookConfig](configJSON)
		if err != nil {
			return "webhook（配置不可读）"
		}
		summary := "webhook " + maskURL(cfg.URL)
		if cfg.Secret != "" {
			summary += "（已配置签名密钥）"
		}
		return summary
	case TypeFeishu:
		cfg, err := decodeConfig[feishuConfig](configJSON)
		if err != nil {
			return "飞书（配置不可读）"
		}
		summary := "飞书机器人 " + maskURL(cfg.URL)
		if cfg.Secret != "" {
			summary += "（已配置签名密钥）"
		}
		return summary
	case TypeSlack:
		cfg, err := decodeConfig[slackConfig](configJSON)
		if err != nil {
			return "Slack（配置不可读）"
		}
		return "Slack " + maskURL(cfg.URL)
	case TypeDiscord:
		cfg, err := decodeConfig[discordConfig](configJSON)
		if err != nil {
			return "Discord（配置不可读）"
		}
		return "Discord " + maskURL(cfg.URL)
	case TypeTelegram:
		cfg, err := decodeConfig[telegramConfig](configJSON)
		if err != nil {
			return "Telegram（配置不可读）"
		}
		base := cfg.APIBase
		if base == "" {
			base = defaultTelegramAPIBase()
		}
		host := base
		if parsed, err := url.Parse(base); err == nil && parsed.Host != "" {
			host = parsed.Host
		}
		return fmt.Sprintf("Telegram chat %s via %s（bot token %s）", cfg.ChatID, host, maskSecretSuffix(cfg.Token))
	case TypeEmail:
		cfg, err := decodeConfig[emailConfig](configJSON)
		if err != nil {
			return "SMTP（配置不可读）"
		}
		summary := fmt.Sprintf("SMTP %s:%d，发件人 %s，收件人 %d 个", cfg.Host, cfg.Port, cfg.From, len(cfg.To))
		if cfg.Username != "" {
			summary += fmt.Sprintf("（账号 %s，密码 %s）", cfg.Username, masked)
		} else {
			summary += "（无认证）"
		}
		return summary
	default:
		return "未知渠道类型"
	}
}

// maskURL keeps only scheme and host — webhook URLs of Slack, Discord and
// Feishu embed their secret tokens directly inside the path, so no path
// segment ever reaches a summary. A non-empty path (other than "/") is
// indicated by a fixed "/***" placeholder without any of its bytes.
func maskURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return "（无效地址）"
	}
	masked := parsed.Scheme + "://" + parsed.Host
	if path := parsed.EscapedPath(); path != "" && path != "/" {
		masked += "/***"
	}
	return masked
}

// maskSecretSuffix reveals only the trailing four characters of a long
// secret so an operator can tell two tokens apart without seeing one.
func maskSecretSuffix(secret string) string {
	if secret == "" {
		return "未配置"
	}
	if len(secret) <= 8 {
		return "***"
	}
	return "***" + secret[len(secret)-4:]
}

// validateChannelScope normalizes and validates scope mode and workspace IDs:
// ALL_WORKSPACES requires an empty list, SELECTED_WORKSPACES keeps the
// deduplicated numeric IDs sorted by numeric value.
func validateChannelScope(scopeMode string, workspaceIDs []string) (string, []string, error) {
	if scopeMode == "" {
		scopeMode = ScopeAll
	}
	if !scopeModes[scopeMode] {
		return "", nil, invalid("scope_mode 只支持 ALL_WORKSPACES 或 SELECTED_WORKSPACES")
	}
	seen := make(map[string]bool, len(workspaceIDs))
	deduped := make([]string, 0, len(workspaceIDs))
	for _, id := range workspaceIDs {
		id = strings.TrimSpace(id)
		if !store.ValidID(id) {
			return "", nil, invalid("工作空间 ID 无效")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		deduped = append(deduped, id)
	}
	if scopeMode == ScopeAll && len(deduped) > 0 {
		return "", nil, invalid("ALL_WORKSPACES 作用域不能携带工作空间列表")
	}
	if scopeMode == ScopeSelected {
		sort.Slice(deduped, func(i, j int) bool {
			a, _ := strconv.ParseInt(deduped[i], 10, 64)
			b, _ := strconv.ParseInt(deduped[j], 10, 64)
			return a < b
		})
	}
	return scopeMode, deduped, nil
}

// validateChannelEvents rejects empty and unknown event names; the column
// itself stays an open JSONB array for future releases.
func validateChannelEvents(events []string) ([]string, error) {
	if len(events) == 0 {
		return nil, invalid("至少订阅一个事件")
	}
	seen := make(map[string]bool, len(events))
	deduped := make([]string, 0, len(events))
	for _, event := range events {
		event = strings.TrimSpace(event)
		if event == "" {
			return nil, invalid("事件名不能为空")
		}
		if !knownEvents[event] {
			return nil, invalid("未知事件名: " + event)
		}
		if seen[event] {
			continue
		}
		seen[event] = true
		deduped = append(deduped, event)
	}
	sort.Strings(deduped)
	return deduped, nil
}

func channelEventList(events []string) []string {
	if events == nil {
		return []string{}
	}
	return events
}

func channelWorkspaceIDList(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

func channelView(record channelRecord, summary string) ChannelView {
	return ChannelView{
		ID: record.ID, Name: record.Name, ChannelType: record.ChannelType,
		Enabled: record.Enabled, ScopeMode: record.ScopeMode,
		Events: channelEventList(record.Events), WorkspaceIDs: channelWorkspaceIDList(record.WorkspaceIDs),
		ConfigSummary: summary, Revision: record.Revision,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
}

func deliveryView(record deliveryRecord) DeliveryView {
	view := DeliveryView{
		ID: record.ID, ChannelID: record.ChannelID, EventType: record.EventType,
		State: record.State, AttemptCount: record.AttemptCount,
		LastError: record.LastError, SentAt: record.SentAt, CreatedAt: record.CreatedAt,
	}
	if record.WorkspaceID != nil {
		view.WorkspaceID = strconv.FormatInt(*record.WorkspaceID, 10)
	}
	if record.ApplicationID != nil {
		view.ApplicationID = strconv.FormatInt(*record.ApplicationID, 10)
	}
	if record.ClusterID != nil {
		view.ClusterID = strconv.FormatInt(*record.ClusterID, 10)
	}
	return view
}

// preserveSameDestinationSecret merges omitted credentials only for the same destination.
func preserveSameDestinationSecret(channelType, oldJSON, newJSON string) (string, error) {
	oldDestination, newDestination := destinationOf(channelType, oldJSON), destinationOf(channelType, newJSON)
	if oldDestination == "" || oldDestination != newDestination {
		return newJSON, nil
	}
	key := configSecretKeys[channelType]
	if key == "" {
		return newJSON, nil
	}
	current, err := parseConfigObject(channelType, newJSON)
	if err != nil {
		return "", err
	}
	if secretPresentIn(current, key) {
		return newJSON, nil
	}
	previous, err := parseConfigObject(channelType, oldJSON)
	if err != nil {
		return "", err
	}
	if channelType == TypeEmail {
		currentUser, _ := current["username"].(string)
		previousUser, _ := previous["username"].(string)
		if strings.TrimSpace(currentUser) == "" || currentUser != previousUser {
			return newJSON, nil
		}
	}
	if !secretPresentIn(previous, key) {
		return newJSON, nil
	}
	current[key] = previous[key]
	merged, err := json.Marshal(current)
	if err != nil {
		return "", err
	}
	return string(merged), nil
}

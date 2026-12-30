package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/lib/netguard"
)

// deliveryMessage is the public, desensitized render input for every
// channel formatter. Fields must never carry secrets.
type deliveryMessage struct {
	EventType string
	Title     string
	Summary   string
	Fields    map[string]string
}

// discordContentLimit is Discord's hard per-message character cap.
const discordContentLimit = 2000

// renderText renders the message as plain text shared by the text-oriented
// channels.
func (m deliveryMessage) renderText() string {
	var builder strings.Builder
	builder.WriteString(strings.TrimSpace(m.Title))
	if summary := strings.TrimSpace(m.Summary); summary != "" {
		builder.WriteString("\n")
		builder.WriteString(summary)
	}
	for _, key := range sortedFieldKeys(m.Fields) {
		builder.WriteString("\n")
		builder.WriteString(key)
		builder.WriteString(": ")
		builder.WriteString(m.Fields[key])
	}
	return builder.String()
}

func sortedFieldKeys(fields map[string]string) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// sendNow performs one real guarded send for the channel type. Errors are
// returned raw; callers must pass them through sanitizeSendError before they
// reach a view, a log or last_error.
func (s *Service) sendNow(ctx context.Context, channelType, configJSON string, message deliveryMessage) error {
	switch channelType {
	case TypeWebhook:
		cfg, err := decodeConfig[webhookConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendWebhook(ctx, cfg, message)
	case TypeFeishu:
		cfg, err := decodeConfig[feishuConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendFeishu(ctx, cfg, message)
	case TypeSlack:
		cfg, err := decodeConfig[slackConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendSlack(ctx, cfg, message)
	case TypeDiscord:
		cfg, err := decodeConfig[discordConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendDiscord(ctx, cfg, message)
	case TypeTelegram:
		cfg, err := decodeConfig[telegramConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendTelegram(ctx, cfg, message)
	case TypeEmail:
		cfg, err := decodeConfig[emailConfig](configJSON)
		if err != nil {
			return err
		}
		return s.sendEmail(ctx, cfg, message)
	default:
		return invalid("不支持的渠道类型")
	}
}

// guardedPost validates the target URL through the outbound trust boundary
// and posts one JSON body with a 10s client; it returns the response body
// (bounded) or a sanitized error.
func (s *Service) guardedPost(ctx context.Context, targetURL string, payload []byte) ([]byte, error) {
	validated, err := s.policy.ValidateURL(ctx, netguard.PurposeNotification, targetURL)
	if err != nil {
		return nil, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, httpSendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(sendCtx, http.MethodPost, validated.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("请求无法构造")
	}
	request.Header.Set("Content-Type", "application/json")
	client := netguard.NewHTTPClient(s.policy, netguard.PurposeNotification, httpSendTimeout)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8192))
	if err != nil {
		return body, fmt.Errorf("读取响应失败（HTTP %d）", response.StatusCode)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return body, &destinationStatusError{code: response.StatusCode}
	}
	return body, nil
}

// sendWebhook posts the public JSON payload; when a secret is configured the
// body is signed with X-Yumme-Signature-256: sha256=<hex> (HMAC-SHA256 over
// the exact bytes sent).
func (s *Service) sendWebhook(ctx context.Context, cfg webhookConfig, message deliveryMessage) error {
	payload, err := json.Marshal(map[string]any{
		"event":   message.EventType,
		"title":   message.Title,
		"summary": message.Summary,
		"fields":  message.Fields,
	})
	if err != nil {
		return errors.New("负载无法序列化")
	}
	headers := map[string]string{}
	if cfg.Secret != "" {
		mac := hmac.New(sha256.New, []byte(cfg.Secret))
		mac.Write(payload)
		headers["X-Yumme-Signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	return s.postJSONWithHeaders(ctx, cfg.URL, payload, headers)
}

// postJSONWithHeaders posts a JSON payload with extra headers, treating any
// non-2xx as a sanitized failure.
func (s *Service) postJSONWithHeaders(ctx context.Context, targetURL string, payload []byte, headers map[string]string) error {
	validated, err := s.policy.ValidateURL(ctx, netguard.PurposeNotification, targetURL)
	if err != nil {
		return err
	}
	sendCtx, cancel := context.WithTimeout(ctx, httpSendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(sendCtx, http.MethodPost, validated.String(), bytes.NewReader(payload))
	if err != nil {
		return errors.New("请求无法构造")
	}
	request.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	client := netguard.NewHTTPClient(s.policy, netguard.PurposeNotification, httpSendTimeout)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 8192))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &destinationStatusError{code: response.StatusCode}
	}
	return nil
}

// feishuSignature implements the Feishu custom-bot signing spec: the HMAC
// key is "<timestamp>\n<secret>" and the signed message is empty; the base64
// digest travels alongside the timestamp.
func feishuSignature(timestamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// sendFeishu posts a text message card; with a secret configured the Feishu
// timestamp/sign fields are added per the custom-bot HMAC-SHA256 spec.
func (s *Service) sendFeishu(ctx context.Context, cfg feishuConfig, message deliveryMessage) error {
	body := map[string]any{
		"msg_type": "text",
		"content":  map[string]string{"text": message.renderText()},
	}
	if cfg.Secret != "" {
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		body["timestamp"] = timestamp
		body["sign"] = feishuSignature(timestamp, cfg.Secret)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return errors.New("负载无法序列化")
	}
	// Feishu answers 200 with an errcode envelope; a non-zero code is a
	// delivery failure even though the HTTP status is fine.
	responseBody, err := s.guardedPost(ctx, cfg.URL, payload)
	if err != nil {
		return err
	}
	var envelope struct {
		Code    int    `json:"code"`
		ErrCode any    `json:"errcode"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(responseBody, &envelope); err == nil {
		if envelope.Code != 0 || !isZeroNumber(envelope.ErrCode) {
			return fmt.Errorf("飞书返回错误码（msg 长度 %d）", len(envelope.Msg))
		}
	}
	return nil
}

// isZeroNumber reports whether a decoded errcode JSON value is zero or
// absent.
func isZeroNumber(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case json.Number:
		return typed.String() == "0"
	case float64:
		return typed == 0
	default:
		return false
	}
}

// sendSlack posts the {"text": ...} incoming-webhook payload.
func (s *Service) sendSlack(ctx context.Context, cfg slackConfig, message deliveryMessage) error {
	payload, err := json.Marshal(map[string]any{"text": message.renderText()})
	if err != nil {
		return errors.New("负载无法序列化")
	}
	return s.postJSONWithHeaders(ctx, cfg.URL, payload, nil)
}

// sendDiscord posts the {"content": ...} webhook payload, truncating to the
// 2000-character message limit by rune count so multibyte text never splits
// mid-rune.
func (s *Service) sendDiscord(ctx context.Context, cfg discordConfig, message deliveryMessage) error {
	text := message.renderText()
	if utf8.RuneCountInString(text) > discordContentLimit {
		text = truncateRunes(text, discordContentLimit)
	}
	payload, err := json.Marshal(map[string]any{"content": text})
	if err != nil {
		return errors.New("负载无法序列化")
	}
	return s.postJSONWithHeaders(ctx, cfg.URL, payload, nil)
}

// sendTelegram posts chat_id/text to <api_base>/bot<token>/sendMessage. The
// token never appears in any error: failures carry only the HTTP status.
func (s *Service) sendTelegram(ctx context.Context, cfg telegramConfig, message deliveryMessage) error {
	base := cfg.APIBase
	if base == "" {
		base = defaultTelegramAPIBase()
	}
	targetURL := strings.TrimRight(base, "/") + "/bot" + cfg.Token + "/sendMessage"
	payload, err := json.Marshal(map[string]any{"chat_id": cfg.ChatID, "text": message.renderText()})
	if err != nil {
		return errors.New("负载无法序列化")
	}
	if _, err := s.guardedPost(ctx, targetURL, payload); err != nil {
		return err
	}
	return nil
}

// sanitizeHeader stops CR/LF header injection in email addresses and
// subjects before any bytes reach the SMTP session.
func sanitizeHeader(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", invalid("邮件头不能为空")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return "", invalid("邮件头不能包含换行")
	}
	return trimmed, nil
}

// sendEmail delivers one message over mandatory TLS through
// netguard.DialSMTP: either implicit TLS (the connection is wrapped in TLS
// before any SMTP byte is written) or a STARTTLS upgrade negotiated with the
// server — plaintext SMTP is never allowed. Optional AUTH PLAIN runs when
// username/password are configured. smtpTrust (tests only) adds in-memory
// root CAs; production keeps system roots.
func (s *Service) sendEmail(ctx context.Context, cfg emailConfig, message deliveryMessage) error {
	from, err := sanitizeHeader(cfg.From)
	if err != nil {
		return err
	}
	recipients := make([]string, 0, len(cfg.To))
	for _, to := range cfg.To {
		address, err := sanitizeHeader(to)
		if err != nil {
			return err
		}
		recipients = append(recipients, address)
	}
	if len(recipients) == 0 {
		return invalid("SMTP 配置至少需要一个收件人")
	}
	subject, err := sanitizeHeader("[Yumme] " + message.EventType + ": " + message.Title)
	if err != nil {
		return err
	}
	body := message.renderText()

	// Bound the whole SMTP exchange (dial, handshake, DATA) so a hanging
	// server cannot stall this goroutine indefinitely.
	sendCtx, cancel := context.WithTimeout(ctx, httpSendTimeout)
	defer cancel()

	// Always take the validated plain conn from the guard and drive the TLS
	// wrap here: the implicit-TLS path inside DialSMTP completes its
	// handshake before the caller can attach custom root CAs (needed by
	// tests for self-signed fake servers). The config pins MinVersion and
	// ServerName to the configured host; RootCAs stays nil → system roots.
	conn, tlsConfig, err := netguard.DialSMTP(sendCtx, s.policy, cfg.Host, cfg.Port, true)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// Bound every subsequent read/write (greeting, TLS handshake, SMTP
	// exchange) so a hanging server cannot stall this goroutine forever.
	if deadline, ok := sendCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	tlsConfig.RootCAs = s.smtpTrust

	var client *smtp.Client
	if cfg.StartTLS {
		client, err = smtp.NewClient(conn, cfg.Host)
		if err != nil {
			return errors.New("SMTP 会话建立失败")
		}
	} else {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(sendCtx); err != nil {
			return fmt.Errorf("SMTP TLS 握手失败：%w", err)
		}
		// HandshakeContext may drop the deadline it installed; re-arm it so
		// the rest of the session stays bounded too.
		if deadline, ok := sendCtx.Deadline(); ok {
			_ = tlsConn.SetDeadline(deadline)
		}
		client, err = smtp.NewClient(tlsConn, cfg.Host)
		if err != nil {
			return errors.New("SMTP 会话建立失败")
		}
	}
	defer func() { _ = client.Close() }()
	if cfg.StartTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("SMTP 服务器不支持 STARTTLS")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return errors.New("SMTP STARTTLS 握手失败")
		}
	}
	if cfg.Username != "" {
		if err := smtpAuthPlain(client, cfg.Username, cfg.Password); err != nil {
			return errors.New("SMTP 认证失败")
		}
	}
	if err := client.Mail(from); err != nil {
		return errors.New("SMTP 发件人被拒绝")
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return errors.New("SMTP 收件人被拒绝")
		}
	}
	writer, err := client.Data()
	if err != nil {
		return errors.New("SMTP DATA 阶段失败")
	}
	var rendered bytes.Buffer
	rendered.WriteString("From: " + from + "\r\n")
	rendered.WriteString("To: " + strings.Join(recipients, ", ") + "\r\n")
	rendered.WriteString("Subject: " + mimeHeaderEncode(subject) + "\r\n")
	rendered.WriteString("MIME-Version: 1.0\r\n")
	rendered.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	rendered.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	rendered.WriteString("\r\n")
	rendered.WriteString(strings.ReplaceAll(body, "\r\n", "\n"))
	rendered.WriteString("\r\n")
	if _, err := writer.Write(rendered.Bytes()); err != nil {
		return errors.New("SMTP 写入失败")
	}
	if err := writer.Close(); err != nil {
		return errors.New("SMTP 写入失败")
	}
	return client.Quit()
}

// mimeHeaderEncode encodes a subject line per RFC 2047 when it carries
// non-ASCII text.
func mimeHeaderEncode(value string) string {
	if isASCII(value) {
		return value
	}
	return "=?utf-8?b?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

// smtpAuthPlain performs the AUTH PLAIN exchange over the already-encrypted
// session. net/smtp's Client.Auth refuses PlainAuth on connections where it
// cannot itself observe the TLS wrap (implicit TLS wraps outside StartTLS),
// although this session is always TLS-protected before AUTH runs; the
// exchange therefore goes through the text protocol writer directly.
func smtpAuthPlain(client *smtp.Client, username, password string) error {
	token := base64.StdEncoding.EncodeToString([]byte("\x00" + username + "\x00" + password))
	id, err := client.Text.Cmd("AUTH PLAIN %s", token)
	if err != nil {
		return err
	}
	client.Text.StartResponse(id)
	defer client.Text.EndResponse(id)
	_, _, err = client.Text.ReadResponse(235)
	return err
}

func isASCII(value string) bool {
	for _, r := range value {
		if r > 127 {
			return false
		}
	}
	return true
}

// testMessage is the fixed public message used by TestChannel.
func testMessage() deliveryMessage {
	return deliveryMessage{
		EventType: "TEST",
		Title:     "Yumme 通知渠道测试",
		Summary:   "这是一条来自 Yumme 控制面的测试消息；收到即表示渠道配置可用。",
	}
}

// destinationStatusError carries a sanitized non-2xx response status so the
// code survives sanitization without echoing any response body.
type destinationStatusError struct{ code int }

func (e *destinationStatusError) Error() string {
	return "目标返回 HTTP " + strconv.Itoa(e.code)
}

// sanitizeSendError strips anything that could echo the raw URL, its query
// string, tokens or credentials out of a send failure before it reaches a
// view, a log or last_error.
func sanitizeSendError(err error) string {
	if err == nil {
		return ""
	}
	var status *destinationStatusError
	if errors.As(err, &status) {
		return status.Error()
	}
	message := err.Error()
	// netguard errors are designed secret-free (reason + host only).
	if strings.HasPrefix(message, "netguard:") {
		return message
	}
	// The invalid() family only carries the fixed validation texts above.
	if strings.HasPrefix(message, "输入无效") {
		return message
	}
	return "发送失败（网络错误或目标拒绝）"
}

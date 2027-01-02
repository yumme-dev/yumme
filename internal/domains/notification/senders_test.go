package notification

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// capturedRequest records what a receiver observed from one send.
type capturedRequest struct {
	Path   string
	Header http.Header
	Body   string
	count  int
	mu     sync.Mutex
}

func (c *capturedRequest) record(r *http.Request, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Path = r.URL.Path
	c.Header = r.Header.Clone()
	c.Body = body
	c.count++
}

func (c *capturedRequest) hits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

func (c *capturedRequest) snapshot() (string, http.Header, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Path, c.Header, c.Body
}

// startCaptureServer runs an httptest server returning status with the
// captured request.
func startCaptureServer(t *testing.T, status int) (*httptest.Server, *capturedRequest) {
	t.Helper()
	captured := &capturedRequest{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.record(r, string(body))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func ioReadAll(t *testing.T, r io.Reader) string {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// testMessageFor builds a representative public message.
func testMessageFor(eventType string) deliveryMessage {
	return deliveryMessage{
		EventType: eventType,
		Title:     "应用 web 部署成功",
		Summary:   "生产环境 default 槽位已切换到新版本",
		Fields:    map[string]string{"app": "web", "env": "prod"},
	}
}

// TestWebhookFormatterAndSignature asserts the JSON payload and the
// X-Yumme-Signature-256 HMAC header when a secret is configured.
func TestWebhookFormatterAndSignature(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	message := testMessageFor(EventDeploySucceeded)

	signed, captured := startCaptureServer(t, http.StatusOK)
	config := webhookChannelConfig(t, signed.URL, "whsec-42")
	if err := env.service.sendNow(ctx, TypeWebhook, config, message); err != nil {
		t.Fatalf("sendWebhook: %v", err)
	}
	path, header, body := captured.snapshot()
	if path != "/" || captured.hits() != 1 {
		t.Fatalf("webhook hit = %s count %d", path, captured.hits())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("webhook payload not JSON: %s", body)
	}
	if payload["event"] != EventDeploySucceeded || payload["title"] != message.Title {
		t.Fatalf("webhook payload = %s", body)
	}
	signature := header.Get("X-Yumme-Signature-256")
	mac := hmac.New(sha256.New, []byte("whsec-42"))
	mac.Write([]byte(body))
	if signature != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("webhook signature = %s", signature)
	}

	// Without a secret the header must be absent.
	unsigned, capturedUnsigned := startCaptureServer(t, http.StatusOK)
	if err := env.service.sendNow(ctx, TypeWebhook, webhookChannelConfig(t, unsigned.URL, ""), message); err != nil {
		t.Fatalf("sendWebhook unsigned: %v", err)
	}
	_, headerUnsigned, _ := capturedUnsigned.snapshot()
	if headerUnsigned.Get("X-Yumme-Signature-256") != "" {
		t.Fatalf("unsigned webhook carried a signature header")
	}
}

// TestWebhookRejectsNon2xx asserts sanitized failure for HTTP errors.
func TestWebhookRejectsNon2xx(t *testing.T) {
	env := setup(t)
	failing, _ := startCaptureServer(t, http.StatusInternalServerError)
	err := env.service.sendNow(context.Background(), TypeWebhook, webhookChannelConfig(t, failing.URL, ""), testMessageFor(EventDeployFailed))
	if err == nil {
		t.Fatal("HTTP 500 must fail the send")
	}
	sanitized := sanitizeSendError(err)
	if !strings.Contains(sanitized, "500") {
		t.Fatalf("sanitized error lost the status: %s", sanitized)
	}
	if strings.Contains(sanitized, failing.URL) || strings.Contains(sanitized, "http") {
		t.Fatalf("sanitized error echoes the URL: %s", sanitized)
	}
}

// TestFeishuFormatterAndSignature asserts the text card plus timestamp/sign
// per the custom-bot HMAC spec when a secret is configured.
func TestFeishuFormatterAndSignature(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	message := testMessageFor(EventBackupFailed)

	signed, captured := startCaptureServer(t, http.StatusOK)
	config, err := json.Marshal(map[string]any{"url": signed.URL, "secret": "feishu-secret"})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().Unix()
	if err := env.service.sendNow(ctx, TypeFeishu, string(config), message); err != nil {
		t.Fatalf("sendFeishu: %v", err)
	}
	after := time.Now().Unix()
	_, _, body := captured.snapshot()
	var payload struct {
		MsgType string `json:"msg_type"`
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
		Timestamp string `json:"timestamp"`
		Sign      string `json:"sign"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("feishu payload not JSON: %s", body)
	}
	if payload.MsgType != "text" || !strings.Contains(payload.Content.Text, message.Title) || !strings.Contains(payload.Content.Text, "app: web") {
		t.Fatalf("feishu text card = %s", body)
	}
	stamp, err := strconv.ParseInt(payload.Timestamp, 10, 64)
	if err != nil || stamp < before || stamp > after {
		t.Fatalf("feishu timestamp = %s (%d..%d)", payload.Timestamp, before, after)
	}
	mac := hmac.New(sha256.New, []byte(payload.Timestamp+"\nfeishu-secret"))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if payload.Sign != want {
		t.Fatalf("feishu sign = %s, want %s", payload.Sign, want)
	}

	// Without a secret, no timestamp/sign fields travel.
	unsigned, capturedUnsigned := startCaptureServer(t, http.StatusOK)
	unsignedConfig, _ := json.Marshal(map[string]any{"url": unsigned.URL})
	if err := env.service.sendNow(ctx, TypeFeishu, string(unsignedConfig), message); err != nil {
		t.Fatalf("sendFeishu unsigned: %v", err)
	}
	_, _, unsignedBody := capturedUnsigned.snapshot()
	if strings.Contains(unsignedBody, "sign") || strings.Contains(unsignedBody, "timestamp") {
		t.Fatalf("unsigned feishu payload carried signature fields: %s", unsignedBody)
	}
}

// TestSlackAndDiscordFormatters asserts the text/content payload shapes.
func TestSlackAndDiscordFormatters(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	message := testMessageFor(EventBuildFailed)

	slackServer, slackCaptured := startCaptureServer(t, http.StatusOK)
	slackConfig, _ := json.Marshal(map[string]any{"url": slackServer.URL})
	if err := env.service.sendNow(ctx, TypeSlack, string(slackConfig), message); err != nil {
		t.Fatalf("sendSlack: %v", err)
	}
	_, _, slackBody := slackCaptured.snapshot()
	var slackPayload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(slackBody), &slackPayload); err != nil || !strings.Contains(slackPayload.Text, message.Title) {
		t.Fatalf("slack payload = %s (%v)", slackBody, err)
	}

	discordServer, discordCaptured := startCaptureServer(t, http.StatusOK)
	discordConfig, _ := json.Marshal(map[string]any{"url": discordServer.URL})
	if err := env.service.sendNow(ctx, TypeDiscord, string(discordConfig), message); err != nil {
		t.Fatalf("sendDiscord: %v", err)
	}
	_, _, discordBody := discordCaptured.snapshot()
	var discordPayload struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(discordBody), &discordPayload); err != nil || !strings.Contains(discordPayload.Content, message.Summary) {
		t.Fatalf("discord payload = %s (%v)", discordBody, err)
	}

	// Oversized multibyte content must truncate by rune count (Discord's
	// 2000-character cap), never by byte slicing, and stay valid UTF-8.
	bigMessage := deliveryMessage{EventType: EventBuildFailed, Title: strings.Repeat("字", 2400)}
	if err := env.service.sendNow(ctx, TypeDiscord, string(discordConfig), bigMessage); err != nil {
		t.Fatalf("sendDiscord oversized: %v", err)
	}
	_, _, bigBody := discordCaptured.snapshot()
	var bigPayload struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(bigBody), &bigPayload); err != nil {
		t.Fatalf("oversized discord payload = %s (%v)", bigBody, err)
	}
	if runes := utf8.RuneCountInString(bigPayload.Content); runes > discordContentLimit {
		t.Fatalf("discord content = %d runes, want <= %d", runes, discordContentLimit)
	}
	if !utf8.ValidString(bigPayload.Content) {
		t.Fatal("discord content is not valid UTF-8 (byte-slicing truncation)")
	}
}

// TestTelegramFormatterAndRedaction asserts the sendMessage call shape and
// that the bot token never leaks into summaries or sanitized errors.
func TestTelegramFormatterAndRedaction(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	message := testMessageFor(EventDeploySucceeded)
	token := "123456789:AAEq9EXAMPLE-token-value"

	server, captured := startCaptureServer(t, http.StatusOK)
	config, err := json.Marshal(map[string]any{"api_base": server.URL, "chat_id": "42001", "token": token})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.service.sendNow(ctx, TypeTelegram, string(config), message); err != nil {
		t.Fatalf("sendTelegram: %v", err)
	}
	path, _, body := captured.snapshot()
	if path != "/bot"+token+"/sendMessage" {
		t.Fatalf("telegram path = %s", path)
	}
	var payload struct {
		ChatID string `json:"chat_id"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil || payload.ChatID != "42001" || !strings.Contains(payload.Text, message.Title) {
		t.Fatalf("telegram payload = %s (%v)", body, err)
	}

	// Failure sanitization: the token must never appear in the error.
	failing, _ := startCaptureServer(t, http.StatusForbidden)
	failingConfig, _ := json.Marshal(map[string]any{"api_base": failing.URL, "chat_id": "42001", "token": token})
	sendErr := env.service.sendNow(ctx, TypeTelegram, string(failingConfig), message)
	if sendErr == nil {
		t.Fatal("HTTP 403 must fail the send")
	}
	sanitized := sanitizeSendError(sendErr)
	if strings.Contains(sanitized, token) || strings.Contains(sanitized, "bot") || strings.Contains(sanitized, failing.URL) {
		t.Fatalf("telegram error leaks the token or URL: %s", sanitized)
	}
	if !strings.Contains(sanitized, "403") {
		t.Fatalf("telegram sanitized error lost the status: %s", sanitized)
	}

	// The masked summary shows only the token suffix.
	summaryConfig, _ := json.Marshal(map[string]any{"chat_id": "42001", "token": token})
	summary := configSummary(TypeTelegram, string(summaryConfig))
	if strings.Contains(summary, token) || !strings.Contains(summary, "***alue") {
		t.Fatalf("telegram summary = %s", summary)
	}
	// Default API base applies when unset.
	defaultSummary := configSummary(TypeTelegram, `{"chat_id":"42001","token":"123456789:AAEq9EXAMPLE-token-value"}`)
	if !strings.Contains(defaultSummary, "api.telegram.org") {
		t.Fatalf("telegram default base missing: %s", defaultSummary)
	}
}

// TestDefaultPolicyBlocksLoopback asserts the fail-closed default: the nil
// policy (public HTTPS only) must reject loopback/private targets for every
// HTTP channel and SMTP, with sanitized errors.
func TestDefaultPolicyBlocksLoopback(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	message := testMessageFor(EventDeployFailed)

	for _, channelType := range []string{TypeWebhook, TypeFeishu, TypeSlack, TypeDiscord} {
		config, _ := json.Marshal(map[string]any{"url": "https://127.0.0.1:1/hook"})
		if err := env.blocked.sendNow(ctx, channelType, string(config), message); err == nil {
			t.Fatalf("%s to loopback must be blocked by the default policy", channelType)
		} else if !strings.HasPrefix(sanitizeSendError(err), "netguard:") {
			t.Fatalf("%s sanitized block error = %s", channelType, sanitizeSendError(err))
		}
	}
	// Plain HTTP is not allowed by the default policy either.
	config, _ := json.Marshal(map[string]any{"url": "http://hooks.example.com/hook"})
	if err := env.blocked.sendNow(ctx, TypeWebhook, string(config), message); err == nil {
		t.Fatal("plain http must be blocked by the default policy")
	}
	// Telegram to loopback must be blocked too (default API base is public
	// HTTPS, but the literal loopback base must fail closed).
	telegramConfig, _ := json.Marshal(map[string]any{"api_base": "http://127.0.0.1:1", "chat_id": "1", "token": "t"})
	if err := env.blocked.sendNow(ctx, TypeTelegram, string(telegramConfig), message); err == nil {
		t.Fatal("telegram to loopback must be blocked by the default policy")
	}
	// SMTP to loopback must be blocked.
	emailConfig, _ := json.Marshal(map[string]any{"host": "127.0.0.1", "port": 1, "from": "a@b.example", "to": []string{"c@d.example"}})
	if err := env.blocked.sendNow(ctx, TypeEmail, string(emailConfig), message); err == nil {
		t.Fatal("SMTP to loopback must be blocked by the default policy")
	}
}

// TestHostnameAllowlistedPrivateTarget asserts the resolver+allowlist path:
// a private loopback target reached through an allowlisted hostname works.
func TestHostnameAllowlistedPrivateTarget(t *testing.T) {
	env := setup(t)
	server, captured := startCaptureServer(t, http.StatusOK)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	// The resolver maps webhook.internal.test to 127.0.0.1; the allowlist
	// entry ".internal.test" permits the private address.
	config := fmt.Sprintf(`{"url":"http://webhook.internal.test:%s/hook"}`, port)
	if err := env.service.sendNow(context.Background(), TypeWebhook, config, testMessageFor(EventDeploySucceeded)); err != nil {
		t.Fatalf("hostname-allowlisted send: %v", err)
	}
	if captured.hits() != 1 {
		t.Fatal("receiver never saw the request")
	}
}

// --- Fake SMTP server -------------------------------------------------------

// fakeSMTPServer implements enough of RFC 5321 for the notification email
// sender: greeting, EHLO, optional STARTTLS, AUTH PLAIN, MAIL/RCPT/DATA/QUIT.
type fakeSMTPServer struct {
	listener net.Listener
	cert     tls.Certificate
	roots    *x509.CertPool

	mu          sync.Mutex
	from        string
	recipients  []string
	data        string
	authUser    string
	authPass    string
	sawStartTLS bool
	conns       int
}

func (s *fakeSMTPServer) stats() (string, []string, string, string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from, s.recipients, s.data, s.authUser, s.authPass, s.sawStartTLS
}

// smtpSelfSigned generates a self-signed certificate for host plus the trust
// pool that verifies it.
func smtpSelfSigned(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	roots := x509.NewCertPool()
	roots.AddCert(leafOf(t, der))
	return cert, roots
}

func leafOf(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// startFakeSMTP serves SMTP over the listener in the given mode. With
// startTLS the server offers STARTTLS on the plain connection; otherwise the
// connection is wrapped in implicit TLS immediately.
func startFakeSMTP(t *testing.T, host string, startTLS bool) *fakeSMTPServer {
	t.Helper()
	cert, roots := smtpSelfSigned(t, host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeSMTPServer{listener: listener, cert: cert, roots: roots}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.handle(conn, startTLS)
		}
	}()
	return server
}

func (s *fakeSMTPServer) port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *fakeSMTPServer) handle(raw net.Conn, startTLS bool) {
	defer func() { _ = raw.Close() }()
	s.mu.Lock()
	s.conns++
	s.mu.Unlock()
	var conn net.Conn = raw
	if !startTLS {
		tlsConn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.cert}})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		conn = tlsConn
	}
	reader := bufio.NewReader(conn)
	writeLine := func(text string) bool {
		_, err := conn.Write([]byte(text + "\r\n"))
		return err == nil
	}
	if !writeLine("220 smtp.internal.test ESMTP ready") {
		return
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(command)
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			if startTLS && !s.sawStartTLSLocked() {
				if !writeLine("250-smtp.internal.test") || !writeLine("250-AUTH PLAIN") || !writeLine("250-STARTTLS") || !writeLine("250 SMTPUTF8") {
					return
				}
			} else {
				if !writeLine("250-smtp.internal.test") || !writeLine("250-AUTH PLAIN") || !writeLine("250 SMTPUTF8") {
					return
				}
			}
		case strings.HasPrefix(upper, "STARTTLS"):
			if !writeLine("220 Ready to start TLS") {
				return
			}
			tlsConn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.cert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			s.mu.Lock()
			s.sawStartTLS = true
			s.mu.Unlock()
			reader = bufio.NewReader(tlsConn)
			conn = tlsConn
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.Fields(command)
			if len(parts) < 3 {
				if !writeLine("334 ") {
					return
				}
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(parts[2])
			if err != nil {
				_ = writeLine("535 Bad credentials")
				return
			}
			fields := strings.SplitN(string(decoded), "\x00", 3)
			s.mu.Lock()
			s.authUser, s.authPass = fields[1], fields[2]
			s.mu.Unlock()
			if !writeLine("235 Authentication successful") {
				return
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.from = smtpAddressOf(command[len("MAIL FROM:"):])
			s.mu.Unlock()
			if !writeLine("250 OK") {
				return
			}
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.mu.Lock()
			s.recipients = append(s.recipients, smtpAddressOf(command[len("RCPT TO:"):]))
			s.mu.Unlock()
			if !writeLine("250 OK") {
				return
			}
		case strings.HasPrefix(upper, "DATA"):
			if !writeLine("354 End data with <CR><LF>.<CR><LF>") {
				return
			}
			var body strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				trimmed := strings.TrimRight(dataLine, "\r\n")
				if trimmed == "." {
					break
				}
				body.WriteString(trimmed)
				body.WriteString("\n")
			}
			s.mu.Lock()
			s.data = body.String()
			s.mu.Unlock()
			if !writeLine("250 OK queued") {
				return
			}
		case strings.HasPrefix(upper, "QUIT"):
			_ = writeLine("221 Bye")
			return
		case strings.HasPrefix(upper, "RSET"), strings.HasPrefix(upper, "NOOP"):
			if !writeLine("250 OK") {
				return
			}
		default:
			if !writeLine("500 Unrecognized command") {
				return
			}
		}
	}
}

func (s *fakeSMTPServer) sawStartTLSLocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawStartTLS
}

// smtpAddressOf extracts the address from an ESMTP command argument like
// "<a@b.example> BODY=8BITMIME SMTPUTF8" (net/smtp appends parameters when
// the server advertises SMTPUTF8).
func smtpAddressOf(argument string) string {
	fields := strings.Fields(argument)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], "<>")
}

func emailTestConfig(host string, port int, startTLS bool, username, password string) string {
	raw, _ := json.Marshal(map[string]any{
		"host": host, "port": port, "start_tls": startTLS,
		"username": username, "password": password,
		"from": "noreply@yumme.example", "to": []string{"ops@yumme.example", "oncall@yumme.example"},
	})
	return string(raw)
}

// TestEmailSenderImplicitTLSAndSTARTTLS covers both mandatory-TLS modes with
// real handshakes, AUTH PLAIN and the rendered message.
func TestEmailSenderImplicitTLSAndSTARTTLS(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	env.service.smtpTrust = nil // set per server below
	message := testMessageFor(EventBackupSucceeded)

	for _, mode := range []struct {
		name     string
		startTLS bool
	}{
		{name: "implicit-tls", startTLS: false},
		{name: "starttls", startTLS: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			server := startFakeSMTP(t, "smtp.internal.test", mode.startTLS)
			_, _, _, _, _, wasStartTLS := server.stats()
			_ = wasStartTLS
			env.service.smtpTrust = server.roots
			config := emailTestConfig("smtp.internal.test", server.port(), mode.startTLS, "robot", "smtp-pass")
			if err := env.service.sendNow(ctx, TypeEmail, config, message); err != nil {
				t.Fatalf("sendEmail(%s): %v", mode.name, err)
			}
			from, recipients, data, authUser, authPass, sawStartTLS := server.stats()
			if from != "noreply@yumme.example" {
				t.Fatalf("envelope from = %s", from)
			}
			if len(recipients) != 2 || recipients[0] != "ops@yumme.example" || recipients[1] != "oncall@yumme.example" {
				t.Fatalf("envelope recipients = %v", recipients)
			}
			if authUser != "robot" || authPass != "smtp-pass" {
				t.Fatalf("AUTH PLAIN credentials = %s/%s", authUser, authPass)
			}
			if mode.startTLS != sawStartTLS {
				t.Fatalf("sawStartTLS = %v, want %v", sawStartTLS, mode.startTLS)
			}
			if !strings.Contains(data, "Subject: ") || !strings.Contains(data, message.Title) || !strings.Contains(data, "To: ops@yumme.example") {
				t.Fatalf("message data = %q", data)
			}
		})
	}
	// Reset the trust pool so later tests stay on system roots.
	env.service.smtpTrust = nil
}

// TestEmailHeaderInjectionRejected asserts CR/LF never reaches the SMTP
// session through addresses or subjects.
func TestEmailHeaderInjectionRejected(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server := startFakeSMTP(t, "smtp.internal.test", false)
	env.service.smtpTrust = server.roots

	// Recipient with an injected Bcc header.
	injected, _ := json.Marshal(map[string]any{
		"host": "smtp.internal.test", "port": server.port(), "start_tls": false,
		"from": "noreply@yumme.example",
		"to":   []string{"ops@yumme.example\r\nBcc: victim@evil.example"},
	})
	if err := env.service.sendNow(ctx, TypeEmail, string(injected), testMessageFor(EventDeployFailed)); err == nil {
		t.Fatal("header injection in recipient must be rejected")
	}
	// From with CRLF.
	injectedFrom, _ := json.Marshal(map[string]any{
		"host": "smtp.internal.test", "port": server.port(), "start_tls": false,
		"from": "noreply@yumme.example\r\nX-Evil: 1", "to": []string{"ops@yumme.example"},
	})
	if err := env.service.sendNow(ctx, TypeEmail, string(injectedFrom), testMessageFor(EventDeployFailed)); err == nil {
		t.Fatal("header injection in sender must be rejected")
	}
	// Structural validation rejects CRLF addresses before any send.
	if _, _, err := validateConfig(TypeEmail, string(injected), nil); err == nil {
		t.Fatal("validateConfig must reject CRLF recipients")
	}
	// The server must have seen no data at all.
	if _, _, data, _, _, _ := server.stats(); data != "" {
		t.Fatalf("SMTP server received data despite injection: %q", data)
	}
	// Empty recipient list and missing password pairing are rejected.
	if _, _, err := validateConfig(TypeEmail, `{"host":"h","port":25,"from":"a@b.c","to":[]}`, nil); err == nil {
		t.Fatal("empty recipient list must be rejected")
	}
	if _, _, err := validateConfig(TypeEmail, `{"host":"h","port":25,"from":"a@b.c","to":["d@e.f"],"username":"u"}`, nil); err == nil {
		t.Fatal("username without password must be rejected")
	}
	env.service.smtpTrust = nil
}

// TestEmailCredentialChangeRule asserts the SMTP destination rule: a
// credentialed channel cannot change host without fresh credentials, a
// same-host replacement may drop credentials, and an unauthenticated relay
// changes host freely.
func TestEmailCredentialChangeRule(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "邮件告警", ChannelType: TypeEmail, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventBackupFailed},
		ConfigJSON: emailTestConfig("smtp-one.internal.test", 465, false, "robot", "pass-one"),
	})

	// Changed host without credentials: rejected — the stored password must
	// not be silently reused (or dropped) against a new server.
	revision := created.Revision
	changedHostNoCreds, _ := json.Marshal(map[string]any{
		"host": "smtp-two.internal.test", "port": 465, "start_tls": false,
		"from": "noreply@yumme.example", "to": []string{"ops@yumme.example"},
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "邮件告警", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventBackupFailed}, ConfigJSON: string(changedHostNoCreds),
		ExpectedRevision: revision,
	}); err == nil {
		t.Fatal("changed SMTP host without fresh credentials must be rejected")
	}

	// Changed host with fresh credentials: accepted.
	changedWithCreds, _ := json.Marshal(map[string]any{
		"host": "smtp-two.internal.test", "port": 465, "start_tls": true,
		"username": "robot2", "password": "pass-two",
		"from": "noreply@yumme.example", "to": []string{"ops@yumme.example"},
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "邮件告警", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventBackupFailed}, ConfigJSON: string(changedWithCreds),
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("changed SMTP host with fresh credentials must pass: %v", err)
	}
	stored := decryptedChannelConfig[emailConfig](t, env, created.ID)
	if stored.Host != "smtp-two.internal.test" || stored.Password != "pass-two" || !stored.StartTLS {
		t.Fatalf("stored email config = %+v", stored)
	}
	// The masked summary carries account hints without the password.
	view, err := env.service.GetChannel(ctx, env.root, fmt.Sprintf("%d", created.ID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(view.ConfigSummary, "pass-two") || !strings.Contains(view.ConfigSummary, "robot2") {
		t.Fatalf("email summary = %s", view.ConfigSummary)
	}

	// Same host, credential-free full replacement: the destination did not
	// change, so dropping the credentials is allowed.
	revision++
	sameHostNoCreds, _ := json.Marshal(map[string]any{
		"host": "smtp-two.internal.test", "port": 465, "start_tls": false,
		"from": "noreply@yumme.example", "to": []string{"ops@yumme.example"},
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), UpdateChannelInput{
		Name: "邮件告警", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventBackupFailed}, ConfigJSON: string(sameHostNoCreds),
		ExpectedRevision: revision,
	}); err != nil {
		t.Fatalf("same-host credential-free replacement must pass: %v", err)
	}
	if fresh := decryptedChannelConfig[emailConfig](t, env, created.ID); fresh.Host != "smtp-two.internal.test" || fresh.Password != "" || fresh.Username != "" {
		t.Fatalf("credential-free stored config = %+v", fresh)
	}

	// An unauthenticated relay changes host freely: nothing to protect.
	relay := mustChannelCreate(t, env, CreateChannelInput{
		Name: "无认证中继", ChannelType: TypeEmail, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventBackupFailed},
		ConfigJSON: emailTestConfig("smtp-relay-a.internal.test", 25, true, "", ""),
	})
	relayChanged, _ := json.Marshal(map[string]any{
		"host": "smtp-relay-b.internal.test", "port": 25, "start_tls": true,
		"from": "noreply@yumme.example", "to": []string{"ops@yumme.example"},
	})
	if _, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprintf("%d", relay.ID), UpdateChannelInput{
		Name: "无认证中继", Enabled: true, ScopeMode: ScopeAll,
		Events: []string{EventBackupFailed}, ConfigJSON: string(relayChanged),
		ExpectedRevision: relay.Revision,
	}); err != nil {
		t.Fatalf("secretless relay host change must pass: %v", err)
	}
	if freshRelay := decryptedChannelConfig[emailConfig](t, env, relay.ID); freshRelay.Host != "smtp-relay-b.internal.test" || freshRelay.Password != "" {
		t.Fatalf("relay stored config = %+v", freshRelay)
	}
}

// TestSavedAndDraftTestChannel covers TestChannel for saved channels with
// revision checks and unsaved drafts.
func TestSavedAndDraftTestChannel(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	server, captured := startCaptureServer(t, http.StatusOK)
	created := mustChannelCreate(t, env, CreateChannelInput{
		Name: "保存的渠道", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll,
		Events:     []string{EventDeploySucceeded},
		ConfigJSON: webhookChannelConfig(t, server.URL, ""),
	})

	// Saved channel without revision check.
	result, err := env.service.TestChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), "", "", 0)
	if err != nil || !result.OK {
		t.Fatalf("saved TestChannel: %v %+v", err, result)
	}
	if result.TestedAt.IsZero() || result.Message == "" {
		t.Fatalf("saved TestChannel result = %+v", result)
	}

	// Stale expected_revision conflicts.
	if _, err := env.service.TestChannel(ctx, env.root, fmt.Sprintf("%d", created.ID), "", "", created.Revision+41); err == nil {
		t.Fatal("stale expected_revision must conflict")
	}

	// Draft path with explicit type + config.
	draftServer, draftCaptured := startCaptureServer(t, http.StatusOK)
	draftConfig := webhookChannelConfig(t, draftServer.URL, "draft-secret")
	draft, err := env.service.TestChannel(ctx, env.root, "", TypeWebhook, draftConfig, 0)
	if err != nil || !draft.OK {
		t.Fatalf("draft TestChannel: %v %+v", err, draft)
	}
	if _, _, body := draftCaptured.snapshot(); !strings.Contains(body, "TEST") {
		t.Fatalf("draft payload = %s", body)
	}

	// Draft without config or with an unknown type is rejected.
	if _, err := env.service.TestChannel(ctx, env.root, "", TypeWebhook, "", 0); err == nil {
		t.Fatal("draft without config must be rejected")
	}
	if _, err := env.service.TestChannel(ctx, env.root, "", "PAGER", "{}", 0); err == nil {
		t.Fatal("draft with unknown type must be rejected")
	}
	// Unknown channel ID is not found.
	if _, err := env.service.TestChannel(ctx, env.root, "424242", "", "", 0); err == nil {
		t.Fatal("unknown channel id must be not found")
	}
	if captured.hits() < 1 {
		t.Fatal("saved channel test never reached the receiver")
	}
}

// TestEmailDeadlineStopsHangingServer proves the SMTP exchange is deadline
// bounded: a server that accepts TCP but never speaks SMTP must fail the
// send within the send timeout instead of stalling the goroutine.
func TestEmailDeadlineStopsHangingServer(t *testing.T) {
	env := setup(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var heldMu sync.Mutex
	held := make([]net.Conn, 0, 4)
	t.Cleanup(func() {
		_ = listener.Close()
		heldMu.Lock()
		defer heldMu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})
	// Accept connections and hold them open without ever writing a byte.
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			heldMu.Lock()
			held = append(held, conn)
			heldMu.Unlock()
		}
	}()

	old := httpSendTimeout
	httpSendTimeout = 300 * time.Millisecond
	defer func() { httpSendTimeout = old }()

	port := listener.Addr().(*net.TCPAddr).Port
	config := emailTestConfig("slow.internal.test", port, false, "", "")
	start := time.Now()
	sendErr := env.service.sendNow(context.Background(), TypeEmail, config, testMessageFor(EventBackupSucceeded))
	elapsed := time.Since(start)
	if sendErr == nil {
		t.Fatal("hanging SMTP server must fail the send")
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("send failed after %v — deadline not enforced (err=%v)", elapsed, sendErr)
	}
}

func TestSameDestinationEditPreservesOutboundSignature(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server, captured := startCaptureServer(t, http.StatusOK)
	created := mustChannelCreate(t, env, CreateChannelInput{Name: "signed-edit", ChannelType: TypeWebhook, Enabled: true, ScopeMode: ScopeAll, Events: []string{EventDeployFailed}, ConfigJSON: webhookChannelConfig(t, server.URL, "retained-secret")})
	for _, config := range []string{webhookChannelConfig(t, server.URL, ""), `{"url":"` + server.URL + `","secret":""}`} {
		updated, err := env.service.UpdateChannel(ctx, env.root, fmt.Sprint(created.ID), UpdateChannelInput{Name: "signed-edit", Enabled: true, ScopeMode: ScopeAll, Events: []string{EventDeployFailed}, ConfigJSON: config, ExpectedRevision: created.Revision})
		if err != nil {
			t.Fatal(err)
		}
		created.Revision = updated.Revision
		if err := EnqueueInTx(env.db, Event{EventType: EventDeployFailed, DedupKey: fmt.Sprint(updated.Revision)}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.service.DispatchBatch(ctx, "test", 1); err != nil {
			t.Fatal(err)
		}
		_, header, body := captured.snapshot()
		mac := hmac.New(sha256.New, []byte("retained-secret"))
		mac.Write([]byte(body))
		if header.Get("X-Yumme-Signature-256") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Fatal("signature missing or invalid")
		}
	}
}

func TestEmailSameHostSecretRetentionFollowsUsername(t *testing.T) {
	old := emailTestConfig("smtp.example.com", 465, false, "robot", "secret")
	for _, tc := range []struct{ name, username, want string }{{"same", "robot", "secret"}, {"cleared", "", ""}, {"changed", "other", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			next := emailTestConfig("smtp.example.com", 465, false, tc.username, "")
			merged, err := preserveSameDestinationSecret(TypeEmail, old, next)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := decodeConfig[emailConfig](merged)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Password != tc.want {
				t.Fatalf("password retained incorrectly for %s", tc.name)
			}
		})
	}
}

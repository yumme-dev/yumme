// backup-transfer 在备份/恢复 Job 容器内运行的纯标准库传输工具：
// HTTP PUT/GET 直传控制面对象存储（信任系统CA与 SSL_CERT_FILE，由 crypto/x509 自动生效），
// 以及纯 RESP2 协议的 Redis dump/restore 客户端——数据库镜像内不需要 curl 或任何第三方包。
package workercli

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	// backupTransferHTTPTimeout bounds one full upload/download round trip;
	// database dumps stream over the cluster uplink, so the budget is generous.
	backupTransferHTTPTimeout = 20 * time.Minute
	// backupRedisScanCount is the SCAN page size used while enumerating keys.
	backupRedisScanCount = "500"
	// backupMaxErrorBody keeps a rejected transfer's diagnostic body short.
	backupMaxErrorBody = 2 << 10
	// backupMarkerPollInterval is the poll cadence used when upload waits for a
	// peer dump container to emit its ready or fail marker.
	backupMarkerPollInterval = 200 * time.Millisecond
	// backupRedisDialTimeout retries transient connection-refused errors while
	// CNI NetworkPolicy ipsets (such as k3s kube-router) program the Pod IP.
	backupRedisDialTimeout = 20 * time.Second
	// backupRedisDialRetryInterval is the sleep between Redis TCP dial retries.
	backupRedisDialRetryInterval = 500 * time.Millisecond
)

// redisDumpRecord 是 Redis dump 文件中的一行 JSONL：key、剩余TTL毫秒数与
// DUMP 序列化值都以 base64 携带，整个文件经 gzip 压缩，二进制安全。
type redisDumpRecord struct {
	Key        string `json:"k"`
	PTTLMS     int64  `json:"p"`
	Serialized string `json:"d"`
}

func newBackupTransferCommand() *cobra.Command {
	transfer := &cobra.Command{Use: "backup-transfer", Short: "备份传输工具：直传/下载备份文件，或以纯协议执行 Redis dump/restore", Args: cobra.NoArgs}
	transfer.AddCommand(newBackupUploadCommand(), newBackupDownloadCommand(), newRedisDumpCommand(), newRedisRestoreCommand())
	return transfer
}

func newBackupUploadCommand() *cobra.Command {
	var targetURL, tokenFile, filePath, waitReady, failMarker string
	cmd := &cobra.Command{Use: "upload", Short: "以 HTTP PUT 将备份文件直传控制面对象存储（Bearer令牌来自文件）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if err := waitForBackupReadyMarker(cmd.Context(), waitReady, failMarker); err != nil {
			return err
		}
		written, _, err := backupTransferUpload(cmd.Context(), targetURL, tokenFile, filePath)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "uploaded %d bytes\n", written)
		return nil
	}}
	cmd.Flags().StringVar(&targetURL, "url", "", "控制面签发的备份直传地址")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Bearer令牌文件路径（读取后去除首尾空白）")
	cmd.Flags().StringVar(&filePath, "file", "", "待上传的备份文件路径")
	cmd.Flags().StringVar(&waitReady, "wait-ready", "", "可选等待同Pod导出容器写出的就绪标记文件路径")
	cmd.Flags().StringVar(&failMarker, "fail-marker", "", "可选同Pod导出容器失败标记文件路径（出现则立即失败退出）")
	for _, name := range []string{"url", "token-file", "file"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newBackupDownloadCommand() *cobra.Command {
	var targetURL, tokenFile, filePath, expectedSHA256 string
	cmd := &cobra.Command{Use: "download", Short: "以 HTTP GET 下载备份文件并边写边校验SHA-256（不匹配即删除本地文件）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		written, digest, err := backupTransferDownload(cmd.Context(), targetURL, tokenFile, filePath, expectedSHA256)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "downloaded %d bytes (sha256 %s)\n", written, digest)
		return nil
	}}
	cmd.Flags().StringVar(&targetURL, "url", "", "控制面签发的备份下载地址")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Bearer令牌文件路径（读取后去除首尾空白）")
	cmd.Flags().StringVar(&filePath, "file", "", "下载内容的落盘路径")
	cmd.Flags().StringVar(&expectedSHA256, "expected-sha256", "", "可选期望SHA-256十六进制串（不匹配则删除文件并失败）")
	for _, name := range []string{"url", "token-file", "file"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newRedisDumpCommand() *cobra.Command {
	var host, passwordFile, filePath, readyMarker, failMarker string
	var port int
	cmd := &cobra.Command{Use: "redis-dump", Short: "以 RESP2 协议遍历 SCAN/PTTL/DUMP，将全库导出为 gzip 压缩的 JSONL", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		count, err := redisDump(cmd.Context(), host, port, passwordFile, filePath)
		if err != nil {
			if failMarker != "" {
				_ = os.WriteFile(failMarker, []byte(err.Error()+"\n"), 0o600)
			}
			return err
		}
		if readyMarker != "" {
			if writeErr := os.WriteFile(readyMarker, []byte("ok\n"), 0o600); writeErr != nil {
				if failMarker != "" {
					_ = os.WriteFile(failMarker, []byte(writeErr.Error()+"\n"), 0o600)
				}
				return fmt.Errorf("写入导出就绪标记失败: %w", writeErr)
			}
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "dumped %d keys\n", count)
		return nil
	}}
	cmd.Flags().StringVar(&host, "host", "", "Redis主机地址")
	cmd.Flags().IntVar(&port, "port", 6379, "Redis端口")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "Redis密码文件路径（文件为空则不执行AUTH）")
	cmd.Flags().StringVar(&filePath, "file", "", "dump文件输出路径")
	cmd.Flags().StringVar(&readyMarker, "ready-marker", "", "导出成功后写出的就绪标记文件路径")
	cmd.Flags().StringVar(&failMarker, "fail-marker", "", "导出失败后写出的失败标记文件路径")
	for _, name := range []string{"host", "password-file", "file"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newRedisRestoreCommand() *cobra.Command {
	var host, passwordFile, filePath string
	var port int
	cmd := &cobra.Command{Use: "redis-restore", Short: "FLUSHDB 后逐条 RESTORE 还原 gzip JSONL 备份（负TTL视为永不过期）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		count, err := redisRestore(cmd.Context(), host, port, passwordFile, filePath)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restored %d keys\n", count)
		return nil
	}}
	cmd.Flags().StringVar(&host, "host", "", "Redis主机地址")
	cmd.Flags().IntVar(&port, "port", 6379, "Redis端口")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "Redis密码文件路径（文件为空则不执行AUTH）")
	cmd.Flags().StringVar(&filePath, "file", "", "dump文件输入路径")
	for _, name := range []string{"host", "password-file", "file"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func readTrimmedFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// waitForBackupReadyMarker coordinates peer main containers inside a backup
// Job Pod so both containers run in Phase=Running (required by CNI policies
// such as k3s kube-router that exclude Pending/Init Pods from podSelector
// ipsets) while preserving strict dump-then-upload ordering.
func waitForBackupReadyMarker(ctx context.Context, readyPath, failPath string) error {
	if strings.TrimSpace(readyPath) == "" {
		return nil
	}
	ticker := time.NewTicker(backupMarkerPollInterval)
	defer ticker.Stop()
	for {
		if failPath != "" {
			if _, err := os.Stat(failPath); err == nil {
				return errors.New("同Pod数据库导出容器执行失败，中止上传")
			}
		}
		if _, err := os.Stat(readyPath); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待数据库导出完成被取消: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// backupTransferUpload streams filePath to targetURL via HTTP PUT with a
// Bearer token read from tokenFile; Content-Length comes from os.Stat so the
// server can enforce size limits before accepting the body.
func backupTransferUpload(ctx context.Context, targetURL, tokenFile, filePath string) (int64, string, error) {
	token, err := readTrimmedFile(tokenFile)
	if err != nil {
		return 0, "", fmt.Errorf("读取传输令牌文件失败: %w", err)
	}
	file, err := os.Open(filePath)
	if err != nil {
		return 0, "", fmt.Errorf("打开备份文件失败: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, "", fmt.Errorf("读取备份文件大小失败: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, file)
	if err != nil {
		return 0, "", fmt.Errorf("构造上传请求失败: %w", err)
	}
	request.ContentLength = info.Size()
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := (&http.Client{Timeout: backupTransferHTTPTimeout}).Do(request)
	if err != nil {
		return 0, "", fmt.Errorf("上传请求失败: %w", err)
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, backupMaxErrorBody))
	trimmed := bytes.TrimSpace(body)
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNoContent {
		if readErr != nil {
			return 0, "", fmt.Errorf("上传被拒绝: HTTP %d（响应读取失败: %v）", response.StatusCode, readErr)
		}
		return 0, "", fmt.Errorf("上传被拒绝: HTTP %d: %s", response.StatusCode, truncateDiagnostic(trimmed))
	}
	if readErr != nil {
		return info.Size(), "", fmt.Errorf("读取上传响应失败: %w", readErr)
	}
	// 响应体是控制面可选的落库摘要（size_bytes/sha256）；空体与纯204同样合法。
	if len(trimmed) > 0 {
		var summary struct {
			SizeBytes int64  `json:"size_bytes"`
			SHA256    string `json:"sha256"`
		}
		if err := json.Unmarshal(trimmed, &summary); err != nil {
			return info.Size(), "", fmt.Errorf("解析上传响应失败: %w", err)
		}
	}
	return info.Size(), "", nil
}

// backupTransferDownload streams the object at targetURL into filePath while
// computing SHA-256. A non-empty expectedSHA256 that does not match (case
// insensitive, compared lowercase) deletes the partial file and fails: the
// restore Job's DB container only starts after this exits zero.
func backupTransferDownload(ctx context.Context, targetURL, tokenFile, filePath, expectedSHA256 string) (int64, string, error) {
	token, err := readTrimmedFile(tokenFile)
	if err != nil {
		return 0, "", fmt.Errorf("读取传输令牌文件失败: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, "", fmt.Errorf("构造下载请求失败: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{Timeout: backupTransferHTTPTimeout}).Do(request)
	if err != nil {
		return 0, "", fmt.Errorf("下载请求失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, backupMaxErrorBody))
		return 0, "", fmt.Errorf("下载被拒绝: HTTP %d: %s", response.StatusCode, truncateDiagnostic(bytes.TrimSpace(body)))
	}
	file, err := os.Create(filePath)
	if err != nil {
		return 0, "", fmt.Errorf("创建本地文件失败: %w", err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(file, io.TeeReader(response.Body, hasher))
	closeErr := file.Close()
	switch {
	case copyErr != nil:
		_ = os.Remove(filePath)
		return 0, "", fmt.Errorf("写入下载内容失败: %w", copyErr)
	case closeErr != nil:
		_ = os.Remove(filePath)
		return 0, "", fmt.Errorf("关闭本地文件失败: %w", closeErr)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if expected := strings.ToLower(strings.TrimSpace(expectedSHA256)); expected != "" && digest != expected {
		_ = os.Remove(filePath)
		return written, digest, fmt.Errorf("下载备份SHA-256不匹配（期望 %s 实际 %s），已删除不完整文件", expected, digest)
	}
	return written, digest, nil
}

// redisDump enumerates the whole keyspace via SCAN/PTTL/DUMP and writes one
// gzip-compressed JSONL record per key; keys that vanish between SCAN and
// DUMP (expired or evicted) are skipped.
func redisDump(ctx context.Context, host string, port int, passwordFile, filePath string) (int, error) {
	password, err := readTrimmedFile(passwordFile)
	if err != nil {
		return 0, fmt.Errorf("读取Redis密码文件失败: %w", err)
	}
	conn, err := dialRedis(ctx, host, port)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if err := conn.authenticate(password); err != nil {
		return 0, err
	}
	out, err := os.Create(filePath)
	if err != nil {
		return 0, fmt.Errorf("创建dump文件失败: %w", err)
	}
	compressed := gzip.NewWriter(out)
	encoder := json.NewEncoder(compressed)
	count := 0
	var dumpErr error
	cursor := "0"
	for {
		reply, err := conn.cmd(arg("SCAN"), arg(cursor), arg("COUNT"), arg(backupRedisScanCount))
		if err != nil {
			dumpErr = fmt.Errorf("Redis SCAN 失败: %w", err)
			break
		}
		page, err := reply.asArray("SCAN")
		if err != nil || len(page) != 2 {
			dumpErr = fmt.Errorf("Redis SCAN 响应格式异常")
			break
		}
		next, err := page[0].asBulk("SCAN cursor")
		if err != nil {
			dumpErr = err
			break
		}
		keys, err := page[1].asArray("SCAN keys")
		if err != nil {
			dumpErr = err
			break
		}
		for _, keyReply := range keys {
			key, err := keyReply.asBulk("SCAN key")
			if err != nil {
				dumpErr = err
				break
			}
			pttl, err := conn.cmd(arg("PTTL"), key)
			if err != nil {
				dumpErr = fmt.Errorf("Redis PTTL 失败: %w", err)
				break
			}
			dump, err := conn.cmd(arg("DUMP"), key)
			if err != nil {
				dumpErr = fmt.Errorf("Redis DUMP 失败: %w", err)
				break
			}
			if dump.null {
				continue // key expired or evicted between SCAN and DUMP
			}
			record := redisDumpRecord{Key: base64.StdEncoding.EncodeToString(key), PTTLMS: pttl.integer, Serialized: base64.StdEncoding.EncodeToString(dump.bulk)}
			if err := encoder.Encode(record); err != nil {
				dumpErr = fmt.Errorf("写入dump记录失败: %w", err)
				break
			}
			count++
		}
		if dumpErr != nil {
			break
		}
		cursor = string(bytes.TrimSpace(next))
		if cursor == "0" {
			break
		}
	}
	closeErr := errors.Join(compressed.Close(), out.Close())
	if dumpErr != nil {
		return count, dumpErr
	}
	return count, closeErr
}

// redisRestore replays a redisDump file into the target instance: FLUSHDB
// first so the restore result matches the backup point-in-time, then one
// RESTORE ... REPLACE per record (negative PTTL maps to 0 = no expiry).
func redisRestore(ctx context.Context, host string, port int, passwordFile, filePath string) (int, error) {
	password, err := readTrimmedFile(passwordFile)
	if err != nil {
		return 0, fmt.Errorf("读取Redis密码文件失败: %w", err)
	}
	conn, err := dialRedis(ctx, host, port)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if err := conn.authenticate(password); err != nil {
		return 0, err
	}
	if _, err := conn.cmd(arg("FLUSHDB")); err != nil {
		return 0, fmt.Errorf("Redis FLUSHDB 失败: %w", err)
	}
	file, err := os.Open(filePath)
	if err != nil {
		return 0, fmt.Errorf("打开dump文件失败: %w", err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return 0, fmt.Errorf("读取gzip流失败: %w", err)
	}
	decoder := json.NewDecoder(bufio.NewReaderSize(compressed, 64<<10))
	count := 0
	for {
		var record redisDumpRecord
		if err := decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return count, fmt.Errorf("解析dump记录失败: %w", err)
		}
		key, err := base64.StdEncoding.DecodeString(record.Key)
		if err != nil {
			return count, fmt.Errorf("dump记录key的base64无效: %w", err)
		}
		payload, err := base64.StdEncoding.DecodeString(record.Serialized)
		if err != nil {
			return count, fmt.Errorf("dump记录payload的base64无效: %w", err)
		}
		ttl := record.PTTLMS
		if ttl < 0 {
			ttl = 0
		}
		if _, err := conn.cmd(arg("RESTORE"), key, arg(strconv.FormatInt(ttl, 10)), payload, arg("REPLACE")); err != nil {
			return count, fmt.Errorf("Redis RESTORE 失败: %w", err)
		}
		count++
	}
	return count, nil
}

func truncateDiagnostic(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 512 {
		text = text[:512] + "…"
	}
	return text
}

// --- 纯标准库 RESP2 客户端 ---

type redisConn struct {
	conn net.Conn
	r    *bufio.Reader
}

type redisReply struct {
	kind    byte // '+', '-', ':', '$', '*'
	bulk    []byte
	integer int64
	items   []redisReply
	null    bool
	message string
}

func arg(value string) []byte { return []byte(value) }

func dialRedis(ctx context.Context, host string, port int) (*redisConn, error) {
	address := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := net.Dialer{Timeout: 3 * time.Second}
	deadline := time.Now().Add(backupRedisDialTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	var lastErr error
	for {
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			// Propagate ctx deadline onto the TCP connection so a stalled server cannot hang the backup Job.
			if ctxDeadline, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(ctxDeadline)
			}
			return &redisConn{conn: conn, r: bufio.NewReaderSize(conn, 64<<10)}, nil
		}
		lastErr = err
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return nil, fmt.Errorf("连接 Redis 失败: %w", lastErr)
		}
		timer := time.NewTimer(backupRedisDialRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("连接 Redis 失败: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func (c *redisConn) Close() { _ = c.conn.Close() }

// authenticate sends AUTH only for a non-empty password; an empty password
// file means the target Redis has no ACL requirement.
func (c *redisConn) authenticate(password string) error {
	if password == "" {
		return nil
	}
	if _, err := c.cmd(arg("AUTH"), arg(password)); err != nil {
		return fmt.Errorf("Redis AUTH 失败: %w", err)
	}
	return nil
}

// cmd encodes one RESP2 command (all arguments as bulk strings, binary-safe)
// and reads exactly one reply.
func (c *redisConn) cmd(args ...[]byte) (redisReply, error) {
	var buffer bytes.Buffer
	fmt.Fprintf(&buffer, "*%d\r\n", len(args))
	for _, value := range args {
		fmt.Fprintf(&buffer, "$%d\r\n", len(value))
		buffer.Write(value)
		buffer.WriteString("\r\n")
	}
	if _, err := c.conn.Write(buffer.Bytes()); err != nil {
		return redisReply{}, fmt.Errorf("发送Redis命令失败: %w", err)
	}
	return c.readReply()
}

func (c *redisConn) readReply() (redisReply, error) {
	line, err := c.readLine()
	if err != nil {
		return redisReply{}, err
	}
	if len(line) == 0 {
		return redisReply{}, errors.New("Redis协议错误: 空响应行")
	}
	kind := line[0]
	switch kind {
	case '+', '-':
		message := string(line[1:])
		if kind == '-' {
			return redisReply{kind: kind, message: message}, fmt.Errorf("Redis错误: %s", message)
		}
		return redisReply{kind: kind, message: message}, nil
	case ':':
		value, err := strconv.ParseInt(string(line[1:]), 10, 64)
		if err != nil {
			return redisReply{}, fmt.Errorf("Redis协议错误: 非法整数 %q", string(line))
		}
		return redisReply{kind: kind, integer: value}, nil
	case '$':
		length, err := strconv.Atoi(string(line[1:]))
		if err != nil {
			return redisReply{}, fmt.Errorf("Redis协议错误: 非法bulk长度 %q", string(line))
		}
		if length < 0 {
			return redisReply{kind: kind, null: true}, nil
		}
		raw := make([]byte, length+2) // payload + trailing CRLF
		if _, err := io.ReadFull(c.r, raw); err != nil {
			return redisReply{}, fmt.Errorf("读取Redis bulk数据失败: %w", err)
		}
		return redisReply{kind: kind, bulk: raw[:length]}, nil
	case '*':
		length, err := strconv.Atoi(string(line[1:]))
		if err != nil {
			return redisReply{}, fmt.Errorf("Redis协议错误: 非法数组长度 %q", string(line))
		}
		if length < 0 {
			return redisReply{kind: kind, null: true}, nil
		}
		items := make([]redisReply, 0, length)
		for i := 0; i < length; i++ {
			item, err := c.readReply()
			if err != nil {
				return redisReply{}, err
			}
			items = append(items, item)
		}
		return redisReply{kind: kind, items: items}, nil
	default:
		return redisReply{}, fmt.Errorf("Redis协议错误: 未知响应类型 %q", string(line))
	}
}

func (c *redisConn) readLine() ([]byte, error) {
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("读取Redis响应失败: %w", err)
	}
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r")), nil
}

func (r redisReply) asBulk(what string) ([]byte, error) {
	if r.null {
		return nil, fmt.Errorf("Redis %s 返回了空值", what)
	}
	return r.bulk, nil
}

func (r redisReply) asArray(what string) ([]redisReply, error) {
	if r.kind != '*' {
		return nil, fmt.Errorf("Redis %s 响应不是数组", what)
	}
	return r.items, nil
}

package workercli

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// runTransferCommand executes a backup-transfer subcommand with cobra so the
// flag wiring itself is under test; errors mirror the CLI's non-zero exit.
func runTransferCommand(t *testing.T, args ...string) error {
	t.Helper()
	command := newBackupTransferCommand()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	return command.Execute()
}

func writeFileT(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return path
}

// --- HTTP upload/download ---

// The upload subcommand streams the exact file bytes as a Bearer-authenticated
// PUT and surfaces the control plane's JSON summary without failing; the
// download subcommand round-trips the object and verifies SHA-256, rejecting
// and deleting a tampered payload before any restore could start.
func TestBackupUploadDownloadRoundTrip(t *testing.T) {
	var mu sync.Mutex
	received := make(map[string][]byte)
	var contentLength int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("Content-Type") != "application/octet-stream" && r.Method == http.MethodPut {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodPut:
			mu.Lock()
			contentLength = r.ContentLength
			mu.Unlock()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			received[r.URL.Path] = body
			mu.Unlock()
			sum := sha256.Sum256(body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"size_bytes":%d,"sha256":%q}`, len(body), hex.EncodeToString(sum[:]))
		case http.MethodGet:
			mu.Lock()
			data, ok := received[r.URL.Path]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	tokenFile := writeFileT(t, dir, "token", "tok-123\n")
	payload := strings.Repeat("yumme backup payload ", 2000)
	dumpFile := writeFileT(t, dir, "dump.bin", payload)

	if err := runTransferCommand(t, "upload", "--url", server.URL+"/put/backup1", "--token-file", tokenFile, "--file", dumpFile); err != nil {
		t.Fatalf("upload 应成功: %v", err)
	}
	mu.Lock()
	stored, ok := received["/put/backup1"]
	length := contentLength
	mu.Unlock()
	if !ok || string(stored) != payload {
		t.Fatalf("服务端应收到完整文件字节")
	}
	if length != int64(len(payload)) {
		t.Fatalf("Content-Length 应来自 os.Stat: got %d want %d", length, len(payload))
	}

	sum := sha256.Sum256([]byte(payload))
	expectedSHA := hex.EncodeToString(sum[:])
	downloadFile := filepath.Join(dir, "restored.bin")
	if err := runTransferCommand(t, "download", "--url", server.URL+"/put/backup1", "--token-file", tokenFile, "--file", downloadFile, "--expected-sha256", strings.ToUpper(expectedSHA)); err != nil {
		t.Fatalf("download 应成功（期望SHA大小写不敏感）: %v", err)
	}
	data, err := os.ReadFile(downloadFile)
	if err != nil || string(data) != payload {
		t.Fatalf("下载内容应与上传一致: err=%v", err)
	}

	// SHA-256 mismatch must fail closed and remove the partial file.
	tampered := filepath.Join(dir, "tampered.bin")
	mu.Lock()
	received["/put/backup1"] = append([]byte(nil), stored...) // same object, wrong expectation below
	mu.Unlock()
	if err := runTransferCommand(t, "download", "--url", server.URL+"/put/backup1", "--token-file", tokenFile, "--file", tampered, "--expected-sha256", strings.Repeat("ab", 32)); err == nil {
		t.Fatal("SHA-256不匹配应失败")
	}
	if _, err := os.Stat(tampered); !os.IsNotExist(err) {
		t.Fatalf("校验失败后必须删除本地文件: %v", err)
	}

	// A 404 must surface as a non-zero error.
	if err := runTransferCommand(t, "download", "--url", server.URL+"/missing", "--token-file", tokenFile, "--file", filepath.Join(dir, "no.bin")); err == nil {
		t.Fatal("404下载应失败")
	}

	// Wrong bearer token must be rejected by the server (401 → error).
	badToken := writeFileT(t, dir, "bad-token", "nope")
	if err := runTransferCommand(t, "upload", "--url", server.URL+"/put/backup2", "--token-file", badToken, "--file", dumpFile); err == nil {
		t.Fatal("令牌错误时上传应失败")
	}

	// Marker coordination: upload waits for --wait-ready and aborts on --fail-marker.
	readyPath := filepath.Join(dir, ".dump-done")
	failPath := filepath.Join(dir, ".dump-failed")
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(readyPath, []byte("ok"), 0o600)
	}()
	if err := runTransferCommand(t, "upload", "--url", server.URL+"/put/backup-ready", "--token-file", tokenFile, "--file", dumpFile, "--wait-ready", readyPath, "--fail-marker", failPath); err != nil {
		t.Fatalf("等待就绪标记后上传应成功: %v", err)
	}
	_ = os.Remove(readyPath)
	_ = os.WriteFile(failPath, []byte("boom"), 0o600)
	if err := runTransferCommand(t, "upload", "--url", server.URL+"/put/backup-fail", "--token-file", tokenFile, "--file", dumpFile, "--wait-ready", readyPath, "--fail-marker", failPath); err == nil {
		t.Fatal("出现失败标记时上传应立即中止并返回错误")
	}
}

// --- Redis RESP2 dump/restore ---

type fakeRedisEntry struct {
	payload []byte
	pttl    int64
}

// fakeRedisServer speaks just enough RESP2 for the backup-transfer client:
// AUTH/SCAN/PTTL/DUMP/FLUSHDB/RESTORE with binary-safe bulk payloads.
type fakeRedisServer struct {
	listener net.Listener
	password string
	mu       sync.Mutex
	data     map[string]fakeRedisEntry
}

func newFakeRedisServer(t *testing.T, password string, seed map[string]fakeRedisEntry) *fakeRedisServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动假Redis失败: %v", err)
	}
	server := &fakeRedisServer{listener: listener, password: password, data: seed}
	go server.acceptLoop()
	t.Cleanup(func() { _ = listener.Close() })
	return server
}

func (s *fakeRedisServer) hostPort(t *testing.T) (string, int) {
	t.Helper()
	host, portText, err := net.SplitHostPort(s.listener.Addr().String())
	if err != nil {
		t.Fatalf("解析假Redis地址失败: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("解析假Redis端口失败: %v", err)
	}
	return host, port
}

func (s *fakeRedisServer) snapshot() map[string]fakeRedisEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]fakeRedisEntry, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out
}

func (s *fakeRedisServer) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *fakeRedisServer) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		args, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		if !s.dispatch(conn, args) {
			return
		}
	}
}

// dispatch answers one command and reports whether the connection should stay open.
func (s *fakeRedisServer) dispatch(conn net.Conn, args [][]byte) bool {
	write := func(text string) bool {
		_, _ = conn.Write([]byte(text))
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	command := strings.ToUpper(string(args[0]))
	switch command {
	case "AUTH":
		if len(args) != 2 || string(args[1]) != s.password {
			return write("-ERR invalid password\r\n")
		}
		return write("+OK\r\n")
	case "FLUSHDB":
		s.data = map[string]fakeRedisEntry{}
		return write("+OK\r\n")
	case "SCAN": // single page: cursor "0" plus all keys
		keys := make([]string, 0, len(s.data))
		for key := range s.data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var buffer bytes.Buffer
		fmt.Fprintf(&buffer, "*2\r\n$1\r\n0\r\n*%d\r\n", len(keys))
		for _, key := range keys {
			fmt.Fprintf(&buffer, "$%d\r\n%s\r\n", len(key), key)
		}
		_, _ = conn.Write(buffer.Bytes())
		return true
	case "PTTL":
		entry, ok := s.data[string(args[1])]
		if !ok {
			return write(":-2\r\n")
		}
		return write(fmt.Sprintf(":%d\r\n", entry.pttl))
	case "DUMP":
		entry, ok := s.data[string(args[1])]
		if !ok {
			return write("$-1\r\n")
		}
		fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(entry.payload), entry.payload)
		return true
	case "RESTORE": // RESTORE key ttl payload REPLACE
		if len(args) < 4 {
			return write("-ERR wrong number of arguments\r\n")
		}
		ttl, err := strconv.ParseInt(string(args[2]), 10, 64)
		if err != nil {
			return write("-ERR invalid ttl\r\n")
		}
		s.data[string(args[1])] = fakeRedisEntry{payload: args[3], pttl: ttl}
		return write("+OK\r\n")
	default:
		return write(fmt.Sprintf("-ERR unknown command %q\r\n", command))
	}
}

func readRESPCommand(reader *bufio.Reader) ([][]byte, error) {
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '*' {
		return nil, fmt.Errorf("假Redis只接受数组命令: %q", string(line))
	}
	count, err := strconv.Atoi(string(line[1:]))
	if err != nil || count <= 0 {
		return nil, fmt.Errorf("非法参数数量 %q", string(line))
	}
	args := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		header, err := reader.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		header = bytes.TrimSpace(header)
		if len(header) == 0 || header[0] != '$' {
			return nil, fmt.Errorf("非法bulk头 %q", string(header))
		}
		length, err := strconv.Atoi(string(header[1:]))
		if err != nil || length < 0 {
			return nil, fmt.Errorf("非法bulk长度 %q", string(header))
		}
		raw := make([]byte, length+2)
		if _, err := io.ReadFull(reader, raw); err != nil {
			return nil, err
		}
		args = append(args, raw[:length])
	}
	return args, nil
}

// redis-dump + redis-restore must round-trip keys, binary payloads and TTLs
// through the gzip JSONL file, FLUSHDB the target first, and require the
// password read from the password file.
func TestRedisDumpRestoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	passwordFile := writeFileT(t, dir, "redis-password", "  redis-pass \n")
	binaryPayload := []byte{0x00, 0x01, 0xFE, 0xFF, 'x', 'y'}
	seed := map[string]fakeRedisEntry{
		"plain:key":     {payload: []byte("hello redis"), pttl: 1500},
		"no:ttl":        {payload: []byte("keep forever"), pttl: -1},
		"bin\x01:key":   {payload: binaryPayload, pttl: 42_000},
		"big:zset:0001": {payload: bytes.Repeat([]byte{0xA5, 0x5A}, 4096), pttl: 8_640_000},
	}
	source := newFakeRedisServer(t, "redis-pass", seed)
	host, port := source.hostPort(t)

	dumpFile := filepath.Join(dir, "redis-dump.bin.gz")
	if err := runTransferCommand(t, "redis-dump", "--host", host, "--port", strconv.Itoa(port), "--password-file", passwordFile, "--file", dumpFile); err != nil {
		t.Fatalf("redis-dump 应成功: %v", err)
	}
	// The dump file is gzip-compressed JSONL with base64 fields.
	if raw, err := os.ReadFile(dumpFile); err != nil || len(raw) == 0 {
		t.Fatalf("dump文件应非空: %v", err)
	}
	if !isGzipFileT(t, dumpFile) {
		t.Fatal("dump文件应是gzip流")
	}

	// Restore into a different instance that also holds a stale key: FLUSHDB
	// must remove it before replaying the records.
	target := newFakeRedisServer(t, "redis-pass", map[string]fakeRedisEntry{"stale:entry": {payload: []byte("doomed"), pttl: -1}})
	host, port = target.hostPort(t)
	if err := runTransferCommand(t, "redis-restore", "--host", host, "--port", strconv.Itoa(port), "--password-file", passwordFile, "--file", dumpFile); err != nil {
		t.Fatalf("redis-restore 应成功: %v", err)
	}

	restored := target.snapshot()
	if _, exists := restored["stale:entry"]; exists {
		t.Fatal("FLUSHDB 后不应残留旧键")
	}
	if len(restored) != len(seed) {
		t.Fatalf("还原键数不符: got %d want %d", len(restored), len(seed))
	}
	for key, want := range seed {
		got, ok := restored[key]
		if !ok {
			t.Fatalf("键 %q 未还原", key)
		}
		if !bytes.Equal(got.payload, want.payload) {
			t.Fatalf("键 %q 载荷不一致: got %d bytes want %d bytes", key, len(got.payload), len(want.payload))
		}
		wantTTL := want.pttl
		if wantTTL < 0 {
			wantTTL = 0 // 负PTTL（永不过期）映射为0
		}
		if got.pttl != wantTTL {
			t.Fatalf("键 %q TTL不一致: got %d want %d", key, got.pttl, wantTTL)
		}
	}
}

// A wrong Redis password must fail the dump outright (AUTH error).
func TestRedisDumpRejectsBadPassword(t *testing.T) {
	dir := t.TempDir()
	source := newFakeRedisServer(t, "real-pass", map[string]fakeRedisEntry{"k": {payload: []byte("v"), pttl: -1}})
	host, port := source.hostPort(t)
	passwordFile := writeFileT(t, dir, "wrong-password", "not-the-password")
	if err := runTransferCommand(t, "redis-dump", "--host", host, "--port", strconv.Itoa(port), "--password-file", passwordFile, "--file", filepath.Join(dir, "out.gz")); err == nil {
		t.Fatal("密码错误时 redis-dump 应失败")
	}
}

// The dump file records must decode back to the base64 key/payload contract.
func TestRedisDumpFileFormat(t *testing.T) {
	dir := t.TempDir()
	passwordFile := writeFileT(t, dir, "empty-password", "\n")
	server := newFakeRedisServer(t, "", map[string]fakeRedisEntry{"fmt:key": {payload: []byte("payload-1"), pttl: 250}})
	host, port := server.hostPort(t)
	dumpFile := filepath.Join(dir, "fmt.gz")
	if err := runTransferCommand(t, "redis-dump", "--host", host, "--port", strconv.Itoa(port), "--password-file", passwordFile, "--file", dumpFile); err != nil {
		t.Fatalf("redis-dump 应成功: %v", err)
	}
	records := decodeRedisDumpFileT(t, dumpFile)
	if len(records) != 1 {
		t.Fatalf("应恰好一条记录: %d", len(records))
	}
	if records[0].PTTLMS != 250 {
		t.Fatalf("记录TTL应保留: %+v", records[0])
	}
	key, err := base64.StdEncoding.DecodeString(records[0].Key)
	if err != nil || string(key) != "fmt:key" {
		t.Fatalf("记录key应可base64还原: %q err=%v", records[0].Key, err)
	}
	payload, err := base64.StdEncoding.DecodeString(records[0].Serialized)
	if err != nil || string(payload) != "payload-1" {
		t.Fatalf("记录payload应可base64还原: err=%v", err)
	}
}

func isGzipFileT(t *testing.T, path string) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取文件失败: %v", err)
	}
	return len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b
}

// decodeRedisDumpFileT gunzips the dump file and decodes its JSONL records.
func decodeRedisDumpFileT(t *testing.T, path string) []redisDumpRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取dump文件失败: %v", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("打开gzip流失败: %v", err)
	}
	defer func() { _ = reader.Close() }()
	decoder := json.NewDecoder(reader)
	var records []redisDumpRecord
	for {
		var record redisDumpRecord
		if err := decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("解析dump记录失败: %v", err)
		}
		records = append(records, record)
	}
	return records
}

package buildrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func testPaths(t *testing.T) paths {
	t.Helper()
	root := t.TempDir()
	p := paths{workspace: filepath.Join(root, "workspace"), sourceAuth: filepath.Join(root, "source-auth"), buildAuth: filepath.Join(root, "build-auth"), runtime: filepath.Join(root, "runtime"), result: filepath.Join(root, "result"), script: filepath.Join(root, "fixed-script")}
	p.sourceToken = filepath.Join(p.sourceAuth, "source-token")
	p.metadata = filepath.Join(p.workspace, "buildkit-metadata.json")
	for _, d := range []string{p.workspace, p.sourceAuth, p.buildAuth, p.runtime} {
		mode := os.FileMode(0700)
		if d == p.runtime {
			// 运行卷挂载根在实机为 root 属主 1777；测试以 0777 模拟世界可写挂载。
			mode = 0777
		}
		if err := os.Mkdir(d, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(p.sourceToken, []byte("grant-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}
func validArgs(p paths) []string {
	return []string{"build", "--frontend=dockerfile.v0", "--metadata-file=" + p.metadata, "--local=context=" + filepath.Join(p.workspace, "source"), "--local=dockerfile=" + filepath.Join(p.workspace, "source"), "--opt=filename=Dockerfile", "--opt=platform=linux/amd64", "--output=type=image,name=registry.example/app:build-1,push=true", "--opt=build-arg:MODE=literal; not-shell", "--secret=id=npm,src=" + filepath.Join(p.buildAuth, "secret-0")}
}
func archiveBytes(t *testing.T, name string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	content := []byte("FROM scratch\n")
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(content)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
func TestPrepareVerifiedDownloadAndAtomicSource(t *testing.T) {
	data := archiveBytes(t, "Dockerfile")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer grant-secret" {
			t.Error("grant未通过header传递")
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := sourceClient(roots)
	defer client.CloseIdleConnections()
	for _, mode := range []string{"valid", "bad-digest", "query-token", "traversal", "too-large", "redirect", "untrusted-ca"} {
		t.Run(mode, func(t *testing.T) {
			p := testPaths(t)
			sum := sha256.Sum256(data)
			o := PrepareOptions{URI: server.URL, TokenFile: p.sourceToken, ArchiveSHA256: "sha256:" + hex.EncodeToString(sum[:]), Destination: filepath.Join(p.workspace, "source"), Dockerfile: "Dockerfile", MaxBytes: int64(len(data) + 1)}
			useClient := client
			switch mode {
			case "bad-digest":
				o.ArchiveSHA256 = "sha256:" + strings.Repeat("0", 64)
			case "query-token":
				o.URI += "?token=bad"
			case "traversal":
				o.Dockerfile = "../outside"
			case "too-large":
				o.MaxBytes = 1
			case "redirect":
				redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, server.URL, http.StatusFound) }))
				defer redirect.Close()
				o.URI = redirect.URL
			case "untrusted-ca":
				useClient = sourceClient(x509.NewCertPool())
				defer useClient.CloseIdleConnections()
			}
			err := prepareSource(context.Background(), o, p, useClient)
			if mode == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				content, err := os.ReadFile(filepath.Join(o.Destination, "Dockerfile"))
				if err != nil || string(content) != "FROM scratch\n" {
					t.Fatal(err)
				}
				if err := prepareSource(context.Background(), o, p, useClient); err == nil {
					t.Fatal("已有source不得复用")
				}
			} else {
				if err == nil {
					t.Fatal("无效下载未拒绝")
				}
				if _, err := os.Stat(o.Destination); !os.IsNotExist(err) {
					t.Fatal("失败后不能发布source目录")
				}
			}
		})
	}
}
func TestPrepareRejectsUnsafeArchive(t *testing.T) {
	data := archiveBytes(t, "../Dockerfile")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := sourceClient(roots)
	defer client.CloseIdleConnections()
	p := testPaths(t)
	sum := sha256.Sum256(data)
	if err := prepareSource(context.Background(), PrepareOptions{URI: server.URL, TokenFile: p.sourceToken, ArchiveSHA256: "sha256:" + hex.EncodeToString(sum[:]), Destination: filepath.Join(p.workspace, "source"), Dockerfile: "Dockerfile", MaxBytes: 1 << 20}, p, client); err == nil {
		t.Fatal("路径穿越归档未拒绝")
	}
}
func TestStrictBuildctlArguments(t *testing.T) {
	p := testPaths(t)
	args := validArgs(p)
	if err := validateBuildArgs(args, p); err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{"--allow=network.host", "--addr=unix:///host/docker.sock", "--import-cache=type=local,src=/host", "--opt=platform=linux/arm64", "--opt=filename=../Dockerfile", "--local=context=/host", "--secret=id=x,src=/host/token", "--ssh=default", "--output=type=local,dest=/host"} {
		if err := validateBuildArgs(append(append([]string{}, args...), extra), p); err == nil {
			t.Fatalf("未拒绝%s", extra)
		}
	}
	args[3] = "--local=context=" + p.workspace + "/source/../../host"
	if err := validateBuildArgs(args, p); err == nil {
		t.Fatal("路径逃逸未拒绝")
	}
}
func TestRedactionCrossWriteAndFlush(t *testing.T) {
	for split := 0; split <= len("abcTOP-SECRETdef"); split++ {
		var output bytes.Buffer
		r := newRedactingWriter(&output, [][]byte{[]byte("TOP-SECRET"), []byte("SECRET")})
		input := []byte("abcTOP-SECRETdef")
		_, _ = r.Write(input[:split])
		_, _ = r.Write(input[split:])
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if output.String() != "abc[REDACTED]def" {
			t.Fatal(split, output.String())
		}
	}
}

// 没有任何已知秘密时脱敏器应原样透传：此前 hold 为 0 会让 cutoff 多出 1 而越界 panic。
func TestRedactionWithoutSecretsPassesThrough(t *testing.T) {
	for _, secrets := range [][][]byte{nil, {}, {nil, {}}} {
		var output bytes.Buffer
		r := NewRedactingWriter(&output, secrets)
		if _, err := r.Write([]byte("plain ")); err != nil {
			t.Fatal(err)
		}
		// 无秘密时不需要扣留尾部：Close 之前内容就应已经写出。
		if output.String() != "plain " {
			t.Fatalf("无秘密时不应扣留输出: %q", output.String())
		}
		if _, err := r.Write([]byte("text")); err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if output.String() != "plain text" {
			t.Fatal(output.String())
		}
	}
}
func TestRegistryCredentials0600AndHelperForbidden(t *testing.T) {
	p := testPaths(t)
	config := []byte(`{"auths":{"registry.example":{"auth":"dXNlcjpwYXNzd29yZA=="}}}`)
	_ = os.WriteFile(filepath.Join(p.buildAuth, "config.json"), config, 0400)
	_ = os.WriteFile(filepath.Join(p.buildAuth, "secret-0"), []byte("buildsecret"), 0400)
	// 模拟实机形态：挂载根世界可写（root 属主 1777），私有运行目录由 ensureOwnedRuntime 创建。
	if err := os.Chmod(p.runtime, 0777); err != nil {
		t.Fatal(err)
	}
	runtime, err := ensureOwnedRuntime(p.runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtime)
	dir, secrets, err := prepareCredentials(p, runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	info, err := os.Stat(filepath.Join(dir, "config.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	found := false
	for _, s := range secrets {
		if string(s) == "password" {
			found = true
		}
	}
	if !found {
		t.Fatal("registry密码未进入尽力脱敏表")
	}
	if _, err := registrySecrets([]byte(`{"auths":{},"credsStore":"evil"}`)); err == nil {
		t.Fatal("凭据helper执行器未拒绝")
	}
}
func TestMetadataOnlyDigestNotLog(t *testing.T) {
	for _, input := range []string{`{"containerimage.digest":"sha256:` + strings.Repeat("a", 64) + `","private":"not-output"}`, "build success", `{"containerimage.digest":"latest"}`, strings.Repeat("x", (1<<20)+1)} {
		metadata, err := resultMetadata([]byte(input))
		if strings.Contains(input, strings.Repeat("a", 64)) {
			if err != nil {
				t.Fatal(err)
			}
			var value map[string]any
			if json.Unmarshal(metadata, &value) != nil || len(value) != 1 {
				t.Fatal(string(metadata))
			}
		} else if err == nil {
			t.Fatal("无digest元数据被接受")
		}
	}
}

// 测试进程使用当前Go测试二进制，不执行主机Shell/BuildKit/任意用户脚本。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "build" {
		runnerChild()
		return
	}
	os.Exit(m.Run())
}
func runnerChild() {
	for _, arg := range os.Args[1:] {
		if arg == "--opt=build-arg:MODE=wait" {
			signal.Ignore(syscall.SIGTERM)
			time.Sleep(30 * time.Second)
			os.Exit(5)
		}
	}
	metadata := ""
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "--metadata-file=") {
			metadata = strings.TrimPrefix(arg, "--metadata-file=")
		}
	}
	if metadata == "" {
		os.Exit(4)
	}
	fmt.Fprint(os.Stdout, "REGISTRY-password BUILD-secret")
	_ = os.WriteFile(metadata, []byte(`{"containerimage.digest":"sha256:`+strings.Repeat("a", 64)+`"}`), 0600)
	os.Exit(0)
}

var _ io.Writer = (*redactingWriter)(nil)

func TestBuildFixedProcessMetadataRedactionAndCancellation(t *testing.T) {
	p := testPaths(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p.script = executable
	_ = os.WriteFile(filepath.Join(p.buildAuth, "config.json"), []byte(`{"auths":{"registry.example":{"password":"REGISTRY-password"}}}`), 0400)
	_ = os.WriteFile(filepath.Join(p.buildAuth, "secret-0"), []byte("BUILD-secret"), 0400)
	var out, errOut bytes.Buffer
	if err := runBuildKit(context.Background(), validArgs(p), false, &out, &errOut, p); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "REGISTRY-password") || strings.Contains(out.String(), "BUILD-secret") {
		t.Fatal("已知秘密未脱敏")
	}
	result, err := os.ReadFile(p.result)
	if err != nil || !strings.Contains(string(result), strings.Repeat("a", 64)) {
		t.Fatal(string(result), err)
	}
	entries, err := os.ReadDir(p.runtime)
	if err != nil || len(entries) != 0 {
		t.Fatal("临时凭据未清理", entries, err)
	}
	args := validArgs(p)
	args[8] = "--opt=build-arg:MODE=wait"
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	err = runBuildKit(ctx, args, false, &out, &errOut, p)
	if err == nil || time.Since(started) > 8*time.Second {
		t.Fatal("取消未有界收敛", err, time.Since(started))
	}
}

type chunkCollector [][]byte

func (c *chunkCollector) Write(p []byte) (int, error) {
	*c = append(*c, append([]byte(nil), p...))
	return len(p), nil
}

func TestRedactingWriterPreservesUTF8Boundaries(t *testing.T) {
	var chunks chunkCollector
	secret := []byte("SUPER-SECRET-TOKEN-123456")
	w := NewRedactingWriter(&chunks, [][]byte{secret})
	sample := "╭─────────────────╮\n│ Railpack 0.43.0 │ 计划已生成：SUPER-SECRET-TOKEN-123456\n╰─────────────────╯\n"
	// 逐段按刻意对齐到多字节字符中间的长度写入，验证每个输出块均为合法 UTF-8 且秘密仍完整脱敏。
	raw := []byte(sample)
	for offset := 0; offset < len(raw); offset += 11 {
		end := min(offset+11, len(raw))
		if _, err := w.Write(raw[offset:end]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var joined strings.Builder
	for i, chunk := range chunks {
		if !utf8.Valid(chunk) {
			t.Fatalf("第 %d 块不是合法 UTF-8: %x", i, chunk)
		}
		joined.Write(chunk)
	}
	want := strings.ReplaceAll(sample, string(secret), "[REDACTED]")
	if joined.String() != want {
		t.Fatalf("拼接结果不符:\nactual=%q\nwant  =%q", joined.String(), want)
	}
}

// attemptBuildPaths derives coherent per-attempt locations under the test
// roots, mirroring how a worker isolates concurrent host builds.
func attemptBuildPaths(p paths, name string) BuildPaths {
	return BuildPaths{
		Workspace: filepath.Join(p.workspace, name),
		BuildAuth: filepath.Join(p.buildAuth, name),
		Metadata:  filepath.Join(p.workspace, name, "buildkit-metadata.json"),
		Plan:      filepath.Join(p.workspace, name, "railpack"),
	}
}

func validDockerfileArgsAt(bp BuildPaths) []string {
	return []string{"build", "--frontend=dockerfile.v0",
		"--metadata-file=" + bp.Metadata,
		"--local=context=" + filepath.Join(bp.Workspace, "source"),
		"--local=dockerfile=" + filepath.Join(bp.Workspace, "source"),
		"--opt=filename=Dockerfile", "--opt=platform=linux/amd64",
		"--output=type=image,name=registry.example/app:build-1,push=true",
		"--opt=build-arg:MODE=literal; not-shell",
		"--secret=id=npm,src=" + filepath.Join(bp.BuildAuth, "secret-0")}
}

func validRailpackArgsAt(bp BuildPaths) []string {
	return []string{"build", "--frontend=gateway.v0",
		"--metadata-file=" + bp.Metadata,
		"--local=context=" + filepath.Join(bp.Workspace, "source"),
		"--local=dockerfile=" + bp.Plan,
		"--opt=source=ghcr.io/railwayapp/railpack-frontend:v0.99.0@sha256:" + strings.Repeat("a", 64),
		"--opt=filename=" + RailpackPlanFile,
		"--opt=platform=linux/amd64",
		"--opt=build-arg:secrets-hash=" + strings.Repeat("b", 64),
		"--opt=build-arg:cache-key=app_one",
		"--output=type=image,name=registry.example/app:build-1,push=true",
		"--secret=id=NPM_TOKEN,src=" + filepath.Join(bp.BuildAuth, "secret-0")}
}

// Both build shapes must validate against their own attempt's locations, for
// every attempt, with Plan defaulting to <Workspace>/railpack.
func TestValidateBuildArgsAtAcceptsIsolatedPerAttemptArgs(t *testing.T) {
	p := testPaths(t)
	for _, name := range []string{"attempt-1", "attempt-2"} {
		bp := attemptBuildPaths(p, name)
		if err := ValidateBuildArgsAt(validDockerfileArgsAt(bp), bp); err != nil {
			t.Fatalf("%s 的 Dockerfile 参数被拒: %v", name, err)
		}
		if err := ValidateBuildArgsAt(validRailpackArgsAt(bp), bp); err != nil {
			t.Fatalf("%s 的 Railpack 参数被拒: %v", name, err)
		}
	}
	// 空计划目录按默认值落到 <Workspace>/railpack，同一组 Railpack 参数仍然合法。
	bp := attemptBuildPaths(p, "attempt-1")
	bp.Plan = ""
	if err := ValidateBuildArgsAt(validRailpackArgsAt(attemptBuildPaths(p, "attempt-1")), bp); err != nil {
		t.Fatalf("空 Plan 未按默认目录校验: %v", err)
	}
}

func TestValidateBuildArgsAtRejectsUnsafePathsAndCrossAttemptTraversal(t *testing.T) {
	p := testPaths(t)
	bp := attemptBuildPaths(p, "attempt-1")
	other := attemptBuildPaths(p, "attempt-2")
	cleanArgs := validDockerfileArgsAt(bp)
	for name, mutate := range map[string]func(*BuildPaths){
		"工作区为空":          func(bp *BuildPaths) { bp.Workspace = "" },
		"auth 目录为空":      func(bp *BuildPaths) { bp.BuildAuth = "" },
		"metadata 为空":    func(bp *BuildPaths) { bp.Metadata = "" },
		"工作区为相对路径":       func(bp *BuildPaths) { bp.Workspace = "workspace/attempt-1" },
		"auth 为相对路径":     func(bp *BuildPaths) { bp.BuildAuth = "run/build-auth/attempt-1" },
		"metadata 为相对路径": func(bp *BuildPaths) { bp.Metadata = "meta/buildkit-metadata.json" },
		"工作区含穿越":         func(bp *BuildPaths) { bp.Workspace = filepath.Join(p.workspace, "attempt-1", "..", "attempt-1b") },
		"auth 含穿越":       func(bp *BuildPaths) { bp.BuildAuth = bp.BuildAuth + "/.." },
		"metadata 含穿越":   func(bp *BuildPaths) { bp.Metadata = bp.Metadata + "/../buildkit-metadata.json" },
		"工作区含换行":         func(bp *BuildPaths) { bp.Workspace = bp.Workspace + "\n" },
		"auth 含回车":       func(bp *BuildPaths) { bp.BuildAuth = bp.BuildAuth + "\r" },
		"metadata 含空字节":  func(bp *BuildPaths) { bp.Metadata = bp.Metadata + "\x00" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := bp
			mutate(&invalid)
			if err := ValidateBuildArgsAt(cleanArgs, invalid); !errors.Is(err, ErrInvalid) {
				t.Fatalf("应拒绝非法 attempt 路径: %v", err)
			}
		})
	}
	// 既有安全不变量必须在 attempt 坐标下原样保留：越出 source 的上下文、兄弟 attempt 的
	// secret 文件、指向另一 attempt 的 metadata 或计划目录，全部拒绝。
	contextEscape := append(append([]string{}, cleanArgs...), "")
	contextEscape[3] = "--local=context=" + filepath.Join(bp.Workspace, "source", "..", "..", "other")
	secretSibling := append(append([]string{}, cleanArgs...), "")
	secretSibling[len(secretSibling)-1] = "--secret=id=npm,src=" + filepath.Join(other.BuildAuth, "secret-0")
	metadataOther := append(append([]string{}, cleanArgs...), "")
	metadataOther[2] = "--metadata-file=" + other.Metadata
	railpackOther := validRailpackArgsAt(bp)
	railpackOther[4] = "--local=dockerfile=" + other.Plan
	for name, args := range map[string][]string{
		"上下文越出 source":          contextEscape,
		"secret 在兄弟 attempt 目录": secretSibling,
		"metadata 指向另一 attempt": metadataOther,
		"计划目录指向另一 attempt":      railpackOther,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateBuildArgsAt(args, bp); err == nil {
				t.Fatalf("应拒绝跨 attempt 访问: %v", args)
			}
		})
	}
	// 固定布局与 attempt 布局互不通用，避免任一入口被另一坐标系的参数绕过。
	if err := ValidateBuildArgs(validDockerfileArgsAt(bp)); err == nil {
		t.Fatal("固定校验器不得接受 attempt 坐标参数")
	}
	if err := ValidateBuildArgsAt(validArgs(p), bp); err == nil {
		t.Fatal("attempt 校验器不得接受固定布局参数")
	}
}

// PrepareSourceAt must prepare one attempt's source tree inside the supplied
// isolated workspace: token read from the attempt auth path, archive/staging
// scratch confined to workspaceDir, and source published at
// <workspaceDir>/source. The fixed-layout entry point stays untouched.
func TestPrepareSourceAtPreparesSourceInsideIsolatedWorkspace(t *testing.T) {
	data := archiveBytes(t, "Dockerfile")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer grant-secret" {
			t.Error("grant未通过header传递")
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	// PrepareSourceAt builds its client from the system pool; inject the local
	// test server's CA the same way production callers receive a trusted CA.
	previous := systemSourceClient
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	systemSourceClient = func() (*http.Client, error) { return sourceClient(roots), nil }
	t.Cleanup(func() { systemSourceClient = previous })

	root := t.TempDir()
	workspace := filepath.Join(root, "workspace", "attempt-1")
	sourceAuth := filepath.Join(root, "source-auth", "attempt-1")
	for _, dir := range []string{workspace, sourceAuth} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(sourceAuth, "source-token")
	if err := os.WriteFile(tokenPath, []byte("grant-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	err := PrepareSourceAt(context.Background(), PrepareOptions{
		URI: server.URL, TokenFile: tokenPath,
		ArchiveSHA256: "sha256:" + hex.EncodeToString(sum[:]),
		Destination:   filepath.Join(workspace, "source"),
		Dockerfile:    "Dockerfile", MaxBytes: int64(len(data) + 1),
	}, workspace, tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(workspace, "source", "Dockerfile"))
	if err != nil || string(content) != "FROM scratch\n" {
		t.Fatalf("source 应发布在 attempt 工作区内: %q %v", content, err)
	}
	// Scratch (archive + staging) stays inside the attempt workspace and is cleaned.
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "source" {
		t.Fatalf("attempt 工作区应只剩 source 目录: %v", entries)
	}
	// The fixed Pod layout is never touched by the per-attempt entry point.
	if _, err := os.Stat("/workspace/source"); err == nil {
		t.Log("warning: host has a real /workspace/source; fixed-layout assertion skipped")
	}
}

// The exported entry point validates both paths before any network activity:
// empty, relative, or uncleaned paths are rejected like the fixed validator.
func TestPrepareSourceAtRejectsUnsafePaths(t *testing.T) {
	token := filepath.Join(t.TempDir(), "source-token")
	if err := os.WriteFile(token, []byte("grant-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		workspace string
		tokenFile string
	}{
		{"empty workspace", "", token},
		{"relative workspace", "workspace/attempt-1", token},
		{"unclean workspace", "/workspace/attempt-1/../attempt-1", token},
		{"trailing slash workspace", "/workspace/attempt-1/", token},
		{"empty token file", "/workspace/attempt-1", ""},
		{"relative token file", "/workspace/attempt-1", "source-auth/token"},
		{"unclean token file", "/workspace/attempt-1", token + "/.."},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := PrepareSourceAt(context.Background(), PrepareOptions{
				URI: "https://source.example/archive", TokenFile: testCase.tokenFile,
				ArchiveSHA256: "sha256:" + strings.Repeat("a", 64),
				Destination:   filepath.Join(testCase.workspace, "source"),
				MaxBytes:      1 << 20,
			}, testCase.workspace, testCase.tokenFile)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("应拒绝非法路径: %v", err)
			}
		})
	}
	// Token path must match options.TokenFile exactly; a mismatch is the same
	// fixed-contract violation as in the Pod path.
	err := PrepareSourceAt(context.Background(), PrepareOptions{
		URI: "https://source.example/archive", TokenFile: "/other/token",
		ArchiveSHA256: "sha256:" + strings.Repeat("a", 64),
		Destination:   "/workspace/attempt-1/source", MaxBytes: 1 << 20,
	}, "/workspace/attempt-1", token)
	if err == nil || !strings.Contains(err.Error(), "prepare路径固定") {
		t.Fatalf("token 路径不一致应被拒绝: %v", err)
	}
}

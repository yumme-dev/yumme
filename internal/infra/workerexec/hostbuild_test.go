package workerexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// 宿主构建的真实执行需要 root、/workspace 与节点级 BuildKit 守护，单元测试只覆盖
// 其中可隔离的部分：参数契约、密钥文件、日志切块与脱敏。

func hostTestTask(secrets ...kube.BuildSecret) kube.BuildTask {
	return kube.BuildTask{
		AttemptID:  testAttempt,
		Platform:   kube.Platform,
		ImageTag:   "registry.example.com/app:build-1",
		Dockerfile: "Dockerfile",
		Context:    ".",
		Secrets:    secrets,
	}
}

// 回归：宿主路径曾把密钥写成 /workspace/secrets/secret-N，被固定校验器拒绝，
// 导致配置了构建密钥的应用在宿主模式下无法构建。
func TestHostBuildArgsPassFixedValidator(t *testing.T) {
	secrets := []kube.BuildSecret{{ID: "npm", Value: []byte("npm-token")}, {ID: "pip_index", Value: []byte("pip-token")}}
	cases := map[string]kube.BuildTask{
		"无密钥":  hostTestTask(),
		"两个密钥": hostTestTask(secrets...),
	}
	withExtras := hostTestTask(secrets...)
	withExtras.Target = "release"
	withExtras.BuildArgs = map[string]string{"MODE": "literal; not-shell", "A_FIRST": "1"}
	withExtras.Context = "services/api"
	withExtras.Dockerfile = "services/api/build/Dockerfile"
	cases["目标阶段、构建参数与子目录上下文"] = withExtras

	for name, task := range cases {
		t.Run(name, func(t *testing.T) {
			args := hostBuildArgs(task)
			if err := buildrunner.ValidateBuildArgs(args); err != nil {
				t.Fatalf("宿主构建参数被固定校验器拒绝: %v\n%v", err, args)
			}
			var secretArgs []string
			for _, arg := range args {
				if strings.HasPrefix(arg, "--secret=") {
					secretArgs = append(secretArgs, arg)
				}
			}
			if len(secretArgs) != len(task.Secrets) {
				t.Fatalf("密钥参数数量不符: %v", secretArgs)
			}
			for i, arg := range secretArgs {
				want := "--secret=id=" + task.Secrets[i].ID + ",src=" + buildrunner.BuildAuthDir + "/secret-" + string(rune('0'+i))
				if arg != want {
					t.Fatalf("密钥参数 = %q，期望 %q", arg, want)
				}
			}
		})
	}
}

func TestWriteHostSecretsPrivateFilesAndCleanup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "build-auth")
	secrets := []kube.BuildSecret{{ID: "npm", Value: []byte("npm-token")}, {ID: "pip", Value: []byte("pip-token")}}

	// 上次异常退出可能残留旧文件：写入前必须整体清掉，旧密钥不能留在目录里。
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret-9"), []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := writeHostSecrets(dir, secrets); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("目录应为 0700: %v %v", info, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("应只含本次的两个密钥文件: %v %v", entries, err)
	}
	for i, secret := range secrets {
		path := filepath.Join(dir, "secret-"+string(rune('0'+i)))
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, secret.Value) {
			t.Fatalf("%s 内容不符: %q %v", path, data, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s 应为 0600: %v %v", path, info, err)
		}
	}

	// 本次没有密钥：清空残留内容；目录本身保留（容器化部署下是挂载点不可 unlink）。
	if err := writeHostSecrets(dir, nil); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("无密钥时目录本身应保留: %v", err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("无密钥时目录应已清空: %v %v", entries, err)
	}
}

// TestClearDirContentsKeepsMountPointDir 验证固定契约目录在容器化部署形态下
// （挂载点不可 unlink）的正确清理：内容清空、目录保留；目录不存在时无害返回。
func TestClearDirContentsKeepsMountPointDir(t *testing.T) {
	// 目录不存在：视为已清理。
	if err := clearDirContents(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatalf("目录不存在应返回 nil: %v", err)
	}

	// 模拟挂载点：目录已存在，内含文件与嵌套子目录。
	dir := filepath.Join(t.TempDir(), "build-auth")
	if err := os.MkdirAll(filepath.Join(dir, "nested", "deep"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret-0"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "deep", "arg-0"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := clearDirContents(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("挂载点目录本身必须保留: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("目录应已清空: %v %v", entries, err)
	}

	// 清空后再写：目录保留语义下 writeHostFiles 可正常复用同一目录，权限规则不变。
	if err := writeHostSecrets(dir, []kube.BuildSecret{{ID: "a", Value: []byte("v1")}}); err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("复用目录应只含本次文件: %v %v", entries, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "secret-0")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("复用目录内新文件应为 0600: %v %v", info, err)
	}
}

func TestHostLogWriterSplitsOversizedWrites(t *testing.T) {
	var chunks [][]byte
	writer := hostLogWriter{emit: func(content []byte) { chunks = append(chunks, append([]byte(nil), content...)) }}
	input := bytes.Repeat([]byte("0123456789"), (3*maxLogChunk+5)/10+1)
	input = input[:3*maxLogChunk+5]

	n, err := writer.Write(input)
	if err != nil || n != len(input) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	var joined []byte
	for _, chunk := range chunks {
		if len(chunk) == 0 || len(chunk) > maxLogChunk {
			t.Fatalf("块大小越界: %d", len(chunk))
		}
		joined = append(joined, chunk...)
	}
	if !bytes.Equal(joined, input) {
		t.Fatalf("切块后丢失或错位了字节: got %d want %d", len(joined), len(input))
	}
}

// 用生产同款的 dockerConfigJSON 构造凭据，覆盖 auth 的 base64 形态与解码后的密码。
func hostTestRegistryConfig(t *testing.T, password string) []byte {
	t.Helper()
	config, err := dockerConfigJSON(&platformv1.WorkerRegistryCredential{Origin: "https://registry.example.com:5000", Username: "robot", Password: []byte(password)})
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestHostBuildLogRedaction(t *testing.T) {
	const password = "registry-PASSWORD-123"
	task := hostTestTask(kube.BuildSecret{ID: "npm", Value: []byte("npm-TOKEN-456")})
	task.RegistryDockerConfig = hostTestRegistryConfig(t, password)
	basic := base64.StdEncoding.EncodeToString([]byte("robot:" + password))

	known, err := hostRedactionSecrets(task)
	if err != nil {
		t.Fatal(err)
	}
	// 秘密分布在日志的任意位置，且大于一个协议块：脱敏补回扣留尾部后单次输出会超过 maxLogChunk，
	// 此时不能被截断丢字节。
	filler := strings.Repeat("build log line\n", maxLogChunk/len("build log line\n")+10)
	input := filler + "login " + password + " and " + basic + "\n" + filler + "token=npm-TOKEN-456 end"

	want := strings.NewReplacer(password, "[REDACTED]", basic, "[REDACTED]", "npm-TOKEN-456", "[REDACTED]").Replace(input)

	// 7919 字节的不规则小块使秘密跨越写入边界；整段一次写入则让脱敏器单次输出远超 maxLogChunk，
	// 验证切块后既不超过协议上限也不丢字节。
	for _, blockSize := range []int{7919, len(input)} {
		var chunks [][]byte
		sink := hostLogWriter{emit: func(content []byte) { chunks = append(chunks, append([]byte(nil), content...)) }}
		writer := buildrunner.NewRedactingWriter(sink, known)
		for rest := []byte(input); len(rest) > 0; {
			n := min(len(rest), blockSize)
			if _, err := writer.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		var output []byte
		for _, chunk := range chunks {
			if len(chunk) > maxLogChunk {
				t.Fatalf("块大小 %d：块超过协议上限: %d", blockSize, len(chunk))
			}
			output = append(output, chunk...)
		}
		for _, leaked := range []string{password, basic, "npm-TOKEN-456"} {
			if bytes.Contains(output, []byte(leaked)) {
				t.Fatalf("块大小 %d：输出泄露了 %q", blockSize, leaked)
			}
		}
		if string(output) != want {
			t.Fatalf("块大小 %d：脱敏结果与期望不符（长度 got=%d want=%d）", blockSize, len(output), len(want))
		}
	}
}

func TestHostRedactionSecretsWithoutRegistryConfig(t *testing.T) {
	known, err := hostRedactionSecrets(hostTestTask(kube.BuildSecret{ID: "npm", Value: []byte("only-secret")}))
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 1 || string(known[0]) != "only-secret" {
		t.Fatalf("没有仓库凭据时只应脱敏构建密钥: %q", known)
	}
	// 仓库凭据形态不合规（含凭据 helper）必须失败关闭，不能带着未脱敏的日志继续构建。
	task := hostTestTask()
	task.RegistryDockerConfig = []byte(`{"auths":{},"credsStore":"evil"}`)
	if _, err := hostRedactionSecrets(task); err == nil {
		t.Fatal("凭据 helper 形态未被拒绝")
	}
}

// GIT 构建的方式自动选择：上下文根目录存在普通文件 Dockerfile 用 DOCKERFILE
// （路径相对源码根），否则交给 Railpack；目录形态的 Dockerfile 不算普通文件。
func TestDetectGitBuildMethod(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "services", "api"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "services", "api", "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	dockerfile, railpack := detectGitBuildMethod(root, "services/api")
	if railpack || dockerfile != filepath.FromSlash("services/api/Dockerfile") {
		t.Fatalf("子目录上下文应选择 DOCKERFILE: dockerfile=%q railpack=%v", dockerfile, railpack)
	}
	if _, railpack := detectGitBuildMethod(root, "."); !railpack {
		t.Fatal("上下文根目录没有 Dockerfile 应选择 RAILPACK")
	}
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	dockerfile, railpack = detectGitBuildMethod(root, ".")
	if railpack || dockerfile != "Dockerfile" {
		t.Fatalf("根上下文应选择 DOCKERFILE: dockerfile=%q railpack=%v", dockerfile, railpack)
	}
	if err := os.Remove(filepath.Join(root, "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "Dockerfile"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, railpack := detectGitBuildMethod(root, "."); !railpack {
		t.Fatal("目录形态的 Dockerfile 不能按 DOCKERFILE 构建")
	}
}

// hostBuildExecutor builds an executor wired for host-build tests with fake
// roots and a stub buildctl; returns the three roots for assertions.
func hostBuildExecutor(t *testing.T, buildCtl string, buildConcurrency int) (*Executor, string, string, string) {
	t.Helper()
	client := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(testNodeUID)}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNodeName, UID: types.UID(testNodeUID), Labels: map[string]string{"yumme.dev/build-node": "true"}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
	)
	adapter, err := kube.New(client, kube.Config{Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, BuildDeadline: time.Minute, StorageClass: "local-path", IngressClass: "traefik", Installed: kube.InstalledCapabilities{Build: true, Runtime: true, Ingress: true}})
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := filepath.Join(t.TempDir(), "workspace")
	sourceAuthRoot := filepath.Join(t.TempDir(), "source-auth")
	buildAuthRoot := filepath.Join(t.TempDir(), "build-auth")
	executor, err := NewExecutor(Options{
		Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)},
		BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, Generation: &stubGeneration{},
		BuildKitAddr: "tcp://127.0.0.1:1", HostBuildCtl: buildCtl,
		BuildConcurrency: buildConcurrency, BuildWorkspaceRoot: workspaceRoot, SourceAuthRoot: sourceAuthRoot, BuildAuthRoot: buildAuthRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	return executor, workspaceRoot, sourceAuthRoot, buildAuthRoot
}

// Regression: RECONCILE without a source grant must recover the digest from
// the attempt's trusted metadata file. The old code removed the metadata
// before checking, making every tokenless RECONCILE after a worker restart
// fail even though the build had completed.
func TestHostBuildReconcileRecoversMetadata(t *testing.T) {
	requireHostBuildFixture(t)
	executor, _, _, _ := hostBuildExecutor(t, "/bin/true", 0)
	dirName, err := attemptDirName(testAttempt)
	if err != nil {
		t.Fatal(err)
	}
	attemptWorkspace := filepath.Join(executor.options.BuildWorkspaceRoot, dirName)
	if err := os.MkdirAll(attemptWorkspace, 0o755); err != nil {
		t.Fatal(err)
	}
	digest := `{"containerimage.digest":"sha256:` + strings.Repeat("b", 64) + `"}`
	if err := os.WriteFile(filepath.Join(attemptWorkspace, "buildkit-metadata.json"), []byte(digest), 0o644); err != nil {
		t.Fatal(err)
	}
	command := &platformv1.WorkerBuildCommand{BuildId: "build-rec", AttemptId: testAttempt, WorkspaceId: testWorkspace, ApplicationId: testApplication, Action: "RECONCILE", StableJobName: kube.JobName(testAttempt), Repository: "registry.example/app", Tag: "build-1", Platform: kube.Platform}
	emitter := newRecordingEmitter()
	if err := executor.Build(context.Background(), command, false, emitter); err != nil {
		t.Fatalf("RECONCILE应从metadata恢复: %v", err)
	}
	events := emitter.buildEvents()
	if len(events) == 0 || events[len(events)-1].Kind != "SUCCEEDED" || events[len(events)-1].Digest != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("RECONCILE应上报携带digest的SUCCEEDED: %+v", events)
	}
}

// The startup orphan sweep removes leftover attempt-* directories under all
// three roots while keeping the roots themselves and unrelated files.
func TestSweepOrphanBuildDirs(t *testing.T) {
	executor, workspaceRoot, sourceAuthRoot, buildAuthRoot := hostBuildExecutor(t, "/bin/true", 0)
	for _, root := range []string{workspaceRoot, sourceAuthRoot, buildAuthRoot} {
		for _, name := range []string{"attempt-leftover", "attempt-stale"} {
			if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := executor.SweepOrphanBuildDirs(); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{workspaceRoot, sourceAuthRoot, buildAuthRoot} {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("根目录必须保留: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "keep.txt" {
			t.Fatalf("只应保留无关文件: %s %+v", root, entries)
		}
	}
}

// An expired command deadline fails the build at the worker before any
// buildctl run: Acquire and hostBuildRun both see the expired context.
func TestHostBuildDeadlineExpiredFailsFast(t *testing.T) {
	requireHostBuildFixture(t)
	executor, _, _, _ := hostBuildExecutor(t, "/bin/true", 0)
	command := &platformv1.WorkerBuildCommand{BuildId: "build-dl", AttemptId: testAttempt, WorkspaceId: testWorkspace, ApplicationId: testApplication, Action: "RUN", StableJobName: kube.JobName(testAttempt), Repository: "registry.example/app", Tag: "build-1", Platform: kube.Platform, DeadlineUnix: time.Now().Add(-time.Minute).Unix()}
	emitter := newRecordingEmitter()
	err := executor.Build(context.Background(), command, false, emitter)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("过期deadline应快速失败: %v", err)
	}
}

// TestBuildOutputObserver covers the buildctl output observer contract: bytes
// are forwarded verbatim, the first plain-progress push vertex fires PUSHING
// exactly once, user RUN output never triggers detection, and daemon
// disconnect markers survive chunk splits and missing trailing newlines.
func TestBuildOutputObserver(t *testing.T) {
	pushVertex := "#18 pushing layers"
	manifestVertex := "#19 pushing manifest 0.4s"
	realDisconnect := "error: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF"

	t.Run("verbatim forwarding and single PUSHING fire", func(t *testing.T) {
		var got bytes.Buffer
		pushes := 0
		observer := newBuildOutputObserver(&got, func() { pushes++ })
		// Split the vertex line across awkward chunk boundaries.
		for _, chunk := range []string{"step1 done\n", "#18 pus", "hing layers\n", manifestVertex, "\n"} {
			if _, err := observer.Write([]byte(chunk)); err != nil {
				t.Fatal(err)
			}
		}
		observer.Flush()
		if want := "step1 done\n" + pushVertex + "\n" + manifestVertex + "\n"; got.String() != want {
			t.Fatalf("observer must forward bytes verbatim: got %q want %q", got.String(), want)
		}
		if pushes != 1 {
			t.Fatalf("PUSHING must fire exactly once (both push and manifest vertices seen), got %d", pushes)
		}
		if observer.DaemonDisconnected() {
			t.Fatal("normal push output must not flag a daemon disconnect")
		}
	})

	t.Run("CRLF boundaries and trailing partial line via Flush", func(t *testing.T) {
		pushes := 0
		observer := newBuildOutputObserver(&bytes.Buffer{}, func() { pushes++ })
		if _, err := observer.Write([]byte("building step\n")); err != nil {
			t.Fatal(err)
		}
		if pushes != 0 {
			t.Fatalf("non-push lines must not fire PUSHING, got %d", pushes)
		}
		// A vertex line without any trailing newline is only detected by Flush.
		if _, err := observer.Write([]byte("#21 pushing layers")); err != nil {
			t.Fatal(err)
		}
		if pushes != 0 {
			t.Fatalf("partial line must not fire PUSHING before Flush, got %d", pushes)
		}
		observer.Flush()
		if pushes != 1 {
			t.Fatalf("Flush must fire PUSHING for the trailing partial line, got %d", pushes)
		}
		// Later vertices stay silent: onPushing fires at most once per build.
		if _, err := observer.Write([]byte("#20 pushing manifest 1.2s\r\n")); err != nil {
			t.Fatal(err)
		}
		observer.Flush()
		if pushes != 1 {
			t.Fatalf("PUSHING must fire at most once even across Flush, got %d", pushes)
		}
	})

	t.Run("user RUN output never triggers PUSHING or disconnect", func(t *testing.T) {
		pushes := 0
		observer := newBuildOutputObserver(&bytes.Buffer{}, func() { pushes++ })
		input := "#25 0.42 pushing layers\n#25 0.42 rpc error: code = Unavailable\n#25 0.43 error reading from server: EOF\n"
		if _, err := observer.Write([]byte(input)); err != nil {
			t.Fatal(err)
		}
		observer.Flush()
		if pushes != 0 {
			t.Fatalf("RUN output carrying a timestamp must not fire PUSHING, got %d", pushes)
		}
		if observer.DaemonDisconnected() {
			t.Fatal("vertex RUN output echoing disconnect text must not flag a disconnect")
		}
	})

	t.Run("disconnect markers across chunk boundaries", func(t *testing.T) {
		for name, line := range map[string]string{
			"unavailable": realDisconnect,
			"eof":         "error reading from server: EOF",
			"transport":   "rpc error: code = Internal desc = transport is closing",
			"whitespace":  "  " + realDisconnect + "  ",
		} {
			t.Run(name, func(t *testing.T) {
				observer := newBuildOutputObserver(&bytes.Buffer{}, nil)
				// Split mid-line so the marker spans two Writes.
				half := len(line) / 2
				if _, err := observer.Write([]byte(line[:half])); err != nil {
					t.Fatal(err)
				}
				if observer.DaemonDisconnected() {
					t.Fatalf("partial line %q must not flag a disconnect before its line boundary", line[:half])
				}
				if _, err := observer.Write([]byte(line[half:] + "\n")); err != nil {
					t.Fatal(err)
				}
				if !observer.DaemonDisconnected() {
					t.Fatalf("line %q must flag a daemon disconnect", line)
				}
			})
		}
	})

	t.Run("oversized line stays bounded and later vertices still fire", func(t *testing.T) {
		var got bytes.Buffer
		pushes := 0
		observer := newBuildOutputObserver(&got, func() { pushes++ })
		oversized := strings.Repeat("x", maxObservedLineBytes+1024)
		if _, err := observer.Write([]byte(oversized)); err != nil {
			t.Fatal(err)
		}
		if _, err := observer.Write([]byte("\n" + pushVertex + "\n")); err != nil {
			t.Fatal(err)
		}
		observer.Flush()
		if pushes != 1 {
			t.Fatalf("push vertex after an oversized line must still fire PUSHING, got %d", pushes)
		}
		if !strings.HasPrefix(got.String(), oversized) {
			t.Fatal("oversized bytes must still be forwarded verbatim")
		}
	})

	t.Run("nil onPushing callback does not panic", func(t *testing.T) {
		var got bytes.Buffer
		observer := newBuildOutputObserver(&got, nil)
		// Both a newline-terminated push vertex and a partial one flushed on exit must stay safe with no callback.
		input := pushVertex + "\n" + manifestVertex
		if _, err := observer.Write([]byte(input)); err != nil {
			t.Fatal(err)
		}
		observer.Flush()
		if got.String() != input {
			t.Fatalf("observer must forward bytes verbatim: got %q want %q", got.String(), input)
		}
	})
}

// fakeStageBuildctlScript writes a POSIX buildctl replacement that prints the
// given literal lines on stdout, writes a valid digest metadata file when it
// exits successfully, and exits with exitCode. It drives the host-build
// event-sequence tests without a real BuildKit daemon.
func fakeStageBuildctlScript(t *testing.T, lines string, exitCode int) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
meta=""
for arg in "$@"; do
  case "$arg" in
    --metadata-file=*) meta="${arg#--metadata-file=}" ;;
  esac
done
cat <<'BUILDCTL-OUTPUT'
%s
BUILDCTL-OUTPUT
if [ -n "$meta" ] && [ %d -eq 0 ]; then
  mkdir -p "$(dirname "$meta")"
  printf '{"containerimage.digest":"sha256:%s"}' > "$meta"
fi
exit %d
`, lines, exitCode, strings.Repeat("a", 64), exitCode)
	dir := t.TempDir()
	path := filepath.Join(dir, "buildctl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// runFakeBuildctlHostBuild drives one full GIT host build through
// executor.Build against a fake buildctl, mirroring the concurrent-test
// fixture: a real git clone over loopback HTTP followed by the stubbed
// buildctl run, so no source-grant HTTP mock is needed.
func runFakeBuildctlHostBuild(t *testing.T, executor *Executor, attempt, action string) *recordingEmitter {
	t.Helper()
	server := hostBuildFixtureRepo(t)
	command := &platformv1.WorkerBuildCommand{
		BuildId: "build-" + attempt, AttemptId: attempt, WorkspaceId: testWorkspace, ApplicationId: testApplication,
		NodeId: "node-1", WorkerId: "worker-1", Action: action, StableJobName: kube.JobName(attempt),
		Repository: "registry.example/app", Tag: "build-1", Platform: kube.Platform, ContextPath: ".",
		GitSource: &platformv1.WorkerGitSource{RepoUrl: server.URL + "/repo.git", Branch: "main"},
	}
	emitter := newRecordingEmitter()
	if err := executor.Build(context.Background(), command, false, emitter); err != nil {
		t.Fatalf("host build %s failed: %v", attempt, err)
	}
	return emitter
}

// hostBuildEventKinds renders the recorded event sequence with STAGE values
// folded in, so event-order assertions stay readable.
func hostBuildEventKinds(events []*platformv1.WorkerBuildEvent) []string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kind := event.Kind
		if kind == "STAGE" {
			kind = "STAGE(" + event.Stage + ")"
		}
		kinds = append(kinds, kind)
	}
	return kinds
}

// A successful Dockerfile host build must report BUILDING before buildctl
// starts and PUSHING when the first plain-progress push vertex appears; the
// Dockerfile path previously skipped both and stayed on PREPARING_SOURCE.
func TestHostBuildDockerfileEmitsBuildingAndPushingStages(t *testing.T) {
	requireHostBuildFixture(t)
	buildCtl := fakeStageBuildctlScript(t, "#18 pushing layers\n#18 pushing manifest 0.4s\n", 0)
	executor, _, _, _ := hostBuildExecutor(t, buildCtl, 0)
	emitter := runFakeBuildctlHostBuild(t, executor, "attempt-stages-ok", "RUN")
	events := emitter.buildEvents()
	want := []string{"ACCEPTED", "STAGE(BUILDING)", "STAGE(PUSHING)", "SUCCEEDED"}
	if got := hostBuildEventKinds(events); !slices.Equal(got, want) {
		t.Fatalf("event sequence mismatch: got %v want %v", got, want)
	}
	if events[len(events)-1].Digest == "" {
		t.Fatalf("SUCCEEDED must carry the trusted digest: %+v", events[len(events)-1])
	}
}

// A normal compile failure stays on BUILDING and reports BUILD_EXEC_FAILED:
// the attempt must never be left stuck on PREPARING_SOURCE.
func TestHostBuildDockerfileFailureStaysInBuildingStage(t *testing.T) {
	requireHostBuildFixture(t)
	buildCtl := fakeStageBuildctlScript(t, "#5 1.2 ERROR: failed to solve: process \"/bin/sh -c exit 1\" did not complete successfully: exit code: 1\n", 1)
	executor, _, _, _ := hostBuildExecutor(t, buildCtl, 0)
	emitter := runFakeBuildctlHostBuild(t, executor, "attempt-stages-fail", "RUN")
	events := emitter.buildEvents()
	want := []string{"ACCEPTED", "STAGE(BUILDING)", "FAILED"}
	if got := hostBuildEventKinds(events); !slices.Equal(got, want) {
		t.Fatalf("event sequence mismatch (attempt must leave PREPARING_SOURCE): got %v want %v", got, want)
	}
	if events[len(events)-1].ErrorCode != "BUILD_EXEC_FAILED" {
		t.Fatalf("normal build failure must report BUILD_EXEC_FAILED: %+v", events[len(events)-1])
	}
}

// When buildctl dies after a BuildKit daemon gRPC disconnect, the build fails
// with BUILDKIT_DISCONNECTED and the build log carries the actionable Chinese
// diagnostic hint written before the redactor closes.
func TestHostBuildDockerfileDisconnectEmitsBuildKitDisconnectedAndHint(t *testing.T) {
	requireHostBuildFixture(t)
	buildCtl := fakeStageBuildctlScript(t, "error: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF\n", 1)
	executor, _, _, _ := hostBuildExecutor(t, buildCtl, 0)
	emitter := runFakeBuildctlHostBuild(t, executor, "attempt-stages-disc", "RUN")
	events := emitter.buildEvents()
	want := []string{"ACCEPTED", "STAGE(BUILDING)", "FAILED"}
	if got := hostBuildEventKinds(events); !slices.Equal(got, want) {
		t.Fatalf("event sequence mismatch: got %v want %v", got, want)
	}
	if events[len(events)-1].ErrorCode != "BUILDKIT_DISCONNECTED" {
		t.Fatalf("daemon disconnect must report BUILDKIT_DISCONNECTED: %+v", events[len(events)-1])
	}
	var logs strings.Builder
	for _, log := range emitter.buildLogs() {
		logs.Write(log.Content)
	}
	for _, hint := range []string{"BuildKit 连接中断", "OOMKilled"} {
		if !strings.Contains(logs.String(), hint) {
			t.Fatalf("build logs must contain the diagnostic hint %q: %q", hint, logs.String())
		}
	}
}

// RECONCILE replays run through buildctl but must stay silent on STAGE
// events: the control plane validates monotonic stage progression and a late
// replay could regress it.
func TestHostBuildReconcileDoesNotEmitStageEvents(t *testing.T) {
	requireHostBuildFixture(t)
	buildCtl := fakeStageBuildctlScript(t, "#18 pushing layers\n#18 pushing manifest 0.4s\n", 0)
	executor, _, _, _ := hostBuildExecutor(t, buildCtl, 0)
	emitter := runFakeBuildctlHostBuild(t, executor, "attempt-stages-reconcile", "RECONCILE")
	events := emitter.buildEvents()
	for _, event := range events {
		if event.Kind == "STAGE" {
			t.Fatalf("RECONCILE must not emit STAGE events: %+v", events)
		}
	}
	if len(events) != 1 || events[0].Kind != "SUCCEEDED" {
		t.Fatalf("RECONCILE replay should only report SUCCEEDED: %+v", events)
	}
}

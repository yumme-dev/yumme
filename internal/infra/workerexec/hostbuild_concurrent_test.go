package workerexec

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// Concurrent host builds: the fake buildctl proves two runHostBuild executions
// overlap in time and each sees only its own attempt workspace.

// requireHostBuildFixture skips when the POSIX shell and git binaries the
// fixture drives are unavailable.
func requireHostBuildFixture(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("host build fixtures need a POSIX shell")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
}

// hostBuildFixtureRepo creates a bare repository whose main branch carries a
// Dockerfile at the root, served over the git smart HTTP protocol via
// `git http-backend` (plain HTTP on the loopback interface).
func hostBuildFixtureRepo(t *testing.T) *httptest.Server {
	t.Helper()
	root := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	runGitFixture := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, stderr.String())
		}
	}
	work := filepath.Join(root, "work")
	bare := filepath.Join(root, "repo.git")
	runGitFixture(root, "init", "-b", "main", "-q", work)
	if err := os.WriteFile(filepath.Join(work, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitFixture(work, "add", "Dockerfile")
	runGitFixture(work, "commit", "-q", "-m", "dockerfile")
	runGitFixture(root, "init", "-b", "main", "--bare", "-q", bare)
	runGitFixture(work, "push", "-q", bare, "main")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cgiEnv := append(append([]string{}, env...),
			"GIT_PROJECT_ROOT="+root,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO="+r.URL.Path,
			"REQUEST_METHOD="+r.Method,
			"QUERY_STRING="+r.URL.RawQuery,
			"REMOTE_ADDR="+r.RemoteAddr,
			"GIT_PROTOCOL="+r.Header.Get("Git-Protocol"),
		)
		if r.Header.Get("Content-Type") != "" {
			cgiEnv = append(cgiEnv, "CONTENT_TYPE="+r.Header.Get("Content-Type"))
		}
		if r.ContentLength >= 0 {
			cgiEnv = append(cgiEnv, "CONTENT_LENGTH="+strconv.FormatInt(r.ContentLength, 10))
		}
		cmd := exec.Command("git", "http-backend")
		cmd.Env = cgiEnv
		cmd.Stdin = r.Body
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Logf("http-backend: %v: %s", err, stderr.String())
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out := stdout.Bytes()
		sep, sepLen := bytes.Index(out, []byte("\r\n\r\n")), 4
		if sep == -1 {
			sep, sepLen = bytes.Index(out, []byte("\n\n")), 2
		}
		if sep == -1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		statusWritten := false
		for _, line := range bytes.Split(out[:sep], []byte("\n")) {
			key, value, ok := bytes.Cut(line, []byte(":"))
			if !ok {
				continue
			}
			name, val := strings.TrimSpace(string(key)), strings.TrimSpace(string(value))
			if strings.EqualFold(name, "Status") {
				fields := strings.Fields(val)
				if len(fields) > 0 {
					if code, err := strconv.Atoi(fields[0]); err == nil {
						w.WriteHeader(code)
					} else {
						w.WriteHeader(http.StatusInternalServerError)
					}
					statusWritten = true
				}
				continue
			}
			w.Header().Set(name, val)
		}
		if !statusWritten {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(out[sep+sepLen:])
	}))
	t.Cleanup(server.Close)
	return server
}

// fakeBuildctlScript writes a POSIX buildctl replacement: it records the start
// of the build, verifies the build context holds the attempt's own Dockerfile
// (source isolation), sleeps long enough for a concurrent build to start,
// writes a valid digest metadata file, and records the end.
func fakeBuildctlScript(t *testing.T, eventsPath string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
events=%q
meta=""
context=""
output=""
for arg in "$@"; do
  case "$arg" in
    --metadata-file=*) meta="${arg#--metadata-file=}" ;;
    --local=context=*) context="${arg#--local=context=}" ;;
    --output=*) output="${arg#--output=}" ;;
  esac
done
if [ -z "$meta" ] || [ -z "$context" ]; then
  printf 'MISSING-ARGS\n' >> "$events"
  exit 4
fi
attempt=$(basename "$(dirname "$meta")")
printf 'start %%s %%s\n' "$attempt" "$output" >> "$events"
if [ ! -f "$context/Dockerfile" ]; then
  printf 'missing-source %%s\n' "$context" >> "$events"
  exit 3
fi
sleep 0.5
mkdir -p "$(dirname "$meta")"
printf '{"containerimage.digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}' > "$meta"
printf 'end %%s\n' "$attempt" >> "$events"
exit 0
`, eventsPath)
	dir := t.TempDir()
	path := filepath.Join(dir, "buildctl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// buildResult carries one concurrent build's emitter and terminal error
// through its own channel so goroutines never write shared test state.
type buildResult struct {
	emitter *recordingEmitter
	err     error
}

// The decisive concurrency proof: with --build-concurrency=2, two host builds
// for different applications run buildctl SIMULTANEOUSLY in disjoint attempt
// directories, both succeed with their own digest, and every per-attempt
// directory is cleaned up without touching sibling attempts.
func TestHostBuildRunsTwoBuildsConcurrentlyInIsolatedAttempts(t *testing.T) {
	requireHostBuildFixture(t)
	server := hostBuildFixtureRepo(t)

	workspaceRoot := filepath.Join(t.TempDir(), "workspace")
	sourceAuthRoot := filepath.Join(t.TempDir(), "source-auth")
	buildAuthRoot := filepath.Join(t.TempDir(), "build-auth")
	eventsPath := filepath.Join(t.TempDir(), "events.log")
	buildCtl := fakeBuildctlScript(t, eventsPath)
	// In production the three roots are mount points that always exist
	// (emptyDir volumes); pre-create them so the cleanup assertion can read
	// them unconditionally even when a build writes no secret files.
	for _, root := range []string{workspaceRoot, sourceAuthRoot, buildAuthRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	client := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(testNodeUID)}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNodeName, UID: types.UID(testNodeUID), Labels: map[string]string{"yumme.dev/build-node": "true"}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
	)
	adapter, err := kube.New(client, kube.Config{Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)}, BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, BuildDeadline: time.Minute, StorageClass: "local-path", IngressClass: "traefik", Installed: kube.InstalledCapabilities{Build: true, Runtime: true, Ingress: true}})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := NewExecutor(Options{
		Adapter: adapter, Client: client, Node: kube.NodeTarget{Name: testNodeName, UID: types.UID(testNodeUID)},
		BuildNamespace: testBuildNamespace, RuntimeNamespace: testRuntimeNamespace, Generation: &stubGeneration{},
		BuildKitAddr: "tcp://127.0.0.1:1", HostBuildCtl: buildCtl,
		BuildConcurrency: 2, BuildWorkspaceRoot: workspaceRoot, SourceAuthRoot: sourceAuthRoot, BuildAuthRoot: buildAuthRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The heartbeat refreshes the pool before reporting capacity; mirror that
	// wiring here and assert the two fallback slots.
	executor.RefreshBuildPool(context.Background())
	if capacity := executor.ReportedBuildCapacity(); capacity != 2 {
		t.Fatalf("--build-concurrency=2 应回退为 2 个槽位，实际 %d", capacity)
	}

	runBuild := func(attempt, application string) <-chan buildResult {
		command := &platformv1.WorkerBuildCommand{
			BuildId: "build-" + attempt, AttemptId: attempt, WorkspaceId: testWorkspace, ApplicationId: application,
			NodeId: "node-1", WorkerId: "worker-1", Action: "RUN", StableJobName: kube.JobName(attempt),
			Repository: "registry.example/app", Tag: "build-1", Platform: kube.Platform, ContextPath: ".",
			GitSource: &platformv1.WorkerGitSource{RepoUrl: server.URL + "/repo.git", Branch: "main"},
		}
		out := make(chan buildResult, 1)
		go func() {
			emitter := newRecordingEmitter()
			out <- buildResult{emitter: emitter, err: executor.Build(context.Background(), command, false, emitter)}
		}()
		return out
	}
	// Launch both builds up front so they contend for the two pool slots
	// simultaneously; collect results through per-build channels (no shared
	// slice writes).
	first, second := runBuild("attempt-conc-1", "app-conc-1"), runBuild("attempt-conc-2", "app-conc-2")
	r1, r2 := <-first, <-second
	results := []buildResult{r1, r2}
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("并发构建 %d 失败: %v", i+1, result.err)
		}
	}
	for i, result := range results {
		events := result.emitter.buildEvents()
		if len(events) < 2 || events[0].Kind != "ACCEPTED" {
			t.Fatalf("构建 %d 缺少 ACCEPTED: %+v", i+1, events)
		}
		// The Dockerfile path must report BUILDING before the terminal event
		// (it previously skipped the stage entirely); the fake buildctl prints
		// no push vertices, so PUSHING must never appear.
		foundBuilding := false
		for _, event := range events {
			if event.Kind != "STAGE" {
				continue
			}
			if event.Stage == "BUILDING" {
				foundBuilding = true
			}
			if event.Stage == "PUSHING" {
				t.Fatalf("构建 %d 不应出现 PUSHING（fake buildctl 无推送顶点）: %+v", i+1, events)
			}
		}
		if !foundBuilding {
			t.Fatalf("构建 %d 缺少 STAGE(BUILDING): %+v", i+1, events)
		}
		terminal := events[len(events)-1]
		if terminal.Kind != "SUCCEEDED" || terminal.Digest == "" {
			t.Fatalf("构建 %d 应成功并携带 digest: %+v", i+1, terminal)
		}
		if len(terminal.GitCommitSha) < 7 {
			t.Fatalf("构建 %d 终态事件应携带解析后的 GitCommitSha: %+v", i+1, terminal)
		}
	}

	// Overlap proof: both "start" records precede the first "end". A serialized
	// execution would interleave as start/end/start/end.
	data, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 {
		t.Fatalf("事件序列应恰好 4 条（两次 start/end）: %v", lines)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "start ") {
			short := results[0].emitter.buildEvents()[len(results[0].emitter.buildEvents())-1].GitCommitSha[:7]
			if !strings.Contains(line, "main-"+short+"-build-") {
				t.Fatalf("buildctl --output 应携带分支与短提交标签: %q", line)
			}
		}
	}
	secondStart, firstEnd := -1, -1
	for i, line := range lines {
		if strings.HasPrefix(line, "start ") && secondStart == -1 && firstEnd == -1 && i >= 1 {
			secondStart = i
			continue
		}
	}
	startCount, endCount := 0, 0
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "start "):
			startCount++
			if startCount == 2 {
				secondStart = i
			}
		case strings.HasPrefix(line, "end "):
			if endCount == 0 {
				firstEnd = i
			}
			endCount++
		case strings.HasPrefix(line, "missing-source"), strings.HasPrefix(line, "MISSING-ARGS"):
			t.Fatalf("构建脚本报告隔离失败: %s", line)
		}
	}
	if startCount != 2 || endCount != 2 {
		t.Fatalf("应有两次 start/end: %v", lines)
	}
	if secondStart == -1 || firstEnd == -1 || secondStart > firstEnd {
		t.Fatalf("两次构建未并发执行（start2=%d end1=%d）: %v", secondStart, firstEnd, lines)
	}
	// Each attempt must appear exactly once as a start and once as an end.
	starts, ends := map[string]int{}, map[string]int{}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			t.Fatalf("事件条目异常: %s", line)
		}
		kind, attempt := fields[0], fields[1]
		switch kind {
		case "start":
			starts[attempt]++
		case "end":
			ends[attempt]++
		}
	}
	for _, attempt := range []string{"attempt-attempt-conc-1", "attempt-attempt-conc-2"} {
		if starts[attempt] != 1 || ends[attempt] != 1 {
			t.Fatalf("attempt %s 应恰好一次 start 一次 end: %v", attempt, lines)
		}
	}

	// Per-attempt directories are fully cleaned; the shared roots remain.
	for _, root := range []string{workspaceRoot, sourceAuthRoot, buildAuthRoot} {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("根目录 %s 应存在: %v", root, err)
		}
		if len(entries) != 0 {
			t.Fatalf("attempt 目录应清理干净 %s: %v", root, entries)
		}
	}
}

// The attempt directory name is sanitized: hostile attempt IDs can never
// escape the shared roots concurrent builds live under.
func TestAttemptDirNameRejectsUnsafeIDs(t *testing.T) {
	for id, want := range map[string]string{
		"attempt-1":     "attempt-attempt-1",
		"ABC-123_x.9":   "attempt-ABC-123_x.9",
		"  spaced-id  ": "attempt-spaced-id",
	} {
		name, err := attemptDirName(id)
		if err != nil || name != want {
			t.Fatalf("attemptDirName(%q) = %q, %v；期望 %q", id, name, err, want)
		}
	}
	for _, id := range []string{"", "../escape", "a/b", "a\\b", "..", ".", "a..b", "with space", "换行\nid", strings.Repeat("x", 129)} {
		if name, err := attemptDirName(id); err == nil {
			t.Fatalf("应拒绝 attempt 标识 %q，实际 %q", id, name)
		}
	}
}

package clientcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestDirectoryDeployDryRunAndBuildOnly(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-deploy")
	var uploads, builds, releases, mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-deploy" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		var method protoreflect.MethodDescriptor
		if !strings.HasPrefix(r.URL.Path, "/transfer/") {
			methodName := strings.Replace(strings.TrimPrefix(r.URL.Path, "/api/"), "/", ".", 1)
			desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(methodName))
			if err != nil {
				t.Errorf("未知 RPC %s", methodName)
				http.NotFound(w, r)
				return
			}
			method = desc.(protoreflect.MethodDescriptor)
			req := dynamicpb.NewMessage(method.Input())
			payload, _ := io.ReadAll(r.Body)
			if err := proto.Unmarshal(payload, req); err != nil {
				t.Errorf("解码 RPC %s: %v", methodName, err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			js, _ := protojson.Marshal(req)
			_ = json.Unmarshal(js, &body)
		}
		respond := func(js string) {
			msg := dynamicpb.NewMessage(method.Output())
			if err := protojson.Unmarshal([]byte(js), msg); err != nil {
				t.Errorf("编码 RPC %s: %v", method.Name(), err)
				http.Error(w, "bad response", http.StatusInternalServerError)
				return
			}
			payload, _ := proto.Marshal(msg)
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write(payload)
		}
		switch filepath.Base(r.URL.Path) {
		case "GetWorkspace":
			if body["slug"] != "team" {
				t.Errorf("空间参数 = %v", body)
			}
			respond(`{"workspace":{"id":"w1","slug":"team"}}`)
		case "GetApplication":
			if body["workspaceId"] != "w1" || body["applicationName"] != "app" {
				t.Errorf("应用参数 = %v", body)
			}
			respond(`{"application":{"id":"a1","workspaceId":"w1","name":"app"}}`)
		case "GetBuildConfig":
			if body["workspaceId"] != "w1" || body["applicationId"] != "a1" {
				t.Errorf("目录关联没有解析为资源 ID：%v", body)
			}
			respond(`{"revision":"2","config":{"context":"service","dockerfile":"service/Build.Dockerfile"}}`)
		case "ResolveExecution":
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","imageRepository":"registry.test/w1-a1","ready":true}}`)
		case "CreateSourceUpload":
			uploads.Add(1)
			if body["dockerfile"] != "Build.Dockerfile" {
				t.Errorf("已打包路径未归一到上下文根：%v", body)
			}
			respond(`{"upload":{"id":"up1"},"transferPath":"/transfer/up1"}`)
		case "up1":
			n, _ := io.Copy(io.Discard, r.Body)
			if r.Method != "PUT" || n == 0 {
				t.Error("缺少归档")
			}
			w.WriteHeader(http.StatusNoContent)
		case "CompleteSourceUpload":
			respond(`{"snapshot":{"id":"src1","dockerfile":"Build.Dockerfile"}}`)
		case "GetRuntimeConfig":
			if mode.Load() == 0 {
				respond(`{"config":{"revision":"0","confirmed":false}}`)
				return
			}
			respond(`{"config":{"revision":"9","confirmed":true}}`)
		case "GetRuntimeStatus":
			if body["workspaceId"] != "w1" || body["applicationId"] != "a1" {
				t.Errorf("运行状态目标错误：%v", body)
			}
			respond(`{"status":{"generation":"6","servingReleaseId":"previous-release"}}`)
		case "GetRuntimeLogs":
			if body["workspaceId"] != "w1" || body["applicationId"] != "a1" {
				t.Errorf("运行日志目标错误：%v", body)
			}
			if body["sinceTime"] != nil && body["sinceTime"] != "" {
				// 2026-12-25T12:00:01Z log-2\n
				respond(`{"content":"MjAyNi0xMi0yNVQxMjowMDowMVogbG9nLTIK","podName":"app-default-0"}`)
			} else {
				// 2026-12-25T12:00:00Z log-1\n
				respond(`{"content":"MjAyNi0xMi0yNVQxMjowMDowMFogbG9nLTEK","podName":"app-default-0"}`)
			}
		case "ReadBuildLogs":
			if body["workspaceId"] != "w1" || body["applicationId"] != "a1" || body["buildId"] != "b1" {
				t.Errorf("构建日志目标错误：%v", body)
			}
			respond(`{"complete":true}`)
		case "GetRuntimeMetrics":
			if body["workspaceId"] != "w1" || body["applicationId"] != "a1" || body["since"] != "2026-11-25T00:00:00Z" {
				t.Errorf("监控查询参数错误：%v", body)
			}
			respond(`{"samples":[{"id":"sample-1","cpuNanoCores":"300"}]}`)
		case "PreviewBuild", "CreateBuild":
			input, _ := body["input"].(map[string]any)
			overrides, _ := input["overrides"].(map[string]any)
			if input["sourceSnapshotId"] != "src1" || input["expectedPolicyRevision"] != "8" || overrides["context"] != "." || overrides["dockerfile"] != "Build.Dockerfile" {
				t.Errorf("构建未按快照和策略冻结：%v", input)
			}
			if mode.Load() == 1 {
				if input["autoDeploy"] != true || input["runtimeConfigRevision"] != "9" || input["expectedServingRelease"] != "previous-release" || input["expectedRuntimeGeneration"] != "6" {
					t.Errorf("异步发布未绑定运行版本：%v", input)
				}
			} else if input["autoDeploy"] == true {
				t.Errorf("意外发起后台发布：%v", input)
			}
			if filepath.Base(r.URL.Path) == "PreviewBuild" {
				respond(`{"preview":{"execution":{"policyRevision":"8","ready":true}}}`)
			} else {
				builds.Add(1)
				if mode.Load() == 1 {
					respond(`{"build":{"id":"b1","state":"QUEUED","autoDeploy":true}}`)
				} else {
					respond(`{"build":{"id":"b1","state":"SUCCEEDED","artifact":{"id":"img1","state":"VERIFIED"}}}`)
				}
			}
		case "CreateDeployment":
			releases.Add(1)
			expected, _ := body["expected"].(map[string]any)
			if mode.Load() != 2 || expected["configRevision"] != "9" || expected["servingReleaseId"] != "previous-release" || expected["generation"] != "6" || body["artifactId"] != "img1" || body["idempotencyKey"] == "" {
				t.Errorf("发布未绑定构建开始前的运行事实：%v", body)
			}
			respond(`{"deployment":{"operation":{"id":"op1","state":"QUEUED"}}}`)
		case "GetDeployment":
			respond(`{"deployment":{"release":{"id":"rel1","domains":["app.example.com"]},"operation":{"id":"op1","state":"SUCCEEDED"}}}`)
		default:
			t.Errorf("请求了不相关接口 %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	project := t.TempDir()
	t.Chdir(project)
	if err := os.Mkdir("service", 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"service/Build.Dockerfile": "FROM scratch\n", "service/data.txt": "data", "outside.txt": "outside"} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()
	dir := configDir(t)
	if _, _, err := runCLI(ctx, dir, server.URL, "use", "team/app"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, ".yumme")); !os.IsNotExist(err) {
		t.Fatalf("目录关联写入了项目：%v", err)
	}
	for _, args := range [][]string{{"deploy", "--dry-run"}, {"deploy"}} {
		_, _, err := runCLI(ctx, dir, server.URL, args...)
		if ExitCode(err) != 6 || !strings.Contains(err.Error(), "RUNTIME_CONFIG_UNCONFIRMED") || !strings.Contains(err.Error(), "保存并确认配置") || uploads.Load() != 0 {
			t.Fatalf("missing runtime config guidance before upload: %v", err)
		}
	}
	out, _, err := runCLI(ctx, dir, server.URL, "deploy", ".", "--dry-run", "--build-only", "--output", "json")
	if err != nil || !strings.Contains(out, "Build.Dockerfile") || !strings.Contains(out, "data.txt") || strings.Contains(out, "outside.txt") || uploads.Load() != 0 {
		t.Fatalf("预览错误：%s, %v，上传数 %d", out, err, uploads.Load())
	}
	out, _, err = runCLI(ctx, dir, server.URL, "deploy", project, "--build-only")
	if err != nil || !strings.Contains(out, "VERIFIED") || uploads.Load() != 1 || builds.Load() != 1 || releases.Load() != 0 {
		t.Fatalf("只构建流程错误：%s, %v，上传 %d 构建 %d 发布 %d", out, err, uploads.Load(), builds.Load(), releases.Load())
	}
	mode.Store(1)
	out, _, err = runCLI(ctx, dir, server.URL, "deploy", "--no-wait")
	if err != nil || !strings.Contains(out, "QUEUED") || releases.Load() != 0 {
		t.Fatalf("后台受理返回错误：%s, %v", out, err)
	}
	mode.Store(2)
	out, _, err = runCLI(ctx, dir, server.URL, "deploy")
	if err != nil || !strings.Contains(out, "SUCCEEDED") || !strings.Contains(out, "app.example.com") || releases.Load() != 1 {
		t.Fatalf("等待真实发布结果错误：%s, %v，发布数 %d", out, err, releases.Load())
	}
	out, _, err = runCLI(ctx, dir, server.URL, "status", "--output", "json")
	if err != nil || !strings.Contains(out, "previous-release") {
		t.Fatalf("目录运行状态：%s, %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "logs", "--build", "b1", "--follow")
	if err != nil || !strings.Contains(out, "complete") {
		t.Fatalf("目录构建日志：%s, %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, "metrics", "--since", "2026-11-25T00:00:00Z")
	if err != nil || !strings.Contains(out, "sample-1") {
		t.Fatalf("目录运行指标：%s, %v", out, err)
	}
	logCtx, stopLogs := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer stopLogs()
	out, _, err = runCLI(logCtx, dir, server.URL, "logs", "--follow")
	if err == nil || strings.Count(out, "log-1") != 1 || strings.Count(out, "log-2") != 1 {
		t.Fatalf("运行日志没有按 sinceTime 轮询续读：%s, %v", out, err)
	}
}

// rpcFixture decodes a raw proto RPC request received by a test fake server
// and returns the method base name, the decoded request fields and a respond
// function that writes a protojson payload back on the wire.
func rpcFixture(t *testing.T, w http.ResponseWriter, r *http.Request) (string, map[string]any, func(string)) {
	t.Helper()
	methodName := strings.Replace(strings.TrimPrefix(r.URL.Path, "/api/"), "/", ".", 1)
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(methodName))
	if err != nil {
		t.Errorf("未知 RPC %s", methodName)
		http.NotFound(w, r)
		return "", nil, nil
	}
	method := desc.(protoreflect.MethodDescriptor)
	req := dynamicpb.NewMessage(method.Input())
	payload, _ := io.ReadAll(r.Body)
	if err := proto.Unmarshal(payload, req); err != nil {
		t.Errorf("解码 RPC %s: %v", methodName, err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return "", nil, nil
	}
	js, _ := protojson.Marshal(req)
	body := map[string]any{}
	_ = json.Unmarshal(js, &body)
	respond := func(reply string) {
		msg := dynamicpb.NewMessage(method.Output())
		if err := protojson.Unmarshal([]byte(reply), msg); err != nil {
			t.Errorf("编码 RPC %s: %v", method.Name(), err)
			http.Error(w, "bad response", http.StatusInternalServerError)
			return
		}
		payload, _ := proto.Marshal(msg)
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(payload)
	}
	return filepath.Base(r.URL.Path), body, respond
}

// TestDeployImageDryRunNoWaitAndWait runs the direct-image deployment flow in
// a simulated GitHub Actions environment: only YUMME_TOKEN, YUMME_WORKSPACE
// and YUMME_APPLICATION are set, with no yumme use directory binding.
func TestDeployImageDryRunNoWaitAndWait(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-deploy-image")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	var mode, resolves, configs, statuses, previews, creates, gets atomic.Int32
	const imageRef = "ghcr.io/acme/demo:sha-1234567"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-deploy-image" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		switch name {
		case "ResolveExecution":
			resolves.Add(1)
			if body["runtime"] != true || body["workspaceId"] != "w1" || body["applicationId"] != "a1" {
				t.Errorf("镜像部署必须按环境变量目标请求运行就绪状态：%v", body)
			}
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","ready":true}}`)
		case "GetRuntimeConfig":
			configs.Add(1)
			respond(`{"config":{"revision":"9","confirmed":true}}`)
		case "GetRuntimeStatus":
			statuses.Add(1)
			respond(`{"status":{"generation":"6","servingReleaseId":"previous-release"}}`)
		case "PreviewDeployment":
			previews.Add(1)
			expected, _ := body["expected"].(map[string]any)
			ok := body["imageRef"] == imageRef && body["runtimeConfigRevision"] == "9" && body["expectedPolicyRevision"] == "8" && expected["configRevision"] == "9" && expected["servingReleaseId"] == "previous-release" && expected["generation"] == "6"
			if mode.Load() != 2 && body["registryId"] != "reg-1" {
				ok = false
			}
			if !ok {
				t.Errorf("镜像预检未绑定镜像与运行事实：%v", body)
			}
			respond(`{"imageRef":"ghcr.io/acme/demo:sha-1234567","platform":"linux/amd64"}`)
		case "CreateDeployment":
			creates.Add(1)
			expected, _ := body["expected"].(map[string]any)
			_, hasArtifact := body["artifactId"]
			ok := !hasArtifact && body["imageRef"] == imageRef && body["idempotencyKey"] != "" && body["runtimeConfigRevision"] == "9" && expected["generation"] == "6"
			if mode.Load() != 2 && body["registryId"] != "reg-1" {
				ok = false
			}
			if !ok {
				t.Errorf("镜像发布未绑定镜像目标与幂等键：%v", body)
			}
			respond(`{"deployment":{"operation":{"id":"op1","state":"QUEUED"}}}`)
		case "GetDeployment":
			if mode.Load() != 2 {
				t.Error("非等待模式不应轮询发布状态")
			}
			gets.Add(1)
			respond(`{"deployment":{"release":{"id":"rel1","domains":["app.example.com"]},"operation":{"id":"op1","state":"SUCCEEDED"}}}`)
		default:
			t.Errorf("请求了不相关接口 %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mode.Store(0)
	out, _, err := runCLI(ctx, dir, server.URL, "deploy", "--image", imageRef, "--registry", "reg-1", "--dry-run")
	if err != nil || !strings.Contains(out, imageRef) || resolves.Load() != 1 || configs.Load() != 1 || statuses.Load() != 1 || previews.Load() != 1 || creates.Load() != 0 || gets.Load() != 0 {
		t.Fatalf("镜像 dry-run 错误：%s, %v；调用 resolve %d config %d status %d preview %d create %d get %d", out, err, resolves.Load(), configs.Load(), statuses.Load(), previews.Load(), creates.Load(), gets.Load())
	}

	mode.Store(1)
	out, _, err = runCLI(ctx, dir, server.URL, "deploy", "--image", imageRef, "--registry", "reg-1", "--no-wait")
	if err != nil || !strings.Contains(out, "QUEUED") || creates.Load() != 1 || gets.Load() != 0 {
		t.Fatalf("镜像 --no-wait 应受理后即返回：%s, %v；发布 %d 轮询 %d", out, err, creates.Load(), gets.Load())
	}

	mode.Store(2)
	out, _, err = runCLI(ctx, dir, server.URL, "deploy", "--image", imageRef)
	if err != nil || !strings.Contains(out, "SUCCEEDED") || !strings.Contains(out, "app.example.com") || creates.Load() != 2 || gets.Load() != 1 {
		t.Fatalf("镜像等待发布结果错误：%s, %v；发布 %d 轮询 %d", out, err, creates.Load(), gets.Load())
	}
}

// TestDeployImageFlagValidation rejects incompatible flag combinations
// before any RPC is sent.
func TestDeployImageFlagValidation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("参数校验失败时不应发起 RPC %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()
	dir := configDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := runCLI(ctx, dir, server.URL, "deploy", "--image", "foo:v1", ".")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("--image 与本地源码目录应互斥：%v", err)
	}
	_, _, err = runCLI(ctx, dir, server.URL, "deploy", "--image", "foo:v1", "--build-only")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("--image 与 --build-only 应互斥：%v", err)
	}
	_, _, err = runCLI(ctx, dir, server.URL, "deploy", "--registry", "reg-1")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("--registry 必须与 --image 搭配：%v", err)
	}
}

// TestDeploySubcommandsImageFlags passes --image/--registry through the
// low-level deploy preview and deploy create subcommands and checks the
// artifact-or-image mutual exclusion.
func TestDeploySubcommandsImageFlags(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-deploy-sub")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	var creates atomic.Int32
	const imageRef = "ghcr.io/acme/demo:sha-1234567"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-deploy-sub" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		switch name {
		case "PreviewDeployment":
			if body["imageRef"] != imageRef || body["registryId"] != "reg-1" || body["expectedPolicyRevision"] != "8" {
				t.Errorf("预检未透传镜像与仓库凭据：%v", body)
			}
			respond(`{"imageRef":"ghcr.io/acme/demo:sha-1234567"}`)
		case "CreateDeployment":
			creates.Add(1)
			_, hasArtifact := body["artifactId"]
			if hasArtifact || body["imageRef"] != imageRef || body["registryId"] != "reg-1" || body["idempotencyKey"] == "" {
				t.Errorf("子命令发布未透传镜像目标与幂等键：%v", body)
			}
			respond(`{"deployment":{"operation":{"id":"op2","state":"QUEUED"}}}`)
		default:
			t.Errorf("请求了不相关接口 %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()
	expectedFlags := []string{"--expected-generation", "6", "--expected-config-revision", "9", "--expected-serving-release", "previous-release", "--policy-revision", "8"}
	out, _, err := runCLI(ctx, dir, server.URL, append([]string{"deploy", "preview", "--image", imageRef, "--registry", "reg-1"}, expectedFlags...)...)
	if err != nil || !strings.Contains(out, imageRef) {
		t.Fatalf("deploy preview --image 错误：%s, %v", out, err)
	}
	out, _, err = runCLI(ctx, dir, server.URL, append([]string{"deploy", "create", "--image", imageRef, "--registry", "reg-1", "--runtime-revision", "9"}, expectedFlags...)...)
	if err != nil || creates.Load() != 1 || !strings.Contains(out, "QUEUED") {
		t.Fatalf("deploy create --image 错误：%s, %v；发布 %d", out, err, creates.Load())
	}
	_, _, err = runCLI(ctx, dir, server.URL, append([]string{"deploy", "create", "--image", imageRef, "img1", "--runtime-revision", "9"}, expectedFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("--image 与 ARTIFACT_ID 应互斥：%v", err)
	}
	_, _, err = runCLI(ctx, dir, server.URL, append([]string{"deploy", "create", "--runtime-revision", "9"}, expectedFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("发布目标必须提供 ARTIFACT_ID 或 --image：%v", err)
	}
	_, _, err = runCLI(ctx, dir, server.URL, append([]string{"deploy", "create", "--registry", "reg-1", "--runtime-revision", "9"}, expectedFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("--registry 必须与 --image 搭配：%v", err)
	}
}

// TestDeployImageDeploymentSlotFlag verifies `deploy --deployment` names the
// target slot across ResolveExecution, the frozen config/status reads,
// preview, and create in the direct-image flow, and that the source flow
// forwards the slot to ResolveExecution and CreateDeployment.
func TestDeployImageDeploymentSlotFlag(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-deploy-slot")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	var mu sync.Mutex
	slotByRPC := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-deploy-slot" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/transfer/") {
			n, _ := io.Copy(io.Discard, r.Body)
			if r.Method != "PUT" || n == 0 {
				t.Error("缺少归档")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		mu.Lock()
		deploy, _ := body["deploymentName"].(string)
		slotByRPC[name] = deploy
		mu.Unlock()
		switch name {
		case "ResolveExecution":
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","ready":true}}`)
		case "GetBuildConfig":
			respond(`{"revision":"2","config":{"context":".","dockerfile":"Dockerfile"}}`)
		case "CreateSourceUpload":
			respond(`{"upload":{"id":"up1"},"transferPath":"/transfer/up1"}`)
		case "CompleteSourceUpload":
			respond(`{"snapshot":{"id":"src1","dockerfile":"Dockerfile"}}`)
		case "GetRuntimeConfig":
			respond(`{"config":{"revision":"9","confirmed":true}}`)
		case "GetRuntimeStatus":
			respond(`{"status":{"generation":"6","servingReleaseId":"previous-release"}}`)
		case "PreviewBuild":
			respond(`{"preview":{"execution":{"policyRevision":"8","ready":true}}}`)
		case "CreateBuild":
			respond(`{"build":{"id":"b1","state":"SUCCEEDED","artifact":{"id":"img1","state":"VERIFIED"}}}`)
		case "PreviewDeployment":
			respond(`{"imageRef":"ghcr.io/acme/demo:v1","platform":"linux/amd64"}`)
		case "CreateDeployment":
			respond(`{"deployment":{"release":{"id":"rel_w"},"operation":{"id":"op1","state":"QUEUED"}}}`)
		default:
			t.Errorf("请求了不相关接口 %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx := context.Background()

	// 1. Direct-image dry-run: slot reaches resolve, config/status, and preview.
	if _, _, err := runCLI(ctx, dir, server.URL, "deploy", "--image", "ghcr.io/acme/demo:v1", "--deployment", "worker", "--dry-run"); err != nil {
		t.Fatalf("image dry-run failed: %v", err)
	}
	for _, name := range []string{"ResolveExecution", "GetRuntimeConfig", "GetRuntimeStatus", "PreviewDeployment"} {
		if got := slotByRPC[name]; got != "worker" {
			t.Errorf("image dry-run RPC %s expected deploymentName=worker, got %q", name, got)
		}
	}

	// 2. Direct-image no-wait create: slot reaches CreateDeployment.
	if _, _, err := runCLI(ctx, dir, server.URL, "deploy", "--image", "ghcr.io/acme/demo:v1", "--deployment", "worker", "--no-wait"); err != nil {
		t.Fatalf("image no-wait failed: %v", err)
	}
	if got := slotByRPC["CreateDeployment"]; got != "worker" {
		t.Errorf("image create expected deploymentName=worker, got %q", got)
	}

	// 3. Source flow with --no-wait: slot reaches build resolve and release create.
	project := t.TempDir()
	t.Chdir(project)
	if err := os.WriteFile("Dockerfile", []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("data.txt", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(ctx, dir, server.URL, "deploy", ".", "--deployment", "worker", "--no-wait"); err != nil {
		t.Fatalf("source no-wait deploy failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := slotByRPC["CreateDeployment"]; got != "worker" {
		t.Errorf("source create expected deploymentName=worker, got %q", got)
	}
	if got := slotByRPC["ResolveExecution"]; got != "worker" {
		t.Errorf("source resolve expected deploymentName=worker, got %q", got)
	}
}

func TestDetectLocalGitInfo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}
	ctx := context.Background()

	// Non-git directory returns empty values without error.
	plain := t.TempDir()
	if branch, sha := detectLocalGitInfo(ctx, plain); branch != "" || sha != "" {
		t.Fatalf("non-git dir got branch=%q sha=%q", branch, sha)
	}

	// Regular branch repository reports branch and full commit SHA.
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "feature/tag-test")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "initial")

	branch, sha := detectLocalGitInfo(ctx, repo)
	if branch != "feature/tag-test" || !cliGitCommitRE.MatchString(sha) {
		t.Fatalf("branch repo got branch=%q sha=%q", branch, sha)
	}

	// Detached HEAD keeps commit SHA and clears branch name.
	runGit("checkout", "--detach", sha)
	detachedBranch, detachedSHA := detectLocalGitInfo(ctx, repo)
	if detachedBranch != "" || detachedSHA != sha {
		t.Fatalf("detached HEAD got branch=%q sha=%q, want ''/%q", detachedBranch, detachedSHA, sha)
	}

	// Verify CLI deploy sends detected gitBranch/gitCommitSha in BuildInput.
	runGit("checkout", "feature/tag-test")
	if err := os.WriteFile(filepath.Join(repo, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotBranch, gotSHA string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/transfer/") {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		switch name {
		case "ResolveExecution":
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","ready":true}}`)
		case "GetBuildConfig":
			respond(`{"revision":"2","config":{"context":".","dockerfile":"Dockerfile"}}`)
		case "CreateSourceUpload":
			respond(`{"upload":{"id":"up1"},"transferPath":"/transfer/up1"}`)
		case "CompleteSourceUpload":
			respond(`{"snapshot":{"id":"src1","dockerfile":"Dockerfile"}}`)
		case "PreviewBuild":
			respond(`{"preview":{"execution":{"policyRevision":"8","ready":true}}}`)
		case "CreateBuild":
			if input, ok := body["input"].(map[string]any); ok {
				mu.Lock()
				gotBranch, _ = input["gitBranch"].(string)
				gotSHA, _ = input["gitCommitSha"].(string)
				mu.Unlock()
			}
			respond(`{"build":{"id":"b1","state":"QUEUED"}}`)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("YUMME_TOKEN", "test-git-provenance")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	if _, _, err := runCLI(ctx, configDir(t), server.URL, "deploy", repo, "--build-only", "--no-wait"); err != nil {
		t.Fatalf("deploy --build-only --no-wait failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBranch != "feature/tag-test" || gotSHA != sha {
		t.Fatalf("BuildInput git provenance = (%q, %q), want (%q, %q)", gotBranch, gotSHA, "feature/tag-test", sha)
	}
}

func TestDeployAndPreviewPrintExcludedFilesToStderr(t *testing.T) {
	// Unit-check formatting, directory suffixing, platform-first listing, and ignore cap.
	var empty bytes.Buffer
	writeExcludedSummary(&empty, nil)
	if empty.Len() != 0 {
		t.Fatalf("expected no output for empty exclusions, got %q", empty.String())
	}
	items := []sourcearchive.Exclusion{
		{Path: ".git", Reason: "平台排除版本库或 SSH 目录", Directory: true},
		{Path: ".env", Reason: "平台排除环境秘密文件", Directory: false},
	}
	for i := range 25 {
		items = append(items, sourcearchive.Exclusion{
			Path:      fmt.Sprintf("ignored-%02d.log", i),
			Reason:    ".gitignore 规则排除",
			Directory: false,
		})
	}
	var buf bytes.Buffer
	writeExcludedSummary(&buf, items)
	summary := buf.String()
	for _, want := range []string{
		"源码打包已排除 27 项",
		"[安全与平台规则 - 共 2 项",
		".git/（平台排除版本库或 SSH 目录）",
		".env（平台排除环境秘密文件）",
		"[忽略规则 - 共 25 项",
		"ignored-00.log",
		"ignored-19.log",
		"其余 5 项未展开",
		"敏感数据请勿放入源码目录",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "ignored-20.log") {
		t.Fatalf("summary should cap ignore exclusions at 20:\n%s", summary)
	}

	// End-to-end CLI check: stdout stays valid JSON and stderr lists excluded dirs and files.
	proj := t.TempDir()
	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("Dockerfile", "FROM scratch\n")
	writeFile("app.txt", "ok\n")
	writeFile(".git/config", "[core]\n")
	writeFile(".env", "SECRET=1\n")
	writeFile(".gitignore", "ignored_dir/\nignored.log\n")
	writeFile("ignored_dir/a.txt", "drop\n")
	writeFile("ignored.log", "drop\n")
	writeFile(".dockerignore", "skip.tmp\n")
	writeFile("skip.tmp", "drop\n")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/transfer/") {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		name, _, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		switch name {
		case "ResolveExecution":
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","ready":true}}`)
		case "GetBuildConfig":
			respond(`{"revision":"2","config":{"context":".","dockerfile":"Dockerfile"}}`)
		case "CreateSourceUpload":
			respond(`{"upload":{"id":"up1"},"transferPath":"/transfer/up1"}`)
		case "CompleteSourceUpload":
			respond(`{"snapshot":{"id":"src1","dockerfile":"Dockerfile"}}`)
		case "PreviewBuild":
			respond(`{"preview":{"execution":{"policyRevision":"8","ready":true}}}`)
		case "CreateBuild":
			respond(`{"build":{"id":"b1","state":"QUEUED"}}`)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("YUMME_TOKEN", "test-exclusions")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	ctx := context.Background()
	for _, args := range [][]string{
		{"deploy", proj, "--dry-run", "--build-only"},
		{"deploy", proj, "--build-only", "--no-wait"},
	} {
		out, diagnostics, err := runCLI(ctx, configDir(t), server.URL, args...)
		if err != nil {
			t.Fatalf("%v failed: %v", args, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("%v stdout is not valid JSON: %v\n%s", args, err, out)
		}
		for _, want := range []string{
			"[安全与平台规则",
			".git/",
			".env",
			"[忽略规则",
			"ignored_dir/",
			"ignored.log",
			"skip.tmp",
			"提示：以上排除的路径不会进入构建环境",
		} {
			if !strings.Contains(diagnostics, want) {
				t.Fatalf("%v stderr missing %q:\n%s", args, want, diagnostics)
			}
		}
	}
}

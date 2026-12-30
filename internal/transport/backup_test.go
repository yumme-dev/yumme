package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// backupTestEnv 以真实 PG schema 装配 BackupHandler 与授权型用户下载路由；
// 备份负载走内存对象存储。catalog/runtimeconfig 域与执行策略 fixture 和
// backup 域测试保持一致：CreateBackup 在受理时需要解析运行集群。
type backupTestEnv struct {
	db         *gorm.DB
	service    *backup.Service
	dry        *backup.Service
	memory     *testkit.MemoryObjectStore
	root       authorization.Principal
	stranger   authorization.Principal
	cluster    inventory.ClusterView
	client     platformv1connect.BackupServiceClient
	dryClient  platformv1connect.BackupServiceClient
	grantURL   string
	grantHTTP  *http.Client
	userHandle http.Handler
}

// backupFakeResolver hands every target (including nil = builtin) to the
// shared in-memory store; transport tests never exercise external targets.
type backupFakeResolver struct {
	builtin *testkit.MemoryObjectStore
}

func (r backupFakeResolver) ResolveForWrite(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID)
}

func (r backupFakeResolver) ResolveForRead(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID)
}

func (r backupFakeResolver) resolve(targetID *string) (storage.ResolvedTarget, error) {
	id := storage.BuiltinTargetID
	if targetID != nil {
		id = *targetID
	}
	return storage.ResolvedTarget{ID: id, Name: id, IsBuiltin: targetID == nil, Store: r.builtin, Close: func() {}}, nil
}

func backupTestSetup(t *testing.T) backupTestEnv {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "103", Username: "stranger", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "空间", Slug: "space"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "one", DeployMode: "TEMPLATE", TemplateID: "postgres"},
		&model.Application{ID: "302", WorkspaceID: "201", Name: "plain"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	catalogs := catalogdomain.NewService(db, access)
	if err := catalogs.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(db, access, box)
	configs := runtimeconfigdomain.NewService(db, access, box)
	memory := testkit.NewMemoryObjectStore()
	service, err := backup.NewService(backup.Config{DB: db, Access: access, Catalog: catalogs, RuntimeConfigs: configs, Store: memory, Box: box, StorageTargets: backupFakeResolver{builtin: memory}, FrozenReleaseEnvs: &backupFakeFrozenEnvs{configs: configs}})
	if err != nil {
		t.Fatal(err)
	}
	dry, err := backup.NewService(backup.Config{DB: db, Access: access, Catalog: catalogs, RuntimeConfigs: configs, Store: nil, Box: box})
	if err != nil {
		t.Fatal(err)
	}
	env := backupTestEnv{db: db, service: service, dry: dry, memory: memory,
		root:     authorization.Principal{UserID: "101", AuthVersion: 1},
		stranger: authorization.Principal{UserID: "103", AuthVersion: 1}}
	env.cluster, err = inv.CreateCluster(ctx, env.root, inventory.ClusterInput{Name: "默认集群", WorkerID: "worker-one", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inv.CreateRegistry(ctx, env.root, inventory.RegistryInput{Name: "仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "registry-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inv.CreateEnvironment(ctx, env.root, inventory.CreateEnvironmentInput{
		Slug: "prod", Name: "生产环境",
		ClusterIDs: []string{env.cluster.ID}, DefaultClusterID: env.cluster.ID, BuildClusterID: env.cluster.ID,
		RegistryID: registry.ID, BaseDomain: "apps.example.com",
		ResourceDefault: inventory.Resources{CPUMillis: 100, MemoryMiB: 128},
		ResourceLimits:  inventory.Resources{CPUMillis: 2000, MemoryMiB: 2048},
		SortOrder:       10, IsDefault: true,
	}); err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeTCP
	input.Port = 5432
	input.Probe = runtimeconfig.Probe{} // TCP services use TCPSocket readiness, no HTTP path
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{
		{Name: "POSTGRES_USER", Value: "yumme"},
		{Name: "POSTGRES_DB", Value: "app"},
		{Name: "POSTGRES_PASSWORD", Value: "secret-pass", Sensitive: true},
	}
	if _, err := configs.Save(ctx, env.root, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	principalServer := func(principal authorization.Principal, service *backup.Service) platformv1connect.BackupServiceClient {
		t.Helper()
		_, handler := NewBackupHandler(service, zap.NewNop())
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), principal)))
		}))
		t.Cleanup(server.Close)
		return platformv1connect.NewBackupServiceClient(server.Client(), server.URL)
	}
	env.client = principalServer(env.root, service)
	env.dryClient = principalServer(env.root, dry)
	// 授权路由与用户下载都挂真实 httptest 服务器：25 分钟读写截止要落在
	// 真连接上，ResponseRecorder 不支持 deadline 语义。
	grantServer := httptest.NewServer(NewBackupGrantHandler(service))
	t.Cleanup(grantServer.Close)
	env.grantURL, env.grantHTTP = grantServer.URL, grantServer.Client()
	env.userHandle = UserBackupDownloadHandler(service, zap.NewNop())
	testkit.SeedServingDatabase(t, db, testkit.DeploymentID(t, db, "301", "", "default"))
	return env
}

// uploadThroughGrantHandler 用备份授权令牌把负载 PUT 进上传路由并断言回执。
func uploadThroughGrantHandler(t *testing.T, env backupTestEnv, token string, payload []byte) backup.UploadResult {
	t.Helper()
	request, err := http.NewRequest(http.MethodPut, env.grantURL+BackupGrantUploadPath, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := env.grantHTTP.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("备份上传: %d %s", response.StatusCode, string(body))
	}
	var receipt struct {
		SizeBytes int64  `json:"size_bytes"`
		SHA256    string `json:"sha256"`
	}
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	if receipt.SizeBytes != int64(len(payload)) || receipt.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("上传回执与负载不匹配: %+v", receipt)
	}
	return backup.UploadResult{SizeBytes: receipt.SizeBytes, SHA256: receipt.SHA256}
}

// succeedBackup 走完整公开流程：受理备份 → 领取 → 上传路由流式写入 → 完成回执，
// 返回 SUCCEEDED 视图。这是唯一能从包外取得有效传输令牌的路径。
func succeedBackup(t *testing.T, env backupTestEnv, payload []byte) backup.BackupView {
	t.Helper()
	ctx := context.Background()
	view, err := env.service.CreateBackup(ctx, env.root, "201", "301", testkit.DeploymentID(t, env.db, "301", "", "default"))
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(dispatches) != 1 || dispatches[0].Action != backup.ActionBackup {
		t.Fatalf("ClaimPending: %v %+v", err, dispatches)
	}
	uploadThroughGrantHandler(t, env, dispatches[0].TransferToken, payload)
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: view.ID, Action: backup.ActionBackup, OK: true}); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	return view
}

func TestBackupHandlerPolicyLifecycle(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	supported, err := env.client.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || !supported.Msg.Supported || supported.Msg.Engine != "POSTGRES" || supported.Msg.Policy != nil {
		t.Fatalf("postgres 模板支持读取: %v %+v", err, supported.Msg)
	}
	unsupported, err := env.client.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, env.db, "302", "", "default")}))
	if err != nil || unsupported.Msg.Supported || unsupported.Msg.UnsupportedReason == "" {
		t.Fatalf("非数据库模板应返回不支持: %v %+v", err, unsupported.Msg)
	}
	saved, err := env.client.SaveBackupPolicy(ctx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), Enabled: true, CronExpr: backup.DefaultCronExpr, RetentionCount: 7}))
	if err != nil || saved.Msg.Policy.Revision != 1 || !saved.Msg.Policy.Enabled || saved.Msg.Policy.NextRunAt == "" {
		t.Fatalf("策略创建: %v %+v", err, saved.Msg.GetPolicy())
	}
	if _, err := env.client.SaveBackupPolicy(ctx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), Enabled: true, CronExpr: backup.DefaultCronExpr, RetentionCount: 7, ExpectedRevision: 99})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("版本冲突未按 aborted 拒绝: %v", err)
	}
	if _, err := env.client.SaveBackupPolicy(ctx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), Enabled: true, CronExpr: "not-a-cron", RetentionCount: 7, ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法 cron 未按 invalid 拒绝: %v", err)
	}
	policy, err := env.client.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || policy.Msg.Policy == nil || policy.Msg.Policy.CronExpr != backup.DefaultCronExpr || policy.Msg.Policy.RetentionCount != 7 {
		t.Fatalf("策略回读: %v %+v", err, policy.Msg.GetPolicy())
	}
}

func TestBackupHandlerBackupAndRestoreLifecycle(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("backup-payload-"), 200)
	queued, err := env.client.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || queued.Msg.Backup.State != backup.StateQueued || queued.Msg.Backup.TriggerType != backup.TriggerManual || queued.Msg.Backup.Engine != "POSTGRES" || queued.Msg.Backup.DownloadPath != "" {
		t.Fatalf("受理备份: %v %+v", err, queued.Msg.GetBackup())
	}
	if _, err := env.client.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("并发任务未按 aborted 拒绝: %v", err)
	}
	if _, err := env.client.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{WorkspaceId: "201", ApplicationId: "302", DeploymentId: testkit.DeploymentID(t, env.db, "302", "", "default")})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("不支持模板未按 precondition 拒绝: %v", err)
	}
	if _, err := env.dryClient.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("无对象存储未按 unavailable 拒绝: %v", err)
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("领取备份任务: %v %+v", err, dispatches)
	}
	if got := uploadThroughGrantHandler(t, env, dispatches[0].TransferToken, payload); got.SizeBytes != int64(len(payload)) {
		t.Fatalf("上传结果: %+v", got)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: dispatches[0].RecordID, Action: backup.ActionBackup, OK: true}); err != nil {
		t.Fatalf("完成备份: %v", err)
	}
	listed, err := env.client.ListBackups(ctx, connect.NewRequest(&platformv1.ListBackupsRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || len(listed.Msg.Backups) != 1 || listed.Msg.Backups[0].State != backup.StateSucceeded {
		t.Fatalf("备份列表: %v %+v", err, listed.Msg.GetBackups())
	}
	downloadPath := "/transfer/w/201/apps/301/deployments/" + testkit.DeploymentID(t, env.db, "301", "", "default") + "/backups/" + listed.Msg.Backups[0].Id
	if listed.Msg.Backups[0].DownloadPath != downloadPath || listed.Msg.Backups[0].Sha256 == "" {
		t.Fatalf("成功备份未携带下载路径: %+v", listed.Msg.Backups[0])
	}
	if _, err := env.client.CreateRestore(ctx, connect.NewRequest(&platformv1.CreateRestoreRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), BackupId: listed.Msg.Backups[0].Id, Confirmation: "wrong-name"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("错误确认名未按 invalid 拒绝: %v", err)
	}
	restored, err := env.client.CreateRestore(ctx, connect.NewRequest(&platformv1.CreateRestoreRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), BackupId: listed.Msg.Backups[0].Id, Confirmation: "one"}))
	if err != nil || restored.Msg.Restore.State != backup.StateQueued || restored.Msg.Restore.BackupId != listed.Msg.Backups[0].Id {
		t.Fatalf("受理恢复: %v %+v", err, restored.Msg.GetRestore())
	}
	restores, err := env.client.ListRestores(ctx, connect.NewRequest(&platformv1.ListRestoresRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || len(restores.Msg.Restores) != 1 {
		t.Fatalf("恢复列表: %v %+v", err, restores.Msg.GetRestores())
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(restoreDispatches) != 1 || restoreDispatches[0].Action != backup.ActionRestore {
		t.Fatalf("领取恢复任务: %v %+v", err, restoreDispatches)
	}
	// 下载走真实 HTTP 往返：断言负载逐字节一致与响应头完整。
	grants := httptest.NewServer(NewBackupGrantHandler(env.service))
	t.Cleanup(grants.Close)
	downloadRequest, err := http.NewRequest(http.MethodGet, grants.URL+BackupGrantDownloadPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	downloadRequest.Header.Set("Authorization", "Bearer "+restoreDispatches[0].TransferToken)
	response, err := grants.Client().Do(downloadRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("授权下载: %d %+v", response.StatusCode, response.Header)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("下载负载不匹配: %d", len(body))
	}
	if response.Header.Get("X-Backup-SHA256") != listed.Msg.Backups[0].Sha256 || response.Header.Get("Content-Length") != "3000" {
		t.Fatalf("下载头不完整: %+v", response.Header)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: restoreDispatches[0].RecordID, Action: backup.ActionRestore, OK: true}); err != nil {
		t.Fatalf("完成恢复: %v", err)
	}
	if _, err := env.client.DeleteBackup(ctx, connect.NewRequest(&platformv1.DeleteBackupRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"), BackupId: listed.Msg.Backups[0].Id})); err != nil {
		t.Fatalf("删除备份: %v", err)
	}
	after, err := env.client.ListBackups(ctx, connect.NewRequest(&platformv1.ListBackupsRequest{WorkspaceId: "201", ApplicationId: "301", DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default")}))
	if err != nil || len(after.Msg.Backups) != 0 {
		t.Fatalf("删除后备份应从列表消失: %v %+v", err, after.Msg.GetBackups())
	}
}

func TestBackupGrantHandlerRejectsBadCredentials(t *testing.T) {
	env := backupTestSetup(t)
	// 全部用真实 HTTP 往返：截止设置落在真连接上，状态码反映授权与路由检查。
	status := func(method, target string, mutate func(*http.Request)) int {
		t.Helper()
		request, err := http.NewRequest(method, env.grantURL+target, strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		if mutate != nil {
			mutate(request)
		}
		response, err := env.grantHTTP.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		return response.StatusCode
	}
	upload := func(mutate func(*http.Request)) int {
		t.Helper()
		return status(http.MethodPut, BackupGrantUploadPath, mutate)
	}
	if code := upload(nil); code != http.StatusUnauthorized {
		t.Fatalf("缺 Bearer 未拒绝: %d", code)
	}
	if code := upload(func(r *http.Request) { r.Header.Set("Authorization", "Basic dXNlcjpwYXNz") }); code != http.StatusUnauthorized {
		t.Fatalf("非 Bearer 未拒绝: %d", code)
	}
	// 查询串携带令牌一律拒绝；http.NewRequest 的 URL 已带查询串。
	if code := status(http.MethodPut, BackupGrantUploadPath+"?token=x", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer garbage-token")
	}); code != http.StatusUnauthorized {
		t.Fatalf("查询串携带令牌未拒绝: %d", code)
	}
	if code := upload(func(r *http.Request) { r.Header.Set("Authorization", "Bearer garbage-token") }); code != http.StatusUnauthorized {
		t.Fatalf("伪造令牌未拒绝: %d", code)
	}
	if code := status(http.MethodGet, BackupGrantDownloadPath, nil); code != http.StatusUnauthorized {
		t.Fatalf("下载缺 Bearer 未拒绝: %d", code)
	}
	if code := status(http.MethodGet, BackupGrantUploadPath, nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("路由与方法不匹配未拒绝: %d", code)
	}
	if code := status(http.MethodPut, BackupGrantDownloadPath, nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("下载路由 PUT 未拒绝: %d", code)
	}
}

func TestUserBackupDownloadHandler(t *testing.T) {
	env := backupTestSetup(t)
	payload := bytes.Repeat([]byte("user-download-"), 100)
	view := succeedBackup(t, env, payload)
	handler := env.userHandle
	// 下载走真实 HTTP 服务器：25 分钟写截止要落在真连接上，Recorder 不支持。
	principalServer := func(principal authorization.Principal) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if principal.UserID != "" {
				r = r.WithContext(authorization.WithPrincipal(r.Context(), principal))
			}
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return server
	}
	servers := map[string]*httptest.Server{
		"root":     principalServer(env.root),
		"stranger": principalServer(env.stranger),
		"anon":     principalServer(authorization.Principal{}),
	}
	get := func(server *httptest.Server, path, method string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := get(servers["root"], "/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+view.ID, http.MethodGet)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("用户下载: %d %s", response.StatusCode, string(body))
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("用户下载负载不匹配: %d", len(body))
	}
	disposition := `attachment; filename="backup-` + view.ID + `.dump"`
	if response.Header.Get("Content-Disposition") != disposition || response.Header.Get("X-Backup-SHA256") == "" {
		t.Fatalf("下载头不完整: %+v", response.Header)
	}
	strangerResponse := get(servers["stranger"], "/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+view.ID, http.MethodGet)
	_ = strangerResponse.Body.Close()
	if strangerResponse.StatusCode != http.StatusNotFound {
		t.Fatalf("非成员读取未按掩盖拒绝: %d", strangerResponse.StatusCode)
	}
	anonResponse := get(servers["anon"], "/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+view.ID, http.MethodGet)
	_ = anonResponse.Body.Close()
	if anonResponse.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未认证读取未拒绝: %d", anonResponse.StatusCode)
	}
	unknownResponse := get(servers["root"], "/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/999999", http.MethodGet)
	_ = unknownResponse.Body.Close()
	if unknownResponse.StatusCode != http.StatusNotFound {
		t.Fatalf("未知备份未按 not_found 拒绝: %d", unknownResponse.StatusCode)
	}
	methodResponse := get(servers["root"], "/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+view.ID, http.MethodPost)
	_ = methodResponse.Body.Close()
	if methodResponse.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("非 GET 未拒绝: %d", methodResponse.StatusCode)
	}
}

package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/gorilla/websocket"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/registryclient"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/transport"
	sigsyaml "sigs.k8s.io/yaml"
)

// 使用正式装配与真实 PG/Redis；源码归档用内存对象存储，S3 适配由 objectstore 的契约测试单独验证。
// 只有节点资格门禁的单独分支显式置测试事实。

// ociImageFixture builds a valid minimal linux/amd64 OCI image whose manifest
// digest is returned so the deployment fixture can freeze the very artifact a
// local mock registry serves back to the real verifier.
type ociImageFixture struct {
	manifest, config             []byte
	manifestDigest, configDigest string
}

func newOCIImageFixture(t *testing.T) ociImageFixture {
	t.Helper()
	config, err := json.Marshal(v1.ConfigFile{OS: "linux", Architecture: "amd64", RootFS: v1.RootFS{Type: "layers"}})
	if err != nil {
		t.Fatal(err)
	}
	configHash, err := v1.NewHash("sha256:" + hex.EncodeToString(func(b []byte) []byte { sum := sha256.Sum256(b); return sum[:] }(config)))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(v1.Manifest{SchemaVersion: 2, MediaType: types.OCIManifestSchema1, Config: v1.Descriptor{MediaType: types.OCIConfigJSON, Size: int64(len(config)), Digest: configHash}, Layers: []v1.Descriptor{}})
	if err != nil {
		t.Fatal(err)
	}
	manifestSum := sha256.Sum256(manifest)
	return ociImageFixture{manifest: manifest, config: config, manifestDigest: "sha256:" + hex.EncodeToString(manifestSum[:]), configDigest: "sha256:" + configHash.Hex}
}

// ociRegistryHandler answers just enough of the OCI distribution API for the
// control-plane verifier: /v2/ ping, one manifest by digest, and its config blob.
func ociRegistryHandler(image ociImageFixture) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", string(types.OCIManifestSchema1))
			_, _ = w.Write(image.manifest)
		case strings.HasSuffix(r.URL.Path, "/blobs/"+image.configDigest):
			w.Header().Set("Content-Type", string(types.OCIConfigJSON))
			_, _ = w.Write(image.config)
		default:
			http.NotFound(w, r)
		}
	})
}

// 本测试没有执行 BuildKit 或 Kubernetes，不证明真实构建、发布与HTTPS资格。
func TestProductHTTPSourceConfigurationBuildAndDeploymentBoundaries(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	product, err := openWithDatabase(context.Background(), db, Config{RedisAddress: redis, PublicBaseURL: base, MasterKey: key(23), NetPolicy: testLoopbackRegistryPolicy(), SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("srvadmin-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:feed::%x:%x]:5000", suffix[:2], suffix[2:])
	if _, err = product.Identity.InitializeAdmin(context.Background(), username, "safe-integration-password"); err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	response, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	csrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
			return next(ctx, r)
		}
	}))
	identity := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
	if _, err = identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "safe-integration-password"})); err != nil {
		t.Fatal(err)
	}
	workspaces := platformv1connect.NewWorkspaceServiceClient(client, base+"/api", csrf)
	createdSpace, err := workspaces.CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "集成空间", Slug: "integration"}))
	if err != nil {
		t.Fatal(err)
	}
	ws := createdSpace.Msg.Workspace.Id
	applications := platformv1connect.NewApplicationServiceClient(client, base+"/api", csrf)
	createApp := &platformv1.CreateApplicationRequest{WorkspaceId: ws, Name: "gateway", IdempotencyKey: "create-gateway"}
	createdApp, err := applications.CreateApplication(context.Background(), connect.NewRequest(createApp))
	if err != nil {
		t.Fatal(err)
	}
	app := createdApp.Msg.Application.Id
	duplicate, err := applications.CreateApplication(context.Background(), connect.NewRequest(createApp))
	if err != nil || duplicate.Msg.Application.Id != app {
		t.Fatalf("应用幂等: %v", err)
	}
	if _, err := applications.CreateApplication(context.Background(), connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: ws, Name: "gateway", IdempotencyKey: "create-gateway-dup"})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate application name expected AlreadyExists, got %v", err)
	}
	audit := platformv1connect.NewAuditServiceClient(client, base+"/api", csrf)
	events, err := audit.ListAuditEvents(context.Background(), connect.NewRequest(&platformv1.ListAuditEventsRequest{WorkspaceId: ws}))
	if err != nil {
		t.Fatal(err)
	}
	foundApplication := false
	for _, event := range events.Msg.Events {
		if event.WorkspaceId != ws {
			t.Fatalf("空间审计返回其他范围的记录：%q", event.WorkspaceId)
		}
		foundApplication = foundApplication || event.ObjectId == app && event.Action == "application.create" && event.TraceId != ""
	}
	if !foundApplication {
		t.Fatal("空间审计缺少应用创建记录及追踪 ID")
	}
	builds := platformv1connect.NewBuildServiceClient(client, base+"/api", csrf)
	deployments := platformv1connect.NewDeploymentServiceClient(client, base+"/api", csrf)
	configs := platformv1connect.NewRuntimeConfigServiceClient(client, base+"/api", csrf)
	secrets := platformv1connect.NewBuildSecretServiceClient(client, base+"/api", csrf)
	inventory := platformv1connect.NewInventoryServiceClient(client, base+"/api", csrf)
	sources := platformv1connect.NewSourceServiceClient(client, base+"/api", csrf)
	status, err := deployments.GetRuntimeStatus(context.Background(), connect.NewRequest(&platformv1.GetRuntimeStatusRequest{WorkspaceId: ws, ApplicationId: app}))
	if err != nil || status.Msg.Status.ObservedState != "NOT_DEPLOYED" {
		t.Fatalf("新应用假运行: %v %v", status, err)
	}
	list, err := builds.ListBuilds(context.Background(), connect.NewRequest(&platformv1.ListBuildsRequest{WorkspaceId: ws, ApplicationId: app}))
	if err != nil || len(list.Msg.Builds) != 0 {
		t.Fatalf("创建应用触发构建: %v", err)
	}
	savedSecret, err := secrets.CreateBuildSecret(context.Background(), connect.NewRequest(&platformv1.CreateBuildSecretRequest{WorkspaceId: ws, ApplicationId: app, Name: "npm_token", Value: "sensitive-build-token"}))
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(savedSecret.Msg)
	if bytes.Contains(encoded, []byte("sensitive-build-token")) {
		t.Fatal("密钥响应返回明文")
	}
	buildConfig, err := builds.SaveBuildConfig(context.Background(), connect.NewRequest(&platformv1.SaveBuildConfigRequest{WorkspaceId: ws, ApplicationId: app, Config: &platformv1.BuildConfig{Dockerfile: "Dockerfile", Context: ".", SecretRefs: []*platformv1.BuildSecretRef{{SecretId: savedSecret.Msg.Secret.Id}}}}))
	if err != nil || buildConfig.Msg.Revision != 1 {
		t.Fatalf("构建设置接线: %v", err)
	}
	root := t.TempDir()
	if err = os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\nCOPY index.html /index.html\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "index.html"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	packed, err := sourcearchive.Archive(context.Background(), &archive, sourcearchive.Options{Root: root, AllowRoots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := sources.CreateSourceUpload(context.Background(), connect.NewRequest(&platformv1.CreateSourceUploadRequest{WorkspaceId: ws, ApplicationId: app, Size: int64(archive.Len()), Sha256: packed.SHA256, Dockerfile: "Dockerfile"}))
	if err != nil {
		t.Fatal(err)
	}
	put, err := http.NewRequest(http.MethodPut, base+upload.Msg.TransferPath, bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	put.Header.Set("X-CSRF-Token", bootstrap.CSRFToken)
	putResponse, err := client.Do(put)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(putResponse.Body)
	_ = putResponse.Body.Close()
	if putResponse.StatusCode != http.StatusNoContent {
		t.Fatalf("上传状态%d: %s", putResponse.StatusCode, body)
	}
	snapshot, err := sources.CompleteSourceUpload(context.Background(), connect.NewRequest(&platformv1.CompleteSourceUploadRequest{WorkspaceId: ws, ApplicationId: app, UploadId: upload.Msg.Upload.Id}))
	if err != nil || snapshot.Msg.Snapshot.State != "READY" {
		t.Fatalf("源码验证: %v", err)
	}
	in := &platformv1.BuildInput{SourceSnapshotId: snapshot.Msg.Snapshot.Id, ConfigRevision: 1, ExpectedPolicyRevision: 1, IdempotencyKey: "build-gateway"}
	// 未配置的实例不能因为页面/API已连通就接受构建。
	if _, err = builds.CreateBuild(context.Background(), connect.NewRequest(&platformv1.CreateBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: in})); err == nil {
		t.Fatal("无节点资格仍受理构建")
	}
	cluster, err := inventory.CreateCluster(context.Background(), connect.NewRequest(&platformv1.CreateClusterRequest{Name: "测试集群", WorkerId: "integration-worker", Capacity: 1}))
	if err != nil {
		t.Fatal(err)
	}
	registryImage := newOCIImageFixture(t)
	registryServer := httptest.NewTLSServer(ociRegistryHandler(registryImage))
	t.Cleanup(registryServer.Close)
	// 白盒接缝：真实核验器访问本地自签仓库时信任其证书，生产保持系统证书池。
	// httptest 客户端传输层的 InsecureSkipVerify 会被 registryclient.New 拒绝，
	// 因此这里显式信任服务器证书。
	registryTrust := x509.NewCertPool()
	registryTrust.AddCert(registryServer.Certificate())
	testRegistryTLS = &tls.Config{RootCAs: registryTrust, MinVersion: tls.VersionTLS12}
	t.Cleanup(func() { testRegistryTLS = nil })
	registry, err := inventory.CreateRegistry(context.Background(), connect.NewRequest(&platformv1.CreateRegistryRequest{Name: "测试仓库", Url: registryServer.URL, Username: "robot", Password: "registry-password"}))
	if err != nil {
		t.Fatal(err)
	}
	if cluster.Msg.Cluster.BuildReady || registry.Msg.Registry.VerifiedAt != "" {
		t.Fatal("新建集群/仓库伪造资格")
	}
	_, err = inventory.CreateEnvironment(context.Background(), connect.NewRequest(&platformv1.CreateEnvironmentRequest{Slug: "prod", Name: "生产环境", ClusterIds: []string{cluster.Msg.Cluster.Id}, DefaultClusterId: cluster.Msg.Cluster.Id, BuildClusterId: cluster.Msg.Cluster.Id, RegistryId: registry.Msg.Registry.Id, RepositoryPrefix: "apps", BaseDomain: "apps.example.com", ResourceDefault: &platformv1.ExecutionResources{CpuMillis: 100, MemoryMib: 128}, ResourceLimits: &platformv1.ExecutionResources{CpuMillis: 1000, MemoryMib: 1024}, SortOrder: 10, IsDefault: true}))
	if err != nil {
		t.Fatal(err)
	}
	// Save the confirmed runtime config only after the default prod environment
	// exists so the config binds to it for builds and deployments to resolve.
	testkit.SeedDeployments(t, db)
	suggested, err := configs.GetRuntimeConfig(context.Background(), connect.NewRequest(&platformv1.GetRuntimeConfigRequest{WorkspaceId: ws, ApplicationId: app}))
	if err != nil || suggested.Msg.Config.Revision != 0 {
		t.Fatalf("建议配置: %v", err)
	}
	cfg := suggested.Msg.Config
	save := &platformv1.SaveRuntimeConfigRequest{WorkspaceId: ws, ApplicationId: app, Type: cfg.Type, Port: cfg.Port, Probe: cfg.Probe, Resources: cfg.Resources, Confirmed: true, IdempotencyKey: "config-first", Variables: []*platformv1.RuntimeVariableInput{{Name: "TOKEN", Value: "integration-private-value", Sensitive: true}}}
	saved, err := configs.SaveRuntimeConfig(context.Background(), connect.NewRequest(save))
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Msg.Config.Variables) != 1 || saved.Msg.Config.Variables[0].Value != "" || !saved.Msg.Config.Variables[0].Configured {
		t.Fatal("敏感变量泄露或配置状态丢失")
	}
	repeat, err := configs.SaveRuntimeConfig(context.Background(), connect.NewRequest(save))
	if err != nil || repeat.Msg.Config.Revision != 1 {
		t.Fatalf("配置幂等重试失败: %v", err)
	}
	save.Port = 9000
	if _, err = configs.SaveRuntimeConfig(context.Background(), connect.NewRequest(save)); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("同key不同配置未冲突: %v", err)
	}
	summary, err := inventory.ResolveExecution(context.Background(), connect.NewRequest(&platformv1.ResolveExecutionRequest{WorkspaceId: ws, ApplicationId: app}))
	if err != nil || summary.Msg.Summary.PolicyRevision != 1 || summary.Msg.Summary.Ready || summary.Msg.Summary.Reason == "" {
		t.Fatalf("未就绪摘要错误: %v %v", summary, err)
	}
	if _, err = builds.CreateBuild(context.Background(), connect.NewRequest(&platformv1.CreateBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: in})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("未就绪应拒绝: %v", err)
	}
	// 下两行只给队列/取消API测试设置集群就绪事实（无审批记录，就绪列即事实）；
	// 绝不代表真实推拉或Linux原生认证。
	if err = db.Exec("UPDATE clusters SET cluster_uid='test-cluster-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE,runtime_ready=TRUE,ingress_ready=TRUE,metrics_ready=TRUE WHERE id=?", cluster.Msg.Cluster.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec("UPDATE registries SET verified_at=NOW(),verified_revision=revision WHERE id=?", registry.Msg.Registry.Id).Error; err != nil {
		t.Fatal(err)
	}
	preview, err := builds.PreviewBuild(context.Background(), connect.NewRequest(&platformv1.PreviewBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: in}))
	if err != nil || preview.Msg.Preview.Config.SecretRefs[0].SecretId != savedSecret.Msg.Secret.Id {
		t.Fatalf("构建预览未冻结密钥: %v", err)
	}
	queued, err := builds.CreateBuild(context.Background(), connect.NewRequest(&platformv1.CreateBuildRequest{WorkspaceId: ws, ApplicationId: app, Input: in}))
	if err != nil || queued.Msg.Build.State != "QUEUED" {
		t.Fatalf("排队: %v", err)
	}
	if err := db.Exec("INSERT INTO worker_certificates(serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES ('a1',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", cluster.Msg.Cluster.Id, cluster.Msg.Cluster.WorkerId, strings.Repeat("1", 64)).Error; err != nil {
		t.Fatal(err)
	}
	worker := build.WorkerIdentity{ClusterID: cluster.Msg.Cluster.Id, WorkerID: cluster.Msg.Cluster.WorkerId, CertificateSerial: "a1"}
	dispatch, err := product.Builds.Claim(context.Background(), worker)
	if err != nil || dispatch.BuildID != queued.Msg.Build.Id {
		t.Fatalf("领取构建: %+v %v", dispatch, err)
	}
	box, err := security.NewSecretBox(key(23))
	if err != nil {
		t.Fatal(err)
	}
	materials := workerMaterials{db: db, box: box, source: product.Sources, secrets: product.BuildSecrets, inventory: product.Inventory, baseURL: base}
	identityWorker := enrollment.Identity{ClusterID: worker.ClusterID, WorkerID: worker.WorkerID, Serial: worker.CertificateSerial}
	material, err := materials.MaterializeBuild(context.Background(), identityWorker, dispatch)
	if err != nil || material.Source == nil || material.Registry == nil || len(material.Secrets) != 1 {
		t.Fatalf("冻结材料不完整: %v", err)
	}
	if material.Secrets[0].Name != "npm_token" || string(material.Secrets[0].Value) != "sensitive-build-token" || string(material.Registry.Password) != "registry-password" {
		t.Fatal("材料版本或应用归属不符")
	}
	forgedBuild := dispatch
	forgedBuild.Repository = "attacker.example.com/leak"
	if _, err = materials.MaterializeBuild(context.Background(), identityWorker, forgedBuild); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("伪造构建镜像目标可读取凭据: %v", err)
	}
	_, err = secrets.ReplaceBuildSecret(context.Background(), connect.NewRequest(&platformv1.ReplaceBuildSecretRequest{WorkspaceId: ws, ApplicationId: app, SecretId: savedSecret.Msg.Secret.Id, Value: "rotated-value"}))
	if err != nil {
		t.Fatal(err)
	}
	again, err := materials.MaterializeBuild(context.Background(), identityWorker, dispatch)
	if err != nil || again.Source.Token != material.Source.Token || again.Source.Url != material.Source.Url || len(again.Secrets) != 1 || string(again.Secrets[0].Value) != "rotated-value" {
		t.Fatalf("重投源码凭证稳定且密钥随当前值: %v", err)
	}
	get := func(target, token string) *http.Response {
		t.Helper()
		r, requestErr := http.NewRequest(http.MethodGet, target, nil)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		response, requestErr := http.DefaultClient.Do(r)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		return response
	}
	download := get(material.Source.Url, material.Source.Token)
	got, _ := io.ReadAll(download.Body)
	_ = download.Body.Close()
	if download.StatusCode != http.StatusOK || !bytes.Equal(got, archive.Bytes()) || download.Header.Get("X-Source-SHA256") != packed.SHA256 {
		t.Fatalf("受限源码下载: %d", download.StatusCode)
	}
	download = get(material.Source.Url+"?token=leak", material.Source.Token)
	_ = download.Body.Close()
	if download.StatusCode != http.StatusUnauthorized {
		t.Fatalf("查询串不能携带令牌: %d", download.StatusCode)
	}
	canceled, err := builds.CancelBuild(context.Background(), connect.NewRequest(&platformv1.CancelBuildRequest{WorkspaceId: ws, ApplicationId: app, BuildId: queued.Msg.Build.Id}))
	if err != nil || canceled.Msg.Build.State != "CANCELING" {
		t.Fatalf("执行中取消必须等待停止回执: %v", err)
	}
	download = get(material.Source.Url, material.Source.Token)
	_ = download.Body.Close()
	if download.StatusCode != http.StatusUnauthorized {
		t.Fatalf("取消后源码仍可下载: %d", download.StatusCode)
	}
	if _, err = deployments.ChangeRuntime(context.Background(), connect.NewRequest(&platformv1.ChangeRuntimeRequest{WorkspaceId: ws, ApplicationId: app, Action: "ERASE", Expected: &platformv1.ExpectedRuntime{ConfigRevision: 1}, IdempotencyKey: "bad-action"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("任意运行命令未拒绝: %v", err)
	}
	if _, err = deployments.CreateDeployment(context.Background(), connect.NewRequest(&platformv1.CreateDeploymentRequest{WorkspaceId: ws, ApplicationId: app})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("省略CAS快照未拒绝: %v", err)
	}
	var releases int64
	if err = db.Table("application_releases").Where("application_id=?", app).Count(&releases).Error; err != nil || releases != 0 {
		t.Fatalf("保存配置/构建取消误发布: %d %v", releases, err)
	}
	// 已有执行历史的归档应用占用名称。临时归档后恢复 fixture，供下方部署检查使用。
	ctx := context.Background()
	if _, err = applications.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{WorkspaceId: ws, ApplicationId: app, ExpectedRevision: 1})); err != nil {
		t.Fatal(err)
	}
	archived, err := applications.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: ws, ArchivedOnly: true}))
	if err != nil || len(archived.Msg.Applications) != 1 || archived.Msg.Applications[0].GetDeletionReady() {
		t.Fatalf("有执行历史的应用不可删除：%v %v", archived, err)
	}
	if _, err := applications.DeleteApplication(ctx, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: ws, ApplicationId: app, ExpectedRevision: 2})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("有执行历史的应用被删除：%v", err)
	}
	if err := db.Model(&model.Application{}).Where("id = ?", app).Update("status", model.ResourceActive).Error; err != nil {
		t.Fatal(err)
	}
	// 显式写入测试事实（已验证产物直接落在 builds 行），再用正式 RPC 受理部署；
	// 不代表真实仓库或 Kubernetes 已验收。
	fakeCertificate := &x509.Certificate{SerialNumber: big.NewInt(0xa1), Raw: []byte("test-certificate")}
	certificateHash := sha256.Sum256(fakeCertificate.Raw)
	artifactDigest := registryImage.manifestDigest
	fixture := []struct {
		query string
		args  []any
	}{
		{"UPDATE worker_certificates SET certificate_sha256=? WHERE serial='a1'", []any{hex.EncodeToString(certificateHash[:])}},
		{"UPDATE builds SET state='SUCCEEDED', desired_state='RUN', finished_at=NOW(), artifact_state='VERIFIED', artifact_verified_at=NOW(), artifact_digest=? WHERE id=?", []any{artifactDigest, queued.Msg.Build.Id}},
	}
	for _, item := range fixture {
		if err := db.Exec(item.query, item.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	createdRelease, err := deployments.CreateDeployment(ctx, connect.NewRequest(&platformv1.CreateDeploymentRequest{WorkspaceId: ws, ApplicationId: app, ArtifactId: queued.Msg.Build.Id, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: &platformv1.ExpectedRuntime{ConfigRevision: 1}, IdempotencyKey: "wiring-deploy"}))
	if err != nil || createdRelease.Msg.Deployment.Operation.Id == "" {
		t.Fatalf("受理部署: %v", err)
	}
	claimWorker := deployment.WorkerIdentity{ClusterID: cluster.Msg.Cluster.Id, WorkerID: cluster.Msg.Cluster.WorkerId, CertificateSerial: "a1", CertificateSHA256: hex.EncodeToString(certificateHash[:])}
	delivery, err := product.Deployments.ClaimPending(ctx, claimWorker)
	if err != nil {
		t.Fatalf("领取部署: %v", err)
	}
	if delivery.Action != deployment.Deploy || delivery.Artifact.Digest != artifactDigest || delivery.Artifact.Repository != dispatch.Repository {
		t.Fatalf("部署派发不完整: %+v", delivery)
	}
	credential, err := materials.MaterializeDeployment(context.Background(), identityWorker, fakeCertificate, delivery)
	if err != nil || string(credential.Password) != "registry-password" {
		t.Fatalf("部署凭据: %v", err)
	}
	wrongCert := &x509.Certificate{SerialNumber: fakeCertificate.SerialNumber, Raw: []byte("other-certificate")}
	if _, err = materials.MaterializeDeployment(context.Background(), identityWorker, wrongCert, delivery); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("伪造证书读取部署凭据: %v", err)
	}
	wrongTarget := delivery
	wrongTarget.Artifact.Repository = "attacker.example.com/leak"
	if _, err = materials.MaterializeDeployment(context.Background(), identityWorker, fakeCertificate, wrongTarget); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("伪造镜像目标可读取凭据: %v", err)
	}
	stale := delivery
	stale.Generation = 2
	if _, err = materials.MaterializeDeployment(context.Background(), identityWorker, fakeCertificate, stale); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("陈旧操作读取部署凭据: %v", err)
	}
	if err := db.Exec("UPDATE worker_certificates SET revoked_at=NOW() WHERE serial='a1'").Error; err != nil {
		t.Fatal(err)
	}
	if _, err = materials.MaterializeDeployment(context.Background(), identityWorker, fakeCertificate, delivery); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("已撤销证书读取部署凭据: %v", err)
	}
	pat, err := identity.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "admin-pat", Scopes: []string{"workspace", "app"}}))
	if err != nil {
		t.Fatal(err)
	}
	bearer := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("Authorization", "Bearer "+pat.Msg.Plaintext)
			return next(ctx, r)
		}
	}))
	patSecrets := platformv1connect.NewBuildSecretServiceClient(http.DefaultClient, base+"/api", bearer)
	if _, err = patSecrets.ListBuildSecrets(context.Background(), connect.NewRequest(&platformv1.ListBuildSecretsRequest{WorkspaceId: ws, ApplicationId: app})); err != nil {
		t.Fatalf("管理员 PAT 列出构建密钥失败: %v", err)
	}
	// 账户自举操作（用 PAT 创建新 PAT）仍保留在浏览器会话，拒绝 Bearer。
	patIdentity := platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", bearer)
	if _, err = patIdentity.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "nested"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("PAT 创建新 PAT 未被拒绝: %v", err)
	}
	var hashes []model.AuditEvent
	if err = db.Find(&hashes).Error; err != nil {
		t.Fatal(err)
	}
	auditJSON, _ := json.Marshal(hashes)
	if bytes.Contains(auditJSON, []byte("sensitive-build-token")) || bytes.Contains(auditJSON, []byte("registry-password")) {
		t.Fatal("审计泄露秘密")
	}
}

// —— v0.2.0 wiring：直发镜像、Git 源与 webhook 自动部署、托管数据库、容器终端 ——

type wiringFixture struct {
	product   *Server
	base      string
	client    *http.Client
	csrf      connect.ClientOption
	csrfToken string
	masterKey string
	ws, app   string
}

// openWiringFixture uses the production wiring with optional worker CA and OAuth.
func openWiringFixture(t *testing.T, withWorkerCA, withOAuth bool) wiringFixture {
	t.Helper()
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	config := Config{RedisAddress: redis, PublicBaseURL: base, MasterKey: key(43), SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true}
	if !withOAuth {
		if err := db.Exec(`INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')`).Error; err != nil {
			t.Fatal(err)
		}
	}
	if withWorkerCA {
		caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wiring-test-ca"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
		if err != nil {
			t.Fatal(err)
		}
		directory := t.TempDir()
		caPath, keyPath := filepath.Join(directory, "ca.pem"), filepath.Join(directory, "ca-key.pem")
		if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
			t.Fatal(err)
		}
		config.WorkerCACertificatePath, config.WorkerCAPrivateKeyPath = caPath, keyPath
	}
	product, err := openWithDatabase(context.Background(), db, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	if enabled, err := product.OAuth.Enabled(context.Background()); err != nil || enabled != withOAuth {
		t.Fatal("unexpected OAuth policy")
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("wiring-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:beef::%x:%x]:5000", suffix[:2], suffix[2:])
	if _, err = product.Identity.InitializeAdmin(context.Background(), username, "safe-integration-password"); err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	response, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	csrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
			return next(ctx, r)
		}
	}))
	identity := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
	if _, err = identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "safe-integration-password"})); err != nil {
		t.Fatal(err)
	}
	workspaces := platformv1connect.NewWorkspaceServiceClient(client, base+"/api", csrf)
	createdSpace, err := workspaces.CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "接线空间", Slug: "wiring"}))
	if err != nil {
		t.Fatal(err)
	}
	applications := platformv1connect.NewApplicationServiceClient(client, base+"/api", csrf)
	createdApp, err := applications.CreateApplication(context.Background(), connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: createdSpace.Msg.Workspace.Id, Name: "wiring-app", IdempotencyKey: "create-wiring"}))
	if err != nil {
		t.Fatal(err)
	}
	return wiringFixture{product: product, base: base, client: client, csrf: csrf, csrfToken: bootstrap.CSRFToken, masterKey: key(43), ws: createdSpace.Msg.Workspace.Id, app: createdApp.Msg.Application.Id}
}

// seedExecutionFixture 搭建集群/仓库/执行策略 fixture 并保存已确认运行配置，
// 再按测试事实直接 UPDATE 集群资格与仓库验证（绝不代表真实推拉或认证）。
func seedExecutionFixture(t *testing.T, f wiringFixture, runtimeReady bool) string {
	t.Helper()
	ctx := context.Background()
	inventory := platformv1connect.NewInventoryServiceClient(f.client, f.base+"/api", f.csrf)
	cluster, err := inventory.CreateCluster(ctx, connect.NewRequest(&platformv1.CreateClusterRequest{Name: "接线集群", WorkerId: "wiring-worker", Capacity: 1}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inventory.CreateRegistry(ctx, connect.NewRequest(&platformv1.CreateRegistryRequest{Name: "接线仓库", Url: "https://registry.example.com", Username: "robot", Password: "registry-password"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = inventory.CreateEnvironment(ctx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{Slug: "prod", Name: "生产环境", ClusterIds: []string{cluster.Msg.Cluster.Id}, DefaultClusterId: cluster.Msg.Cluster.Id, BuildClusterId: cluster.Msg.Cluster.Id, RegistryId: registry.Msg.Registry.Id, BaseDomain: "apps.example.com", ResourceDefault: &platformv1.ExecutionResources{CpuMillis: 100, MemoryMib: 128}, ResourceLimits: &platformv1.ExecutionResources{CpuMillis: 1000, MemoryMib: 1024}, SortOrder: 10, IsDefault: true})); err != nil {
		t.Fatal(err)
	}
	// Save the confirmed runtime config only after the default prod environment
	// exists so the config binds to it for builds and deployments to resolve.
	configs := platformv1connect.NewRuntimeConfigServiceClient(f.client, f.base+"/api", f.csrf)
	testkit.SeedDeployments(t, f.product.DB)
	suggested, err := configs.GetRuntimeConfig(ctx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{WorkspaceId: f.ws, ApplicationId: f.app}))
	if err != nil {
		t.Fatal(err)
	}
	cfg := suggested.Msg.Config
	if _, err = configs.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{WorkspaceId: f.ws, ApplicationId: f.app, Type: cfg.Type, Port: cfg.Port, Probe: cfg.Probe, Resources: cfg.Resources, Confirmed: true, IdempotencyKey: "config-wiring"})); err != nil {
		t.Fatal(err)
	}
	runtimeReadySQL := "FALSE"
	if runtimeReady {
		runtimeReadySQL = "TRUE"
	}
	if err = f.product.DB.Exec("UPDATE clusters SET cluster_uid='test-cluster-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE,runtime_ready="+runtimeReadySQL+",ingress_ready="+runtimeReadySQL+",metrics_ready="+runtimeReadySQL+" WHERE id=?", cluster.Msg.Cluster.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err = f.product.DB.Exec("UPDATE registries SET verified_at=NOW(),verified_revision=revision WHERE id=?", registry.Msg.Registry.Id).Error; err != nil {
		t.Fatal(err)
	}
	return cluster.Msg.Cluster.Id
}

// insertRuntimeStatePlacement freezes the test runtime placement into
// application_runtime_states for the terminal target resolver; the placement
// columns satisfy the baseline placement_check (cluster_id NOT NULL and
// policy revision >= 1). The row targets the default prod environment that
// CreateEnvironment seeded in seedExecutionFixture, on the built-in
// default deployment slot.
func insertRuntimeStatePlacement(t *testing.T, f wiringFixture, clusterID string) {
	t.Helper()
	if err := f.product.DB.Exec("INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, deployment_id) VALUES (?, ?, (SELECT id FROM environments WHERE slug = 'prod'), 'default', ?, ?, 'test-cluster-uid', 1, 'HTTP', 'test.apps.example.com', (SELECT id FROM application_deployments WHERE slug='default' ORDER BY id LIMIT 1)) ON CONFLICT (deployment_id) DO UPDATE SET cluster_id=EXCLUDED.cluster_id, worker_id=EXCLUDED.worker_id, cluster_uid=EXCLUDED.cluster_uid, policy_revision=EXCLUDED.policy_revision, runtime_type=EXCLUDED.runtime_type, default_domain=EXCLUDED.default_domain", f.ws, f.app, clusterID, "wiring-worker").Error; err != nil {
		t.Fatal(err)
	}
}

// insertWorkerCertificateFixture 插入登记证书测试事实并返回其哈希与伪造证书。
func insertWorkerCertificateFixture(t *testing.T, f wiringFixture, clusterID string) (string, *x509.Certificate) {
	t.Helper()
	fakeCertificate := &x509.Certificate{SerialNumber: big.NewInt(0xa1), Raw: []byte("test-certificate")}
	certificateHash := sha256.Sum256(fakeCertificate.Raw)
	if err := f.product.DB.Exec("INSERT INTO worker_certificates(serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES ('a1',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", clusterID, "wiring-worker", hex.EncodeToString(certificateHash[:])).Error; err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(certificateHash[:]), fakeCertificate
}

// 直发镜像：Preview/Create RPC 走 image_ref，领取派发携带镜像引用且物化器
// 对公共镜像（无仓库凭据）返回 nil 而不失败。
func TestProductDirectImageDeploymentWiring(t *testing.T) {
	f := openWiringFixture(t, false, false)
	clusterID := seedExecutionFixture(t, f, true)
	ctx := context.Background()
	deployments := platformv1connect.NewDeploymentServiceClient(f.client, f.base+"/api", f.csrf)
	const ref = "registry.example.com/team/app:v1.2.3"
	expected := &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 1}
	preview, err := deployments.PreviewDeployment(ctx, connect.NewRequest(&platformv1.PreviewDeploymentRequest{WorkspaceId: f.ws, ApplicationId: f.app, ImageRef: ref, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: expected}))
	if err != nil {
		t.Fatalf("direct image preview failed: %v", err)
	}
	if preview.Msg.ImageRef != ref {
		t.Fatalf("direct image preview ref = %q, want %q", preview.Msg.ImageRef, ref)
	}
	if _, err = deployments.CreateDeployment(ctx, connect.NewRequest(&platformv1.CreateDeploymentRequest{WorkspaceId: f.ws, ApplicationId: f.app, ArtifactId: "401", ImageRef: ref, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: expected, IdempotencyKey: "direct-image-both"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("产物与镜像互斥未拒绝: %v", err)
	}
	created, err := deployments.CreateDeployment(ctx, connect.NewRequest(&platformv1.CreateDeploymentRequest{WorkspaceId: f.ws, ApplicationId: f.app, ImageRef: ref, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: expected, IdempotencyKey: "direct-image-1"}))
	if err != nil || created.Msg.Deployment.Operation.Id == "" {
		t.Fatalf("direct image create failed: %v", err)
	}
	// CreateDeployment already froze application_placements on the ready cluster.
	certificateHash, fakeCertificate := insertWorkerCertificateFixture(t, f, clusterID)
	worker := deployment.WorkerIdentity{ClusterID: clusterID, WorkerID: "wiring-worker", CertificateSerial: "a1", CertificateSHA256: certificateHash}
	dispatch, err := f.product.Deployments.ClaimPending(ctx, worker)
	if err != nil {
		t.Fatalf("领取部署: %v", err)
	}
	if dispatch.Action != deployment.Deploy || dispatch.Artifact.ImageRef != ref || dispatch.Artifact.RegistryID != "" {
		t.Fatalf("直发镜像派发不完整: %+v", dispatch)
	}
	box, err := security.NewSecretBox(f.masterKey)
	if err != nil {
		t.Fatal(err)
	}
	materials := workerMaterials{db: f.product.DB, box: box, source: f.product.Sources, secrets: f.product.BuildSecrets, inventory: f.product.Inventory, gitsource: f.product.GitSources, baseURL: f.base}
	identityWorker := enrollment.Identity{ClusterID: worker.ClusterID, WorkerID: worker.WorkerID, Serial: worker.CertificateSerial}
	credential, err := materials.MaterializeDeployment(ctx, identityWorker, fakeCertificate, dispatch)
	if err != nil || credential != nil {
		t.Fatalf("公共直发镜像不应物化仓库凭据: %v %v", credential, err)
	}
}

// Git 源与 webhook 自动部署：保存返回一次性密钥，HMAC 校验通过才创建 GIT 构建，
// 幂等重投折叠到同一构建，分支不符忽略；RPC 手动触发支持分支覆盖并记录触发。
func TestProductGitSourceWebhookAutoDeployWiring(t *testing.T) {
	f := openWiringFixture(t, false, false)
	seedExecutionFixture(t, f, true)
	ctx := context.Background()
	sources := platformv1connect.NewGitSourceServiceClient(f.client, f.base+"/api", f.csrf)
	save := &platformv1.SaveGitSourceRequest{WorkspaceId: f.ws, ApplicationId: f.app, RepoUrl: "https://git.example.com/org/repo.git", Branch: "main", AuthType: "NONE", AutoDeploy: true, WebhookEnabled: true}
	saved, err := sources.SaveGitSource(ctx, connect.NewRequest(save))
	if err != nil || saved.Msg.WebhookSecret == "" || saved.Msg.Source.WebhookUrl == "" {
		t.Fatalf("Git 源保存: %v", err)
	}
	updated, err := sources.SaveGitSource(ctx, connect.NewRequest(save))
	if err != nil || updated.Msg.WebhookSecret != "" {
		t.Fatalf("Git 源更新不应重复发放密钥: %v", err)
	}
	token := strings.TrimPrefix(saved.Msg.Source.WebhookUrl, f.base+"/webhooks/git/")
	commit := strings.Repeat("a1b2c3d4", 8)
	body := []byte(`{"ref":"refs/heads/main","after":"` + commit + `"}`)
	mac := hmac.New(sha256.New, []byte(saved.Msg.WebhookSecret))
	mac.Write(body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	post := func(payload []byte, header, hookToken string) *http.Response {
		t.Helper()
		request, requestErr := http.NewRequest(http.MethodPost, f.base+"/webhooks/git/"+hookToken, bytes.NewReader(payload))
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-GitHub-Delivery", "del-1")
		if header != "" {
			request.Header.Set("X-Hub-Signature-256", header)
		}
		response, requestErr := http.DefaultClient.Do(request)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		return response
	}
	accepted := post(body, signature, token)
	var payload struct {
		BuildID string `json:"buildId"`
		State   string `json:"state"`
	}
	if err = json.NewDecoder(accepted.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	_ = accepted.Body.Close()
	if accepted.StatusCode != http.StatusAccepted || payload.BuildID == "" || payload.State != "QUEUED" {
		t.Fatalf("webhook 受理: %d %+v", accepted.StatusCode, payload)
	}
	builds := platformv1connect.NewBuildServiceClient(f.client, f.base+"/api", f.csrf)
	created, err := builds.GetBuild(ctx, connect.NewRequest(&platformv1.GetBuildRequest{WorkspaceId: f.ws, ApplicationId: f.app, BuildId: payload.BuildID}))
	if err != nil || created.Msg.Build.SourceType != "GIT" || created.Msg.Build.GitRepoUrl != "https://git.example.com/org/repo.git" || created.Msg.Build.GitBranch != "main" || created.Msg.Build.GitCommitSha != commit || !created.Msg.Build.AutoDeploy {
		t.Fatalf("GIT 构建来源字段: %v %+v", err, created.Msg.Build)
	}
	// 同一投递重投：幂等键折叠到同一构建。
	redelivered := post(body, signature, token)
	var redeliveredPayload struct {
		BuildID string `json:"buildId"`
	}
	_ = json.NewDecoder(redelivered.Body).Decode(&redeliveredPayload)
	_ = redelivered.Body.Close()
	if redelivered.StatusCode != http.StatusAccepted || redeliveredPayload.BuildID != payload.BuildID {
		t.Fatalf("webhook 幂等重投: %d %q", redelivered.StatusCode, redeliveredPayload.BuildID)
	}
	// 签名不符与未知 token 一律 401。
	if rejected := post(body, "sha256="+strings.Repeat("0", 64), token); rejected.StatusCode != http.StatusUnauthorized {
		_ = rejected.Body.Close()
		t.Fatalf("伪造签名未拒绝: %d", rejected.StatusCode)
	}
	if rejected := post(body, signature, "totally-unknown-token"); rejected.StatusCode != http.StatusUnauthorized {
		_ = rejected.Body.Close()
		t.Fatalf("未知 token 未拒绝: %d", rejected.StatusCode)
	}
	// Branch mismatch: authentic signature is accepted with ignored=true and no build created.
	devBody := []byte(`{"ref":"refs/heads/dev","after":"` + commit + `"}`)
	devMac := hmac.New(sha256.New, []byte(saved.Msg.WebhookSecret))
	devMac.Write(devBody)
	devSig := "sha256=" + hex.EncodeToString(devMac.Sum(nil))
	ignored := post(devBody, devSig, token)
	var ignoredPayload struct {
		Ignored bool   `json:"ignored"`
		Reason  string `json:"reason"`
	}
	_ = json.NewDecoder(ignored.Body).Decode(&ignoredPayload)
	_ = ignored.Body.Close()
	if ignored.StatusCode != http.StatusOK || !ignoredPayload.Ignored || ignoredPayload.Reason == "" {
		t.Fatalf("分支不符应忽略: %d %+v", ignored.StatusCode, ignoredPayload)
	}
	// RPC 手动触发：分支覆盖 + 记录触发提交。
	triggerCommit := strings.Repeat("0f9e8d7c", 8)
	triggered, err := sources.TriggerGitBuild(ctx, connect.NewRequest(&platformv1.TriggerGitBuildRequest{WorkspaceId: f.ws, ApplicationId: f.app, Branch: "develop", CommitSha: triggerCommit, AutoDeploy: true, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, IdempotencyKey: "rpc-trigger"}))
	if err != nil || triggered.Msg.Build.SourceType != "GIT" || triggered.Msg.Build.GitBranch != "develop" || triggered.Msg.Build.GitCommitSha != triggerCommit {
		t.Fatalf("手动触发: %v", err)
	}
	viewed, err := sources.GetGitSource(ctx, connect.NewRequest(&platformv1.GetGitSourceRequest{WorkspaceId: f.ws, ApplicationId: f.app}))
	if err != nil || viewed.Msg.Source.LastCommitSha != triggerCommit {
		t.Fatalf("触发记录: %v %q", err, viewed.Msg.Source.GetLastCommitSha())
	}
}

// 模板目录：ListTemplates 全量目录、DeployTemplate 一键部署（TEMPLATE 应用 + 已确认
// TCP 运行配置 + 直发镜像发布受理）、连接卡片掩码、审计揭示（明文仅凭揭示流程、
// viewer 可读掩码但揭示被拒）。
func TestProductCatalogServiceWiring(t *testing.T) {
	f := openWiringFixture(t, false, false)
	seedExecutionFixture(t, f, true)
	ctx := context.Background()
	catalogs := platformv1connect.NewCatalogServiceClient(f.client, f.base+"/api", f.csrf)
	// Check the built-in catalog, Redis fields and invalid categories.
	listed, err := catalogs.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{}))
	if err != nil || len(listed.Msg.Templates) != 10 {
		t.Fatalf("模板目录: %v %d", err, len(listed.Msg.GetTemplates()))
	}
	var redis *platformv1.CatalogTemplate
	for _, template := range listed.Msg.Templates {
		if template.Id == "redis" {
			redis = template
		}
	}
	if redis == nil || redis.RuntimeType != "TCP" || redis.Port != 6379 || len(redis.Variables) != 1 || !redis.Variables[0].Sensitive || !redis.Variables[0].AutoGenerate {
		t.Fatalf("redis 模板不完整: %+v", redis)
	}
	if _, err = catalogs.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{Category: "NOPE"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("未知分类未拒绝: %v", err)
	}
	// 一键部署：创建 TEMPLATE 应用、写入已确认 TCP 配置并受理直发镜像发布。
	// A rejected resource override must not reserve the application name.
	if _, err = catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "orders-redis", TemplateId: "redis", CpuLimitMilli: 1, IdempotencyKey: "bad-limits"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid template CPU: %v", err)
	}
	// A rejected override value must also fail before reserving the application name.
	if _, err = catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "orders-redis", TemplateId: "redis", Overrides: map[string]string{"REDIS_PASSWORD": "bad\x00value"}, IdempotencyKey: "bad-override"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid template override value: %v", err)
	}
	deployed, err := catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "orders-redis", TemplateId: "redis", IdempotencyKey: "deploy-redis"}))
	if err != nil || deployed.Msg.Application.Id == "" || deployed.Msg.Operation.Id == "" {
		t.Fatalf("模板部署: %v", err)
	}
	app := deployed.Msg.Application
	if app.DeployMode != "TEMPLATE" || app.TemplateId != "redis" || deployed.Msg.Operation.State == "" {
		t.Fatalf("模板部署视图不完整: %+v %+v", app, deployed.Msg.Operation)
	}
	if _, err = catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "orders-redis", TemplateId: "redis", IdempotencyKey: "deploy-redis"})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("在途部署重试应折叠或冲突: %v", err)
	}
	configs := platformv1connect.NewRuntimeConfigServiceClient(f.client, f.base+"/api", f.csrf)
	cfg, err := configs.GetRuntimeConfig(ctx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil || cfg.Msg.Config.Type != "TCP" || cfg.Msg.Config.Port != 6379 || !cfg.Msg.Config.Confirmed || cfg.Msg.Config.Revision != 1 {
		t.Fatalf("模板运行配置: %v %+v", err, cfg.Msg.GetConfig())
	}
	if len(cfg.Msg.Config.Variables) != 1 || cfg.Msg.Config.Variables[0].Name != "REDIS_PASSWORD" || cfg.Msg.Config.Variables[0].Value != "" || !cfg.Msg.Config.Variables[0].Sensitive || !cfg.Msg.Config.Variables[0].Configured {
		t.Fatalf("模板敏感变量泄露或状态丢失: %+v", cfg.Msg.Config.GetVariables())
	}
	// 连接卡片：TCP 应用没有默认域名，内网域名/端口完整，密码保持掩码。
	connection, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil {
		t.Fatalf("连接读取: %v", err)
	}
	card := connection.Msg.Connection
	if card.DefaultDomain != "" || card.InternalHost != "orders-redis-default.prod-wiring.svc.cluster.local" || card.ShortHost != "orders-redis-default" || card.ServicePort != 6379 || card.SecretsRevealed {
		t.Fatalf("TCP 连接卡片不完整: %+v", card)
	}
	if !card.Deployed || card.DeploymentName != "default" || card.TemplateImageTemplate != "docker.io/library/redis:{{version}}" || card.TemplateDefaultVersion != "8-alpine" || len(card.TemplateVersions) == 0 {
		t.Fatalf("TCP 连接卡片部署态或模板元数据不完整: %+v", card)
	}
	if card.TemplateName != "Redis" || card.ConnectionUrl != "redis://:********@orders-redis-default.prod-wiring.svc.cluster.local:6379/0" {
		t.Fatalf("模板连接串掩码不正确: %+v", card)
	}
	for _, field := range card.Fields {
		if field.Sensitive && field.Value != "" {
			t.Fatalf("未揭示前敏感字段必须为空: %+v", field)
		}
	}
	// 审计揭示：明文只凭 Reveal 暴露并记录 application.connection.reveal 审计。
	revealed, err := catalogs.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil || !revealed.Msg.Connection.SecretsRevealed {
		t.Fatalf("连接揭示: %v", err)
	}
	var password string
	for _, field := range revealed.Msg.Connection.Fields {
		if field.Name == "REDIS_PASSWORD" {
			password = field.Value
		}
	}
	if len(password) != 24 || !strings.Contains(revealed.Msg.Connection.ConnectionUrl, password) {
		t.Fatalf("揭示明文缺失: %q %+v", password, revealed.Msg.Connection.ConnectionUrl)
	}
	if strings.Contains(connection.Msg.Connection.String(), password) {
		t.Fatal("未揭示的响应包含明文密码")
	}
	var audited int64
	if err = f.product.DB.Table("audit_events").Where("action = ? AND object_id = ?", "application.connection.reveal", app.Id).Count(&audited).Error; err != nil || audited != 1 {
		t.Fatalf("揭示审计缺失: %v %d", err, audited)
	}
	// viewer：可读掩码卡片，揭示被拒。
	var suffix [4]byte
	if _, err = rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	viewerName := fmt.Sprintf("viewer-%x", suffix)
	identity := platformv1connect.NewIdentityServiceClient(f.client, f.base+"/api", f.csrf)

	// Account creation returns a single-use activation token.
	// 新账号凭令牌自设密码，再由管理员按用户名直接加入空间。
	createdViewer, err := identity.CreateUser(ctx, connect.NewRequest(&platformv1.CreateUserRequest{Username: viewerName}))
	if err != nil || createdViewer.Msg.ActivationToken == "" || createdViewer.Msg.User.Id == "" {
		t.Fatalf("viewer 建号: %v", err)
	}
	viewerID := createdViewer.Msg.User.Id
	if _, err = identity.CompletePasswordReset(ctx, connect.NewRequest(&platformv1.CompletePasswordResetRequest{Token: createdViewer.Msg.ActivationToken, NewPassword: "safe-viewer-password"})); err != nil {
		t.Fatalf("viewer 激活: %v", err)
	}
	workspaces := platformv1connect.NewWorkspaceServiceClient(f.client, f.base+"/api", f.csrf)
	if _, err = workspaces.AddWorkspaceMember(ctx, connect.NewRequest(&platformv1.AddWorkspaceMemberRequest{WorkspaceId: f.ws, Username: viewerName, Role: "member"})); err != nil {
		t.Fatalf("viewer 直接加入空间: %v", err)
	}
	viewerJar, _ := cookiejar.New(nil)
	viewer := &http.Client{Jar: viewerJar}
	viewerCSRF := testCSRFInterceptor(t, viewer, f.base)
	viewerIdentity := platformv1connect.NewIdentityServiceClient(viewer, f.base+"/api", viewerCSRF)
	if _, err = viewerIdentity.Login(ctx, connect.NewRequest(&platformv1.LoginRequest{Username: viewerName, Password: "safe-viewer-password"})); err != nil {
		t.Fatalf("viewer 登录: %v", err)
	}
	applications := platformv1connect.NewApplicationServiceClient(f.client, f.base+"/api", f.csrf)
	if _, err = applications.SetApplicationMember(ctx, connect.NewRequest(&platformv1.SetApplicationMemberRequest{WorkspaceId: f.ws, ApplicationId: app.Id, UserId: viewerID, Role: "viewer"})); err != nil {
		t.Fatalf("viewer 应用授权: %v", err)
	}
	viewerCatalog := platformv1connect.NewCatalogServiceClient(viewer, f.base+"/api", viewerCSRF)
	viewerCard, err := viewerCatalog.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil || viewerCard.Msg.Connection.SecretsRevealed {
		t.Fatalf("viewer 掩码读取: %v", err)
	}
	_, err = viewerCatalog.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if code := connect.CodeOf(err); code != connect.CodePermissionDenied && code != connect.CodeNotFound {
		// 授权层对无权揭示统一按 not_found 掩盖资源存在性；两种映射都属拒绝。
		t.Fatalf("viewer 揭示未拒绝: %v", err)
	}
	// HTTP 模板：默认域名按当前平台策略拼接，连接串使用 HTTPS 域名。
	httpDeployed, err := catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "vm-metrics", TemplateId: "victoriametrics", IdempotencyKey: "deploy-vm"}))
	if err != nil || httpDeployed.Msg.Application.Id == "" {
		t.Fatalf("HTTP 模板部署: %v", err)
	}
	httpCard, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: httpDeployed.Msg.Application.Id}))
	if err != nil || httpCard.Msg.Connection.DefaultDomain == "" || !strings.HasPrefix(httpCard.Msg.Connection.DefaultDomain, "vm-metrics-") || !strings.HasSuffix(httpCard.Msg.Connection.DefaultDomain, ".apps.example.com") {
		t.Fatalf("HTTP 默认域名: %v %+v", err, httpCard.Msg.GetConnection())
	}
	// 数据库目录接线：读取模板返回行状态与规范 spec JSON；自定义模板经 RPC
	// 创建后立即可读；停用模板对任何人不可新部署，已部署应用的连接卡片仍
	// 经 Lookup 渲染；重置恢复内置定义。
	got, err := catalogs.GetTemplate(ctx, connect.NewRequest(&platformv1.GetTemplateRequest{TemplateId: "redis"}))
	if err != nil || got.Msg.Template.Source != "BUILTIN" || !got.Msg.Template.Enabled || got.Msg.Template.Revision != 1 || got.Msg.Template.SortOrder != 20 || got.Msg.Template.ImageTemplate == "" || got.Msg.Template.ConnectionTemplate == "" || got.Msg.Template.BackupEngine != "REDIS" || got.Msg.Template.SpecJson == "" || got.Msg.Template.UpdatedAt == "" {
		t.Fatalf("数据库模板读取: %v %+v", err, got.Msg.GetTemplate())
	}
	created, err := catalogs.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: templateYAMLFor(t, "wiring-cache"), Enabled: true, SortOrder: 42}))
	if err != nil || created.Msg.Template.Source != "CUSTOM" || created.Msg.Template.SortOrder != 42 || created.Msg.Template.Revision != 1 || created.Msg.Template.SpecJson == "" {
		t.Fatalf("自定义模板创建: %v %+v", err, created.Msg.GetTemplate())
	}
	listed, err = catalogs.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{IncludeDisabled: true}))
	if err != nil || len(listed.Msg.Templates) != 11 {
		t.Fatalf("含自定义模板列表: %v %d", err, len(listed.Msg.GetTemplates()))
	}
	if _, err = catalogs.SetTemplateEnabled(ctx, connect.NewRequest(&platformv1.SetTemplateEnabledRequest{TemplateId: "redis", Enabled: false, ExpectedRevision: 1})); err != nil {
		t.Fatalf("停用 redis: %v", err)
	}
	_, err = catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "blocked-redis", TemplateId: "redis", IdempotencyKey: "deploy-blocked"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("停用模板部署未拒绝: %v", err)
	}
	stillCard, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil || stillCard.Msg.Connection.TemplateName != "Redis" || !strings.Contains(stillCard.Msg.Connection.ConnectionUrl, "********") {
		t.Fatalf("停用后已部署应用连接卡片: %v %+v", err, stillCard.Msg.GetConnection())
	}
	reset, err := catalogs.ResetBuiltinTemplate(ctx, connect.NewRequest(&platformv1.ResetBuiltinTemplateRequest{TemplateId: "redis"}))
	if err != nil || !reset.Msg.Template.Enabled || reset.Msg.Template.Revision != 3 { // seed 1 → 停用 2 → 重置 3
		t.Fatalf("重置内置模板: %v %+v", err, reset.Msg.GetTemplate())
	}
	if _, err = catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "blocked-cache", TemplateId: "wiring-cache", IdempotencyKey: "deploy-cache"})); err != nil {
		t.Fatalf("custom template deployment: %v", err)
	}
	if _, err = catalogs.DeleteTemplate(ctx, connect.NewRequest(&platformv1.DeleteTemplateRequest{TemplateId: "wiring-cache", ExpectedRevision: created.Msg.Template.Revision})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("deleting a referenced template: %v", err)
	}
	var catalogAudits int64
	if err = f.product.DB.Table("audit_events").Where("object_type = ?", "catalog_template").Count(&catalogAudits).Error; err != nil || catalogAudits < 3 {
		t.Fatalf("目录审计缺失: %v %d", err, catalogAudits)
	}
	envsResp, err := applications.ListApplicationEnvironments(ctx, connect.NewRequest(&platformv1.ListApplicationEnvironmentsRequest{WorkspaceId: f.ws, ApplicationId: app.Id}))
	if err != nil || len(envsResp.Msg.Environments) == 0 {
		t.Fatalf("获取应用环境列表失败: %v %+v", err, envsResp.Msg.GetEnvironments())
	}
	prodEnvID := envsResp.Msg.Environments[0].EnvironmentId
	// An empty slot exposes template metadata without default credentials.
	if _, err = applications.CreateApplicationDeployment(ctx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, Slug: "readonly", Name: "只读部署",
	})); err != nil {
		t.Fatalf("创建 readonly 部署失败: %v", err)
	}
	readonlyResp, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "readonly",
	}))
	if err != nil {
		t.Fatalf("读取 readonly 连接信息失败: %v", err)
	}
	readonlyCard := readonlyResp.Msg.Connection
	if readonlyCard.DeploymentName != "readonly" ||
		readonlyCard.InternalHost != "orders-redis-readonly.prod-wiring.svc.cluster.local" ||
		readonlyCard.ShortHost != "orders-redis-readonly" ||
		readonlyCard.Deployed || readonlyCard.ObservedState != "NOT_DEPLOYED" ||
		readonlyCard.ConfigRevision != 0 || readonlyCard.ServicePort != 0 || readonlyCard.RuntimeType != "" ||
		readonlyCard.ConnectionUrl != "" || len(readonlyCard.Fields) != 0 ||
		readonlyCard.TemplateImageTemplate == "" || readonlyCard.TemplateDefaultVersion == "" || len(readonlyCard.TemplateVersions) == 0 {
		t.Fatalf("未配置未发布 readonly 连接卡片不正确: %+v", readonlyCard)
	}
	var revealAuditBefore int64
	if err = f.product.DB.Table("audit_events").Where("action = ? AND object_id = ?", "application.connection.reveal", app.Id).Count(&revealAuditBefore).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = catalogs.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "readonly",
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("未发布 readonly 揭示凭据应返回 FailedPrecondition: %v", err)
	}
	var revealAuditAfter int64
	if err = f.product.DB.Table("audit_events").Where("action = ? AND object_id = ?", "application.connection.reveal", app.Id).Count(&revealAuditAfter).Error; err != nil || revealAuditAfter != revealAuditBefore {
		t.Fatalf("未发布揭示不应写入审计: before=%d after=%d err=%v", revealAuditBefore, revealAuditAfter, err)
	}
	// Cloning a config does not publish the slot.
	if _, err = applications.CreateApplicationDeployment(ctx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, Slug: "canary", Name: "灰度部署", CloneFromDeployment: "default",
	})); err != nil {
		t.Fatalf("创建 canary 部署失败: %v", err)
	}
	canaryDraftResp, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
	}))
	if err != nil {
		t.Fatalf("读取 canary 草稿连接信息失败: %v", err)
	}
	canaryDraft := canaryDraftResp.Msg.Connection
	if canaryDraft.DeploymentName != "canary" ||
		canaryDraft.InternalHost != "orders-redis-canary.prod-wiring.svc.cluster.local" ||
		canaryDraft.ShortHost != "orders-redis-canary" ||
		canaryDraft.ConfigRevision != 1 || canaryDraft.ConfigConfirmed ||
		canaryDraft.ServicePort != 6379 || canaryDraft.RuntimeType != "TCP" ||
		canaryDraft.Deployed || canaryDraft.ObservedState != "NOT_DEPLOYED" ||
		canaryDraft.ConnectionUrl != "" || len(canaryDraft.Fields) != 0 {
		t.Fatalf("已克隆未发布 canary 连接卡片不正确: %+v", canaryDraft)
	}
	if _, err = catalogs.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("已克隆未发布 canary 揭示凭据应返回 FailedPrecondition: %v", err)
	}
	// Verify independent credentials and audit metadata after publication.
	const canarySecret = "canary-distinct-secret24"
	if _, err = configs.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
		ExpectedRevision: 1, Confirmed: true, IdempotencyKey: "cfg-canary-confirm",
		Type: "TCP", Port: 6379, Replicas: 1,
		Command:   []string{"sh", "-c"},
		Args:      []string{`exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"`},
		Volumes:   []*platformv1.RuntimeVolume{{Name: "data", MountPath: "/data", SizeGib: 1}},
		Resources: &platformv1.RuntimeResources{CpuRequestMilli: 100, CpuLimitMilli: 500, MemoryRequestMib: 128, MemoryLimitMib: 256},
		Variables: []*platformv1.RuntimeVariableInput{{Name: "REDIS_PASSWORD", Value: canarySecret, Sensitive: true}},
	})); err != nil {
		t.Fatalf("保存 canary 运行配置失败: %v", err)
	}
	invClient := platformv1connect.NewInventoryServiceClient(f.client, f.base+"/api", f.csrf)
	execSummary, err := invClient.ResolveExecution(ctx, connect.NewRequest(&platformv1.ResolveExecutionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary", Runtime: true,
	}))
	if err != nil {
		t.Fatalf("解析 canary 执行策略失败: %v", err)
	}
	depClient := platformv1connect.NewDeploymentServiceClient(f.client, f.base+"/api", f.csrf)
	if _, err = depClient.CreateDeployment(ctx, connect.NewRequest(&platformv1.CreateDeploymentRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
		ImageRef: "docker.io/library/redis:8-alpine", RuntimeConfigRevision: 2,
		ExpectedPolicyRevision: execSummary.Msg.Summary.PolicyRevision,
		Expected:               &platformv1.ExpectedRuntime{Generation: 0, ConfigRevision: 2},
		IdempotencyKey:         "deploy-redis-canary",
	})); err != nil {
		t.Fatalf("部署 canary 失败: %v", err)
	}
	canaryLiveResp, err := catalogs.GetApplicationConnection(ctx, connect.NewRequest(&platformv1.GetApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
	}))
	if err != nil {
		t.Fatalf("读取已发布 canary 连接信息失败: %v", err)
	}
	canaryLive := canaryLiveResp.Msg.Connection
	if !canaryLive.Deployed || canaryLive.ConnectionUrl != "redis://:********@orders-redis-canary.prod-wiring.svc.cluster.local:6379/0" {
		t.Fatalf("已发布 canary 连接卡片不正确: %+v", canaryLive)
	}
	canaryRevealResp, err := catalogs.RevealApplicationConnection(ctx, connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{
		WorkspaceId: f.ws, ApplicationId: app.Id, EnvironmentId: prodEnvID, DeploymentName: "canary",
	}))
	if err != nil || !canaryRevealResp.Msg.Connection.SecretsRevealed {
		t.Fatalf("揭示 canary 连接凭据失败: %v", err)
	}
	var revealedCanarySecret string
	for _, field := range canaryRevealResp.Msg.Connection.Fields {
		if field.Name == "REDIS_PASSWORD" {
			revealedCanarySecret = field.Value
		}
	}
	if revealedCanarySecret != canarySecret || revealedCanarySecret == password {
		t.Fatalf("canary 揭示密码未隔离: got=%q default=%q", revealedCanarySecret, password)
	}
	var canaryRevealEvents []model.AuditEvent
	if err = f.product.DB.Where("action = ? AND object_id = ?", "application.connection.reveal", app.Id).Order("id DESC").Find(&canaryRevealEvents).Error; err != nil || len(canaryRevealEvents) == 0 {
		t.Fatalf("canary 揭示审计缺失: %v %d", err, len(canaryRevealEvents))
	}
	if canaryRevealEvents[0].Metadata["deployment_name"] != "canary" || canaryRevealEvents[0].Metadata["environment_id"] != prodEnvID {
		t.Fatalf("canary 揭示审计元数据不正确: %+v", canaryRevealEvents[0].Metadata)
	}
}

// templateYAMLFor derives a valid YAML declarative spec from the redis
// builtin so the catalog admin RPC round-trip exercises the YAML parsing path
// through the fully assembled server.
func templateYAMLFor(t *testing.T, id string) string {
	t.Helper()
	template, ok := catalog.BuiltinByID("redis")
	if !ok {
		t.Fatal("redis builtin missing")
	}
	template.ID = id
	template.Category = catalog.CategoryApp
	template.Name = "Custom " + id
	data, err := catalog.MarshalSpecJSON(template)
	if err != nil {
		t.Fatal(err)
	}
	yamlText, err := sigsyaml.JSONToYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	return string(yamlText)
}

// testCSRFInterceptor fetches a fresh CSRF token for the given session client
// and returns the matching connect client option.
func testCSRFInterceptor(t *testing.T, client *http.Client, base string) connect.ClientOption {
	t.Helper()
	response, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
			return next(ctx, r)
		}
	}))
}

// 容器终端：路由挂在会话中间件之后，未登录 401、跨源 403、合法升级返回错误
// 帧（无 worker 在线），且每次结果都写入 application.terminal 审计。
func TestProductTerminalWiring(t *testing.T) {
	f := openWiringFixture(t, true, false)
	if f.product.WorkerGateway == nil {
		t.Fatal("配置 worker CA 后网关必须装配")
	}
	clusterID := seedExecutionFixture(t, f, true)
	insertRuntimeStatePlacement(t, f, clusterID)
	terminalPath := f.base + "/ws/workspaces/" + f.ws + "/apps/" + f.app + "/terminal"
	// 未登录：无 Cookie 无 Origin → 401。
	anonymous, err := http.Get(terminalPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = anonymous.Body.Close()
	if anonymous.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录终端应 401: %d", anonymous.StatusCode)
	}
	// 已登录但跨源 Origin → 403。
	foreign, requestErr := http.NewRequest(http.MethodGet, terminalPath, nil)
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	foreign.Header.Set("Origin", "https://evil.example.com")
	rejected, err := f.client.Do(foreign)
	if err != nil {
		t.Fatal(err)
	}
	_ = rejected.Body.Close()
	if rejected.StatusCode != http.StatusForbidden {
		t.Fatalf("跨源终端应 403: %d", rejected.StatusCode)
	}
	// 合法同源升级：WebSocket 握手成功后，无 worker 在线应收到 WORKER_OFFLINE 错误帧。
	header := http.Header{}
	header.Set("Origin", f.base)
	parsed, err := url.Parse(f.base)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range f.client.Jar.Cookies(parsed) {
		header.Add("Cookie", cookie.Name+"="+cookie.Value)
	}
	wsURL := "ws" + strings.TrimPrefix(terminalPath, "http")
	connection, _, dialErr := websocket.DefaultDialer.Dial(wsURL, header)
	if dialErr != nil {
		t.Fatalf("终端升级被拒: %v", dialErr)
	}
	defer connection.Close()
	_, message, readErr := connection.ReadMessage()
	if readErr != nil {
		t.Fatalf("读取终端帧: %v", readErr)
	}
	var frame struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(message, &frame) != nil || frame.Type != "error" || frame.Message != "WORKER_OFFLINE" {
		t.Fatalf("终端首帧应报告 worker 离线: %s", message)
	}
	// Authenticated terminal session must emit an application.terminal audit record.
	var audited int64
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err = f.product.DB.Table("audit_events").Where("action = ?", "application.terminal").Count(&audited).Error; err != nil {
			t.Fatal(err)
		}
		if audited >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if audited < 1 {
		t.Fatalf("expected at least 1 application.terminal audit event, got %d", audited)
	}
}

// CompleteSourceUpload 解包校验整个源码归档，耗时贴近 UploadLifetime（10 分钟）：
// 它必须在公共入口上按自己的 10 分钟预算挂载，而不是落在 30s 业务超时里。
// 该路径经入口会话中间件可达（未登录 401），不再被 gin 兜底 404。
func TestCompleteSourceUploadMountsWithOwnTimeoutBudget(t *testing.T) {
	f := openWiringFixture(t, true, false)
	// 已登录 + CSRF：真实过程到达 Connect handler（返回带 code 的 JSON 错误），
	// 未知过程留在 gin 兜底 404（空响应体），以此区分挂载与否。
	probe := func(procedure string) (int, string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, f.base+"/api/platform.v1.SourceService/"+procedure, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", f.csrfToken)
		response, err := f.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(body)
	}
	status, body := probe("CompleteSourceUpload")
	if status == http.StatusNotFound && !strings.Contains(body, "\"code\"") {
		t.Fatalf("CompleteSourceUpload 未挂载到 Connect handler: %d %s", status, body)
	}
	missingStatus, missingBody := probe("NotARealProcedure")
	if missingStatus != http.StatusNotFound || strings.Contains(missingBody, "\"code\"") {
		t.Fatalf("未知 /api 过程应保持 gin 兜底 404: %d %q", missingStatus, missingBody)
	}
}

// SweepTransient applies the configured retention after the initial 90-day default.
func TestSweepTransientPrunesExpiredAuditEvents(t *testing.T) {
	f := openWiringFixture(t, true, false)
	now := time.Now().UTC()
	ctx := context.Background()
	insertAudit := func(marker string, ageDays int) {
		t.Helper()
		if err := f.product.DB.Exec(`INSERT INTO audit_events(action, object_type, object_id, result, created_at) VALUES(?,?,?,'SUCCESS',?)`,
			"test.audit.prune."+marker, "test", marker, now.AddDate(0, 0, -ageDays)).Error; err != nil {
			t.Fatal(err)
		}
	}
	countMarker := func(marker string) int64 {
		t.Helper()
		var count int64
		if err := f.product.DB.Table("audit_events").Where("object_id = ?", marker).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	// 未配置 retention：默认 90 天窗口，200 天前行清理，1 小时前行保留。
	insertAudit("default-expired", 200)
	insertAudit("default-fresh", 0)
	if err := f.product.SweepTransient(ctx); err != nil {
		t.Fatalf("SweepTransient: %v", err)
	}
	if countMarker("default-expired") != 0 {
		t.Fatal("超过默认保留窗口的审计行未被清理")
	}
	if countMarker("default-fresh") != 1 {
		t.Fatal("保留窗口内的审计行被误删")
	}
	// A one-day policy prunes the older row and keeps fresh events.
	if err := f.product.DB.Exec(`INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'audit.retention_days','1')`).Error; err != nil {
		t.Fatal(err)
	}
	insertAudit("configured-expired", 2)
	if err := f.product.SweepTransient(ctx); err != nil {
		t.Fatalf("SweepTransient: %v", err)
	}
	if countMarker("configured-expired") != 0 {
		t.Fatal("超过配置保留窗口的审计行未被清理")
	}
	if countMarker("default-fresh") != 1 {
		t.Fatal("配置保留窗口内的审计行被误删")
	}
}

// 网关注册 OnDisconnect 后，worker 断流回调可以安全触发（未知节点为空操作），
// 终端 Broker 的具体终结行为由 terminal 包测试覆盖。
func TestGatewayOnDisconnectWiredToTerminalBroker(t *testing.T) {
	f := openWiringFixture(t, true, false)
	if f.product.WorkerGateway == nil {
		t.Fatal("配置 worker CA 后网关必须装配")
	}
	onDisconnect := f.product.WorkerGateway.DisconnectCallback()
	if onDisconnect == nil {
		t.Fatal("网关 OnDisconnect 未接线到终端 Broker")
	}
	// 不存在的节点必须安全返回，不得 panic 或改动会话表。
	onDisconnect("node-not-connected")
	if got := f.product.terminalBroker.ActiveSessions(); got != 0 {
		t.Fatalf("未知节点回调后终端会话数 %d", got)
	}
}

// /readyz gates load-balancer routing: 200 while PostgreSQL and Redis answer,
// immediately 503 draining after MarkDraining, while /healthz keeps reporting
// liveness 200 throughout the drain.
func TestReadyzReflectsDependenciesAndDrain(t *testing.T) {
	f := openWiringFixture(t, false, false)
	serveAdmin := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		f.product.AdminHandler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder
	}
	// Ready: both live dependencies answer within the probe budget.
	readyz := serveAdmin("/readyz")
	if readyz.Code != http.StatusOK || readyz.Body.String() != `{"status":"ready"}` {
		t.Fatalf("readyz 应就绪: %d %s", readyz.Code, readyz.Body.String())
	}
	if contentType := readyz.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("readyz Content-Type: %q", contentType)
	}
	// Draining: readiness flips to 503 immediately, liveness stays 200.
	f.product.MarkDraining()
	draining := serveAdmin("/readyz")
	if draining.Code != http.StatusServiceUnavailable || draining.Body.String() != `{"status":"draining"}` {
		t.Fatalf("draining readyz 应 503: %d %s", draining.Code, draining.Body.String())
	}
	if contentType := draining.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("draining readyz Content-Type: %q", contentType)
	}
	stillAlive := serveAdmin("/healthz")
	if stillAlive.Code != http.StatusOK || stillAlive.Body.String() != `{"status":"ok"}` {
		t.Fatalf("draining healthz 应保持 200: %d %s", stillAlive.Code, stillAlive.Body.String())
	}
	if contentType := stillAlive.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("healthz Content-Type: %q", contentType)
	}
}

// gcDeleteHit records one inbound mock-registry request so the deleter test
// can assert the exact method, path, and credential presentation.
type gcDeleteHit struct{ method, path, authorization string }

// TestBuildArtifactDeleterDeletesThroughGuardedRegistryClient verifies that
// buildArtifactDeleter.Delete issues an authenticated DELETE of the digest
// pinned manifest through the same guarded registry client as the verifier:
// 202 succeeds, 404 is idempotent success, 405 maps to
// build.ErrArtifactDeleteUnsupported, a missing registry row is treated as
// already deleted, and invalid targets fail closed without network I/O.
func TestBuildArtifactDeleterDeletesThroughGuardedRegistryClient(t *testing.T) {
	db := testkit.OpenDatabase(t)
	if err := db.Create(&model.User{ID: "101", Username: "gc-root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.NewService(db, access, box)
	ctx := context.Background()
	digest := "sha256:" + strings.Repeat("a", 64)

	var mu sync.Mutex
	var hits []gcDeleteHit
	record := func(hit gcDeleteHit) {
		mu.Lock()
		defer mu.Unlock()
		hits = append(hits, hit)
	}
	manifestRequests := func() []gcDeleteHit {
		mu.Lock()
		defer mu.Unlock()
		var out []gcDeleteHit
		for _, hit := range hits {
			if strings.Contains(hit.path, "/manifests/") {
				out = append(out, hit)
			}
		}
		return out
	}

	// newDeleteStatusServer answers the OCI auth challenge and manifest
	// DELETE with a fixed status; credentials match the registered registry.
	newDeleteStatusServer := func(deleteStatus int) *httptest.Server {
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			record(gcDeleteHit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
			switch {
			case r.URL.Path == "/v2/":
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token",service="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			case r.URL.Path == "/token":
				if username, password, ok := r.BasicAuth(); !ok || username != "robot" || password != "registry-password" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"token":"gc-token","expires_in":60}`))
			case strings.Contains(r.URL.Path, "/manifests/"):
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(deleteStatus)
				if deleteStatus != http.StatusOK && deleteStatus != http.StatusAccepted {
					_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown","detail":{}}]}`))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}

	servers := map[string]*httptest.Server{
		"accepted":    newDeleteStatusServer(http.StatusAccepted),
		"gone":        newDeleteStatusServer(http.StatusNotFound),
		"unsupported": newDeleteStatusServer(http.StatusMethodNotAllowed),
	}
	registryTrust := x509.NewCertPool()
	for _, server := range servers {
		registryTrust.AddCert(server.Certificate())
	}
	// 白盒接缝：与核验器测试相同，真实删除器访问本地自签仓库时信任其证书。
	testRegistryTLS = &tls.Config{RootCAs: registryTrust, MinVersion: tls.VersionTLS12}
	t.Cleanup(func() { testRegistryTLS = nil })

	reader := &artifactReader{db: db, inventory: inv, netPolicy: testLoopbackRegistryPolicy()}
	deleter := buildArtifactDeleter{reader: reader}
	var acceptedRegistryID, acceptedRepository string
	for name, server := range servers {
		registry, err := inv.CreateRegistry(ctx, authorization.Principal{UserID: "101", AuthVersion: 1}, inventory.RegistryInput{Name: "GC仓库-" + name, URL: server.URL, Username: "robot", Password: "registry-password"})
		if err != nil {
			t.Fatal(err)
		}
		if name == "accepted" {
			acceptedRegistryID = registry.ID
			acceptedRepository = strings.TrimPrefix(server.URL, "https://") + "/tenant/app"
		}
		repository := strings.TrimPrefix(server.URL, "https://") + "/tenant/app"
		before := len(manifestRequests())
		deleteErr := deleter.Delete(ctx, registry.ID, repository, digest)
		requests := manifestRequests()[before:]
		switch name {
		case "accepted":
			if deleteErr != nil {
				t.Fatalf("202删除应成功: %v", deleteErr)
			}
			if len(requests) != 1 || requests[0].method != http.MethodDelete || requests[0].path != "/v2/tenant/app/manifests/"+digest {
				t.Fatalf("删除请求=%#v", requests)
			}
			if requests[0].authorization != "Bearer gc-token" {
				t.Fatalf("删除请求未携带交换令牌=%q", requests[0].authorization)
			}
		case "gone":
			if deleteErr != nil {
				t.Fatalf("404应按幂等成功处理: %v", deleteErr)
			}
		case "unsupported":
			if !errors.Is(deleteErr, build.ErrArtifactDeleteUnsupported) {
				t.Fatalf("405期望ErrArtifactDeleteUnsupported: %v", deleteErr)
			}
		}
	}

	// Invalid targets fail closed without any network I/O: foreign-host
	// repository and non-sha256 digest never reach the mock registries.
	before := len(manifestRequests())
	if err := deleter.Delete(ctx, acceptedRegistryID, "attacker.example/tenant/app", digest); !errors.Is(err, registryclient.ErrInvalid) {
		t.Fatalf("跨主机仓库期望ErrInvalid: %v", err)
	}
	if err := deleter.Delete(ctx, acceptedRegistryID, acceptedRepository, "deadbeef"); !errors.Is(err, registryclient.ErrInvalid) {
		t.Fatalf("非法digest期望ErrInvalid: %v", err)
	}
	if len(manifestRequests()) != before {
		t.Fatal("非法目标不得发起任何 manifest 网络请求")
	}
	// A registry row that is already gone is treated as idempotent success so
	// the DB row may converge to PRUNED.
	if err := deleter.Delete(ctx, "999999", acceptedRepository, digest); err != nil {
		t.Fatalf("登记仓库已删除应视为幂等成功: %v", err)
	}
}

// TestPlatformOpsRoutesWiredAndAdminGated verifies the three platform-ops RPCs
// (CheckPlatformUpgrade / PruneBuildCache / TriggerPlatformUpgrade) are
// registered on the assembled server and reject non-admins before any worker
// relay. The release feed points at a local mock so no external network is
// touched.
func TestPlatformOpsRoutesWiredAndAdminGated(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://github.com/yumme-dev/yumme/releases/tag/v9.9.9","published_at":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(releases.Close)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	product, err := openWithDatabase(context.Background(), db, Config{RedisAddress: redis, PublicBaseURL: base, MasterKey: key(53), SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true, UpgradeReleasesURL: releases.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	var suffix [4]byte
	if _, err = rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("platops-%x", suffix)
	viewerName := fmt.Sprintf("platopsviewer-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:beef::%x:%x]:5000", suffix[:2], suffix[2:])
	if _, err = product.Identity.InitializeAdmin(context.Background(), username, "safe-integration-password"); err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)

	login := func(name, password string) platformv1connect.InventoryServiceClient {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		response, err := client.Get(base + "/auth/csrf")
		if err != nil {
			t.Fatal(err)
		}
		var bootstrap struct {
			CSRFToken string `json:"csrfToken"`
		}
		if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		csrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
				r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
				return next(ctx, r)
			}
		}))
		identity := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
		if _, err = identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: name, Password: password})); err != nil {
			t.Fatal(err)
		}
		return platformv1connect.NewInventoryServiceClient(client, base+"/api", csrf)
	}

	// Admin session; also create and activate a regular user for the
	// non-admin rejection assertions.
	adminJar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: adminJar}
	response, err := adminClient.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	adminCsrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
			return next(ctx, r)
		}
	}))
	identity := platformv1connect.NewIdentityServiceClient(adminClient, base+"/api", adminCsrf)
	if _, err = identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "safe-integration-password"})); err != nil {
		t.Fatal(err)
	}
	created, err := identity.CreateUser(context.Background(), connect.NewRequest(&platformv1.CreateUserRequest{Username: viewerName}))
	if err != nil || created.Msg.ActivationToken == "" {
		t.Fatalf("viewer 建号: %v", err)
	}
	if _, err = identity.CompletePasswordReset(context.Background(), connect.NewRequest(&platformv1.CompletePasswordResetRequest{Token: created.Msg.ActivationToken, NewPassword: "safe-viewer-password"})); err != nil {
		t.Fatalf("viewer 激活: %v", err)
	}
	admin := login(username, "safe-integration-password")
	viewer := login(viewerName, "safe-viewer-password")

	// Non-admins are rejected on all three routes: a missing registration
	// would surface as Unimplemented instead of PermissionDenied.
	if _, err = viewer.CheckPlatformUpgrade(context.Background(), connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer版本检查=%v", err)
	}
	if _, err = viewer.PruneBuildCache(context.Background(), connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer缓存清理=%v", err)
	}
	if _, err = viewer.TriggerPlatformUpgrade(context.Background(), connect.NewRequest(&platformv1.TriggerPlatformUpgradeRequest{TargetVersion: "v0.3.0"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer触发升级=%v", err)
	}

	// Admin reaches the real handlers: the release check answers from the
	// local mock without a configured policy (worker not ready yet).
	checked, err := admin.CheckPlatformUpgrade(context.Background(), connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{}))
	if err != nil {
		t.Fatalf("管理员版本检查=%v", err)
	}
	if checked.Msg.LatestVersion != "v9.9.9" || checked.Msg.CheckError != "" || checked.Msg.WorkerReady || checked.Msg.WorkerReason != "请先接入集群并完成注册。" {
		t.Fatalf("版本检查=%#v", checked.Msg)
	}
	if _, err = admin.PruneBuildCache(context.Background(), connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未配置策略的缓存清理=%v", err)
	}

	// Configure a minimal default environment so the upgrade target validation
	// (which runs after the admin+environment gate) is exercised end to end.
	if err = db.Exec(`INSERT INTO clusters(id,name,worker_id) VALUES(301,'默认集群','platops-worker')`).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`INSERT INTO registries(id,name,url) VALUES(401,'默认仓库','https://registry.example.com') ON CONFLICT (id) DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`INSERT INTO environments(id,slug,name,build_cluster_id,registry_id,base_domain,is_default) VALUES(501,'prod','生产环境',301,401,'apps.example.com',TRUE)`).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(501,301,TRUE)`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = admin.TriggerPlatformUpgrade(context.Background(), connect.NewRequest(&platformv1.TriggerPlatformUpgradeRequest{TargetVersion: "latest"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法目标版本=%v", err)
	}
}

// 数据库备份接线：装配后的服务器在 /api 暴露 BackupService；postgres 模板
// 应用读取到 supported=true / engine=POSTGRES，策略保存与回读走完整装配
// （真实 PG/Redis、内存对象存储、目录域内置模板）。
func TestProductBackupServiceWiring(t *testing.T) {
	f := openWiringFixture(t, false, false)
	seedExecutionFixture(t, f, true)
	ctx := context.Background()
	catalogs := platformv1connect.NewCatalogServiceClient(f.client, f.base+"/api", f.csrf)
	deployed, err := catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: f.ws, Name: "orders-postgres", TemplateId: "postgres", IdempotencyKey: "deploy-postgres"}))
	if err != nil || deployed.Msg.Application.Id == "" {
		t.Fatalf("postgres 模板部署: %v", err)
	}
	backups := platformv1connect.NewBackupServiceClient(f.client, f.base+"/api", f.csrf)
	supported, err := backups.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: f.ws, ApplicationId: deployed.Msg.Application.Id, DeploymentId: testkit.DeploymentID(t, f.product.DB, deployed.Msg.Application.Id, "", "default")}))
	if err != nil || !supported.Msg.Supported || supported.Msg.Engine != "POSTGRES" || supported.Msg.Policy != nil {
		t.Fatalf("备份策略支持读取: %v %+v", err, supported.Msg)
	}
	saved, err := backups.SaveBackupPolicy(ctx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{WorkspaceId: f.ws, ApplicationId: deployed.Msg.Application.Id, DeploymentId: testkit.DeploymentID(t, f.product.DB, deployed.Msg.Application.Id, "", "default"), Enabled: true, CronExpr: "0 2 * * *", RetentionCount: 7}))
	if err != nil || saved.Msg.Policy == nil || saved.Msg.Policy.Revision != 1 || !saved.Msg.Policy.Enabled || saved.Msg.Policy.Engine != "POSTGRES" || saved.Msg.Policy.NextRunAt == "" {
		t.Fatalf("备份策略保存: %v %+v", err, saved.Msg.GetPolicy())
	}
	reread, err := backups.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: f.ws, ApplicationId: deployed.Msg.Application.Id, DeploymentId: testkit.DeploymentID(t, f.product.DB, deployed.Msg.Application.Id, "", "default")}))
	if err != nil || reread.Msg.Policy == nil || reread.Msg.Policy.CronExpr != "0 2 * * *" || reread.Msg.Policy.RetentionCount != 7 {
		t.Fatalf("备份策略回读: %v %+v", err, reread.Msg.GetPolicy())
	}
	// 非数据库模板应用仍如实返回不支持；传输授权路由常量与派发路径必须一致。
	plain, err := backups.GetBackupPolicy(ctx, connect.NewRequest(&platformv1.GetBackupPolicyRequest{WorkspaceId: f.ws, ApplicationId: f.app, DeploymentId: testkit.DeploymentID(t, f.product.DB, f.app, "", "default")}))
	if err != nil || plain.Msg.Supported || plain.Msg.UnsupportedReason == "" {
		t.Fatalf("非数据库模板应返回不支持: %v %+v", err, plain.Msg)
	}
	if transport.BackupGrantUploadPath != backup.TransferUploadPath || transport.BackupGrantDownloadPath != backup.TransferDownloadPath {
		t.Fatal("备份授权路由常量与领域派发路径不一致")
	}
}

// Exercise updates against already mounted routes, including recovery through
// the original password session when external login has been disabled.
func TestRuntimeAuthenticationPolicy(t *testing.T) {
	f := openWiringFixture(t, false, true)
	client := platformv1connect.NewInventoryServiceClient(f.client, f.base+"/api", f.csrf)
	ctx := context.Background()
	for revision, enabled := range []bool{false, true} {
		result, err := client.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{
			AuditRetentionDays: 45, OauthEnabled: &enabled, OauthOfflineMaxDays: 7, ExpectedRevision: int64(revision),
		}))
		if err != nil {
			t.Fatal(err)
		}
		policy := result.Msg.Setting
		if policy.OauthEnabled != enabled || policy.OauthOfflineMaxDays != 7 || policy.Revision != int64(revision+1) {
			t.Fatalf("unexpected saved policy: %+v", policy)
		}
		for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp"} {
			response, err := f.client.Get(f.base + path)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			want := http.StatusNotFound
			if enabled {
				want = http.StatusOK
			}
			if response.StatusCode != want {
				t.Fatalf("%s status=%d want=%d", path, response.StatusCode, want)
			}
		}
		response, err := f.client.Get(f.base + "/auth/oidc/status")
		if err != nil {
			t.Fatal(err)
		}
		var status map[string]bool
		err = json.NewDecoder(response.Body).Decode(&status)
		response.Body.Close()
		if err != nil || status["enabled"] != enabled {
			t.Fatalf("unexpected login status: %v %v", status, err)
		}
	}
}

func testLoopbackRegistryPolicy() *netguard.Policy {
	return netguard.NewPolicy(&netguard.Config{Allowlists: map[netguard.Purpose]netguard.Allowlist{netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}}}})
}

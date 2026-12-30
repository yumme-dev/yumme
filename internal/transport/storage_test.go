package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	storagedomain "github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
)

// storageTestEnv 装配 StorageTargetHandler：真实数据库 + 本机假 S3 + 放行回环
// HTTP 的 netguard 策略。admin/member 两个服务器分别注入不同身份；返回值附带
// 假 S3 的 storage.fake.internal 端点供外部目标使用。
func storageTestEnv(t *testing.T) (platformv1connect.StorageTargetServiceClient, platformv1connect.StorageTargetServiceClient, *storagedomain.Service, string) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, user := range []model.User{
		{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		{ID: "102", Username: "member", PasswordHash: "hash"},
	} {
		if err := db.Create(&user).Error; err != nil {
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
	fake := &storageFakeS3{objects: map[string][]byte{}, allowedAccessKeyIDs: map[string]bool{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.allowAccessKey("test-ak-id-1234")
	fake.allowAccessKey("builtin-ak")
	fake.allowAccessKey("rotated-key-9999") // RPC 更新测试轮换后的访问密钥 ID。
	policy := netguard.NewPolicy(&netguard.Config{
		Resolver: storageFixedResolver{},
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeStorage: {PrivateCIDRs: storageCIDRs(t, "127.0.0.0/8"), AllowHTTP: true},
		},
	})
	builtinStore, err := objectstore.NewS3(objectstore.Config{
		Endpoint: server.URL, Bucket: "test-bucket", AccessKey: "builtin-ak", SecretKey: "builtin-sk", AllowLocalHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	service := storagedomain.NewService(db, access, box, policy, builtinStore, storagedomain.BuiltinInfo{Name: "主存储", Provider: "RUSTFS", Endpoint: server.URL, Region: "us-east-1", Bucket: "test-bucket"})
	_, handler := NewStorageTargetHandler(service, zap.NewNop())
	principal := func(p authorization.Principal) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), p)))
		}))
	}
	adminServer := principal(authorization.Principal{UserID: "101", AuthVersion: 1})
	memberServer := principal(authorization.Principal{UserID: "102", AuthVersion: 1})
	t.Cleanup(func() { adminServer.Close(); memberServer.Close() })
	admin := platformv1connect.NewStorageTargetServiceClient(adminServer.Client(), adminServer.URL)
	member := platformv1connect.NewStorageTargetServiceClient(memberServer.Client(), memberServer.URL)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	return admin, member, service, fmt.Sprintf("http://storage.fake.internal:%d", port)
}

// storageFakeS3 复用最小 S3 路由；凭据校验与 domains/storage 测试一致。
type storageFakeS3 struct {
	mu                  sync.Mutex
	objects             map[string][]byte
	allowedAccessKeyIDs map[string]bool
}

func (f *storageFakeS3) allowAccessKey(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowedAccessKeyIDs[id] = true
}

func (f *storageFakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.allowedAccessKeyIDs[storageAccessKeyID(r)] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>SignatureDoesNotMatch</Code></Error>`)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
	switch {
	case r.Method == http.MethodHead && r.URL.Path == "/test-bucket":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objects[key] = data
		w.Header().Set("ETag", `"put"`)
	case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
		_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodGet:
		data, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodHead:
		data, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

// storageAccessKeyID 提取 SigV4 Authorization 头中的访问密钥 ID。
func storageAccessKeyID(r *http.Request) string {
	const scheme = "AWS4-HMAC-SHA256 "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, scheme) {
		return ""
	}
	for _, field := range strings.Fields(strings.TrimPrefix(auth, scheme)) {
		if credential, ok := strings.CutPrefix(field, "Credential="); ok {
			return strings.SplitN(credential, "/", 2)[0]
		}
	}
	return ""
}

// storageFixedResolver 让 netguard 把 storage.fake.internal 解析到回环地址。
type storageFixedResolver struct{}

// storageCIDRs 构造 netguard allowlist 的回环 CIDR。
func storageCIDRs(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	prefixes, err := netguard.ParseCIDRs(entries)
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	return prefixes
}

func (storageFixedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if host == "storage.fake.internal" {
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// TestStorageTargetRPCRoundTrip 走真实 Connect 协议验证完整生命周期。
func TestStorageTargetRPCRoundTrip(t *testing.T) {
	admin, member, _, endpoint := storageTestEnv(t)
	ctx := t.Context()
	created, err := admin.CreateStorageTarget(ctx, connect.NewRequest(&platformv1.CreateStorageTargetRequest{
		Name: "RPC 目标", Provider: "RUSTFS", Endpoint: endpoint, Region: "us-east-1",
		Bucket: "test-bucket", Prefix: "rpc/", PathStyle: true,
		AccessKey: "test-ak-id-1234", SecretKey: "test-ak-secret-5678", EncryptionMode: "OPTIONAL",
	}))
	if err != nil {
		t.Fatalf("创建: %v", err)
	}
	target := created.Msg.Target
	if target.Id == "" || target.AccessKeyHint != "****1234" || target.Revision != 1 || target.Status != "ACTIVE" || target.IsBuiltin {
		t.Fatalf("创建响应=%+v", target)
	}
	if strings.Contains(created.Msg.String(), "test-ak-secret-5678") {
		t.Fatal("响应泄漏凭据")
	}
	list, err := admin.ListStorageTargets(ctx, connect.NewRequest(&platformv1.ListStorageTargetsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Msg.Targets) != 2 || list.Msg.Targets[0].Id != "builtin" || !list.Msg.Targets[0].IsBuiltin {
		t.Fatalf("列表应含内置条目: %+v", list.Msg.Targets)
	}
	got, err := admin.GetStorageTarget(ctx, connect.NewRequest(&platformv1.GetStorageTargetRequest{StorageTargetId: target.Id}))
	if err != nil || got.Msg.Target.Id != target.Id {
		t.Fatalf("读取: %+v,%v", got.Msg, err)
	}
	// 成员可以读取可用目标（备份页的目标选择）。
	available, err := member.ListAvailableStorageTargets(ctx, connect.NewRequest(&platformv1.ListAvailableStorageTargetsRequest{}))
	if err != nil {
		t.Fatalf("成员读取可用目标: %v", err)
	}
	if len(available.Msg.Targets) != 2 || available.Msg.Targets[0].Name != "主存储" {
		t.Fatalf("可用目标=%+v", available.Msg.Targets)
	}
	// 更新：停用并轮换凭据（optional 字段显式设置）。
	rotated := "rotated-key-9999"
	updated, err := admin.UpdateStorageTarget(ctx, connect.NewRequest(&platformv1.UpdateStorageTargetRequest{
		StorageTargetId: target.Id, Name: target.Name, Endpoint: target.Endpoint, Region: target.Region,
		Bucket: target.Bucket, Prefix: target.Prefix, PathStyle: true, EncryptionMode: "OPTIONAL",
		Status: "DISABLED", ExpectedRevision: 1, AccessKey: &rotated, SecretKey: &rotated,
	}))
	if err != nil {
		t.Fatalf("更新: %v", err)
	}
	if updated.Msg.Target.Status != "DISABLED" || updated.Msg.Target.AccessKeyHint != "****9999" || updated.Msg.Target.Revision != 2 {
		t.Fatalf("更新响应=%+v", updated.Msg.Target)
	}
	// 探测已保存目标：成功后返回 verified_revision。
	tested, err := admin.TestStorageTarget(ctx, connect.NewRequest(&platformv1.TestStorageTargetRequest{StorageTargetId: target.Id, ExpectedRevision: 2}))
	if err != nil || !tested.Msg.Ok || tested.Msg.VerifiedRevision != 2 || tested.Msg.TestedAt == "" {
		t.Fatalf("探测: %+v,%v", tested.Msg, err)
	}
	// 删除。
	if _, err := admin.DeleteStorageTarget(ctx, connect.NewRequest(&platformv1.DeleteStorageTargetRequest{StorageTargetId: target.Id, ExpectedRevision: 2})); err != nil {
		t.Fatalf("删除: %v", err)
	}
	if _, err := admin.GetStorageTarget(ctx, connect.NewRequest(&platformv1.GetStorageTargetRequest{StorageTargetId: target.Id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("删除后读取=%v", err)
	}
}

// TestStorageTargetStrictUnknownField 验证未知 wire 字段被 ValidationInterceptor 拒绝。
func TestStorageTargetStrictUnknownField(t *testing.T) {
	admin, _, _, _ := storageTestEnv(t)
	unknown := protowire.AppendTag(nil, 99, protowire.VarintType)
	unknown = protowire.AppendVarint(unknown, 1)
	request := &platformv1.CreateStorageTargetRequest{Name: "x", Provider: "S3", Endpoint: "https://example.com", Bucket: "bucket", AccessKey: "ak", SecretKey: "sk"}
	request.ProtoReflect().SetUnknown(unknown)
	if _, err := admin.CreateStorageTarget(t.Context(), connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("未知字段应返回 InvalidArgument: %v", err)
	}
}

// TestStorageTargetPermissions 验证非管理员被拒绝、匿名不可见。
func TestStorageTargetPermissions(t *testing.T) {
	admin, member, _, endpoint := storageTestEnv(t)
	ctx := t.Context()
	if _, err := member.ListStorageTargets(ctx, connect.NewRequest(&platformv1.ListStorageTargetsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("成员列表=%v", err)
	}
	if _, err := member.CreateStorageTarget(ctx, connect.NewRequest(&platformv1.CreateStorageTargetRequest{Name: "x", Provider: "S3", Endpoint: endpoint, Bucket: "test-bucket", AccessKey: "ak", SecretKey: "sk"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("成员创建=%v", err)
	}
	if _, err := member.TestStorageTarget(ctx, connect.NewRequest(&platformv1.TestStorageTargetRequest{StorageTargetId: "builtin"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("成员探测=%v", err)
	}
	if _, err := admin.ListStorageTargets(ctx, connect.NewRequest(&platformv1.ListStorageTargetsRequest{})); err != nil {
		t.Fatalf("管理员列表: %v", err)
	}
}

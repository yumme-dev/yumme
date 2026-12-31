package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const (
	testBucket     = "test-bucket"
	testHost       = "storage.fake.internal"
	testAKID       = "test-ak-id-1234"
	testAKSecret   = "test-ak-secret-5678"
	testCronPolicy = `INSERT INTO database_backup_policies
		(workspace_id, application_id, environment_id, deployment_id, engine, enabled, cron_expr, retention_count, storage_target_id)
		VALUES (1, 1, 1, 1, 'POSTGRES', FALSE, '0 2 * * *', 7, ?)`
	testInsertBackup = `INSERT INTO database_backups
		(workspace_id, application_id, environment_id, deployment_id, cluster_id, engine, state, storage_target_id)
		VALUES (1, 1, 1, 1, 1, 'POSTGRES', ?, ?)`
)

// fakeS3 是只覆盖 Check 所需路由的最小 S3 服务器：HeadBucket 与单次 Put/Get/Head/Delete。
// 它会校验 SigV4 Authorization 头中的访问密钥 ID，不在允许名单上的请求返回 403，
// 以便测试“凭据无效”的探测路径。
type fakeS3 struct {
	mu                  sync.Mutex
	objects             map[string][]byte
	allowedAccessKeyIDs map[string]bool
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	t.Helper()
	fake := &fakeS3{objects: map[string][]byte{}, allowedAccessKeyIDs: map[string]bool{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return fake, server
}

func (f *fakeS3) allowAccessKey(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowedAccessKeyIDs[id] = true
}

// accessKeyID 提取 SigV4 Authorization 头中的访问密钥 ID（Credential 字段的首段）。
func accessKeyID(r *http.Request) string {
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

func (f *fakeS3) key(r *http.Request) string {
	return strings.TrimPrefix(r.URL.Path, "/"+testBucket+"/")
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.allowedAccessKeyIDs[accessKeyID(r)] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>SignatureDoesNotMatch</Code></Error>`)
		return
	}
	switch {
	case r.Method == http.MethodHead && r.URL.Path == "/"+testBucket:
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objects[f.key(r)] = data
		w.Header().Set("ETag", `"put"`)
	case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
		_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodGet:
		data, ok := f.objects[f.key(r)]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodHead:
		data, ok := f.objects[f.key(r)]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	case r.Method == http.MethodDelete:
		delete(f.objects, f.key(r))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

// fixedResolver 让 netguard 把测试主机名解析到回环地址，从而走完整的
// 解析-校验-直连路径而不是绕过 DNS 检查。
type fixedResolver struct {
	answers map[string][]net.IP
}

func (r fixedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r.answers[host]; ok {
		addrs := make([]net.IPAddr, 0, len(ips))
		for _, ip := range ips {
			addrs = append(addrs, net.IPAddr{IP: ip})
		}
		return addrs, nil
	}
	return nil, fmt.Errorf("no such host %s", host)
}

type environment struct {
	db            *gorm.DB
	service       *Service
	strict        *Service // 无任何 allowlist 的默认策略：回环 HTTP 全部拒绝
	noBuiltin     *Service
	fake          *fakeS3
	hostEndpoint  string
	ipEndpoint    string
	admin, member authorization.Principal
}

func setup(t *testing.T) environment {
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
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	fake, server := newFakeS3(t)
	fake.allowAccessKey(testAKID)
	fake.allowAccessKey("builtin-ak")
	resolver := fixedResolver{answers: map[string][]net.IP{testHost: {net.IPv4(127, 0, 0, 1)}}}
	policy := netguard.NewPolicy(&netguard.Config{
		Resolver: resolver,
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeStorage: {
				PrivateCIDRs: mustCIDRs(t, "127.0.0.0/8"),
				AllowHTTP:    true,
			},
		},
	})
	builtinStore, err := objectstore.NewS3(objectstore.Config{
		Endpoint: server.URL, Bucket: testBucket, AccessKey: "builtin-ak", SecretKey: "builtin-sk", AllowLocalHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	builtinInfo := BuiltinInfo{Name: "主存储", Provider: "RUSTFS", Endpoint: server.URL, Region: "us-east-1", Bucket: testBucket}
	return environment{
		db:           db,
		service:      NewService(db, access, box, policy, builtinStore, builtinInfo),
		strict:       NewService(db, access, box, netguard.NewPolicy(nil), builtinStore, builtinInfo),
		noBuiltin:    NewService(db, access, box, policy, nil, BuiltinInfo{}),
		fake:         fake,
		hostEndpoint: fmt.Sprintf("http://%s:%d", testHost, server.Listener.Addr().(*net.TCPAddr).Port),
		ipEndpoint:   server.URL,
		admin:        authorization.Principal{UserID: "101", AuthVersion: 1},
		member:       authorization.Principal{UserID: "102", AuthVersion: 1},
	}
}

func mustCIDRs(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	prefixes, err := netguard.ParseCIDRs(entries)
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	return prefixes
}

func createTarget(t *testing.T, env environment, overrides ...func(*CreateInput)) Target {
	t.Helper()
	input := CreateInput{
		Name: "外部备份存储", Provider: "RUSTFS", Endpoint: env.hostEndpoint, Region: "us-east-1",
		Bucket: testBucket, Prefix: "", PathStyle: true, AccessKey: testAKID, SecretKey: testAKSecret,
	}
	for _, override := range overrides {
		override(&input)
	}
	target, err := env.service.Create(t.Context(), env.admin, input)
	if err != nil {
		t.Fatalf("创建存储目标: %v", err)
	}
	return target
}

// TestBuiltinVirtualItem 校验内置存储只读条目的完整形状与保护规则。
func TestBuiltinVirtualItem(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	targets, err := env.service.List(ctx, env.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].ID != BuiltinTargetID || !targets[0].IsBuiltin || targets[0].Status != StatusActive || targets[0].EncryptionMode != EncryptionOptional || targets[0].AccessKeyHint != "" || targets[0].Revision != 0 {
		t.Fatalf("内置虚拟条目形状不符: %+v", targets)
	}
	if targets[0].Name != "主存储" || targets[0].Provider != "RUSTFS" {
		t.Fatalf("内置元数据应来自 BuiltinInfo: %+v", targets[0])
	}
	got, err := env.service.Get(ctx, env.admin, BuiltinTargetID)
	if err != nil || got.ID != BuiltinTargetID || !got.IsBuiltin {
		t.Fatalf("Get builtin=%+v,%v", got, err)
	}
	rotation := "新名称"
	if _, err := env.service.Update(ctx, env.admin, BuiltinTargetID, UpdateInput{Name: rotation, Status: StatusActive}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("修改内置目标应拒绝: %v", err)
	}
	if err := env.service.Delete(ctx, env.admin, BuiltinTargetID, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("删除内置目标应拒绝: %v", err)
	}
	if _, err := env.service.Create(ctx, env.admin, CreateInput{Name: BuiltinTargetID, Provider: "S3", Endpoint: env.ipEndpoint, Bucket: testBucket, AccessKey: testAKID, SecretKey: testAKSecret}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("保留名称 builtin 应拒绝创建: %v", err)
	}
	result, err := env.service.Test(ctx, env.admin, TestInput{StorageTargetID: BuiltinTargetID})
	if err != nil || !result.OK || result.TestedAt.IsZero() {
		t.Fatalf("内置探测=%+v,%v", result, err)
	}
	// 未配置内置存储的部署：虚拟条目与解析全部不可用。
	if targets, err := env.noBuiltin.List(ctx, env.admin); err != nil || len(targets) != 0 {
		t.Fatalf("无内置存储时 List 应为空: %+v,%v", targets, err)
	}
	if _, err := env.noBuiltin.Get(ctx, env.admin, BuiltinTargetID); !errors.Is(err, objectstore.ErrUnavailable) {
		t.Fatalf("无内置存储 Get=%v", err)
	}
	if _, err := env.noBuiltin.ResolveForWrite(ctx, nil); !errors.Is(err, objectstore.ErrUnavailable) {
		t.Fatalf("无内置存储 ResolveForWrite=%v", err)
	}
	if _, err := env.noBuiltin.Test(ctx, env.admin, TestInput{StorageTargetID: BuiltinTargetID}); !errors.Is(err, objectstore.ErrUnavailable) {
		t.Fatalf("无内置存储 Test=%v", err)
	}
}

// TestPermissions 校验管理面 RBAC 与 ListAvailable 的成员可读性。
func TestPermissions(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	for _, call := range []func() error{
		func() error { _, err := env.service.List(ctx, env.member); return err },
		func() error { _, err := env.service.Get(ctx, env.member, BuiltinTargetID); return err },
		func() error {
			_, err := env.service.Create(ctx, env.member, CreateInput{Name: "x", Provider: "S3", Endpoint: env.ipEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"})
			return err
		},
		func() error {
			_, err := env.service.Update(ctx, env.member, "1", UpdateInput{Name: "x", Status: StatusActive, ExpectedRevision: 1})
			return err
		},
		func() error { return env.service.Delete(ctx, env.member, "1", 0) },
		func() error { _, err := env.service.Test(ctx, env.member, TestInput{}); return err },
	} {
		if err := call(); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("非管理员操作应拒绝: %v", err)
		}
	}
	// ListAvailable 只要求已认证身份。
	if _, err := env.service.ListAvailable(ctx, env.member); err != nil {
		t.Fatalf("成员读取可用目标: %v", err)
	}
	// 未认证身份连可用目标列表也读不到：Do 会先拒绝空 principal。
	anon := authorization.Principal{}
	if _, err := env.service.ListAvailable(ctx, anon); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("未认证读取可用目标=%v", err)
	}
}

// TestCreateValidationAndEncryption 校验创建校验、凭据加密与审计。
func TestCreateValidationAndEncryption(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	base := CreateInput{Name: "合法目标", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: testAKID, SecretKey: testAKSecret}
	for name, bad := range map[string]CreateInput{
		"空名称":    {Name: "  ", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"带首尾空白":  {Name: " x ", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"未知类型":   {Name: "x", Provider: "FTP", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"端点无主机":  {Name: "x", Provider: "S3", Endpoint: "http:///path", Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"端点带路径":  {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint + "/sub", Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"端点带查询":  {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint + "?a=b", Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"},
		"坏桶名":    {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: "Bad_Bucket", AccessKey: "ak", SecretKey: "sk"},
		"坏前缀":    {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, Prefix: "../escape", AccessKey: "ak", SecretKey: "sk"},
		"缺访问密钥":  {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, SecretKey: "sk"},
		"缺访问密钥值": {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak"},
		"坏加密模式":  {Name: "x", Provider: "S3", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk", EncryptionMode: "MAYBE"},
	} {
		if _, err := env.service.Create(ctx, env.admin, bad); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("%s 应返回 ErrInvalid: %v", name, err)
		}
	}
	target, err := env.service.Create(ctx, env.admin, func() CreateInput {
		input := base
		input.PathStyle = false
		input.Prefix = "/backups/db1/"
		input.EncryptionMode = EncryptionRequired
		return input
	}())
	if err != nil {
		t.Fatal(err)
	}
	if target.Revision != 1 || target.VerifiedAt != nil || target.VerifiedRevision != 0 || target.Status != StatusActive || target.Prefix != "backups/db1" || target.PathStyle {
		t.Fatalf("创建结果形状不符: %+v", target)
	}
	if target.AccessKeyHint != "****"+"1234" {
		t.Fatalf("掩码提示不符: %q", target.AccessKeyHint)
	}
	var ciphertext string
	if err := env.db.Raw(`SELECT encrypted_credentials FROM storage_targets WHERE id = ?`, target.ID).Row().Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ciphertext, "ENC(v1.") || !strings.HasSuffix(ciphertext, ")") || strings.Contains(ciphertext, testAKSecret) {
		t.Fatal("数据库必须保存 ENC(v1.……) 密文且不含明文凭据")
	}
	data, _ := json.Marshal(target)
	if strings.Contains(string(data), testAKSecret) || strings.Contains(string(data), testAKID) {
		t.Fatal("视图泄漏凭据")
	}
	var events []model.AuditEvent
	if err := env.db.Where("action = ?", "storage.target.create").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ObjectID != target.ID {
		t.Fatalf("缺少创建审计事件: %+v", events)
	}
	if eventJSON, _ := json.Marshal(events); strings.Contains(string(eventJSON), testAKSecret) {
		t.Fatal("审计泄漏凭据")
	}
	if _, err := env.service.Create(ctx, env.admin, base); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重名应冲突: %v", err)
	}
	short, err := env.service.Create(ctx, env.admin, func() CreateInput {
		input := base
		input.Name = "短密钥"
		input.AccessKey = "ab"
		return input
	}())
	if err != nil || short.AccessKeyHint != "****" {
		t.Fatalf("短密钥掩码=%q,%v", short.AccessKeyHint, err)
	}
}

// TestUpdateLocationImmutabilityAndRotation 校验位置冻结、凭据轮换与 verified 重置。
func TestUpdateLocationImmutabilityAndRotation(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	target := createTarget(t, env)
	other := "https://other.example.com:9000"
	currentRevision := target.Revision
	current := target
	rotate := func(name string, mutate func(*UpdateInput)) (Target, error) {
		input := UpdateInput{Name: current.Name, Endpoint: current.Endpoint, Region: current.Region, Bucket: current.Bucket, Prefix: current.Prefix, PathStyle: current.PathStyle, EncryptionMode: current.EncryptionMode, Status: current.Status, ExpectedRevision: currentRevision}
		mutate(&input)
		updated, err := env.service.Update(ctx, env.admin, target.ID, input)
		if err == nil {
			current, currentRevision = updated, updated.Revision
		}
		return updated, err
	}
	// 有未删除备份引用时位置全部冻结。
	insertBackupRow(t, env.db, target.ID, "RUNNING")
	accessKey, secretKey := "NEWKEY1234", "NEWSECRET5678"
	for name, mutate := range map[string]func(*UpdateInput){
		"改端点":   func(i *UpdateInput) { i.Endpoint = other },
		"改区域":   func(i *UpdateInput) { i.Region = "us-west-2" },
		"改桶":    func(i *UpdateInput) { i.Bucket = "other-bucket" },
		"改前缀":   func(i *UpdateInput) { i.Prefix = "new/prefix" },
		"改寻址风格": func(i *UpdateInput) { i.PathStyle = false },
	} {
		if _, err := rotate(name, mutate); !errors.Is(err, authorization.ErrConflict) {
			t.Fatalf("%s 在被引用时应冲突: %v", name, err)
		}
	}
	// 引用存在时凭据轮换、名称、模式与状态仍然允许。
	updated, err := rotate("轮换凭据", func(i *UpdateInput) {
		i.AccessKey = &accessKey
		i.SecretKey = &secretKey
	})
	if err != nil {
		t.Fatalf("轮换凭据: %v", err)
	}
	if updated.AccessKeyHint != "****1234" || updated.Revision != target.Revision+1 || updated.VerifiedAt != nil {
		t.Fatalf("轮换结果=%+v", updated)
	}
	// 备份进入 DELETED 后位置可以变更，但必须同时提供新凭据。
	if err := env.db.Exec(`UPDATE database_backups SET state = 'DELETED' WHERE storage_target_id = ?`, target.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := rotate("改端点无凭据", func(i *UpdateInput) { i.Endpoint = other }); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("改端点缺少凭据应拒绝: %v", err)
	}
	onlyAccess := accessKey
	if _, err := rotate("只提供一半凭据", func(i *UpdateInput) {
		i.Endpoint = other
		i.AccessKey = &onlyAccess
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("半份凭据应拒绝: %v", err)
	}
	if _, err := rotate("过期修订", func(i *UpdateInput) { i.ExpectedRevision = currentRevision - 1 }); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期修订应冲突: %v", err)
	}
	moved, err := rotate("换位置并换凭据", func(i *UpdateInput) {
		i.Endpoint = other
		i.AccessKey = &accessKey
		i.SecretKey = &secretKey
	})
	if err != nil || moved.Endpoint != other || moved.VerifiedAt != nil || moved.VerifiedRevision != 0 {
		t.Fatalf("换位置=%+v,%v", moved, err)
	}
	// 名称与状态修改不影响 verified：先标 verified，再做纯名称修改。
	if verifiedRevision, err := env.service.markVerified(ctx, moved.ID, moved.Revision); err != nil || verifiedRevision != moved.Revision {
		t.Fatalf("标记已验证=%d,%v", verifiedRevision, err)
	}
	renamed, err := rotate("纯名称修改", func(i *UpdateInput) { i.Name = "改名后的存储" })
	if err != nil || renamed.VerifiedAt == nil || renamed.VerifiedRevision != moved.Revision {
		t.Fatalf("名称修改不应重置 verified=%+v,%v", renamed, err)
	}
	disabled, err := rotate("停用", func(i *UpdateInput) { i.Name = "改名后的存储"; i.Status = StatusDisabled })
	if err != nil || disabled.Status != StatusDisabled {
		t.Fatalf("停用=%+v,%v", disabled, err)
	}
	if _, err := env.service.Update(ctx, env.admin, "999999", UpdateInput{Name: "x", Status: StatusActive, ExpectedRevision: 1}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("更新不存在的目标=%v", err)
	}
}

// TestUpdateInputGuards 校验 Update 与 Create 的守卫对齐：保留名称与必填乐观锁。
func TestUpdateInputGuards(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	target := createTarget(t, env)
	base := func(mutate func(*UpdateInput)) UpdateInput {
		input := UpdateInput{Name: target.Name, Endpoint: target.Endpoint, Region: target.Region, Bucket: target.Bucket, Prefix: target.Prefix, PathStyle: target.PathStyle, EncryptionMode: target.EncryptionMode, Status: target.Status, ExpectedRevision: target.Revision}
		mutate(&input)
		return input
	}
	if _, err := env.service.Update(ctx, env.admin, target.ID, base(func(i *UpdateInput) { i.Name = BuiltinTargetID })); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("Update 保留名称 builtin 应拒绝: %v", err)
	}
	if _, err := env.service.Update(ctx, env.admin, target.ID, base(func(i *UpdateInput) { i.ExpectedRevision = 0 })); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("Update 缺少乐观锁版本号应拒绝: %v", err)
	}
	if _, err := env.service.Update(ctx, env.admin, target.ID, base(func(i *UpdateInput) { i.ExpectedRevision = -1 })); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("Update 负版本号应拒绝: %v", err)
	}
	// 合法输入仍可通过，确认守卫只拦非法值。
	updated, err := env.service.Update(ctx, env.admin, target.ID, base(func(i *UpdateInput) { i.Name = "守卫对齐后的目标" }))
	if err != nil || updated.Name != "守卫对齐后的目标" || updated.Revision != target.Revision+1 {
		t.Fatalf("合法更新=%+v,%v", updated, err)
	}
}

// TestDeleteGuards 校验删除的引用保护、修订检查与内置保护。
func TestDeleteGuards(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	target := createTarget(t, env)
	if err := env.service.Delete(ctx, env.admin, BuiltinTargetID, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("删除内置=%v", err)
	}
	if err := env.service.Delete(ctx, env.admin, "not-a-number", 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法 ID=%v", err)
	}
	if err := env.service.Delete(ctx, env.admin, "999999", 0); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("删除不存在的目标=%v", err)
	}
	// 备份计划引用 → 拒绝。
	if err := env.db.Exec(testCronPolicy, target.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.service.Delete(ctx, env.admin, target.ID, target.Revision); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("计划引用应阻止删除: %v", err)
	}
	if err := env.db.Exec(`DELETE FROM database_backup_policies WHERE storage_target_id = ?`, target.ID).Error; err != nil {
		t.Fatal(err)
	}
	// 未删除备份引用 → 拒绝；修订过期 → 拒绝。
	insertBackupRow(t, env.db, target.ID, "SUCCEEDED")
	if err := env.service.Delete(ctx, env.admin, target.ID, target.Revision); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("备份引用应阻止删除: %v", err)
	}
	if err := env.service.Delete(ctx, env.admin, target.ID, target.Revision+99); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("删除的过期修订应冲突: %v", err)
	}
	// 已删除备份不再占用目标。
	if err := env.db.Exec(`UPDATE database_backups SET state = 'DELETED' WHERE storage_target_id = ?`, target.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.service.Delete(ctx, env.admin, target.ID, target.Revision); err != nil {
		t.Fatalf("删除目标: %v", err)
	}
	if _, err := env.service.Get(ctx, env.admin, target.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("删除后读取=%v", err)
	}
	var events []model.AuditEvent
	if err := env.db.Where("action = ?", "storage.target.delete").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ObjectID != target.ID {
		t.Fatalf("缺少删除审计事件: %+v", events)
	}
}

// TestSavedAndDraftProbe 校验草稿与已保存目标的探测、netguard 拦截与修订护栏。
func TestSavedAndDraftProbe(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	var count int64
	if err := env.db.Table("storage_targets").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	// 草稿探测：合法 → OK 且不落库。
	draft := TestInput{Provider: "RUSTFS", Endpoint: env.hostEndpoint, Bucket: testBucket, PathStyle: true, AccessKey: testAKID, SecretKey: testAKSecret}
	result, err := env.service.Test(ctx, env.admin, draft)
	if err != nil || !result.OK || result.VerifiedRevision != 0 {
		t.Fatalf("草稿探测=%+v,%v", result, err)
	}
	if err := env.db.Table("storage_targets").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("草稿探测不应写库: %d,%v", count, err)
	}
	if _, err := env.service.Test(ctx, env.admin, TestInput{Provider: "FTP", Endpoint: env.hostEndpoint, Bucket: testBucket, AccessKey: "ak", SecretKey: "sk"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("草稿坏类型=%v", err)
	}
	// 默认策略（无 allowlist）拦截回环 HTTP：出站边界校验直接拒绝输入。
	if _, err := env.strict.Test(ctx, env.admin, func() TestInput {
		input := draft
		input.Endpoint = env.ipEndpoint
		return input
	}()); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("netguard 应拦截草稿探测: %v", err)
	}
	// 已保存目标探测：成功后写入 verified_at/verified_revision。
	target := createTarget(t, env)
	result, err = env.service.Test(ctx, env.admin, TestInput{StorageTargetID: target.ID, ExpectedRevision: target.Revision})
	if err != nil || !result.OK || result.VerifiedRevision != target.Revision {
		t.Fatalf("已保存探测=%+v,%v", result, err)
	}
	verified, err := env.service.Get(ctx, env.admin, target.ID)
	if err != nil || verified.VerifiedAt == nil || verified.VerifiedRevision != target.Revision {
		t.Fatalf("verified 未写入=%+v,%v", verified, err)
	}
	var events []model.AuditEvent
	if err := env.db.Where("action = ?", "storage.target.test").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 { // 草稿 + 已保存
		t.Fatalf("缺少探测审计事件: %d", len(events))
	}
	// 过期修订探测直接冲突。
	if _, err := env.service.Test(ctx, env.admin, TestInput{StorageTargetID: target.ID, ExpectedRevision: target.Revision + 5}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("探测的过期修订应冲突: %v", err)
	}
	// 探测期间目标被并发修改：不得给新修订伪造 verified。
	if _, err := env.service.Update(ctx, env.admin, target.ID, UpdateInput{Name: "并发改名", Endpoint: target.Endpoint, Region: target.Region, Bucket: target.Bucket, Prefix: target.Prefix, PathStyle: target.PathStyle, EncryptionMode: target.EncryptionMode, Status: target.Status, ExpectedRevision: target.Revision}); err != nil {
		t.Fatal(err)
	}
	verifiedRevision, err := env.service.markVerified(ctx, target.ID, target.Revision)
	if err != nil || verifiedRevision != 0 {
		t.Fatalf("并发修改后不得验证旧修订=%d,%v", verifiedRevision, err)
	}
	stale, err := env.service.Get(ctx, env.admin, target.ID)
	// 名称修改不影响既有验证状态：verified 仍是探测成功时写入的旧修订；
	// 过期的 markVerified 不得把它改写到新修订。
	if err != nil || stale.VerifiedAt == nil || stale.VerifiedRevision != target.Revision {
		t.Fatalf("并发修改后 verified 应保持旧修订=%+v,%v", stale, err)
	}
	// 凭据坏掉的目标探测返回失败结果而不是错误。
	broken := createTarget(t, env, func(input *CreateInput) {
		input.Name = "坏凭据目标"
		input.AccessKey = "wrong-ak"
		input.SecretKey = "wrong-sk"
	})
	failed, err := env.service.Test(ctx, env.admin, TestInput{StorageTargetID: broken.ID})
	if err != nil || failed.OK || failed.Message == "" {
		t.Fatalf("坏凭据探测=%+v,%v", failed, err)
	}
}

// TestResolveSemantics 校验内置解析与 DISABLED 目标的读写差异。
func TestResolveSemantics(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	blank := ""
	builtin := BuiltinTargetID
	for _, id := range []*string{nil, &blank, &builtin} {
		resolved, err := env.service.ResolveForWrite(ctx, id)
		if err != nil || !resolved.IsBuiltin || resolved.EncryptionRequired || resolved.Store == nil || resolved.ID != BuiltinTargetID {
			t.Fatalf("内置解析 id=%v: %+v,%v", id, resolved, err)
		}
		resolved.Close() // 内置 Close 必须可以安全调用。
		if _, _, err := resolved.Store.Open(ctx, "missing"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("内置存储应可用: %v", err)
		}
	}
	target := createTarget(t, env, func(input *CreateInput) { input.EncryptionMode = EncryptionRequired })
	resolved, err := env.service.ResolveForWrite(ctx, &target.ID)
	if err != nil || resolved.IsBuiltin || !resolved.EncryptionRequired || resolved.Name != target.Name {
		t.Fatalf("外部解析=%+v,%v", resolved, err)
	}
	if _, err := resolved.Store.Put(ctx, "probe/object", bytes.NewReader([]byte("v"))); err != nil {
		t.Fatalf("外部存储应可写: %v", err)
	}
	resolved.Close()
	// DISABLED：写拒绝（含 ErrConflict 语义），读允许。
	if _, err := env.service.Update(ctx, env.admin, target.ID, UpdateInput{Name: target.Name, Endpoint: target.Endpoint, Region: target.Region, Bucket: target.Bucket, Prefix: target.Prefix, PathStyle: target.PathStyle, EncryptionMode: target.EncryptionMode, Status: StatusDisabled, ExpectedRevision: target.Revision}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.ResolveForWrite(ctx, &target.ID); !errors.Is(err, ErrTargetDisabled) || !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("DISABLED 写入=%v", err)
	}
	readable, err := env.service.ResolveForRead(ctx, &target.ID)
	if err != nil || readable.IsBuiltin || !readable.EncryptionRequired || readable.Store == nil {
		t.Fatalf("DISABLED 读取应可用=%+v,%v", readable, err)
	}
	readable.Close()
	missing := "999999"
	if _, err := env.service.ResolveForRead(ctx, &missing); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("缺失目标=%v", err)
	}
	junk := "junk"
	if _, err := env.service.ResolveForRead(ctx, &junk); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法 ID=%v", err)
	}
	// 默认策略拦截回环端点：对 ACTIVE 外部目标的解析失败（DISABLED 检查在前，
	// 所以这里要用新的活动目标）。
	active := createTarget(t, env, func(input *CreateInput) { input.Name = "严格策略目标" })
	if _, err := env.strict.ResolveForWrite(ctx, &active.ID); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("netguard 应拦截外部解析: %v", err)
	}
}

// TestListAvailableExcludesDisabled 校验可用目标列表的组合规则。
func TestListAvailableExcludesDisabled(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	active := createTarget(t, env, func(input *CreateInput) { input.Name = "活动目标" })
	disabled := createTarget(t, env, func(input *CreateInput) {
		input.Name = "停用目标"
		input.Provider = "MINIO"
	})
	if _, err := env.service.Update(ctx, env.admin, disabled.ID, UpdateInput{Name: disabled.Name, Endpoint: disabled.Endpoint, Region: disabled.Region, Bucket: disabled.Bucket, Prefix: disabled.Prefix, PathStyle: disabled.PathStyle, EncryptionMode: disabled.EncryptionMode, Status: StatusDisabled, ExpectedRevision: disabled.Revision}); err != nil {
		t.Fatal(err)
	}
	summaries, err := env.service.ListAvailable(ctx, env.member)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 || summaries[0].ID != BuiltinTargetID || !summaries[0].IsBuiltin || summaries[1].ID != active.ID {
		t.Fatalf("可用目标=%+v", summaries)
	}
	for _, summary := range summaries {
		if summary.Status != StatusActive {
			t.Fatalf("可用列表混入非 ACTIVE 目标: %+v", summary)
		}
	}
	// 无内置存储时只剩活动外部目标。
	summaries, err = env.noBuiltin.ListAvailable(ctx, env.member)
	if err != nil || len(summaries) != 1 || summaries[0].ID != active.ID {
		t.Fatalf("无内置存储的可用目标=%+v,%v", summaries, err)
	}
}

// TestAuditNeverCarriesCredentials 汇总校验全部审计事件不含凭据明文。
func TestAuditNeverCarriesCredentials(t *testing.T) {
	env := setup(t)
	ctx := t.Context()
	target := createTarget(t, env)
	if _, err := env.service.Test(ctx, env.admin, TestInput{StorageTargetID: target.ID}); err != nil {
		t.Fatal(err)
	}
	if err := env.service.Delete(ctx, env.admin, target.ID, target.Revision+1); err == nil {
		t.Fatal("过期修订删除应失败")
	}
	var events []model.AuditEvent
	if err := env.db.Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(events)
	if strings.Contains(string(data), testAKSecret) || strings.Contains(string(data), testAKID) || strings.Contains(string(data), env.hostEndpoint) {
		t.Fatal("审计事件泄漏凭据或端点")
	}
}

func insertBackupRow(t *testing.T, db *gorm.DB, targetID, state string) {
	t.Helper()
	if err := db.Exec(testInsertBackup, state, targetID).Error; err != nil {
		t.Fatalf("插入备份引用: %v", err)
	}
}

func TestStorageQueriesAvoidPostgresBigintCast(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("?"+"::bigint")) {
			t.Errorf("PostgreSQL cast in %s", file)
		}
	}
}

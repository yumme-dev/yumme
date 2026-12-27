package runtimeconfig

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

func setupUnbound(t *testing.T) (*Service, *gorm.DB, authorization.Principal) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{&model.User{ID: "101", Username: "admin", PasswordHash: "hash", InstanceAdmin: true, AuthVersion: 1}, &model.Workspace{ID: "201", Name: "空间", Slug: "space"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "gateway"}} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	return NewService(db, access, box), db, authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true}
}
func setup(t *testing.T) (*Service, *gorm.DB, authorization.Principal) {
	s, db, p := setupUnbound(t)
	for _, q := range []string{
		"INSERT INTO environments(id,slug,name,registry_id,is_default) VALUES(10,'prod','Production',601,TRUE)",
		"INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(10,501,TRUE)",
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	testkit.SeedDeployments(t, db)
	for _, slug := range []string{"worker", "canary", "spare"} {
		if err := db.Exec("INSERT INTO application_deployments(workspace_id,application_id,environment_id,cluster_id,slug,name,address_suffix) VALUES (201,301,10,501,?,?,'abc123')", slug, slug).Error; err != nil {
			t.Fatal(err)
		}
	}
	return s, db, p
}
func TestSuggestedConfigAndImmutableSecretVersions(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	suggested, err := s.Get(ctx, p, "201", "301")
	if err != nil || suggested.Revision != 0 || suggested.Confirmed {
		t.Fatalf("建议配置错误:%#v %v", suggested, err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}, {Name: "PASSWORD", Value: "private-secret-value", Sensitive: true}}
	input.Files = []runtimeconfig.FileInput{{Path: "/app/config.json", Content: "{\"private\":true}", Sensitive: true}}
	first, err := s.Save(ctx, p, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}
	public, _ := json.Marshal(first)
	if bytes.Contains(public, []byte("private-secret-value")) || bytes.Contains(public, []byte("private\\\"")) {
		t.Fatalf("DTO泄露秘密:%s", public)
	}
	var raw record
	if err := db.First(&raw, "application_id = ? AND revision = ?", "301", 1).Error; err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw.Spec, []byte("private-secret-value")) {
		t.Fatal("数据库存明文秘密")
	}
	input.ExpectedRevision = 1
	input.Variables[0].Value = "updated"
	input.Variables[1].Value = ""
	input.Variables[1].KeepExisting = true
	input.Files[0].Content = ""
	input.Files[0].KeepExisting = true
	second, err := s.Save(ctx, p, "201", "301", input)
	if err != nil || second.Revision != 2 {
		t.Fatalf("第二版错误:%v", err)
	}
	old, _, err := s.GetRevisionForSlot(ctx, p, "201", "301", "", "default", 1)
	if err != nil || old.Variables[0].Value != "hello" {
		t.Fatal("保存覆盖历史版本")
	}
	var material runtimeconfig.Materialized
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		material, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", "default", 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if material.Variables["PASSWORD"] != "private-secret-value" || material.Files["/app/config.json"] != "{\"private\":true}" {
		t.Fatal("保留秘密未绑定版本重新加密")
	}
	if _, err := s.Save(ctx, p, "201", "301", input); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("旧revision未冲突:%v", err)
	}
}
func TestKeepExistingCannotAccumulateBeyondFinalSizeLimit(t *testing.T) {
	s, _, p := setup(t)
	input := runtimeconfig.DefaultInput()
	oneMiB := string(bytes.Repeat([]byte("x"), 1<<20))
	input.Files = []runtimeconfig.FileInput{{Path: "/app/a", Content: oneMiB, Sensitive: true}, {Path: "/app/b", Content: oneMiB, Sensitive: true}}
	if _, err := s.Save(context.Background(), p, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	input.ExpectedRevision = 1
	input.Files = []runtimeconfig.FileInput{{Path: "/app/a", Sensitive: true, KeepExisting: true}, {Path: "/app/b", Sensitive: true, KeepExisting: true}, {Path: "/app/c", Content: "extra", Sensitive: true}}
	if _, err := s.Save(context.Background(), p, "201", "301", input); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("保留旧值绕过总量: %v", err)
	}
}

func TestConcurrentSaveUsesApplicationLock(t *testing.T) {
	s, db, p := setup(t)
	otherAccess, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	other := NewService(db, otherAccess, s.box)
	var wg sync.WaitGroup
	result := make(chan error, 2)
	for _, service := range []*Service{s, other} {
		wg.Add(1)
		go func(service *Service) {
			defer wg.Done()
			_, err := service.Save(context.Background(), p, "201", "301", runtimeconfig.DefaultInput())
			result <- err
		}(service)
	}
	wg.Wait()
	close(result)
	winners := 0
	for err := range result {
		if err == nil {
			winners++
		} else if !errors.Is(err, authorization.ErrConflict) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("并发保存成功%d次", winners)
	}
}
func TestConfigPermissionsAndUnconfirmedDeployment(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	for _, v := range []any{&model.User{ID: "102", Username: "viewer", PasswordHash: "hash", AuthVersion: 1}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: model.WorkspaceMemberRole}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "102", Role: model.ApplicationViewer}} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	viewer := authorization.Principal{UserID: "102", AuthVersion: 1}
	if _, err := s.Get(ctx, viewer, "201", "301"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, viewer, "201", "301", runtimeconfig.DefaultInput()); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal("查看者可写配置")
	}
	if _, err := s.Get(ctx, p, "other-space", "301"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal("跨空间可读配置")
	}
	if _, err := s.Save(ctx, p, "201", "301", runtimeconfig.DefaultInput()); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, err := s.MaterializeForDeploymentSlot(tx, "201", "301", "", "default", 1)
		return err
	}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("未确认配置可部署")
	}
}
func TestValidateRejectsUnsafePathsAndConflicts(t *testing.T) {
	cases := []func(*runtimeconfig.Input){
		func(i *runtimeconfig.Input) { i.Port = 0 }, func(i *runtimeconfig.Input) { i.Probe.Path = "https://evil.test/health" }, func(i *runtimeconfig.Input) { i.Domains = []string{"127.0.0.1"} }, func(i *runtimeconfig.Input) { i.Domains = []string{"*.example.com"} },
		func(i *runtimeconfig.Input) { i.Domains = []string{"１２７．０．０．１"} },
		func(i *runtimeconfig.Input) {
			i.Files = []runtimeconfig.FileInput{{Path: "/app/data"}, {Path: "/app/data-foo"}, {Path: "/app/data/x"}}
		},
		func(i *runtimeconfig.Input) { i.Files = []runtimeconfig.FileInput{{Path: "/app/../etc/passwd"}} }, func(i *runtimeconfig.Input) { i.Files = []runtimeconfig.FileInput{{Path: "/proc/self/environ"}} },
		func(i *runtimeconfig.Input) {
			i.Files = []runtimeconfig.FileInput{{Path: "/app/data/config"}}
			i.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/app/data", SizeGiB: 1}}
		},
		func(i *runtimeconfig.Input) {
			i.Variables = []runtimeconfig.VariableInput{{Name: "SECRET", Sensitive: true, KeepExisting: true, Value: "mask"}}
		},
		func(i *runtimeconfig.Input) { i.Type = runtimeconfig.TypeWorker }, func(i *runtimeconfig.Input) { i.Resources.CPULimitMilli = 1 },
	}
	for index, mutate := range cases {
		input := runtimeconfig.DefaultInput()
		mutate(&input)
		if _, err := runtimeconfig.Validate(input); err == nil {
			t.Fatalf("危险配置%d未拒绝", index)
		}
	}
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	if _, err := runtimeconfig.Validate(input); err != nil {
		t.Fatal(err)
	}
	input = runtimeconfig.DefaultInput()
	input.Domains = []string{"WWW.Example.COM."}
	got, err := runtimeconfig.Validate(input)
	if err != nil || got.Domains[0] != "www.example.com" {
		t.Fatal("域名未规范化")
	}
}

// TestLatestRevisionFacts 验证跨域版本事实的语义：空应用返回零值、最新版本含
// 未确认草稿、确认状态如实返回——部署域期望校验与构建域冻结校验共用本方法。
func TestLatestRevisionFacts(t *testing.T) {
	s, _, p := setup(t)
	ctx := context.Background()
	revision, confirmed, err := s.LatestRevision(s.db.WithContext(ctx), "201", "301")
	if err != nil || revision != 0 || confirmed {
		t.Fatalf("空应用语义错误: %d %t %v", revision, confirmed, err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	if _, err := s.Save(ctx, p, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	revision, confirmed, err = s.LatestRevision(s.db.WithContext(ctx), "201", "301")
	if err != nil || revision != 1 || !confirmed {
		t.Fatalf("已确认版本事实错误: %d %t %v", revision, confirmed, err)
	}
	input.ExpectedRevision = 1
	input.Confirmed = false
	if _, err := s.Save(ctx, p, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	revision, confirmed, err = s.LatestRevision(s.db.WithContext(ctx), "201", "301")
	if err != nil || revision != 2 || confirmed {
		t.Fatalf("草稿版本事实错误: %d %t %v", revision, confirmed, err)
	}
}

func TestRestoreRevisionKeepsDraftHistoryAndRestoresSensitiveValues(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	base := runtimeconfig.DefaultInput()
	base.Confirmed = true
	base.Variables = []runtimeconfig.VariableInput{{Name: "TOKEN", Sensitive: true, Value: "original-secret"}}
	if _, err := s.Save(ctx, p, "201", "301", base); err != nil {
		t.Fatal(err)
	}
	draft := base
	draft.ExpectedRevision = 1
	draft.Variables = []runtimeconfig.VariableInput{{Name: "TOKEN", Sensitive: true, Value: "draft-secret"}}
	if _, err := s.Save(ctx, p, "201", "301", draft); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "default", 1, 3, "stale"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期草稿应被拒绝：%v", err)
	}
	restored, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "default", 1, 2, "restore")
	if err != nil || restored.Revision != 3 || len(restored.Variables) != 1 || restored.Variables[0].Value != "" {
		t.Fatalf("恢复后的公开配置 = %#v, %v", restored, err)
	}
	replayed, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "default", 1, 2, "restore")
	if err != nil || replayed.Revision != 3 {
		t.Fatalf("重试生成了不同配置：%#v, %v", replayed, err)
	}
	changed, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 1, 2)
	if err != nil || len(changed) != 1 || changed[0] != (Change{Field: "variable", Name: "TOKEN", Operation: "UPDATED"}) {
		t.Fatalf("敏感配置差异只应显示名称和变更类型：%#v, %v", changed, err)
	}
	unchanged, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 1, 3)
	if err != nil || len(unchanged) != 0 {
		t.Fatalf("重新加密的同一密钥不应标为有变更：%#v, %v", unchanged, err)
	}
	for revision, secret := range map[int64]string{1: "original-secret", 2: "draft-secret", 3: "original-secret"} {
		value, err := s.MaterializeForDeploymentSlot(db, "201", "301", "", "default", revision)
		if err != nil || value.Variables["TOKEN"] != secret {
			t.Fatalf("配置版本 %d 的密钥与预期不一致：%v", revision, err)
		}
	}
}

// TestTCPConfigLifecycleAndNormalizedProbe 验证 TCP 运行类型端到端语义：探针
// 时间缺省时按 Validate 归一化（10/2/3）持久化，Get/Materialize/View 原样回读，
// 附加端口随 spec 落库并出现在公开视图中。
func TestTCPConfigLifecycleAndNormalizedProbe(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeTCP
	input.Port = 6379
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "cluster", Port: 16379}}
	input.Confirmed = true
	saved, err := s.Save(ctx, p, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Type != runtimeconfig.TypeTCP || saved.Port != 6379 || saved.Probe.Path != "" {
		t.Fatalf("TCP 视图错误:%#v", saved)
	}
	if saved.Probe.PeriodSeconds != 10 || saved.Probe.TimeoutSeconds != 2 || saved.Probe.FailureThreshold != 3 {
		t.Fatalf("TCP 探针缺省未归一化:%#v", saved.Probe)
	}
	if len(saved.ExtraPorts) != 1 || saved.ExtraPorts[0].Name != "cluster" || saved.ExtraPorts[0].Port != 16379 {
		t.Fatalf("附加端口未回读:%#v", saved.ExtraPorts)
	}
	var raw record
	if err := db.First(&raw, "application_id = ? AND revision = ?", "301", 1).Error; err != nil {
		t.Fatal(err)
	}
	var stored storedSpec
	if err := json.Unmarshal(raw.Spec, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Type != runtimeconfig.TypeTCP || stored.Port != 6379 || stored.Probe.PeriodSeconds != 10 || stored.Probe.TimeoutSeconds != 2 || stored.Probe.FailureThreshold != 3 {
		t.Fatalf("TCP 归一化探针未持久化:%#v", stored.Probe)
	}
	if len(stored.ExtraPorts) != 1 || stored.ExtraPorts[0].Port != 16379 {
		t.Fatalf("附加端口未持久化:%#v", stored.ExtraPorts)
	}
	got, err := s.Get(ctx, p, "201", "301")
	if err != nil || got.Type != runtimeconfig.TypeTCP || got.Port != 6379 || len(got.ExtraPorts) != 1 {
		t.Fatalf("TCP Get:%#v,%v", got, err)
	}
	var material runtimeconfig.Materialized
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		material, err = s.MaterializeForDeploymentSlot(tx, "201", "301", "", "default", 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if material.View.Type != runtimeconfig.TypeTCP || material.View.Port != 6379 || len(material.View.ExtraPorts) != 1 || material.View.ExtraPorts[0].Name != "cluster" {
		t.Fatalf("TCP Materialize:%#v", material.View)
	}
}

// TestExtraPortsSaveCompareSummary 验证附加端口的保存、按端口名对比与 BFF 摘要：
// 新增/修改/移除分别产出 ADDED/UPDATED/REMOVED，摘要包含主端口与附加端口。
func TestExtraPortsSaveCompareSummary(t *testing.T) {
	s, _, p := setup(t)
	ctx := context.Background()
	base := runtimeconfig.DefaultInput()
	base.Confirmed = true
	base.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "console", Port: 9001}}
	if _, err := s.Save(ctx, p, "201", "301", base); err != nil {
		t.Fatal(err)
	}
	updated := base
	updated.ExpectedRevision = 1
	updated.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "console", Port: 9002}, {Name: "metrics", Port: 9090}}
	if _, err := s.Save(ctx, p, "201", "301", updated); err != nil {
		t.Fatal(err)
	}
	changes, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{
		{Field: "extra_port", Name: "console", Operation: "UPDATED"},
		{Field: "extra_port", Name: "metrics", Operation: "ADDED"},
	}
	if len(changes) != len(want) {
		t.Fatalf("附加端口差异=%#v", changes)
	}
	for i, expected := range want {
		if changes[i] != expected {
			t.Fatalf("差异[%d]=%#v 期望 %#v", i, changes[i], expected)
		}
	}
	removed := updated
	removed.ExpectedRevision = 2
	removed.ExtraPorts = []runtimeconfig.ExtraPort{{Name: "metrics", Port: 9090}}
	if _, err := s.Save(ctx, p, "201", "301", removed); err != nil {
		t.Fatal(err)
	}
	changes, err = s.CompareForSlot(ctx, p, "201", "301", "", "default", 2, 3)
	if err != nil || len(changes) != 1 || changes[0] != (Change{Field: "extra_port", Name: "console", Operation: "REMOVED"}) {
		t.Fatalf("附加端口移除差异=%#v,%v", changes, err)
	}
	summaries, err := s.LatestSummaries(ctx, "201", []string{"301"})
	if err != nil {
		t.Fatal(err)
	}
	summary := summaries["301"]
	if summary.Revision != 3 || summary.Type != runtimeconfig.TypeHTTP || summary.Port != 8080 || len(summary.ExtraPorts) != 1 || summary.ExtraPorts[0].Name != "metrics" {
		t.Fatalf("运行配置摘要=%#v", summary)
	}
	missing, err := s.LatestSummaries(ctx, "201", nil)
	if err != nil || len(missing) != 0 {
		t.Fatalf("空应用清单摘要=%#v,%v", missing, err)
	}
}

// TestRevealLatestVariablesAuditsAndControlsAccess 验证连接信息揭示：查看者
// 被拒绝且不留审计，配置写入者获得解密变量并记录 application.connection.reveal
// 审计；未配置的应用无秘密可揭示，返回 ErrNotFound。
func TestRevealLatestVariablesAuditsAndControlsAccess(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	if _, _, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "", "default"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未配置应用应无秘密可揭示:%v", err)
	}
	input := runtimeconfig.DefaultInput()
	input.Confirmed = true
	input.Variables = []runtimeconfig.VariableInput{{Name: "PUBLIC", Value: "hello"}, {Name: "PASSWORD", Value: "redis-secret-value", Sensitive: true}}
	if _, err := s.Save(ctx, p, "201", "301", input); err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{&model.User{ID: "102", Username: "viewer", PasswordHash: "hash", AuthVersion: 1}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: model.WorkspaceMemberRole}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "102", Role: model.ApplicationViewer}} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	viewer := authorization.Principal{UserID: "102", AuthVersion: 1}
	if _, _, err := s.RevealLatestVariablesForSlot(ctx, viewer, "201", "301", "", "default"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("查看者可揭示连接秘密:%v", err)
	}
	var reveals int64
	db.Model(&model.AuditEvent{}).Where("action = ?", "application.connection.reveal").Count(&reveals)
	if reveals != 0 {
		t.Fatalf("被拒绝的揭示不应记录审计:%d", reveals)
	}
	view, vars, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	if view.Revision != 1 || view.Type != runtimeconfig.TypeHTTP {
		t.Fatalf("揭示视图错误:%#v", view)
	}
	if vars["PUBLIC"] != "hello" || vars["PASSWORD"] != "redis-secret-value" {
		t.Fatalf("敏感变量未解密:%#v", vars)
	}
	db.Model(&model.AuditEvent{}).Where("action = ?", "application.connection.reveal").Count(&reveals)
	if reveals != 1 {
		t.Fatalf("揭示审计数=%d", reveals)
	}
	var event model.AuditEvent
	if err := db.First(&event, "action = ?", "application.connection.reveal").Error; err != nil {
		t.Fatal(err)
	}
	if event.ActorID != p.UserID || event.ObjectType != "application" || event.ObjectID != "301" || event.WorkspaceID == nil || *event.WorkspaceID != "201" {
		t.Fatalf("揭示审计字段错误:%#v", event)
	}
}

// TestReplicasSaveCompareRestoreAndVolumeLimit 验证副本数的完整生命周期：保存
// replicas=3 并原样回读，replicas 差异进入 Compare（与既有标量字段同一风格），
// 恢复历史版本保留冻结副本数，挂载持久卷的应用拒绝多副本（RWO 卷约束）。
func TestReplicasSaveCompareRestoreAndVolumeLimit(t *testing.T) {
	s, db, p := setup(t)
	ctx := context.Background()
	three := runtimeconfig.DefaultInput()
	three.Confirmed = true
	three.Replicas = 3
	saved, err := s.Save(ctx, p, "201", "301", three)
	if err != nil || saved.Replicas != 3 {
		t.Fatalf("保存 replicas=3 = %#v, %v", saved, err)
	}
	var raw record
	if err := db.First(&raw, "application_id = ? AND revision = ?", "301", 1).Error; err != nil {
		t.Fatal(err)
	}
	var stored storedSpec
	if err := json.Unmarshal(raw.Spec, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Replicas != 3 {
		t.Fatalf("副本数未持久化:%d", stored.Replicas)
	}
	one := three
	one.ExpectedRevision = 1
	one.Replicas = 1
	if _, err := s.Save(ctx, p, "201", "301", one); err != nil {
		t.Fatal(err)
	}
	changes, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 1, 2)
	if err != nil || len(changes) != 1 || changes[0] != (Change{Field: "replicas", Operation: "UPDATED"}) {
		t.Fatalf("副本差异=%#v,%v", changes, err)
	}
	// Restoring revision 1 (replicas=3) preserves the frozen replica count.
	restored, _, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "", "default", 1, 2, "restore-replicas")
	if err != nil || restored.Replicas != 3 {
		t.Fatalf("恢复未保留副本数 = %#v, %v", restored, err)
	}
	// RWO volumes stay single-replica: replicas=2 with a mounted volume is rejected.
	volume := runtimeconfig.DefaultInput()
	volume.ExpectedRevision = 3
	volume.Replicas = 2
	volume.Volumes = []runtimeconfig.Volume{{Name: "data", MountPath: "/app/data", SizeGiB: 1}}
	if _, err := s.Save(ctx, p, "201", "301", volume); err == nil {
		t.Fatal("挂载持久卷的多副本未拒绝")
	}
	// An omitted replica count keeps working: it normalizes to the default 1.
	legacy := runtimeconfig.DefaultInput()
	legacy.ExpectedRevision = 3
	legacy.Replicas = 0
	omitted, err := s.Save(ctx, p, "201", "301", legacy)
	if err != nil || omitted.Replicas != runtimeconfig.DefaultReplicas {
		t.Fatalf("省略副本数未回退默认 = %#v, %v", omitted, err)
	}
}

func TestMultiEnvironmentIsolation(t *testing.T) {
	s, db, p := setupUnbound(t)
	ctx := context.Background()

	// Seed two deployment environments: default prod (id=10) and non-default dev (id=20).
	if err := db.Exec(`
		INSERT INTO environments (id, slug, name, registry_id, is_default)
		VALUES (10, 'prod', 'Production', 601, TRUE),
		       (20, 'dev', 'Development', 601, FALSE)
	`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
		INSERT INTO environment_clusters (environment_id, cluster_id, is_default)
		VALUES (10, 501, TRUE),
		       (20, 502, TRUE)
	`).Error; err != nil {
		t.Fatal(err)
	}

	testkit.SeedDeployments(t, db)
	// Default resolution maps "" to prod (10); slug and numeric ID both resolve.
	for _, lookup := range []struct {
		arg  string
		want string
	}{
		{"", "10"},
		{"prod", "10"},
		{"10", "10"},
		{"dev", "20"},
		{"20", "20"},
	} {
		view, envID, err := s.GetForSlot(ctx, p, "201", "301", lookup.arg, "")
		if err != nil || envID != lookup.want || view.Revision != 0 {
			t.Fatalf("GetForSlot(%q) = (rev=%d, env=%q, err=%v), want env=%q", lookup.arg, view.Revision, envID, err, lookup.want)
		}
	}
	if _, _, err := s.GetForSlot(ctx, p, "201", "301", "staging", ""); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("unknown environment error = %v, want ErrNotFound", err)
	}

	// Both environments independently start at revision 1 and accept the same idempotency key.
	prodV1Input := runtimeconfig.DefaultInput()
	prodV1Input.Confirmed = true
	prodV1Input.Port = 8080
	prodV1Input.IdempotencyKey = "init-v1"
	prodV1Input.Variables = []runtimeconfig.VariableInput{
		{Name: "ENV_NAME", Value: "prod"},
		{Name: "API_SECRET", Value: "prod-secret-v1", Sensitive: true},
	}
	prodV1, prodEnvID, err := s.SaveForSlot(ctx, p, "201", "301", "prod", "", prodV1Input)
	if err != nil || prodV1.Revision != 1 || prodEnvID != "10" {
		t.Fatalf("SaveForSlot(prod v1) = (%+v, %q, %v)", prodV1, prodEnvID, err)
	}

	devV1Input := runtimeconfig.DefaultInput()
	devV1Input.Confirmed = true
	devV1Input.Port = 9090
	devV1Input.IdempotencyKey = "init-v1"
	devV1Input.Variables = []runtimeconfig.VariableInput{
		{Name: "ENV_NAME", Value: "dev"},
		{Name: "API_SECRET", Value: "dev-secret-v1", Sensitive: true},
	}
	devV1, devEnvID, err := s.SaveForSlot(ctx, p, "201", "301", "dev", "", devV1Input)
	if err != nil || devV1.Revision != 1 || devEnvID != "20" {
		t.Fatalf("SaveForSlot(dev v1) = (%+v, %q, %v)", devV1, devEnvID, err)
	}

	// Update dev to revision 2 with a new secret; prod stays at revision 1.
	devV2Input := devV1Input
	devV2Input.ExpectedRevision = 1
	devV2Input.IdempotencyKey = "dev-v2"
	devV2Input.Variables = []runtimeconfig.VariableInput{
		{Name: "ENV_NAME", Value: "dev-updated"},
		{Name: "API_SECRET", Value: "dev-secret-v2", Sensitive: true},
	}
	devV2, _, err := s.SaveForSlot(ctx, p, "201", "301", "20", "", devV2Input)
	if err != nil || devV2.Revision != 2 {
		t.Fatalf("SaveForSlot(dev v2) = (%+v, %v)", devV2, err)
	}

	prodRev, prodConfirmed, err := s.LatestRevision(db, "201", "301")
	if err != nil || prodRev != 1 || !prodConfirmed {
		t.Fatalf("LatestRevision(default/prod) = (%d, %t, %v)", prodRev, prodConfirmed, err)
	}
	devRev, devConfirmed, err := s.LatestRevisionForSlot(db, "201", "301", "dev", "")
	if err != nil || devRev != 2 || !devConfirmed {
		t.Fatalf("LatestRevisionForSlot(dev) = (%d, %t, %v)", devRev, devConfirmed, err)
	}

	// Update prod via legacy Save with KeepExisting; must keep prod's secret, not dev's.
	prodV2Input := prodV1Input
	prodV2Input.ExpectedRevision = 1
	prodV2Input.IdempotencyKey = "prod-v2"
	prodV2Input.Variables = []runtimeconfig.VariableInput{
		{Name: "ENV_NAME", Value: "prod-updated"},
		{Name: "API_SECRET", Sensitive: true, KeepExisting: true},
	}
	prodV2, err := s.Save(ctx, p, "201", "301", prodV2Input)
	if err != nil || prodV2.Revision != 2 {
		t.Fatalf("Save(prod v2) = (%+v, %v)", prodV2, err)
	}

	// Materialize both environments and verify secrets remain strictly isolated.
	prodMat, err := s.MaterializeForDeploymentSlot(db, "201", "301", "prod", "", 2)
	if err != nil || prodMat.Variables["ENV_NAME"] != "prod-updated" || prodMat.Variables["API_SECRET"] != "prod-secret-v1" {
		t.Fatalf("MaterializeForDeploymentSlot(prod v2) = (%+v, %v)", prodMat.Variables, err)
	}
	devMatV1, err := s.MaterializeForDeploymentSlot(db, "201", "301", "dev", "", 1)
	if err != nil || devMatV1.Variables["API_SECRET"] != "dev-secret-v1" {
		t.Fatalf("MaterializeForDeploymentSlot(dev v1) = (%+v, %v)", devMatV1.Variables, err)
	}
	devMatV2, err := s.MaterializeForDeploymentSlot(db, "201", "301", "20", "", 2)
	if err != nil || devMatV2.Variables["API_SECRET"] != "dev-secret-v2" {
		t.Fatalf("MaterializeForDeploymentSlot(dev v2) = (%+v, %v)", devMatV2.Variables, err)
	}

	// CompareForSlot compares revisions strictly within the requested environment.
	prodDiff, err := s.CompareForSlot(ctx, p, "201", "301", "prod", "", 1, 2)
	if err != nil || len(prodDiff) != 1 || prodDiff[0] != (Change{Field: "variable", Name: "ENV_NAME", Operation: "UPDATED"}) {
		t.Fatalf("CompareForSlot(prod) = (%+v, %v)", prodDiff, err)
	}
	devDiff, err := s.CompareForSlot(ctx, p, "201", "301", "dev", "", 1, 2)
	if err != nil || len(devDiff) != 2 {
		t.Fatalf("CompareForSlot(dev) = (%+v, %v)", devDiff, err)
	}

	// RestoreRevisionForSlot restores dev rev 1 into dev rev 3 without affecting prod.
	devV3, envID, err := s.RestoreRevisionForSlot(ctx, p, "201", "301", "dev", "", 1, 2, "restore-dev")
	if err != nil || devV3.Revision != 3 || envID != "20" {
		t.Fatalf("RestoreRevisionForSlot(dev) = (%+v, %q, %v)", devV3, envID, err)
	}
	if _, _, err := s.GetRevisionForSlot(ctx, p, "201", "301", "prod", "", 3); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("GetRevisionForSlot(prod, 3) = %v, want ErrNotFound", err)
	}

	// RevealLatestVariablesForSlot decrypts each environment's own latest revision.
	_, prodVars, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "prod", "")
	if err != nil || prodVars["API_SECRET"] != "prod-secret-v1" {
		t.Fatalf("RevealLatestVariablesForSlot(prod) = (%+v, %v)", prodVars, err)
	}
	_, devVars, err := s.RevealLatestVariablesForSlot(ctx, p, "201", "301", "dev", "")
	if err != nil || devVars["API_SECRET"] != "dev-secret-v1" || devVars["ENV_NAME"] != "dev" {
		t.Fatalf("RevealLatestVariablesForSlot(dev) = (%+v, %v)", devVars, err)
	}

	// LatestSummaries scopes to the default environment; LatestSummariesForSlot scopes to dev.
	prodSummaries, err := s.LatestSummaries(ctx, "201", []string{"301"})
	if err != nil || prodSummaries["301"].Revision != 2 || prodSummaries["301"].Port != 8080 {
		t.Fatalf("LatestSummaries(prod) = (%+v, %v)", prodSummaries, err)
	}
	devSummaries, err := s.LatestSummariesForSlot(ctx, "201", "dev", "", []string{"301"})
	if err != nil || devSummaries["301"].Revision != 3 || devSummaries["301"].Port != 9090 {
		t.Fatalf("LatestSummariesForSlot(dev) = (%+v, %v)", devSummaries, err)
	}
}

func TestSaveRequiresRealDeployment(t *testing.T) {
	s, db, p := setupUnbound(t)
	input := runtimeconfig.DefaultInput()
	if _, err := s.Save(t.Context(), p, "201", "301", input); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&record{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("orphan config", err)
	}
	s, _, p = setup(t)
	if _, _, err := s.SaveForSlot(t.Context(), p, "201", "301", "", "ghost", input); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestProbeOverridesSaveAndCompare(t *testing.T) {
	s, _, p := setup(t)
	ctx := context.Background()

	first := runtimeconfig.DefaultInput()
	first.Confirmed = true
	saved1, err := s.Save(ctx, p, "201", "301", first)
	if err != nil || saved1.Revision != 1 {
		t.Fatalf("save rev1: %+v err=%v", saved1, err)
	}

	second := runtimeconfig.DefaultInput()
	second.ExpectedRevision = 1
	second.Confirmed = true
	second.Probe.Readiness = &runtimeconfig.ProbeOverride{Path: "/readyz", PeriodSeconds: 5}
	second.Probe.Startup = &runtimeconfig.ProbeOverride{Disabled: true}
	saved2, err := s.Save(ctx, p, "201", "301", second)
	if err != nil || saved2.Revision != 2 {
		t.Fatalf("save rev2: %+v err=%v", saved2, err)
	}
	if saved2.Probe.Readiness == nil || saved2.Probe.Readiness.Path != "/readyz" || saved2.Probe.Startup == nil || !saved2.Probe.Startup.Disabled {
		t.Fatalf("probe overrides not round-tripped: %+v", saved2.Probe)
	}

	changes, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]bool{}
	for _, ch := range changes {
		fields[ch.Field] = true
	}
	if !fields["probe_readiness"] || !fields["probe_startup"] || fields["probe"] || fields["probe_liveness"] {
		t.Fatalf("unexpected compare diff for probe overrides: %+v", changes)
	}

	// Identical override values compare equal even though pointer addresses differ.
	third := second
	third.ExpectedRevision = 2
	third.Probe.Readiness = &runtimeconfig.ProbeOverride{Path: "/readyz", PeriodSeconds: 5}
	third.Probe.Startup = &runtimeconfig.ProbeOverride{Disabled: true}
	if _, err := s.Save(ctx, p, "201", "301", third); err != nil {
		t.Fatal(err)
	}
	noChanges, err := s.CompareForSlot(ctx, p, "201", "301", "", "default", 2, 3)
	if err != nil || len(noChanges) != 0 {
		t.Fatalf("identical probe overrides must not diff: %+v err=%v", noChanges, err)
	}
}

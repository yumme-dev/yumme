package console

import (
	"context"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/application"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	runtimeconfiglib "github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

type stubConfigs map[string]runtimeconfig.Summary

func (s stubConfigs) LatestSummaries(_ context.Context, _ string, appIDs []string) (map[string]runtimeconfig.Summary, error) {
	out := make(map[string]runtimeconfig.Summary, len(appIDs))
	for _, id := range appIDs {
		if v, ok := s[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

type stubDeployments map[string]deployment.RuntimeSummary

func (s stubDeployments) BatchRuntimeStatuses(_ context.Context, _ string, appIDs []string) (map[string]deployment.RuntimeSummary, error) {
	out := make(map[string]deployment.RuntimeSummary, len(appIDs))
	for _, id := range appIDs {
		if v, ok := s[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

type stubDomain string

func (s stubDomain) CurrentBaseDomain(_ context.Context) (string, error) { return string(s), nil }

type stubSlugs string

func (s stubSlugs) WorkspaceSlug(_ context.Context, _ string) (string, error) { return string(s), nil }

type stubCatalog map[string]catalog.Template

func (s stubCatalog) Lookup(_ context.Context, slug string) (catalogdomain.Entry, bool, error) {
	spec, ok := s[slug]
	if !ok {
		return catalogdomain.Entry{}, false, nil
	}
	return catalogdomain.Entry{ID: slug, Spec: spec}, true, nil
}

func TestEnrichApplicationsCapabilityClipping(t *testing.T) {
	now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	provider := NewAppSummaryProvider(
		stubConfigs{
			"1": {Revision: 3, Confirmed: true, Type: "HTTP"},
			"2": {Revision: 1, Confirmed: false, Type: "WORKER"},
			"3": {Revision: 2, Confirmed: true, Type: "HTTP"},
			"4": {Revision: 5, Confirmed: true, Type: "TCP", Port: 6379, ExtraPorts: []runtimeconfiglib.ExtraPort{{Name: "admin", Port: 8080}}},
		},
		stubDeployments{
			"1": {ObservedState: "RUNNING", DesiredState: "RUN", ServingReleaseID: "rel_1", ServingConfigRevision: 2, Generation: 4, ObservedGeneration: 4, LastObservedAt: &now},
			"2": {ObservedState: "STOPPED", DesiredState: "STOP", Generation: 1, ObservedGeneration: 1},
		},
		stubDomain("apps.example.com"),
		stubSlugs("wiring"),
	)
	apps := []application.View{
		{ID: "1", WorkspaceID: "10", Name: "api", AddressSuffix: "a1b2c3", Capabilities: []string{"config:read", "runtime:read"}},
		{ID: "2", WorkspaceID: "10", Name: "worker", AddressSuffix: "d4e5f6", Capabilities: []string{"config:read"}},
		{ID: "3", WorkspaceID: "10", Name: "hidden", AddressSuffix: "g7h8i9", Capabilities: []string{"application:read"}},
		{ID: "4", WorkspaceID: "10", Name: "redis", AddressSuffix: "j0k1l2", Capabilities: []string{"config:read"}},
	}
	got, err := provider.EnrichApplications(context.Background(), "10", apps)
	if err != nil {
		t.Fatal(err)
	}
	s1 := got["1"]
	if s1 == nil || s1.DefaultDomain != "api-a1b2c3.apps.example.com" || s1.ObservedState != "RUNNING" || s1.LatestConfigRevision != 3 || s1.ServingConfigRevision != 2 {
		t.Fatalf("全权限应用摘要不符合预期: %+v", s1)
	}
	if s1.InternalHost != "api-default.prod-wiring.svc.cluster.local" {
		t.Fatalf("HTTP 应用内网域名缺失: %+v", s1)
	}
	s2 := got["2"]
	if s2 == nil || s2.RuntimeType != "WORKER" || s2.DefaultDomain != "" || s2.ObservedState != "" {
		t.Fatalf("仅 config:read 且 WORKER 的应用应隐藏域名与运行态: %+v", s2)
	}
	if _, ok := got["3"]; ok {
		t.Fatalf("无 config:read 与 runtime:read 能力的应用不应返回摘要")
	}
	// TCP 应用：没有默认域名，但必须携带内网域名、服务端口与附加内部端口。
	s4 := got["4"]
	if s4 == nil || s4.RuntimeType != "TCP" || s4.DefaultDomain != "" {
		t.Fatalf("TCP 应用不应有默认域名: %+v", s4)
	}
	if s4.InternalHost != "redis-default.prod-wiring.svc.cluster.local" || s4.ServicePort != 6379 || len(s4.ExtraPorts) != 1 || s4.ExtraPorts[0].Name != "admin" || s4.ExtraPorts[0].Port != 8080 {
		t.Fatalf("TCP 应用连接信息不完整: %+v", s4)
	}
}

func TestEnrichApplicationsBackupSupported(t *testing.T) {
	provider := NewAppSummaryProvider(
		stubConfigs{},
		stubDeployments{},
		stubDomain("apps.example.com"),
		stubSlugs("wiring"),
	).WithCatalog(stubCatalog{
		"postgres":    {ID: "postgres", Backup: &catalog.BackupSpec{Engine: catalog.BackupEnginePostgres}},
		"grafana":     {ID: "grafana"},
		"custom-db":   {ID: "custom-db", Backup: &catalog.BackupSpec{Engine: catalog.BackupEngineMySQL}},
		"empty-claim": {ID: "empty-claim", Backup: &catalog.BackupSpec{}},
	})
	apps := []application.View{
		{ID: "1", WorkspaceID: "10", Name: "pg", DeployMode: "TEMPLATE", TemplateID: "postgres", Capabilities: []string{"runtime:read"}},
		{ID: "2", WorkspaceID: "10", Name: "gf", DeployMode: "TEMPLATE", TemplateID: "grafana", Capabilities: []string{"runtime:read"}},
		{ID: "3", WorkspaceID: "10", Name: "cdb", DeployMode: "TEMPLATE", TemplateID: "custom-db", Capabilities: []string{"config:read"}},
		{ID: "4", WorkspaceID: "10", Name: "src", DeployMode: "SOURCE", TemplateID: "postgres", Capabilities: []string{"runtime:read"}},
		{ID: "5", WorkspaceID: "10", Name: "img", DeployMode: "IMAGE", Capabilities: []string{"runtime:read"}},
		{ID: "6", WorkspaceID: "10", Name: "no-engine", DeployMode: "TEMPLATE", TemplateID: "empty-claim", Capabilities: []string{"runtime:read"}},
	}
	got, err := provider.EnrichApplications(context.Background(), "10", apps)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"1": true, "2": false, "3": true, "4": false, "5": false, "6": false}
	for id, expect := range want {
		if got[id] == nil || got[id].BackupSupported != expect {
			t.Fatalf("app %s BackupSupported = %v, want %v", id, got[id], expect)
		}
	}
}

func TestEnrichApplicationsNilCatalogSafe(t *testing.T) {
	provider := NewAppSummaryProvider(stubConfigs{}, stubDeployments{}, stubDomain("apps.example.com"), stubSlugs("wiring"))
	got, err := provider.EnrichApplications(context.Background(), "10", []application.View{
		{ID: "1", WorkspaceID: "10", Name: "pg", DeployMode: "TEMPLATE", TemplateID: "postgres", Capabilities: []string{"runtime:read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["1"] == nil || got["1"].BackupSupported {
		t.Fatalf("expected BackupSupported=false when Catalog is nil, got %+v", got["1"])
	}
}

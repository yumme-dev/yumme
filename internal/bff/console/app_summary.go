// Package console 提供控制面 Web 控制台所需的跨领域只读聚合编排（BFF 层）。
// 仅做批量读取、字段装配与按能力裁剪，不写入业务状态、不跨域直查数据表。
package console

import (
	"context"
	"slices"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
)

type ConfigSummaryReader interface {
	LatestSummaries(ctx context.Context, workspaceID string, appIDs []string) (map[string]runtimeconfig.Summary, error)
}

type DeploymentSummaryReader interface {
	BatchRuntimeStatuses(ctx context.Context, workspaceID string, appIDs []string) (map[string]deployment.RuntimeSummary, error)
}

type DomainBaseReader interface {
	CurrentBaseDomain(ctx context.Context) (string, error)
}

// WorkspaceSlugReader resolves the immutable workspace slug needed to derive
// the in-cluster DNS name (<app>-default.prod-<slug>.svc.cluster.local); the
// assembly layer backs it with the workspace domain store.
type WorkspaceSlugReader interface {
	WorkspaceSlug(ctx context.Context, workspaceID string) (string, error)
}

// TemplateReader resolves catalog templates by slug without filtering out
// disabled templates, matching backup.Service.lookupTemplate.
type TemplateReader interface {
	Lookup(ctx context.Context, slug string) (catalogdomain.Entry, bool, error)
}

// AppSummaryProvider 批量聚合应用列表与详情页所需的运行配置及运行观察摘要。
type AppSummaryProvider struct {
	Configs     ConfigSummaryReader
	Deployments DeploymentSummaryReader
	Inventory   DomainBaseReader
	// Slugs 为可选依赖；未注入时不推导应用内网域名。
	Slugs WorkspaceSlugReader
	// Catalog is optional; when nil, backup capability falls back to the built-in template registry.
	Catalog TemplateReader
}

func NewAppSummaryProvider(configs ConfigSummaryReader, deployments DeploymentSummaryReader, inv DomainBaseReader, slugs WorkspaceSlugReader) *AppSummaryProvider {
	return &AppSummaryProvider{Configs: configs, Deployments: deployments, Inventory: inv, Slugs: slugs}
}

// WithCatalog attaches the catalog domain reader used to compute backup_supported.
func (p *AppSummaryProvider) WithCatalog(reader TemplateReader) *AppSummaryProvider {
	p.Catalog = reader
	return p
}

// EnrichApplications 按每项应用的 capabilities 批量聚合只读摘要，严守授权边界不泄露无权查看字段。
func (p *AppSummaryProvider) EnrichApplications(ctx context.Context, workspaceID string, apps []application.View) (map[string]*platformv1.ApplicationRuntimeSummary, error) {
	result := make(map[string]*platformv1.ApplicationRuntimeSummary, len(apps))
	if len(apps) == 0 {
		return result, nil
	}
	configIDs := make([]string, 0, len(apps))
	runtimeIDs := make([]string, 0, len(apps))
	templateIDs := make(map[string]struct{})
	for _, app := range apps {
		canConfig := slices.Contains(app.Capabilities, "config:read")
		canRuntime := slices.Contains(app.Capabilities, "runtime:read")
		if canConfig {
			configIDs = append(configIDs, app.ID)
		}
		if canRuntime {
			runtimeIDs = append(runtimeIDs, app.ID)
		}
		if (canConfig || canRuntime) && app.DeployMode == "TEMPLATE" && app.TemplateID != "" {
			templateIDs[app.TemplateID] = struct{}{}
		}
	}
	var (
		configs       map[string]runtimeconfig.Summary
		runtimes      map[string]deployment.RuntimeSummary
		baseDomain    string
		spaceSlug     string
		backupSupport = make(map[string]bool, len(templateIDs))
		err           error
	)
	for templateID := range templateIDs {
		var spec catalog.Template
		var found bool
		if p.Catalog != nil {
			entry, ok, lookupErr := p.Catalog.Lookup(ctx, templateID)
			if lookupErr != nil {
				return nil, lookupErr
			}
			spec, found = entry.Spec, ok
		} else {
			spec, found = catalog.Get(templateID)
		}
		backupSupport[templateID] = found && spec.Backup != nil && spec.Backup.Engine != ""
	}
	if len(configIDs) > 0 && p.Configs != nil {
		configs, err = p.Configs.LatestSummaries(ctx, workspaceID, configIDs)
		if err != nil {
			return nil, err
		}
	}
	if len(configIDs) > 0 && p.Inventory != nil {
		baseDomain, err = p.Inventory.CurrentBaseDomain(ctx)
		if err != nil {
			return nil, err
		}
	}
	if len(configIDs) > 0 && p.Slugs != nil {
		spaceSlug, err = p.Slugs.WorkspaceSlug(ctx, workspaceID)
		if err != nil {
			return nil, err
		}
	}
	if len(runtimeIDs) > 0 && p.Deployments != nil {
		runtimes, err = p.Deployments.BatchRuntimeStatuses(ctx, workspaceID, runtimeIDs)
		if err != nil {
			return nil, err
		}
	}
	for _, app := range apps {
		canConfig := slices.Contains(app.Capabilities, "config:read")
		canRuntime := slices.Contains(app.Capabilities, "runtime:read")
		if !canConfig && !canRuntime {
			continue
		}
		summary := &platformv1.ApplicationRuntimeSummary{
			BackupSupported: app.DeployMode == "TEMPLATE" && backupSupport[app.TemplateID],
		}
		if canConfig {
			if cfg, ok := configs[app.ID]; ok {
				summary.RuntimeType = cfg.Type
				summary.LatestConfigRevision = cfg.Revision
				summary.LatestConfigConfirmed = cfg.Confirmed
				// HTTP 与 TCP 应用补充内网服务端口与附加内部端口。
				if cfg.Type == "HTTP" || cfg.Type == "TCP" {
					if spaceSlug != "" {
						summary.InternalHost = catalog.InternalHost(app.Name, spaceSlug)
					}
					summary.ServicePort = cfg.Port
					for _, extra := range cfg.ExtraPorts {
						summary.ExtraPorts = append(summary.ExtraPorts, &platformv1.RuntimePort{Name: extra.Name, Port: extra.Port})
					}
				}
			}
			// 仅 HTTP 或尚未确定形态（默认 HTTP）的应用拼接平台默认地址；
			// TCP 与 WORKER 应用没有业务 HTTP 入口，不得出现默认域名。
			if baseDomain != "" && app.AddressSuffix != "" && summary.RuntimeType != "WORKER" && summary.RuntimeType != "TCP" {
				summary.DefaultDomain = app.Name + "-" + app.AddressSuffix + "." + baseDomain
			}
		}
		if canRuntime {
			if rt, ok := runtimes[app.ID]; ok {
				summary.ObservedState = rt.ObservedState
				summary.DesiredState = rt.DesiredState
				summary.ServingReleaseId = rt.ServingReleaseID
				summary.ServingConfigRevision = rt.ServingConfigRevision
				summary.Generation = rt.Generation
				summary.ObservedGeneration = rt.ObservedGeneration
				if rt.LastObservedAt != nil && !rt.LastObservedAt.IsZero() {
					summary.LastObservedAt = rt.LastObservedAt.UTC().Format(time.RFC3339Nano)
				}
			} else {
				summary.ObservedState = "NOT_DEPLOYED"
			}
		}
		result[app.ID] = summary
	}
	return result, nil
}

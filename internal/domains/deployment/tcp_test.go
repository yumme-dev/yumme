package deployment

import (
	"context"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// tcpObservation builds an Observation for an arbitrary application (the
// shared readyEvent helper is pinned to app "301").
func tcpObservation(app string, r Result, seq int64, endpoints bool) Observation {
	return Observation{WorkspaceID: "201", ApplicationID: app, OperationID: r.Operation.ID, ReleaseID: r.Release.ID, Generation: r.Operation.Generation, Seq: seq, ClusterNodeUID: "node-uid", DeploymentUID: "deployment-uid", PodUID: "pod-" + r.Release.ID, Digest: r.Release.Artifact.Digest, CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true, ServiceEndpoints: endpoints, Kind: "OBSERVED", CollectedAt: time.Now().UTC()}
}

// TestTCPDirectImageLifecycleConvergesWithoutIngress 验证 TCP 类型应用的全链路：
// 预检/受理不要求节点 ingress 能力、零默认域名与自定义域名；观察缺
// ServiceEndpoints 停留 WAITING_READY，带上 ServiceEndpoints 后跳过入口探测
// 直接收敛 SUCCEEDED/RUNNING；探测循环绝不把 TCP 当目标。
func TestTCPDirectImageLifecycleConvergesWithoutIngress(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// TCP is ClusterIP-only: the node must not need the ingress capability.
	mustExec(t, e.db, "UPDATE execution_nodes SET ingress_ready=FALSE WHERE id=?", e.node.ID)
	cfg := runtimeconfig.DefaultInput()
	cfg.Type = runtimeconfig.TypeTCP
	cfg.Port = 6379
	cfg.Probe = runtimeconfig.Probe{}
	cfg.ExpectedRevision = 1
	cfg.Confirmed = true
	if _, err := e.configs.Save(ctx, e.root, "201", "302", cfg); err != nil {
		t.Fatal(err)
	}
	current, err := e.service.GetStatus(ctx, e.root, "201", "302")
	if err != nil {
		t.Fatal(err)
	}
	in := CreateInput{ImageRef: "redis:7-alpine", RuntimeConfigRevision: 2, ExpectedPolicyRevision: 1, Expected: Expected{Generation: current.Generation, ServingReleaseID: current.ServingReleaseID, ConfigRevision: 2}, IdempotencyKey: "tcp-one"}

	preview, err := e.service.Preview(ctx, e.root, "201", "302", in, "")
	if err != nil {
		t.Fatalf("TCP 预检失败: %v", err)
	}
	if preview.Artifact.ImageRef != "redis:7-alpine" || len(preview.Domains) != 0 || preview.TLSStatus != "NOT_APPLICABLE" {
		t.Fatalf("TCP 预检不应有域名或入口 TLS: %#v", preview)
	}

	r, err := e.service.CreateDeployment(ctx, e.root, "201", "302", in)
	if err != nil {
		t.Fatalf("TCP 直接收理失败: %v", err)
	}
	if r.Release.Placement.RuntimeType != runtimeconfig.TypeTCP || r.Release.Placement.DefaultDomain != "" || len(r.Release.Domains) != 0 {
		t.Fatalf("TCP 运行位置或域名不正确: %#v", r.Release.Placement)
	}
	if count := countRows(t, e, &domainRecord{}, "application_id = '302'"); count != 0 {
		t.Fatalf("TCP 发布不应占用任何域名: %d", count)
	}

	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Placement.RuntimeType != runtimeconfig.TypeTCP || len(dispatch.Domains) != 0 || dispatch.TLS != nil || dispatch.Config.View.Type != runtimeconfig.TypeTCP || dispatch.Config.View.Port != 6379 || dispatch.Config.View.Probe.Path != "" {
		t.Fatalf("TCP 派发载荷不正确: %#v", dispatch)
	}

	// Kubernetes 已就绪但缺 ServiceEndpoints：TCP 与 HTTP 一样必须等待端点证据。
	noEndpoints := tcpObservation("302", r, 1, false)
	if ack, err := e.service.ApplyObservation(ctx, e.worker, noEndpoints); err != nil || ack.State != WaitingReady {
		t.Fatalf("缺 ServiceEndpoints 观察未受理: %#v %v", ack, err)
	}
	if v, err := e.service.GetStatus(ctx, e.root, "201", "302"); err != nil || v.ServingReleaseID != "" {
		t.Fatalf("缺端点证据不应收敛: %#v %v", v, err)
	}

	// 带上 ServiceEndpoints：TCP 无入口探测，直接收敛为运行。
	withEndpoints := tcpObservation("302", r, 2, true)
	if ack, err := e.service.ApplyObservation(ctx, e.worker, withEndpoints); err != nil || ack.State != Succeeded {
		t.Fatalf("TCP 观察未直接收敛: %#v %v", ack, err)
	}
	v, err := e.service.GetStatus(ctx, e.root, "201", "302")
	if err != nil || v.ServingReleaseID != r.Release.ID || v.ObservedState != "RUNNING" {
		t.Fatalf("TCP 未收敛为运行: %#v %v", v, err)
	}
	history, err := e.service.Get(ctx, e.root, "201", "302", r.Operation.ID)
	if err != nil || history.Operation.State != Succeeded || history.Operation.Active {
		t.Fatalf("TCP 操作未成功收尾: %#v %v", history, err)
	}

	// 探测循环绝不把 TCP 当目标，也不在任何域名声明上留下探测证据。
	targets, err := e.service.ProbeTargets(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if target.ApplicationID == "302" {
			t.Fatalf("TCP 应用被当作探测目标: %#v", targets)
		}
	}
	var probed int64
	if err := e.db.Model(&domainRecord{}).Where("application_id = '302' AND last_probed_at IS NOT NULL").Count(&probed).Error; err != nil || probed != 0 {
		t.Fatalf("TCP 不应产生探测证据: %d %v", probed, err)
	}

	// 监控路径：同 Pod 心跳保持 RUNNING（与 WORKER 同一 default 分支）。
	heartbeat := tcpObservation("302", r, 3, true)
	heartbeat.CollectedAt = time.Now().UTC()
	if _, err := e.service.ApplyObservation(ctx, e.worker, heartbeat); err != nil {
		t.Fatal(err)
	}
	if v, err := e.service.GetStatus(ctx, e.root, "201", "302"); err != nil || v.ObservedState != "RUNNING" || v.ServingReleaseID != r.Release.ID {
		t.Fatalf("TCP 心跳破坏运行状态: %#v %v", v, err)
	}
}

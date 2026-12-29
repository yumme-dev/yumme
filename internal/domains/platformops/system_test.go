package platformops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// TestListSystemComponentsGateAndReasons pins SystemStatusEnabled gating and
// the soft-reason contract of the components report.
func TestListSystemComponentsGateAndReasons(t *testing.T) {
	t.Run("关闭观测时失败封闭", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.SystemStatusEnabled = false
		_, err := env.service.ListSystemComponents(context.Background(), principal, "")
		if !errors.Is(err, ErrSystemStatusDisabled) {
			t.Fatalf("应拒绝=%v", err)
		}
		// Gating wins over the soft not-found path too.
		env.access.readClusterErr = authorization.ErrNotFound
		_, err = env.service.ListSystemComponents(context.Background(), principal, "")
		if !errors.Is(err, ErrSystemStatusDisabled) {
			t.Fatalf("未配置策略时仍应拒绝=%v", err)
		}
		if len(env.componentsCalls) != 0 {
			t.Fatalf("关闭观测不应中继=%d", len(env.componentsCalls))
		}
	})
	t.Run("其他授权错误原样透传", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.SystemStatusEnabled = false
		env.access.readClusterErr = authorization.ErrDenied
		_, err := env.service.ListSystemComponents(context.Background(), principal, "")
		if !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("授权错误应透传=%v", err)
		}
	})
	t.Run("未配置策略降级为软原因", func(t *testing.T) {
		env := newTestEnv(t)
		env.access.readClusterErr = authorization.ErrNotFound
		resp, err := env.service.ListSystemComponents(context.Background(), principal, "")
		if err != nil {
			t.Fatal(err)
		}
		if resp.Reason != "请先接入集群并完成注册。" {
			t.Fatalf("软原因=%q", resp.Reason)
		}
	})
	t.Run("正常上报返回组件与观测时间", func(t *testing.T) {
		env := newTestEnv(t)
		observed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		env.service.observer.ReadSystemComponents = func(string) (*platformv1.SystemComponentsReport, time.Time) {
			env.componentsCalls = append(env.componentsCalls, "hit")
			return &platformv1.SystemComponentsReport{Components: []*platformv1.SystemComponent{{Name: "yumme-server"}}}, observed
		}
		resp, err := env.service.ListSystemComponents(context.Background(), principal, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Components) != 1 || resp.ObservedAt != "2026-01-02T03:04:05Z" {
			t.Fatalf("组件上报=%#v", resp)
		}
	})
}

// TestReadSystemComponentLogsValidationAndReasons pins the whitelist
// validation, system-status gate and soft-reason mapping of component logs.
func TestReadSystemComponentLogsValidationAndReasons(t *testing.T) {
	t.Run("关闭观测时失败封闭", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.SystemStatusEnabled = false
		_, err := env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if !errors.Is(err, ErrSystemStatusDisabled) {
			t.Fatalf("应拒绝=%v", err)
		}
		if len(env.logCalls) != 0 {
			t.Fatalf("关闭观测不应中继=%d", len(env.logCalls))
		}
	})
	t.Run("白名单外的命名空间或Pod拒绝", func(t *testing.T) {
		env := newTestEnv(t)
		for name, req := range map[string]*platformv1.ReadSystemComponentLogsRequest{
			"命名空间": {Namespace: "default", PodName: "yumme-server-0"},
			"Pod":  {Namespace: "yumme-system", PodName: "../evil"},
		} {
			if _, err := env.service.ReadSystemComponentLogs(context.Background(), principal, req); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("%s 应拒绝=%v", name, err)
			}
		}
		if _, err := env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0", Container: "bad name",
		}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("容器名应拒绝=%v", err)
		}
		if len(env.logCalls) != 0 {
			t.Fatalf("非法输入不应中继=%d", len(env.logCalls))
		}
	})
	t.Run("未配置策略与网关降级为软原因", func(t *testing.T) {
		env := newTestEnv(t)
		env.access.readClusterErr = authorization.ErrNotFound
		resp, err := env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if err != nil || resp.Reason != "请先接入集群并完成注册。" {
			t.Fatalf("未配置策略=%#v,%v", resp, err)
		}
		env.access.readClusterErr = nil
		env.service.observer.ReadSystemComponentLogs = nil
		resp, err = env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if err != nil || resp.Reason != "控制面尚未启用 worker 网关。" {
			t.Fatalf("未启用网关=%#v,%v", resp, err)
		}
	})
	t.Run("中继失败与错误码映射为软原因", func(t *testing.T) {
		env := newTestEnv(t)
		env.service.observer.ReadSystemComponentLogs = func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
			return nil, errors.New("stream closed")
		}
		resp, err := env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if err != nil || resp.Reason != "当前运行节点的 worker 尚未在线或读取超时，请稍后重试。" {
			t.Fatalf("离线降级=%#v,%v", resp, err)
		}
		for code, want := range map[string]string{
			"FORBIDDEN":   "目标组件不在只读日志白名单内，或 worker 缺少 pods/log 只读权限。",
			"UNAVAILABLE": "暂时无法读取该组件日志，请稍后重试。",
		} {
			env.service.observer.ReadSystemComponentLogs = func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
				return &platformv1.WorkerSystemLogResponse{ErrorCode: code}, nil
			}
			resp, err = env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
				Namespace: "yumme-system", PodName: "yumme-server-0",
			})
			if err != nil || resp.Reason != want {
				t.Fatalf("%s=%#v,%v", code, resp, err)
			}
		}
		// NOT_FOUND distinguishes previous-container logs from missing pods.
		env.service.observer.ReadSystemComponentLogs = func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
			return &platformv1.WorkerSystemLogResponse{ErrorCode: "NOT_FOUND"}, nil
		}
		resp, err = env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if err != nil || resp.Reason != "目标 Pod 或容器不存在（可能已重建，请刷新组件列表）。" {
			t.Fatalf("NOT_FOUND=%#v,%v", resp, err)
		}
		resp, err = env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0", Previous: true,
		})
		if err != nil || resp.Reason != "该容器尚无上次退出的历史日志。" {
			t.Fatalf("NOT_FOUND previous=%#v,%v", resp, err)
		}
		// Unknown non-empty error code fails closed as a soft reason instead of
		// serving the (empty) payload as if the read had succeeded.
		env.service.observer.ReadSystemComponentLogs = func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
			return &platformv1.WorkerSystemLogResponse{ErrorCode: "SOMETHING_NEW", Content: []byte("should-not-surface")}, nil
		}
		resp, err = env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0",
		})
		if err != nil || resp.Content != "" || !strings.Contains(resp.Reason, "SOMETHING_NEW") {
			t.Fatalf("未知码降级=%#v,%v", resp, err)
		}
	})
	t.Run("成功读取透传内容与集群", func(t *testing.T) {
		env := newTestEnv(t)
		resp, err := env.service.ReadSystemComponentLogs(context.Background(), principal, &platformv1.ReadSystemComponentLogsRequest{
			Namespace: "yumme-system", PodName: "yumme-server-0", TailLines: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Content != "log-line" || len(env.logCalls) != 1 || env.logCalls[0].clusterID != "cluster-default" {
			t.Fatalf("日志读取=%#v,%#v", resp, env.logCalls)
		}
		if env.logCalls[0].req.GetTailLines() != 100 {
			t.Fatalf("tail_lines 透传=%#v", env.logCalls[0].req)
		}
	})
}

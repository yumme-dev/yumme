package workergateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

type fakeRuntimeBackend struct {
	mu           sync.Mutex
	observations []deployment.Observation
	metrics      []deployment.RuntimeMetricInput
}

func (f *fakeRuntimeBackend) ClaimPending(context.Context, deployment.WorkerIdentity) (deployment.Dispatch, error) {
	return deployment.Dispatch{}, deployment.ErrNoPending
}
func (f *fakeRuntimeBackend) ApplyObservation(_ context.Context, _ deployment.WorkerIdentity, value deployment.Observation) (deployment.Ack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observations = append(f.observations, value)
	return deployment.Ack{Seq: value.Seq}, nil
}
func (f *fakeRuntimeBackend) ApplyRuntimeMetric(_ context.Context, _ deployment.WorkerIdentity, value deployment.RuntimeMetricInput) (deployment.Ack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics = append(f.metrics, value)
	return deployment.Ack{Seq: value.CollectedAt.UnixMilli()}, nil
}
func (f *fakeRuntimeBackend) FailOversizeDispatch(context.Context, deployment.WorkerIdentity, string, int64) error {
	return nil
}

func TestGatewayRoutesRuntimeMetricAndObservation(t *testing.T) {
	backend := &fakeRuntimeBackend{}
	env := setupTLS(t, func(config *Config) { config.Deployments = backend })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	collected := time.UnixMilli(1700000000000)
	netRx := int64(0)
	netTx := int64(512)
	diskRead := int64(1024)
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeMetric{RuntimeMetric: &platformv1.WorkerRuntimeMetric{WorkspaceId: "ws", ApplicationId: "app", EnvironmentId: "env-42", ReleaseId: "rel", Generation: 1, PodUid: "pod-1", CpuNanoCores: 5, CpuWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedUnixMilli: 1700000000000, NetworkRxBytesPerSec: &netRx, NetworkTxBytesPerSec: &netTx, DiskReadBytesPerSec: &diskRead}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{WorkspaceId: "ws", ApplicationId: "app", EnvironmentId: "env-42", OperationId: "op", ReleaseId: "rel", Generation: 1, Seq: 1, Kind: "OBSERVE", CollectedUnixMilli: 1700000000000}}}); err != nil {
		t.Fatal(err)
	}
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if ack := first.GetAck(); ack == nil || ack.Channel != "runtime-metric" || ack.Seq != 1700000000000 || ack.ExecutionId != "pod-1" {
		t.Fatalf("采样ack错误: %+v", first.GetAck())
	}
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if ack := second.GetAck(); ack == nil || ack.Channel != "deployment" || ack.Seq != 1 || ack.ExecutionId != "op" {
		t.Fatalf("观察ack错误: %+v", second.GetAck())
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.metrics) != 1 || backend.metrics[0].CPUWindowMillis != 1000 || backend.metrics[0].CPUNanoCores != 5 || !backend.metrics[0].CollectedAt.Equal(collected.UTC()) || backend.metrics[0].EnvironmentID != "env-42" {
		t.Fatalf("采样未正确路由: %+v", backend.metrics)
	}
	if m := backend.metrics[0]; m.NetworkRxBytesPerSec == nil || *m.NetworkRxBytesPerSec != 0 || m.NetworkTxBytesPerSec == nil || *m.NetworkTxBytesPerSec != 512 || m.DiskReadBytesPerSec == nil || *m.DiskReadBytesPerSec != 1024 || m.DiskWriteBytesPerSec != nil {
		t.Fatalf("optional IO metrics not routed faithfully: %+v", m)
	}
	if len(backend.observations) != 1 || backend.observations[0].EnvironmentID != "env-42" {
		t.Fatalf("部署观察未传递环境标识: %+v", backend.observations)
	}
}

func TestGatewayReadRuntimeLogsRoundTripAndBounds(t *testing.T) {
	env := setupTLS(t, nil)
	ctx := context.Background()

	// Offline cluster returns an error.
	if _, err := env.gateway.ReadRuntimeLogs(ctx, "301", &platformv1.WorkerRuntimeLogRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	}); err == nil {
		t.Fatal("expected offline error")
	}

	// Missing required target fields fail locally as INVALID_ARGUMENT.
	invalidResp, err := env.gateway.ReadRuntimeLogs(ctx, "301", &platformv1.WorkerRuntimeLogRequest{Namespace: "yumme-ws-prod"})
	if err != nil || invalidResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT, got %+v %v", invalidResp, err)
	}

	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	// Worker echo goroutine.
	go func() {
		msg, err := stream.Receive()
		if err != nil {
			return
		}
		req := msg.GetRuntimeLogRequest()
		if req == nil {
			return
		}
		_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeLogResponse{
			RuntimeLogResponse: &platformv1.WorkerRuntimeLogResponse{
				RequestId: req.RequestId,
				Content:   []byte("2026-12-25T12:00:00Z ready\n"),
				PodName:   "api-default-abc",
				PodUid:    "uid-1",
				Container: "app",
				ReleaseId: "rel-1",
				Pods: []*platformv1.RuntimePodInfo{
					{Name: "api-default-abc", Uid: "uid-1", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel-1"},
				},
			},
		}})
	}()

	resp, err := env.gateway.ReadRuntimeLogs(ctx, "301", &platformv1.WorkerRuntimeLogRequest{
		Namespace: "yumme-ws-prod", DeploymentName: "api-default",
		WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		TailLines: 200, Timestamps: true,
	})
	if err != nil {
		t.Fatalf("ReadRuntimeLogs: %v", err)
	}
	if resp.GetErrorCode() != "" || string(resp.GetContent()) != "2026-12-25T12:00:00Z ready\n" || len(resp.GetPods()) != 1 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Oversized response violates wire bounds and returns ErrProtocol.
	env.gateway.mu.Lock()
	sess := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if sess == nil {
		t.Fatal("expected live session")
	}
	if err := env.gateway.receiveRuntimeLogResponse(sess, &platformv1.WorkerRuntimeLogResponse{
		RequestId: "rtlog-big",
		Content:   []byte(strings.Repeat("x", workerprotocol.RuntimeLogMaxBytes+1)),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized content, got %v", err)
	}
	pods := make([]*platformv1.RuntimePodInfo, workerprotocol.RuntimePodLimit+1)
	if err := env.gateway.receiveRuntimeLogResponse(sess, &platformv1.WorkerRuntimeLogResponse{
		RequestId: "rtlog-pods",
		Pods:      pods,
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for too many pods, got %v", err)
	}
	if err := env.gateway.receiveRuntimeLogResponse(sess, &platformv1.WorkerRuntimeLogResponse{
		RequestId: strings.Repeat("a", 129),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized request_id, got %v", err)
	}
	if err := env.gateway.receiveRuntimeLogResponse(sess, &platformv1.WorkerRuntimeLogResponse{
		RequestId: "rtlog-err",
		ErrorCode: strings.Repeat("E", 65),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized error_code, got %v", err)
	}

	// Waiter cap surfaces UNAVAILABLE cleanly.
	env.gateway.mu.Lock()
	sess.runtimeLogWaiters = make(map[string]chan *platformv1.WorkerRuntimeLogResponse, maxRuntimeLogWaitersPerSession)
	for i := 0; i < maxRuntimeLogWaitersPerSession; i++ {
		sess.runtimeLogWaiters["busy-"+string(rune('a'+i))] = make(chan *platformv1.WorkerRuntimeLogResponse, 1)
	}
	env.gateway.mu.Unlock()
	busyResp, err := env.gateway.ReadRuntimeLogs(ctx, "301", &platformv1.WorkerRuntimeLogRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	if err != nil || busyResp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("expected UNAVAILABLE when waiter cap hit, got %+v %v", busyResp, err)
	}
}

func TestGatewayListRuntimePodsRoundTripAndBounds(t *testing.T) {
	env := setupTLS(t, nil)
	ctx := context.Background()

	// Offline cluster returns an error.
	if _, err := env.gateway.ListRuntimePods(ctx, "301", &platformv1.WorkerRuntimePodsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	}); err == nil {
		t.Fatal("expected offline error")
	}

	// Missing required target fields fail locally as INVALID_ARGUMENT.
	invalidResp, err := env.gateway.ListRuntimePods(ctx, "301", &platformv1.WorkerRuntimePodsRequest{Namespace: "yumme-ws-prod"})
	if err != nil || invalidResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT, got %+v %v", invalidResp, err)
	}

	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	// Worker echo goroutine.
	go func() {
		msg, err := stream.Receive()
		if err != nil {
			return
		}
		req := msg.GetRuntimePodsRequest()
		if req == nil {
			return
		}
		_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodsResponse{
			RuntimePodsResponse: &platformv1.WorkerRuntimePodsResponse{
				RequestId: req.RequestId,
				Pods: []*platformv1.RuntimePodInfo{
					{Name: "api-default-abc", Uid: "uid-1", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel-1", PodIp: "10.42.0.5"},
				},
			},
		}})
	}()

	resp, err := env.gateway.ListRuntimePods(ctx, "301", &platformv1.WorkerRuntimePodsRequest{
		Namespace: "yumme-ws-prod", DeploymentName: "api-default",
		WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	if err != nil {
		t.Fatalf("ListRuntimePods: %v", err)
	}
	if resp.GetErrorCode() != "" || len(resp.GetPods()) != 1 || resp.GetPods()[0].GetName() != "api-default-abc" || resp.GetPods()[0].GetPodIp() != "10.42.0.5" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Oversized response violates wire bounds and returns ErrProtocol.
	env.gateway.mu.Lock()
	sess := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if sess == nil {
		t.Fatal("expected live session")
	}
	if err := env.gateway.receiveRuntimePodsResponse(sess, &platformv1.WorkerRuntimePodsResponse{
		RequestId: strings.Repeat("a", 129),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized request_id, got %v", err)
	}
	pods := make([]*platformv1.RuntimePodInfo, workerprotocol.RuntimePodLimit+1)
	if err := env.gateway.receiveRuntimePodsResponse(sess, &platformv1.WorkerRuntimePodsResponse{
		RequestId: "rtpod-pods",
		Pods:      pods,
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for too many pods, got %v", err)
	}
	if err := env.gateway.receiveRuntimePodsResponse(sess, &platformv1.WorkerRuntimePodsResponse{
		RequestId: "rtpod-err",
		ErrorCode: strings.Repeat("E", 65),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized error_code, got %v", err)
	}

	// Waiter cap surfaces UNAVAILABLE cleanly.
	env.gateway.mu.Lock()
	sess.runtimePodsWaiters = make(map[string]chan *platformv1.WorkerRuntimePodsResponse, maxRuntimePodWaitersPerSession)
	for i := 0; i < maxRuntimePodWaitersPerSession; i++ {
		sess.runtimePodsWaiters["busy-"+string(rune('a'+i))] = make(chan *platformv1.WorkerRuntimePodsResponse, 1)
	}
	env.gateway.mu.Unlock()
	busyResp, err := env.gateway.ListRuntimePods(ctx, "301", &platformv1.WorkerRuntimePodsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	if err != nil || busyResp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("expected UNAVAILABLE when waiter cap hit, got %+v %v", busyResp, err)
	}
}

func TestGatewayListRuntimePodEventsRoundTripAndBounds(t *testing.T) {
	env := setupTLS(t, nil)
	ctx := context.Background()

	// Offline cluster returns an error.
	if _, err := env.gateway.ListRuntimePodEvents(ctx, "301", &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "api-default-abc",
	}); err == nil {
		t.Fatal("expected offline error")
	}

	// Missing required target fields fail locally as INVALID_ARGUMENT.
	invalidResp, err := env.gateway.ListRuntimePodEvents(ctx, "301", &platformv1.WorkerRuntimePodEventsRequest{Namespace: "yumme-ws-prod"})
	if err != nil || invalidResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT, got %+v %v", invalidResp, err)
	}
	// A complete base request without the pod name is still invalid.
	noPodResp, err := env.gateway.ListRuntimePodEvents(ctx, "301", &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	if err != nil || noPodResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT without pod name, got %+v %v", noPodResp, err)
	}

	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	// Worker echo goroutine.
	go func() {
		msg, err := stream.Receive()
		if err != nil {
			return
		}
		req := msg.GetRuntimePodEventsRequest()
		if req == nil {
			return
		}
		_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodEventsResponse{
			RuntimePodEventsResponse: &platformv1.WorkerRuntimePodEventsResponse{
				RequestId: req.RequestId,
				PodName:   req.PodName,
				PodUid:    "uid-1",
				Events: []*platformv1.RuntimePodEventInfo{
					{Type: "Normal", Reason: "Scheduled", Message: "Assigned to node-1", Count: 1, SourceComponent: "default-scheduler"},
				},
				Truncated: false,
			},
		}})
	}()

	resp, err := env.gateway.ListRuntimePodEvents(ctx, "301", &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		PodName: "api-default-abc", Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListRuntimePodEvents: %v", err)
	}
	if resp.GetErrorCode() != "" || resp.GetPodName() != "api-default-abc" || resp.GetPodUid() != "uid-1" || len(resp.GetEvents()) != 1 || resp.GetEvents()[0].GetReason() != "Scheduled" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Oversized response violates wire bounds and returns ErrProtocol.
	env.gateway.mu.Lock()
	sess := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if sess == nil {
		t.Fatal("expected live session")
	}
	if err := env.gateway.receiveRuntimePodEventsResponse(sess, &platformv1.WorkerRuntimePodEventsResponse{
		RequestId: strings.Repeat("a", 129),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized request_id, got %v", err)
	}
	events := make([]*platformv1.RuntimePodEventInfo, workerprotocol.RuntimePodEventLimit+1)
	if err := env.gateway.receiveRuntimePodEventsResponse(sess, &platformv1.WorkerRuntimePodEventsResponse{
		RequestId: "rtpev-events",
		Events:    events,
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for too many events, got %v", err)
	}
	if err := env.gateway.receiveRuntimePodEventsResponse(sess, &platformv1.WorkerRuntimePodEventsResponse{
		RequestId: "rtpev-err",
		ErrorCode: strings.Repeat("E", 65),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized error_code, got %v", err)
	}

	// Waiter cap surfaces UNAVAILABLE cleanly.
	env.gateway.mu.Lock()
	sess.runtimePodEventsWaiters = make(map[string]chan *platformv1.WorkerRuntimePodEventsResponse, maxRuntimePodWaitersPerSession)
	for i := 0; i < maxRuntimePodWaitersPerSession; i++ {
		sess.runtimePodEventsWaiters["busy-"+string(rune('a'+i))] = make(chan *platformv1.WorkerRuntimePodEventsResponse, 1)
	}
	env.gateway.mu.Unlock()
	busyResp, err := env.gateway.ListRuntimePodEvents(ctx, "301", &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "api-default-abc",
	})
	if err != nil || busyResp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("expected UNAVAILABLE when waiter cap hit, got %+v %v", busyResp, err)
	}
}

func TestGatewayRestartRuntimePodRoundTripAndBounds(t *testing.T) {
	env := setupTLS(t, nil)
	ctx := context.Background()

	// Offline cluster returns an error.
	if _, err := env.gateway.RestartRuntimePod(ctx, "301", &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "api-default-abc", PodUid: "uid-1",
	}); err == nil {
		t.Fatal("expected offline error")
	}

	// Missing required target fields fail locally as INVALID_ARGUMENT.
	invalidResp, err := env.gateway.RestartRuntimePod(ctx, "301", &platformv1.WorkerRuntimePodRestartRequest{Namespace: "yumme-ws-prod"})
	if err != nil || invalidResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT, got %+v %v", invalidResp, err)
	}
	// A complete base request without the pod name is still invalid.
	noPodResp, err := env.gateway.RestartRuntimePod(ctx, "301", &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	if err != nil || noPodResp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT without pod name, got %+v %v", noPodResp, err)
	}

	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	// Worker echo goroutine.
	go func() {
		msg, err := stream.Receive()
		if err != nil {
			return
		}
		req := msg.GetRuntimePodRestartRequest()
		if req == nil {
			return
		}
		_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodRestartResponse{
			RuntimePodRestartResponse: &platformv1.WorkerRuntimePodRestartResponse{
				RequestId: req.RequestId,
				PodName:   req.PodName,
				PodUid:    req.PodUid,
			},
		}})
	}()

	resp, err := env.gateway.RestartRuntimePod(ctx, "301", &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		PodName: "api-default-abc", PodUid: "uid-1",
	})
	if err != nil {
		t.Fatalf("RestartRuntimePod: %v", err)
	}
	if resp.GetErrorCode() != "" || resp.GetPodName() != "api-default-abc" || resp.GetPodUid() != "uid-1" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Oversized response violates wire bounds and returns ErrProtocol.
	env.gateway.mu.Lock()
	sess := env.gateway.sessions["301"]
	env.gateway.mu.Unlock()
	if sess == nil {
		t.Fatal("expected live session")
	}
	if err := env.gateway.receiveRuntimePodRestartResponse(sess, &platformv1.WorkerRuntimePodRestartResponse{
		RequestId: strings.Repeat("a", 129),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized request_id, got %v", err)
	}
	if err := env.gateway.receiveRuntimePodRestartResponse(sess, &platformv1.WorkerRuntimePodRestartResponse{
		RequestId: "rtprst-msg",
		Message:   strings.Repeat("m", workerprotocol.RuntimePodStatusMaxMessageBytes+1),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized message, got %v", err)
	}
	if err := env.gateway.receiveRuntimePodRestartResponse(sess, &platformv1.WorkerRuntimePodRestartResponse{
		RequestId: "rtprst-err",
		ErrorCode: strings.Repeat("E", 65),
	}); err != workerprotocol.ErrProtocol {
		t.Fatalf("expected ErrProtocol for oversized error_code, got %v", err)
	}

	// Waiter cap surfaces UNAVAILABLE cleanly.
	env.gateway.mu.Lock()
	sess.runtimePodRestartWaiters = make(map[string]chan *platformv1.WorkerRuntimePodRestartResponse, maxRuntimePodWaitersPerSession)
	for i := 0; i < maxRuntimePodWaitersPerSession; i++ {
		sess.runtimePodRestartWaiters["busy-"+string(rune('a'+i))] = make(chan *platformv1.WorkerRuntimePodRestartResponse, 1)
	}
	env.gateway.mu.Unlock()
	busyResp, err := env.gateway.RestartRuntimePod(ctx, "301", &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "api-default-abc",
	})
	if err != nil || busyResp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("expected UNAVAILABLE when waiter cap hit, got %+v %v", busyResp, err)
	}
}

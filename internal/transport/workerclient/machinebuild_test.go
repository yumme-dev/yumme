package workerclient

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func machineBuildTestConfig(callback func(context.Context, *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse) *WorkerClient {
	return &WorkerClient{config: WorkerConfig{ConfigureMachineBuild: callback}, active: map[string]bool{}}
}

// A machine build-config request is answered on the outbound channel with the
// request id echoed and the callback's machine projection attached.
func TestHandleMachineBuildConfigRequestAppliesCallback(t *testing.T) {
	configured := make(chan string, 1)
	client := machineBuildTestConfig(func(_ context.Context, req *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
		configured <- req.MachineName
		return &platformv1.WorkerMachineBuildConfigResponse{Machine: &platformv1.ClusterMachine{Name: req.MachineName, BuildRole: req.BuildRole}}
	})
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handleMachineBuildConfigRequest(ctx, &platformv1.WorkerMachineBuildConfigRequest{RequestId: "req-1", MachineName: "build-a", BuildRole: "DEDICATED", ConcurrencyMode: "AUTO"}, outbound)

	select {
	case envelope := <-outbound:
		response := envelope.GetMachineBuildConfigResponse()
		if response == nil {
			t.Fatalf("应回 MachineBuildConfigResponse: %+v", envelope.Payload)
		}
		if response.RequestId != "req-1" || response.ErrorCode != "" {
			t.Fatalf("request id 应原样回带且无错误: %+v", response)
		}
		if response.Machine == nil || response.Machine.Name != "build-a" || response.Machine.BuildRole != "DEDICATED" {
			t.Fatalf("应携带更新后的机器投影: %+v", response.Machine)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到响应")
	}
	if got := <-configured; got != "build-a" {
		t.Fatalf("回调应收到机器名: %s", got)
	}
}

// Without the callback the worker answers UNAVAILABLE; the callback's nil
// response and a missing request id are normalized/dropped respectively.
func TestHandleMachineBuildConfigRequestDegradations(t *testing.T) {
	t.Run("nil callback answers UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleMachineBuildConfigRequest(ctx, &platformv1.WorkerMachineBuildConfigRequest{RequestId: "req-2", MachineName: "n1"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetMachineBuildConfigResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" || response.RequestId != "req-2" {
				t.Fatalf("应回 UNAVAILABLE 并回带 request id: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到响应")
		}
	})
	t.Run("nil callback response is normalized", func(t *testing.T) {
		client := machineBuildTestConfig(func(context.Context, *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
			return nil
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleMachineBuildConfigRequest(ctx, &platformv1.WorkerMachineBuildConfigRequest{RequestId: "req-3", MachineName: "n1"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetMachineBuildConfigResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" {
				t.Fatalf("回调返回 nil 应归一化为 UNAVAILABLE: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到响应")
		}
	})
	t.Run("empty request id is dropped", func(t *testing.T) {
		called := false
		client := machineBuildTestConfig(func(context.Context, *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
			called = true
			return &platformv1.WorkerMachineBuildConfigResponse{}
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleMachineBuildConfigRequest(ctx, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1"}, outbound)
		select {
		case envelope := <-outbound:
			t.Fatalf("无 request id 的请求不得产生响应: %+v", envelope)
		case <-time.After(100 * time.Millisecond):
		}
		if called {
			t.Fatal("无 request id 的请求不得调用回调")
		}
	})
}

// Callback failures surface as structured error codes on the response, never
// as stream failures.
func TestHandleMachineBuildConfigRequestCarriesErrorCode(t *testing.T) {
	client := machineBuildTestConfig(func(context.Context, *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "NOT_FOUND", Message: "machine ghost not found"}
	})
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handleMachineBuildConfigRequest(ctx, &platformv1.WorkerMachineBuildConfigRequest{RequestId: "req-4", MachineName: "ghost"}, outbound)
	select {
	case envelope := <-outbound:
		response := envelope.GetMachineBuildConfigResponse()
		if response == nil || response.ErrorCode != "NOT_FOUND" || response.RequestId != "req-4" {
			t.Fatalf("应回带结构化错误码: %+v", response)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到响应")
	}
}

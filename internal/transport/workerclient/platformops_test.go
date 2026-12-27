package workerclient

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// platformOpsTestClient builds a WorkerClient carrying only the platform
// ops callbacks under test.
func platformOpsTestClient(prune func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse, upgrade func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse) *WorkerClient {
	return &WorkerClient{config: WorkerConfig{PruneBuildCache: prune, UpgradePlatform: upgrade}, active: map[string]bool{}}
}

// A cache prune request is answered on the outbound channel with the request
// id echoed and the callback's results attached.
func TestHandleBuildCachePruneRequestAppliesCallback(t *testing.T) {
	pruned := make(chan string, 1)
	client := platformOpsTestClient(func(_ context.Context, req *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
		pruned <- req.MachineName
		return &platformv1.WorkerBuildCachePruneResponse{TotalReclaimedBytes: 1234, Results: []*platformv1.BuildCachePruneTarget{{MachineName: req.MachineName, Ok: true, ReclaimedBytes: 1234}}}
	}, nil)
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-1", MachineName: "build-a"}, outbound)

	select {
	case envelope := <-outbound:
		response := envelope.GetBuildCachePruneResponse()
		if response == nil {
			t.Fatalf("应回 BuildCachePruneResponse: %+v", envelope.Payload)
		}
		if response.RequestId != "req-1" || response.ErrorCode != "" || response.TotalReclaimedBytes != 1234 {
			t.Fatalf("request id 应原样回带且携带结果: %+v", response)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到响应")
	}
	if got := <-pruned; got != "build-a" {
		t.Fatalf("回调应收到机器名: %s", got)
	}
}

// A platform upgrade request is answered with the callback's response echoed
// under the original request id.
func TestHandlePlatformUpgradeRequestAppliesCallback(t *testing.T) {
	upgraded := make(chan string, 1)
	client := platformOpsTestClient(nil, func(_ context.Context, req *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
		upgraded <- req.TargetVersion
		return &platformv1.WorkerPlatformUpgradeResponse{TargetVersion: req.TargetVersion, MigrateJobName: "yumme-server-upgrade-v0-3-0-abc123"}
	})
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-2", TargetVersion: "v0.3.0"}, outbound)

	select {
	case envelope := <-outbound:
		response := envelope.GetPlatformUpgradeResponse()
		if response == nil {
			t.Fatalf("应回 PlatformUpgradeResponse: %+v", envelope.Payload)
		}
		if response.RequestId != "req-2" || response.ErrorCode != "" || response.TargetVersion != "v0.3.0" || response.MigrateJobName == "" {
			t.Fatalf("request id 应原样回带且携带升级结果: %+v", response)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到响应")
	}
	if got := <-upgraded; got != "v0.3.0" {
		t.Fatalf("回调应收到目标版本: %s", got)
	}
}

// Without the callbacks the worker answers UNAVAILABLE; nil callback
// responses are normalized and missing request ids are dropped silently.
func TestPlatformOpsDegradations(t *testing.T) {
	t.Run("nil prune callback answers UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{UpgradePlatform: func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
			return nil
		}}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-3"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetBuildCachePruneResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" || response.RequestId != "req-3" {
				t.Fatalf("应回 UNAVAILABLE 并回带 request id: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到响应")
		}
	})
	t.Run("nil upgrade callback answers UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-4"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetPlatformUpgradeResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" || response.RequestId != "req-4" {
				t.Fatalf("应回 UNAVAILABLE 并回带 request id: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到响应")
		}
	})
	t.Run("nil callback response is normalized", func(t *testing.T) {
		client := platformOpsTestClient(func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
			return nil
		}, func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
			return nil
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 2)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-5"}, outbound)
		client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-6"}, outbound)
		for i := 0; i < 2; i++ {
			select {
			case envelope := <-outbound:
				if response := envelope.GetBuildCachePruneResponse(); response != nil && (response.ErrorCode != "UNAVAILABLE" || response.RequestId != "req-5") {
					t.Fatalf("回调返回 nil 应归一化并回带 request id: %+v", response)
				}
				if response := envelope.GetPlatformUpgradeResponse(); response != nil && (response.ErrorCode != "UNAVAILABLE" || response.RequestId != "req-6") {
					t.Fatalf("回调返回 nil 应归一化并回带 request id: %+v", response)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("未收到响应")
			}
		}
	})
	t.Run("empty request id is dropped", func(t *testing.T) {
		pruneCalled, upgradeCalled := false, false
		client := platformOpsTestClient(
			func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
				pruneCalled = true
				return &platformv1.WorkerBuildCachePruneResponse{}
			},
			func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
				upgradeCalled = true
				return &platformv1.WorkerPlatformUpgradeResponse{}
			},
		)
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{MachineName: "build-a"}, outbound)
		client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v0.3.0"}, outbound)
		select {
		case envelope := <-outbound:
			t.Fatalf("无 request id 的请求不得产生响应: %+v", envelope)
		case <-time.After(100 * time.Millisecond):
		}
		if pruneCalled || upgradeCalled {
			t.Fatal("无 request id 的请求不得调用回调")
		}
	})
}

// The concurrency-1 semaphores answer a second overlapping request with
// UNAVAILABLE immediately; the first request still completes afterwards.
func TestPlatformOpsSemaphoreRejection(t *testing.T) {
	t.Run("second cache prune is rejected", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		client := platformOpsTestClient(func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
			close(started)
			<-release
			return &platformv1.WorkerBuildCachePruneResponse{TotalReclaimedBytes: 1}
		}, nil)
		outbound := make(chan *platformv1.WorkerEnvelope, 4)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-7"}, outbound)
		<-started
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-8"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetBuildCachePruneResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" || response.Message != "another cache prune is already running" || response.RequestId != "req-8" {
				t.Fatalf("并发 prune 应回 UNAVAILABLE: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("并发请求应立即被拒")
		}
		close(release)
		select {
		case envelope := <-outbound:
			response := envelope.GetBuildCachePruneResponse()
			if response == nil || response.RequestId != "req-7" || response.ErrorCode != "" {
				t.Fatalf("首个请求完成后应正常回带: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到首个请求的响应")
		}
	})
	t.Run("second platform upgrade is rejected", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		client := platformOpsTestClient(nil, func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
			close(started)
			<-release
			return &platformv1.WorkerPlatformUpgradeResponse{TargetVersion: "v0.3.0"}
		})
		outbound := make(chan *platformv1.WorkerEnvelope, 4)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-9"}, outbound)
		<-started
		client.handlePlatformUpgradeRequest(ctx, &platformv1.WorkerPlatformUpgradeRequest{RequestId: "req-10"}, outbound)
		select {
		case envelope := <-outbound:
			response := envelope.GetPlatformUpgradeResponse()
			if response == nil || response.ErrorCode != "UNAVAILABLE" || response.Message != "another platform upgrade is already running" || response.RequestId != "req-10" {
				t.Fatalf("并发升级应回 UNAVAILABLE: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("并发请求应立即被拒")
		}
		close(release)
		select {
		case envelope := <-outbound:
			response := envelope.GetPlatformUpgradeResponse()
			if response == nil || response.RequestId != "req-9" || response.ErrorCode != "" {
				t.Fatalf("首个请求完成后应正常回带: %+v", response)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到首个请求的响应")
		}
	})
	t.Run("semaphore is released after completion", func(t *testing.T) {
		client := platformOpsTestClient(func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
			return &platformv1.WorkerBuildCachePruneResponse{}
		}, nil)
		outbound := make(chan *platformv1.WorkerEnvelope, 4)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-11"}, outbound)
		// Callback entry does not imply completion. Wait for the deferred
		// release before submitting the next operation.
		select {
		case client.buildCachePruneSem <- struct{}{}:
			<-client.buildCachePruneSem
		case <-time.After(2 * time.Second):
			t.Fatal("first cache prune did not release its slot")
		}
		client.handleBuildCachePruneRequest(ctx, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-12"}, outbound)
		// Drain: req-11's response may still sit in the buffered channel ahead
		// of req-12's, so keep reading until the second response arrives.
		deadline := time.Now().Add(2 * time.Second)
		for {
			select {
			case envelope := <-outbound:
				response := envelope.GetBuildCachePruneResponse()
				if response == nil || response.RequestId != "req-12" {
					continue
				}
				if response.ErrorCode != "" {
					t.Fatalf("释放后的第二个请求应正常执行: %+v", response)
				}
			case <-time.After(time.Until(deadline)):
				t.Fatal("释放后的请求未执行")
			}
			break
		}
	})
}

// Nil requests are dropped without touching the callbacks.
func TestPlatformOpsNilRequestDropped(t *testing.T) {
	pruneCalled, upgradeCalled := false, false
	client := platformOpsTestClient(
		func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
			pruneCalled = true
			return &platformv1.WorkerBuildCachePruneResponse{}
		},
		func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse {
			upgradeCalled = true
			return &platformv1.WorkerPlatformUpgradeResponse{}
		},
	)
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.handleBuildCachePruneRequest(ctx, nil, outbound)
	client.handlePlatformUpgradeRequest(ctx, nil, outbound)
	select {
	case envelope := <-outbound:
		t.Fatalf("nil 请求不得产生响应: %+v", envelope)
	case <-time.After(100 * time.Millisecond):
	}
	if pruneCalled || upgradeCalled {
		t.Fatal("nil 请求不得调用回调")
	}
}

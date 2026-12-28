// Pod-level runtime observation dispatch tests: verifies the round trip of
// all three request/response envelopes, nil-callback degradation to
// UNAVAILABLE, nil response normalization, empty-request-id dropping, and the
// shared concurrency bound across pod listing / events / restart.
package workerclient

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func TestHandleRuntimePodsRequestRoundTrip(t *testing.T) {
	gotReq := make(chan *platformv1.WorkerRuntimePodsRequest, 1)
	client := &WorkerClient{
		config: WorkerConfig{
			ListRuntimePods: func(_ context.Context, req *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
				gotReq <- req
				return &platformv1.WorkerRuntimePodsResponse{
					Pods: []*platformv1.RuntimePodInfo{{Name: "app-pod-1", Uid: "uid-1", Ready: true}},
				}
			},
		},
		active: map[string]bool{},
	}
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client.handleRuntimePodsRequest(ctx, &platformv1.WorkerRuntimePodsRequest{
		RequestId:      "req-pods-1",
		Namespace:      "prod-team",
		DeploymentName: "app1-default",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	}, outbound)

	select {
	case env := <-outbound:
		resp := env.GetRuntimePodsResponse()
		if resp == nil {
			t.Fatalf("expected RuntimePodsResponse, got %+v", env.Payload)
		}
		if resp.RequestId != "req-pods-1" || resp.ErrorCode != "" || len(resp.Pods) != 1 || resp.Pods[0].Name != "app-pod-1" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime pods response")
	}

	req := <-gotReq
	if req.Namespace != "prod-team" || req.DeploymentName != "app1-default" || req.DeploymentSlot != "default" {
		t.Fatalf("callback received unexpected request: %+v", req)
	}
}

func TestHandleRuntimePodEventsRequestRoundTrip(t *testing.T) {
	client := &WorkerClient{
		config: WorkerConfig{
			ListRuntimePodEvents: func(_ context.Context, req *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse {
				return &platformv1.WorkerRuntimePodEventsResponse{
					PodName:   "app-pod-1",
					PodUid:    "uid-1",
					Truncated: true,
					Events:    []*platformv1.RuntimePodEventInfo{{Type: "Warning", Reason: "BackOff", Count: 3}},
				}
			},
		},
		active: map[string]bool{},
	}
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client.handleRuntimePodEventsRequest(ctx, &platformv1.WorkerRuntimePodEventsRequest{
		RequestId: "req-events-1", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "app-pod-1", Limit: 20,
	}, outbound)

	select {
	case env := <-outbound:
		resp := env.GetRuntimePodEventsResponse()
		if resp == nil {
			t.Fatalf("expected RuntimePodEventsResponse, got %+v", env.Payload)
		}
		if resp.RequestId != "req-events-1" || resp.ErrorCode != "" || !resp.Truncated || len(resp.Events) != 1 || resp.Events[0].Reason != "BackOff" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime pod events response")
	}
}

func TestHandleRuntimePodRestartRequestRoundTrip(t *testing.T) {
	client := &WorkerClient{
		config: WorkerConfig{
			RestartRuntimePod: func(_ context.Context, req *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse {
				return &platformv1.WorkerRuntimePodRestartResponse{PodName: req.PodName, PodUid: "uid-new-1"}
			},
		},
		active: map[string]bool{},
	}
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client.handleRuntimePodRestartRequest(ctx, &platformv1.WorkerRuntimePodRestartRequest{
		RequestId: "req-restart-1", Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "app-pod-1", PodUid: "uid-1",
	}, outbound)

	select {
	case env := <-outbound:
		resp := env.GetRuntimePodRestartResponse()
		if resp == nil {
			t.Fatalf("expected RuntimePodRestartResponse, got %+v", env.Payload)
		}
		if resp.RequestId != "req-restart-1" || resp.ErrorCode != "" || resp.PodName != "app-pod-1" || resp.PodUid != "uid-new-1" {
			t.Fatalf("unexpected response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime pod restart response")
	}
}

func TestHandleRuntimePodRequestsDegradations(t *testing.T) {
	podsRequest := func(id string) *platformv1.WorkerRuntimePodsRequest {
		return &platformv1.WorkerRuntimePodsRequest{RequestId: id, Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default"}
	}
	eventsRequest := func(id string) *platformv1.WorkerRuntimePodEventsRequest {
		return &platformv1.WorkerRuntimePodEventsRequest{RequestId: id, Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "app-pod-1"}
	}
	restartRequest := func(id string) *platformv1.WorkerRuntimePodRestartRequest {
		return &platformv1.WorkerRuntimePodRestartRequest{RequestId: id, Namespace: "prod-team", WorkspaceId: "ws-1", ApplicationId: "app-1", DeploymentSlot: "default", PodName: "app-pod-1"}
	}

	t.Run("nil callbacks return UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 3)
		ctx := context.Background()
		client.handleRuntimePodsRequest(ctx, podsRequest("req-pods-nil"), outbound)
		client.handleRuntimePodEventsRequest(ctx, eventsRequest("req-events-nil"), outbound)
		client.handleRuntimePodRestartRequest(ctx, restartRequest("req-restart-nil"), outbound)
		for i := 0; i < 3; i++ {
			select {
			case env := <-outbound:
				var code string
				switch value := env.Payload.(type) {
				case *platformv1.WorkerEnvelope_RuntimePodsResponse:
					code = value.RuntimePodsResponse.ErrorCode
				case *platformv1.WorkerEnvelope_RuntimePodEventsResponse:
					code = value.RuntimePodEventsResponse.ErrorCode
				case *platformv1.WorkerEnvelope_RuntimePodRestartResponse:
					code = value.RuntimePodRestartResponse.ErrorCode
				default:
					t.Fatalf("unexpected payload: %+v", env.Payload)
				}
				if code != "UNAVAILABLE" {
					t.Fatalf("expected UNAVAILABLE, got %q", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for UNAVAILABLE responses")
			}
		}
	})

	t.Run("nil responses normalized to UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{
			config: WorkerConfig{
				ListRuntimePods: func(context.Context, *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
					return nil
				},
				ListRuntimePodEvents: func(context.Context, *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse {
					return nil
				},
				RestartRuntimePod: func(context.Context, *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse {
					return nil
				},
			},
			active: map[string]bool{},
		}
		outbound := make(chan *platformv1.WorkerEnvelope, 3)
		ctx := context.Background()
		client.handleRuntimePodsRequest(ctx, podsRequest("req-nil-pods"), outbound)
		client.handleRuntimePodEventsRequest(ctx, eventsRequest("req-nil-events"), outbound)
		client.handleRuntimePodRestartRequest(ctx, restartRequest("req-nil-restart"), outbound)
		for i := 0; i < 3; i++ {
			select {
			case env := <-outbound:
				var code, id string
				switch value := env.Payload.(type) {
				case *platformv1.WorkerEnvelope_RuntimePodsResponse:
					code, id = value.RuntimePodsResponse.ErrorCode, value.RuntimePodsResponse.RequestId
				case *platformv1.WorkerEnvelope_RuntimePodEventsResponse:
					code, id = value.RuntimePodEventsResponse.ErrorCode, value.RuntimePodEventsResponse.RequestId
				case *platformv1.WorkerEnvelope_RuntimePodRestartResponse:
					code, id = value.RuntimePodRestartResponse.ErrorCode, value.RuntimePodRestartResponse.RequestId
				default:
					t.Fatalf("unexpected payload: %+v", env.Payload)
				}
				if code != "UNAVAILABLE" || id == "" {
					t.Fatalf("expected normalized UNAVAILABLE with request id, got code=%q id=%q", code, id)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for normalized responses")
			}
		}
	})

	t.Run("empty request id dropped", func(t *testing.T) {
		calls := 0
		client := &WorkerClient{
			config: WorkerConfig{
				ListRuntimePods: func(context.Context, *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
					calls++
					return &platformv1.WorkerRuntimePodsResponse{}
				},
			},
			active: map[string]bool{},
		}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		client.handleRuntimePodsRequest(context.Background(), podsRequest(""), outbound)
		select {
		case env := <-outbound:
			t.Fatalf("empty request id must not emit response: %+v", env)
		default:
		}
		if calls != 0 {
			t.Fatalf("empty request id must not reach the callback, calls=%d", calls)
		}
	})
}

func TestHandleRuntimePodRequestsConcurrencyBound(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, maxConcurrentRuntimePods)
	client := &WorkerClient{
		config: WorkerConfig{
			ListRuntimePods: func(ctx context.Context, req *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse {
				started <- "pods"
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &platformv1.WorkerRuntimePodsResponse{RequestId: req.RequestId}
			},
			ListRuntimePodEvents: func(ctx context.Context, req *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse {
				started <- "events"
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &platformv1.WorkerRuntimePodEventsResponse{RequestId: req.RequestId}
			},
			RestartRuntimePod: func(ctx context.Context, req *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse {
				started <- "restart"
				select {
				case <-release:
				case <-ctx.Done():
				}
				return &platformv1.WorkerRuntimePodRestartResponse{RequestId: req.RequestId}
			},
		},
		active: map[string]bool{},
	}
	outbound := make(chan *platformv1.WorkerEnvelope, maxConcurrentRuntimePods+3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Saturate the shared runtimePodSem with pod listing requests.
	for i := 0; i < maxConcurrentRuntimePods; i++ {
		client.handleRuntimePodsRequest(ctx, &platformv1.WorkerRuntimePodsRequest{RequestId: "busy"}, outbound)
	}
	for i := 0; i < maxConcurrentRuntimePods; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for saturated handlers")
		}
	}

	// All three op types share one bound: overflow requests must get
	// UNAVAILABLE immediately instead of queueing.
	client.handleRuntimePodEventsRequest(ctx, &platformv1.WorkerRuntimePodEventsRequest{RequestId: "overflow-events"}, outbound)
	client.handleRuntimePodRestartRequest(ctx, &platformv1.WorkerRuntimePodRestartRequest{RequestId: "overflow-restart"}, outbound)
	client.handleRuntimePodsRequest(ctx, &platformv1.WorkerRuntimePodsRequest{RequestId: "overflow-pods"}, outbound)

	for i := 0; i < 3; i++ {
		select {
		case env := <-outbound:
			var code, id string
			switch value := env.Payload.(type) {
			case *platformv1.WorkerEnvelope_RuntimePodsResponse:
				code, id = value.RuntimePodsResponse.ErrorCode, value.RuntimePodsResponse.RequestId
			case *platformv1.WorkerEnvelope_RuntimePodEventsResponse:
				code, id = value.RuntimePodEventsResponse.ErrorCode, value.RuntimePodEventsResponse.RequestId
			case *platformv1.WorkerEnvelope_RuntimePodRestartResponse:
				code, id = value.RuntimePodRestartResponse.ErrorCode, value.RuntimePodRestartResponse.RequestId
			default:
				t.Fatalf("unexpected payload: %+v", env.Payload)
			}
			if code != "UNAVAILABLE" || id == "" {
				t.Fatalf("overflow must return UNAVAILABLE with request id, got code=%q id=%q", code, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for overflow UNAVAILABLE responses")
		}
	}
	close(release)
}

package workerclient

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func TestHandleRuntimeLogRequestRoundTrip(t *testing.T) {
	gotReq := make(chan *platformv1.WorkerRuntimeLogRequest, 1)
	client := &WorkerClient{
		config: WorkerConfig{
			ReadRuntimeLogs: func(_ context.Context, req *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse {
				gotReq <- req
				return &platformv1.WorkerRuntimeLogResponse{
					Content: []byte("hello runtime\n"),
					PodName: "app-pod-1",
					PodUid:  "uid-1",
					Pods:    []*platformv1.RuntimePodInfo{{Name: "app-pod-1", Uid: "uid-1", Ready: true}},
				}
			},
		},
		active: map[string]bool{},
	}
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client.handleRuntimeLogRequest(ctx, &platformv1.WorkerRuntimeLogRequest{
		RequestId:      "req-rt-1",
		Namespace:      "prod-team",
		WorkspaceId:    "ws-1",
		ApplicationId:  "app-1",
		DeploymentSlot: "default",
	}, outbound)

	select {
	case env := <-outbound:
		resp := env.GetRuntimeLogResponse()
		if resp == nil {
			t.Fatalf("expected RuntimeLogResponse, got %+v", env.Payload)
		}
		if resp.RequestId != "req-rt-1" || resp.ErrorCode != "" || string(resp.Content) != "hello runtime\n" || len(resp.Pods) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime log response")
	}

	req := <-gotReq
	if req.Namespace != "prod-team" || req.DeploymentSlot != "default" {
		t.Fatalf("callback received unexpected request: %+v", req)
	}
}

func TestHandleRuntimeLogRequestDegradations(t *testing.T) {
	t.Run("empty request id dropped", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		client.handleRuntimeLogRequest(context.Background(), &platformv1.WorkerRuntimeLogRequest{}, outbound)
		select {
		case env := <-outbound:
			t.Fatalf("empty request id must not emit response: %+v", env)
		default:
		}
	})

	t.Run("nil callback returns UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{config: WorkerConfig{}, active: map[string]bool{}}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		client.handleRuntimeLogRequest(context.Background(), &platformv1.WorkerRuntimeLogRequest{RequestId: "req-nil"}, outbound)
		select {
		case env := <-outbound:
			resp := env.GetRuntimeLogResponse()
			if resp == nil || resp.RequestId != "req-nil" || resp.ErrorCode != "UNAVAILABLE" {
				t.Fatalf("expected UNAVAILABLE, got %+v", resp)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out")
		}
	})

	t.Run("nil response normalized to UNAVAILABLE", func(t *testing.T) {
		client := &WorkerClient{
			config: WorkerConfig{
				ReadRuntimeLogs: func(context.Context, *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse {
					return nil
				},
			},
			active: map[string]bool{},
		}
		outbound := make(chan *platformv1.WorkerEnvelope, 1)
		client.handleRuntimeLogRequest(context.Background(), &platformv1.WorkerRuntimeLogRequest{RequestId: "req-nil-resp"}, outbound)
		select {
		case env := <-outbound:
			resp := env.GetRuntimeLogResponse()
			if resp == nil || resp.RequestId != "req-nil-resp" || resp.ErrorCode != "UNAVAILABLE" {
				t.Fatalf("expected UNAVAILABLE, got %+v", resp)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out")
		}
	})

	t.Run("semaphore saturation returns UNAVAILABLE", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{}, maxConcurrentRuntimeLogs)
		client := &WorkerClient{
			config: WorkerConfig{
				ReadRuntimeLogs: func(ctx context.Context, req *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse {
					started <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
					}
					return &platformv1.WorkerRuntimeLogResponse{RequestId: req.RequestId, Content: []byte("ok")}
				},
			},
			active: map[string]bool{},
		}
		outbound := make(chan *platformv1.WorkerEnvelope, maxConcurrentRuntimeLogs+2)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		for i := 0; i < maxConcurrentRuntimeLogs; i++ {
			client.handleRuntimeLogRequest(ctx, &platformv1.WorkerRuntimeLogRequest{RequestId: "busy"}, outbound)
		}
		for i := 0; i < maxConcurrentRuntimeLogs; i++ {
			<-started
		}
		client.handleRuntimeLogRequest(ctx, &platformv1.WorkerRuntimeLogRequest{RequestId: "overflow"}, outbound)

		select {
		case env := <-outbound:
			resp := env.GetRuntimeLogResponse()
			if resp == nil || resp.RequestId != "overflow" || resp.ErrorCode != "UNAVAILABLE" {
				t.Fatalf("overflow request should return UNAVAILABLE, got %+v", resp)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for overflow UNAVAILABLE")
		}
		close(release)
	})
}

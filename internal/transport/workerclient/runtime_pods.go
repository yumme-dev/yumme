package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// maxConcurrentRuntimePods bounds concurrent pod listing / event /
	// restart relays on one node; each op hits the Kubernetes API directly.
	maxConcurrentRuntimePods = 8
	// runtimePodOpTimeout bounds one pod observation operation so a hung
	// Kubernetes API call cannot pin a semaphore slot forever.
	runtimePodOpTimeout = 15 * time.Second
)

// handleRuntimePodsRequest relays a pod-level listing request to the local
// executor and forwards the structured response on the stream.
func (c *WorkerClient) handleRuntimePodsRequest(ctx context.Context, req *platformv1.WorkerRuntimePodsRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerRuntimePodsRequest)
	sendResp := func(resp *platformv1.WorkerRuntimePodsResponse) {
		if resp == nil {
			resp = &platformv1.WorkerRuntimePodsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodsResponse{RuntimePodsResponse: resp}}:
		}
	}
	if c.config.ListRuntimePods == nil {
		go sendResp(&platformv1.WorkerRuntimePodsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.runtimePodSem == nil {
		c.runtimePodSem = make(chan struct{}, maxConcurrentRuntimePods)
	}
	sem := c.runtimePodSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerRuntimePodsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		opCtx, cancel := context.WithTimeout(ctx, runtimePodOpTimeout)
		defer cancel()
		sendResp(c.config.ListRuntimePods(opCtx, copied))
	}()
}

// handleRuntimePodEventsRequest relays a Kubernetes event listing request for
// one owned pod and forwards the structured response on the stream.
func (c *WorkerClient) handleRuntimePodEventsRequest(ctx context.Context, req *platformv1.WorkerRuntimePodEventsRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerRuntimePodEventsRequest)
	sendResp := func(resp *platformv1.WorkerRuntimePodEventsResponse) {
		if resp == nil {
			resp = &platformv1.WorkerRuntimePodEventsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodEventsResponse{RuntimePodEventsResponse: resp}}:
		}
	}
	if c.config.ListRuntimePodEvents == nil {
		go sendResp(&platformv1.WorkerRuntimePodEventsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.runtimePodSem == nil {
		c.runtimePodSem = make(chan struct{}, maxConcurrentRuntimePods)
	}
	sem := c.runtimePodSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerRuntimePodEventsResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		opCtx, cancel := context.WithTimeout(ctx, runtimePodOpTimeout)
		defer cancel()
		sendResp(c.config.ListRuntimePodEvents(opCtx, copied))
	}()
}

// handleRuntimePodRestartRequest relays a single-pod restart (UID-preconditioned
// deletion) and forwards the structured result on the stream.
func (c *WorkerClient) handleRuntimePodRestartRequest(ctx context.Context, req *platformv1.WorkerRuntimePodRestartRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerRuntimePodRestartRequest)
	sendResp := func(resp *platformv1.WorkerRuntimePodRestartResponse) {
		if resp == nil {
			resp = &platformv1.WorkerRuntimePodRestartResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodRestartResponse{RuntimePodRestartResponse: resp}}:
		}
	}
	if c.config.RestartRuntimePod == nil {
		go sendResp(&platformv1.WorkerRuntimePodRestartResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.runtimePodSem == nil {
		c.runtimePodSem = make(chan struct{}, maxConcurrentRuntimePods)
	}
	sem := c.runtimePodSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerRuntimePodRestartResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		opCtx, cancel := context.WithTimeout(ctx, runtimePodOpTimeout)
		defer cancel()
		sendResp(c.config.RestartRuntimePod(opCtx, copied))
	}()
}

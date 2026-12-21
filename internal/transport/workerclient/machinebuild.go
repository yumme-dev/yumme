package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// maxConcurrentMachineBuildConfigs bounds node build-role patches applied
	// concurrently; they are rare admin actions, so a small semaphore keeps
	// one slow patch from stacking unbounded goroutines.
	maxConcurrentMachineBuildConfigs = 2
	// machineBuildConfigTimeout bounds one node patch round trip (Kubernetes
	// read + merge patch + pool refresh).
	machineBuildConfigTimeout = 15 * time.Second
)

// handleMachineBuildConfigRequest applies one cluster machine build-role
// change relayed over the worker mTLS stream, then answers with the updated
// machine projection. Like system logs, execution runs in a bounded
// goroutine so the receive loop never blocks; a nil callback answers
// UNAVAILABLE and a missing request id is dropped (nothing to correlate).
func (c *WorkerClient) handleMachineBuildConfigRequest(ctx context.Context, req *platformv1.WorkerMachineBuildConfigRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerMachineBuildConfigRequest)
	sendResp := func(resp *platformv1.WorkerMachineBuildConfigResponse) {
		if resp == nil {
			resp = &platformv1.WorkerMachineBuildConfigResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_MachineBuildConfigResponse{MachineBuildConfigResponse: resp}}:
		}
	}
	if c.config.ConfigureMachineBuild == nil {
		go sendResp(&platformv1.WorkerMachineBuildConfigResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.machineBuildSem == nil {
		c.machineBuildSem = make(chan struct{}, maxConcurrentMachineBuildConfigs)
	}
	sem := c.machineBuildSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerMachineBuildConfigResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		patchCtx, cancel := context.WithTimeout(ctx, machineBuildConfigTimeout)
		defer cancel()
		sendResp(c.config.ConfigureMachineBuild(patchCtx, copied))
	}()
}

package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	maxConcurrentRuntimeLogs = 8
	runtimeLogFetchTimeout   = 15 * time.Second
)

func (c *WorkerClient) handleRuntimeLogRequest(ctx context.Context, req *platformv1.WorkerRuntimeLogRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerRuntimeLogRequest)
	sendResp := func(resp *platformv1.WorkerRuntimeLogResponse) {
		if resp == nil {
			resp = &platformv1.WorkerRuntimeLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeLogResponse{RuntimeLogResponse: resp}}:
		}
	}
	if c.config.ReadRuntimeLogs == nil {
		go sendResp(&platformv1.WorkerRuntimeLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.runtimeLogSem == nil {
		c.runtimeLogSem = make(chan struct{}, maxConcurrentRuntimeLogs)
	}
	sem := c.runtimeLogSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerRuntimeLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		fetchCtx, cancel := context.WithTimeout(ctx, runtimeLogFetchTimeout)
		defer cancel()
		sendResp(c.config.ReadRuntimeLogs(fetchCtx, copied))
	}()
}

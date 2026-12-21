package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	maxConcurrentSystemLogs = 4
	systemLogFetchTimeout   = 8 * time.Second
)

func (c *WorkerClient) handleSystemLogRequest(ctx context.Context, req *platformv1.WorkerSystemLogRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerSystemLogRequest)
	sendResp := func(resp *platformv1.WorkerSystemLogResponse) {
		if resp == nil {
			resp = &platformv1.WorkerSystemLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_SystemLogResponse{SystemLogResponse: resp}}:
		}
	}
	if c.config.SystemLogs == nil {
		go sendResp(&platformv1.WorkerSystemLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.systemLogSem == nil {
		c.systemLogSem = make(chan struct{}, maxConcurrentSystemLogs)
	}
	sem := c.systemLogSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerSystemLogResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	go func() {
		defer func() { <-sem }()
		fetchCtx, cancel := context.WithTimeout(ctx, systemLogFetchTimeout)
		defer cancel()
		sendResp(c.config.SystemLogs(fetchCtx, copied))
	}()
}

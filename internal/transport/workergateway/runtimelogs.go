package workergateway

import (
	"context"
	"errors"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

const (
	maxRuntimeLogWaitersPerSession = 16
	runtimeLogWaitTimeout          = 15 * time.Second
)

func (g *Gateway) receiveRuntimeLogResponse(s *session, resp *platformv1.WorkerRuntimeLogResponse) error {
	if resp == nil ||
		resp.RequestId == "" || len(resp.RequestId) > 128 ||
		len(resp.Content) > workerprotocol.RuntimeLogMaxBytes ||
		len(resp.Pods) > workerprotocol.RuntimePodLimit ||
		len(resp.ErrorCode) > 64 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.runtimeLogWaiters[resp.RequestId]
	if ch != nil {
		delete(s.runtimeLogWaiters, resp.RequestId)
	}
	g.mu.Unlock()
	if ch != nil {
		select {
		case ch <- proto.CloneOf(resp):
		default:
		}
	}
	return nil
}

// ReadRuntimeLogs fetches pod logs on demand over the cluster's active worker
// mTLS stream (or relays via Redis when the session lives on another replica).
func (g *Gateway) ReadRuntimeLogs(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	if req == nil || req.Namespace == "" || req.WorkspaceId == "" || req.ApplicationId == "" || req.DeploymentSlot == "" {
		return &platformv1.WorkerRuntimeLogResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("rtlog")
	if err != nil {
		return nil, err
	}

	g.mu.Lock()
	s := g.sessions[clusterID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		if g.relay != nil {
			// The worker stream lives on another replica; relay the RPC and
			// surface the wait timeout as UNAVAILABLE like the local path does.
			response, err := g.relay.readRuntimeLogsRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerRuntimeLogResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.runtimeLogWaiters == nil {
		s.runtimeLogWaiters = make(map[string]chan *platformv1.WorkerRuntimeLogResponse)
	}
	if len(s.runtimeLogWaiters) >= maxRuntimeLogWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerRuntimeLogResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerRuntimeLogResponse, 1)
	s.runtimeLogWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.runtimeLogWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_RuntimeLogRequest{RuntimeLogRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(runtimeLogWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerRuntimeLogResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

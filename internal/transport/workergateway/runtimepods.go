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
	maxRuntimePodWaitersPerSession = 16
	runtimePodWaitTimeout          = 15 * time.Second
)

func (g *Gateway) receiveRuntimePodsResponse(s *session, resp *platformv1.WorkerRuntimePodsResponse) error {
	if resp == nil ||
		resp.RequestId == "" || len(resp.RequestId) > 128 ||
		len(resp.Pods) > workerprotocol.RuntimePodLimit ||
		len(resp.ErrorCode) > 64 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.runtimePodsWaiters[resp.RequestId]
	if ch != nil {
		delete(s.runtimePodsWaiters, resp.RequestId)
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

func (g *Gateway) receiveRuntimePodEventsResponse(s *session, resp *platformv1.WorkerRuntimePodEventsResponse) error {
	if resp == nil ||
		resp.RequestId == "" || len(resp.RequestId) > 128 ||
		len(resp.Events) > workerprotocol.RuntimePodEventLimit ||
		len(resp.ErrorCode) > 64 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.runtimePodEventsWaiters[resp.RequestId]
	if ch != nil {
		delete(s.runtimePodEventsWaiters, resp.RequestId)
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

func (g *Gateway) receiveRuntimePodRestartResponse(s *session, resp *platformv1.WorkerRuntimePodRestartResponse) error {
	if resp == nil ||
		resp.RequestId == "" || len(resp.RequestId) > 128 ||
		len(resp.ErrorCode) > 64 ||
		len(resp.Message) > workerprotocol.RuntimePodStatusMaxMessageBytes {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.runtimePodRestartWaiters[resp.RequestId]
	if ch != nil {
		delete(s.runtimePodRestartWaiters, resp.RequestId)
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

// ListRuntimePods fetches the deployment's pod inventory on demand over the
// cluster's active worker mTLS stream (or relays via Redis when the session
// lives on another replica).
func (g *Gateway) ListRuntimePods(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error) {
	if req == nil || req.Namespace == "" || req.WorkspaceId == "" || req.ApplicationId == "" || req.DeploymentSlot == "" {
		return &platformv1.WorkerRuntimePodsResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("rtpod")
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
			response, err := g.relay.listRuntimePodsRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerRuntimePodsResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.runtimePodsWaiters == nil {
		s.runtimePodsWaiters = make(map[string]chan *platformv1.WorkerRuntimePodsResponse)
	}
	if len(s.runtimePodsWaiters) >= maxRuntimePodWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerRuntimePodsResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerRuntimePodsResponse, 1)
	s.runtimePodsWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.runtimePodsWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_RuntimePodsRequest{RuntimePodsRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(runtimePodWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerRuntimePodsResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

// ListRuntimePodEvents fetches one pod's Kubernetes events on demand over the
// cluster's active worker mTLS stream (or relays via Redis when the session
// lives on another replica).
func (g *Gateway) ListRuntimePodEvents(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error) {
	if req == nil || req.Namespace == "" || req.WorkspaceId == "" || req.ApplicationId == "" || req.DeploymentSlot == "" || req.PodName == "" {
		return &platformv1.WorkerRuntimePodEventsResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("rtpev")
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
			response, err := g.relay.listRuntimePodEventsRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerRuntimePodEventsResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.runtimePodEventsWaiters == nil {
		s.runtimePodEventsWaiters = make(map[string]chan *platformv1.WorkerRuntimePodEventsResponse)
	}
	if len(s.runtimePodEventsWaiters) >= maxRuntimePodWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerRuntimePodEventsResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerRuntimePodEventsResponse, 1)
	s.runtimePodEventsWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.runtimePodEventsWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_RuntimePodEventsRequest{RuntimePodEventsRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(runtimePodWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerRuntimePodEventsResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

// RestartRuntimePod deletes one UID-preconditioned pod so the deployment
// recreates it, over the cluster's active worker mTLS stream (or relays via
// Redis when the session lives on another replica).
func (g *Gateway) RestartRuntimePod(ctx context.Context, clusterID string, req *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error) {
	if req == nil || req.Namespace == "" || req.WorkspaceId == "" || req.ApplicationId == "" || req.DeploymentSlot == "" || req.PodName == "" {
		return &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("rtprst")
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
			response, err := g.relay.restartRuntimePodRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.runtimePodRestartWaiters == nil {
		s.runtimePodRestartWaiters = make(map[string]chan *platformv1.WorkerRuntimePodRestartResponse)
	}
	if len(s.runtimePodRestartWaiters) >= maxRuntimePodWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerRuntimePodRestartResponse, 1)
	s.runtimePodRestartWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.runtimePodRestartWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_RuntimePodRestartRequest{RuntimePodRestartRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(runtimePodWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

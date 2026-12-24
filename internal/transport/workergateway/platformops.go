// Platform operations relayed onto the cluster's live worker mTLS stream:
// BuildKit build cache pruning and platform self-upgrade. Both mirror the
// ConfigureClusterMachineBuild pattern — a bounded per-session waiter map
// matches worker responses by request ID, and a node whose stream lives on
// another replica is answered through the Redis relay with its own mirrored
// wait budget.
package workergateway

import (
	"context"
	"errors"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

const (
	// A prune may sweep several BuildKit stores, so two concurrent prunes
	// per node are allowed before further callers see UNAVAILABLE.
	maxBuildCachePruneWaitersPerSession = 2
	buildCachePruneWaitTimeout          = 90 * time.Second
	// A platform upgrade restarts the worker's own runtime; it is strictly
	// serialized per node and carries the longest wait budget.
	maxPlatformUpgradeWaitersPerSession = 1
	platformUpgradeWaitTimeout          = 120 * time.Second
)

func (g *Gateway) receiveBuildCachePruneResponse(s *session, resp *platformv1.WorkerBuildCachePruneResponse) error {
	if resp == nil || resp.RequestId == "" || len(resp.RequestId) > 128 || len(resp.ErrorCode) > 64 || len(resp.Message) > 1024 || len(resp.Results) > 256 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.buildCachePruneWaiters[resp.RequestId]
	if ch != nil {
		delete(s.buildCachePruneWaiters, resp.RequestId)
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

func (g *Gateway) receivePlatformUpgradeResponse(s *session, resp *platformv1.WorkerPlatformUpgradeResponse) error {
	if resp == nil || resp.RequestId == "" || len(resp.RequestId) > 128 || len(resp.ErrorCode) > 64 || len(resp.Message) > 1024 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.platformUpgradeWaiters[resp.RequestId]
	if ch != nil {
		delete(s.platformUpgradeWaiters, resp.RequestId)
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

// PruneBuildCache asks the node's worker to prune its BuildKit build cache
// for one machine (or all of them with All) and awaits the reclaimed-bytes
// report with a timeout; the worker's per-target results are relayed
// verbatim so the console can render them as-is.
func (g *Gateway) PruneBuildCache(ctx context.Context, clusterID string, req *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
	if req == nil || len(req.MachineName) > 253 {
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("bkprune")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		if g.relay != nil {
			// The worker stream lives on another replica; relay the RPC and
			// surface the in-process wait timeout as UNAVAILABLE like the
			// local path does.
			response, err := g.relay.pruneBuildCacheRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.buildCachePruneWaiters == nil {
		s.buildCachePruneWaiters = make(map[string]chan *platformv1.WorkerBuildCachePruneResponse)
	}
	if len(s.buildCachePruneWaiters) >= maxBuildCachePruneWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerBuildCachePruneResponse, 1)
	s.buildCachePruneWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.buildCachePruneWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_BuildCachePruneRequest{BuildCachePruneRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(buildCachePruneWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

// TriggerPlatformUpgrade asks the node's worker to roll its platform runtime
// to the requested target version and awaits the worker's applied report
// with a timeout. Upgrades are serialized per node: one pending upgrade per
// session, further callers receive UNAVAILABLE until it settles.
func (g *Gateway) TriggerPlatformUpgrade(ctx context.Context, clusterID string, req *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
	if req == nil || strings.TrimSpace(req.TargetVersion) == "" {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("upgrade")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	s := g.sessions[clusterID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		if g.relay != nil {
			// The worker stream lives on another replica; relay the RPC and
			// surface the in-process wait timeout as UNAVAILABLE like the
			// local path does.
			response, err := g.relay.triggerPlatformUpgradeRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.platformUpgradeWaiters == nil {
		s.platformUpgradeWaiters = make(map[string]chan *platformv1.WorkerPlatformUpgradeResponse)
	}
	if len(s.platformUpgradeWaiters) >= maxPlatformUpgradeWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerPlatformUpgradeResponse, 1)
	s.platformUpgradeWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.platformUpgradeWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_PlatformUpgradeRequest{PlatformUpgradeRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(platformUpgradeWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

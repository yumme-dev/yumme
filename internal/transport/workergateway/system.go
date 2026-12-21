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
	maxSystemLogWaitersPerSession = 16
	systemLogWaitTimeout          = 10 * time.Second
)

func (g *Gateway) storeSystemComponents(s *session, uid string, report *platformv1.SystemComponentsReport) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.identity.NodeID] != s {
		return
	}
	s.systemComponents = nil
	if uid == "" || report == nil || len(report.Components) > workerprotocol.SystemComponentLimit {
		return
	}
	if report.ErrorCode != "" {
		if report.ErrorCode != "FORBIDDEN" && report.ErrorCode != "UNAVAILABLE" {
			return
		}
		s.systemComponents = &platformv1.SystemComponentsReport{ErrorCode: report.ErrorCode}
	} else {
		seen := make(map[string]bool, len(report.Components))
		for _, comp := range report.Components {
			if comp == nil ||
				!workerprotocol.AllowedSystemNamespace(comp.Namespace) ||
				!workerprotocol.ValidKubeObjectName(comp.PodName) ||
				len(comp.Uid) > 256 ||
				len(comp.Name) == 0 || len(comp.Name) > 253 ||
				len(comp.Container) > 253 ||
				len(comp.Image) > 512 ||
				len(comp.Phase) > 128 ||
				len(comp.NodeName) > 253 ||
				len(comp.StartedAt) > 64 {
				return
			}
			key := comp.Namespace + "/" + comp.PodName
			if seen[key] {
				return
			}
			seen[key] = true
		}
		s.systemComponents = proto.CloneOf(report)
	}
	s.systemObservedAt = time.Now().UTC()
}

// SystemComponents 只读取当前有效连接的近期平台组件快照，断开或过期后不展示旧数据。
func (g *Gateway) SystemComponents(nodeID string) (*platformv1.SystemComponentsReport, time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[nodeID]
	if s == nil || s.ctx.Err() != nil || s.systemComponents == nil || time.Since(s.systemObservedAt) > 90*time.Second {
		return nil, time.Time{}
	}
	return proto.CloneOf(s.systemComponents), s.systemObservedAt
}

func (g *Gateway) receiveSystemLogResponse(s *session, resp *platformv1.WorkerSystemLogResponse) error {
	if resp == nil || resp.RequestId == "" || len(resp.Content) > workerprotocol.SystemLogMaxBytes {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.systemLogWaiters[resp.RequestId]
	if ch != nil {
		delete(s.systemLogWaiters, resp.RequestId)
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

// ReadSystemComponentLogs 经当前活跃 worker mTLS 双向流按需拉取单个系统组件容器的尾部日志。
func (g *Gateway) ReadSystemComponentLogs(ctx context.Context, nodeID string, req *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
	if req == nil || !workerprotocol.AllowedSystemNamespace(req.Namespace) || !workerprotocol.ValidKubeObjectName(req.PodName) {
		return &platformv1.WorkerSystemLogResponse{ErrorCode: "FORBIDDEN"}, nil
	}
	if req.Container != "" && !workerprotocol.ValidKubeObjectName(req.Container) {
		return &platformv1.WorkerSystemLogResponse{ErrorCode: "FORBIDDEN"}, nil
	}
	requestID, err := security.NewID("syslog")
	if err != nil {
		return nil, err
	}

	g.mu.Lock()
	s := g.sessions[nodeID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.systemLogWaiters == nil {
		s.systemLogWaiters = make(map[string]chan *platformv1.WorkerSystemLogResponse)
	}
	if len(s.systemLogWaiters) >= maxSystemLogWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerSystemLogResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerSystemLogResponse, 1)
	s.systemLogWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.systemLogWaiters, requestID)
		g.mu.Unlock()
	}()

	tailLines := req.TailLines
	if tailLines <= 0 {
		tailLines = workerprotocol.SystemLogDefaultTailLines
	}
	if tailLines > workerprotocol.SystemLogMaxTailLines {
		tailLines = workerprotocol.SystemLogMaxTailLines
	}

	wireReq := &platformv1.WorkerSystemLogRequest{
		RequestId: requestID,
		Namespace: req.Namespace,
		PodName:   req.PodName,
		Container: req.Container,
		TailLines: tailLines,
		Previous:  req.Previous,
	}
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_SystemLogRequest{SystemLogRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(systemLogWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerSystemLogResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

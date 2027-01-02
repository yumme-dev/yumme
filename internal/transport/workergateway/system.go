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
	maxSystemLogWaitersPerSession    = 16
	systemLogWaitTimeout             = 10 * time.Second
	maxSystemComponentReplicas       = 10000
	maxSystemComponentCPUMilli       = int64(1_000_000_000) // 1,000,000 cores
	maxSystemComponentBytes          = int64(1 << 50)       // 1 PiB or 1 PiB/s (< JS Number.MAX_SAFE_INTEGER)
	systemMetricsFreshnessWindow     = 90 * time.Second
	systemMetricsFutureSkewTolerance = 30 * time.Second
)

// isDNS1123Subdomain validates a Kubernetes DNS-1123 subdomain name using pure
// Go so workergateway never depends on k8s.io/apimachinery.
func isDNS1123Subdomain(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	labelLen := 0
	prev := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if labelLen == 0 || prev == '-' {
				return false
			}
			labelLen = 0
			prev = c
			continue
		}
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if labelLen == 0 {
			if !isAlnum {
				return false
			}
		} else if !isAlnum && c != '-' {
			return false
		}
		labelLen++
		if labelLen > 63 {
			return false
		}
		prev = c
	}
	return labelLen > 0 && prev != '-'
}

func pruneStaleSystemComponentMetrics(report *platformv1.SystemComponentsReport, now time.Time) {
	if report == nil {
		return
	}
	for _, comp := range report.Components {
		if comp == nil {
			continue
		}
		hasMetric := comp.CpuUsageMilli != nil ||
			comp.MemoryWorkingSetBytes != nil ||
			comp.NetworkRxBytesPerSec != nil ||
			comp.NetworkTxBytesPerSec != nil ||
			comp.DiskReadBytesPerSec != nil ||
			comp.DiskWriteBytesPerSec != nil
		if !hasMetric && comp.MetricsCollectedAt == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, comp.MetricsCollectedAt)
		if err != nil || now.Sub(ts) > systemMetricsFreshnessWindow || ts.Sub(now) > systemMetricsFutureSkewTolerance {
			comp.CpuUsageMilli = nil
			comp.MemoryWorkingSetBytes = nil
			comp.NetworkRxBytesPerSec = nil
			comp.NetworkTxBytesPerSec = nil
			comp.DiskReadBytesPerSec = nil
			comp.DiskWriteBytesPerSec = nil
			comp.MetricsCollectedAt = ""
		}
	}
}

func validSystemWorkloadKind(kind string) bool {
	switch kind {
	case "", "Deployment", "StatefulSet", "DaemonSet", "Job":
		return true
	default:
		return false
	}
}

func validOptionalReplicas(v *int32) bool {
	return v == nil || (*v >= 0 && *v <= maxSystemComponentReplicas)
}

func validOptionalBoundedInt64(v *int64, max int64) bool {
	return v == nil || (*v >= 0 && *v <= max)
}

func validOptionalRFC3339(ts string) bool {
	if ts == "" {
		return true
	}
	if len(ts) > 64 {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, ts)
	return err == nil
}

func (g *Gateway) storeSystemComponents(s *session, uid string, report *platformv1.SystemComponentsReport) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.identity.ClusterID] != s {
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
				len(comp.StartedAt) > 64 ||
				!validSystemWorkloadKind(comp.WorkloadKind) ||
				(comp.WorkloadName != "" && !isDNS1123Subdomain(comp.WorkloadName)) ||
				!validOptionalReplicas(comp.ReadyReplicas) ||
				!validOptionalReplicas(comp.DesiredReplicas) ||
				!validOptionalBoundedInt64(comp.CpuUsageMilli, maxSystemComponentCPUMilli) ||
				!validOptionalBoundedInt64(comp.MemoryWorkingSetBytes, maxSystemComponentBytes) ||
				!validOptionalBoundedInt64(comp.NetworkRxBytesPerSec, maxSystemComponentBytes) ||
				!validOptionalBoundedInt64(comp.NetworkTxBytesPerSec, maxSystemComponentBytes) ||
				!validOptionalBoundedInt64(comp.DiskReadBytesPerSec, maxSystemComponentBytes) ||
				!validOptionalBoundedInt64(comp.DiskWriteBytesPerSec, maxSystemComponentBytes) ||
				!validOptionalRFC3339(comp.MetricsCollectedAt) {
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
	if g.relay != nil {
		// Share the snapshot with sibling replicas; a private clone is
		// marshaled outside the gateway lock while session state mutates on.
		g.relay.storeSnapshot(syscompSnapshotKey(s.identity.ClusterID), proto.CloneOf(s.systemComponents), s.systemObservedAt)
	}
}

// SystemComponents 只读取当前有效连接的近期平台组件快照，断开或过期后不展示旧数据。
// A live local session is answered from memory with zero Redis calls; when
// the worker stream lives on another replica and Redis is configured, the
// shared 90s TTL snapshot serves the request instead.
func (g *Gateway) SystemComponents(clusterID string) (*platformv1.SystemComponentsReport, time.Time) {
	g.mu.Lock()
	s := g.sessions[clusterID]
	if s != nil && s.ctx.Err() == nil {
		var report *platformv1.SystemComponentsReport
		var observedAt time.Time
		if s.systemComponents != nil && time.Since(s.systemObservedAt) <= systemMetricsFreshnessWindow {
			report, observedAt = proto.CloneOf(s.systemComponents), s.systemObservedAt
			pruneStaleSystemComponentMetrics(report, time.Now().UTC())
		}
		g.mu.Unlock()
		return report, observedAt
	}
	g.mu.Unlock()
	if g.relay == nil {
		return nil, time.Time{}
	}
	return g.relay.fetchSystemComponentsSnapshot(clusterID)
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
func (g *Gateway) ReadSystemComponentLogs(ctx context.Context, clusterID string, req *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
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
	s := g.sessions[clusterID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		if g.relay != nil {
			// The worker stream lives on another replica; relay the RPC and
			// surface the in-process wait timeout as UNAVAILABLE like the
			// local path does.
			response, err := g.relay.readSystemComponentLogsRemote(ctx, clusterID, req)
			if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return &platformv1.WorkerSystemLogResponse{ErrorCode: "UNAVAILABLE"}, nil
			}
			return response, err
		}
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

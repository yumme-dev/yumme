package workergateway

import (
	"context"
	"errors"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

const (
	maxMachineBuildConfigWaitersPerSession = 8
	machineBuildConfigWaitTimeout          = 10 * time.Second
)

func (g *Gateway) storeClusterMachines(s *session, uid string, report *platformv1.ClusterMachinesReport) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.identity.NodeID] != s {
		return
	}
	s.clusterMachines = nil
	if uid == "" || report == nil || len(report.Machines) > workerprotocol.ClusterMachineLimit {
		return
	}
	if report.ErrorCode != "" {
		if report.ErrorCode != "FORBIDDEN" && report.ErrorCode != "UNAVAILABLE" {
			return
		}
		s.clusterMachines = &platformv1.ClusterMachinesReport{ErrorCode: report.ErrorCode}
	} else {
		if !report.Truncated && len(report.Machines) == 0 {
			return
		}
		seen := make(map[string]bool, len(report.Machines))
		for _, node := range report.Machines {
			if node.GetUid() == "" || len(node.Uid) > 256 || seen[node.Uid] || node.Name == "" || len(node.Name) > 253 || len(node.Os) > 32 || len(node.Arch) > 32 || len(node.KubeletVersion) > 100 {
				return
			}
			// Build facts must stay inside the shared buildconcurrency bounds:
			// unknown build roles or negative/oversized slot counters would
			// poison the cached snapshot the console and scheduler read.
			if node.BuildRole != "" && !buildconcurrency.ValidBuildRole(node.BuildRole) {
				return
			}
			if node.AllocatableCpuMillis < 0 || node.AllocatableMemoryMib < 0 {
				return
			}
			if node.RecommendedBuildConcurrency < 0 || node.RecommendedBuildConcurrency > buildconcurrency.MaxAutoDedicatedConcurrency ||
				node.BuildConcurrencyOverride < 0 || node.BuildConcurrencyOverride > buildconcurrency.MaxManualConcurrency ||
				node.EffectiveBuildConcurrency < 0 || node.EffectiveBuildConcurrency > buildconcurrency.MaxManualConcurrency ||
				node.ActiveBuilds < 0 || node.ActiveBuilds > buildconcurrency.MaxManualConcurrency {
				return
			}
			seen[node.Uid] = true
		}
		// 集群级 worker 的 cluster_node_uid 为 kube-system 命名空间 UID（不等于任何单机节点 UID），
		// 节点级 worker 则是单机节点 UID；只要已认证会话上报了非空合法机器清单即予采信，不硬编码 worker_id。
		s.clusterMachines = proto.CloneOf(report)
	}
	s.machinesObservedAt = time.Now().UTC()
}

// ClusterMachines 只读取当前有效连接的近期报告，断开或过期后不显示旧清单。
func (g *Gateway) ClusterMachines(nodeID string) (*platformv1.ClusterMachinesReport, time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[nodeID]
	if s == nil || s.ctx.Err() != nil || s.clusterMachines == nil || time.Since(s.machinesObservedAt) > 90*time.Second {
		return nil, time.Time{}
	}
	return proto.CloneOf(s.clusterMachines), s.machinesObservedAt
}

func (g *Gateway) receiveMachineBuildConfigResponse(s *session, resp *platformv1.WorkerMachineBuildConfigResponse) error {
	if resp == nil || resp.RequestId == "" || len(resp.RequestId) > 128 || len(resp.Message) > 512 || len(resp.ErrorCode) > 64 {
		return workerprotocol.ErrProtocol
	}
	if resp.GetMachine() != nil {
		machine := resp.GetMachine()
		if machine.Name == "" || len(machine.Name) > 253 {
			return workerprotocol.ErrProtocol
		}
	}
	g.mu.Lock()
	ch := s.machineBuildConfigWaiters[resp.RequestId]
	if ch != nil {
		delete(s.machineBuildConfigWaiters, resp.RequestId)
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

// ConfigureClusterMachineBuild relays one global-admin build role/concurrency
// configuration for a single cluster machine onto the node's live worker mTLS
// stream, mirrors ReadSystemComponentLogs, and awaits the worker's applied
// snapshot with a timeout. On success the cached cluster machine report is
// patched in place so the console reads the fresh effective concurrency
// without waiting for the next heartbeat.
func (g *Gateway) ConfigureClusterMachineBuild(ctx context.Context, nodeID string, req *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error) {
	if req == nil || strings.TrimSpace(req.MachineName) == "" || len(req.MachineName) > 253 {
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "INVALID_ARGUMENT"}, nil
	}
	requestID, err := security.NewID("mbcfg")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	s := g.sessions[nodeID]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		return nil, errors.New("worker 尚未在线连接")
	}
	if s.machineBuildConfigWaiters == nil {
		s.machineBuildConfigWaiters = make(map[string]chan *platformv1.WorkerMachineBuildConfigResponse)
	}
	if len(s.machineBuildConfigWaiters) >= maxMachineBuildConfigWaitersPerSession {
		g.mu.Unlock()
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
	ch := make(chan *platformv1.WorkerMachineBuildConfigResponse, 1)
	s.machineBuildConfigWaiters[requestID] = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(s.machineBuildConfigWaiters, requestID)
		g.mu.Unlock()
	}()

	wireReq := proto.CloneOf(req)
	wireReq.RequestId = requestID
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_MachineBuildConfigRequest{MachineBuildConfigRequest: wireReq}}); err != nil {
		return nil, err
	}

	timer := time.NewTimer(machineBuildConfigWaitTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if resp.GetErrorCode() == "" && resp.GetMachine() != nil {
			g.applyMachineBuildConfig(s, resp.GetMachine())
		}
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker 连接已断开")
	case <-timer.C:
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "UNAVAILABLE"}, nil
	}
}

// applyMachineBuildConfig replaces the cached cluster machine entry with the
// post-config snapshot reported by the worker; the entry is dropped when the
// machine is no longer part of the cached report.
func (g *Gateway) applyMachineBuildConfig(s *session, machine *platformv1.ClusterMachine) {
	if machine == nil || machine.Name == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.identity.NodeID] != s || s.clusterMachines == nil {
		return
	}
	for index, cached := range s.clusterMachines.Machines {
		if cached != nil && cached.Name == machine.Name {
			s.clusterMachines.Machines[index] = proto.CloneOf(machine)
			return
		}
	}
}

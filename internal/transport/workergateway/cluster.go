package workergateway

import (
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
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

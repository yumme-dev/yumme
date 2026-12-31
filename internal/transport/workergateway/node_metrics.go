package workergateway

import (
	"context"
	"fmt"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// IngestNodeMetricBatch validates one WorkerNodeMetricBatch reported by an
// authenticated cluster worker and persists it into the node metric store.
// Wave 1C wires it onto the worker stream so cluster node trend data reaches
// VictoriaMetrics (or the memory fallback) exactly like the heartbeat's
// cluster machine snapshot does.
//
// Validation contract: the batch must be present, carry the authenticated
// cluster scope, stay within the ClusterMachineLimit, and every sample must
// name a real machine (non-empty MachineUid/MachineName within the shared
// length bounds), carry a non-nil usage inside the
// validateClusterMachineUsage physical envelope, and carry a REQUIRED
// RFC3339 SampledAt — unlike heartbeat-attached usage, an ingested sample
// without a collection time is meaningless and rejected. Any violation
// fails with workerprotocol.ErrProtocol so the caller can treat the whole
// batch as malformed instead of persisting a partial snapshot.
//
// A nil sink (node metric storage disabled) and an empty sample list are
// accepted no-ops.
func IngestNodeMetricBatch(ctx context.Context, clusterID, expectedClusterUID string, batch *platformv1.WorkerNodeMetricBatch, sink victoria.NodeMetricStore) error {
	if batch == nil || clusterID == "" {
		return workerprotocol.ErrProtocol
	}
	// The authenticated session pins the cluster identity: a worker may only
	// ingest samples bound to its own cluster node UID, so a forged
	// cluster_node_uid can never attribute metrics to another cluster.
	if expectedClusterUID != "" && batch.GetClusterNodeUid() != expectedClusterUID {
		return workerprotocol.ErrProtocol
	}
	if len(batch.GetSamples()) > workerprotocol.ClusterMachineLimit {
		return workerprotocol.ErrProtocol
	}
	if len(batch.GetSamples()) == 0 {
		return nil
	}
	samples := make([]victoria.NodeMetricSample, 0, len(batch.GetSamples()))
	for _, sample := range batch.GetSamples() {
		usage := sample.GetUsage()
		if sample.GetMachineUid() == "" || len(sample.GetMachineUid()) > 256 ||
			sample.GetMachineName() == "" || len(sample.GetMachineName()) > 253 ||
			usage == nil || !validateClusterMachineUsage(usage) {
			return workerprotocol.ErrProtocol
		}
		sampledAt, err := time.Parse(time.RFC3339, usage.GetSampledAt())
		if err != nil {
			return workerprotocol.ErrProtocol
		}
		samples = append(samples, victoria.NodeMetricSample{
			ClusterID:            clusterID,
			MachineUID:           sample.GetMachineUid(),
			MachineName:          sample.GetMachineName(),
			CPUUtilization:       usage.GetCpuUtilization(),
			MemoryUsedBytes:      usage.GetMemoryUsedBytes(),
			MemoryCapacityBytes:  usage.GetMemoryCapacityBytes(),
			DiskUsedBytes:        usage.GetDiskUsedBytes(),
			DiskCapacityBytes:    usage.GetDiskCapacityBytes(),
			NetworkRxBytesPerSec: usage.GetNetworkRxBytesPerSec(),
			NetworkTxBytesPerSec: usage.GetNetworkTxBytesPerSec(),
			SampledAt:            sampledAt.UTC(),
		})
	}
	if sink == nil {
		return nil
	}
	if err := sink.WriteNodeMetric(ctx, samples...); err != nil {
		return &nodeMetricStorageError{err}
	}
	return nil
}

type nodeMetricStorageError struct{ err error }

func (e *nodeMetricStorageError) Error() string { return fmt.Sprintf("node metric storage: %v", e.err) }
func (e *nodeMetricStorageError) Unwrap() error { return e.err }

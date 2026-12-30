package workerexec

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// nodeNamePattern matches valid Kubernetes node names (RFC-1123 subdomains),
// the only accepted MachineName shape for build-role configuration.
var nodeNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// ReadClusterMachines reports the cluster's machines with their build facts.
// Deprecated caller form kept for compatibility: it reads without the live
// BuildKit pool, so ActiveBuilds is always 0.
func ReadClusterMachines(ctx context.Context, client kubernetes.Interface) *platformv1.ClusterMachinesReport {
	return ReadClusterMachinesWithPool(ctx, client, nil)
}

// ReadClusterMachinesWithPool reports cluster machines enriched with build
// capacity facts: allocatable resources, build role, recommended/manual/effective
// concurrency, live active builds from the worker's BuildKit pool, and whether
// a Ready yumme-buildkit DaemonSet pod runs on each node.
func ReadClusterMachinesWithPool(ctx context.Context, client kubernetes.Interface, pool *BuildPool) *platformv1.ClusterMachinesReport {
	return ReadClusterMachinesWithUsage(ctx, client, pool, nil)
}

// ReadClusterMachinesWithUsage additionally attaches the hub's latest cached
// node metrics snapshot as ClusterMachineUsage on every machine whose node UID
// was observed. The cache is read without triggering a kubelet scrape, so a
// cold or failed collector simply omits usage instead of failing the report.
func ReadClusterMachinesWithUsage(ctx context.Context, client kubernetes.Interface, pool *BuildPool, hub *metricsHub) *platformv1.ClusterMachinesReport {
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: workerprotocol.ClusterMachineLimit})
	if apierrors.IsForbidden(err) {
		return &platformv1.ClusterMachinesReport{ErrorCode: "FORBIDDEN"}
	}
	if err != nil {
		return &platformv1.ClusterMachinesReport{ErrorCode: "UNAVAILABLE"}
	}
	report := &platformv1.ClusterMachinesReport{Truncated: nodes.Continue != "" || len(nodes.Items) > workerprotocol.ClusterMachineLimit}
	var activeByNode map[string]int
	var buildkitNodes map[string]bool
	if pool != nil {
		activeByNode = pool.ActiveByNode()
	}
	buildkitNodes = readyBuildkitNodeNames(ctx, client)
	var usageByUID map[types.UID]kube.NodeMetricSample
	if hub != nil {
		usageByUID, _ = hub.CachedNodeSnapshot()
	}
	machines := nodes.Items[:min(len(nodes.Items), workerprotocol.ClusterMachineLimit)]
	report.Machines = make([]*platformv1.ClusterMachine, 0, len(machines))
	for _, node := range machines {
		machine := clusterMachineFromNode(node, activeByNode, buildkitNodes)
		if sample, ok := usageByUID[node.UID]; ok {
			machine.Usage = clusterMachineUsageFromSample(sample)
		}
		report.Machines = append(report.Machines, machine)
	}
	slices.SortFunc(report.Machines, func(a, b *platformv1.ClusterMachine) int { return strings.Compare(a.Name, b.Name) })
	return report
}

// clusterMachineUsageFromSample projects one kubelet node metric sample into
// the ClusterMachineUsage wire shape. SampledAt is required on the wire for
// ingested batches, so a zero collection time leaves it empty here and the
// gateway's strict validation stays the single gate.
func clusterMachineUsageFromSample(sample kube.NodeMetricSample) *platformv1.ClusterMachineUsage {
	usage := &platformv1.ClusterMachineUsage{
		CpuUtilization:       sample.CPUUtilization,
		MemoryUsedBytes:      sample.MemoryUsedBytes,
		MemoryCapacityBytes:  sample.MemoryCapacityBytes,
		DiskUsedBytes:        sample.DiskUsedBytes,
		DiskCapacityBytes:    sample.DiskCapacityBytes,
		NetworkRxBytesPerSec: sample.NetworkRxBytesPerSec,
		NetworkTxBytesPerSec: sample.NetworkTxBytesPerSec,
	}
	if !sample.CollectedAt.IsZero() {
		usage.SampledAt = sample.CollectedAt.UTC().Format(time.RFC3339)
	}
	return usage
}

// BuildNodeMetricBatch converts a cluster-wide node metric snapshot into the
// deterministic WorkerNodeMetricBatch wire payload keyed by the cluster node
// UID. Samples with a zero collection time are skipped (they carry no valid
// timestamp); the output sorts by MachineName with MachineUid as tie-break so
// identical snapshots always marshal identically. Returns nil when no sample
// survives, so callers omit the batch from the envelope entirely.
func BuildNodeMetricBatch(clusterNodeUID string, samples map[types.UID]kube.NodeMetricSample) *platformv1.WorkerNodeMetricBatch {
	out := make([]*platformv1.WorkerNodeMetricSample, 0, len(samples))
	for _, sample := range samples {
		if sample.CollectedAt.IsZero() {
			continue
		}
		out = append(out, &platformv1.WorkerNodeMetricSample{
			MachineUid:  string(sample.NodeUID),
			MachineName: sample.NodeName,
			Usage:       clusterMachineUsageFromSample(sample),
		})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GetMachineName() != out[j].GetMachineName() {
			return out[i].GetMachineName() < out[j].GetMachineName()
		}
		return out[i].GetMachineUid() < out[j].GetMachineUid()
	})
	return &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterNodeUID, Samples: out}
}

// readyBuildkitNodeNames lists the Kubernetes nodes hosting a Ready
// yumme-buildkit DaemonSet pod; discovery failure degrades to an empty set
// rather than failing the whole report.
func readyBuildkitNodeNames(ctx context.Context, client kubernetes.Interface) map[string]bool {
	names := map[string]bool{}
	pods, err := client.CoreV1().Pods(BuildkitNamespace).List(ctx, metav1.ListOptions{LabelSelector: BuildkitPodLabelSelector})
	if err != nil {
		return names
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != "" && pod.Status.PodIP != "" && podReady(pod) {
			names[pod.Spec.NodeName] = true
		}
	}
	return names
}

// clusterMachineFromNode projects one node into the ClusterMachine wire shape
// including its build-capacity facts.
func clusterMachineFromNode(node corev1.Node, activeByNode map[string]int, buildkitNodes map[string]bool) *platformv1.ClusterMachine {
	ready := slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
	info := node.Status.NodeInfo
	role, recommended, override, effective := ParseNodeBuildConfig(node)
	return &platformv1.ClusterMachine{
		Uid: string(node.UID), Name: node.Name, Os: info.OperatingSystem, Arch: info.Architecture,
		KubeletVersion: info.KubeletVersion, Ready: ready, Schedulable: !node.Spec.Unschedulable,
		CpuMillis: node.Status.Capacity.Cpu().MilliValue(), MemoryMib: node.Status.Capacity.Memory().Value() / (1024 * 1024),
		AllocatableCpuMillis:        node.Status.Allocatable.Cpu().MilliValue(),
		AllocatableMemoryMib:        node.Status.Allocatable.Memory().Value() / (1024 * 1024),
		BuildRole:                   role,
		RecommendedBuildConcurrency: int32(recommended),
		BuildConcurrencyOverride:    int32(override),
		EffectiveBuildConcurrency:   int32(effective),
		ActiveBuilds:                int32(activeByNode[node.Name]),
		BuildkitReady:               buildkitNodes[node.Name],
	}
}

// ParseNodeBuildConfig derives a node's build facts from its allocatable
// resources plus the well-known build labels, taints, and annotations:
//   - role: NONE unless labeled yumme.dev/build-node=true; labeled nodes are
//     DEDICATED only when they carry the yumme.dev/build-only=true:NoSchedule
//     taint, SHARED otherwise. The taint stays the source of truth for
//     DEDICATED (backward compatible and exact): join.sh --build-role
//     dedicated and ConfigureClusterMachineBuild always set label and taint
//     together, while the yumme.dev/build-only label additionally satisfies
//     the yumme-buildkit-dedicated DaemonSet node selector and console
//     display, so the label alone never flips a node to DEDICATED;
//   - override: the yumme.dev/build-concurrency annotation when it parses as
//     a manual slot count within [1, MaxManualConcurrency], else 0 (AUTO);
//   - recommended/effective: buildconcurrency.AutoConcurrency and
//     EffectiveConcurrency for the role.
func ParseNodeBuildConfig(node corev1.Node) (role string, recommended int, override int, effective int) {
	cpuMillis := node.Status.Allocatable.Cpu().MilliValue()
	memoryMiB := node.Status.Allocatable.Memory().Value() / (1024 * 1024)
	dedicated := false
	if node.Labels[buildconcurrency.LabelBuildNode] == buildconcurrency.LabelBuildNodeValue {
		role = buildconcurrency.RoleShared
		for _, taint := range node.Spec.Taints {
			if isBuildOnlyTaint(taint) {
				role, dedicated = buildconcurrency.RoleDedicated, true
				break
			}
		}
	} else {
		role = buildconcurrency.RoleNone
	}
	if raw := strings.TrimSpace(node.Annotations[buildconcurrency.AnnotationBuildConcurrency]); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil && value >= 1 && value <= buildconcurrency.MaxManualConcurrency {
			override = value
		}
	}
	recommended = buildconcurrency.AutoConcurrency(cpuMillis, memoryMiB, dedicated)
	effective = buildconcurrency.EffectiveConcurrency(role, recommended, override)
	return role, recommended, override, effective
}

// isBuildOnlyTaint reports whether taint is exactly the well-known
// yumme.dev/build-only=true:NoSchedule taint.
func isBuildOnlyTaint(taint corev1.Taint) bool {
	return taint.Key == buildconcurrency.TaintBuildOnlyKey && taint.Value == buildconcurrency.TaintBuildOnlyValue && taint.Effect == corev1.TaintEffectNoSchedule
}

// ConfigureClusterMachineBuild applies a global admin's build-role and
// concurrency decision to one cluster machine by patching ONLY the well-known
// build labels (yumme.dev/build-node, and yumme.dev/build-only so the console
// DEDICATED projection stays aligned with the yumme-buildkit-dedicated
// DaemonSet node selector), the concurrency annotation, and the build-only
// taint on the Kubernetes node, then returns the refreshed ClusterMachine
// projection. All validation failures and Kubernetes errors surface as
// structured error codes; the node is never patched partially (a single JSON
// merge patch covers labels, annotation, and taints).
func ConfigureClusterMachineBuild(ctx context.Context, client kubernetes.Interface, pool *BuildPool, req *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse {
	invalid := func(format string, args ...any) *platformv1.WorkerMachineBuildConfigResponse {
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "INVALID_ARGUMENT", Message: fmt.Sprintf(format, args...)}
	}
	if req == nil {
		return invalid("build config request is required")
	}
	name := strings.TrimSpace(req.MachineName)
	if name == "" || len(name) > 253 || !nodeNamePattern.MatchString(name) {
		return invalid("machine name %q is not a valid Kubernetes node name", req.MachineName)
	}
	if !buildconcurrency.ValidBuildRole(req.BuildRole) {
		return invalid("build role %q must be NONE, SHARED, or DEDICATED", req.BuildRole)
	}
	if !buildconcurrency.ValidConcurrencyMode(req.ConcurrencyMode) {
		return invalid("concurrency mode %q must be AUTO or MANUAL", req.ConcurrencyMode)
	}
	manual := int(req.ManualConcurrency)
	if req.ConcurrencyMode == buildconcurrency.ModeManual && req.BuildRole == buildconcurrency.RoleNone {
		return invalid("concurrency mode MANUAL does not apply to build role NONE")
	}
	if req.ConcurrencyMode == buildconcurrency.ModeManual && req.BuildRole != buildconcurrency.RoleNone {
		if manual < 1 || manual > buildconcurrency.MaxManualConcurrency {
			return invalid("manual concurrency %d must be within [1, %d]", req.ManualConcurrency, buildconcurrency.MaxManualConcurrency)
		}
	}
	node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return k8sMachineConfigError("get node", name, err)
	}
	// Same-name node replacement guard: when the caller pins the node UID it
	// saw, the live node must still carry that exact UID or the change would
	// silently reconfigure an unrelated replacement node.
	if expected := strings.TrimSpace(req.ExpectedNodeUid); expected != "" && string(node.UID) != expected {
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "FAILED_PRECONDITION", Message: fmt.Sprintf("node %s UID mismatch: expected %s, got %s", name, expected, node.UID)}
	}
	// Strictly scoped patch: only the well-known build label, annotation, and
	// the build-only taint entry change; every other label, annotation, and
	// taint is preserved verbatim.
	patch := nodeBuildConfigPatch(node, req.BuildRole, req.ConcurrencyMode, manual)
	encoded, err := json.Marshal(patch)
	if err != nil {
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "UNAVAILABLE", Message: "serialize node patch: " + err.Error()}
	}
	updated, err := client.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, encoded, metav1.PatchOptions{})
	if err != nil {
		return k8sMachineConfigError("patch node", name, err)
	}
	if pool != nil {
		pool.Refresh(ctx)
	}
	var activeByNode map[string]int
	if pool != nil {
		activeByNode = pool.ActiveByNode()
	}
	return &platformv1.WorkerMachineBuildConfigResponse{Machine: clusterMachineFromNode(*updated, activeByNode, readyBuildkitNodeNames(ctx, client))}
}

// k8sMachineConfigError maps Kubernetes API failures to the wire error codes.
func k8sMachineConfigError(action, name string, err error) *platformv1.WorkerMachineBuildConfigResponse {
	switch {
	case apierrors.IsNotFound(err):
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "NOT_FOUND", Message: fmt.Sprintf("machine %s not found", name)}
	case apierrors.IsConflict(err):
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "CONFLICT", Message: fmt.Sprintf("%s %s: concurrent modification, refresh and retry", action, name)}
	case apierrors.IsForbidden(err):
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "FORBIDDEN", Message: fmt.Sprintf("%s %s: not allowed for the worker identity", action, name)}
	default:
		return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: "UNAVAILABLE", Message: fmt.Sprintf("%s %s: %v", action, name, err)}
	}
}

// nodeBuildConfigPatch builds the RFC-7386 merge patch for one build-role
// decision: build-node label set for SHARED/DEDICATED and removed (null) for
// NONE; the build-only label set only for DEDICATED and removed for
// SHARED/NONE; annotation set only for non-NONE MANUAL and removed otherwise;
// taints replaced by the preserved list plus/minus the build-only entry.
func nodeBuildConfigPatch(node *corev1.Node, role, mode string, manual int) nodeBuildPatch {
	labels := map[string]*string{
		buildconcurrency.LabelBuildNode:    nil,
		buildconcurrency.TaintBuildOnlyKey: nil,
	}
	if role != buildconcurrency.RoleNone {
		value := buildconcurrency.LabelBuildNodeValue
		labels[buildconcurrency.LabelBuildNode] = &value
	}
	if role == buildconcurrency.RoleDedicated {
		value := buildconcurrency.TaintBuildOnlyValue
		labels[buildconcurrency.TaintBuildOnlyKey] = &value
	}
	annotations := map[string]*string{
		buildconcurrency.AnnotationBuildConcurrency: nil,
	}
	if mode == buildconcurrency.ModeManual && role != buildconcurrency.RoleNone {
		value := strconv.Itoa(manual)
		annotations[buildconcurrency.AnnotationBuildConcurrency] = &value
	}
	taints := make([]corev1.Taint, 0, len(node.Spec.Taints)+1)
	for _, taint := range node.Spec.Taints {
		if isBuildOnlyTaint(taint) {
			continue
		}
		taints = append(taints, taint)
	}
	if role == buildconcurrency.RoleDedicated {
		taints = append(taints, corev1.Taint{Key: buildconcurrency.TaintBuildOnlyKey, Value: buildconcurrency.TaintBuildOnlyValue, Effect: corev1.TaintEffectNoSchedule})
	}
	return nodeBuildPatch{
		Metadata: nodeBuildPatchMetadata{ResourceVersion: node.ResourceVersion, Labels: labels, Annotations: annotations},
		Spec:     nodeBuildPatchSpec{Taints: taints},
	}
}

// nodeBuildPatch is the JSON merge patch body. Taints always marshal (as []
// when empty) because omitting the key would leave a stale build-only taint
// in place; null map values delete the label/annotation keys. resourceVersion
// makes the patch an optimistic-concurrency write: the API server rejects it
// with a 409 Conflict when the node changed since it was read, so a lost
// update can never silently mix two admins' build decisions.
type nodeBuildPatch struct {
	Metadata nodeBuildPatchMetadata `json:"metadata"`
	Spec     nodeBuildPatchSpec     `json:"spec"`
}

type nodeBuildPatchMetadata struct {
	ResourceVersion string             `json:"resourceVersion,omitempty"`
	Labels          map[string]*string `json:"labels"`
	Annotations     map[string]*string `json:"annotations"`
}

type nodeBuildPatchSpec struct {
	Taints []corev1.Taint `json:"taints"`
}

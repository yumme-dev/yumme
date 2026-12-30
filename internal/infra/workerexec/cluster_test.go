package workerexec

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// clusterFixtureNode builds a fake node for cluster machine tests with
// capacity/allocatable resources and optional build labels/taints/annotations.
func clusterFixtureNode(name string, role string, manualAnnotation string, extraTaints ...corev1.Taint) *corev1.Node {
	labels := map[string]string{}
	taints := append([]corev1.Taint{}, extraTaints...)
	if role != buildconcurrency.RoleNone {
		labels[buildconcurrency.LabelBuildNode] = buildconcurrency.LabelBuildNodeValue
	}
	if role == buildconcurrency.RoleDedicated {
		taints = append(taints, corev1.Taint{Key: buildconcurrency.TaintBuildOnlyKey, Value: buildconcurrency.TaintBuildOnlyValue, Effect: corev1.TaintEffectNoSchedule})
	}
	annotations := map[string]string{}
	if manualAnnotation != "" {
		annotations[buildconcurrency.AnnotationBuildConcurrency] = manualAnnotation
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID("uid-" + name), Labels: labels, Annotations: annotations,
		},
		Spec: corev1.NodeSpec{Taints: taints},
		Status: corev1.NodeStatus{
			NodeInfo:    corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64", KubeletVersion: "v1.31.0"},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(4000, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(8*1024*1024*1024, resource.BinarySI)},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(3800, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(7*1024*1024*1024, resource.BinarySI)},
		},
	}
	return node
}

// ParseNodeBuildConfig derives NONE/SHARED/DEDICATED roles from labels and
// taints, honors a valid manual annotation, ignores out-of-range values, and
// computes recommended/effective concurrency from allocatable resources.
func TestParseNodeBuildConfig(t *testing.T) {
	plain := clusterFixtureNode("plain", buildconcurrency.RoleNone, "")
	role, recommended, override, effective := ParseNodeBuildConfig(*plain)
	if role != buildconcurrency.RoleNone || override != 0 || effective != 0 || recommended < 1 {
		t.Fatalf("无标签节点应为 NONE/容量0: %s %d %d %d", role, recommended, override, effective)
	}

	shared := clusterFixtureNode("shared", buildconcurrency.RoleShared, "")
	role, recommended, override, effective = ParseNodeBuildConfig(*shared)
	if role != buildconcurrency.RoleShared || override != 0 || effective != recommended || effective < 1 {
		t.Fatalf("SHARED 节点应取推荐容量: %s %d %d %d", role, recommended, override, effective)
	}
	// 3800m/7168MiB shared: cpuSlots=1, memSlots=(7168-2048)/2048=2 → 1.
	if recommended != 1 {
		t.Fatalf("推荐容量应为 1，实际 %d", recommended)
	}

	dedicated := clusterFixtureNode("dedicated", buildconcurrency.RoleDedicated, "3")
	role, recommended, override, effective = ParseNodeBuildConfig(*dedicated)
	if role != buildconcurrency.RoleDedicated || override != 3 || effective != 3 {
		t.Fatalf("DEDICATED 节点应取手动覆盖: %s %d %d %d", role, recommended, override, effective)
	}

	// Labeled but without the build-only taint stays SHARED even with the
	// dedicated label present: the taint is the source of truth for DEDICATED.
	// join.sh --build-role dedicated and ConfigureClusterMachineBuild always
	// set label and taint together; the label alone (e.g. from the
	// yumme-buildkit-dedicated DaemonSet selector view) never flips the role.
	labelOnly := clusterFixtureNode("label-only", buildconcurrency.RoleShared, "")
	labelOnly.Labels[buildconcurrency.TaintBuildOnlyKey] = buildconcurrency.TaintBuildOnlyValue
	labelOnly.Spec.Taints = nil
	if role, _, _, _ := ParseNodeBuildConfig(*labelOnly); role != buildconcurrency.RoleShared {
		t.Fatalf("仅有 build-only 标签而无 taint 不应视为 DEDICATED: %s", role)
	}

	// Out-of-range annotation values are ignored (fall back to AUTO).
	bad := clusterFixtureNode("bad", buildconcurrency.RoleDedicated, "99")
	if _, _, override, _ := ParseNodeBuildConfig(*bad); override != 0 {
		t.Fatalf("越界注解应被忽略: %d", override)
	}
}

// ReadClusterMachinesWithPool enriches each machine with build facts and the
// live pool activity; the legacy wrapper keeps the same shape without a pool.
func TestReadClusterMachinesWithPool(t *testing.T) {
	client := fake.NewClientset(
		clusterFixtureNode("plain", buildconcurrency.RoleNone, ""),
		clusterFixtureNode("dedicated", buildconcurrency.RoleDedicated, "2"),
		buildPoolPod("buildkit-plain", "plain", "10.0.0.1"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, DefaultNodeName: "plain"})
	ctx := context.Background()
	pool.Refresh(ctx)

	report := ReadClusterMachinesWithPool(ctx, client, pool)
	if report.ErrorCode != "" {
		t.Fatalf("不应有错误码: %v", report.ErrorCode)
	}
	machines := map[string]*platformv1.ClusterMachine{}
	for _, machine := range report.Machines {
		machines[machine.Name] = machine
	}
	if len(machines) != 2 {
		t.Fatalf("应上报全部节点: %v", report.Machines)
	}
	plain := machines["plain"]
	if plain == nil || plain.BuildRole != buildconcurrency.RoleNone || plain.BuildkitReady != true || plain.EffectiveBuildConcurrency != 0 {
		t.Fatalf("NONE 节点投影不符: %+v", plain)
	}
	if plain.AllocatableCpuMillis != 3800 || plain.AllocatableMemoryMib != 7*1024 {
		t.Fatalf("可分配资源不符: %+v", plain)
	}
	dedicated := machines["dedicated"]
	if dedicated == nil || dedicated.BuildRole != buildconcurrency.RoleDedicated || dedicated.BuildConcurrencyOverride != 2 || dedicated.BuildkitReady {
		t.Fatalf("DEDICATED 节点投影不符: %+v", dedicated)
	}
	if dedicated.EffectiveBuildConcurrency != 2 || dedicated.RecommendedBuildConcurrency < 1 {
		t.Fatalf("专用节点容量不符: %+v", dedicated)
	}
	// ActiveBuilds reflects the pool: plain (fallback, active 0) → 0.
	if plain.ActiveBuilds != 0 || dedicated.ActiveBuilds != 0 {
		t.Fatalf("初始活跃构建应为 0: %+v %+v", plain, dedicated)
	}

	// Legacy wrapper keeps working: machine shape is identical, buildkit facts
	// still come from pod discovery, only pool-derived activity stays zero.
	legacy := ReadClusterMachines(ctx, client)
	if legacy.ErrorCode != "" || len(legacy.Machines) != 2 {
		t.Fatalf("兼容入口应保持可用: %+v", legacy)
	}
	for _, machine := range legacy.Machines {
		if machine.ActiveBuilds != 0 {
			t.Fatalf("无 pool 时活跃构建应为零值: %+v", machine)
		}
		if machine.Name == "plain" && machine.BuildRole != buildconcurrency.RoleNone {
			t.Fatalf("兼容入口仍应携带 build 角色事实: %+v", machine)
		}
	}
}

// ConfigureClusterMachineBuild applies strictly scoped patches: label on/off,
// annotation on/off, taint added/removed, all other taints preserved.
func TestConfigureClusterMachineBuild(t *testing.T) {
	plainTaint := corev1.Taint{Key: "node.kubernetes.io/memory-pressure", Value: "", Effect: corev1.TaintEffectNoSchedule}

	t.Run("NONE becomes SHARED", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "" || resp.Machine == nil {
			t.Fatalf("应成功: %v %+v", resp.ErrorCode, resp.Machine)
		}
		node, err := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if node.Labels[buildconcurrency.LabelBuildNode] != "true" {
			t.Fatalf("应打上 build-node 标签: %v", node.Labels)
		}
		if _, has := node.Annotations[buildconcurrency.AnnotationBuildConcurrency]; has {
			t.Fatalf("AUTO 模式不应有并发注解: %v", node.Annotations)
		}
		if len(node.Spec.Taints) != 0 {
			t.Fatalf("SHARED 不应带 build-only taint: %v", node.Spec.Taints)
		}
		if resp.Machine.BuildRole != buildconcurrency.RoleShared || resp.Machine.EffectiveBuildConcurrency < 1 {
			t.Fatalf("返回投影应反映新角色: %+v", resp.Machine)
		}
	})

	t.Run("SHARED becomes DEDICATED preserving other taints", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleShared, "", plainTaint))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleDedicated, ConcurrencyMode: buildconcurrency.ModeManual, ManualConcurrency: 4})
		if resp.ErrorCode != "" {
			t.Fatalf("应成功: %v %s", resp.ErrorCode, resp.Message)
		}
		node, _ := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		foundBuildOnly := false
		foundPlain := false
		for _, taint := range node.Spec.Taints {
			if taint.Key == buildconcurrency.TaintBuildOnlyKey && taint.Effect == corev1.TaintEffectNoSchedule {
				foundBuildOnly = true
			}
			if taint.Key == plainTaint.Key {
				foundPlain = true
			}
		}
		if !foundBuildOnly || !foundPlain {
			t.Fatalf("应加入 build-only taint 且保留既有 taint: %v", node.Spec.Taints)
		}
		if node.Labels[buildconcurrency.LabelBuildNode] != buildconcurrency.LabelBuildNodeValue || node.Labels[buildconcurrency.TaintBuildOnlyKey] != buildconcurrency.TaintBuildOnlyValue {
			t.Fatalf("DEDICATED 应同时携带 build-node 与 build-only 标签: %v", node.Labels)
		}
		if got := node.Annotations[buildconcurrency.AnnotationBuildConcurrency]; got != "4" {
			t.Fatalf("手动并发注解应为 4: %v", node.Annotations)
		}
	})

	t.Run("DEDICATED becomes NONE removing label taint and annotation", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleDedicated, "3", plainTaint))
		// Model a node provisioned by join.sh --build-role dedicated, which sets
		// the build-only label and taint together.
		node, err := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		node.Labels[buildconcurrency.TaintBuildOnlyKey] = buildconcurrency.TaintBuildOnlyValue
		if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleNone, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "" {
			t.Fatalf("应成功: %v %s", resp.ErrorCode, resp.Message)
		}
		node, _ = client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if _, has := node.Labels[buildconcurrency.LabelBuildNode]; has {
			t.Fatalf("NONE 应移除 build-node 标签: %v", node.Labels)
		}
		if _, has := node.Labels[buildconcurrency.TaintBuildOnlyKey]; has {
			t.Fatalf("NONE 应移除 build-only 标签: %v", node.Labels)
		}
		if _, has := node.Annotations[buildconcurrency.AnnotationBuildConcurrency]; has {
			t.Fatalf("NONE 应移除并发注解: %v", node.Annotations)
		}
		for _, taint := range node.Spec.Taints {
			if taint.Key == buildconcurrency.TaintBuildOnlyKey {
				t.Fatalf("NONE 应移除 build-only taint: %v", node.Spec.Taints)
			}
		}
		if len(node.Spec.Taints) != 1 || node.Spec.Taints[0].Key != plainTaint.Key {
			t.Fatalf("应只保留既有 taint: %v", node.Spec.Taints)
		}
		if resp.Machine.BuildRole != buildconcurrency.RoleNone || resp.Machine.EffectiveBuildConcurrency != 0 {
			t.Fatalf("返回投影应为 NONE/0: %+v", resp.Machine)
		}
	})

	t.Run("AUTO mode clears stale manual annotation", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleShared, "7"))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "" {
			t.Fatalf("应成功: %v %s", resp.ErrorCode, resp.Message)
		}
		node, _ := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if _, has := node.Annotations[buildconcurrency.AnnotationBuildConcurrency]; has {
			t.Fatalf("AUTO 应清除既有注解: %v", node.Annotations)
		}
	})

	// Downgrading DEDICATED to SHARED must remove BOTH the build-only label
	// (so the yumme-buildkit-dedicated DaemonSet stops scheduling there) and
	// the build-only taint, while keeping the build-node label.
	t.Run("DEDICATED becomes SHARED removing build-only label and taint", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleDedicated, ""))
		node, err := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		node.Labels[buildconcurrency.TaintBuildOnlyKey] = buildconcurrency.TaintBuildOnlyValue
		if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "" {
			t.Fatalf("应成功: %v %s", resp.ErrorCode, resp.Message)
		}
		node, _ = client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if node.Labels[buildconcurrency.LabelBuildNode] != buildconcurrency.LabelBuildNodeValue {
			t.Fatalf("SHARED 应保留 build-node 标签: %v", node.Labels)
		}
		if _, has := node.Labels[buildconcurrency.TaintBuildOnlyKey]; has {
			t.Fatalf("SHARED 应移除 build-only 标签: %v", node.Labels)
		}
		if resp.Machine.BuildRole != buildconcurrency.RoleShared {
			t.Fatalf("返回投影应为 SHARED: %+v", resp.Machine)
		}
		for _, taint := range node.Spec.Taints {
			if taint.Key == buildconcurrency.TaintBuildOnlyKey {
				t.Fatalf("SHARED 应移除 build-only taint: %v", node.Spec.Taints)
			}
		}
		if role, _, _, _ := ParseNodeBuildConfig(*node); role != buildconcurrency.RoleShared {
			t.Fatalf("打补丁后的节点应解析为 SHARED: %s", role)
		}
	})
}

// Invalid input, unknown machines, and missing permissions surface as
// structured error codes without patching anything.
func TestConfigureClusterMachineBuildRejectsInvalidInput(t *testing.T) {
	client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
	for name, req := range map[string]*platformv1.WorkerMachineBuildConfigRequest{
		"未知角色":          {MachineName: "n1", BuildRole: "SOMETIMES", ConcurrencyMode: buildconcurrency.ModeAuto},
		"未知模式":          {MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: "SOMETIMES"},
		"MANUAL 缺容量":    {MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeManual},
		"MANUAL 越上限":    {MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeManual, ManualConcurrency: buildconcurrency.MaxManualConcurrency + 1},
		"MANUAL 配 NONE": {MachineName: "n1", BuildRole: buildconcurrency.RoleNone, ConcurrencyMode: buildconcurrency.ModeManual, ManualConcurrency: 2},
		"非法节点名":         {MachineName: "Bad Node!", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto},
		"空节点名":          {MachineName: "", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto},
	} {
		t.Run(name, func(t *testing.T) {
			resp := ConfigureClusterMachineBuild(context.Background(), client, nil, req)
			if resp.ErrorCode != "INVALID_ARGUMENT" {
				t.Fatalf("应返回 INVALID_ARGUMENT: %+v", resp)
			}
			if resp.Message == "" {
				t.Fatal("错误消息不能为空")
			}
			node, _ := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
			if len(node.Labels) != 0 && node.Labels[buildconcurrency.LabelBuildNode] != "" {
				t.Fatalf("拒绝时不得改动节点: %v", node.Labels)
			}
		})
	}

	t.Run("unknown machine is NOT_FOUND", func(t *testing.T) {
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "ghost", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "NOT_FOUND" {
			t.Fatalf("应返回 NOT_FOUND: %+v", resp)
		}
	})
	t.Run("nil request is INVALID_ARGUMENT", func(t *testing.T) {
		if resp := ConfigureClusterMachineBuild(context.Background(), client, nil, nil); resp.ErrorCode != "INVALID_ARGUMENT" {
			t.Fatalf("应返回 INVALID_ARGUMENT: %+v", resp)
		}
	})
	t.Run("successful response carries updated machine", func(t *testing.T) {
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto})
		if resp.ErrorCode != "" || resp.Machine == nil || resp.Machine.Name != "n1" || !strings.Contains(resp.Machine.Uid, "uid-") {
			t.Fatalf("成功响应应携带更新后的投影: %+v", resp)
		}
	})
}

// clusterUsageNodeSource fakes the hub's node collector so tests can seed a
// cached node snapshot without a kubelet.
type clusterUsageNodeSource struct {
	samples []kube.NodeMetricSample
}

func (s *clusterUsageNodeSource) Collect(context.Context) ([]kube.MetricSample, error) {
	return nil, nil
}

func (s *clusterUsageNodeSource) CollectNodes(context.Context) ([]kube.NodeMetricSample, error) {
	return s.samples, nil
}

// ReadClusterMachinesWithUsage attaches the hub's cached node snapshot as
// ClusterMachineUsage on every machine whose node UID was observed; a nil hub
// or an unobserved node simply omits usage.
func TestReadClusterMachinesWithUsage(t *testing.T) {
	client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
	collected := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	hub := newMetricsHub(&clusterUsageNodeSource{samples: []kube.NodeMetricSample{{
		CollectedAt: collected, NodeUID: "uid-n1", NodeName: "n1",
		CPUUtilization: 42.5, MemoryUsedBytes: 1000, MemoryCapacityBytes: 8000,
		DiskUsedBytes: 200, DiskCapacityBytes: 16000, NetworkRxBytesPerSec: 11, NetworkTxBytesPerSec: 22,
	}}}, time.Minute)
	if _, _, err := hub.LatestNodes(context.Background()); err != nil {
		t.Fatal(err)
	}

	report := ReadClusterMachinesWithUsage(context.Background(), client, nil, hub)
	if report.ErrorCode != "" || len(report.Machines) != 1 {
		t.Fatalf("应返回全部机器: %+v", report)
	}
	usage := report.Machines[0].Usage
	if usage == nil {
		t.Fatal("已观测节点应携带 usage")
	}
	if usage.CpuUtilization != 42.5 || usage.MemoryUsedBytes != 1000 || usage.MemoryCapacityBytes != 8000 ||
		usage.DiskUsedBytes != 200 || usage.DiskCapacityBytes != 16000 || usage.NetworkRxBytesPerSec != 11 || usage.NetworkTxBytesPerSec != 22 {
		t.Fatalf("usage 字段应逐项对齐缓存快照: %+v", usage)
	}
	if usage.SampledAt != collected.Format(time.RFC3339) {
		t.Fatalf("SampledAt 应为 UTC RFC3339: %q", usage.SampledAt)
	}

	// A node absent from the cached snapshot carries no usage.
	if bare := ReadClusterMachines(context.Background(), client); len(bare.Machines) != 1 || bare.Machines[0].Usage != nil {
		t.Fatalf("nil hub 不应携带 usage: %+v", bare.Machines[0].Usage)
	}
}

// BuildNodeMetricBatch converts a snapshot deterministically: sorted by
// MachineName with MachineUid as tie-break, zero-timestamp samples skipped,
// and nil when nothing survives.
func TestBuildNodeMetricBatch(t *testing.T) {
	collected := time.Now().UTC()
	batch := BuildNodeMetricBatch("uid-cluster", map[types.UID]kube.NodeMetricSample{
		"uid-b":  {CollectedAt: collected, NodeUID: "uid-b", NodeName: "node-b", CPUUtilization: 30},
		"uid-a":  {CollectedAt: collected, NodeUID: "uid-a", NodeName: "node-a", CPUUtilization: 10},
		"uid-a2": {CollectedAt: collected, NodeUID: "uid-a2", NodeName: "node-a", CPUUtilization: 20},
		"uid-z":  {NodeUID: "uid-z", NodeName: "node-z", CPUUtilization: 40},
	})
	if batch == nil {
		t.Fatal("应生成批次")
	}
	if batch.ClusterNodeUid != "uid-cluster" {
		t.Fatalf("批次应绑定集群节点 UID: %+v", batch)
	}
	if len(batch.Samples) != 3 {
		t.Fatalf("零时间戳样本应被跳过: %d", len(batch.Samples))
	}
	names := []string{}
	for _, sample := range batch.Samples {
		names = append(names, sample.MachineName+":"+sample.MachineUid)
		if sample.Usage == nil || sample.Usage.SampledAt != collected.Format(time.RFC3339) {
			t.Fatalf("样本应携带 usage 与 RFC3339 时间戳: %+v", sample)
		}
	}
	want := []string{"node-a:uid-a", "node-a:uid-a2", "node-b:uid-b"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("排序应为 MachineName 再 MachineUid: %v", names)
	}
	if BuildNodeMetricBatch("uid-cluster", map[types.UID]kube.NodeMetricSample{}) != nil {
		t.Fatal("空快照应返回 nil")
	}
}

// ExpectedNodeUID is a hard precondition: a same-name node replacement must
// fail closed with FAILED_PRECONDITION and never patch the unrelated node.
func TestConfigureClusterMachineBuildUIDPrecondition(t *testing.T) {
	t.Run("UID mismatch refuses and leaves the node untouched", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{
			MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto, ExpectedNodeUid: "uid-replaced",
		})
		if resp.ErrorCode != "FAILED_PRECONDITION" || !strings.Contains(resp.Message, "UID mismatch") {
			t.Fatalf("同名节点替换应回 FAILED_PRECONDITION: %+v", resp)
		}
		node, _ := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
		if node.Labels[buildconcurrency.LabelBuildNode] != "" {
			t.Fatalf("拒绝时不得改动节点: %v", node.Labels)
		}
	})
	t.Run("matching UID proceeds", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{
			MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto, ExpectedNodeUid: "uid-n1",
		})
		if resp.ErrorCode != "" || resp.Machine == nil {
			t.Fatalf("UID 匹配应照常执行: %v %s", resp.ErrorCode, resp.Message)
		}
	})
	t.Run("empty expectation keeps legacy behavior", func(t *testing.T) {
		client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
		resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{
			MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto,
		})
		if resp.ErrorCode != "" {
			t.Fatalf("未携带期望 UID 时应保持既有行为: %v", resp.ErrorCode)
		}
	})
}

// The merge patch must carry resourceVersion so the API server turns a lost
// update into a 409 Conflict instead of silently mixing two admins' decisions.
func TestConfigureClusterMachineBuildPatchCarriesResourceVersion(t *testing.T) {
	client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
	node, err := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var patchBody []byte
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchBody = action.(k8stesting.PatchAction).GetPatch()
		return false, nil, nil // fall through to the default tracker reactor
	})
	resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{
		MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto,
	})
	if resp.ErrorCode != "" {
		t.Fatalf("应成功: %v %s", resp.ErrorCode, resp.Message)
	}
	var decoded struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patchBody, &decoded); err != nil {
		t.Fatalf("patch 应为合法 JSON: %v", err)
	}
	if decoded.Metadata.ResourceVersion != node.ResourceVersion {
		t.Fatalf("patch 应携带读取时的 resourceVersion %q，实际 %q", node.ResourceVersion, decoded.Metadata.ResourceVersion)
	}
}

// A Kubernetes 409 surfaces as CONFLICT so the console can offer a retry.
func TestConfigureClusterMachineBuildConflictMapsToCONFLICT(t *testing.T) {
	client := fake.NewClientset(clusterFixtureNode("n1", buildconcurrency.RoleNone, ""))
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "", Resource: "nodes"}, "n1", errors.New("already modified"))
	})
	resp := ConfigureClusterMachineBuild(context.Background(), client, nil, &platformv1.WorkerMachineBuildConfigRequest{
		MachineName: "n1", BuildRole: buildconcurrency.RoleShared, ConcurrencyMode: buildconcurrency.ModeAuto,
	})
	if resp.ErrorCode != "CONFLICT" {
		t.Fatalf("409 应映射为 CONFLICT: %+v", resp)
	}
}

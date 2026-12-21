// Package buildconcurrency centralizes the shared contract and pure math for
// concurrent builds on cluster machines: build roles, concurrency modes,
// well-known labels/taints/annotations, capacity upper bounds, and the
// derivation of effective build slots from reported machine resources.
//
// It is dependency-free so the control plane, worker-side code, and tests can
// share one source of truth for these names and formulas.
package buildconcurrency

// Build roles of a cluster machine (reported via ClusterMachine.build_role).
const (
	// RoleNone marks a machine that does not run builds at all.
	RoleNone = "NONE"
	// RoleShared marks a general-purpose machine that runs builds alongside
	// regular application workloads.
	RoleShared = "SHARED"
	// RoleDedicated marks a machine reserved exclusively for builds.
	RoleDedicated = "DEDICATED"
)

// Concurrency capacity modes of an execution node.
const (
	// ModeAuto derives the build slot count from allocatable resources.
	ModeAuto = "AUTO"
	// ModeManual pins the build slot count to an operator-chosen value.
	ModeManual = "MANUAL"
)

// Well-known Kubernetes labels, taints, and annotations applied to
// build-capable cluster machines.
const (
	// LabelBuildNode marks a cluster node as build-capable.
	LabelBuildNode = "yumme.dev/build-node"
	// LabelBuildNodeValue is the required value of LabelBuildNode.
	LabelBuildNodeValue = "true"
	// TaintBuildOnly repels non-build workloads from dedicated build nodes.
	TaintBuildOnlyKey = "yumme.dev/build-only"
	// TaintBuildOnlyValue is the value of TaintBuildOnlyKey.
	TaintBuildOnlyValue = "true"
	// AnnotationBuildConcurrency stores the manual build slot override.
	AnnotationBuildConcurrency = "yumme.dev/build-concurrency"
)

// Upper bounds for build concurrency slots per machine.
const (
	// MaxManualConcurrency bounds operator-chosen (manual) slots.
	MaxManualConcurrency = 32
	// MaxAutoSharedConcurrency bounds auto-derived slots on shared machines.
	MaxAutoSharedConcurrency = 8
	// MaxAutoDedicatedConcurrency bounds auto-derived slots on dedicated
	// machines, which may use the full machine because nothing else runs there.
	MaxAutoDedicatedConcurrency = 16
)

// ValidBuildRole reports whether role is one of the supported build roles.
func ValidBuildRole(role string) bool {
	switch role {
	case RoleNone, RoleShared, RoleDedicated:
		return true
	default:
		return false
	}
}

// ValidConcurrencyMode reports whether mode is one of the supported
// concurrency capacity modes.
func ValidConcurrencyMode(mode string) bool {
	switch mode {
	case ModeAuto, ModeManual:
		return true
	default:
		return false
	}
}

// AutoConcurrency derives the recommended build slot count from the machine's
// allocatable resources. Shared machines reserve memory for co-located
// application workloads; dedicated machines reserve less because they run
// builds only. Each slot is assumed to consume 2 vCPU and 2 GiB. The result is
// clamped to [1, maxSlots] for the given role; unusable or unknown resource
// values degrade to a single slot.
func AutoConcurrency(allocatableCPUMillis, allocatableMemoryMiB int64, dedicated bool) int {
	if allocatableCPUMillis <= 0 || allocatableMemoryMiB <= 0 {
		return 1
	}
	reserveMiB := int64(2048)
	maxSlots := MaxAutoSharedConcurrency
	if dedicated {
		reserveMiB = 1024
		maxSlots = MaxAutoDedicatedConcurrency
	}
	cpuSlots := int(allocatableCPUMillis / 2000)
	memSlots := int((allocatableMemoryMiB - reserveMiB) / 2048)
	slots := cpuSlots
	if memSlots < slots {
		slots = memSlots
	}
	if slots < 1 {
		slots = 1
	}
	if slots > maxSlots {
		slots = maxSlots
	}
	return slots
}

// EffectiveConcurrency resolves the per-machine build slot count for a role.
// Role NONE allows no builds (0). A positive manual override wins and is
// clamped to [1, MaxManualConcurrency]; otherwise the auto-recommended value
// is used, raised to a minimum of 1.
func EffectiveConcurrency(role string, recommended, override int) int {
	if role == RoleNone {
		return 0
	}
	if override > 0 {
		if override > MaxManualConcurrency {
			return MaxManualConcurrency
		}
		return override
	}
	if recommended < 1 {
		return 1
	}
	return recommended
}

// EffectiveNodeCapacity resolves an execution node's concurrent build capacity
// from its mode. MANUAL uses the manual capacity; AUTO (or an empty legacy
// value) uses the auto-derived capacity. Both floors are 1.
func EffectiveNodeCapacity(mode string, autoCapacity, manualCapacity int) int {
	if mode == ModeManual {
		return maxInt(1, manualCapacity)
	}
	return maxInt(1, autoCapacity)
}

// maxInt returns the larger of a and b.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

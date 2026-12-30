// Package runtimeconfig 定义控制面与执行适配器共用的运行配置快照和校验规则。
package runtimeconfig

import "time"

const (
	TypeHTTP    = "HTTP"
	TypeTCP     = "TCP"
	TypeWorker  = "WORKER"
	TypeCronJob = "CRONJOB"
)

// Replica count bounds shared by the runtime config contract, the API layer
// and the database CHECK constraint on application_releases.replicas.
const (
	DefaultReplicas int32 = 1
	MinReplicas     int32 = 1
	MaxReplicas     int32 = 16
)

// EffectiveReplicas normalizes an omitted (0) replica count to DefaultReplicas (1).
func EffectiveReplicas(n int32) int32 {
	if n == 0 {
		return DefaultReplicas
	}
	return n
}

// ExtraPort defines an additional internal TCP port exposed on the
// application's ClusterIP Service (for dual-port middleware such as
// Pulsar admin or RustFS console). Extra ports never create Ingress.
type ExtraPort struct {
	Name string `json:"name"`
	Port int32  `json:"port"`
}

// PreDeployHook optionally runs a one-off pre-deployment job (built from the
// release image and config) before the workload rollout. It never applies to
// CRONJOB workloads.
type PreDeployHook struct {
	Command        []string `json:"command"`
	Args           []string `json:"args,omitempty"`
	TimeoutSeconds int32    `json:"timeoutSeconds,omitempty"`
	WorkingDir     string   `json:"workingDir,omitempty"`
}

// CronSchedule configures the Kubernetes CronJob for CRONJOB workloads.
// ConcurrencyPolicy is one of "Allow", "Forbid", "Replace" (empty normalizes
// to "Forbid").
type CronSchedule struct {
	Schedule                   string `json:"schedule"`
	TimeZone                   string `json:"timeZone,omitempty"`
	ConcurrencyPolicy          string `json:"concurrencyPolicy,omitempty"`
	Suspended                  bool   `json:"suspended,omitempty"`
	ActiveDeadlineSeconds      int64  `json:"activeDeadlineSeconds,omitempty"`
	StartingDeadlineSeconds    int64  `json:"startingDeadlineSeconds,omitempty"`
	SuccessfulJobsHistoryLimit int32  `json:"successfulJobsHistoryLimit,omitempty"`
	FailedJobsHistoryLimit     int32  `json:"failedJobsHistoryLimit,omitempty"`
}

type Resources struct {
	CPURequestMilli  int64 `json:"cpuRequestMilli"`
	CPULimitMilli    int64 `json:"cpuLimitMilli"`
	MemoryRequestMiB int64 `json:"memoryRequestMiB"`
	MemoryLimitMiB   int64 `json:"memoryLimitMiB"`
}

// ProbeOverride optionally customizes or disables one probe (readiness,
// liveness, or startup). Zero timing fields and an empty HTTP path inherit the
// base Probe values (with startup defaulting FailureThreshold to 30).
type ProbeOverride struct {
	Disabled            bool   `json:"disabled,omitempty"`
	Path                string `json:"path,omitempty"`
	InitialDelaySeconds int32  `json:"initialDelaySeconds,omitempty"`
	PeriodSeconds       int32  `json:"periodSeconds,omitempty"`
	TimeoutSeconds      int32  `json:"timeoutSeconds,omitempty"`
	FailureThreshold    int32  `json:"failureThreshold,omitempty"`
}

// ResolvedProbe holds the effective configuration for one Kubernetes probe
// after applying optional per-probe overrides over the base Probe.
type ResolvedProbe struct {
	Path                string
	InitialDelaySeconds int32
	PeriodSeconds       int32
	TimeoutSeconds      int32
	FailureThreshold    int32
}

type Probe struct {
	Path                string         `json:"path"`
	InitialDelaySeconds int32          `json:"initialDelaySeconds"`
	PeriodSeconds       int32          `json:"periodSeconds"`
	TimeoutSeconds      int32          `json:"timeoutSeconds"`
	FailureThreshold    int32          `json:"failureThreshold"`
	Readiness           *ProbeOverride `json:"readiness,omitempty"`
	Liveness            *ProbeOverride `json:"liveness,omitempty"`
	Startup             *ProbeOverride `json:"startup,omitempty"`
}

type VariableInput struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
	// KeepExisting 与 Value 互斥；保持秘密只能引用该键上一版本的敏感值。
	KeepExisting bool `json:"keepExisting"`
}

type Variable struct {
	Name       string `json:"name"`
	Value      string `json:"value"`
	Sensitive  bool   `json:"sensitive"`
	Configured bool   `json:"configured"`
}

type FileInput struct {
	Path         string `json:"path"`
	Content      string `json:"content"`
	Sensitive    bool   `json:"sensitive"`
	KeepExisting bool   `json:"keepExisting"`
}

type ConfigFile struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Sensitive  bool   `json:"sensitive"`
	Configured bool   `json:"configured"`
}

type Volume struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	SizeGiB   int64  `json:"sizeGiB"`
}

type Input struct {
	Type             string          `json:"type"`
	Port             int32           `json:"port"`
	Probe            Probe           `json:"probe"`
	Command          []string        `json:"command"`
	Args             []string        `json:"args"`
	Variables        []VariableInput `json:"variables"`
	Files            []FileInput     `json:"files"`
	Volumes          []Volume        `json:"volumes"`
	Domains          []string        `json:"domains"`
	ExtraPorts       []ExtraPort     `json:"extraPorts,omitempty"`
	PreDeployHook    *PreDeployHook  `json:"preDeployHook,omitempty"`
	Cron             *CronSchedule   `json:"cron,omitempty"`
	Resources        Resources       `json:"resources"`
	Replicas         int32           `json:"replicas,omitempty"`
	Confirmed        bool            `json:"confirmed"`
	ExpectedRevision int64           `json:"expectedRevision"`
	IdempotencyKey   string          `json:"idempotencyKey,omitempty"`
}

type View struct {
	WorkspaceID   string `json:"workspaceId"`
	ApplicationID string `json:"applicationId"`
	// DeploymentName is the deployment slot this revision belongs to (the
	// built-in "default" slot for legacy single-slot applications).
	DeploymentName string         `json:"deploymentName,omitempty"`
	Revision       int64          `json:"revision"`
	Confirmed      bool           `json:"confirmed"`
	Type           string         `json:"type"`
	Port           int32          `json:"port"`
	Probe          Probe          `json:"probe"`
	Command        []string       `json:"command"`
	Args           []string       `json:"args"`
	Variables      []Variable     `json:"variables"`
	Files          []ConfigFile   `json:"files"`
	Volumes        []Volume       `json:"volumes"`
	Domains        []string       `json:"domains"`
	ExtraPorts     []ExtraPort    `json:"extraPorts,omitempty"`
	PreDeployHook  *PreDeployHook `json:"preDeployHook,omitempty"`
	Cron           *CronSchedule  `json:"cron,omitempty"`
	Resources      Resources      `json:"resources"`
	Replicas       int32          `json:"replicas,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
}

// Materialized 仅供已授权 worker 调度服务使用，不可作为浏览器/CLI/MCP DTO 返回。
type Materialized struct {
	View      View
	Variables map[string]string
	Files     map[string]string
}

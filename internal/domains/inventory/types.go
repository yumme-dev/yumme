package inventory

import (
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/platform"
)

// ErrNotReady reports that platform execution resources are not usable yet;
// callers surface ExecutionSummary.Reason to the operator.
var ErrNotReady = errors.New("平台执行资源尚未就绪")

// Platform is the historical default execution platform kept for backward
// compatibility with existing external references. The full supported set
// (linux/amd64 and linux/arm64) lives in internal/lib/platform; resolution
// derives the actual node platform via platform.FromOSArch.
const Platform = platform.Default

type Resources struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemoryMiB int64 `json:"memoryMiB"`
}

// ExecutionPolicySpec is the JSON schema stored in instance_settings.value
// for group_key = 'execution_policy'. Build and deployment services load it
// through LoadExecutionPolicy instead of duplicating the JSON parsing, and
// freeze the returned revision into their own execution records.
type ExecutionPolicySpec struct {
	BuildClusterID      string    `json:"build_cluster_id"`
	RuntimeClusterID    string    `json:"runtime_cluster_id"`
	RegistryID          string    `json:"registryId"`
	RepositoryPrefix    string    `json:"repositoryPrefix"`
	BaseDomain          string    `json:"baseDomain"`
	ResourceDefault     Resources `json:"resourceDefault"`
	ResourceLimits      Resources `json:"resourceLimits"`
	AutoRecoveryEnabled bool      `json:"autoRecoveryEnabled"`
}

type ClusterInput struct {
	Name, WorkerID string
	Capacity       int
	// ConcurrencyMode is AUTO (default when empty) or MANUAL; invalid values
	// are rejected with authorization.ErrInvalid.
	ConcurrencyMode string
}
type UpdateClusterInput struct {
	Name, Status string
	Capacity     int
	// ConcurrencyMode empty preserves the cluster's current mode; otherwise it
	// must be a valid AUTO/MANUAL value.
	ConcurrencyMode  string
	ExpectedRevision int64
}
type ClusterView struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	WorkerID        string     `json:"workerId"`
	Status          string     `json:"status"`
	ClusterUID      string     `json:"clusterUid"`
	OS              string     `json:"os"`
	Arch            string     `json:"arch"`
	ConnectedAt     *time.Time `json:"connectedAt,omitempty"`
	LastSeen        *time.Time `json:"lastSeen,omitempty"`
	BuildReady      bool       `json:"buildReady"`
	RuntimeReady    bool       `json:"runtimeReady"`
	IngressReady    bool       `json:"ingressReady"`
	MetricsReady    bool       `json:"metricsReady"`
	ReadinessReason string     `json:"readinessReason"`
	Capacity        int        `json:"capacity"`
	// Build concurrency facts: EffectiveCapacity is the derived slot count the
	// scheduler uses (AUTO -> AutoCapacity, MANUAL -> Capacity).
	ConcurrencyMode   string `json:"concurrencyMode"`
	AutoCapacity      int    `json:"autoCapacity"`
	EffectiveCapacity int    `json:"effectiveCapacity"`
	Revision          int64  `json:"revision"`
}
type ClusterPage struct {
	Clusters   []ClusterView `json:"clusters"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type RegistryInput struct{ Name, URL, RepositoryPrefix, Username, Password string }
type UpdateRegistryInput struct {
	Name, URL, RepositoryPrefix, Status string
	ExpectedRevision                    int64
	Username                            *string
	Password                            *string
}
type RegistryView struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	URL                  string     `json:"url"`
	RepositoryPrefix     string     `json:"repositoryPrefix"`
	Status               string     `json:"status"`
	CredentialConfigured bool       `json:"credentialConfigured"`
	Revision             int64      `json:"revision"`
	VerifiedAt           *time.Time `json:"verifiedAt,omitempty"`
}
type RegistryPage struct {
	Items      []RegistryView `json:"items"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

type PolicyInput struct {
	BuildClusterID, RuntimeClusterID, RegistryID, RepositoryPrefix, BaseDomain string
	ResourceDefault, ResourceLimits                                            Resources
	AutoRecoveryEnabled                                                        bool
	ExpectedRevision                                                           int64
}
type PolicyView struct {
	Revision            int64     `json:"revision"`
	BuildClusterID      string    `json:"buildClusterId"`
	RuntimeClusterID    string    `json:"runtimeClusterId"`
	RegistryID          string    `json:"registryId"`
	RepositoryPrefix    string    `json:"repositoryPrefix"`
	BaseDomain          string    `json:"baseDomain"`
	ResourceDefault     Resources `json:"resourceDefault"`
	ResourceLimits      Resources `json:"resourceLimits"`
	AutoRecoveryEnabled bool      `json:"autoRecoveryEnabled"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// SettingView is one runtime-editable instance setting group. Encrypted
// secrets are never returned; HasSecrets only reports that a secret map
// exists so consoles can offer rotation and clearing.
type SettingView struct {
	GroupKey   string         `json:"groupKey"`
	Value      map[string]any `json:"value"`
	HasSecrets bool           `json:"hasSecrets"`
	Revision   int64          `json:"revision"`
	UpdatedAt  time.Time      `json:"updatedAt"`
}

// RegistryCredential is handed to internal worker/build adapters only; it is
// never a public API response.
type RegistryCredential struct {
	URL      string
	Username string
	Password []byte
}

func (c *RegistryCredential) Clear() { clear(c.Password); c.Password = nil }

// ExecutionSummary is the business-readable digest without credentials,
// worker identity, host addresses, or cluster UIDs. Build/deployment services
// must re-check the frozen revision inside their own acceptance transaction.
type ExecutionSummary struct {
	PolicyRevision      int64     `json:"policyRevision"`
	Platform            string    `json:"platform"`
	ClusterID           string    `json:"clusterId"`
	ClusterName         string    `json:"clusterName"`
	ImageRepository     string    `json:"imageRepository"`
	DefaultDomain       string    `json:"defaultDomain,omitempty"`
	ResourceDefault     Resources `json:"resourceDefault"`
	ResourceLimits      Resources `json:"resourceLimits"`
	AutoRecoveryEnabled bool      `json:"autoRecoveryEnabled"`
	Ready               bool      `json:"ready"`
	Reason              string    `json:"reason,omitempty"`
	EnvironmentID       string    `json:"environmentId,omitempty"`
	EnvironmentSlug     string    `json:"environmentSlug,omitempty"`
	// DeploymentName is the deployment slot this digest resolves (the
	// built-in "default" slot when no explicit slot was requested); build
	// resolution leaves it empty.
	DeploymentName string `json:"deploymentName,omitempty"`
}

// EnvironmentClusterView is one runtime cluster bound to an environment via
// environment_clusters; IsDefault marks the environment's default cluster.
type EnvironmentClusterView struct {
	ClusterID   string `json:"clusterId"`
	ClusterName string `json:"clusterName"`
	IsDefault   bool   `json:"isDefault"`
}

// EnvironmentView is the read model for one named deployment environment
// (bound runtime clusters with a default, optional build cluster, image
// registry, base domain, and resource defaults).
type EnvironmentView struct {
	ID                  string                   `json:"id"`
	Slug                string                   `json:"slug"`
	Name                string                   `json:"name"`
	Description         string                   `json:"description"`
	DefaultClusterID    string                   `json:"defaultClusterId"`
	DefaultClusterName  string                   `json:"defaultClusterName"`
	BuildClusterID      string                   `json:"buildClusterId,omitempty"`
	Clusters            []EnvironmentClusterView `json:"clusters"`
	RegistryID          string                   `json:"registryId"`
	RepositoryPrefix    string                   `json:"repositoryPrefix"`
	BaseDomain          string                   `json:"baseDomain"`
	ResourceDefault     Resources                `json:"resourceDefault"`
	ResourceLimits      Resources                `json:"resourceLimits"`
	AutoRecoveryEnabled bool                     `json:"autoRecoveryEnabled"`
	SortOrder           int32                    `json:"sortOrder"`
	IsDefault           bool                     `json:"isDefault"`
	Revision            int64                    `json:"revision"`
	CreatedAt           time.Time                `json:"createdAt"`
	UpdatedAt           time.Time                `json:"updatedAt"`
}

// CreateEnvironmentInput carries global-admin parameters for creating one
// named deployment environment. ClusterIDs lists the bound runtime clusters
// (deduplicated, at least one) and DefaultClusterID must be one of them.
type CreateEnvironmentInput struct {
	Slug                string
	Name                string
	Description         string
	ClusterIDs          []string
	DefaultClusterID    string
	BuildClusterID      string
	RegistryID          string
	RepositoryPrefix    string
	BaseDomain          string
	ResourceDefault     Resources
	ResourceLimits      Resources
	AutoRecoveryEnabled bool
	SortOrder           int32
	IsDefault           bool
}

// UpdateEnvironmentInput carries global-admin updates to an existing
// deployment environment guarded by ExpectedRevision. ClusterIDs replaces the
// full bound cluster set; unbinding a cluster is rejected while any active
// runtime state still targets it.
type UpdateEnvironmentInput struct {
	Name                string
	Description         string
	ClusterIDs          []string
	DefaultClusterID    string
	BuildClusterID      string
	RegistryID          string
	RepositoryPrefix    string
	BaseDomain          string
	ResourceDefault     Resources
	ResourceLimits      Resources
	AutoRecoveryEnabled bool
	SortOrder           int32
	ExpectedRevision    int64
}

package inventory

import (
	"errors"
	"time"
)

// ErrNotReady reports that platform execution resources are not usable yet;
// callers surface ExecutionSummary.Reason to the operator.
var ErrNotReady = errors.New("平台执行资源尚未就绪")

type Resources struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemoryMiB int64 `json:"memoryMiB"`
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
	ConcurrencyMode         string `json:"concurrencyMode"`
	AutoCapacity            int    `json:"autoCapacity"`
	EffectiveCapacity       int    `json:"effectiveCapacity"`
	Revision                int64  `json:"revision"`
	HasActiveCertificate    bool   `json:"hasActiveCertificate"`
	HasUnrevokedCertificate bool   `json:"hasUnrevokedCertificate"`
	CertificateExpired      bool   `json:"certificateExpired"`
	CertificateNotYetValid  bool   `json:"certificateNotYetValid"`
}
type ClusterPage struct {
	Clusters   []ClusterView `json:"clusters"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// RegistryProvider sets are mirrored by the registries_provider_check
// constraint in migrations/01_init.sql; BUILTIN additionally flips is_builtin.
var registryProviders = map[string]bool{
	"BUILTIN": true, "DOCKER_HUB": true, "GHCR": true, "HARBOR": true, "ACR": true, "CUSTOM": true,
}

// BuildKit registry cache modes, mirrored by registries_cache_mode_check.
var registryCacheModes = map[string]bool{"off": true, "min": true, "max": true}

// normalizeRegistryProvider defaults an omitted provider to CUSTOM; the
// BUILTIN provider is the managed registry:2 instance.
func normalizeRegistryProvider(provider string) (string, bool, error) {
	if provider == "" {
		return "CUSTOM", false, nil
	}
	if !registryProviders[provider] {
		return "", false, invalid("仓库类型无效")
	}
	return provider, provider == "BUILTIN", nil
}

// normalizeRegistryCacheMode defaults an omitted cache mode to off.
func normalizeRegistryCacheMode(mode string) (string, error) {
	if mode == "" {
		return "off", nil
	}
	if !registryCacheModes[mode] {
		return "", invalid("缓存模式无效")
	}
	return mode, nil
}

type RegistryInput struct{ Name, URL, RepositoryPrefix, Username, Password, Provider, CacheMode string }
type UpdateRegistryInput struct {
	Name, URL, RepositoryPrefix, Status string
	// Provider is immutable: a non-empty value that differs from the stored
	// provider is rejected; empty keeps the stored provider.
	Provider string
	// CacheMode empty keeps the stored value; a non-empty value must be a
	// valid off/min/max mode.
	CacheMode        string
	ExpectedRevision int64
	Username         *string
	Password         *string
}
type RegistryView struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	URL                  string     `json:"url"`
	RepositoryPrefix     string     `json:"repositoryPrefix"`
	Provider             string     `json:"provider"`
	IsBuiltin            bool       `json:"isBuiltin"`
	CacheMode            string     `json:"cacheMode"`
	Status               string     `json:"status"`
	CredentialConfigured bool       `json:"credentialConfigured"`
	Revision             int64      `json:"revision"`
	VerifiedAt           *time.Time `json:"verifiedAt,omitempty"`
}
type RegistryPage struct {
	Items      []RegistryView `json:"items"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

// Require explicit switch presence so a partial update cannot disable login.
type SettingInput struct {
	AuditRetentionDays  int32
	OAuthEnabled        *bool
	OAuthOfflineMaxDays int32
}
type SettingView struct {
	OAuthEnabled        bool      `json:"oauthEnabled"`
	OAuthOfflineMaxDays int32     `json:"oauthOfflineMaxDays"`
	AuditRetentionDays  int32     `json:"auditRetentionDays"`
	Revision            int64     `json:"revision"`
	UpdatedAt           time.Time `json:"updatedAt"`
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

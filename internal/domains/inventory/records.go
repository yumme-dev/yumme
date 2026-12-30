package inventory

import "time"

// Persistent structs stay module-private so credentials never leak into
// shared DTOs or cross-module writable objects.
type clusterRecord struct {
	ID              string     `gorm:"column:id;primaryKey;autoIncrement"`
	Name            string     `gorm:"column:name"`
	WorkerID        string     `gorm:"column:worker_id"`
	Status          string     `gorm:"column:status"`
	ClusterUID      string     `gorm:"column:cluster_uid"`
	OS              string     `gorm:"column:os"`
	Arch            string     `gorm:"column:arch"`
	ConnectedAt     *time.Time `gorm:"column:connected_at"`
	LastSeen        *time.Time `gorm:"column:last_seen"`
	BuildReady      bool       `gorm:"column:build_ready"`
	RuntimeReady    bool       `gorm:"column:runtime_ready"`
	IngressReady    bool       `gorm:"column:ingress_ready"`
	MetricsReady    bool       `gorm:"column:metrics_ready"`
	ReadinessReason string     `gorm:"column:readiness_reason"`
	Capacity        int        `gorm:"column:capacity"`
	// ConcurrencyMode selects how build slots are derived: AUTO follows the
	// worker-reported auto_capacity, MANUAL pins to capacity.
	ConcurrencyMode string    `gorm:"column:concurrency_mode"`
	AutoCapacity    int       `gorm:"column:auto_capacity"`
	Revision        int64     `gorm:"column:revision"`
	CreatedAt       time.Time `gorm:"column:created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at"`
	CreatedBy       string    `gorm:"column:created_by;default:null"`
	UpdatedBy       string    `gorm:"column:updated_by;default:null"`
}

func (clusterRecord) TableName() string { return "clusters" }

type registryRecord struct {
	ID   string `gorm:"column:id;primaryKey;autoIncrement"`
	Name string `gorm:"column:name"`
	URL  string `gorm:"column:url"`
	// Provider classifies the registry target (BUILTIN/DOCKER_HUB/GHCR/HARBOR/
	// ACR/CUSTOM); BUILTIN marks the managed registry:2 instance and must stay
	// in lockstep with IsBuiltin (registries_provider_builtin_check).
	Provider  string `gorm:"column:provider"`
	IsBuiltin bool   `gorm:"column:is_builtin"`
	// CacheMode is the BuildKit registry cache mode (off/min/max) for builds
	// routed to this registry target.
	CacheMode        string `gorm:"column:cache_mode"`
	RepositoryPrefix string `gorm:"column:repository_prefix"`
	Username         string `gorm:"column:username"`
	// EncryptedPassword stores ENC(v1.…) ciphertext bound to the registry
	// resource identity; the empty string inserts SQL NULL so registries
	// without a password keep the column nullable.
	EncryptedPassword string     `gorm:"column:encrypted_password;default:null" json:"-"`
	Status            string     `gorm:"column:status"`
	Revision          int64      `gorm:"column:revision"`
	VerifiedAt        *time.Time `gorm:"column:verified_at"`
	VerifiedRevision  *int64     `gorm:"column:verified_revision"`
	CreatedAt         time.Time  `gorm:"column:created_at"`
	UpdatedAt         time.Time  `gorm:"column:updated_at"`
	CreatedBy         string     `gorm:"column:created_by;default:null"`
	UpdatedBy         string     `gorm:"column:updated_by;default:null"`
}

func (registryRecord) TableName() string { return "registries" }

type environmentRecord struct {
	ID                       string    `gorm:"column:id;primaryKey;autoIncrement"`
	Slug                     string    `gorm:"column:slug"`
	Name                     string    `gorm:"column:name"`
	Description              string    `gorm:"column:description"`
	BuildClusterID           *string   `gorm:"column:build_cluster_id"`
	RegistryID               string    `gorm:"column:registry_id"`
	RepositoryPrefix         string    `gorm:"column:repository_prefix"`
	BaseDomain               string    `gorm:"column:base_domain"`
	ResourceDefaultCPUMillis int64     `gorm:"column:resource_default_cpu_millis"`
	ResourceDefaultMemoryMiB int64     `gorm:"column:resource_default_memory_mib"`
	ResourceLimitCPUMillis   int64     `gorm:"column:resource_limit_cpu_millis"`
	ResourceLimitMemoryMiB   int64     `gorm:"column:resource_limit_memory_mib"`
	AutoRecoveryEnabled      bool      `gorm:"column:auto_recovery_enabled"`
	SortOrder                int32     `gorm:"column:sort_order"`
	IsDefault                bool      `gorm:"column:is_default"`
	Revision                 int64     `gorm:"column:revision"`
	CreatedAt                time.Time `gorm:"column:created_at"`
	UpdatedAt                time.Time `gorm:"column:updated_at"`
	CreatedBy                string    `gorm:"column:created_by;default:null"`
	UpdatedBy                string    `gorm:"column:updated_by;default:null"`
}

func (environmentRecord) TableName() string { return "environments" }

// environmentClusterRecord is the M:N association row between one deployment
// environment and one runtime cluster; is_default marks the environment's
// single default cluster (partial unique index enforces at most one).
type environmentClusterRecord struct {
	ID            string    `gorm:"column:id;primaryKey;autoIncrement"`
	EnvironmentID string    `gorm:"column:environment_id"`
	ClusterID     string    `gorm:"column:cluster_id"`
	IsDefault     bool      `gorm:"column:is_default"`
	CreatedAt     time.Time `gorm:"column:created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
	CreatedBy     string    `gorm:"column:created_by;default:null"`
	UpdatedBy     string    `gorm:"column:updated_by;default:null"`
}

func (environmentClusterRecord) TableName() string { return "environment_clusters" }

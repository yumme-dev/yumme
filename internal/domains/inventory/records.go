package inventory

import "time"

// Persistent structs stay module-private so credentials never leak into
// shared DTOs or cross-module writable objects.
type nodeRecord struct {
	ID              string     `gorm:"column:id;primaryKey;autoIncrement"`
	Name            string     `gorm:"column:name"`
	WorkerID        string     `gorm:"column:worker_id"`
	Status          string     `gorm:"column:status"`
	ClusterNodeUID  string     `gorm:"column:cluster_node_uid"`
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

func (nodeRecord) TableName() string { return "execution_nodes" }

type registryRecord struct {
	ID               string `gorm:"column:id;primaryKey;autoIncrement"`
	Name             string `gorm:"column:name"`
	URL              string `gorm:"column:url"`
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

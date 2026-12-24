package enrollment

import "time"

// clusterRecord is a read-only identity projection of inventory's clusters;
// this module's only writes are the explicit disable/enable actions.
type clusterRecord struct {
	ID       string `gorm:"column:id"`
	WorkerID string
	Status   string
	Revision int64
}

func (clusterRecord) TableName() string { return "clusters" }

// Worker registration tokens live in the unified one_time_tokens store
// (purpose WORKER_REGISTER, target = cluster id); consumed/revoked/expired
// rows are cleaned up by the shared background TTL loop and history stays in
// audit_events.
type certificateRecord struct {
	ID                string `gorm:"column:id;primaryKey;autoIncrement"`
	Serial            string `gorm:"column:serial"`
	ClusterID         string `gorm:"column:cluster_id"`
	WorkerID          string
	CertificateSHA256 string
	PublicKeySHA256   string
	NotBefore         time.Time
	NotAfter          time.Time
	RevokedAt         *time.Time
	RotatedFrom       *string
	CreatedAt         time.Time `gorm:"column:created_at"`
	UpdatedAt         time.Time `gorm:"column:updated_at"`
	CreatedBy         string    `gorm:"column:created_by;default:null"`
	UpdatedBy         string    `gorm:"column:updated_by;default:null"`
}

func (certificateRecord) TableName() string { return "worker_certificates" }

func identity(value certificateRecord) Identity {
	return Identity{ClusterID: value.ClusterID, WorkerID: value.WorkerID, Serial: value.Serial, NotAfter: value.NotAfter}
}

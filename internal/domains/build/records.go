package build

import (
	"time"

	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
)

type buildRecord struct {
	ID                         string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID, ApplicationID string
	ActorID                    string
	ActorAuthVersion           int64
	// SourceSnapshotID is NULL for GIT builds (source_origin_check constraint).
	SourceSnapshotID *string
	SourceSHA256     string
	SourceType       string `gorm:"column:source_type"`
	GitRepoURL       string `gorm:"column:git_repo_url"`
	GitBranch        string `gorm:"column:git_branch"`
	GitCommitSHA     string `gorm:"column:git_commit_sha"`
	ConfigRevision   int64
	ConfigSnapshot   Config `gorm:"serializer:json;type:jsonb"`
	PolicyRevision   int64
	// ClusterID stays NULL while QUEUED: the execution cluster is bound when a
	// worker claims the shared queue, so any matching ready cluster in the pool
	// can pick the build up (late binding).
	ClusterID            *string `gorm:"column:cluster_id"`
	RegistryID           string
	Repository, Platform string
	ClaimedClusterName   string  `gorm:"column:claimed_cluster_name"`
	DeploymentID         *string `gorm:"column:deployment_id"`
	// AutoDeployHandled marks the build's auto-deploy as consumed so the
	// candidate scan stops returning it; RuntimeConfigRevision stays untouched
	// so build history preserves whether auto-deploy was requested.
	AutoDeployHandled                                 bool `gorm:"column:auto_deploy_handled"`
	RuntimeConfigRevision                             *int64
	ExpectedServingRelease                            *string `gorm:"column:expected_serving_release"`
	ExpectedRuntimeGeneration                         *int64  `gorm:"column:expected_runtime_generation"`
	RetryOf                                           *string
	State, Stage, DesiredState, StopReason, ErrorCode string
	QueueReason                                       string
	Version                                           int64
	// Artifact facts live directly on the build row in the schema
	// (artifact_digest/artifact_state/artifact_verified_at); there is no
	// build_artifacts table.
	ArtifactDigest     string
	ArtifactState      string
	ArtifactVerifiedAt *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	DeadlineAt         time.Time
	FinishedAt         *time.Time
	CreatedBy          *string `gorm:"column:created_by;default:null"`
	UpdatedBy          *string `gorm:"column:updated_by;default:null"`
}

func (buildRecord) TableName() string { return "builds" }

type attemptRecord struct {
	ID                                    string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID, ApplicationID, BuildID   string
	ClusterID, WorkerID, JobName, JobUID  string
	EventSeq                              int64
	LastEventHash                         string
	DispatchCount                         int
	NextDispatchAt                        time.Time
	LastEventAt, ReconcilingAt, StoppedAt *time.Time
	CreatedAt                             time.Time
	UpdatedAt                             time.Time `gorm:"column:updated_at"`
	CreatedBy                             *string   `gorm:"column:created_by;default:null"`
	UpdatedBy                             *string   `gorm:"column:updated_by;default:null"`
}

func (attemptRecord) TableName() string { return "build_attempts" }

type configRecord struct {
	ID                         string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID, ApplicationID string
	Revision                   int64
	Spec                       Config `gorm:"serializer:json;type:jsonb"`
	CreatedBy                  string `gorm:"column:created_by;default:null"`
	CreatedAt                  time.Time
	UpdatedAt                  time.Time `gorm:"column:updated_at"`
	UpdatedBy                  string    `gorm:"column:updated_by;default:null"`
}

func (configRecord) TableName() string { return "build_config_revisions" }

// 以下是其他模块表的只读投影，不扩展 central model 或生成查询。
type sourceRecord struct {
	ID, WorkspaceID, ApplicationID, State, SHA256, Dockerfile string
	Entries                                                   []sourcearchive.Entry `gorm:"serializer:json;type:jsonb"`
	ExpiresAt                                                 time.Time
}

func (sourceRecord) TableName() string { return "source_snapshots" }

type clusterRecord struct {
	ID, WorkerID, Name, Status, OS, Arch, ClusterUID string
	Capacity                                         int
	// Mirrors clusters.concurrency_mode / auto_capacity so Claim can derive
	// the cluster's effective build slot count.
	ConcurrencyMode string `gorm:"column:concurrency_mode"`
	AutoCapacity    int    `gorm:"column:auto_capacity"`
	BuildReady      bool
	LastSeen        *time.Time
}

func (clusterRecord) TableName() string { return "clusters" }

type registryRecord struct {
	ID, URL, RepositoryPrefix, Status string
	Revision                          int64
	VerifiedAt                        *time.Time
	VerifiedRevision                  *int64
}

func (registryRecord) TableName() string { return "registries" }

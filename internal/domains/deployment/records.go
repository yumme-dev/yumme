package deployment

import (
	"slices"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// releaseRecord maps application_releases. BuildID/RegistryID are nullable:
// direct image releases carry ImageRef instead and keep the build columns
// NULL; build releases keep ImageRef empty (application_releases_image_origin_
// check). The acting user is recorded in created_by, replacing the removed
// actor_id column; the removed credential_version column is replaced by
// dispatch-time credential materialization against the registry row.
type releaseRecord struct {
	ID                         string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID, ApplicationID string

	EnvironmentID                 string  `gorm:"column:environment_id"`
	DeploymentID                  string  `gorm:"column:deployment_id"`
	DeploymentName                string  `gorm:"column:deployment_name;default:default"`
	BuildID                       *string `gorm:"column:build_id"`
	RuntimeConfigRevision         int64
	RegistryID                    *string
	Repository, Digest, Platform  string
	ArtifactTag                   string    `gorm:"column:artifact_tag"`
	GitBranch                     string    `gorm:"column:git_branch"`
	GitCommitSHA                  string    `gorm:"column:git_commit_sha"`
	ImageRef                      string    `gorm:"column:image_ref"`
	Replicas                      int32     `gorm:"column:replicas"`
	PlacementSnapshot             Placement `gorm:"serializer:json;type:jsonb"`
	Domains                       []string  `gorm:"serializer:json;type:jsonb"`
	PreviousServingID, RollbackOf *string
	Source                        string
	AutoRecoveryEnabled           bool
	CreatedBy                     string `gorm:"column:created_by;default:null"`
	CreatedAt                     time.Time
	UpdatedAt                     time.Time `gorm:"column:updated_at"`
	UpdatedBy                     *string   `gorm:"column:updated_by;default:null"`
}

func (releaseRecord) TableName() string { return "application_releases" }

// operationRecord maps deployment_operations. Runtime event delivery
// deduplicates on event_seq + last_event_hash; request idempotency keys moved
// to the shared idempotency_keys table accessed through the store helpers,
// and the acting user lives in created_by.
type operationRecord struct {
	ID                                    string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID, ApplicationID, ReleaseID string

	EnvironmentID  string `gorm:"column:environment_id"`
	DeploymentID   string `gorm:"column:deployment_id"`
	DeploymentName string `gorm:"column:deployment_name;default:default"`
	Generation     int64
	Action, State  string
	ErrorCode      string
	RecoveryOf     *string
	EventSeq       int64
	LastEventHash  string `gorm:"column:last_event_hash"`
	DeploymentUID  string
	HookState      string `gorm:"column:hook_state;default:''"`
	HookJobUID     string `gorm:"column:hook_job_uid;default:''"`
	LastObservedAt *time.Time
	NextDispatchAt time.Time
	DispatchCount  int
	CreatedAt      time.Time
	CreatedBy      string `gorm:"column:created_by;default:null"`
	FinishedAt     *time.Time
	UpdatedAt      time.Time `gorm:"column:updated_at"`
	UpdatedBy      *string   `gorm:"column:updated_by;default:null"`
}

func (operationRecord) TableName() string { return "deployment_operations" }

// stateRecord maps application_runtime_states: the hot runtime state row plus
// the six placement columns frozen on first deployment (all NULL/empty before
// it, exactly one of the two shapes allowed by
// application_runtime_states_placement_check).
type stateRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string `gorm:"column:workspace_id"`
	ApplicationID string `gorm:"column:application_id"`

	EnvironmentID  string `gorm:"column:environment_id"`
	DeploymentID   string `gorm:"column:deployment_id"`
	DeploymentName string `gorm:"column:deployment_name;default:default"`
	// Placement fields frozen upon first deployment; NULL/empty before it.
	ClusterID                                             *string `gorm:"column:cluster_id"`
	WorkerID                                              string  `gorm:"column:worker_id"`
	ClusterUID                                            string  `gorm:"column:cluster_uid"`
	PolicyRevision                                        *int64  `gorm:"column:policy_revision"`
	RuntimeType                                           string  `gorm:"column:runtime_type"`
	DefaultDomain                                         string  `gorm:"column:default_domain"`
	Generation                                            int64
	DesiredState                                          string
	DesiredReleaseID, ServingReleaseID, ActiveOperationID *string
	ServingGeneration, ObservedGeneration                 int64
	ObservedState                                         string
	DesiredReplicas                                       int32 `gorm:"column:desired_replicas"`
	ReadyReplicas                                         int32 `gorm:"column:ready_replicas"`
	LastObservedAt                                        *time.Time
	CreatedAt                                             time.Time `gorm:"column:created_at"`
	CreatedBy                                             *string   `gorm:"column:created_by"`
	UpdatedAt                                             time.Time
	UpdatedBy                                             *string `gorm:"column:updated_by"`
}

func (stateRecord) TableName() string { return "application_runtime_states" }

// placementFrozen reports whether the frozen placement columns are populated
// on the runtime state row. application_runtime_states_placement_check
// guarantees the columns are either all empty or all populated; the cluster
// pointer is the discriminator on the Go side.
func placementFrozen(state stateRecord) bool {
	return state.ClusterID != nil
}

// domainRecord maps application_domain_claims: the global domain reservation
// with its instance-level TLS binding.
type domainRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	Domain        string `gorm:"column:domain"`
	WorkspaceID   string `gorm:"column:workspace_id"`
	ApplicationID string `gorm:"column:application_id"`

	EnvironmentID  string `gorm:"column:environment_id"`
	DeploymentID   string `gorm:"column:deployment_id"`
	DeploymentName string `gorm:"column:deployment_name;default:default"`
	IsDefault      bool
	// TLSSecretName is the instance-level ingress certificate secret preset by
	// the platform administrator; empty means unbound. Every release claim reads
	// the current value at acceptance time and never freezes it into the release.
	TLSSecretName string `gorm:"column:tls_secret_name"`
	CreatedAt     time.Time
	UpdatedAt     time.Time `gorm:"column:updated_at"`
	CreatedBy     string    `gorm:"column:created_by;default:null"`
	UpdatedBy     *string   `gorm:"column:updated_by;default:null"`
}

func (domainRecord) TableName() string { return "application_domain_claims" }

type clusterRecord struct {
	ID, WorkerID, Status, ClusterUID, OS, Arch string
	RuntimeReady, IngressReady, MetricsReady   bool
	LastSeen                                   *time.Time
}

func (clusterRecord) TableName() string { return "clusters" }

type certificateRecord struct {
	ID                                             string `gorm:"column:id;primaryKey;autoIncrement"`
	Serial, ClusterID, WorkerID, CertificateSHA256 string
	NotBefore, NotAfter                            time.Time
	RevokedAt                                      *time.Time
	CreatedAt                                      time.Time `gorm:"column:created_at"`
	UpdatedAt                                      time.Time `gorm:"column:updated_at"`
	CreatedBy                                      string    `gorm:"column:created_by;default:null"`
	UpdatedBy                                      *string   `gorm:"column:updated_by;default:null"`
}

func (certificateRecord) TableName() string { return "worker_certificates" }

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// verifiedArtifactSnapshot maps the build domain's verified artifact facts
// into the comparable release snapshot frozen at acceptance time.
func verifiedArtifactSnapshot(v build.VerifiedArtifact) ArtifactSnapshot {
	return ArtifactSnapshot{ID: v.ID, WorkspaceID: v.WorkspaceID, ApplicationID: v.ApplicationID, RegistryID: v.RegistryID, Repository: v.Repository, Tag: v.Tag, GitBranch: v.GitBranch, GitCommitSHA: v.GitCommitSHA, Digest: v.Digest, Platform: v.Platform}
}

func effectiveArtifactTag(v releaseRecord) string {
	if v.ArtifactTag != "" {
		return v.ArtifactTag
	}
	if buildID := text(v.BuildID); buildID != "" {
		return naming.ArtifactTag(buildID, v.GitBranch, v.GitCommitSHA)
	}
	return ""
}

func releaseView(v releaseRecord) ReleaseView {
	return releaseViewWithSlug(v, "")
}

func releaseViewWithSlug(v releaseRecord, envSlug string) ReleaseView {
	// The persisted snapshot and the internal Dispatch keep worker/cluster
	// identity; the public DTO only exposes the business-visible cluster summary.
	placement := v.PlacementSnapshot
	placement.WorkerID, placement.ClusterUID = "", ""
	return ReleaseView{ID: v.ID, WorkspaceID: v.WorkspaceID, ApplicationID: v.ApplicationID, EnvironmentID: v.EnvironmentID, EnvironmentSlug: envSlug, DeploymentName: naming.NormalizeDeploymentSlug(v.DeploymentName), Artifact: ArtifactSnapshot{ID: text(v.BuildID), WorkspaceID: v.WorkspaceID, ApplicationID: v.ApplicationID, RegistryID: text(v.RegistryID), Repository: v.Repository, Tag: effectiveArtifactTag(v), GitBranch: v.GitBranch, GitCommitSHA: v.GitCommitSHA, Digest: v.Digest, Platform: v.Platform, ImageRef: v.ImageRef}, RuntimeConfigRevision: v.RuntimeConfigRevision, Replicas: runtimeconfig.EffectiveReplicas(v.Replicas), Placement: placement, Domains: v.Domains, PreviousServingID: text(v.PreviousServingID), RollbackOf: text(v.RollbackOf), Source: v.Source, ActorID: v.CreatedBy, CreatedAt: v.CreatedAt}
}

func operationView(v operationRecord) Operation {
	return operationViewWithSlug(v, "")
}

func operationViewWithSlug(v operationRecord, envSlug string) Operation {
	deploymentName := naming.NormalizeDeploymentSlug(v.DeploymentName)
	hookJobName := ""
	if v.HookState != "" || v.HookJobUID != "" {
		hookJobName = naming.PreDeployHookJobName(v.WorkspaceID, v.ApplicationID, deploymentName, v.ID, v.Generation)
	}
	return Operation{ID: v.ID, WorkspaceID: v.WorkspaceID, ApplicationID: v.ApplicationID, EnvironmentID: v.EnvironmentID, EnvironmentSlug: envSlug, DeploymentName: deploymentName, ReleaseID: v.ReleaseID, Generation: v.Generation, Action: v.Action, State: v.State, Active: slices.Contains(model.ActiveDeploymentStates(), v.State), ActorID: v.CreatedBy, ErrorCode: v.ErrorCode, RecoveryOf: text(v.RecoveryOf), HookState: v.HookState, HookJobUID: v.HookJobUID, HookJobName: hookJobName, CreatedAt: v.CreatedAt, FinishedAt: v.FinishedAt}
}

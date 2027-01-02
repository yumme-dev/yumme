package application

import "time"

type View struct {
	ID              string `json:"id"`
	WorkspaceID     string `json:"workspaceId"`
	WorkspaceSlug   string `json:"-"`
	Name            string `json:"name"`
	AddressSuffix   string `json:"-"`
	DefaultDomain   string `json:"-"`
	EnvironmentSlug string `json:"-"`
	Description     string `json:"description"`
	Status          string `json:"status"`
	// DeployMode is the unified deployment mode (SOURCE, IMAGE or TEMPLATE);
	// only TEMPLATE applications reference a non-empty TemplateID.
	DeployMode      string    `json:"deployMode"`
	TemplateID      string    `json:"templateId,omitempty"`
	Revision        int64     `json:"revision"`
	Capabilities    []string  `json:"capabilities"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
	DeletionReady   bool      `json:"deletionReady,omitempty"`
	DeletionState   string    `json:"deletionState,omitempty"`
	DeletionError   string    `json:"deletionError,omitempty"`
	DeletingVolumes bool      `json:"deletingVolumes,omitempty"`
}

type Page struct {
	Items      []View `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
}
type CreateInput struct{ Name, IdempotencyKey, DeployMode, TemplateID string }
type UpdateInput struct {
	Name, Description string
	ExpectedRevision  int64
}

type MemberView struct {
	UserID     string `json:"userId"`
	Username   string `json:"username"`
	UserStatus string `json:"userStatus"`
	Role       string `json:"role"`
	Inherited  bool   `json:"inherited"`
}

type MemberPage struct {
	Items      []MemberView `json:"items"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

// AppEnvironmentView describes one deployment environment enabled (or
// disabled) for an application, combined with its live runtime state, latest
// configuration revision, and any in-flight deployment operation.
type AppEnvironmentView struct {
	EnvironmentID         string `json:"environmentId"`
	EnvironmentSlug       string `json:"environmentSlug"`
	EnvironmentName       string `json:"environmentName"`
	ClusterID             string `json:"clusterId"`
	ClusterName           string `json:"clusterName"`
	AddressSuffix         string `json:"addressSuffix"`
	DefaultDomain         string `json:"defaultDomain"`
	InternalHost          string `json:"internalHost"`
	Status                string `json:"status"`
	ObservedState         string `json:"observedState"`
	ServingReleaseID      string `json:"servingReleaseId"`
	ActiveOperationState  string `json:"activeOperationState"`
	IsDefault             bool   `json:"isDefault"`
	DesiredReplicas       int32  `json:"desiredReplicas"`
	ReadyReplicas         int32  `json:"readyReplicas"`
	LatestConfigRevision  int64  `json:"latestConfigRevision"`
	LatestConfigConfirmed bool   `json:"latestConfigConfirmed"`
}

// AppDeploymentView describes one immutable deployment slot of an application
// in one environment, combined with its live runtime state, latest
// configuration revision, and any in-flight deployment operation.
type AppDeploymentView struct {
	ID                    string    `json:"id"`
	WorkspaceID           string    `json:"workspaceId"`
	ApplicationID         string    `json:"applicationId"`
	EnvironmentID         string    `json:"environmentId"`
	EnvironmentSlug       string    `json:"environmentSlug"`
	ClusterID             string    `json:"clusterId"`
	ClusterName           string    `json:"clusterName"`
	Slug                  string    `json:"slug"`
	Name                  string    `json:"name"`
	Description           string    `json:"description"`
	AddressSuffix         string    `json:"addressSuffix"`
	DefaultDomain         string    `json:"defaultDomain"`
	InternalHost          string    `json:"internalHost"`
	Status                string    `json:"status"`
	ObservedState         string    `json:"observedState"`
	ServingReleaseID      string    `json:"servingReleaseId"`
	DesiredReplicas       int32     `json:"desiredReplicas"`
	ReadyReplicas         int32     `json:"readyReplicas"`
	LatestConfigRevision  int64     `json:"latestConfigRevision"`
	LatestConfigConfirmed bool      `json:"latestConfigConfirmed"`
	ActiveOperationState  string    `json:"activeOperationState"`
	Revision              int64     `json:"revision"`
	CreatedAt             time.Time `json:"createdAt"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// HasDeployment includes an accepted first rollout before a replica is ready.
func (slot AppDeploymentView) HasDeployment() bool {
	return slot.ServingReleaseID != "" || slot.ActiveOperationState != "" || slot.ReadyReplicas > 0 ||
		(slot.ObservedState != "" && slot.ObservedState != "NOT_DEPLOYED")
}

type CreateDeploymentInput struct {
	EnvironmentID       string
	ClusterID           string
	Slug                string
	Name                string
	Description         string
	CloneFromDeployment string
}

type UpdateDeploymentInput struct {
	EnvironmentID    string
	DeploymentName   string
	Name             string
	Description      string
	ExpectedRevision int64
}

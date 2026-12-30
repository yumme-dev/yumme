// Package sharedvar implements unified INSTANCE and WORKSPACE scoped shared
// variables with per-environment overrides, deterministic 5-layer resolution,
// explicit consumer allowlists for sensitive variables, zero-oracle preview,
// cross-application references and lifecycle cleanup hooks. Sensitive values
// live only in the encrypted_value column as resource-bound AES-256-GCM
// ciphertext (serializer:encrypted_null distinguishes SQL NULL from a
// sensitive empty value); every read path returns empty values and only
// reports whether a value exists.
package sharedvar

import (
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// Scope types: INSTANCE rows always use scope_id = 0; WORKSPACE rows carry
// the owning workspace ID.
const (
	ScopeInstance  = "INSTANCE"
	ScopeWorkspace = "WORKSPACE"
)

// Explicit consumer authorization modes. consumer_scope_mode has NO SQL
// default: the service layer always writes it explicitly and forces the safe
// blank-allowlist default on new sensitive variables.
const (
	ConsumerAll                = "ALL"
	ConsumerSelectedWorkspaces = "SELECTED_WORKSPACES"
	ConsumerSelectedApps       = "SELECTED_APPS"
)

// Resolution layers, lowest to highest precedence.
const (
	LayerInstance             = "INSTANCE"
	LayerInstanceEnvironment  = "INSTANCE_ENVIRONMENT"
	LayerWorkspace            = "WORKSPACE"
	LayerWorkspaceEnvironment = "WORKSPACE_ENVIRONMENT"
	LayerApplication          = "APPLICATION"
)

// sensitiveValueLimit bounds the plaintext of a sensitive value so the
// serialized ciphertext keeps the shared_variables_sensitivity_check bound
// (48..87428 characters after base64 expansion).
const sensitiveValueLimit = 65536

// layerApplicationIndex is the APPLICATION layer's index in layerOrder.
const layerApplicationIndex = 4

// maxReferenceHops bounds cross-application reference chains.
const maxReferenceHops = 5

// variableRecord maps shared_variables. The ID is allocated through
// store.NextID BEFORE the create so EncryptionIdentity can bind the
// ciphertext to the exact row.
type variableRecord struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	ScopeType     string `gorm:"column:scope_type"`
	ScopeID       int64  `gorm:"column:scope_id"`
	EnvironmentID int64  `gorm:"column:environment_id"`
	Name          string `gorm:"column:name"`
	Sensitive     bool   `gorm:"column:sensitive"`
	PlainValue    string `gorm:"column:plain_value"`
	// EncryptedValue is only ever the ENC(v1.…) ciphertext of a sensitive
	// value. A nil pointer maps to SQL NULL (non-sensitive rows); a non-nil
	// pointer (even to "") always encrypts, so a sensitive empty value stays
	// reversible.
	EncryptedValue    *string   `gorm:"column:encrypted_value;serializer:encrypted_null"`
	ConsumerScopeMode string    `gorm:"column:consumer_scope_mode"`
	AllowedTargetIDs  []string  `gorm:"column:allowed_target_ids;serializer:json;type:jsonb"`
	Description       string    `gorm:"column:description"`
	Revision          int64     `gorm:"column:revision"`
	CreatedAt         time.Time `gorm:"column:created_at"`
	UpdatedAt         time.Time `gorm:"column:updated_at"`
	CreatedBy         *string   `gorm:"column:created_by;default:null"`
	UpdatedBy         *string   `gorm:"column:updated_by;default:null"`
}

func (variableRecord) TableName() string { return "shared_variables" }

// EncryptionIdentity binds the encrypted_value ciphertext to the exact
// variable row: a ciphertext copied from another row fails to decrypt.
func (r variableRecord) EncryptionIdentity(column string) string {
	if r.ID == "" {
		return ""
	}
	return "shared_variable/" + r.ID + "/" + column
}

// VariableView is the public projection of one shared variable. Sensitive
// values never carry plaintext: Value stays empty and HasValue reports
// whether a stored value exists.
type VariableView struct {
	ID                string
	ScopeType         string
	ScopeID           string
	EnvironmentID     string
	Name              string
	Sensitive         bool
	Value             string
	HasValue          bool
	ConsumerScopeMode string
	AllowedTargetIDs  []string
	Description       string
	Revision          int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// UpsertInput addresses a variable either by VariableID (authorization still
// verifies the stored row's real scope coordinates) or by the natural key
// (scope_type, scope_id, environment_id, name). Value is write-only: unset
// (nil) keeps the stored value on update; set (including empty) replaces it.
type UpsertInput struct {
	VariableID        string
	ScopeType         string
	ScopeID           string
	EnvironmentID     string
	Name              string
	Sensitive         bool
	Value             *string
	ConsumerScopeMode string
	AllowedTargetIDs  []string
	Description       string
	ExpectedRevision  int64
}

// PreviewItem is one row of the deterministic preview output. Shadowed
// entries are listed in resolution order with the name of the winning
// variable that shadowed them.
type PreviewItem struct {
	Name                string
	SourceScope         string
	SourceEnvironmentID string
	Sensitive           bool
	PlainValue          string
	ShadowedBy          string
	Authorized          bool
}

// PreviewView is the zero-oracle preview result: unauthorized sensitive
// variables are filtered out before any of these fields are computed, so the
// output is byte-identical whether a hidden variable exists or not.
type PreviewView struct {
	Items      []PreviewItem
	TotalCount int32
	Errors     []string
}

// EnvRef is the public provenance metadata of one resolved variable, stored
// in application_releases.resolved_env_refs (JSONB). It never carries values.
type EnvRef struct {
	Name                string   `json:"name"`
	SourceScope         string   `json:"source_scope"`
	SourceEnvironmentID string   `json:"source_environment_id"`
	SourceID            string   `json:"source_id,omitempty"`
	Sensitive           bool     `json:"sensitive"`
	References          []string `json:"references,omitempty"`
}

// ResolveOptions drives one resolution for a consuming (workspaceID,
// applicationID) pair inside the caller's transaction. AppVariables /
// AppSensitive carry the application slot's own variables (the APPLICATION
// layer). Principal is nil for internal freeze paths whose actor checks are
// performed by the caller; when set, cross-application references require
// the caller to hold ConfigRead on each target application.
type ResolveOptions struct {
	WorkspaceID    string
	ApplicationID  string
	EnvironmentID  string
	DeploymentName string
	AppVariables   map[string]string
	AppSensitive   map[string]bool
	Principal      *authorization.Principal
	// RequireTargetSecretWrite additionally requires ConfigWrite + SecretWrite
	// with the app:secret bearer scope when a cross-application reference
	// resolves to a sensitive value (deployment freeze path).
	RequireTargetSecretWrite bool
}

// ResolvedEnv is the deterministic resolution result. Variables carries
// plaintext (internal use only); Sensitive reports the effective sensitivity
// per key; EnvRefs is the ordered provenance metadata; Items/Errors serve the
// preview RPC.
type ResolvedEnv struct {
	Variables map[string]string
	Sensitive map[string]bool
	EnvRefs   []EnvRef
	Items     []PreviewItem
	Errors    []string
	// TotalCount is the number of winning (resolved) keys.
	TotalCount int32
}

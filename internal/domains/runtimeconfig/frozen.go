package runtimeconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// ErrMissingFrozenEnvSnapshot is returned when a release has no frozen
// resolved-env snapshot. Readers FAIL CLOSED: they never fall back to
// resolving the current configuration, so a release always replays exactly
// the variables frozen when it was accepted.
var ErrMissingFrozenEnvSnapshot = fmt.Errorf("%w: 发布缺少冻结变量快照", authorization.ErrInvalid)

// releaseResolvedEnvIdentity binds the frozen snapshot ciphertext to the
// exact release row.
func releaseResolvedEnvIdentity(releaseID int64) string {
	return "application_release/" + strconv.FormatInt(releaseID, 10) + "/resolved_env"
}

// Kubernetes payload budgets preflighted BEFORE the release row is written:
// the ConfigMap payload (non-sensitive variables) and the Secret payload
// (sensitive variables) are each capped at 900 KiB and their combination at
// 950 KiB, mirroring the manifest renderer's budgets.
const (
	frozenConfigMapBudget = 900 << 10
	frozenSecretBudget    = 900 << 10
	frozenCombinedBudget  = 950 << 10
	// Matches application_releases_encrypted_resolved_env_check.
	frozenCiphertextMin = 48
	frozenCiphertextMax = 1400000
)

// SharedVarResolver is the narrow interface runtimeconfig needs from the
// sharedvar domain to merge shared variables into a freeze.
type SharedVarResolver interface {
	ResolveForDeploymentSlot(tx *gorm.DB, opts sharedvar.ResolveOptions) (sharedvar.ResolvedEnv, error)
}

// WithSharedVariables attaches the sharedvar service used by ResolveAndFreeze
// to merge the 5 shared layers and cross-application references into the
// frozen snapshot. Without it, freezes still capture the application slot's
// own confirmed variables.
func (s *Service) WithSharedVariables(resolver SharedVarResolver) *Service {
	s.sharedVars = resolver
	return s
}

// releaseRecord is the runtimeconfig-side projection of application_releases
// used to verify coordinates and store/read the frozen snapshot.
type releaseRecord struct {
	ID                    string  `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID           string  `gorm:"column:workspace_id"`
	ApplicationID         string  `gorm:"column:application_id"`
	EnvironmentID         string  `gorm:"column:environment_id"`
	DeploymentID          string  `gorm:"column:deployment_id"`
	DeploymentName        string  `gorm:"column:deployment_name"`
	RuntimeConfigRevision int64   `gorm:"column:runtime_config_revision"`
	Domains               []byte  `gorm:"column:domains;type:jsonb"`
	EncryptedResolvedEnv  *string `gorm:"column:encrypted_resolved_env"`
	ResolvedEnvRefs       []byte  `gorm:"column:resolved_env_refs;type:jsonb"`
}

func releaseDomainsFromJSON(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var domains []string
	if err := json.Unmarshal(raw, &domains); err != nil {
		return nil
	}
	return domains
}

func (releaseRecord) TableName() string { return "application_releases" }

// frozenPayload is the encrypted resolved-env snapshot format (version 1).
type frozenPayload struct {
	Version int                  `json:"version"`
	Vars    map[string]frozenVar `json:"vars"`
}

type frozenVar struct {
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
}

func marshalFrozenPayload(vars map[string]string, sensitive map[string]bool) []byte {
	payload := frozenPayload{Version: 1, Vars: make(map[string]frozenVar, len(vars))}
	for name, value := range vars {
		payload.Vars[name] = frozenVar{Value: value, Sensitive: sensitive[name]}
	}
	data, _ := json.Marshal(payload)
	return data
}

func unmarshalFrozenPayload(data []byte) (map[string]string, map[string]bool, error) {
	var payload frozenPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, nil, err
	}
	if payload.Version != 1 {
		return nil, nil, fmt.Errorf("冻结变量快照版本无效: %d", payload.Version)
	}
	values := make(map[string]string, len(payload.Vars))
	sensitive := make(map[string]bool, len(payload.Vars))
	for name, value := range payload.Vars {
		values[name] = value.Value
		sensitive[name] = value.Sensitive
	}
	return values, sensitive, nil
}

// checkFrozenCiphertext enforces the release snapshot column bound.
func checkFrozenCiphertext(size int) error {
	if size < frozenCiphertextMin || size > frozenCiphertextMax {
		return invalid("冻结变量快照超过数据库限制")
	}
	return nil
}

// checkFrozenBudgets preflights the Kubernetes payload budgets before any
// database write: ConfigMap and Secret payloads are bounded separately and
// their combination as a whole.
func checkFrozenBudgets(vars map[string]string, sensitive map[string]bool) error {
	configBytes, secretBytes := 0, 0
	for name, value := range vars {
		if sensitive[name] {
			secretBytes += len(name) + len(value)
		} else {
			configBytes += len(name) + len(value)
		}
	}
	if configBytes > frozenConfigMapBudget {
		return invalid("非敏感变量总量超过 900KiB 预算")
	}
	if secretBytes > frozenSecretBudget {
		return invalid("敏感变量总量超过 900KiB 预算")
	}
	if configBytes+secretBytes > frozenCombinedBudget {
		return invalid("变量总量超过 950KiB 预算")
	}
	return nil
}

// SlotVariables adapts the latest CONFIRMED revision of one application slot
// to the sharedvar application layer (plaintext with per-key sensitivity).
// Slots without a confirmed revision contribute no application variables.
func (s *Service) SlotVariables(tx *gorm.DB, workspaceID, applicationID, envID, deploymentName string) (sharedvar.SlotVariables, error) {
	value, spec, err := latest(tx, workspaceID, applicationID, envID, deploymentName)
	if err != nil {
		return sharedvar.SlotVariables{}, err
	}
	result := sharedvar.SlotVariables{Values: map[string]string{}, Sensitive: map[string]bool{}}
	if value.ID == "" || !value.Confirmed {
		return result, nil
	}
	for _, v := range spec.Variables {
		plain := v.Value
		if v.Sensitive {
			data, err := s.box.Decrypt(v.Ciphertext, secretIdentity(workspaceID, applicationID, value.DeploymentID, "variable", v.Name, value.Revision))
			if err != nil {
				return result, err
			}
			plain = string(data)
			clear(data)
		}
		result.Values[v.Name] = plain
		result.Sensitive[v.Name] = v.Sensitive
	}
	return result, nil
}

// ResolveAndFreeze materializes the release's confirmed revision, merges the
// 5-layer shared variables plus cross-application references, enforces the
// Kubernetes payload budgets and stores the encrypted frozen snapshot plus
// its public provenance metadata on the release row — all inside the
// caller's transaction. Actor authorization for cross-application secret
// references is performed by the deployment acceptance path before calling.
func (s *Service) ResolveAndFreeze(tx *gorm.DB, releaseID string, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error) {
	return s.resolveAndFreeze(tx, nil, false, releaseID, workspaceID, applicationID, envID, deploymentSlug, revision)
}

// ResolveAndFreezeWithPrincipal freezes on behalf of an authorized actor:
// cross-application references resolving to sensitive values additionally
// require the principal to hold ConfigWrite + SecretWrite with the app:secret
// bearer scope on each referenced application. Internal/recovery callers
// without an actor use ResolveAndFreeze, whose caller transaction must have
// verified actor authorization upstream.
func (s *Service) ResolveAndFreezeWithPrincipal(tx *gorm.DB, p authorization.Principal, releaseID string, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error) {
	return s.resolveAndFreeze(tx, &p, true, releaseID, workspaceID, applicationID, envID, deploymentSlug, revision)
}

// PreviewResolvedReleaseEnv performs read-only resolution, cross-app secret
// authorization, and materialized/frozen budget validation without writing any
// database rows.
func (s *Service) PreviewResolvedReleaseEnv(tx *gorm.DB, p authorization.Principal, workspaceID, applicationID, envID, deploymentSlug string, revision int64, domains []string) (runtimeconfig.Materialized, error) {
	slot, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	resolvedEnvID, err := resolveEnvironmentID(tx, envID)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	materialized, _, _, _, plain, err := s.resolveAndValidateMaterialized(tx, &p, true, workspaceID, applicationID, resolvedEnvID, slot, revision, domains)
	defer clear(plain)
	return materialized, err
}

// PreviewCopiedReleaseEnv performs read-only decryption and materialized
// validation for a rollback target snapshot with targetDomains, without
// writing any database rows.
func (s *Service) PreviewCopiedReleaseEnv(tx *gorm.DB, sourceReleaseID string, targetDomains []string) (runtimeconfig.Materialized, error) {
	n, err := strconv.ParseInt(sourceReleaseID, 10, 64)
	if !store.ValidID(sourceReleaseID) || err != nil || n <= 0 {
		return runtimeconfig.Materialized{}, invalid("发布 ID 无效")
	}
	var source releaseRecord
	if err := tx.Take(&source, "id = ?", sourceReleaseID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return runtimeconfig.Materialized{}, authorization.ErrNotFound
		}
		return runtimeconfig.Materialized{}, err
	}
	if source.EncryptedResolvedEnv == nil || *source.EncryptedResolvedEnv == "" {
		return runtimeconfig.Materialized{}, ErrMissingFrozenEnvSnapshot
	}
	plain, err := s.box.DecryptField(*source.EncryptedResolvedEnv, releaseResolvedEnvIdentity(n))
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	defer clear(plain)
	materialized, err := s.readFrozenReleaseRecord(tx, source, plain)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	if len(targetDomains) > 0 {
		materialized.View.Domains = slices.Clone(targetDomains)
	} else if domains := releaseDomainsFromJSON(source.Domains); len(domains) > 0 {
		materialized.View.Domains = domains
	}
	if err := runtimeconfig.ValidateMaterialized(materialized); err != nil {
		return runtimeconfig.Materialized{}, invalid(err.Error())
	}
	cipherLen, err := s.box.EncryptedFieldLen(len(plain))
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	if err := checkFrozenCiphertext(cipherLen); err != nil {
		return runtimeconfig.Materialized{}, err
	}
	return materialized, nil
}

func (s *Service) resolveAndValidateMaterialized(tx *gorm.DB, principal *authorization.Principal, requireTargetSecretWrite bool, workspaceID, applicationID, resolvedEnvID, slot string, revision int64, domains []string) (runtimeconfig.Materialized, map[string]string, map[string]bool, []sharedvar.EnvRef, []byte, error) {
	materialized, err := s.MaterializeForDeploymentSlot(tx, workspaceID, applicationID, resolvedEnvID, slot, revision)
	if err != nil {
		return runtimeconfig.Materialized{}, nil, nil, nil, nil, err
	}
	vars := materialized.Variables
	if vars == nil {
		vars = map[string]string{}
	}
	sensitive := make(map[string]bool, len(materialized.View.Variables))
	for _, v := range materialized.View.Variables {
		sensitive[v.Name] = v.Sensitive
	}
	envRefs := make([]sharedvar.EnvRef, 0, len(vars))
	if s.sharedVars != nil {
		resolved, err := s.sharedVars.ResolveForDeploymentSlot(tx, sharedvar.ResolveOptions{
			WorkspaceID: workspaceID, ApplicationID: applicationID, EnvironmentID: resolvedEnvID,
			DeploymentName: slot, AppVariables: vars, AppSensitive: sensitive,
			Principal: principal, RequireTargetSecretWrite: requireTargetSecretWrite,
		})
		if err != nil {
			return runtimeconfig.Materialized{}, nil, nil, nil, nil, err
		}
		// Freeze fails closed on unresolved references: the release must be
		// exactly reproducible from its snapshot.
		if len(resolved.Errors) > 0 {
			return runtimeconfig.Materialized{}, nil, nil, nil, nil, invalid("共享变量解析失败: " + strings.Join(resolved.Errors, "; "))
		}
		if resolved.Variables == nil {
			resolved.Variables = map[string]string{}
		}
		vars = resolved.Variables
		sensitive = resolved.Sensitive
		envRefs = resolved.EnvRefs
	}
	if sensitive == nil {
		sensitive = map[string]bool{}
	}

	// Synchronize the internal plaintext map and the public view so every
	// key appears in View.Variables with its effective sensitivity.
	materialized.Variables = vars
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	slices.Sort(names)
	viewVars := make([]runtimeconfig.Variable, 0, len(names))
	for _, name := range names {
		item := runtimeconfig.Variable{Name: name, Sensitive: sensitive[name], Configured: true}
		if !sensitive[name] {
			item.Value = vars[name]
		}
		viewVars = append(viewVars, item)
	}
	materialized.View.Variables = viewVars
	if len(domains) > 0 {
		materialized.View.Domains = slices.Clone(domains)
	}
	if err := runtimeconfig.ValidateMaterialized(materialized); err != nil {
		return runtimeconfig.Materialized{}, nil, nil, nil, nil, invalid(err.Error())
	}
	if err := checkFrozenBudgets(vars, sensitive); err != nil {
		return runtimeconfig.Materialized{}, nil, nil, nil, nil, err
	}
	plain := marshalFrozenPayload(vars, sensitive)
	cipherLen, err := s.box.EncryptedFieldLen(len(plain))
	if err != nil {
		clear(plain)
		return runtimeconfig.Materialized{}, nil, nil, nil, nil, err
	}
	if err := checkFrozenCiphertext(cipherLen); err != nil {
		clear(plain)
		return runtimeconfig.Materialized{}, nil, nil, nil, nil, err
	}
	return materialized, vars, sensitive, envRefs, plain, nil
}

func (s *Service) resolveAndFreeze(tx *gorm.DB, principal *authorization.Principal, requireTargetSecretWrite bool, releaseID string, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error) {
	if !store.ValidID(releaseID) {
		return runtimeconfig.Materialized{}, invalid("发布 ID 无效")
	}
	releaseIDInt64, err := strconv.ParseInt(releaseID, 10, 64)
	if err != nil || releaseIDInt64 <= 0 {
		return runtimeconfig.Materialized{}, invalid("发布 ID 无效")
	}
	slot, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	resolvedEnvID, err := resolveEnvironmentID(tx, envID)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	slotRecord, err := inventory.ResolveDeployment(tx, workspaceID, applicationID, resolvedEnvID, slot, false)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	// The snapshot may only be frozen onto the release row it belongs to:
	// coordinates must match exactly (forged freezes are rejected).
	var release releaseRecord
	if err := tx.Take(&release, "id = ?", releaseID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return runtimeconfig.Materialized{}, authorization.ErrNotFound
		}
		return runtimeconfig.Materialized{}, err
	}
	if release.WorkspaceID != workspaceID || release.ApplicationID != applicationID ||
		release.DeploymentID != slotRecord.ID || release.RuntimeConfigRevision != revision {
		return runtimeconfig.Materialized{}, fmt.Errorf("%w: 发布坐标与冻结请求不符", authorization.ErrConflict)
	}

	materialized, vars, sensitive, envRefs, plain, err := s.resolveAndValidateMaterialized(tx, principal, requireTargetSecretWrite, workspaceID, applicationID, resolvedEnvID, slot, revision, releaseDomainsFromJSON(release.Domains))
	defer clear(plain)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	// Public provenance metadata (never carries values): with the sharedvar
	// resolver attached it lists every contributing scope; a standalone
	// freeze records the application layer only.
	if envRefs == nil {
		envRefs = []sharedvar.EnvRef{}
	}
	if s.sharedVars == nil {
		envRefs = envRefs[:0]
		names := make([]string, 0, len(vars))
		for name := range vars {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			envRefs = append(envRefs, sharedvar.EnvRef{
				Name: name, SourceScope: "APPLICATION", SourceEnvironmentID: "0",
				Sensitive: sensitive[name],
			})
		}
	}
	refsJSON := mustRefsJSON(envRefs)
	ciphertext, err := s.box.EncryptField(plain, releaseResolvedEnvIdentity(releaseIDInt64))
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	if err := checkFrozenCiphertext(len(ciphertext)); err != nil {
		return runtimeconfig.Materialized{}, err
	}
	updates := map[string]any{"encrypted_resolved_env": ciphertext, "resolved_env_refs": refsJSON}
	result := tx.Model(&releaseRecord{}).Where("id = ?", releaseID).Updates(updates)
	if result.Error != nil {
		return runtimeconfig.Materialized{}, result.Error
	}
	if result.RowsAffected != 1 {
		return runtimeconfig.Materialized{}, authorization.ErrConflict
	}

	return materialized, nil
}

// CopyFrozenReleaseEnv copies the exact encrypted payload to another release identity.
func (s *Service) CopyFrozenReleaseEnv(tx *gorm.DB, sourceReleaseID, targetReleaseID string) error {
	ids := []string{sourceReleaseID, targetReleaseID}
	parsed := make([]int64, 2)
	rows := make([]releaseRecord, 2)
	for i, id := range ids {
		n, err := strconv.ParseInt(id, 10, 64)
		if !store.ValidID(id) || err != nil || n <= 0 {
			return invalid("发布 ID 无效")
		}
		parsed[i] = n
		if err := tx.Take(&rows[i], "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
	}
	source, target := rows[0], rows[1]
	if source.WorkspaceID != target.WorkspaceID || source.ApplicationID != target.ApplicationID || source.DeploymentID != target.DeploymentID {
		return authorization.ErrConflict
	}
	if source.EncryptedResolvedEnv == nil || *source.EncryptedResolvedEnv == "" {
		return ErrMissingFrozenEnvSnapshot
	}
	plain, err := s.box.DecryptField(*source.EncryptedResolvedEnv, releaseResolvedEnvIdentity(parsed[0]))
	if err != nil {
		return err
	}
	defer clear(plain)
	materialized, err := s.readFrozenReleaseRecord(tx, source, plain)
	if err != nil {
		return err
	}
	if domains := releaseDomainsFromJSON(target.Domains); len(domains) > 0 {
		materialized.View.Domains = domains
	} else if domains := releaseDomainsFromJSON(source.Domains); len(domains) > 0 {
		materialized.View.Domains = domains
	}
	if err := runtimeconfig.ValidateMaterialized(materialized); err != nil {
		return invalid(err.Error())
	}
	cipherLen, err := s.box.EncryptedFieldLen(len(plain))
	if err != nil {
		return err
	}
	if err := checkFrozenCiphertext(cipherLen); err != nil {
		return err
	}
	ciphertext, err := s.box.EncryptField(plain, releaseResolvedEnvIdentity(parsed[1]))
	if err != nil {
		return err
	}
	if err := checkFrozenCiphertext(len(ciphertext)); err != nil {
		return err
	}
	result := tx.Model(&releaseRecord{}).Where("id = ?", targetReleaseID).Updates(map[string]any{"encrypted_resolved_env": ciphertext, "resolved_env_refs": source.ResolvedEnvRefs})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return authorization.ErrConflict
	}
	return nil
}

// ReadFrozenReleaseEnv restores the frozen resolved environment of one
// release: the snapshot decrypts with the release-bound identity, the view
// and files reload from the release's runtime config revision, and the
// frozen variables overlay the view with their effective sensitivity.
// Missing snapshots fail closed — never fall back to live resolution.
func (s *Service) ReadFrozenReleaseEnv(tx *gorm.DB, releaseID int64) (runtimeconfig.Materialized, error) {
	if releaseID <= 0 {
		return runtimeconfig.Materialized{}, fmt.Errorf("%w: 发布 ID 无效", authorization.ErrInvalid)
	}
	var release releaseRecord
	if err := tx.Take(&release, "id = ?", strconv.FormatInt(releaseID, 10)).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return runtimeconfig.Materialized{}, authorization.ErrNotFound
		}
		return runtimeconfig.Materialized{}, err
	}
	if release.EncryptedResolvedEnv == nil || *release.EncryptedResolvedEnv == "" {
		return runtimeconfig.Materialized{}, ErrMissingFrozenEnvSnapshot
	}
	plain, err := s.box.DecryptField(*release.EncryptedResolvedEnv, releaseResolvedEnvIdentity(releaseID))
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	defer clear(plain)
	return s.readFrozenReleaseRecord(tx, release, plain)
}

func (s *Service) readFrozenReleaseRecord(tx *gorm.DB, release releaseRecord, plain []byte) (runtimeconfig.Materialized, error) {
	vars, sensitive, err := unmarshalFrozenPayload(plain)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	var value record
	err = tx.Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND revision = ?",
		release.WorkspaceID, release.ApplicationID, release.DeploymentID, release.RuntimeConfigRevision).Take(&value).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return runtimeconfig.Materialized{}, authorization.ErrNotFound
		}
		return runtimeconfig.Materialized{}, err
	}
	var spec storedSpec
	if err := json.Unmarshal(value.Spec, &spec); err != nil {
		return runtimeconfig.Materialized{}, errors.New("运行配置持久化格式无效")
	}
	materialized := runtimeconfig.Materialized{View: asView(value, spec), Variables: vars, Files: make(map[string]string, len(spec.Files))}
	for _, f := range spec.Files {
		filePlain := f.Value
		if f.Sensitive {
			data, err := s.box.Decrypt(f.Ciphertext, secretIdentity(release.WorkspaceID, release.ApplicationID, value.DeploymentID, "file", f.Name, value.Revision))
			if err != nil {
				return runtimeconfig.Materialized{}, err
			}
			filePlain = string(data)
			clear(data)
		}
		materialized.Files[f.Name] = filePlain
	}
	// Synchronized view: every frozen key appears with its effective
	// sensitivity; sensitive values stay blank in the view.
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	slices.Sort(names)
	viewVars := make([]runtimeconfig.Variable, 0, len(names))
	for _, name := range names {
		item := runtimeconfig.Variable{Name: name, Sensitive: sensitive[name], Configured: true}
		if !sensitive[name] {
			item.Value = vars[name]
		}
		viewVars = append(viewVars, item)
	}
	materialized.View.Variables = viewVars
	return materialized, nil
}

// mustRefsJSON marshals the provenance refs; the in-memory shape cannot fail.
func mustRefsJSON(refs []sharedvar.EnvRef) []byte {
	if refs == nil {
		refs = []sharedvar.EnvRef{}
	}
	data, err := json.Marshal(refs)
	if err != nil {
		return []byte("[]")
	}
	return data
}

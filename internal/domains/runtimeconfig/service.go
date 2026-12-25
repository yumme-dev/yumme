package runtimeconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }

type record struct {
	ID             string    `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID    string    `gorm:"column:workspace_id"`
	ApplicationID  string    `gorm:"column:application_id"`
	EnvironmentID  string    `gorm:"column:environment_id;default:0"`
	DeploymentName string    `gorm:"column:deployment_name;default:default"`
	Revision       int64     `gorm:"column:revision"`
	Confirmed      bool      `gorm:"column:confirmed"`
	Spec           []byte    `gorm:"column:spec;type:jsonb"`
	CreatedBy      string    `gorm:"column:created_by;default:null"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (record) TableName() string { return "runtime_config_revisions" }

type secretValue struct {
	Name       string `json:"name"`
	Value      string `json:"value,omitempty"`
	Sensitive  bool   `json:"sensitive"`
	Ciphertext []byte `json:"ciphertext,omitempty"`
}
type storedSpec struct {
	Type      string                 `json:"type"`
	Port      int32                  `json:"port"`
	Probe     runtimeconfig.Probe    `json:"probe"`
	Command   []string               `json:"command"`
	Args      []string               `json:"args"`
	Variables []secretValue          `json:"variables"`
	Files     []secretValue          `json:"files"`
	Volumes   []runtimeconfig.Volume `json:"volumes"`
	Domains   []string               `json:"domains"`
	// ExtraPorts are additional internal ClusterIP TCP ports on the same
	// Service (dual-port middleware); they never create public Ingress.
	ExtraPorts []runtimeconfig.ExtraPort `json:"extraPorts,omitempty"`
	Resources  runtimeconfig.Resources   `json:"resources"`
	Replicas   int32                     `json:"replicas,omitempty"`
}

type Service struct {
	db     *gorm.DB
	access *authorization.Access
	box    *security.SecretBox
}

func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox) *Service {
	return &Service{db: db, access: access, box: box}
}

// normalizeDeployment resolves a blank deployment slug to the built-in
// default deployment and validates the result; invalid slugs fail closed.
func normalizeDeployment(slug string) (string, error) {
	normalized := naming.NormalizeDeploymentSlug(slug)
	if !naming.ValidDeploymentSlug(normalized) {
		return "", invalid("部署标识无效")
	}
	return normalized, nil
}

func suggested(workspaceID, applicationID, deploymentName string) runtimeconfig.View {
	input := runtimeconfig.DefaultInput()
	return runtimeconfig.View{WorkspaceID: workspaceID, ApplicationID: applicationID, DeploymentName: naming.NormalizeDeploymentSlug(deploymentName), Type: input.Type, Port: input.Port, Probe: input.Probe, Resources: input.Resources, Replicas: input.Replicas, Variables: []runtimeconfig.Variable{}, Files: []runtimeconfig.ConfigFile{}, Volumes: []runtimeconfig.Volume{}, Domains: []string{}, ExtraPorts: []runtimeconfig.ExtraPort{}, Command: []string{}, Args: []string{}}
}

// resolveEnvironmentID resolves an environment identifier (numeric ID or slug)
// against the environments table. An empty string or "0" resolves the built-in
// default environment, falling back to "0" when no environment row exists yet.
func resolveEnvironmentID(tx *gorm.DB, envIDOrSlug string) (string, error) {
	envIDOrSlug = strings.TrimSpace(envIDOrSlug)
	var row struct {
		ID string `gorm:"column:id"`
	}
	if envIDOrSlug == "" || envIDOrSlug == "0" {
		err := tx.Table("environments").Select("id").Where("is_default = ?", true).Limit(1).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "0", nil
		}
		if err != nil {
			return "", err
		}
		return row.ID, nil
	}
	query := tx.Table("environments").Select("id")
	if store.ValidID(envIDOrSlug) {
		query = query.Where("id = ?", envIDOrSlug)
	} else {
		query = query.Where("slug = ?", envIDOrSlug)
	}
	err := query.Limit(1).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", authorization.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return row.ID, nil
}

func latest(tx *gorm.DB, workspaceID, applicationID, envID, deploymentName string) (record, storedSpec, error) {
	var value record
	var spec storedSpec
	err := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, envID, deploymentName).Order("revision DESC").First(&value).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return record{}, spec, nil
	}
	if err != nil {
		return value, spec, err
	}
	if err := json.Unmarshal(value.Spec, &spec); err != nil {
		return value, spec, errors.New("运行配置持久化格式无效")
	}
	return value, spec, nil
}

func asView(value record, spec storedSpec) runtimeconfig.View {
	result := runtimeconfig.View{WorkspaceID: value.WorkspaceID, ApplicationID: value.ApplicationID, DeploymentName: naming.NormalizeDeploymentSlug(value.DeploymentName), Revision: value.Revision, Confirmed: value.Confirmed, Type: spec.Type, Port: spec.Port, Probe: spec.Probe, Command: spec.Command, Args: spec.Args, Resources: spec.Resources, Replicas: runtimeconfig.EffectiveReplicas(spec.Replicas), Domains: spec.Domains, ExtraPorts: spec.ExtraPorts, Volumes: spec.Volumes, CreatedAt: value.CreatedAt, Variables: make([]runtimeconfig.Variable, 0, len(spec.Variables)), Files: make([]runtimeconfig.ConfigFile, 0, len(spec.Files))}
	for _, v := range spec.Variables {
		plain := v.Value
		if v.Sensitive {
			plain = ""
		}
		result.Variables = append(result.Variables, runtimeconfig.Variable{Name: v.Name, Value: plain, Sensitive: v.Sensitive, Configured: true})
	}
	for _, f := range spec.Files {
		plain := f.Value
		if f.Sensitive {
			plain = ""
		}
		result.Files = append(result.Files, runtimeconfig.ConfigFile{Path: f.Name, Content: plain, Sensitive: f.Sensitive, Configured: true})
	}
	return result
}

func (s *Service) Get(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) (runtimeconfig.View, error) {
	view, _, err := s.GetForEnv(ctx, p, workspaceID, applicationID, "")
	return view, err
}

// GetForEnv returns the latest runtime config view for the specified
// environment (or the default environment when envIDOrSlug is empty) and the
// built-in default deployment slot, along with the resolved environment ID.
func (s *Service) GetForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) (runtimeconfig.View, string, error) {
	return s.GetForSlot(ctx, p, workspaceID, applicationID, envIDOrSlug, naming.DefaultDeploymentSlug)
}

// GetForSlot returns the latest runtime config view for one deployment slot
// (environment by ID or slug, deployment slug; blanks resolve to the built-in
// defaults) along with the resolved environment ID.
func (s *Service) GetForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string) (runtimeconfig.View, string, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.View{}, "", err
	}
	var result runtimeconfig.View
	var resolvedEnvID string
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		resolvedEnvID = envID
		value, spec, err := latest(tx, workspaceID, applicationID, envID, deploymentSlug)
		if err != nil {
			return err
		}
		if value.ID == "" {
			result = suggested(workspaceID, applicationID, deploymentSlug)
		} else {
			result = asView(value, spec)
		}
		return nil
	})
	return result, resolvedEnvID, err
}

func (s *Service) GetRevision(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, revision int64) (runtimeconfig.View, error) {
	view, _, err := s.GetRevisionForEnv(ctx, p, workspaceID, applicationID, "", revision)
	return view, err
}

// GetRevisionForEnv returns a specific runtime config revision for the
// specified environment and the built-in default deployment slot along with
// the resolved environment ID.
func (s *Service) GetRevisionForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, revision int64) (runtimeconfig.View, string, error) {
	return s.GetRevisionForSlot(ctx, p, workspaceID, applicationID, envIDOrSlug, naming.DefaultDeploymentSlug, revision)
}

// GetRevisionForSlot returns a specific runtime config revision for one
// deployment slot along with the resolved environment ID.
func (s *Service) GetRevisionForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, revision int64) (runtimeconfig.View, string, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.View{}, "", err
	}
	var result runtimeconfig.View
	var resolvedEnvID string
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		resolvedEnvID = envID
		value, spec, err := readRevision(tx, workspaceID, applicationID, envID, deploymentSlug, revision)
		if err != nil {
			return err
		}
		result = asView(value, spec)
		return nil
	})
	return result, resolvedEnvID, err
}

func readRevision(tx *gorm.DB, workspaceID, applicationID, envID, deploymentName string, revision int64) (record, storedSpec, error) {
	var value record
	var spec storedSpec
	if err := tx.First(&value, "workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ? AND revision = ?", workspaceID, applicationID, envID, deploymentName, revision).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return value, spec, authorization.ErrNotFound
		}
		return value, spec, err
	}
	if err := json.Unmarshal(value.Spec, &spec); err != nil {
		return value, spec, errors.New("运行配置持久化格式无效")
	}
	return value, spec, nil
}

// LatestRevision returns the application's latest runtime config revision and
// confirmation state for the default environment.
func (s *Service) LatestRevision(tx *gorm.DB, workspaceID, applicationID string) (int64, bool, error) {
	return s.LatestRevisionForEnv(tx, workspaceID, applicationID, "")
}

// LatestRevisionForEnv returns the application's latest runtime config revision
// and confirmation state for the specified environment's default deployment
// slot (0, false, nil when no revision exists yet). Callers provide their own
// transaction and serialization.
func (s *Service) LatestRevisionForEnv(tx *gorm.DB, workspaceID, applicationID, envID string) (int64, bool, error) {
	return s.LatestRevisionForSlot(tx, workspaceID, applicationID, envID, naming.DefaultDeploymentSlug)
}

// LatestRevisionForSlot returns the latest runtime config revision and
// confirmation state for one deployment slot (0, false, nil when no revision
// exists yet). Callers provide their own transaction and serialization.
func (s *Service) LatestRevisionForSlot(tx *gorm.DB, workspaceID, applicationID, envID, deploymentSlug string) (int64, bool, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return 0, false, err
	}
	resolvedEnvID, err := resolveEnvironmentID(tx, envID)
	if err != nil {
		return 0, false, err
	}
	value, _, err := latest(tx, workspaceID, applicationID, resolvedEnvID, deploymentSlug)
	if err != nil {
		return 0, false, err
	}
	return value.Revision, value.Confirmed, nil
}

func (s *Service) Save(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input runtimeconfig.Input) (runtimeconfig.View, error) {
	view, _, err := s.SaveForEnv(ctx, p, workspaceID, applicationID, "", input)
	return view, err
}

// SaveForEnv validates and persists a new immutable runtime config revision in
// the specified environment's default deployment slot, returning the public
// view and resolved environment ID.
func (s *Service) SaveForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, input runtimeconfig.Input) (runtimeconfig.View, string, error) {
	return s.SaveForSlot(ctx, p, workspaceID, applicationID, envIDOrSlug, naming.DefaultDeploymentSlug, input)
}

// SaveForSlot validates and persists a new immutable runtime config revision
// in one deployment slot, returning the public view and resolved environment
// ID.
func (s *Service) SaveForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, input runtimeconfig.Input) (runtimeconfig.View, string, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.View{}, "", err
	}
	input, err = runtimeconfig.Validate(input)
	if err != nil {
		return runtimeconfig.View{}, "", invalid(err.Error())
	}
	return s.save(ctx, p, workspaceID, applicationID, envIDOrSlug, deploymentSlug, input, 0)
}

func (s *Service) RestoreRevision(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, sourceRevision, expectedRevision int64, idempotencyKey string) (runtimeconfig.View, error) {
	view, _, err := s.RestoreRevisionForEnv(ctx, p, workspaceID, applicationID, "", sourceRevision, expectedRevision, idempotencyKey)
	return view, err
}

// RestoreRevisionForEnv creates a new revision in the specified environment's
// default deployment slot by copying an older revision from that same slot,
// returning the public view and resolved environment ID.
func (s *Service) RestoreRevisionForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, sourceRevision, expectedRevision int64, idempotencyKey string) (runtimeconfig.View, string, error) {
	return s.RestoreRevisionForSlot(ctx, p, workspaceID, applicationID, envIDOrSlug, naming.DefaultDeploymentSlug, sourceRevision, expectedRevision, idempotencyKey)
}

// RestoreRevisionForSlot creates a new revision in one deployment slot by
// copying an older revision from that same slot, returning the public view and
// resolved environment ID.
func (s *Service) RestoreRevisionForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, sourceRevision, expectedRevision int64, idempotencyKey string) (runtimeconfig.View, string, error) {
	if sourceRevision < 1 || sourceRevision >= expectedRevision || idempotencyKey == "" {
		return runtimeconfig.View{}, "", authorization.ErrInvalid
	}
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.View{}, "", err
	}
	return s.save(ctx, p, workspaceID, applicationID, envIDOrSlug, deploymentSlug, runtimeconfig.Input{ExpectedRevision: expectedRevision, IdempotencyKey: idempotencyKey}, sourceRevision)
}

func (s *Service) save(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, input runtimeconfig.Input, sourceRevision int64) (runtimeconfig.View, string, error) {
	if input.IdempotencyKey != "" && (len(input.IdempotencyKey) > 128 || input.IdempotencyKey != strings.TrimSpace(input.IdempotencyKey) || !utf8.ValidString(input.IdempotencyKey) || strings.ContainsAny(input.IdempotencyKey, "\x00\r\n")) {
		return runtimeconfig.View{}, "", invalid("幂等键无效")
	}
	payload, _ := json.Marshal(input)
	auditAction := "application.config.save"
	if sourceRevision != 0 {
		payload, _ = json.Marshal([]int64{sourceRevision, input.ExpectedRevision})
		auditAction = "application.config.restore"
	}
	sum := sha256.Sum256(payload)
	fingerprint := hex.EncodeToString(sum[:])
	var result runtimeconfig.View
	var resolvedEnvID string
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigWrite); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		resolvedEnvID = envID
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&app, "id = ? AND workspace_id = ?", applicationID, workspaceID).Error; err != nil {
			return err
		}
		action := "runtime.config.save:" + applicationID + ":" + envID + ":" + deploymentSlug
		if sourceRevision != 0 {
			action = "runtime.config.restore:" + applicationID + ":" + envID + ":" + deploymentSlug
		}
		// Unified idempotency_keys: the same payload replays the stored
		// revision, a different payload under the same key is a conflict.
		if input.IdempotencyKey != "" {
			resultID, found, err := store.LookupIdempotencyKey(tx, workspaceID, current.UserID, action, input.IdempotencyKey, fingerprint)
			if err != nil {
				if errors.Is(err, store.ErrIdempotencyConflict) {
					return authorization.ErrConflict
				}
				return err
			}
			if found {
				var saved record
				if err := tx.First(&saved, "id = ? AND workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", resultID, workspaceID, applicationID, envID, deploymentSlug).Error; err != nil {
					return err
				}
				var savedSpec storedSpec
				if err := json.Unmarshal(saved.Spec, &savedSpec); err != nil {
					return err
				}
				result = asView(saved, savedSpec)
				return nil
			}
		}
		previous, oldSpec, err := latest(tx, workspaceID, applicationID, envID, deploymentSlug)
		if err != nil {
			return err
		}
		if previous.Revision != input.ExpectedRevision {
			return fmt.Errorf("%w: 运行配置已被其他操作更新", authorization.ErrConflict)
		}
		// Runtime type immutability after first successful deployment is verified by the deployment domain under the same application lock.
		revision := previous.Revision + 1
		spec := storedSpec{Type: input.Type, Port: input.Port, Probe: input.Probe, Command: input.Command, Args: input.Args, Resources: input.Resources, Replicas: runtimeconfig.EffectiveReplicas(input.Replicas), Domains: input.Domains, ExtraPorts: input.ExtraPorts, Volumes: input.Volumes}
		for _, variable := range input.Variables {
			value, err := s.prepareSecret(workspaceID, applicationID, deploymentSlug, "variable", variable.Name, revision, previous.Revision, variable.Value, variable.Sensitive, variable.KeepExisting, oldSpec.Variables)
			if err != nil {
				return err
			}
			spec.Variables = append(spec.Variables, value)
		}
		for _, file := range input.Files {
			value, err := s.prepareSecret(workspaceID, applicationID, deploymentSlug, "file", file.Path, revision, previous.Revision, file.Content, file.Sensitive, file.KeepExisting, oldSpec.Files)
			if err != nil {
				return err
			}
			spec.Files = append(spec.Files, value)
		}
		if sourceRevision != 0 {
			base, baseSpec, err := readRevision(tx, workspaceID, applicationID, envID, deploymentSlug, sourceRevision)
			if err != nil {
				return err
			}
			spec = baseSpec
			input.Confirmed = base.Confirmed
			// Restored revisions keep the frozen replica count: omitted (0)
			// normalizes to the default, and an out-of-range legacy value fails
			// closed instead of propagating into a new revision.
			spec.Replicas = runtimeconfig.EffectiveReplicas(baseSpec.Replicas)
			if spec.Replicas < runtimeconfig.MinReplicas || spec.Replicas > runtimeconfig.MaxReplicas {
				return invalid("副本数必须为1～16")
			}
			if err := s.reencrypt(workspaceID, applicationID, "variable", deploymentSlug, deploymentSlug, sourceRevision, revision, spec.Variables); err != nil {
				return err
			}
			if err := s.reencrypt(workspaceID, applicationID, "file", deploymentSlug, deploymentSlug, sourceRevision, revision, spec.Files); err != nil {
				return err
			}
		}
		// Validate total plaintext size after expanding KeepExisting entries.
		if err := s.validateFinalSize(workspaceID, applicationID, deploymentSlug, revision, spec); err != nil {
			return err
		}
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		value := record{WorkspaceID: workspaceID, ApplicationID: applicationID, EnvironmentID: envID, DeploymentName: deploymentSlug, Revision: revision, Confirmed: input.Confirmed, Spec: data, CreatedBy: current.UserID}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if input.IdempotencyKey != "" {
			if err := store.RecordIdempotencyKey(tx, workspaceID, current.UserID, action, input.IdempotencyKey, fingerprint, value.ID, store.DefaultIdempotencyTTL); err != nil {
				return err
			}
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, auditAction, "runtime_config", value.ID, &workspaceID, &applicationID, map[string]any{
			"revision":        revision,
			"deployment_name": deploymentSlug,
		}); err != nil {
			return err
		}
		result = asView(value, spec)
		return nil
	})
	return result, resolvedEnvID, err
}

// reencrypt 保持敏感值只在控制面内流转，并把密文身份从
// (fromDeployment, sourceRevision) 重新绑定到 (toDeployment, revision)；
// 两者不同时完成跨部署槽的 AAD 迁移。
func (s *Service) reencrypt(workspaceID, applicationID, kind, fromDeployment, toDeployment string, sourceRevision, revision int64, values []secretValue) error {
	for i, value := range values {
		if !value.Sensitive {
			continue
		}
		plain, err := s.box.Decrypt(value.Ciphertext, secretIdentity(workspaceID, applicationID, fromDeployment, kind, value.Name, sourceRevision))
		if err != nil {
			return err
		}
		values[i].Ciphertext, err = s.box.Encrypt(plain, secretIdentity(workspaceID, applicationID, toDeployment, kind, value.Name, revision))
		clear(plain)
		if err != nil {
			return err
		}
	}
	return nil
}

func secretIdentity(workspaceID, applicationID, deploymentName, kind, name string, revision int64) string {
	// 使用带长度语义的JSON数组，变量名或路径中的分隔符不能造成身份碰撞；
	// deploymentName 使不同部署槽的同名秘密拥有独立密文身份。
	data, _ := json.Marshal([]any{workspaceID, applicationID, deploymentName, kind, name, revision})
	return string(data)
}
func (s *Service) prepareSecret(workspaceID, applicationID, deploymentName, kind, name string, revision, oldRevision int64, value string, sensitive, keep bool, previous []secretValue) (secretValue, error) {
	result := secretValue{Name: name, Sensitive: sensitive}
	if keep {
		found := false
		for _, old := range previous {
			if old.Name == name && old.Sensitive {
				plain, err := s.box.Decrypt(old.Ciphertext, secretIdentity(workspaceID, applicationID, deploymentName, kind, name, oldRevision))
				if err != nil {
					return result, err
				}
				value = string(plain)
				clear(plain)
				found = true
				break
			}
		}
		if !found {
			return result, invalid("未找到可保留的旧敏感配置")
		}
	}
	if sensitive {
		encrypted, err := s.box.Encrypt([]byte(value), secretIdentity(workspaceID, applicationID, deploymentName, kind, name, revision))
		if err != nil {
			return result, err
		}
		result.Ciphertext = encrypted
	} else {
		result.Value = value
	}
	return result, nil
}

// MaterializeForDeployment materializes a frozen confirmed revision in the
// default environment's default deployment slot for internal dispatch only.
func (s *Service) MaterializeForDeployment(tx *gorm.DB, workspaceID, applicationID string, revision int64) (runtimeconfig.Materialized, error) {
	return s.MaterializeForDeploymentEnv(tx, workspaceID, applicationID, "", revision)
}

// MaterializeForDeploymentEnv materializes a frozen confirmed revision in the
// specified environment's default deployment slot for internal
// deployment/worker dispatch only. Secret AAD remains bound to
// (workspaceID, applicationID, deploymentName, kind, name, revision) so
// backfilling environment_id 0 -> default environment never breaks decryption.
func (s *Service) MaterializeForDeploymentEnv(tx *gorm.DB, workspaceID, applicationID, envID string, revision int64) (runtimeconfig.Materialized, error) {
	return s.MaterializeForDeploymentSlot(tx, workspaceID, applicationID, envID, naming.DefaultDeploymentSlug, revision)
}

// MaterializeForDeploymentSlot materializes a frozen confirmed revision of one
// deployment slot for internal deployment/worker dispatch only.
func (s *Service) MaterializeForDeploymentSlot(tx *gorm.DB, workspaceID, applicationID, envID, deploymentSlug string, revision int64) (runtimeconfig.Materialized, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	resolvedEnvID, err := resolveEnvironmentID(tx, envID)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	value, spec, err := readRevision(tx, workspaceID, applicationID, resolvedEnvID, deploymentSlug, revision)
	if err != nil {
		return runtimeconfig.Materialized{}, err
	}
	if !value.Confirmed {
		return runtimeconfig.Materialized{}, invalid("首次部署前必须确认运行配置")
	}
	result := runtimeconfig.Materialized{View: asView(value, spec), Variables: make(map[string]string), Files: make(map[string]string)}
	for _, v := range spec.Variables {
		plain := v.Value
		if v.Sensitive {
			data, err := s.box.Decrypt(v.Ciphertext, secretIdentity(workspaceID, applicationID, deploymentSlug, "variable", v.Name, revision))
			if err != nil {
				return runtimeconfig.Materialized{}, err
			}
			plain = string(data)
			clear(data)
		}
		result.Variables[v.Name] = plain
	}
	for _, f := range spec.Files {
		plain := f.Value
		if f.Sensitive {
			data, err := s.box.Decrypt(f.Ciphertext, secretIdentity(workspaceID, applicationID, deploymentSlug, "file", f.Name, revision))
			if err != nil {
				return runtimeconfig.Materialized{}, err
			}
			plain = string(data)
			clear(data)
		}
		result.Files[f.Name] = plain
	}
	return result, nil
}

// Summary is a read-only runtime config summary for BFF batch aggregation; it
// never carries variables, files, or secrets.
type Summary struct {
	Revision   int64
	Confirmed  bool
	Type       string
	Port       int32
	ExtraPorts []runtimeconfig.ExtraPort
}

// LatestSummaries returns the latest runtime config summary for each listed
// application in the default environment's default deployment slot using a
// single window query.
func (s *Service) LatestSummaries(ctx context.Context, workspaceID string, appIDs []string) (map[string]Summary, error) {
	return s.LatestSummariesForEnv(ctx, workspaceID, "", appIDs)
}

// LatestSummariesForEnv returns the latest runtime config summary for each
// listed application in the specified environment's default deployment slot
// using a single window query.
func (s *Service) LatestSummariesForEnv(ctx context.Context, workspaceID, envIDOrSlug string, appIDs []string) (map[string]Summary, error) {
	return s.LatestSummariesForSlot(ctx, workspaceID, envIDOrSlug, naming.DefaultDeploymentSlug, appIDs)
}

// LatestSummariesForSlot returns the latest runtime config summary for each
// listed application in one deployment slot using a single window query.
func (s *Service) LatestSummariesForSlot(ctx context.Context, workspaceID, envIDOrSlug, deploymentSlug string, appIDs []string) (map[string]Summary, error) {
	result := make(map[string]Summary, len(appIDs))
	if workspaceID == "" || len(appIDs) == 0 {
		return result, nil
	}
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	envID, err := resolveEnvironmentID(s.db.WithContext(ctx), envIDOrSlug)
	if err != nil {
		return nil, err
	}
	var rows []record
	// Standard SQL window function (PostgreSQL and MySQL 8.0+ compatible).
	err = s.db.WithContext(ctx).Raw(`
		SELECT id, workspace_id, application_id, environment_id, deployment_name, revision, confirmed, spec
		FROM (
			SELECT id, workspace_id, application_id, environment_id, deployment_name, revision, confirmed, spec,
			       ROW_NUMBER() OVER (PARTITION BY application_id ORDER BY revision DESC) AS rn
			FROM runtime_config_revisions
			WHERE workspace_id = ? AND environment_id = ? AND deployment_name = ? AND application_id IN ?
		) ranked
		WHERE rn = 1
	`, workspaceID, envID, deploymentSlug, appIDs).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var spec struct {
			Type       string                    `json:"type"`
			Port       int32                     `json:"port"`
			ExtraPorts []runtimeconfig.ExtraPort `json:"extraPorts"`
		}
		_ = json.Unmarshal(row.Spec, &spec)
		result[row.ApplicationID] = Summary{
			Revision:   row.Revision,
			Confirmed:  row.Confirmed,
			Type:       spec.Type,
			Port:       spec.Port,
			ExtraPorts: spec.ExtraPorts,
		}
	}
	return result, nil
}

// RevealLatestVariables decrypts the latest runtime config variables in the
// default environment's default deployment slot for an authorized writer and
// records an application.connection.reveal audit event.
func (s *Service) RevealLatestVariables(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) (runtimeconfig.View, map[string]string, error) {
	return s.RevealLatestVariablesForEnv(ctx, p, workspaceID, applicationID, "")
}

// RevealLatestVariablesForEnv decrypts the latest runtime config variables in
// the specified environment's default deployment slot for an authorized writer
// and records an application.connection.reveal audit event.
func (s *Service) RevealLatestVariablesForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) (runtimeconfig.View, map[string]string, error) {
	return s.RevealLatestVariablesForSlot(ctx, p, workspaceID, applicationID, envIDOrSlug, naming.DefaultDeploymentSlug)
}

// RevealLatestVariablesForSlot decrypts the latest runtime config variables of
// one deployment slot for an authorized writer and records an
// application.connection.reveal audit event.
func (s *Service) RevealLatestVariablesForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string) (runtimeconfig.View, map[string]string, error) {
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return runtimeconfig.View{}, nil, err
	}
	var result runtimeconfig.View
	var vars map[string]string
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigWrite); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		value, spec, err := latest(tx, workspaceID, applicationID, envID, deploymentSlug)
		if err != nil {
			return err
		}
		// An unconfigured application has no stored credentials to reveal.
		if value.ID == "" {
			return authorization.ErrNotFound
		}
		vars = make(map[string]string, len(spec.Variables))
		for _, v := range spec.Variables {
			plain := v.Value
			if v.Sensitive {
				data, err := s.box.Decrypt(v.Ciphertext, secretIdentity(workspaceID, applicationID, deploymentSlug, "variable", v.Name, value.Revision))
				if err != nil {
					return err
				}
				plain = string(data)
				clear(data)
			}
			vars[v.Name] = plain
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.connection.reveal", "application", applicationID, &workspaceID, &applicationID, map[string]any{
			"deployment_name": deploymentSlug,
		}); err != nil {
			return err
		}
		result = asView(value, spec)
		return nil
	})
	if err != nil {
		return runtimeconfig.View{}, nil, err
	}
	return result, vars, nil
}

// CloneLatestToDeployment copies the latest runtime config revision of
// fromDeployment in (workspaceID, applicationID, envID) into toDeployment
// as revision 1 (Confirmed=false, Domains cleared to prevent domain
// conflicts, sensitive variables/files decrypted from fromDeployment's AAD
// and re-encrypted under toDeployment's AAD). Returns (0, nil) when
// fromDeployment has no saved revision yet. Runs inside the caller's
// transaction (application.CreateDeployment provides the serialization).
func (s *Service) CloneLatestToDeployment(tx *gorm.DB, workspaceID, applicationID, envID, fromDeployment, toDeployment, actorID string) (int64, error) {
	from, err := normalizeDeployment(fromDeployment)
	if err != nil {
		return 0, err
	}
	to, err := normalizeDeployment(toDeployment)
	if err != nil {
		return 0, err
	}
	if from == to {
		return 0, authorization.ErrConflict
	}
	resolvedEnvID, err := resolveEnvironmentID(tx, envID)
	if err != nil {
		return 0, err
	}
	source, sourceSpec, err := latest(tx, workspaceID, applicationID, resolvedEnvID, from)
	if err != nil {
		return 0, err
	}
	if source.ID == "" {
		return 0, nil
	}
	target, _, err := latest(tx, workspaceID, applicationID, resolvedEnvID, to)
	if err != nil {
		return 0, err
	}
	if target.ID != "" {
		return 0, authorization.ErrConflict
	}
	// Deep-copy the mutable secret slices so re-encryption never touches the
	// source revision's in-memory spec; strip custom domains so the new
	// deployment cannot hijack or conflict with the source's domain claims.
	spec := sourceSpec
	spec.Domains = nil
	spec.Replicas = runtimeconfig.EffectiveReplicas(spec.Replicas)
	spec.Variables = slices.Clone(sourceSpec.Variables)
	spec.Files = slices.Clone(sourceSpec.Files)
	if err := s.reencrypt(workspaceID, applicationID, "variable", from, to, source.Revision, 1, spec.Variables); err != nil {
		return 0, err
	}
	if err := s.reencrypt(workspaceID, applicationID, "file", from, to, source.Revision, 1, spec.Files); err != nil {
		return 0, err
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return 0, err
	}
	value := record{WorkspaceID: workspaceID, ApplicationID: applicationID, EnvironmentID: resolvedEnvID, DeploymentName: to, Revision: 1, Confirmed: false, Spec: data, CreatedBy: actorID}
	if err := tx.Create(&value).Error; err != nil {
		return 0, err
	}
	return 1, nil
}

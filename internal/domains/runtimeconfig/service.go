package runtimeconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }

type record struct {
	ID            string `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string
	ApplicationID string
	Revision      int64
	Confirmed     bool
	Spec          []byte `gorm:"type:jsonb"`
	CreatedBy     string `gorm:"column:created_by;default:null"`
	CreatedAt     time.Time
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

func suggested(workspaceID, applicationID string) runtimeconfig.View {
	input := runtimeconfig.DefaultInput()
	return runtimeconfig.View{WorkspaceID: workspaceID, ApplicationID: applicationID, Type: input.Type, Port: input.Port, Probe: input.Probe, Resources: input.Resources, Replicas: input.Replicas, Variables: []runtimeconfig.Variable{}, Files: []runtimeconfig.ConfigFile{}, Volumes: []runtimeconfig.Volume{}, Domains: []string{}, ExtraPorts: []runtimeconfig.ExtraPort{}, Command: []string{}, Args: []string{}}
}

func latest(tx *gorm.DB, workspaceID, applicationID string) (record, storedSpec, error) {
	var value record
	var spec storedSpec
	err := tx.Where("workspace_id = ? AND application_id = ?", workspaceID, applicationID).Order("revision DESC").First(&value).Error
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
	result := runtimeconfig.View{WorkspaceID: value.WorkspaceID, ApplicationID: value.ApplicationID, Revision: value.Revision, Confirmed: value.Confirmed, Type: spec.Type, Port: spec.Port, Probe: spec.Probe, Command: spec.Command, Args: spec.Args, Resources: spec.Resources, Replicas: runtimeconfig.EffectiveReplicas(spec.Replicas), Domains: spec.Domains, ExtraPorts: spec.ExtraPorts, Volumes: spec.Volumes, CreatedAt: value.CreatedAt, Variables: make([]runtimeconfig.Variable, 0, len(spec.Variables)), Files: make([]runtimeconfig.ConfigFile, 0, len(spec.Files))}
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
	var result runtimeconfig.View
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		value, spec, err := latest(tx, workspaceID, applicationID)
		if err != nil {
			return err
		}
		if value.ID == "" {
			result = suggested(workspaceID, applicationID)
		} else {
			result = asView(value, spec)
		}
		return nil
	})
	return result, err
}

func (s *Service) GetRevision(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, revision int64) (runtimeconfig.View, error) {
	var result runtimeconfig.View
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		value, spec, err := readRevision(tx, workspaceID, applicationID, revision)
		if err != nil {
			return err
		}
		result = asView(value, spec)
		return nil
	})
	return result, err
}

func readRevision(tx *gorm.DB, workspaceID, applicationID string, revision int64) (record, storedSpec, error) {
	var value record
	var spec storedSpec
	if err := tx.First(&value, "workspace_id = ? AND application_id = ? AND revision = ?", workspaceID, applicationID, revision).Error; err != nil {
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

// LatestRevision 返回应用当前最新配置版本号与确认状态（含未确认草稿；应用尚无
// 任何版本时返回 0,false,nil）。配置版本事实只经本方法向构建域（冻结校验）与
// 部署域（受理期望、自动发布过期判定）暴露，两个域不再各自直查
// runtime_config_revisions；调用方传入自己的事务，由其负责授权与串行化。
func (s *Service) LatestRevision(tx *gorm.DB, workspaceID, applicationID string) (int64, bool, error) {
	value, _, err := latest(tx, workspaceID, applicationID)
	if err != nil {
		return 0, false, err
	}
	return value.Revision, value.Confirmed, nil
}

func (s *Service) Save(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input runtimeconfig.Input) (runtimeconfig.View, error) {
	input, err := runtimeconfig.Validate(input)
	if err != nil {
		return runtimeconfig.View{}, invalid(err.Error())
	}
	return s.save(ctx, p, workspaceID, applicationID, input, 0)
}

func (s *Service) RestoreRevision(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, sourceRevision, expectedRevision int64, idempotencyKey string) (runtimeconfig.View, error) {
	if sourceRevision < 1 || sourceRevision >= expectedRevision || idempotencyKey == "" {
		return runtimeconfig.View{}, authorization.ErrInvalid
	}
	return s.save(ctx, p, workspaceID, applicationID, runtimeconfig.Input{ExpectedRevision: expectedRevision, IdempotencyKey: idempotencyKey}, sourceRevision)
}

func (s *Service) save(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input runtimeconfig.Input, sourceRevision int64) (runtimeconfig.View, error) {
	if input.IdempotencyKey != "" && (len(input.IdempotencyKey) > 128 || input.IdempotencyKey != strings.TrimSpace(input.IdempotencyKey) || !utf8.ValidString(input.IdempotencyKey) || strings.ContainsAny(input.IdempotencyKey, "\x00\r\n")) {
		return runtimeconfig.View{}, invalid("幂等键无效")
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
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigWrite); err != nil {
			return err
		}
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&app, "id = ? AND workspace_id = ?", applicationID, workspaceID).Error; err != nil {
			return err
		}
		action := "runtime.config.save:" + applicationID
		if sourceRevision != 0 {
			action = "runtime.config.restore:" + applicationID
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
				if err := tx.First(&saved, "id = ? AND workspace_id = ? AND application_id = ?", resultID, workspaceID, applicationID).Error; err != nil {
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
		previous, oldSpec, err := latest(tx, workspaceID, applicationID)
		if err != nil {
			return err
		}
		if previous.Revision != input.ExpectedRevision {
			return fmt.Errorf("%w: 运行配置已被其他操作更新", authorization.ErrConflict)
		}
		// 首次成功部署后的类型冻结由部署模块在同一应用锁下核对。
		revision := previous.Revision + 1
		spec := storedSpec{Type: input.Type, Port: input.Port, Probe: input.Probe, Command: input.Command, Args: input.Args, Resources: input.Resources, Replicas: runtimeconfig.EffectiveReplicas(input.Replicas), Domains: input.Domains, ExtraPorts: input.ExtraPorts, Volumes: input.Volumes}
		for _, variable := range input.Variables {
			value, err := s.prepareSecret(workspaceID, applicationID, "variable", variable.Name, revision, previous.Revision, variable.Value, variable.Sensitive, variable.KeepExisting, oldSpec.Variables)
			if err != nil {
				return err
			}
			spec.Variables = append(spec.Variables, value)
		}
		for _, file := range input.Files {
			value, err := s.prepareSecret(workspaceID, applicationID, "file", file.Path, revision, previous.Revision, file.Content, file.Sensitive, file.KeepExisting, oldSpec.Files)
			if err != nil {
				return err
			}
			spec.Files = append(spec.Files, value)
		}
		if sourceRevision != 0 {
			base, baseSpec, err := readRevision(tx, workspaceID, applicationID, sourceRevision)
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
			if err := s.reencrypt(workspaceID, applicationID, "variable", sourceRevision, revision, spec.Variables); err != nil {
				return err
			}
			if err := s.reencrypt(workspaceID, applicationID, "file", sourceRevision, revision, spec.Files); err != nil {
				return err
			}
		}
		// KeepExisting 展开后按最终明文计算总量，不能用小请求累积绕过配额。
		if err := s.validateFinalSize(workspaceID, applicationID, revision, spec); err != nil {
			return err
		}
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		value := record{WorkspaceID: workspaceID, ApplicationID: applicationID, Revision: revision, Confirmed: input.Confirmed, Spec: data, CreatedBy: current.UserID}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if input.IdempotencyKey != "" {
			if err := store.RecordIdempotencyKey(tx, workspaceID, current.UserID, action, input.IdempotencyKey, fingerprint, value.ID, store.DefaultIdempotencyTTL); err != nil {
				return err
			}
		}
		if err := audit.Record(tx, current.UserID, auditAction, "runtime_config", value.ID, &workspaceID, &applicationID); err != nil {
			return err
		}
		result = asView(value, spec)
		return nil
	})
	return result, err
}

// reencrypt 保持敏感值只在控制面内流转，并为新版本重新绑定密文身份。
func (s *Service) reencrypt(workspaceID, applicationID, kind string, sourceRevision, revision int64, values []secretValue) error {
	for i, value := range values {
		if !value.Sensitive {
			continue
		}
		plain, err := s.box.Decrypt(value.Ciphertext, secretIdentity(workspaceID, applicationID, kind, value.Name, sourceRevision))
		if err != nil {
			return err
		}
		values[i].Ciphertext, err = s.box.Encrypt(plain, secretIdentity(workspaceID, applicationID, kind, value.Name, revision))
		clear(plain)
		if err != nil {
			return err
		}
	}
	return nil
}

func secretIdentity(workspaceID, applicationID, kind, name string, revision int64) string {
	// 使用带长度语义的JSON数组，变量名或路径中的分隔符不能造成身份碰撞。
	data, _ := json.Marshal([]any{workspaceID, applicationID, kind, name, revision})
	return string(data)
}
func (s *Service) prepareSecret(workspaceID, applicationID, kind, name string, revision, oldRevision int64, value string, sensitive, keep bool, previous []secretValue) (secretValue, error) {
	result := secretValue{Name: name, Sensitive: sensitive}
	if keep {
		found := false
		for _, old := range previous {
			if old.Name == name && old.Sensitive {
				plain, err := s.box.Decrypt(old.Ciphertext, secretIdentity(workspaceID, applicationID, kind, name, oldRevision))
				if err != nil {
					return result, err
				}
				value = string(plain)
				found = true
				break
			}
		}
		if !found {
			return result, invalid("未找到可保留的旧敏感配置")
		}
	}
	if sensitive {
		encrypted, err := s.box.Encrypt([]byte(value), secretIdentity(workspaceID, applicationID, kind, name, revision))
		if err != nil {
			return result, err
		}
		result.Ciphertext = encrypted
	} else {
		result.Value = value
	}
	return result, nil
}

// MaterializeForDeployment 只供已完成对象授权的部署调度服务使用，禁止挂载为公共接口。
// 读取冻结revision而非最新草稿，确保构建并部署或回滚不带入后来保存的配置。
func (s *Service) MaterializeForDeployment(tx *gorm.DB, workspaceID, applicationID string, revision int64) (runtimeconfig.Materialized, error) {
	value, spec, err := readRevision(tx, workspaceID, applicationID, revision)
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
			data, err := s.box.Decrypt(v.Ciphertext, secretIdentity(workspaceID, applicationID, "variable", v.Name, revision))
			if err != nil {
				return runtimeconfig.Materialized{}, err
			}
			plain = string(data)
		}
		result.Variables[v.Name] = plain
	}
	for _, f := range spec.Files {
		plain := f.Value
		if f.Sensitive {
			data, err := s.box.Decrypt(f.Ciphertext, secretIdentity(workspaceID, applicationID, "file", f.Name, revision))
			if err != nil {
				return runtimeconfig.Materialized{}, err
			}
			plain = string(data)
		}
		result.Files[f.Name] = plain
	}
	return result, nil
}

// Summary 是提供给控制面 BFF 批量聚合的只读运行配置摘要，不包含变量、文件内容或任何敏感字段。
type Summary struct {
	Revision   int64
	Confirmed  bool
	Type       string
	Port       int32
	ExtraPorts []runtimeconfig.ExtraPort
}

// LatestSummaries 批量读取指定工作空间下多个应用的最新运行配置摘要（单次窗口查询，不触发 N+1）。
// 调用方（控制面 BFF）必须按已授权的应用能力裁剪字段后再返回。
func (s *Service) LatestSummaries(ctx context.Context, workspaceID string, appIDs []string) (map[string]Summary, error) {
	result := make(map[string]Summary, len(appIDs))
	if workspaceID == "" || len(appIDs) == 0 {
		return result, nil
	}
	var rows []record
	// 使用 SQL 标准窗口函数（PostgreSQL 与 MySQL 8.0+ 通用），按应用取最大 revision。
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, workspace_id, application_id, revision, confirmed, spec
		FROM (
			SELECT id, workspace_id, application_id, revision, confirmed, spec,
			       ROW_NUMBER() OVER (PARTITION BY application_id ORDER BY revision DESC) AS rn
			FROM runtime_config_revisions
			WHERE workspace_id = ? AND application_id IN ?
		) ranked
		WHERE rn = 1
	`, workspaceID, appIDs).Scan(&rows).Error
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

// RevealLatestVariables decrypts the latest runtime config variables for an
// authorized writer and records an application.connection.reveal audit event.
// It backs the audited connection-card reveal: sensitive variable values are
// only exposed through this method, never through Get or summary paths.
func (s *Service) RevealLatestVariables(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) (runtimeconfig.View, map[string]string, error) {
	var result runtimeconfig.View
	var vars map[string]string
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigWrite); err != nil {
			return err
		}
		value, spec, err := latest(tx, workspaceID, applicationID)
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
				data, err := s.box.Decrypt(v.Ciphertext, secretIdentity(workspaceID, applicationID, "variable", v.Name, value.Revision))
				if err != nil {
					return err
				}
				plain = string(data)
			}
			vars[v.Name] = plain
		}
		if err := audit.Record(tx, current.UserID, "application.connection.reveal", "application", applicationID, &workspaceID, &applicationID); err != nil {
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

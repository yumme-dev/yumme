package sharedvar

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var namePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// SlotVariables carries the plaintext variables of one application deployment
// slot (the APPLICATION resolution layer) with per-key sensitivity.
type SlotVariables struct {
	Values    map[string]string
	Sensitive map[string]bool
}

// SlotVariablesSource supplies the application layer for cross-application
// references. runtimeconfig adapts its confirmed revisions to this narrow
// interface so sharedvar never reads runtime tables directly.
type SlotVariablesSource interface {
	SlotVariables(tx *gorm.DB, workspaceID, applicationID, envID, deploymentName string) (SlotVariables, error)
}

type Service struct {
	DB     *gorm.DB
	Access *authorization.Access
	box    *security.SecretBox
	slots  SlotVariablesSource
}

func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox) *Service {
	return &Service{DB: db, Access: access, box: box}
}

// WithSlotVariables attaches the application-slot variable source required to
// resolve ${{app.KEY}} cross-application references.
func (s *Service) WithSlotVariables(source SlotVariablesSource) *Service {
	s.slots = source
	return s
}

func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }

func conflict(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return fmt.Errorf("%w: 同名变量已存在", authorization.ErrConflict)
	}
	return err
}

// parseScopeID converts an external decimal scope coordinate; INSTANCE rows
// always use 0.
func parseScopeID(scopeType, scopeID string) (int64, error) {
	if scopeID == "" {
		scopeID = "0"
	}
	value, err := strconv.ParseInt(scopeID, 10, 64)
	if err != nil {
		return 0, authorization.ErrInvalid
	}
	if scopeType == ScopeInstance && value != 0 {
		return 0, invalid("INSTANCE 作用域的 scope_id 必须为 0")
	}
	if scopeType == ScopeWorkspace && value <= 0 {
		return 0, invalid("WORKSPACE 作用域必须携带工作空间 ID")
	}
	return value, nil
}

// normalizeTargets deduplicates, sorts and validates the allowlist targets.
func normalizeTargets(values []string) ([]string, error) {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !store.ValidID(value) {
			return nil, invalid("授权目标 ID 无效")
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	slices.Sort(result)
	return result, nil
}

// validConsumerMode reports whether the requested consumer scope mode is
// expressible for (scope_type, sensitive). WORKSPACE scope rejects
// SELECTED_WORKSPACES.
func validConsumerMode(scopeType string, sensitive bool, mode string) bool {
	switch mode {
	case ConsumerAll:
		return true
	case ConsumerSelectedApps:
		return sensitive
	case ConsumerSelectedWorkspaces:
		return sensitive && scopeType == ScopeInstance
	default:
		return false
	}
}

// normalizeUpsert validates the request envelope (everything that does not
// need the stored row).
func normalizeUpsert(input UpsertInput) (UpsertInput, error) {
	if input.ScopeType != ScopeInstance && input.ScopeType != ScopeWorkspace {
		return input, invalid("scope_type 必须为 INSTANCE 或 WORKSPACE")
	}
	if _, err := parseScopeID(input.ScopeType, input.ScopeID); err != nil {
		return input, err
	}
	if !namePattern.MatchString(input.Name) {
		return input, invalid("变量名必须以字母或下划线开头，仅含字母数字下划线，最长128位")
	}
	if input.EnvironmentID == "" {
		input.EnvironmentID = "0"
	}
	if envID, err := strconv.ParseInt(input.EnvironmentID, 10, 64); err != nil || envID < 0 {
		return input, invalid("环境 ID 无效")
	}
	if input.Value != nil && input.Sensitive && len(*input.Value) > sensitiveValueLimit {
		return input, invalid("敏感值超过 64KiB 限制")
	}
	targets, err := normalizeTargets(input.AllowedTargetIDs)
	if err != nil {
		return input, err
	}
	if !input.PreserveSensitivity {
		if err := validateConsumerPolicy(input.ScopeType, input.Sensitive, input.ConsumerScopeMode, targets); err != nil {
			return input, err
		}
	}
	input.AllowedTargetIDs = targets
	if len(input.Description) > 2000 {
		return input, invalid("说明不超过2000字符")
	}
	return input, nil
}

func validateConsumerPolicy(scopeType string, sensitive bool, mode string, targets []string) error {
	if mode == "" && len(targets) > 0 {
		return invalid("指定授权目标时必须明确指定消费范围模式")
	}
	if mode != "" && !validConsumerMode(scopeType, sensitive, mode) {
		return invalid("消费范围模式与作用域或敏感性不匹配")
	}
	if !sensitive && len(targets) > 0 {
		return invalid("非敏感变量的授权目标必须为空")
	}
	if sensitive && mode == ConsumerAll && len(targets) > 0 {
		return invalid("ALL 模式不接受授权目标")
	}
	return nil
}

// recordColumns lists every column except encrypted_value so metadata reads
// never need the decryption context.
const recordColumns = "id, scope_type, scope_id, environment_id, name, sensitive, plain_value, consumer_scope_mode, allowed_target_ids, description, revision, created_at, updated_at, created_by, updated_by"

func viewFromRecord(row variableRecord) VariableView {
	value := ""
	hasValue := false
	if row.Sensitive {
		hasValue = true
	} else {
		value = row.PlainValue
		hasValue = row.PlainValue != ""
	}
	targets := row.AllowedTargetIDs
	if targets == nil {
		targets = []string{}
	}
	return VariableView{
		ID: row.ID, ScopeType: row.ScopeType, ScopeID: strconv.FormatInt(row.ScopeID, 10),
		EnvironmentID: strconv.FormatInt(row.EnvironmentID, 10), Name: row.Name,
		Sensitive: row.Sensitive, Value: value, HasValue: hasValue,
		ConsumerScopeMode: row.ConsumerScopeMode, AllowedTargetIDs: targets,
		Description: row.Description, Revision: row.Revision,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// List returns the variables of one scope (no plaintext for sensitive rows).
// INSTANCE requires the global administrator; WORKSPACE requires the
// workspace administrator.
func (s *Service) List(ctx context.Context, p authorization.Principal, scopeType, scopeID, environmentID string) ([]VariableView, error) {
	if scopeType != ScopeInstance && scopeType != ScopeWorkspace {
		return nil, invalid("scope_type 必须为 INSTANCE 或 WORKSPACE")
	}
	scopeIDValue, err := parseScopeID(scopeType, scopeID)
	if err != nil {
		return nil, err
	}
	envFilter := int64(-1)
	if environmentID != "" {
		if envFilter, err = strconv.ParseInt(environmentID, 10, 64); err != nil || envFilter < 0 {
			return nil, invalid("环境 ID 无效")
		}
	}
	result := make([]VariableView, 0)
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if scopeType == ScopeInstance {
			if err := s.Access.RequireInstance(current); err != nil {
				return err
			}
		} else if err := s.Access.RequireWorkspaceAdmin(tx, current, scopeID); err != nil {
			return err
		}
		query := tx.Model(&variableRecord{}).Select(recordColumns).Where("scope_type = ? AND scope_id = ?", scopeType, scopeIDValue)
		if envFilter >= 0 {
			query = query.Where("environment_id = ?", envFilter)
		}
		var rows []variableRecord
		if err := query.Order("id ASC").Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			result = append(result, viewFromRecord(row))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// requireWorkspaceSecretAccess enforces the workspace-level ConfigWrite +
// SecretWrite equivalent for sensitive variables: the workspace role policy
// already grants config:write/secret:write to workspace administrators, so
// the bearer credential must carry the matching scopes.
func requireWorkspaceSecretAccess(p authorization.Principal) error {
	if !p.HasScope(authscope.ScopeAppConfig) {
		return authorization.ScopeDeniedError{Required: authscope.ScopeAppConfig}
	}
	if !p.HasScope(authscope.ScopeAppSecret) {
		return authorization.ScopeDeniedError{Required: authscope.ScopeAppSecret}
	}
	return nil
}

// requireVariableWriteAuthorization authorizes the caller against the REAL
// stored (scope_type, scope_id). Sensitive writes additionally require the
// secret scopes on WORKSPACE scope.
func (s *Service) requireVariableWriteAuthorization(tx *gorm.DB, current authorization.Principal, scopeType string, scopeID int64, sensitive bool) error {
	if scopeType == ScopeInstance {
		return s.Access.RequireInstance(current)
	}
	if err := s.Access.RequireWorkspaceAdmin(tx, current, strconv.FormatInt(scopeID, 10)); err != nil {
		return err
	}
	if sensitive {
		return requireWorkspaceSecretAccess(current)
	}
	return nil
}

type workspaceRef struct {
	ID     string `gorm:"column:id"`
	Status string `gorm:"column:status"`
}

func (workspaceRef) TableName() string { return "workspaces" }

type applicationRef struct {
	ID          string `gorm:"column:id"`
	WorkspaceID string `gorm:"column:workspace_id"`
	Status      string `gorm:"column:status"`
}

func (applicationRef) TableName() string { return "applications" }

// lockWorkspaceTargets locks every referenced workspace row in ascending ID
// order and verifies each exists and stays ACTIVE.
func lockWorkspaceTargets(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var rows []workspaceRef
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", sorted).Order("id ASC").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != len(sorted) {
		return authorization.ErrNotFound
	}
	for _, row := range rows {
		if row.Status != "ACTIVE" {
			return fmt.Errorf("%w: 工作空间 %s 已归档", authorization.ErrConflict, row.ID)
		}
	}
	return nil
}

// lockApplicationTargets locks the owning workspaces and then the target
// applications of a SELECTED_APPS allowlist, verifying existence, ACTIVE
// status and (for WORKSPACE scope) workspace ownership.
func lockApplicationTargets(tx *gorm.DB, appIDs []string, scopeWorkspaceID int64) error {
	if len(appIDs) == 0 {
		return nil
	}
	sorted := slices.Clone(appIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var locked []applicationRef
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", sorted).Order("id ASC").Find(&locked).Error; err != nil {
		return err
	}
	if len(locked) != len(sorted) {
		return authorization.ErrNotFound
	}
	scope := strconv.FormatInt(scopeWorkspaceID, 10)
	for _, app := range locked {
		if app.Status != "ACTIVE" {
			return fmt.Errorf("%w: 应用 %s 已归档", authorization.ErrConflict, app.ID)
		}
		if scopeWorkspaceID > 0 && app.WorkspaceID != scope {
			return fmt.Errorf("%w: 应用 %s 不属于该工作空间", authorization.ErrConflict, app.ID)
		}
	}
	return nil
}

// lockEnvironment locks the referenced environment row and verifies it exists.
func lockEnvironment(tx *gorm.DB, envID int64) error {
	if envID <= 0 {
		return nil
	}
	var row struct {
		ID int64 `gorm:"column:id"`
	}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Table("environments").Select("id").Where("id = ?", envID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}

// lockScopeAndTargets acquires the strict workspaces → applications →
// environments order for one write against the FINAL (scope_type, scope_id,
// consumer mode, targets). Every referenced workspace (scope workspace,
// SELECTED_WORKSPACES targets, and owning workspaces of SELECTED_APPS
// targets) is locked together in one ascending pass before any application.
func lockScopeAndTargets(tx *gorm.DB, scopeType string, scopeID int64, envID int64, mode string, targets []string) error {
	// Collect EVERY referenced workspace — the scope workspace of WORKSPACE
	// rows, the SELECTED_WORKSPACES targets, and the owning workspaces of
	// SELECTED_APPS targets — and lock them all in ONE ascending pass BEFORE
	// any application row. Splitting the pass (scope first, owners later)
	// creates an AB-BA deadlock window against concurrent writers.
	workspaceIDs := make([]string, 0)
	if scopeType == ScopeWorkspace {
		workspaceIDs = append(workspaceIDs, strconv.FormatInt(scopeID, 10))
	}
	if mode == ConsumerSelectedWorkspaces {
		workspaceIDs = append(workspaceIDs, targets...)
	}
	if mode == ConsumerSelectedApps && len(targets) > 0 {
		var apps []applicationRef
		if err := tx.Where("id IN ?", targets).Find(&apps).Error; err != nil {
			return err
		}
		if len(apps) != len(targets) {
			return authorization.ErrNotFound
		}
		for _, app := range apps {
			workspaceIDs = append(workspaceIDs, app.WorkspaceID)
		}
	}
	if err := lockWorkspaceTargets(tx, workspaceIDs); err != nil {
		return err
	}
	if mode == ConsumerSelectedApps {
		if err := lockApplicationTargets(tx, targets, scopeID); err != nil {
			return err
		}
	}
	return lockEnvironment(tx, envID)
}

// finalConsumerState computes the effective consumer scope mode and targets
// for a sensitive row. The blank allowlist default is forced on create and on
// plain→sensitive conversion when the request omits the mode; an update of an
// already-sensitive row with an omitted mode keeps the stored authorization.
func finalConsumerState(input UpsertInput, storedSensitivityKnown bool, existing variableRecord) (string, []string) {
	if input.ConsumerScopeMode != "" {
		return input.ConsumerScopeMode, input.AllowedTargetIDs
	}
	if storedSensitivityKnown && existing.Sensitive {
		targets := existing.AllowedTargetIDs
		if targets == nil {
			targets = []string{}
		}
		return existing.ConsumerScopeMode, targets
	}
	// New sensitive variable or plain→sensitive conversion: force the safe
	// blank allowlist default.
	if input.ScopeType == ScopeInstance {
		return ConsumerSelectedWorkspaces, []string{}
	}
	return ConsumerSelectedApps, []string{}
}

// buildRowState materializes the row the request describes (before any
// locking): scope coordinates, value binding and consumer authorization. The
// authorization runs on the ACTIVE transaction (tx), never on the service's
// root handle — s.DB would open a second connection outside Access.Do.
func (s *Service) buildRowState(tx *gorm.DB, input UpsertInput, existing variableRecord, found bool, current authorization.Principal) (variableRecord, error) {
	if err := validateConsumerPolicy(input.ScopeType, input.Sensitive, input.ConsumerScopeMode, input.AllowedTargetIDs); err != nil {
		return variableRecord{}, err
	}
	scopeIDValue, err := parseScopeID(input.ScopeType, input.ScopeID)
	if err != nil {
		return variableRecord{}, err
	}
	envIDValue, err := strconv.ParseInt(input.EnvironmentID, 10, 64)
	if err != nil {
		return variableRecord{}, authorization.ErrInvalid
	}
	// Early authorization keeps invalid callers out before target locks; the
	// locked re-read below re-verifies against the REAL stored coordinates.
	if found {
		if err := s.requireVariableWriteAuthorization(tx, current, existing.ScopeType, existing.ScopeID, existing.Sensitive || input.Sensitive); err != nil {
			return variableRecord{}, err
		}
	} else if err := s.requireVariableWriteAuthorization(tx, current, input.ScopeType, scopeIDValue, input.Sensitive); err != nil {
		return variableRecord{}, err
	}
	row := variableRecord{
		ScopeType: input.ScopeType, ScopeID: scopeIDValue, EnvironmentID: envIDValue,
		Name: input.Name, Sensitive: input.Sensitive, Description: input.Description,
		Revision: 1,
	}
	if input.Sensitive {
		row.PlainValue = ""
		row.ConsumerScopeMode, row.AllowedTargetIDs = finalConsumerState(input, found, existing)
		switch {
		case input.Value != nil:
			plain := *input.Value
			row.EncryptedValue = &plain
		case !found:
			return variableRecord{}, invalid("创建敏感变量必须提供值")
		case !existing.Sensitive:
			// plain→sensitive conversion keeps the existing plaintext value by
			// encrypting it.
			plain := existing.PlainValue
			row.EncryptedValue = &plain
		}
		if row.EncryptedValue != nil && len(*row.EncryptedValue) > sensitiveValueLimit {
			return variableRecord{}, invalid("敏感值超过 64KiB 限制")
		}
	} else {
		row.ConsumerScopeMode = ConsumerAll
		row.AllowedTargetIDs = []string{}
		row.EncryptedValue = nil
		switch {
		case input.Value != nil:
			row.PlainValue = *input.Value
		case found:
			// Value omitted on update keeps the stored plaintext.
			row.PlainValue = existing.PlainValue
		default:
			return variableRecord{}, invalid("创建变量必须提供值")
		}
	}
	if row.AllowedTargetIDs == nil {
		row.AllowedTargetIDs = []string{}
	}
	return row, nil
}

// auditVariable records the audit event for one variable write; metadata
// never carries variable values.
func auditVariable(tx *gorm.DB, actorID, action, variableID string, scopeType string, scopeID int64) error {
	var workspaceID *string
	if scopeType == ScopeWorkspace {
		ws := strconv.FormatInt(scopeID, 10)
		workspaceID = &ws
	}
	return audit.Record(tx, actorID, action, "shared_variable", variableID, workspaceID, nil)
}

// Upsert creates or updates one shared variable. The row is pre-read unlocked
// only to discover the lock coordinates; the write then locks the referenced
// targets, re-reads the shared_variables row FOR UPDATE and re-authorizes
// against the REAL stored (scope_type, scope_id), rejecting forged scope
// requests.
func (s *Service) Upsert(ctx context.Context, p authorization.Principal, input UpsertInput) (VariableView, error) {
	if input.PreserveSensitivity {
		input.Sensitive = false
	}
	input, err := normalizeUpsert(input)
	if err != nil {
		return VariableView{}, err
	}
	var result VariableView
	err = s.Access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		// Pre-read (unlocked, metadata only) to discover the stored scope
		// coordinates and consumer allowlist for lock ordering.
		var existing variableRecord
		found := false
		if input.VariableID != "" {
			if !store.ValidID(input.VariableID) {
				return invalid("变量 ID 无效")
			}
			err := tx.Model(&variableRecord{}).Select(recordColumns).Where("id = ?", input.VariableID).Take(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			if err != nil {
				return err
			}
			found = true
			// Reject forged scope coordinates: the request must address the
			// stored row's real (scope_type, scope_id).
			requestScopeID, _ := parseScopeID(input.ScopeType, input.ScopeID)
			if input.ScopeType != existing.ScopeType || requestScopeID != existing.ScopeID {
				return invalid("变量真实作用域与请求不符")
			}
		} else {
			scopeIDValue, _ := parseScopeID(input.ScopeType, input.ScopeID)
			envIDValue, _ := strconv.ParseInt(input.EnvironmentID, 10, 64)
			err := tx.Model(&variableRecord{}).Select(recordColumns).
				Where("scope_type = ? AND scope_id = ? AND environment_id = ? AND name = ?", input.ScopeType, scopeIDValue, envIDValue, input.Name).
				Take(&existing).Error
			if err == nil {
				found = true
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}

		if input.PreserveSensitivity && found {
			input.Sensitive = existing.Sensitive
		}
		row, err := s.buildRowState(tx, input, existing, found, current)
		if err != nil {
			return err
		}

		// Lock referenced targets in strict order BEFORE touching
		// shared_variables.
		if err := lockScopeAndTargets(tx, row.ScopeType, row.ScopeID, row.EnvironmentID, row.ConsumerScopeMode, row.AllowedTargetIDs); err != nil {
			return err
		}

		// Re-read & lock the shared_variables row FOR UPDATE, then verify the
		// REAL stored scope still matches authorization.
		var locked variableRecord
		if input.VariableID != "" {
			if err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id = ?", input.VariableID).Take(&locked).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return authorization.ErrNotFound
				}
				return err
			}
		} else {
			err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("scope_type = ? AND scope_id = ? AND environment_id = ? AND name = ?", row.ScopeType, row.ScopeID, row.EnvironmentID, row.Name).
				Take(&locked).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				locked = variableRecord{}
			} else if err != nil {
				return err
			}
		}
		if locked.ID != "" {
			if locked.ScopeType != row.ScopeType || locked.ScopeID != row.ScopeID {
				return invalid("变量真实作用域与请求不符")
			}
			// Re-authorize against the locked row's REAL coordinates: a
			// concurrent plain→sensitive transition must never let a caller
			// without the secret scopes through the pre-lock check.
			if err := s.requireVariableWriteAuthorization(tx, current, locked.ScopeType, locked.ScopeID, locked.Sensitive || input.Sensitive); err != nil {
				return err
			}
			if input.PreserveSensitivity && input.Sensitive != locked.Sensitive {
				return authorization.ErrConflict
			}
			if !input.PreserveSensitivity && locked.Sensitive && !input.Sensitive && input.Value == nil {
				return fmt.Errorf("%w: 将敏感变量降级为普通变量必须显式提供替换值", authorization.ErrInvalid)
			}
			if input.ExpectedRevision <= 0 {
				return fmt.Errorf("%w: 更新请求必须携带预期修订号", authorization.ErrConflict)
			}
			if input.ExpectedRevision != locked.Revision {
				return authorization.ErrConflict
			}
			// When the targets were derived from the stored authorization
			// (mode omitted on an already-sensitive row), the row must not
			// have drifted between the pre-read and the lock: we locked
			// exactly the targets we are about to write.
			if input.Sensitive && input.ConsumerScopeMode == "" && existing.Sensitive {
				if locked.ConsumerScopeMode != existing.ConsumerScopeMode || slices.Equal(locked.AllowedTargetIDs, existing.AllowedTargetIDs) == false {
					return authorization.ErrConflict
				}
				row.ConsumerScopeMode = locked.ConsumerScopeMode
				row.AllowedTargetIDs = locked.AllowedTargetIDs
			}
			// Sensitive updates with the value omitted keep the stored
			// ciphertext untouched (nil vs &"" distinction is preserved);
			// the serializer would re-encrypt on a struct write, so a
			// value-preserving update skips the encrypted column entirely.
			valuePreserved := input.Sensitive == locked.Sensitive && input.Value == nil
			if input.Sensitive && input.Value == nil && locked.Sensitive {
				row.EncryptedValue = locked.EncryptedValue
			}
			if !input.Sensitive && input.Value == nil {
				row.PlainValue = locked.PlainValue
			}
			if valuePreserved {
				// None of these columns carry the encrypted serializer, so the
				// write guard allows the map form and encrypted_value stays
				// byte-for-byte identical.
				applied := tx.Model(&variableRecord{}).Where("id = ?", locked.ID).Updates(map[string]any{
					"name": row.Name, "environment_id": row.EnvironmentID, "description": row.Description,
					"consumer_scope_mode": row.ConsumerScopeMode, "allowed_target_ids": mustJSON(row.AllowedTargetIDs),
					"revision": locked.Revision + 1, "updated_by": current.UserID,
				})
				if applied.Error != nil {
					// Rename / environment-move unique collisions surface as a
					// 409 instead of an internal error.
					return conflict(applied.Error)
				}
				var fresh variableRecord
				if err := store.WithFieldEncryption(tx, s.box).Where("id = ?", locked.ID).Take(&fresh).Error; err != nil {
					return err
				}
				result = viewFromRecord(fresh)
				action := "workspace.shared_variable.upsert"
				if row.ScopeType == ScopeInstance {
					action = "instance.shared_variable.upsert"
				}
				return auditVariable(tx, current.UserID, action, locked.ID, row.ScopeType, row.ScopeID)
			} else {
				updates := locked // carries created_at/created_by/id for the full-column write
				updates.PlainValue = row.PlainValue
				updates.EncryptedValue = row.EncryptedValue
				updates.ConsumerScopeMode = row.ConsumerScopeMode
				updates.AllowedTargetIDs = row.AllowedTargetIDs
				updates.Description = row.Description
				updates.Sensitive = row.Sensitive
				updates.Name = row.Name
				updates.EnvironmentID = row.EnvironmentID
				updates.UpdatedBy = &current.UserID
				updates.Revision = locked.Revision + 1
				if err := store.WithFieldEncryption(tx, s.box).Model(&variableRecord{}).
					Where("id = ?", locked.ID).Select("*").Updates(&updates).Error; err != nil {
					return conflict(err)
				}
			}
			var fresh variableRecord
			if err := store.WithFieldEncryption(tx, s.box).Where("id = ?", locked.ID).Take(&fresh).Error; err != nil {
				return err
			}
			result = viewFromRecord(fresh)
			action := "workspace.shared_variable.upsert"
			if row.ScopeType == ScopeInstance {
				action = "instance.shared_variable.upsert"
			}
			return auditVariable(tx, current.UserID, action, locked.ID, row.ScopeType, row.ScopeID)
		}

		// Create path: expected_revision must be 0 (409 when the row appeared
		// between the pre-read and the lock).
		if input.ExpectedRevision != 0 {
			return authorization.ErrConflict
		}
		id, err := store.NextID(tx, "shared_variables")
		if err != nil {
			return err
		}
		row.ID = id
		row.CreatedBy = &current.UserID
		row.UpdatedBy = &current.UserID
		if err := store.WithFieldEncryption(tx, s.box).Create(&row).Error; err != nil {
			return conflict(err)
		}
		action := "workspace.shared_variable.upsert"
		if row.ScopeType == ScopeInstance {
			action = "instance.shared_variable.upsert"
		}
		if err := auditVariable(tx, current.UserID, action, row.ID, row.ScopeType, row.ScopeID); err != nil {
			return err
		}
		result = viewFromRecord(row)
		return nil
	})
	if err != nil {
		return VariableView{}, err
	}
	return result, nil
}

// Delete removes one variable. The stored row's REAL (scope_type, scope_id)
// must match the request coordinates (forged scopes are rejected) and the
// optimistic revision must match.
func (s *Service) Delete(ctx context.Context, p authorization.Principal, variableID, scopeType, scopeID string, expectedRevision int64) error {
	if !store.ValidID(variableID) {
		return invalid("变量 ID 无效")
	}
	if scopeType != ScopeInstance && scopeType != ScopeWorkspace {
		return invalid("scope_type 必须为 INSTANCE 或 WORKSPACE")
	}
	requestScopeID, err := parseScopeID(scopeType, scopeID)
	if err != nil {
		return err
	}
	if expectedRevision < 1 {
		return authorization.ErrInvalid
	}
	return s.Access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		// Pre-read to learn the real scope coordinates for authorization.
		var existing variableRecord
		if err := tx.Model(&variableRecord{}).Select(recordColumns).Where("id = ?", variableID).Take(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if existing.ScopeType != scopeType || existing.ScopeID != requestScopeID {
			return invalid("变量真实作用域与请求不符")
		}
		if err := s.requireVariableWriteAuthorization(tx, current, existing.ScopeType, existing.ScopeID, existing.Sensitive); err != nil {
			return err
		}
		var locked variableRecord
		if err := store.WithFieldEncryption(tx, s.box).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", variableID).Take(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if locked.ScopeType != scopeType || locked.ScopeID != requestScopeID {
			return invalid("变量真实作用域与请求不符")
		}
		if err := s.requireVariableWriteAuthorization(tx, current, locked.ScopeType, locked.ScopeID, locked.Sensitive); err != nil {
			return err
		}
		if locked.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		if err := tx.Where("id = ?", variableID).Delete(&variableRecord{}).Error; err != nil {
			return err
		}
		action := "workspace.shared_variable.delete"
		if locked.ScopeType == ScopeInstance {
			action = "instance.shared_variable.delete"
		}
		return auditVariable(tx, current.UserID, action, locked.ID, locked.ScopeType, locked.ScopeID)
	})
}

// normalizeDeploymentSlug validates a deployment slot reference.
func normalizeDeploymentSlug(slug string) (string, error) {
	normalized := naming.NormalizeDeploymentSlug(slug)
	if !naming.ValidDeploymentSlug(normalized) {
		return "", invalid("部署标识无效")
	}
	return normalized, nil
}

package sharedvar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
)

// referencePattern matches ${{app.KEY}} and ${{app:slot.KEY}} cross
// application references. The app part is the target application's name
// within the same workspace; the optional slot defaults to "default".
var referencePattern = regexp.MustCompile(`\$\{\{\s*([a-z][a-z0-9-]*)(?::([a-z][a-z0-9-]*))?\.\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

// resolveEnvironmentID resolves an environment identifier (numeric ID or
// slug) against the environments table; empty resolves the built-in default
// environment.
func resolveEnvironmentID(tx *gorm.DB, envIDOrSlug string) (string, error) {
	envIDOrSlug = strings.TrimSpace(envIDOrSlug)
	var row struct {
		ID int64 `gorm:"column:id"`
	}
	if envIDOrSlug == "" {
		err := tx.Table("environments").Select("id").Where("is_default = ?", true).Limit(1).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", authorization.ErrNotFound
		}
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(row.ID, 10), nil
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
	return strconv.FormatInt(row.ID, 10), nil
}

// candidate is one visible (post zero-oracle filter) source of a variable
// name inside one resolution context.
type candidate struct {
	Name                string
	Layer               int // 0..4, see layerOrder
	SourceScope         string
	SourceEnvironmentID string
	SourceID            string
	Sensitive           bool
	RawValue            string
	References          []string
}

// layerOrder maps the 5 deterministic layers, lowest precedence first.
var layerOrder = []string{LayerInstance, LayerInstanceEnvironment, LayerWorkspace, LayerWorkspaceEnvironment, LayerApplication}

type resolvedValue struct {
	Value     string
	Sensitive bool
	Refs      []string
	Source    candidate
}

type resolver struct {
	s         *Service
	tx        *gorm.DB
	opts      ResolveOptions
	errors    []string
	shared    []candidate                     // filtered by the FINAL consumer allowlist
	appLayers map[string]map[string]candidate // appID+"/"+slot → name → app-layer candidate
	winners   map[string]map[string]candidate // appID+"/"+slot → name → winning candidate
	memo      map[string]resolvedValue
	visiting  map[string]bool
	appIDs    map[string]string // app name → ID (ACTIVE only)
}

func newResolver(s *Service, tx *gorm.DB, opts ResolveOptions) *resolver {
	return &resolver{
		s: s, tx: tx, opts: opts,
		appLayers: map[string]map[string]candidate{},
		winners:   map[string]map[string]candidate{},
		memo:      map[string]resolvedValue{},
		visiting:  map[string]bool{},
		appIDs:    map[string]string{},
	}
}

// allowsConsumer reports whether the consuming (workspaceID, applicationID)
// pair passes a sensitive variable's explicit allowlist.
func allowsConsumer(row variableRecord, workspaceID, applicationID string) bool {
	switch row.ConsumerScopeMode {
	case ConsumerAll:
		return true
	case ConsumerSelectedWorkspaces:
		return slices.Contains(row.AllowedTargetIDs, workspaceID)
	case ConsumerSelectedApps:
		return slices.Contains(row.AllowedTargetIDs, applicationID)
	default:
		return false
	}
}

// loadSharedCandidates loads the INSTANCE and WORKSPACE rows applicable to
// (workspaceID, envID) and filters out every sensitive variable the final
// consumer is not authorized for BEFORE any precedence computation, so
// unauthorized sensitive variables never influence layers, shadowing,
// counts, errors or references (zero-oracle visibility).
func (r *resolver) loadSharedCandidates() error {
	envID, err := strconv.ParseInt(r.opts.EnvironmentID, 10, 64)
	if err != nil {
		return authorization.ErrInvalid
	}
	var rows []variableRecord
	if err := store.WithFieldEncryption(r.tx, r.s.box).
		Where("(scope_type = ? AND scope_id = 0 OR scope_type = ? AND scope_id = ?) AND environment_id IN ?", ScopeInstance, ScopeWorkspace, r.opts.WorkspaceID, []int64{0, envID}).
		Order("id ASC").Find(&rows).Error; err != nil {
		return err
	}
	r.shared = make([]candidate, 0, len(rows))
	for _, row := range rows {
		if row.Sensitive && !allowsConsumer(row, r.opts.WorkspaceID, r.opts.ApplicationID) {
			continue
		}
		layer := -1
		switch {
		case row.ScopeType == ScopeInstance && row.EnvironmentID == 0:
			layer = 0
		case row.ScopeType == ScopeInstance:
			layer = 1
		case row.EnvironmentID == 0:
			layer = 2
		default:
			layer = 3
		}
		value := row.PlainValue
		if row.Sensitive && row.EncryptedValue != nil {
			value = *row.EncryptedValue
		}
		r.shared = append(r.shared, candidate{
			Name: row.Name, Layer: layer,
			SourceScope: layerOrder[layer], SourceEnvironmentID: strconv.FormatInt(row.EnvironmentID, 10),
			SourceID: row.ID, Sensitive: row.Sensitive, RawValue: value,
		})
	}
	return nil
}

// appLayerCandidates returns the APPLICATION layer candidates of one app
// slot. The consuming app uses the frozen revision's variables supplied by
// the caller; referenced apps resolve through the injected slot source.
func (r *resolver) appLayerCandidates(appID, slot string) (map[string]candidate, error) {
	key := appID + "/" + slot
	if cached, ok := r.appLayers[key]; ok {
		return cached, nil
	}
	vars := SlotVariables{Values: map[string]string{}, Sensitive: map[string]bool{}}
	if appID == r.opts.ApplicationID && slot == r.opts.DeploymentName && r.opts.AppVariables != nil {
		// Freeze path: the caller supplies the frozen revision's variables.
		vars.Values = r.opts.AppVariables
		vars.Sensitive = r.opts.AppSensitive
	} else if r.s.slots != nil {
		// Preview path and referenced apps: latest confirmed revision.
		source, err := r.s.slots.SlotVariables(r.tx, r.opts.WorkspaceID, appID, r.opts.EnvironmentID, slot)
		if err != nil {
			return nil, err
		}
		vars = source
	}
	if vars.Values == nil {
		vars.Values = map[string]string{}
	}
	layer := make(map[string]candidate, len(vars.Values))
	for name, value := range vars.Values {
		sensitive := vars.Sensitive[name]
		layer[name] = candidate{
			Name: name, Layer: 4, SourceScope: LayerApplication, SourceEnvironmentID: "0",
			Sensitive: sensitive, RawValue: value,
		}
	}
	r.appLayers[key] = layer
	return layer, nil
}

// slotWinners merges the shared candidates with one app slot's application
// layer and picks the winner per name.
func (r *resolver) slotWinners(appID, slot string) (map[string]candidate, error) {
	key := appID + "/" + slot
	if cached, ok := r.winners[key]; ok {
		return cached, nil
	}
	appLayer, err := r.appLayerCandidates(appID, slot)
	if err != nil {
		return nil, err
	}
	all := append(slices.Clone(r.shared), valuesOf(appLayer)...)
	slices.SortFunc(all, func(a, b candidate) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return a.Layer - b.Layer
	})
	winners := make(map[string]candidate, len(all))
	for _, cand := range all {
		winners[cand.Name] = cand // highest layer wins (sorted ascending)
	}
	r.winners[key] = winners
	return winners, nil
}

func valuesOf(m map[string]candidate) []candidate {
	result := make([]candidate, 0, len(m))
	for _, value := range m {
		result = append(result, value)
	}
	return result
}

// lookupAppID resolves an ACTIVE application by name inside the workspace.
func (r *resolver) lookupAppID(name string) (string, error) {
	if id, ok := r.appIDs[name]; ok {
		return id, nil
	}
	var row applicationRef
	err := r.tx.Select("id", "workspace_id", "status").
		Where("workspace_id = ? AND name = ? AND status = ?", r.opts.WorkspaceID, name, "ACTIVE").
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	r.appIDs[name] = row.ID
	return row.ID, nil
}

// requireReferenceAccess enforces the caller's authorization on a cross
// application reference target: preview requires ConfigRead; the freeze path
// additionally requires ConfigWrite + SecretWrite + app:secret when the
// referenced value turns out to be sensitive.
func (r *resolver) requireReferenceAccess(appID string, targetSensitive bool) error {
	if r.opts.Principal == nil {
		return nil
	}
	p := *r.opts.Principal
	if _, _, err := r.s.Access.Application(r.tx, p, r.opts.WorkspaceID, appID, authorization.ConfigRead); err != nil {
		return err
	}
	if r.opts.RequireTargetSecretWrite && targetSensitive {
		if _, _, err := r.s.Access.Application(r.tx, p, r.opts.WorkspaceID, appID, authorization.ConfigWrite); err != nil {
			return err
		}
		if _, _, err := r.s.Access.ApplicationWithScope(r.tx, p, r.opts.WorkspaceID, appID, authorization.SecretWrite, authscope.ScopeAppSecret); err != nil {
			return err
		}
	}
	return nil
}

// resolveKey recursively resolves one variable name inside one app slot,
// substituting cross application references with cycle detection and a
// bounded hop depth. The FINAL consuming app must pass the consumer allowlist
// of every sensitive shared variable referenced along the chain (the shared
// candidate set is filtered for the final consumer once, up front).
func (r *resolver) resolveKey(appID, slot, name string, depth int) (resolvedValue, error) {
	memoKey := appID + "/" + slot + "/" + name
	if cached, ok := r.memo[memoKey]; ok {
		return cached, nil
	}
	if r.visiting[memoKey] {
		return resolvedValue{}, fmt.Errorf("检测到循环引用 %s", name)
	}
	if depth > maxReferenceHops {
		return resolvedValue{}, fmt.Errorf("引用嵌套超过 %d 层", maxReferenceHops)
	}
	r.visiting[memoKey] = true
	defer func() { delete(r.visiting, memoKey) }()

	winners, err := r.slotWinners(appID, slot)
	if err != nil {
		return resolvedValue{}, err
	}
	source, ok := winners[name]
	if !ok {
		return resolvedValue{}, fmt.Errorf("未解析的引用 %s", name)
	}
	value := source.RawValue
	sensitive := source.Sensitive
	refs := slices.Clone(source.References)
	if referencePattern.MatchString(value) {
		var resolveErr error
		value = referencePattern.ReplaceAllStringFunc(value, func(token string) string {
			parts := referencePattern.FindStringSubmatch(token)
			appName, slotRef, key := parts[1], parts[2], parts[3]
			if slotRef == "" {
				slotRef = "default"
			}
			targetID, err := r.lookupAppID(appName)
			if err != nil {
				resolveErr = err
				return token
			}
			if targetID == "" {
				resolveErr = fmt.Errorf("引用的应用 %s 不存在或未启用", appName)
				return token
			}
			if err := r.requireReferenceAccess(targetID, source.Sensitive); err != nil {
				resolveErr = fmt.Errorf("无权引用应用 %s", appName)
				return token
			}
			normalizedSlot, err := normalizeDeploymentSlug(slotRef)
			if err != nil {
				resolveErr = err
				return token
			}
			resolved, err := r.resolveKey(targetID, normalizedSlot, key, depth+1)
			if err != nil {
				resolveErr = err
				return token
			}
			if resolved.Sensitive {
				sensitive = true
			}
			refs = append(refs, appName+":"+slotRef)
			return resolved.Value
		})
		if resolveErr != nil {
			return resolvedValue{}, resolveErr
		}
	}
	result := resolvedValue{Value: value, Sensitive: sensitive, Refs: refs, Source: source}
	r.memo[memoKey] = result
	return result, nil
}

// ResolveForDeploymentSlot computes the deterministic 5-layer resolution for
// one application deployment slot inside the caller's transaction. Shared
// variables are merged under the application slot's own variables; every
// ${{app.KEY}} / ${{app:slot.KEY}} reference is resolved recursively with
// cycle detection, a bounded hop depth and hop-by-hop allowlist checks.
func (s *Service) ResolveForDeploymentSlot(tx *gorm.DB, opts ResolveOptions) (ResolvedEnv, error) {
	result := ResolvedEnv{
		Variables: map[string]string{},
		Sensitive: map[string]bool{},
		EnvRefs:   []EnvRef{},
		Items:     []PreviewItem{},
		Errors:    []string{},
	}
	if !store.ValidID(opts.WorkspaceID) || !store.ValidID(opts.ApplicationID) || !store.ValidID(opts.EnvironmentID) {
		return result, authorization.ErrInvalid
	}
	slot, err := normalizeDeploymentSlug(opts.DeploymentName)
	if err != nil {
		return result, err
	}
	opts.DeploymentName = slot
	r := newResolver(s, tx, opts)
	if err := r.loadSharedCandidates(); err != nil {
		return result, err
	}

	// Winners of the consuming slot, then resolve every key in sorted order
	// so outputs and errors stay deterministic.
	winners, err := r.slotWinners(opts.ApplicationID, slot)
	if err != nil {
		return result, err
	}
	names := make([]string, 0, len(winners))
	for name := range winners {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		resolved, err := r.resolveKey(opts.ApplicationID, slot, name, 1)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		result.Variables[name] = resolved.Value
		result.Sensitive[name] = resolved.Sensitive
		refs := resolved.Refs
		if refs == nil {
			refs = []string{}
		}
		result.EnvRefs = append(result.EnvRefs, EnvRef{
			Name: name, SourceScope: resolved.Source.SourceScope,
			SourceEnvironmentID: resolved.Source.SourceEnvironmentID,
			SourceID:            resolved.Source.SourceID,
			Sensitive:           resolved.Sensitive,
			References:          refs,
		})
	}

	// Preview items: every visible candidate in (name, layer) resolution
	// order; winners carry the resolved (blanked) value and effective
	// sensitivity, shadowed entries the name of the variable that shadowed
	// them.
	var consumed []candidate
	consumed = append(consumed, r.shared...)
	appLayer, err := r.appLayerCandidates(opts.ApplicationID, slot)
	if err != nil {
		return result, err
	}
	consumed = append(consumed, valuesOf(appLayer)...)
	slices.SortFunc(consumed, func(a, b candidate) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return a.Layer - b.Layer
	})
	items := make([]PreviewItem, 0, len(consumed))
	for _, cand := range consumed {
		item := PreviewItem{
			Name: cand.Name, SourceScope: cand.SourceScope,
			SourceEnvironmentID: cand.SourceEnvironmentID,
			Sensitive:           cand.Sensitive, Authorized: true,
		}
		if cand.Layer == layerApplicationIndex {
			if resolved, ok := r.memo[opts.ApplicationID+"/"+slot+"/"+cand.Name]; ok {
				item.Sensitive = resolved.Sensitive
				if !resolved.Sensitive {
					item.PlainValue = resolved.Value
				}
			} else {
				// Unresolved winners (reference errors) keep the raw declared
				// state; sensitive values are never exposed.
				if !cand.Sensitive {
					item.PlainValue = cand.RawValue
				}
			}
		} else {
			// Shadowed shared entries always have a same-name winner above.
			item.ShadowedBy = cand.Name
			if !cand.Sensitive {
				item.PlainValue = cand.RawValue
			}
		}
		items = append(items, item)
	}
	result.Items = items
	result.TotalCount = int32(len(result.Variables))
	return result, nil
}

// PreviewResolvedVariables computes the zero-oracle preview for one
// application deployment slot. The caller needs ConfigRead on the consuming
// application; cross application references additionally require ConfigRead
// on every target application, and sensitive plaintext is never returned.
func (s *Service) PreviewResolvedVariables(ctx context.Context, p authorization.Principal, workspaceID, applicationID, environmentID, deploymentName string) (PreviewView, error) {
	if !store.ValidID(workspaceID) || !store.ValidID(applicationID) {
		return PreviewView{}, authorization.ErrNotFound
	}
	slot, err := normalizeDeploymentSlug(deploymentName)
	if err != nil {
		return PreviewView{}, err
	}
	var result PreviewView
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, environmentID)
		if err != nil {
			return err
		}
		resolved, err := s.ResolveForDeploymentSlot(tx, ResolveOptions{
			WorkspaceID: workspaceID, ApplicationID: applicationID, EnvironmentID: envID,
			DeploymentName: slot, Principal: &current,
		})
		if err != nil {
			return err
		}
		result = PreviewView{Items: resolved.Items, TotalCount: resolved.TotalCount, Errors: resolved.Errors}
		return nil
	})
	if err != nil {
		return PreviewView{}, err
	}
	return result, nil
}

// frozenPayload is the encrypted resolved-env snapshot format stored on
// application releases (version 1).
type frozenPayload struct {
	Version int                  `json:"version"`
	Vars    map[string]frozenVar `json:"vars"`
}

type frozenVar struct {
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
}

// marshalFrozenPayload serializes the frozen snapshot; never fails for these
// in-memory shapes.
func marshalFrozenPayload(vars map[string]string, sensitive map[string]bool) []byte {
	payload := frozenPayload{Version: 1, Vars: make(map[string]frozenVar, len(vars))}
	for name, value := range vars {
		payload.Vars[name] = frozenVar{Value: value, Sensitive: sensitive[name]}
	}
	data, _ := json.Marshal(payload)
	return data
}

// unmarshalFrozenPayload parses a frozen snapshot.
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

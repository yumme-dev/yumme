package runtimeconfig

import (
	"bytes"
	"context"
	"slices"
	"sort"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

type Change struct {
	Field     string
	Name      string
	Operation string
}

// CompareForSlot computes the field-level diff between two revisions of one
// deployment slot (environment by ID or slug, deployment slug; blanks resolve
// to the built-in defaults).
func (s *Service) CompareForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, baseRevision, targetRevision int64) ([]Change, error) {
	if baseRevision < 1 || targetRevision < 1 {
		return nil, authorization.ErrInvalid
	}
	deploymentSlug, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	var changes []Change
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.ConfigRead); err != nil {
			return err
		}
		envID, err := resolveEnvironmentID(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		base, a, err := readRevision(tx, workspaceID, applicationID, envID, deploymentSlug, baseRevision)
		if err != nil {
			return err
		}
		target, b, err := readRevision(tx, workspaceID, applicationID, envID, deploymentSlug, targetRevision)
		if err != nil {
			return err
		}
		baseProbeChanged := a.Probe.Path != b.Probe.Path ||
			a.Probe.InitialDelaySeconds != b.Probe.InitialDelaySeconds ||
			a.Probe.PeriodSeconds != b.Probe.PeriodSeconds ||
			a.Probe.TimeoutSeconds != b.Probe.TimeoutSeconds ||
			a.Probe.FailureThreshold != b.Probe.FailureThreshold
		for _, field := range []struct {
			name    string
			changed bool
		}{
			{"type", a.Type != b.Type}, {"port", a.Port != b.Port}, {"probe", baseProbeChanged},
			{"probe_readiness", !probeOverrideEqual(a.Probe.Readiness, b.Probe.Readiness)},
			{"probe_liveness", !probeOverrideEqual(a.Probe.Liveness, b.Probe.Liveness)},
			{"probe_startup", !probeOverrideEqual(a.Probe.Startup, b.Probe.Startup)},
			{"command", !slices.Equal(a.Command, b.Command)}, {"args", !slices.Equal(a.Args, b.Args)},
			{"domains", !slices.Equal(a.Domains, b.Domains)}, {"resources", a.Resources != b.Resources},
			{"volumes", !slices.Equal(a.Volumes, b.Volumes)}, {"confirmed", base.Confirmed != target.Confirmed},
			{"replicas", runtimeconfig.EffectiveReplicas(a.Replicas) != runtimeconfig.EffectiveReplicas(b.Replicas)},
			{"pre_deploy_hook", !preDeployHookEqual(a.PreDeployHook, b.PreDeployHook)},
			{"cron", !cronScheduleEqual(a.Cron, b.Cron)},
		} {
			if field.changed {
				changes = append(changes, Change{Field: field.name, Operation: "UPDATED"})
			}
		}
		// ExtraPorts are compared by port name: added, updated and removed
		// entries surface with the shared extra_port field name.
		left := make(map[string]runtimeconfig.ExtraPort, len(a.ExtraPorts))
		for _, port := range a.ExtraPorts {
			left[port.Name] = port
		}
		for _, port := range b.ExtraPorts {
			old, exists := left[port.Name]
			if !exists {
				changes = append(changes, Change{"extra_port", port.Name, "ADDED"})
				continue
			}
			delete(left, port.Name)
			if old != port {
				changes = append(changes, Change{"extra_port", port.Name, "UPDATED"})
			}
		}
		for _, port := range left {
			changes = append(changes, Change{"extra_port", port.Name, "REMOVED"})
		}
		for _, fields := range []struct {
			kind string
			a, b []secretValue
		}{{"variable", a.Variables, b.Variables}, {"file", a.Files, b.Files}} {
			left := make(map[string]secretValue, len(fields.a))
			for _, value := range fields.a {
				left[value.Name] = value
			}
			for _, value := range fields.b {
				old, exists := left[value.Name]
				if !exists {
					changes = append(changes, Change{fields.kind, value.Name, "ADDED"})
					continue
				}
				delete(left, value.Name)
				same := old.Sensitive == value.Sensitive && old.Value == value.Value
				if same && value.Sensitive {
					same, err = s.compareSecret(workspaceID, applicationID, base.DeploymentID, fields.kind, baseRevision, targetRevision, old, value)
					if err != nil {
						return err
					}
				}
				if !same {
					changes = append(changes, Change{fields.kind, value.Name, "UPDATED"})
				}
			}
			for _, value := range left {
				changes = append(changes, Change{fields.kind, value.Name, "REMOVED"})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Field != changes[j].Field {
			return changes[i].Field < changes[j].Field
		}
		return changes[i].Name < changes[j].Name
	})
	return changes, nil
}

func probeOverrideEqual(a, b *runtimeconfig.ProbeOverride) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// preDeployHookEqual compares optional pre-deploy hook specs field by field;
// slices make the structs non-comparable with ==.
func preDeployHookEqual(a, b *runtimeconfig.PreDeployHook) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.TimeoutSeconds == b.TimeoutSeconds && a.WorkingDir == b.WorkingDir &&
		slices.Equal(a.Command, b.Command) && slices.Equal(a.Args, b.Args)
}

// cronScheduleEqual compares optional cron schedules; all fields are scalars.
func cronScheduleEqual(a, b *runtimeconfig.CronSchedule) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *Service) compareSecret(ws, app, deploymentID, kind string, base, target int64, a, b secretValue) (bool, error) {
	left, err := s.box.Decrypt(a.Ciphertext, secretIdentity(ws, app, deploymentID, kind, a.Name, base))
	if err != nil {
		return false, err
	}
	defer clear(left)
	right, err := s.box.Decrypt(b.Ciphertext, secretIdentity(ws, app, deploymentID, kind, b.Name, target))
	if err != nil {
		return false, err
	}
	defer clear(right)
	return bytes.Equal(left, right), nil
}

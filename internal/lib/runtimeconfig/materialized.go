package runtimeconfig

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxDispatchPayloadBytes caps the estimated materialized payload shipped in
// WorkerDeploymentCommand at 3.5 MiB, leaving 512 KiB headroom under the 4 MiB
// gRPC/Connect stream limit for protobuf framing, registry credentials, TLS
// metadata, and identifiers.
const MaxDispatchPayloadBytes = (3 << 20) + (512 << 10)

func protoStringBytes(s string) int {
	if s == "" {
		return 0
	}
	return 8 + len(s)
}

func protoStringSliceBytes(items []string) int {
	total := 0
	for _, s := range items {
		total += 8 + len(s)
	}
	return total
}

func protoProbeOverrideBytes(ov *ProbeOverride) int {
	if ov == nil {
		return 0
	}
	return 32 + protoStringBytes(ov.Path)
}

// EstimatedMaterializedDispatchBytes returns a conservative upper bound in
// bytes for all materialized fields serialized into WorkerDeploymentCommand.
func EstimatedMaterializedDispatchBytes(m Materialized) int {
	total := 0
	for k, v := range m.Variables {
		total += 16 + len(k) + len(v)
	}
	for _, v := range m.View.Variables {
		total += 16 + len(v.Name)
	}
	for k, v := range m.Files {
		total += 16 + len(k) + len(v)
	}
	for _, f := range m.View.Files {
		total += 16 + len(f.Path)
	}
	total += protoStringSliceBytes(m.View.Command)
	total += protoStringSliceBytes(m.View.Args)
	total += protoStringSliceBytes(m.View.Domains)
	if hook := m.View.PreDeployHook; hook != nil {
		total += 16 + protoStringSliceBytes(hook.Command) + protoStringSliceBytes(hook.Args) + protoStringBytes(hook.WorkingDir)
	}
	for _, vol := range m.View.Volumes {
		total += 32 + len(vol.Name) + len(vol.MountPath)
	}
	if cron := m.View.Cron; cron != nil {
		total += 64 + len(cron.Schedule) + len(cron.TimeZone) + len(cron.ConcurrencyPolicy)
	}
	total += 32 + protoStringBytes(m.View.Probe.Path)
	total += protoProbeOverrideBytes(m.View.Probe.Readiness)
	total += protoProbeOverrideBytes(m.View.Probe.Liveness)
	total += protoProbeOverrideBytes(m.View.Probe.Startup)
	for _, ep := range m.View.ExtraPorts {
		total += 16 + len(ep.Name)
	}
	total += protoStringBytes(m.View.DeploymentName)
	return total
}

// ValidateReleaseDomains checks the effective domain list attached to a
// materialized release. Non-HTTP workloads must carry zero domains; HTTP
// workloads allow up to MaxReleaseDomains (10 user custom domains plus 1
// platform default domain), all canonical and unique.
func ValidateReleaseDomains(runtimeType string, domains []string) error {
	if len(domains) == 0 {
		return nil
	}
	if runtimeType != TypeHTTP {
		return errors.New("非HTTP服务不能绑定域名")
	}
	if len(domains) > MaxReleaseDomains {
		return fmt.Errorf("发布域名数量超过 %d", MaxReleaseDomains)
	}
	seen := make(map[string]bool, len(domains))
	for _, domain := range domains {
		canonical, err := CanonicalDomain(domain)
		if err != nil {
			return err
		}
		if canonical != domain {
			return errors.New("发布域名不是规范DNS名称")
		}
		if seen[canonical] {
			return errors.New("域名重复")
		}
		seen[canonical] = true
	}
	return nil
}

// ValidateMaterialized checks the Kubernetes objects and worker dispatch
// payload produced from a snapshot.
func ValidateMaterialized(m Materialized) error {
	if err := ValidateReleaseDomains(m.View.Type, m.View.Domains); err != nil {
		return err
	}
	if len(m.Variables) > 200 {
		return fmt.Errorf("变量数量超过 200")
	}
	sensitive := make(map[string]bool, len(m.View.Variables))
	for _, v := range m.View.Variables {
		sensitive[v.Name] = v.Sensitive
	}
	secretSize, configSize, total := 0, 0, 0
	for name, value := range m.Variables {
		total += len(value)
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return fmt.Errorf("变量值格式无效")
		}
		if len(value) > 64<<10 {
			return fmt.Errorf("变量值超过 64KiB")
		}
		if sensitive[name] {
			secretSize += len("env-") + len(name) + len(value)
		}
	}
	for i, file := range m.View.Files {
		total += len(m.Files[file.Path])
		size := len(fmt.Sprintf("file-%d", i)) + len(m.Files[file.Path])
		if file.Sensitive {
			secretSize += size
		} else {
			configSize += size
		}
	}
	if total > 2<<20 {
		return fmt.Errorf("配置内容总量超过2MiB")
	}
	if secretSize > 900<<10 {
		return fmt.Errorf("Secret配置过大")
	}
	if configSize > 900<<10 {
		return fmt.Errorf("ConfigMap配置过大")
	}
	if EstimatedMaterializedDispatchBytes(m) > MaxDispatchPayloadBytes {
		return fmt.Errorf("部署下发载荷超过 3.5MiB 预算")
	}
	return nil
}

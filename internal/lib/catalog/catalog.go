// Package catalog provides the pure, domain-agnostic registry of built-in
// application templates plus deterministic builders that turn a template and
// deploy options into a runtimeconfig.Input and a rendered connection card.
//
// The package is a public library under internal/lib and therefore must stay
// free of gorm, k8s.io, internal/domains and internal/infra imports: it only
// depends on internal/lib/runtimeconfig and the standard library.
package catalog

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// Built-in template categories.
const (
	CategoryDatabase = "DATABASE"
	CategoryMQ       = "MQ"
	CategoryStorage  = "STORAGE"
	CategoryApp      = "APP"
)

// VariableSpec describes one environment variable of a template.
type VariableSpec struct {
	Name         string
	Label        string
	DefaultValue string
	Sensitive    bool
	// AutoGenerate marks variables whose value is a freshly generated random
	// secret at deploy time (falling back to GenerateSecret(24)).
	AutoGenerate bool
	// Editable marks variables a user may override at deploy time; overrides
	// targeting unknown or non-editable variables are rejected.
	Editable    bool
	Description string
}

// VolumeSpec describes one persistent volume of a template.
type VolumeSpec struct {
	Name           string
	MountPath      string
	DefaultSizeGiB int64
}

// Template is a curated single-container application blueprint.
type Template struct {
	ID             string
	Name           string
	Category       string
	Summary        string
	Description    string
	DefaultVersion string
	Versions       []string
	// ImageTemplate renders the final image reference by substituting
	// {{version}}, e.g. "docker.io/library/postgres:{{version}}".
	ImageTemplate string
	// RuntimeType is one of runtimeconfig.TypeHTTP / TypeTCP / TypeWorker.
	RuntimeType string
	Port        int32
	Probe       runtimeconfig.Probe
	ExtraPorts  []runtimeconfig.ExtraPort
	Command     []string
	Args        []string
	Volumes     []VolumeSpec
	// DefaultResources seeds the resource requests/limits; deploy options may
	// only lower the limits (requests follow within Validate bounds).
	DefaultResources runtimeconfig.Resources
	Variables        []VariableSpec
	// ConnectionTemplate is rendered by RenderConnection with the {{host}},
	// {{port}}, {{default_domain}} and {{VAR_NAME}} placeholders.
	ConnectionTemplate string
	// ResourceNote carries user-facing sizing guidance for the template.
	ResourceNote string
}

// DeployOptions captures the user-adjustable knobs when deploying a template.
type DeployOptions struct {
	Version        string
	StorageSizeGiB int64
	CPULimitMilli  int64
	MemoryLimitMiB int64
	Overrides      map[string]string
	// InternalHost is the in-cluster DNS name substituted for {{host}} in
	// variable values, e.g. InternalHost("kafka", "team-a").
	InternalHost string
	// DefaultDomain is the public domain substituted for {{default_domain}}.
	DefaultDomain string
}

// BuiltConfig is the deploy-time output of BuildDeployConfig.
type BuiltConfig struct {
	ImageRef     string
	RuntimeInput runtimeconfig.Input
}

// ConnectionField is one user-facing row of the connection card.
type ConnectionField struct {
	Name      string
	Label     string
	Value     string
	Sensitive bool
}

// ConnectionInfo is the rendered connection card of a deployed template.
type ConnectionInfo struct {
	ConnectionURL   string
	SecretsRevealed bool
	Fields          []ConnectionField
}

// ociTagPattern accepts any well-formed OCI tag so users may pin patch
// releases beyond the curated Versions list.
var ociTagPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// mask is the placeholder rendered for sensitive values when secrets are not
// revealed.
const mask = "********"

// List returns deep copies of the built-in templates in stable order,
// optionally filtered by category. An empty category returns all templates.
func List(category string) []Template {
	var out []Template
	for _, tmpl := range registry {
		if category == "" || tmpl.Category == category {
			out = append(out, tmpl.clone())
		}
	}
	return out
}

// Get returns a deep copy of the built-in template with the given ID.
func Get(id string) (Template, bool) {
	for _, tmpl := range registry {
		if tmpl.ID == id {
			return tmpl.clone(), true
		}
	}
	return Template{}, false
}

// InternalHost renders the fully qualified in-cluster DNS name of the
// application's default ClusterIP service.
func InternalHost(appName, spaceSlug string) string {
	return appName + "-default.prod-" + spaceSlug + ".svc.cluster.local"
}

// ShortHost renders the short intra-namespace DNS name of the application's
// default ClusterIP service.
func ShortHost(appName string) string {
	return appName + "-default"
}

// GenerateSecret returns a cryptographically random URL-safe alphanumeric
// string of the requested length (24 when length <= 0).
func GenerateSecret(length int) (string, error) {
	if length <= 0 {
		length = 24
	}
	out := make([]byte, length)
	max := big.NewInt(int64(len(secretAlphabet)))
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("生成随机密钥失败: %w", err)
		}
		out[i] = secretAlphabet[n.Int64()]
	}
	return string(out), nil
}

// BuildDeployConfig renders a template plus deploy options into a confirmed
// runtimeconfig.Input. It validates the version, sizes, resource limits and
// variable overrides, substitutes {{host}}/{{default_domain}} placeholders in
// variable values, generates secrets for AutoGenerate variables and finally
// runs runtimeconfig.Validate so the result is deployment-ready.
func BuildDeployConfig(tmpl Template, opts DeployOptions, secretGen func() (string, error)) (BuiltConfig, error) {
	version := opts.Version
	if version == "" {
		version = tmpl.DefaultVersion
	}
	if !slices.Contains(tmpl.Versions, version) && !ociTagPattern.MatchString(version) {
		return BuiltConfig{}, fmt.Errorf("镜像版本 %q 不在模板支持列表内且不是合法镜像标签", version)
	}
	imageRef := strings.ReplaceAll(tmpl.ImageTemplate, "{{version}}", version)

	volumes := make([]runtimeconfig.Volume, 0, len(tmpl.Volumes))
	for _, spec := range tmpl.Volumes {
		size := spec.DefaultSizeGiB
		if opts.StorageSizeGiB != 0 {
			size = opts.StorageSizeGiB
		}
		if size < 1 || size > 100 {
			return BuiltConfig{}, errors.New("存储容量必须在1～100GiB之间")
		}
		volumes = append(volumes, runtimeconfig.Volume{Name: spec.Name, MountPath: spec.MountPath, SizeGiB: size})
	}

	resources := tmpl.DefaultResources
	if opts.CPULimitMilli > 0 {
		if opts.CPULimitMilli < 10 || opts.CPULimitMilli > 16000 {
			return BuiltConfig{}, errors.New("CPU限制必须为10～16000 milli-core")
		}
		resources.CPULimitMilli = opts.CPULimitMilli
		if resources.CPURequestMilli > resources.CPULimitMilli {
			resources.CPURequestMilli = resources.CPULimitMilli
		}
	}
	if opts.MemoryLimitMiB > 0 {
		if opts.MemoryLimitMiB < 32 || opts.MemoryLimitMiB > 32768 {
			return BuiltConfig{}, errors.New("内存限制必须为32～32768 MiB")
		}
		resources.MemoryLimitMiB = opts.MemoryLimitMiB
		if resources.MemoryRequestMiB > resources.MemoryLimitMiB {
			resources.MemoryRequestMiB = resources.MemoryLimitMiB
		}
	}

	variables := make([]runtimeconfig.VariableInput, 0, len(tmpl.Variables))
	for _, spec := range tmpl.Variables {
		value := spec.DefaultValue
		if override, ok := opts.Overrides[spec.Name]; ok {
			if !spec.Editable {
				return BuiltConfig{}, fmt.Errorf("变量 %s 不允许在部署时覆盖", spec.Name)
			}
			value = override
		} else if spec.AutoGenerate {
			generated, err := generateWithFallback(secretGen)
			if err != nil {
				return BuiltConfig{}, err
			}
			value = generated
		}
		value = replacePlaceholders(value, opts.InternalHost, tmpl.Port, opts.DefaultDomain)
		variables = append(variables, runtimeconfig.VariableInput{Name: spec.Name, Value: value, Sensitive: spec.Sensitive})
	}
	// Reject overrides for variables unknown to the template so typos do not
	// silently deploy a misconfigured instance.
	for name := range opts.Overrides {
		if !slices.ContainsFunc(tmpl.Variables, func(spec VariableSpec) bool { return spec.Name == name }) {
			return BuiltConfig{}, fmt.Errorf("模板 %s 不存在变量 %s", tmpl.ID, name)
		}
	}

	input := runtimeconfig.Input{
		Type:       tmpl.RuntimeType,
		Port:       tmpl.Port,
		Probe:      tmpl.Probe,
		Command:    slices.Clone(tmpl.Command),
		Args:       slices.Clone(tmpl.Args),
		Variables:  variables,
		Volumes:    volumes,
		ExtraPorts: slices.Clone(tmpl.ExtraPorts),
		Resources:  resources,
		Confirmed:  true,
	}
	if tmpl.RuntimeType == runtimeconfig.TypeTCP {
		// TCP readiness probes are TCPSocket based; the path stays empty and
		// zero timings are normalized by runtimeconfig.Validate.
		input.Probe.Path = ""
	}
	validated, err := runtimeconfig.Validate(input)
	if err != nil {
		return BuiltConfig{}, err
	}
	return BuiltConfig{ImageRef: imageRef, RuntimeInput: validated}, nil
}

// RenderConnection renders the template's connection card. Sensitive values
// are masked unless revealSecrets is true. Fields only expose user-facing
// variables (Editable or Sensitive); internal plumbing variables stay hidden.
func RenderConnection(tmpl Template, host string, port int32, defaultDomain string, vars map[string]string, revealSecrets bool) ConnectionInfo {
	resolved := make(map[string]string, len(tmpl.Variables))
	for _, spec := range tmpl.Variables {
		value := spec.DefaultValue
		if provided, ok := vars[spec.Name]; ok && provided != "" {
			value = provided
		}
		resolved[spec.Name] = replacePlaceholders(value, host, port, defaultDomain)
	}

	url := replacePlaceholders(tmpl.ConnectionTemplate, host, port, defaultDomain)
	for _, spec := range tmpl.Variables {
		placeholder := "{{" + spec.Name + "}}"
		if !strings.Contains(url, placeholder) {
			continue
		}
		value := resolved[spec.Name]
		if spec.Sensitive && !revealSecrets {
			value = mask
		}
		url = strings.ReplaceAll(url, placeholder, value)
	}

	fields := make([]ConnectionField, 0, len(tmpl.Variables))
	for _, spec := range tmpl.Variables {
		if !spec.Editable && !spec.Sensitive {
			continue
		}
		value := resolved[spec.Name]
		if spec.Sensitive && !revealSecrets {
			value = ""
		}
		fields = append(fields, ConnectionField{Name: spec.Name, Label: spec.Label, Value: value, Sensitive: spec.Sensitive})
	}
	return ConnectionInfo{ConnectionURL: url, SecretsRevealed: revealSecrets, Fields: fields}
}

func generateWithFallback(secretGen func() (string, error)) (string, error) {
	if secretGen == nil {
		return GenerateSecret(24)
	}
	value, err := secretGen()
	if err != nil {
		return "", fmt.Errorf("生成随机密钥失败: %w", err)
	}
	return value, nil
}

// replacePlaceholders substitutes the template-level placeholders. The port
// placeholder is also honored so variable values may reference the primary
// port if a future template needs it.
func replacePlaceholders(s, host string, port int32, defaultDomain string) string {
	s = strings.ReplaceAll(s, "{{host}}", host)
	s = strings.ReplaceAll(s, "{{port}}", strconv.FormatInt(int64(port), 10))
	s = strings.ReplaceAll(s, "{{default_domain}}", defaultDomain)
	return s
}

// clone returns a deep copy so callers cannot mutate the registry.
func (t Template) clone() Template {
	t.Versions = slices.Clone(t.Versions)
	t.ExtraPorts = slices.Clone(t.ExtraPorts)
	t.Command = slices.Clone(t.Command)
	t.Args = slices.Clone(t.Args)
	t.Volumes = slices.Clone(t.Volumes)
	t.Variables = slices.Clone(t.Variables)
	return t
}

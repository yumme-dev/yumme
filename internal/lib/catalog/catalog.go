// Package catalog provides the pure, domain-agnostic registry of built-in
// application templates plus deterministic builders that turn a template and
// deploy options into a runtimeconfig.Input and a rendered connection card.
//
// The package is a public library under internal/lib and therefore must stay
// free of gorm, k8s.io, internal/domains and internal/infra imports: it only
// depends on internal/lib/naming, internal/lib/runtimeconfig and the standard
// library.
package catalog

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// Built-in template categories.
const (
	CategoryDatabase = "DATABASE"
	CategoryMQ       = "MQ"
	CategoryStorage  = "STORAGE"
	CategoryApp      = "APP"
)

// Backup engines supported by BackupSpec.
const (
	BackupEnginePostgres = "POSTGRES"
	BackupEngineMySQL    = "MYSQL"
	BackupEngineRedis    = "REDIS"
)

// VariableSpec describes one environment variable of a template.
type VariableSpec struct {
	Name         string `json:"name"`
	Label        string `json:"label,omitempty"`
	DefaultValue string `json:"defaultValue,omitempty"`
	Sensitive    bool   `json:"sensitive,omitempty"`
	// AutoGenerate marks variables whose value is a freshly generated random
	// secret at deploy time (falling back to GenerateSecret(24)).
	AutoGenerate bool `json:"autoGenerate,omitempty"`
	// Editable marks variables a user may override at deploy time; overrides
	// targeting unknown or non-editable variables are rejected.
	Editable    bool   `json:"editable,omitempty"`
	Description string `json:"description,omitempty"`
}

// VolumeSpec describes one persistent volume of a template.
type VolumeSpec struct {
	Name           string `json:"name"`
	MountPath      string `json:"mountPath"`
	DefaultSizeGiB int64  `json:"defaultSizeGiB"`
}

// BackupSpec declares how a template's database can be backed up and restored.
type BackupSpec struct {
	Engine          string `json:"engine"`
	UsernameVar     string `json:"usernameVar,omitempty"`
	PasswordVar     string `json:"passwordVar,omitempty"`
	DatabaseVar     string `json:"databaseVar,omitempty"`
	RootPasswordVar string `json:"rootPasswordVar,omitempty"`
	Port            int32  `json:"port,omitempty"`
}

// Template is a curated single-container application blueprint. The JSON tags
// define the declarative spec schema persisted in catalog_templates.spec.
type Template struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Category       string   `json:"category"`
	Summary        string   `json:"summary"`
	Description    string   `json:"description,omitempty"`
	DefaultVersion string   `json:"defaultVersion"`
	Versions       []string `json:"versions"`
	// ImageTemplate renders the final image reference by substituting
	// {{version}}, e.g. "docker.io/library/postgres:{{version}}".
	ImageTemplate string `json:"imageTemplate"`
	// RuntimeType is one of runtimeconfig.TypeHTTP / TypeTCP / TypeWorker.
	RuntimeType string                    `json:"runtimeType"`
	Port        int32                     `json:"port,omitempty"`
	Probe       runtimeconfig.Probe       `json:"probe,omitempty"`
	ExtraPorts  []runtimeconfig.ExtraPort `json:"extraPorts,omitempty"`
	Command     []string                  `json:"command,omitempty"`
	Args        []string                  `json:"args,omitempty"`
	Volumes     []VolumeSpec              `json:"volumes,omitempty"`
	// DefaultResources seeds the resource requests/limits; deploy options may
	// only lower the limits (requests follow within Validate bounds).
	DefaultResources runtimeconfig.Resources `json:"defaultResources,omitempty"`
	Variables        []VariableSpec          `json:"variables,omitempty"`
	// Backup declares how the template's database can be backed up and
	// restored; nil for templates without backup support.
	Backup *BackupSpec `json:"backup,omitempty"`
	// ConnectionTemplate is rendered by RenderConnection with the {{host}},
	// {{port}}, {{default_domain}} and {{VAR_NAME}} placeholders.
	ConnectionTemplate string `json:"connectionTemplate,omitempty"`
	// ResourceNote carries user-facing sizing guidance for the template.
	ResourceNote string `json:"resourceNote,omitempty"`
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

// Builtins returns deep copies of all built-in templates in stable display
// order.
func Builtins() []Template {
	out := make([]Template, 0, len(registry))
	for _, tmpl := range registry {
		out = append(out, tmpl.clone())
	}
	return out
}

// BuiltinByID returns a deep copy of the built-in template with the given ID.
func BuiltinByID(id string) (Template, bool) {
	for _, tmpl := range registry {
		if tmpl.ID == id {
			return tmpl.clone(), true
		}
	}
	return Template{}, false
}

// List returns deep copies of the built-in templates in stable order,
// optionally filtered by category. An empty category returns all templates.
func List(category string) []Template {
	if category == "" {
		return Builtins()
	}
	var out []Template
	for _, tmpl := range Builtins() {
		if tmpl.Category == category {
			out = append(out, tmpl)
		}
	}
	return out
}

// Get returns a deep copy of the built-in template with the given ID.
func Get(id string) (Template, bool) {
	return BuiltinByID(id)
}

// InternalHostFor renders the fully qualified in-cluster DNS name of the
// application's deployment-scoped ClusterIP service inside the environment's
// runtime namespace (<env>-<space>):
// <app>-<deployment>.<env>-<space>.svc.cluster.local.
// An empty deployment slug resolves to the built-in default deployment; an
// empty environment slug resolves to the default environment.
func InternalHostFor(appName, deploymentSlug, envSlug, spaceSlug string) string {
	if deploymentSlug == "" {
		deploymentSlug = naming.DefaultDeploymentSlug
	}
	if envSlug == "" {
		envSlug = naming.DefaultEnvironmentSlug
	}
	return appName + "-" + deploymentSlug + "." + envSlug + "-" + spaceSlug + ".svc.cluster.local"
}

// ShortHostFor renders the short intra-namespace DNS name of the
// application's deployment-scoped ClusterIP service. An empty deployment slug
// resolves to the built-in default deployment.
func ShortHostFor(appName, deploymentSlug string) string {
	return appName + "-" + naming.NormalizeDeploymentSlug(deploymentSlug)
}

// InternalHostForEnv renders the fully qualified in-cluster DNS name of the
// application's default-deployment ClusterIP service inside the environment's
// runtime namespace (<env>-<space>). An empty environment slug resolves to
// the default environment.
func InternalHostForEnv(appName, envSlug, spaceSlug string) string {
	return InternalHostFor(appName, naming.DefaultDeploymentSlug, envSlug, spaceSlug)
}

// InternalHost renders the fully qualified in-cluster DNS name of the
// application's default-deployment ClusterIP service in the default
// environment.
func InternalHost(appName, spaceSlug string) string {
	return InternalHostForEnv(appName, naming.DefaultEnvironmentSlug, spaceSlug)
}

// ShortHost renders the short intra-namespace DNS name of the application's
// default-deployment ClusterIP service.
func ShortHost(appName string) string {
	return ShortHostFor(appName, naming.DefaultDeploymentSlug)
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
	if t.Backup != nil {
		backup := *t.Backup
		t.Backup = &backup
	}
	return t
}

// ============================================================================
// Declarative spec validation and JSON codec
// ============================================================================

// slugPattern encodes the shared naming rule (workspace slugs, application
// names and template IDs): lowercase letters, digits and hyphens, starting
// with a letter, ending with a letter or digit, 1..30 characters. The pattern
// already forbids trailing hyphens; consecutive hyphens are rejected
// separately below. It is intentionally duplicated instead of importing
// internal/lib/naming because this package only depends on the standard
// library and internal/lib/runtimeconfig; the catalog_templates.slug CHECK
// constraint uses the same two-part expression.
var slugPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)

// validCategory reports whether category is one of the built-in categories.
func validCategory(category string) bool {
	switch category {
	case CategoryDatabase, CategoryMQ, CategoryStorage, CategoryApp:
		return true
	}
	return false
}

// validateID enforces the shared slug rule for template IDs.
func validateID(id string) error {
	if id == "" {
		return errors.New("模板 ID 不能为空")
	}
	if !slugPattern.MatchString(id) {
		return errors.New("模板 ID 只能包含小写字母、数字和中划线，以字母开头、字母或数字结尾，长度 1～30")
	}
	if strings.Contains(id, "--") {
		return errors.New("模板 ID 不能包含连续中划线")
	}
	return nil
}

// validateBackupSpec checks the optional backup declaration, including that
// every referenced credential variable exists in the template's variables.
func validateBackupSpec(spec *BackupSpec, variables []VariableSpec) error {
	if spec == nil {
		return nil
	}
	switch spec.Engine {
	case BackupEnginePostgres, BackupEngineMySQL, BackupEngineRedis:
	default:
		return fmt.Errorf("备份引擎必须为 %s、%s 或 %s", BackupEnginePostgres, BackupEngineMySQL, BackupEngineRedis)
	}
	if spec.Port < 0 || spec.Port > 65535 {
		return errors.New("备份端口必须在 0～65535 之间")
	}
	for field, name := range map[string]string{
		"usernameVar":     spec.UsernameVar,
		"passwordVar":     spec.PasswordVar,
		"databaseVar":     spec.DatabaseVar,
		"rootPasswordVar": spec.RootPasswordVar,
	} {
		if name == "" {
			continue
		}
		if !slices.ContainsFunc(variables, func(v VariableSpec) bool { return v.Name == name }) {
			return fmt.Errorf("备份 %s 引用的变量 %q 不在模板变量列表内", field, name)
		}
	}
	return nil
}

// ValidateTemplate rejects templates that are malformed or not deployable:
// display fields, version list, image reference, runtime type and the optional
// backup declaration are checked individually, and the template must finally
// render a deployment-ready runtime config through BuildDeployConfig with
// defaults only (no deploy-time adjustments), so every template persisted to
// the catalog deploys as-is.
func ValidateTemplate(t Template) error {
	if err := validateID(t.ID); err != nil {
		return err
	}
	if name := strings.TrimSpace(t.Name); name == "" {
		return errors.New("模板名称不能为空")
	} else if utf8.RuneCountInString(name) > 64 {
		return errors.New("模板名称最长 64 个字符")
	}
	if !validCategory(t.Category) {
		return fmt.Errorf("模板分类必须为 %s、%s、%s 或 %s", CategoryDatabase, CategoryMQ, CategoryStorage, CategoryApp)
	}
	if summary := strings.TrimSpace(t.Summary); summary == "" {
		return errors.New("模板简介不能为空")
	} else if utf8.RuneCountInString(summary) > 200 {
		return errors.New("模板简介最长 200 个字符")
	}
	if utf8.RuneCountInString(t.Description) > 2000 {
		return errors.New("模板描述最长 2000 个字符")
	}

	if t.DefaultVersion == "" {
		return errors.New("模板必须指定默认版本")
	}
	if !ociTagPattern.MatchString(t.DefaultVersion) {
		return fmt.Errorf("默认版本 %q 不是合法镜像标签", t.DefaultVersion)
	}
	if len(t.Versions) < 1 || len(t.Versions) > 20 {
		return errors.New("版本列表必须包含 1～20 个版本")
	}
	seenVersions := make(map[string]bool, len(t.Versions))
	for _, version := range t.Versions {
		if !ociTagPattern.MatchString(version) {
			return fmt.Errorf("版本 %q 不是合法镜像标签", version)
		}
		if seenVersions[version] {
			return fmt.Errorf("版本 %q 重复", version)
		}
		seenVersions[version] = true
	}
	if !slices.Contains(t.Versions, t.DefaultVersion) {
		return fmt.Errorf("默认版本 %q 不在版本列表内", t.DefaultVersion)
	}

	if t.ImageTemplate == "" {
		return errors.New("模板必须指定镜像模板")
	}
	if len(t.ImageTemplate) > 256 {
		return errors.New("镜像模板最长 256 个字符")
	}
	for _, r := range t.ImageTemplate {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("镜像模板不能包含空白或控制字符")
		}
	}
	imageRef := strings.ReplaceAll(t.ImageTemplate, "{{version}}", t.DefaultVersion)
	if imageRef == "" || strings.HasPrefix(imageRef, "/") || strings.HasSuffix(imageRef, "/") {
		return fmt.Errorf("镜像引用 %q 不是合法的 OCI 镜像引用", imageRef)
	}

	switch t.RuntimeType {
	case runtimeconfig.TypeHTTP, runtimeconfig.TypeTCP, runtimeconfig.TypeWorker:
	default:
		return errors.New("运行类型必须为 HTTP、TCP 或 WORKER")
	}

	if err := validateBackupSpec(t.Backup, t.Variables); err != nil {
		return err
	}

	// Final structural invariant: the template must build a valid, confirmed
	// runtime config from its defaults alone.
	built, err := BuildDeployConfig(t, DeployOptions{
		InternalHost:  "app-default.prod-default.svc.cluster.local",
		DefaultDomain: "app-demo.example.test",
	}, nil)
	if err != nil {
		return fmt.Errorf("模板默认配置无法构建可部署运行配置: %w", err)
	}
	if _, err := runtimeconfig.Validate(built.RuntimeInput); err != nil {
		return fmt.Errorf("模板默认配置未通过运行配置校验: %w", err)
	}
	return nil
}

// MarshalSpecJSON encodes the declarative template spec into compact JSON as
// persisted in catalog_templates.spec.
func MarshalSpecJSON(t Template) ([]byte, error) {
	return json.Marshal(t)
}

// UnmarshalSpecJSON decodes a declarative template spec from JSON and returns
// a fully independent, validated template. Unknown fields are tolerated so
// new optional spec fields stay backward compatible; structurally invalid or
// undeployable specs are rejected through ValidateTemplate.
func UnmarshalSpecJSON(data []byte) (Template, error) {
	var t Template
	if err := json.Unmarshal(data, &t); err != nil {
		return Template{}, fmt.Errorf("模板 JSON 解析失败: %w", err)
	}
	if err := ValidateTemplate(t); err != nil {
		return Template{}, err
	}
	return t.clone(), nil
}

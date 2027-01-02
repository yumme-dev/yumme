package runtimeconfig

import (
	"errors"
	"net"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/yumme-dev/yumme/internal/lib/cronexpr"
)

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var volumeName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var domainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var extraPortName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,14}$`)

// MaxUserDomains caps user-configured custom domains on a runtime config.
const MaxUserDomains = 10

// MaxReleaseDomains caps materialized release domains: up to MaxUserDomains
// custom domains plus one platform default domain for HTTP workloads.
const MaxReleaseDomains = MaxUserDomains + 1

func DefaultInput() Input {
	return Input{Type: TypeHTTP, Port: 8080, Probe: Probe{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}, Resources: Resources{CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512}, Replicas: DefaultReplicas}
}

func Validate(input Input) (Input, error) {
	switch input.Type {
	case TypeHTTP, TypeTCP, TypeWorker, TypeCronJob:
	default:
		return input, errors.New("运行类型必须为HTTP、TCP、后台进程或定时任务")
	}
	// Validate against private copies of the optional pointer structs so the
	// default normalizations below (hook TimeoutSeconds=300, cron
	// ConcurrencyPolicy="Forbid") never mutate the caller's structs in place.
	if input.PreDeployHook != nil {
		hook := *input.PreDeployHook
		hook.Command = slices.Clone(input.PreDeployHook.Command)
		hook.Args = slices.Clone(input.PreDeployHook.Args)
		input.PreDeployHook = &hook
	}
	if input.Cron != nil {
		cron := *input.Cron
		input.Cron = &cron
	}
	// Pre-deploy hooks apply to HTTP, TCP and WORKER alike; CRONJOB rejects
	// them entirely (checked inside its branch).
	if input.Type != TypeCronJob {
		if err := validatePreDeployHook(input.PreDeployHook); err != nil {
			return input, err
		}
	}
	if input.ExpectedRevision < 0 {
		return input, errors.New("配置版本不能为负数")
	}
	if input.Type != TypeCronJob && input.Cron != nil {
		return input, errors.New("只有定时任务能配置调度表达式")
	}
	if input.Type == TypeHTTP {
		if input.Port < 1 || input.Port > 65535 {
			return input, errors.New("HTTP容器端口必须为1～65535")
		}
		if input.Probe.Path == "" || !strings.HasPrefix(input.Probe.Path, "/") || strings.ContainsAny(input.Probe.Path, "?#\r\n\x00") || len(input.Probe.Path) > 1024 {
			return input, errors.New("探针路径必须为不含查询或片段的绝对HTTP路径")
		}
		if !validProbeTiming(input.Probe) {
			return input, errors.New("探针时间或失败阈值超出允许范围")
		}
		if err := validateProbeOverrides(input.Type, input.Probe); err != nil {
			return input, err
		}
		if err := validateExtraPorts(input.Port, input.ExtraPorts); err != nil {
			return input, err
		}
	} else if input.Type == TypeTCP {
		// TCP services are strictly internal: ClusterIP only, no public Ingress,
		// therefore no domain and no HTTP probe path (readiness uses TCPSocket).
		if input.Port < 1 || input.Port > 65535 {
			return input, errors.New("TCP容器端口必须为1～65535")
		}
		if len(input.Domains) > 0 {
			return input, errors.New("TCP服务为内部服务，不能绑定域名")
		}
		if input.Probe.Path != "" {
			return input, errors.New("TCP服务使用TCP探针，不能配置HTTP路径")
		}
		if input.Probe.PeriodSeconds == 0 && input.Probe.TimeoutSeconds == 0 && input.Probe.FailureThreshold == 0 {
			input.Probe.PeriodSeconds = 10
			input.Probe.TimeoutSeconds = 2
			input.Probe.FailureThreshold = 3
		}
		if !validProbeTiming(input.Probe) {
			return input, errors.New("探针时间或失败阈值超出允许范围")
		}
		if err := validateProbeOverrides(input.Type, input.Probe); err != nil {
			return input, err
		}
		if err := validateExtraPorts(input.Port, input.ExtraPorts); err != nil {
			return input, err
		}
	} else if input.Type == TypeCronJob {
		// CronJob workloads are strictly scheduled batch processes: no long-running
		// service surface, no probes, no pre-deploy hook.
		if input.Port != 0 || input.Probe.Path != "" || input.Probe.Readiness != nil || input.Probe.Liveness != nil || input.Probe.Startup != nil || len(input.Domains) > 0 || len(input.ExtraPorts) > 0 {
			return input, errors.New("定时任务不能配置端口、探针、域名、附加端口或探针覆盖")
		}
		if input.PreDeployHook != nil {
			return input, errors.New("定时任务不能配置预部署钩子")
		}
		if input.Replicas != 0 && input.Replicas != 1 {
			return input, errors.New("定时任务副本数只能为1")
		}
		if input.Cron == nil {
			return input, errors.New("定时任务必须配置调度表达式")
		}
		if _, err := cronexpr.Parse(input.Cron.Schedule); err != nil {
			return input, errors.New("调度表达式必须为5段cron表达式")
		}
		switch input.Cron.ConcurrencyPolicy {
		case "":
			input.Cron.ConcurrencyPolicy = "Forbid"
		case "Allow", "Forbid", "Replace":
		default:
			return input, errors.New("并发策略只允许Allow、Forbid或Replace")
		}
		if err := validateCronTimeZone(input.Cron.TimeZone); err != nil {
			return input, err
		}
		if (input.Cron.ActiveDeadlineSeconds != 0 && (input.Cron.ActiveDeadlineSeconds < 10 || input.Cron.ActiveDeadlineSeconds > 86400)) ||
			(input.Cron.StartingDeadlineSeconds != 0 && (input.Cron.StartingDeadlineSeconds < 10 || input.Cron.StartingDeadlineSeconds > 86400)) {
			return input, errors.New("调度或运行截止时间必须为0或10～86400秒")
		}
		if input.Cron.SuccessfulJobsHistoryLimit < 0 || input.Cron.SuccessfulJobsHistoryLimit > 20 || input.Cron.FailedJobsHistoryLimit < 0 || input.Cron.FailedJobsHistoryLimit > 20 {
			return input, errors.New("历史任务保留数量必须为0～20")
		}
	} else {
		if input.Port != 0 || input.Probe.Path != "" || input.Probe.Readiness != nil || input.Probe.Liveness != nil || input.Probe.Startup != nil || len(input.Domains) > 0 || len(input.ExtraPorts) > 0 {
			return input, errors.New("后台进程不能配置HTTP端口、探针、域名或附加端口")
		}
	}
	r := input.Resources
	if r.CPURequestMilli < 10 || r.CPULimitMilli < r.CPURequestMilli || r.CPULimitMilli > 16000 || r.MemoryRequestMiB < 32 || r.MemoryLimitMiB < r.MemoryRequestMiB || r.MemoryLimitMiB > 32768 {
		return input, errors.New("资源请求必须小于限制，CPU最多16核、内存最多32GiB；实际还受实例配额约束")
	}
	// Replicas: an omitted (0) count normalizes to the default; the accepted
	// range must stay in sync with the application_releases.replicas CHECK
	// constraint. Read-write-once volumes stay limited to a single replica to
	// avoid multi-node RWO mount conflicts.
	if input.Replicas == 0 {
		input.Replicas = DefaultReplicas
	}
	if input.Replicas < MinReplicas || input.Replicas > MaxReplicas {
		return input, errors.New("副本数必须为1～16")
	}
	if len(input.Volumes) > 0 && input.Replicas > 1 {
		return input, errors.New("挂载持久卷的应用暂仅支持 1 副本，避免 RWO 卷多节点挂载冲突")
	}
	if len(input.Command) > 64 || len(input.Args) > 128 {
		return input, errors.New("启动命令或参数过多")
	}
	for _, part := range append(slices.Clone(input.Command), input.Args...) {
		if len(part) > 8192 || !utf8.ValidString(part) || strings.ContainsRune(part, 0) {
			return input, errors.New("启动参数格式无效")
		}
	}
	if len(input.Variables) > 200 || len(input.Files) > 50 || len(input.Volumes) > 10 || len(input.Domains) > MaxUserDomains {
		return input, errors.New("变量、文件、卷或域名数量超过限制")
	}
	seen := make(map[string]bool)
	var total int
	for _, v := range input.Variables {
		if !variableName.MatchString(v.Name) || seen[v.Name] {
			return input, errors.New("变量名称格式无效或重复")
		}
		seen[v.Name] = true
		if !utf8.ValidString(v.Value) || strings.ContainsRune(v.Value, 0) || len(v.Value) > 65536 {
			return input, errors.New("变量值格式无效或超过64KiB")
		}
		if v.KeepExisting && (!v.Sensitive || v.Value != "") {
			return input, errors.New("保留旧秘密时不得传入新值，且必须为敏感变量")
		}
		total += len(v.Value)
	}
	mounts := make([]string, 0, len(input.Files)+len(input.Volumes))
	for _, f := range input.Files {
		if !validMount(f.Path) || !utf8.ValidString(f.Content) || strings.ContainsRune(f.Content, 0) || len(f.Content) > 1<<20 {
			return input, errors.New("配置文件路径或内容无效，单文件最多1MiB")
		}
		if f.KeepExisting && (!f.Sensitive || f.Content != "") {
			return input, errors.New("保留旧秘密文件时不能传入内容")
		}
		mounts = append(mounts, f.Path)
		total += len(f.Content)
	}
	if total > 2<<20 {
		return input, errors.New("配置内容总量超过2MiB")
	}
	seen = make(map[string]bool)
	for _, v := range input.Volumes {
		if !volumeName.MatchString(v.Name) || strings.HasSuffix(v.Name, "-") || seen[v.Name] || !validMount(v.MountPath) || v.SizeGiB < 1 || v.SizeGiB > 100 {
			return input, errors.New("卷名称、路径或容量无效")
		}
		seen[v.Name] = true
		mounts = append(mounts, v.MountPath)
	}
	seenMounts := make(map[string]bool, len(mounts))
	for _, mount := range mounts {
		if seenMounts[mount] {
			return input, errors.New("文件和卷挂载路径存在重叠")
		}
		seenMounts[mount] = true
	}
	for _, mount := range mounts {
		for parent := path.Dir(mount); parent != "/"; parent = path.Dir(parent) {
			if seenMounts[parent] {
				return input, errors.New("文件和卷挂载路径存在重叠")
			}
		}
	}
	seen = make(map[string]bool)
	for i, domain := range input.Domains {
		canonical, err := CanonicalDomain(domain)
		if err != nil {
			return input, err
		}
		if seen[canonical] {
			return input, errors.New("域名重复")
		}
		seen[canonical] = true
		input.Domains[i] = canonical
	}
	return input, nil
}

// validProbeTiming reports whether the probe timing fields are within the
// allowed ranges shared by HTTP and TCP runtime types.
func validProbeTiming(p Probe) bool {
	return p.InitialDelaySeconds >= 0 && p.InitialDelaySeconds <= 600 &&
		p.PeriodSeconds >= 1 && p.PeriodSeconds <= 300 &&
		p.TimeoutSeconds >= 1 && p.TimeoutSeconds <= 30 &&
		p.FailureThreshold >= 1 && p.FailureThreshold <= 30
}

func validProbePath(value string) bool {
	return value != "" && strings.HasPrefix(value, "/") && !strings.ContainsAny(value, "?#\r\n\x00") && len(value) <= 1024
}

func validateProbeOverride(runtimeType string, ov *ProbeOverride) error {
	if ov == nil {
		return nil
	}
	if runtimeType == TypeWorker {
		return errors.New("后台进程不能配置探针覆盖")
	}
	if ov.Disabled {
		return nil
	}
	if runtimeType == TypeHTTP {
		if ov.Path != "" && !validProbePath(ov.Path) {
			return errors.New("探针路径必须为不含查询或片段的绝对HTTP路径")
		}
	} else if ov.Path != "" {
		return errors.New("TCP服务使用TCP探针，不能配置HTTP路径")
	}
	if ov.InitialDelaySeconds < 0 || ov.InitialDelaySeconds > 600 ||
		(ov.PeriodSeconds != 0 && (ov.PeriodSeconds < 1 || ov.PeriodSeconds > 300)) ||
		(ov.TimeoutSeconds != 0 && (ov.TimeoutSeconds < 1 || ov.TimeoutSeconds > 30)) ||
		(ov.FailureThreshold != 0 && (ov.FailureThreshold < 1 || ov.FailureThreshold > 30)) {
		return errors.New("探针时间或失败阈值超出允许范围")
	}
	return nil
}

func validateProbeOverrides(runtimeType string, p Probe) error {
	for _, ov := range []*ProbeOverride{p.Readiness, p.Liveness, p.Startup} {
		if err := validateProbeOverride(runtimeType, ov); err != nil {
			return err
		}
	}
	return nil
}

// ResolveProbes computes the effective readiness, liveness, and startup probes
// for a runtime config view. A nil return value means that probe is disabled or
// not applicable (e.g. WORKER). Without overrides, behavior matches the
// historical single-probe contract with startup failureThreshold defaulting to 30.
func ResolveProbes(v View) (readiness, liveness, startup *ResolvedProbe) {
	if v.Type != TypeHTTP && v.Type != TypeTCP {
		return nil, nil, nil
	}
	readiness = resolveSingleProbe(v.Probe, v.Probe.Readiness, 0)
	liveness = resolveSingleProbe(v.Probe, v.Probe.Liveness, 0)
	startup = resolveSingleProbe(v.Probe, v.Probe.Startup, 30)
	return readiness, liveness, startup
}

func resolveSingleProbe(base Probe, ov *ProbeOverride, defaultFailureThreshold int32) *ResolvedProbe {
	if ov != nil && ov.Disabled {
		return nil
	}
	res := &ResolvedProbe{
		Path:                base.Path,
		InitialDelaySeconds: base.InitialDelaySeconds,
		PeriodSeconds:       base.PeriodSeconds,
		TimeoutSeconds:      base.TimeoutSeconds,
		FailureThreshold:    base.FailureThreshold,
	}
	if defaultFailureThreshold > 0 {
		res.FailureThreshold = defaultFailureThreshold
	}
	if ov != nil {
		if ov.Path != "" {
			res.Path = ov.Path
		}
		if ov.InitialDelaySeconds > 0 {
			res.InitialDelaySeconds = ov.InitialDelaySeconds
		}
		if ov.PeriodSeconds > 0 {
			res.PeriodSeconds = ov.PeriodSeconds
		}
		if ov.TimeoutSeconds > 0 {
			res.TimeoutSeconds = ov.TimeoutSeconds
		}
		if ov.FailureThreshold > 0 {
			res.FailureThreshold = ov.FailureThreshold
		}
	}
	return res
}

// validateExtraPorts checks the additional ClusterIP ports allowed on HTTP
// and TCP services: at most 8 entries with unique Kubernetes port names
// (lowercase, max 15 chars, no reserved primary names) and unique port
// numbers different from the primary container port.
func validateExtraPorts(primary int32, extra []ExtraPort) error {
	if len(extra) > 8 {
		return errors.New("附加端口最多8个")
	}
	names := make(map[string]bool, len(extra))
	ports := make(map[int32]bool, len(extra))
	for _, p := range extra {
		if !extraPortName.MatchString(p.Name) || strings.HasSuffix(p.Name, "-") || p.Name == "http" || p.Name == "tcp" || names[p.Name] {
			return errors.New("附加端口名称无效、为保留名称或重复")
		}
		if p.Port < 1 || p.Port > 65535 || p.Port == primary || ports[p.Port] {
			return errors.New("附加端口号无效、与主端口重复或重复")
		}
		names[p.Name] = true
		ports[p.Port] = true
	}
	return nil
}

// validateCronTimeZone validates the optional IANA time zone of a CronJob
// schedule: "Local" is never accepted (it would make the schedule depend on
// the node's local zone), whitespace/NUL and over-long names fail closed,
// and any other value must resolve via time.LoadLocation.
func validateCronTimeZone(value string) error {
	if value == "" {
		return nil
	}
	if value == "Local" || len(value) > 64 || strings.TrimSpace(value) == "" || strings.ContainsAny(value, " \t\r\n\x00") {
		return errors.New("时区必须为有效的IANA时区名称")
	}
	if _, err := time.LoadLocation(value); err != nil {
		return errors.New("时区必须为有效的IANA时区名称")
	}
	return nil
}

// validatePreDeployHook validates the optional pre-deployment hook contract
// for HTTP/TCP/WORKER workloads: a 1..64 command with a non-blank argv[0], up
// to 128 args, each part bounded at 8 KiB of valid UTF-8 without NUL, a
// timeout of 0 (defaulting to 300s) or 10..1800s, and an optional clean
// absolute POSIX working directory (path.Clean already rejects any remaining
// ".." path elements).
func validatePreDeployHook(hook *PreDeployHook) error {
	if hook == nil {
		return nil
	}
	if len(hook.Command) < 1 || len(hook.Command) > 64 || strings.TrimSpace(hook.Command[0]) == "" {
		return errors.New("预部署钩子命令必须为1～64个元素且首个元素非空白")
	}
	if len(hook.Args) > 128 {
		return errors.New("预部署钩子参数过多")
	}
	for _, part := range append(slices.Clone(hook.Command), hook.Args...) {
		if len(part) > 8192 || !utf8.ValidString(part) || strings.ContainsRune(part, 0) {
			return errors.New("预部署钩子命令或参数格式无效")
		}
	}
	if hook.TimeoutSeconds == 0 {
		hook.TimeoutSeconds = 300
	}
	if hook.TimeoutSeconds < 10 || hook.TimeoutSeconds > 1800 {
		return errors.New("预部署钩子超时必须为10～1800秒")
	}
	if hook.WorkingDir == "" {
		return nil
	}
	if len(hook.WorkingDir) > 512 || strings.ContainsAny(hook.WorkingDir, "\x00\r\n") || !path.IsAbs(hook.WorkingDir) || path.Clean(hook.WorkingDir) != hook.WorkingDir {
		return errors.New("预部署钩子工作目录必须为干净的绝对POSIX路径")
	}
	return nil
}

func validMount(value string) bool {
	if !path.IsAbs(value) || path.Clean(value) != value || value == "/" || len(value) > 1024 || strings.ContainsAny(value, "\\:\x00") {
		return false
	}
	for _, forbidden := range []string{"/proc", "/sys", "/dev", "/var/run/secrets"} {
		if value == forbidden || strings.HasPrefix(value, forbidden+"/") {
			return false
		}
	}
	return true
}

// CanonicalDomain 将域名统一为 IDNA ASCII 格式，并检查域名标签。
func CanonicalDomain(value string) (string, error) {
	value = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if strings.ContainsAny(value, "/:@*?#\x00") || net.ParseIP(value) != nil {
		return "", errors.New("域名必须为完整DNS名称，不支持IP、通配符或URL")
	}
	ascii, err := idna.Lookup.ToASCII(value)
	if err != nil || len(ascii) > 253 || net.ParseIP(ascii) != nil {
		return "", errors.New("域名格式无效")
	}
	labels := strings.Split(ascii, ".")
	if len(labels) < 2 {
		return "", errors.New("域名必须为完整DNS名称")
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return "", errors.New("域名格式无效")
		}
	}
	if slices.Contains([]string{"localhost", "local", "internal", "test", "invalid"}, labels[len(labels)-1]) {
		return "", errors.New("不支持保留或本地域名")
	}
	return ascii, nil
}

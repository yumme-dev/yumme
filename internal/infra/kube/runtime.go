package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Release 是控制面已验证、不可变的发布快照。Placement不得由应用输入或当前默认策略重新计算。
type Release struct {
	ID, WorkspaceID, ApplicationID, Image string
	// SpaceSlug, AppName, and EnvironmentSlug derive runtime resource naming:
	// runtime namespace <environment_slug>-<space_slug> (defaulting empty
	// environment to prod) and Deployment/Service <app_name>-<deployment_name>.
	SpaceSlug, AppName string
	// EnvironmentSlug is tagged with omitempty so legacy prod releases without
	// an explicit slug keep the exact same JSON snapshot fingerprint.
	EnvironmentSlug string `json:"environmentSlug,omitempty"`
	// DeploymentName selects the deployment slot ("default" when empty, via
	// EffectiveDeploymentName). Runtime ownership requires the exact
	// yumme.dev/deployment label on every owned object, so two deployments of
	// one application in the same namespace stay fully isolated.
	DeploymentName string `json:"deploymentName,omitempty"`
	ConfigRevision int64
	Placement      NodeTarget
	// DirectImage marks externally supplied OCI image references (e.g. nginx:alpine).
	// Tagged with omitempty so existing v0.1.0 build-artifact releases keep the
	// exact same JSON snapshot fingerprint across upgrades.
	DirectImage bool `json:"directImage,omitempty"`
	// Replicas is the desired replica count frozen by the control plane. The
	// omitempty tag keeps releases without an explicit count (legacy snapshots
	// and the Stop path) on their historical fingerprint; EffectiveReplicas
	// normalizes an omitted count to the default (1).
	Replicas int32 `json:"replicas,omitempty"`
	// Platform is the frozen execution platform ("linux/amd64" or
	// "linux/arm64"). Empty keeps the historical linux/amd64 scheduling so
	// legacy releases and legacy commands fingerprint unchanged.
	Platform string `json:"platform,omitempty"`
	// 拉取凭据只供受限worker内部使用，不参与快照公开序列化。
	// 凭据轮换不再携带版本号：发布快照只冻结拉取密钥本身，停止/恢复
	// 路径不依赖任何历史凭据事实。
	RegistryDockerConfig []byte `json:"-"`
}
type RuntimeChange struct {
	Release            Release
	OperationID        string
	ExpectedGeneration int64
}

// GenerationGuard 必须查询控制面的当前持久期望态；每个写API之前都会调用。
// 控制面仍须串行化同一应用的操作/在途调用，本接口不假装跨数据库和Kubernetes具备分布式事务。
type GenerationGuard interface {
	Check(context.Context, RuntimeChange) error
}
type Runtime struct {
	adapter *Adapter
	guard   GenerationGuard
}

func (a *Adapter) Runtime(guard GenerationGuard) (*Runtime, error) {
	if guard == nil {
		return nil, fmt.Errorf("%w: 缺少控制面generation校验", ErrInvalid)
	}
	return &Runtime{adapter: a, guard: guard}, nil
}
func (c RuntimeChange) validate() error {
	for _, id := range []string{c.Release.ID, c.Release.WorkspaceID, c.Release.ApplicationID, c.OperationID, string(c.Release.Placement.UID)} {
		if !validIdentity(id) {
			return ErrInvalid
		}
	}
	if c.Release.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(c.Release.EnvironmentSlug) {
		return fmt.Errorf("%w: environment_slug", ErrInvalid)
	}
	if c.Release.SpaceSlug != "" && !naming.ValidWorkspaceSlug(c.Release.SpaceSlug) {
		return fmt.Errorf("%w: space_slug", ErrInvalid)
	}
	if c.Release.DeploymentName != "" && !naming.ValidDeploymentSlug(c.Release.DeploymentName) {
		return fmt.Errorf("%w: deployment_name", ErrInvalid)
	}
	if c.ExpectedGeneration < 1 || c.Release.ConfigRevision < 1 {
		return fmt.Errorf("%w: generation/revision", ErrInvalid)
	}
	if c.Release.DirectImage {
		// 直接镜像发布放宽为合法 OCI 引用：引用在集群侧解析，不要求 digest 钉住。
		if _, err := name.ParseReference(c.Release.Image); err != nil {
			return fmt.Errorf("%w: 直接镜像引用不合法", ErrInvalid)
		}
	} else if !pinnedImage(c.Release.Image) {
		return fmt.Errorf("%w: generation/revision/镜像digest", ErrInvalid)
	}
	if len(c.Release.RegistryDockerConfig) > 256<<10 || (len(c.Release.RegistryDockerConfig) > 0 && !json.Valid(c.Release.RegistryDockerConfig)) {
		return ErrInvalid
	}
	return nil
}

// EffectiveReplicas normalizes an omitted replica count to the default (1),
// matching the runtimeconfig contract enforced by the control plane.
func (r Release) EffectiveReplicas() int32 { return runtimeconfig.EffectiveReplicas(r.Replicas) }

// EffectiveDeploymentName normalizes an omitted deployment slot to the
// built-in "default" deployment; it is the single source of truth for the
// yumme.dev/deployment ownership label on every runtime object.
func (r Release) EffectiveDeploymentName() string {
	return naming.NormalizeDeploymentSlug(r.DeploymentName)
}

// DeployedNameForRelease derives the canonical Deployment/Service/Ingress
// name for a release: <app_name>-<deployment>, falling back to the ID-derived
// historical base name when the command carries no application name.
func DeployedNameForRelease(r Release) string {
	base := r.AppName
	if base == "" {
		base = AppName(r.ApplicationID)
	}
	return DeployedNameFor(base, r.DeploymentName)
}

func runtimeLabels(c RuntimeChange) map[string]string {
	l := labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName)
	l[LabelRelease] = c.Release.ID
	l[LabelOperation] = c.OperationID
	l[LabelGeneration] = strconv.FormatInt(c.ExpectedGeneration, 10)
	return l
}
func (r *Runtime) before(ctx context.Context, c RuntimeChange) error {
	if err := c.validate(); err != nil {
		return err
	}
	if err := r.guard.Check(ctx, c); err != nil {
		return err
	}
	return r.adapter.checkNodeIdentity(ctx, c.Release.Placement)
}
func runtimeOwned(meta metav1.Object, c RuntimeChange) error {
	if err := owns(meta, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), ""); err != nil {
		return err
	}
	gen, err := strconv.ParseInt(meta.GetLabels()[LabelGeneration], 10, 64)
	if err != nil || gen > c.ExpectedGeneration {
		return ErrGeneration
	}
	if gen == c.ExpectedGeneration && (meta.GetLabels()[LabelOperation] != c.OperationID || meta.GetLabels()[LabelRelease] != c.Release.ID) {
		return ErrOwnership
	}
	return nil
}
func runtimeMeta(name, namespace string, c RuntimeChange) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: runtimeLabels(c)}
}

// putObject 使用typed client的GET/Create/Update，保留resourceVersion作为Kubernetes并发条件。
// AlreadyExists只重新读取核对，不换名、强制覆盖或跨应用接管。
func putObject[T metav1.Object](ctx context.Context, r *Runtime, c RuntimeChange, want T, get func(context.Context, string, metav1.GetOptions) (T, error), create func(context.Context, T, metav1.CreateOptions) (T, error), update func(context.Context, T, metav1.UpdateOptions) (T, error), same func(T, T) bool) (T, error) {
	var zero T
	if _, ok := any(want).(*corev1.PersistentVolumeClaim); ok {
		want.SetLabels(labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName))
	}
	got, err := get(ctx, want.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err = r.before(ctx, c); err != nil {
			return zero, err
		}
		got, err = create(ctx, want, metav1.CreateOptions{})
		if !apierrors.IsAlreadyExists(err) {
			return got, err
		}
		got, err = get(ctx, want.GetName(), metav1.GetOptions{})
	}
	if err != nil {
		return zero, err
	}
	switch any(want).(type) {
	case *corev1.PersistentVolumeClaim:
		err = owns(got, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), "")
	case *corev1.Secret, *corev1.ConfigMap:
		err = owns(got, labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName), "")
		if err == nil && got.GetLabels()[LabelRelease] != c.Release.ID {
			err = ErrOwnership
		}
	default:
		err = runtimeOwned(got, c)
	}
	if err != nil {
		return zero, err
	}
	if same != nil {
		if !same(got, want) {
			return zero, ErrOwnership
		}
		return got, nil
	}
	want.SetResourceVersion(got.GetResourceVersion())
	want.SetUID(got.GetUID())
	if err = r.before(ctx, c); err != nil {
		return zero, err
	}
	return update(ctx, want, metav1.UpdateOptions{})
}
func validateMaterialized(c RuntimeChange, m runtimeconfig.Materialized) error {
	v := m.View
	if v.WorkspaceID != c.Release.WorkspaceID || v.ApplicationID != c.Release.ApplicationID || v.Revision != c.Release.ConfigRevision || !v.Confirmed {
		return fmt.Errorf("%w: release与配置版本不一致", ErrInvalid)
	}
	// Replicas rides into the shared contract validation so the worker side
	// re-enforces the 1..16 bounds and the read-write-once volume exclusivity
	// (fail closed) even when the control plane validation regresses. The
	// pre-deploy hook and cron schedule ride along for the same reason.
	// Pass nil Domains into user-input validation (capped at MaxUserDomains=10)
	// and validate the materialized release domain list separately so HTTP
	// releases with 10 distinct custom domains plus 1 platform default domain
	// (11 total) pass fail-closed parity checks.
	input := runtimeconfig.Input{Type: v.Type, Port: v.Port, Probe: v.Probe, Command: slices.Clone(v.Command), Args: slices.Clone(v.Args), Volumes: slices.Clone(v.Volumes), Domains: nil, ExtraPorts: slices.Clone(v.ExtraPorts), PreDeployHook: v.PreDeployHook, Cron: v.Cron, Resources: v.Resources, Replicas: v.Replicas, Confirmed: v.Confirmed}
	if len(m.Variables) != len(v.Variables) || len(m.Files) != len(v.Files) {
		return fmt.Errorf("%w: materialized字段数量不一致", ErrInvalid)
	}
	for _, variable := range v.Variables {
		value, ok := m.Variables[variable.Name]
		if !ok || !variable.Configured {
			return ErrInvalid
		}
		input.Variables = append(input.Variables, runtimeconfig.VariableInput{Name: variable.Name, Value: value, Sensitive: variable.Sensitive})
	}
	for _, file := range v.Files {
		value, ok := m.Files[file.Path]
		if !ok || !file.Configured {
			return ErrInvalid
		}
		input.Files = append(input.Files, runtimeconfig.FileInput{Path: file.Path, Content: value, Sensitive: file.Sensitive})
	}
	if _, err := runtimeconfig.Validate(input); err != nil {
		return err
	}
	if err := runtimeconfig.ValidateReleaseDomains(v.Type, v.Domains); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	// The frozen release replica count must agree with the materialized view
	// whenever the command carries one; disagreement means a stale or mixed
	// command and must never reach the cluster.
	if c.Release.Replicas > 0 && c.Release.EffectiveReplicas() != runtimeconfig.EffectiveReplicas(v.Replicas) {
		return fmt.Errorf("%w: release副本数与配置版本不一致", ErrInvalid)
	}
	return nil
}
func runtimeResources(v runtimeconfig.Resources) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(v.CPURequestMilli, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(v.MemoryRequestMiB<<20, resource.BinarySI), corev1.ResourceEphemeralStorage: resource.MustParse("128Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(v.CPULimitMilli, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(v.MemoryLimitMiB<<20, resource.BinarySI), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}}
}
func httpProbe(port int32, p *runtimeconfig.ResolvedProbe) *corev1.Probe {
	if p == nil {
		return nil
	}
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: p.Path, Port: intstr.FromInt32(port)}}, InitialDelaySeconds: p.InitialDelaySeconds, PeriodSeconds: p.PeriodSeconds, TimeoutSeconds: p.TimeoutSeconds, FailureThreshold: p.FailureThreshold}
}

// tcpProbe builds a TCPSocket probe against the container port named "tcp".
// Zero probe timings fall back to PeriodSeconds=10, TimeoutSeconds=2 and
// FailureThreshold=3, matching the runtimeconfig defaults for TCP services
// so catalog templates need no explicit timing configuration.
func tcpProbe(p *runtimeconfig.ResolvedProbe) *corev1.Probe {
	if p == nil {
		return nil
	}
	period, timeout, failure := p.PeriodSeconds, p.TimeoutSeconds, p.FailureThreshold
	if period == 0 {
		period = 10
	}
	if timeout == 0 {
		timeout = 2
	}
	if failure == 0 {
		failure = 3
	}
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("tcp")}}, InitialDelaySeconds: p.InitialDelaySeconds, PeriodSeconds: period, TimeoutSeconds: timeout, FailureThreshold: failure}
}

// extraPorts appends the additional internal ClusterIP ports to the container
// and Service port lists. Extra ports never touch Ingress: they are reachable
// only inside the runtime namespace (dual-port middleware such as Pulsar or
// RustFS console); the "http"/"tcp" names are reserved by validation.
func extraPorts(v runtimeconfig.View, containerPorts []corev1.ContainerPort, servicePorts []corev1.ServicePort) ([]corev1.ContainerPort, []corev1.ServicePort) {
	for _, ep := range v.ExtraPorts {
		containerPorts = append(containerPorts, corev1.ContainerPort{Name: ep.Name, ContainerPort: ep.Port})
		servicePorts = append(servicePorts, corev1.ServicePort{Name: ep.Name, Port: ep.Port, TargetPort: intstr.FromString(ep.Name)})
	}
	return containerPorts, servicePorts
}

type runtimeObjects struct {
	deployment *appsv1.Deployment
	configMap  *corev1.ConfigMap
	secret     *corev1.Secret
	pullSecret *corev1.Secret
	pvcs       []*corev1.PersistentVolumeClaim
	service    *corev1.Service
	ingress    *networkingv1.Ingress
}

// Route 仅接受控制面已核验占用的域名/TLS Secret引用，不允许用户传任意Ingress注解。
type Route struct {
	Hosts         []string
	TLSSecretName string
	HTTPS         bool
}

// releaseConfigObjects bundles the release-scoped configuration objects
// (ConfigMap, Secret, optional pull Secret) plus the derived container env,
// file volumes and mounts shared by Deployments, pre-deploy hook Jobs and
// CronJobs. Sensitive values only ever land in the Secret; PVC claims are
// built separately because they need the adapter's StorageClass.
type releaseConfigObjects struct {
	configMap  *corev1.ConfigMap
	secret     *corev1.Secret
	pullSecret *corev1.Secret
	env        []corev1.EnvVar
	volumes    []corev1.Volume
	mounts     []corev1.VolumeMount
}

// releaseConfig builds the release-scoped ConfigMap/Secret/pull Secret and
// the derived container env/file volumes from the materialized snapshot.
// Kubernetes单个Secret/ConfigMap有1MiB上限；提前拒绝而不是在变更一半后失败。
func (a *Adapter) releaseConfig(c RuntimeChange, m runtimeconfig.Materialized, ns string) (releaseConfigObjects, error) {
	cfg := releaseConfigObjects{}
	if err := runtimeconfig.ValidateMaterialized(m); err != nil {
		return cfg, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	v := m.View
	name := DeployedNameForRelease(c.Release)
	configName := name + "-" + shortHash(c.Release.ID)[:12]
	cm := &corev1.ConfigMap{ObjectMeta: runtimeMeta(configName, ns, c), Immutable: ptr(true), Data: map[string]string{}}
	secret := &corev1.Secret{ObjectMeta: runtimeMeta(configName, ns, c), Immutable: ptr(true), Type: corev1.SecretTypeOpaque, Data: map[string][]byte{}}
	cm.Annotations = map[string]string{annotationSnapshot: fingerprint(c.Release)}
	secret.Annotations = map[string]string{annotationSnapshot: fingerprint(c.Release)}
	if len(c.Release.RegistryDockerConfig) > 0 {
		pullName := configName + "-pull"
		cfg.pullSecret = &corev1.Secret{ObjectMeta: runtimeMeta(pullName, ns, c), Type: corev1.SecretTypeDockerConfigJson, Immutable: ptr(true), Data: map[string][]byte{corev1.DockerConfigJsonKey: slices.Clone(c.Release.RegistryDockerConfig)}}
		cfg.pullSecret.Annotations = map[string]string{annotationSnapshot: fingerprint(c.Release)}
	}
	for _, variable := range v.Variables {
		env := corev1.EnvVar{Name: variable.Name}
		if variable.Sensitive {
			key := "env-" + variable.Name
			secret.Data[key] = []byte(m.Variables[variable.Name])
			env.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: configName}, Key: key}}
		} else {
			env.Value = m.Variables[variable.Name]
		}
		cfg.env = append(cfg.env, env)
	}
	for i, file := range v.Files {
		key := fmt.Sprintf("file-%d", i)
		volName := key
		volume := corev1.Volume{Name: volName}
		if file.Sensitive {
			secret.Data[key] = []byte(m.Files[file.Path])
			volume.Secret = &corev1.SecretVolumeSource{SecretName: configName, DefaultMode: ptr(int32(0440)), Items: []corev1.KeyToPath{{Key: key, Path: "content"}}}
		} else {
			cm.Data[key] = m.Files[file.Path]
			volume.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: configName}, DefaultMode: ptr(int32(0444)), Items: []corev1.KeyToPath{{Key: key, Path: "content"}}}
		}
		cfg.volumes = append(cfg.volumes, volume)
		cfg.mounts = append(cfg.mounts, corev1.VolumeMount{Name: volName, MountPath: file.Path, SubPath: "content", ReadOnly: true})
	}
	if len(secret.Data) > 0 {
		cfg.secret = secret
	}
	if len(cm.Data) > 0 {
		cfg.configMap = cm
	}
	return cfg, nil
}

// platformNodeSelector derives the scheduler NodeSelector for one release
// platform. An omitted platform keeps the default linux/amd64 selector.
func platformNodeSelector(releasePlatform string) (map[string]string, error) {
	osName, arch := "linux", "amd64"
	if releasePlatform != "" {
		parsedOS, parsedArch, ok := platform.Parse(releasePlatform)
		if !ok {
			return nil, fmt.Errorf("%w: 不支持的运行平台 %q", ErrInvalid, releasePlatform)
		}
		osName, arch = parsedOS, parsedArch
	}
	return map[string]string{"kubernetes.io/os": osName, "kubernetes.io/arch": arch}, nil
}

func (r *Runtime) objects(c RuntimeChange, m runtimeconfig.Materialized, route Route) (runtimeObjects, error) {
	a := r.adapter
	v := m.View
	ns := a.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	objects := runtimeObjects{}
	if v.Type == runtimeconfig.TypeCronJob {
		return objects, fmt.Errorf("%w: 定时任务应通过ApplyCronJob执行", ErrInvalid)
	}
	replicas := runtimeconfig.EffectiveReplicas(v.Replicas)
	// Fail closed even when the control-plane contract validation somehow
	// passed: read-write-once volumes cannot mount on multiple nodes.
	if len(v.Volumes) > 0 && replicas > 1 {
		return objects, fmt.Errorf("%w: 挂载持久卷的应用暂仅支持 1 副本", ErrInvalid)
	}
	cfg, err := a.releaseConfig(c, m, ns)
	if err != nil {
		return objects, err
	}
	objects.configMap, objects.secret, objects.pullSecret = cfg.configMap, cfg.secret, cfg.pullSecret
	container := corev1.Container{Name: "app", Image: c.Release.Image, ImagePullPolicy: corev1.PullIfNotPresent, Command: slices.Clone(v.Command), Args: slices.Clone(v.Args), Env: cfg.env,
		SecurityContext: containerSecurity(), Resources: runtimeResources(v.Resources)}
	pod := corev1.PodSpec{AutomountServiceAccountToken: ptr(false), SecurityContext: podSecurity(), EnableServiceLinks: ptr(false), RestartPolicy: corev1.RestartPolicyAlways}
	// Never pin NodeName: kube-scheduler spreads pods across every Ready node
	// matching the frozen release platform.
	nodeSelector, err := platformNodeSelector(c.Release.Platform)
	if err != nil {
		return objects, err
	}
	pod.NodeSelector = nodeSelector
	if objects.pullSecret != nil {
		pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: objects.pullSecret.Name}}
	}
	pod.Volumes = append(pod.Volumes, cfg.volumes...)
	container.VolumeMounts = append(container.VolumeMounts, cfg.mounts...)
	for _, volume := range v.Volumes {
		if a.config.StorageClass == "" {
			return objects, fmt.Errorf("%w: 未配置固定StorageClass", ErrNotReady)
		}
		claimName := name + "-pvc-" + volume.Name
		claimMeta := runtimeMeta(claimName, ns, c)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: claimMeta, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: ptr(a.config.StorageClass), Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(fmt.Sprintf("%dGi", volume.SizeGiB))}}}}
		objects.pvcs = append(objects.pvcs, claim)
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "pvc-" + volume.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "pvc-" + volume.Name, MountPath: volume.MountPath})
	}
	// Deployment and Service selectors include the deployment slot label so
	// traffic and ReplicaSets of one deployment never match another slot's pods.
	// The workload role label keeps hook/cron pods out of the app selector.
	selector := labelsForWorkload(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName, WorkloadRoleApp)
	strategy := appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType, RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: ptr(intstr.FromInt32(1)), MaxUnavailable: ptr(intstr.FromInt32(0))}}
	if len(v.Volumes) > 0 {
		strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	}
	if v.Type == runtimeconfig.TypeHTTP {
		containerPorts := []corev1.ContainerPort{{Name: "http", ContainerPort: v.Port}}
		servicePorts := []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}}
		containerPorts, servicePorts = extraPorts(v, containerPorts, servicePorts)
		container.Ports = containerPorts
		readiness, liveness, startup := runtimeconfig.ResolveProbes(v)
		container.ReadinessProbe = httpProbe(v.Port, readiness)
		container.LivenessProbe = httpProbe(v.Port, liveness)
		container.StartupProbe = httpProbe(v.Port, startup)
		objects.service = &corev1.Service{ObjectMeta: runtimeMeta(name, ns, c), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: selector, Ports: servicePorts}}
		if len(route.Hosts) == 0 {
			return objects, fmt.Errorf("%w: HTTP缺少控制面已分配入口", ErrInvalid)
		}
		ingress := &networkingv1.Ingress{ObjectMeta: runtimeMeta(name, ns, c)}
		if a.config.IngressClass != "" {
			ingress.Spec.IngressClassName = ptr(a.config.IngressClass)
		}
		hosts := slices.Clone(route.Hosts)
		slices.Sort(hosts)
		for i, host := range hosts {
			normalized, err := runtimeconfig.CanonicalDomain(host)
			if err != nil || normalized != host || (i > 0 && hosts[i-1] == host) {
				return objects, ErrInvalid
			}
			ingress.Spec.Rules = append(ingress.Spec.Rules, networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: ptr(networkingv1.PathTypePrefix), Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: name, Port: networkingv1.ServiceBackendPort{Name: "http"}}}}}}}})
		}
		for _, domain := range v.Domains {
			if !slices.Contains(hosts, domain) {
				return objects, fmt.Errorf("%w: 已绑定自定义域名未分配路由", ErrInvalid)
			}
		}
		if route.HTTPS {
			if len(validation.IsDNS1123Subdomain(route.TLSSecretName)) != 0 {
				return objects, fmt.Errorf("%w: HTTPS必须有受管预置证书Secret", ErrInvalid)
			}
			ingress.Spec.TLS = []networkingv1.IngressTLS{{Hosts: hosts, SecretName: route.TLSSecretName}}
		} else if route.TLSSecretName != "" {
			return objects, ErrInvalid
		} else if a.config.IngressCertResolver != "" {
			if ingress.Annotations == nil {
				ingress.Annotations = map[string]string{}
			}
			ingress.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = "web,websecure"
			ingress.Annotations["traefik.ingress.kubernetes.io/router.tls"] = "true"
			ingress.Annotations["traefik.ingress.kubernetes.io/router.tls.certresolver"] = a.config.IngressCertResolver
		}
		objects.ingress = ingress
	} else if v.Type == runtimeconfig.TypeTCP {
		// TCP services are strictly internal ClusterIP exposure: they never
		// create Ingress, so any route occupation is a control-plane bug.
		if len(route.Hosts) > 0 || route.HTTPS || route.TLSSecretName != "" {
			return objects, fmt.Errorf("%w: TCP服务不创建入口", ErrInvalid)
		}
		containerPorts := []corev1.ContainerPort{{Name: "tcp", ContainerPort: v.Port}}
		servicePorts := []corev1.ServicePort{{Name: "tcp", Port: v.Port, TargetPort: intstr.FromString("tcp")}}
		containerPorts, servicePorts = extraPorts(v, containerPorts, servicePorts)
		container.Ports = containerPorts
		readiness, liveness, startup := runtimeconfig.ResolveProbes(v)
		container.ReadinessProbe = tcpProbe(readiness)
		container.LivenessProbe = tcpProbe(liveness)
		container.StartupProbe = tcpProbe(startup)
		objects.service = &corev1.Service{ObjectMeta: runtimeMeta(name, ns, c), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: selector, Ports: servicePorts}}
	} else if len(route.Hosts) > 0 || route.HTTPS || route.TLSSecretName != "" {
		return objects, fmt.Errorf("%w: 后台进程不创建入口", ErrInvalid)
	}
	pod.Containers = []corev1.Container{container}
	templateLabels := runtimeLabels(c)
	templateLabels[LabelWorkloadRole] = WorkloadRoleApp
	objects.deployment = &appsv1.Deployment{ObjectMeta: runtimeMeta(name, ns, c), Spec: appsv1.DeploymentSpec{Replicas: ptr(replicas), Selector: &metav1.LabelSelector{MatchLabels: selector}, Strategy: strategy, RevisionHistoryLimit: ptr(int32(2)), ProgressDeadlineSeconds: ptr(int32(600)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: templateLabels, Annotations: map[string]string{"yumme.dev/operation": c.OperationID, annotationSnapshot: fingerprint(c.Release)}}, Spec: pod}}}
	return objects, nil
}

// ApplyConfig creates or verifies the release-scoped immutable ConfigMap,
// Secret and pull Secret (release env vars and config files) before a
// pre-deploy hook Job runs. It never touches Deployments, Services,
// Ingresses, PVCs, CronJobs or Jobs.
func (r *Runtime) ApplyConfig(ctx context.Context, c RuntimeChange, m runtimeconfig.Materialized) error {
	if err := r.before(ctx, c); err != nil {
		return err
	}
	if err := r.adapter.capability("runtime"); err != nil {
		return err
	}
	if err := validateMaterialized(c, m); err != nil {
		return err
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	cfg, err := a.releaseConfig(c, m, ns)
	if err != nil {
		return err
	}
	if cfg.configMap != nil {
		api := a.client.CoreV1().ConfigMaps(ns)
		_, err = putObject(ctx, r, c, cfg.configMap, api.Get, api.Create, api.Update, func(g, w *corev1.ConfigMap) bool {
			return g.Immutable != nil && *g.Immutable && equality.Semantic.DeepEqual(g.Data, w.Data) && g.Annotations[annotationSnapshot] == w.Annotations[annotationSnapshot]
		})
		if err != nil {
			return err
		}
	}
	for _, desiredSecret := range []*corev1.Secret{cfg.secret, cfg.pullSecret} {
		if desiredSecret == nil {
			continue
		}
		api := a.client.CoreV1().Secrets(ns)
		_, err = putObject(ctx, r, c, desiredSecret, api.Get, api.Create, api.Update, func(g, w *corev1.Secret) bool {
			return g.Immutable != nil && *g.Immutable && equality.Semantic.DeepEqual(g.Data, w.Data) && g.Annotations[annotationSnapshot] == w.Annotations[annotationSnapshot]
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Apply 只推进Kubernetes期望资源，绝不宣告业务URL或发布成功；PVC永不删除。
func (r *Runtime) Apply(ctx context.Context, c RuntimeChange, m runtimeconfig.Materialized, route Route) (types.UID, error) {
	if err := r.before(ctx, c); err != nil {
		return "", err
	}
	if err := r.adapter.capability("runtime"); err != nil {
		return "", err
	}
	if err := r.adapter.checkNode(ctx, c.Release.Placement); err != nil {
		return "", err
	}
	if m.View.Type == runtimeconfig.TypeHTTP {
		if err := r.adapter.capability("ingress"); err != nil {
			return "", err
		}
	}
	if err := validateMaterialized(c, m); err != nil {
		return "", err
	}
	objects, err := r.objects(c, m, route)
	if err != nil {
		return "", err
	}
	a := r.adapter
	ns := a.runtimeNamespace(c)
	// 在创建配置/路由之前预检稳定Deployment，避免跨app冲突后先改动其他运行资源。
	current, checkErr := a.client.AppsV1().Deployments(ns).Get(ctx, objects.deployment.Name, metav1.GetOptions{})
	if checkErr == nil {
		if err := runtimeOwned(current, c); err != nil {
			return "", err
		}
		// Deployment selectors are immutable: a pre-v0.4.0 Deployment whose
		// selector lacks the workload role label cannot be forced onto the new
		// selector. Preserve the existing selector ONLY when it equals the
		// legacy ownership set; the pod template below still carries the role
		// label (selectors match label supersets, so pods keep matching).
		if current.Spec.Selector != nil && current.Spec.Selector.MatchLabels[LabelWorkloadRole] == "" {
			legacy := labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.EffectiveDeploymentName())
			if !equality.Semantic.DeepEqual(current.Spec.Selector.MatchLabels, legacy) {
				return "", fmt.Errorf("%w: deployment %s selector与平台归属不一致", ErrOwnership, current.Name)
			}
			objects.deployment.Spec.Selector = current.Spec.Selector.DeepCopy()
		}
	} else if !apierrors.IsNotFound(checkErr) {
		return "", checkErr
	}
	if err := r.ApplyConfig(ctx, c, m); err != nil {
		return "", err
	}
	for _, pvc := range objects.pvcs {
		api := a.client.CoreV1().PersistentVolumeClaims(ns)
		_, err = putObject(ctx, r, c, pvc, api.Get, api.Create, api.Update, func(g, w *corev1.PersistentVolumeClaim) bool {
			return g.Spec.StorageClassName != nil && *g.Spec.StorageClassName == *w.Spec.StorageClassName && equality.Semantic.DeepEqual(g.Spec.AccessModes, w.Spec.AccessModes) && g.Spec.Resources.Requests.Storage().Cmp(*w.Spec.Resources.Requests.Storage()) == 0
		})
		if err != nil {
			return "", err
		}
	}
	if objects.service != nil {
		api := a.client.CoreV1().Services(ns)
		update := func(ctx context.Context, w *corev1.Service, opts metav1.UpdateOptions) (*corev1.Service, error) {
			g, err := api.Get(ctx, w.Name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			if err := runtimeOwned(g, c); err != nil {
				return nil, err
			}
			if g.ResourceVersion != w.ResourceVersion {
				return nil, ErrGeneration
			}
			w.Spec.ClusterIP = g.Spec.ClusterIP
			w.Spec.ClusterIPs = g.Spec.ClusterIPs
			w.Spec.IPFamilies = g.Spec.IPFamilies
			w.Spec.IPFamilyPolicy = g.Spec.IPFamilyPolicy
			if err := r.before(ctx, c); err != nil {
				return nil, err
			}
			return api.Update(ctx, w, opts)
		}
		if _, err = putObject(ctx, r, c, objects.service, api.Get, api.Create, update, nil); err != nil {
			return "", err
		}
	}
	if objects.ingress != nil {
		apiIngress := a.client.NetworkingV1().Ingresses(ns)
		if _, err = putObject(ctx, r, c, objects.ingress, apiIngress.Get, apiIngress.Create, apiIngress.Update, nil); err != nil {
			return "", err
		}
	} else if objects.service != nil {
		// TCP 服务绝不保留入口：从 HTTP 切换到 TCP 时清除遗留 Ingress；
		// Service 是本轮目标对象，必须原样保留，不得误删。
		if err = r.removeIngress(ctx, c); err != nil {
			return "", err
		}
	}
	if objects.service == nil {
		// HTTP改为后台类型只允许控制面在首次成功发布前做；删除前仍核对app归属与generation。
		if err = r.removeRoute(ctx, c); err != nil {
			return "", err
		}
	}
	api := a.client.AppsV1().Deployments(ns)
	dep, err := putObject(ctx, r, c, objects.deployment, api.Get, api.Create, api.Update, nil)
	if err != nil {
		return "", err
	}
	return dep.UID, nil
}
func (r *Runtime) removeRoute(ctx context.Context, c RuntimeChange) error {
	if err := r.removeIngress(ctx, c); err != nil {
		return err
	}
	ns := r.adapter.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	apiS := r.adapter.client.CoreV1().Services(ns)
	s, err := apiS.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if err := runtimeOwned(s, c); err != nil {
			return err
		}
		if err := r.before(ctx, c); err != nil {
			return err
		}
		err = apiS.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &s.UID, ResourceVersion: &s.ResourceVersion}})
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// removeIngress 只删除本应用当前的 Ingress（不存在时为幂等空操作）；
// 归属与 generation 核对与 removeRoute 相同，绝不触碰其他应用的入口。
func (r *Runtime) removeIngress(ctx context.Context, c RuntimeChange) error {
	ns := r.adapter.runtimeNamespace(c)
	name := DeployedNameForRelease(c.Release)
	apiI := r.adapter.client.NetworkingV1().Ingresses(ns)
	i, err := apiI.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if err := runtimeOwned(i, c); err != nil {
			return err
		}
		if err := r.before(ctx, c); err != nil {
			return err
		}
		err = apiI.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &i.UID, ResourceVersion: &i.ResourceVersion}})
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
func (r *Runtime) scale(ctx context.Context, c RuntimeChange, replicas int32, restart bool) error {
	if err := r.before(ctx, c); err != nil {
		return err
	}
	if replicas > 0 {
		if err := r.adapter.capability("runtime"); err != nil {
			return err
		}
		if err := r.adapter.checkNode(ctx, c.Release.Placement); err != nil {
			return err
		}
	}
	api := r.adapter.client.AppsV1().Deployments(r.adapter.runtimeNamespace(c))
	d, err := api.Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := runtimeOwned(d, c); err != nil {
		return err
	}
	// 停止命令有意不包含历史仓库凭据版本；已持久化的发布 ID、部署镜像和受管标签
	// 足以安全缩容，不能因仓库已撤销而使停止失效。启动/重启仍要求完整冻结快照。
	if d.Spec.Template.Labels[LabelRelease] != c.Release.ID || len(d.Spec.Template.Spec.Containers) != 1 || d.Spec.Template.Spec.Containers[0].Image != c.Release.Image {
		return ErrOwnership
	}
	if replicas > 0 && d.Spec.Template.Annotations[annotationSnapshot] != fingerprint(c.Release) {
		return ErrOwnership
	}
	// 相同operation的重投只核对，不重复修改Pod模板触发重启。
	marker := "yumme.dev/restart-operation"
	if d.Labels[LabelOperation] == c.OperationID && d.Spec.Replicas != nil && *d.Spec.Replicas == replicas && (!restart || d.Spec.Template.Annotations[marker] == c.OperationID) {
		return nil
	}
	d.Labels = runtimeLabels(c)
	d.Spec.Replicas = ptr(replicas)
	if replicas > 0 {
		d.Spec.Template.Labels = runtimeLabels(c)
		d.Spec.Template.Labels[LabelWorkloadRole] = WorkloadRoleApp
		if d.Spec.Template.Annotations == nil {
			d.Spec.Template.Annotations = map[string]string{}
		}
		d.Spec.Template.Annotations["yumme.dev/operation"] = c.OperationID
		if restart {
			d.Spec.Template.Annotations[marker] = c.OperationID
		}
	}
	if err := r.before(ctx, c); err != nil {
		return err
	}
	_, err = api.Update(ctx, d, metav1.UpdateOptions{})
	return err
}

// Stop仅缩容为0；返回nil只是写入成功，停止确认仍必须Observe检查Pod退出，PVC保留。
// Start/Restart scale back to the release's effective replica count so stopping
// and starting (or restarting) a multi-replica app restores its full count
// instead of silently collapsing to a single replica.
func (r *Runtime) Stop(ctx context.Context, c RuntimeChange) error { return r.scale(ctx, c, 0, false) }
func (r *Runtime) Start(ctx context.Context, c RuntimeChange) error {
	return r.scale(ctx, c, c.Release.EffectiveReplicas(), false)
}
func (r *Runtime) Restart(ctx context.Context, c RuntimeChange) error {
	return r.scale(ctx, c, c.Release.EffectiveReplicas(), true)
}

// DefaultKeepHistoricalReleases is the number of distinct historical releases
// (beyond the current one) whose release-scoped ConfigMaps and Secrets
// PruneOldReleases retains after each successful deploy/rollback.
const DefaultKeepHistoricalReleases = 5

// pruneCandidate is one release-scoped ConfigMap/Secret that may be deleted if
// its release falls outside the retention window.
type pruneCandidate struct {
	releaseID       string
	remove          func(context.Context, string, metav1.DeleteOptions) error
	name            string
	uid             types.UID
	resourceVersion string
}

// PruneOldReleases deletes older release-scoped ConfigMaps and Secrets for the
// application in its runtime namespace, retaining the current release plus the
// newest keepLastN distinct historical releases (keepLastN < 0 falls back to
// DefaultKeepHistoricalReleases). Never touches PVCs, Deployments, Services,
// Ingresses, or TLS secrets. Selection is strictly bounded:
//
//   - only objects owned by this workspace/app/node placement are considered;
//   - only objects carrying a non-empty release label and a positive integer
//     generation label group into a historical release;
//   - the current release ID is always protected, and no object with a
//     generation at or above c.ExpectedGeneration (newer/concurrent) is ever
//     touched.
//
// Deletes carry UID+ResourceVersion preconditions; IsNotFound and IsConflict
// outcomes are treated as already handled. Returns the number of deleted
// objects plus a joined error for any unexpected API failure.
func (r *Runtime) PruneOldReleases(ctx context.Context, c RuntimeChange, keepLastN int) (int, error) {
	if keepLastN < 0 {
		keepLastN = DefaultKeepHistoricalReleases
	}
	for _, id := range []string{c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.ID, string(c.Release.Placement.UID)} {
		if !validIdentity(id) {
			return 0, fmt.Errorf("%w: 发布身份", ErrInvalid)
		}
	}
	if c.Release.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(c.Release.EnvironmentSlug) {
		return 0, fmt.Errorf("%w: environment_slug", ErrInvalid)
	}
	if c.Release.SpaceSlug != "" && !naming.ValidWorkspaceSlug(c.Release.SpaceSlug) {
		return 0, fmt.Errorf("%w: space_slug", ErrInvalid)
	}
	if c.Release.DeploymentName != "" && !naming.ValidDeploymentSlug(c.Release.DeploymentName) {
		return 0, fmt.Errorf("%w: deployment_name", ErrInvalid)
	}
	a := r.adapter
	namespace := a.runtimeNamespace(c)
	// Historical GC is scoped to exactly one deployment slot: the selector and
	// ownership check require yumme.dev/deployment, so pruning the "worker"
	// slot never touches the "default" slot's ConfigMaps or Secrets (or vice versa).
	owner := labelsForDeployment(c.Release.WorkspaceID, c.Release.ApplicationID, c.Release.Placement.UID, c.Release.DeploymentName)
	options := metav1.ListOptions{LabelSelector: labels.SelectorFromSet(owner).String()}

	// Retention facts per distinct historical release ID: highest generation,
	// with the newest creation timestamp as tiebreaker.
	type retention struct {
		generation int64
		created    metav1.Time
	}
	history := map[string]retention{}
	var candidates []pruneCandidate
	consider := func(meta metav1.Object, remove func(context.Context, string, metav1.DeleteOptions) error) {
		if owns(meta, owner, "") != nil {
			return
		}
		releaseID := meta.GetLabels()[LabelRelease]
		generation, err := strconv.ParseInt(meta.GetLabels()[LabelGeneration], 10, 64)
		if releaseID == "" || err != nil || generation < 1 {
			return
		}
		if releaseID == c.Release.ID || generation >= c.ExpectedGeneration {
			return
		}
		candidates = append(candidates, pruneCandidate{releaseID: releaseID, remove: remove, name: meta.GetName(), uid: meta.GetUID(), resourceVersion: meta.GetResourceVersion()})
		if current, ok := history[releaseID]; !ok || generation > current.generation || (generation == current.generation && meta.GetCreationTimestamp().After(current.created.Time)) {
			history[releaseID] = retention{generation: generation, created: meta.GetCreationTimestamp()}
		}
	}

	configMaps, err := a.client.CoreV1().ConfigMaps(namespace).List(ctx, options)
	if err != nil {
		return 0, err
	}
	for i := range configMaps.Items {
		item := &configMaps.Items[i]
		consider(item, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
			return a.client.CoreV1().ConfigMaps(namespace).Delete(ctx, name, opts)
		})
	}
	secrets, err := a.client.CoreV1().Secrets(namespace).List(ctx, options)
	if err != nil {
		return 0, err
	}
	for i := range secrets.Items {
		item := &secrets.Items[i]
		// TLS secrets hold pre-provisioned ingress certificates: never touch them.
		if item.Type == corev1.SecretTypeTLS {
			continue
		}
		consider(item, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
			return a.client.CoreV1().Secrets(namespace).Delete(ctx, name, opts)
		})
	}

	// Sort distinct historical releases newest-first by (maxGeneration,
	// newestCreationTime, releaseID) and retain only the top keepLastN.
	releaseIDs := slices.Collect(maps.Keys(history))
	slices.SortFunc(releaseIDs, func(a, b string) int {
		ra, rb := history[a], history[b]
		if ra.generation != rb.generation {
			if ra.generation > rb.generation {
				return -1
			}
			return 1
		}
		if order := ra.created.Time.Compare(rb.created.Time); order != 0 {
			return -order
		}
		return strings.Compare(b, a)
	})
	if len(releaseIDs) <= keepLastN {
		return 0, nil
	}
	releaseIDs = releaseIDs[keepLastN:]
	obsolete := make(map[string]bool, len(releaseIDs))
	for _, id := range releaseIDs {
		obsolete[id] = true
	}

	deleted := 0
	var failures []error
	for _, candidate := range candidates {
		if !obsolete[candidate.releaseID] {
			continue
		}
		uid, resourceVersion := candidate.uid, candidate.resourceVersion
		opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}}
		err := candidate.remove(ctx, candidate.name, opts)
		switch {
		case err == nil || apierrors.IsNotFound(err):
			deleted++
		case apierrors.IsConflict(err):
			// Preconditions failed: someone else moved or deleted the object.
		default:
			failures = append(failures, fmt.Errorf("删除 %s/%s: %w", namespace, candidate.name, err))
		}
	}
	return deleted, errors.Join(failures...)
}

func correctImageID(id, image string) bool {
	parts := strings.Split(image, "@")
	if len(parts) != 2 {
		return false
	}
	if id == image || id == "docker-pullable://"+image || id == "containerd://"+parts[1] || id == "docker://"+parts[1] {
		return true
	}
	// 实机发现⑦（2026-11-14）：内容寻址构建使不同应用的镜像 digest 相同，而
	// containerd 的 ImageID 引用路径取决于先拉取者（如 repo@app_a@digest vs
	// repo@app_b@digest），整串精确比较会把同 digest 的合法运行证据误判为
	// 不匹配。此处回退为摘要等价：两边 @sha256 摘要一致即视为同一镜像证据。
	if i := strings.LastIndex(id, "@sha256:"); i >= 0 {
		return id[i+1:] == parts[1]
	}
	return false
}

// releaseImageIDMatches 校验 Pod imageID 是否构成目标镜像的运行证据。
// digest 钉住镜像按 correctImageID 要求摘要一致；直接镜像发布（标签引用，
// 无 @ 摘要）无法预先钉住摘要，引用由集群侧解析，接受任一已解析的 sha256
// 摘要证据（docker-pullable://repo@sha256:… 与 containerd://sha256:… 两种
// 形态），以及 kubelet 尚未写入 imageID 的空值中间态；容器镜像引用本身仍
// 必须与命令完全一致（见 Observe 的镜像比对）。
func releaseImageIDMatches(release Release, id string) bool {
	if !release.DirectImage || strings.Contains(release.Image, "@") {
		return correctImageID(id, release.Image)
	}
	if id == "" {
		return true
	}
	if i := strings.LastIndex(id, "@sha256:"); i >= 0 {
		return digestPattern.MatchString(id[i+1:])
	}
	if i := strings.LastIndex(id, "://sha256:"); i >= 0 {
		return digestPattern.MatchString(id[i+3:])
	}
	return false
}

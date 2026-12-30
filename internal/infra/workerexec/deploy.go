package workerexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// 部署观察 Kind 与控制面 deployment.ApplyObservation 白名单一一对应；
// LOST 只是未知，绝不冒充 STOPPED 或 OBSERVED。
const (
	observationKindApplying     = "APPLYING"
	observationKindWaitingReady = "WAITING_READY"
	observationKindObserved     = "OBSERVED"
	observationKindStopped      = "STOPPED"
	observationKindLost         = "LOST"
	observationKindFailed       = "FAILED"

	hookErrorCodeOutcomeUnknown = "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN"
)

// Deploy 把控制面 WorkerDeploymentCommand 翻译为 kube 运行时变更并驱动到终态证据：
// 每次 Kubernetes 写入前经 generation 守卫核对控制面持久期望态（Adapter.Runtime 已接线）；
// RECONCILE 重投同样执行——kube 适配器按快照指纹与 operation/release/generation 标签
// 幂等核对后原样跳过，不重复创建模板、不触发多余重启。观察循环按 Options.ObserveInterval
// 轮询并 emitter.Observation，字段只映射 kube 适配器实际返回的证据；ctx 取消立即退出，
// 不发终态，journal 保留已持久化观察待重投。
func (e *Executor) Deploy(ctx context.Context, command *platformv1.WorkerDeploymentCommand, reconcile bool, emitter Emitter) error {
	if command == nil || emitter == nil {
		return errors.New("workerexec: 部署命令或发射器为空")
	}
	stop := command.Action == "STOP"
	change, material, err := e.runtimeChange(command)
	if err != nil {
		return err
	}
	// CRONJOB runtime path: manages CronJob objects directly without Services,
	// Ingress routes, or pre-deploy hooks.
	if material.View.Type == runtimeconfig.TypeCronJob {
		switch command.Action {
		case "DEPLOY", "ROLLBACK", "RECOVERY", "START":
			if err := e.options.Adapter.BootstrapRuntimeNamespaceForEnv(ctx, command.EnvironmentSlug, command.SpaceSlug, command.WorkspaceId); err != nil {
				return err
			}
			if _, err := e.runtime.ApplyCronJob(ctx, change, material); err != nil {
				return err
			}
		case "RECONCILE":
			// Only restore observation.
		case "RESTART":
			return errors.New("workerexec: 定时任务不支持重启操作")
		case "STOP":
			if err := e.runtime.SuspendCronJob(ctx, change, true); err != nil {
				if apierrors.IsNotFound(err) {
					return emitter.Observation(e.cronObservation(command, kube.CronEvidence{
						CorrectGeneration: true,
						Suspended:         true,
					}, observationKindStopped, ""))
				}
				return err
			}
		default:
			return fmt.Errorf("workerexec: 未知部署动作 %q", command.Action)
		}
		return e.observeCronLoop(ctx, command, change, stop, emitter)
	}
	// DEPLOY/ROLLBACK/RECOVERY/START 走幂等 Apply；RESTART/STOP 只做幂等 scale；
	// RECONCILE 为控制面合成的观察恢复命令，不动集群资源且不携带仓库凭据，直接进入观察循环重建采集器。
	// STOP 仅缩容 replicas=0，不删除模板与 PVC；HTTP 改后台的路由清理由适配器负责。
	switch command.Action {
	case "DEPLOY", "ROLLBACK", "RECOVERY", "START":
		if command.Action == "DEPLOY" && material.View.PreDeployHook != nil && !command.GetSkipPreDeployHook() {
			if err := e.options.Adapter.BootstrapRuntimeNamespaceForEnv(ctx, command.EnvironmentSlug, command.SpaceSlug, command.WorkspaceId); err != nil {
				return err
			}
			proceed, err := e.runPreDeployHook(ctx, command, change, material, emitter)
			if err != nil || !proceed {
				return err
			}
		}
		route := kube.Route{}
		if material.View.Type == runtimeconfig.TypeHTTP {
			// 域名属冻结发布快照；TLS 绑定是实例级运行设施的当下事实，控制面领取时
			// 已按全部域名一致绑定汇聚后经 wire 协议下发（https + tls_secret_name）。
			// 未一致绑定时命令不携带 TLS，入口探测将因无 TLS 证据而无法收敛，
			// 失败关闭，worker 不猜测或伪造证书。
			route.Hosts = slices.Clone(material.View.Domains)
			route.HTTPS = command.GetHttps()
			route.TLSSecretName = command.GetTlsSecretName()
		}
		if err := e.options.Adapter.BootstrapRuntimeNamespaceForEnv(ctx, command.EnvironmentSlug, command.SpaceSlug, command.WorkspaceId); err != nil {
			return err
		}
		if _, err := e.runtime.Apply(ctx, change, material, route); err != nil {
			return err
		}
	case "RECONCILE":
		// 仅恢复观察与运行采集器，避免在无仓库凭据下触发 Apply 与集群写入。
	case "RESTART":
		if err := e.runtime.Restart(ctx, change); err != nil {
			return err
		}
	case "STOP":
		e.stopRuntimeCollectorForSlot(change.Release.WorkspaceID, change.Release.ApplicationID, command.EnvironmentId, change.Release.EnvironmentSlug, command.DeploymentName)
		if err := e.runtime.Stop(ctx, change); err != nil {
			if apierrors.IsNotFound(err) {
				obs := e.deploymentObservation(command, kube.RuntimeEvidence{
					CorrectGeneration: true,
					OldPodsExited:     true,
					CollectedAt:       time.Now().UTC(),
				}, observationKindStopped, "")
				return emitter.Observation(obs)
			}
			return err
		}
	default:
		return fmt.Errorf("workerexec: 未知部署动作 %q", command.Action)
	}
	return e.observeLoop(ctx, command, change, material.View.Type, stop, emitter)
}

// runtimeChange 只做字段翻译；授权、钉住镜像与快照一致性校验由 kube 适配器和
// 控制面守卫完成。STOP 不携带仓库凭据，scale 路径也不消费 materialized 配置。
// deployment_name 归一化为部署槽位（空即 default），非法非空值拒绝翻译。
func (e *Executor) runtimeChange(command *platformv1.WorkerDeploymentCommand) (kube.RuntimeChange, runtimeconfig.Materialized, error) {
	if command.Config == nil {
		return kube.RuntimeChange{}, runtimeconfig.Materialized{}, errors.New("workerexec: 部署命令缺少运行配置快照")
	}
	deployName := naming.NormalizeDeploymentSlug(command.DeploymentName)
	if command.DeploymentName != "" && !naming.ValidDeploymentSlug(command.DeploymentName) {
		return kube.RuntimeChange{}, runtimeconfig.Materialized{}, fmt.Errorf("workerexec: 部署命令携带无效的部署名 %q", command.DeploymentName)
	}
	clusterNodeUID := command.ClusterNodeUid
	if clusterNodeUID == "" {
		clusterNodeUID = string(e.options.Node.UID)
	}
	if clusterNodeUID != string(e.options.Node.UID) {
		return kube.RuntimeChange{}, runtimeconfig.Materialized{}, fmt.Errorf("%w: 部署目标节点不是本节点", kube.ErrOwnership)
	}
	config := command.Config
	if config.GetWorkspaceId() != command.WorkspaceId || config.GetApplicationId() != command.ApplicationId || config.GetRevision() < 1 {
		return kube.RuntimeChange{}, runtimeconfig.Materialized{}, errors.New("workerexec: 运行配置与应用身份或版本不一致")
	}
	// Pull credentials travel only while the control plane materializes them
	// for this dispatch; observation recovery (RECONCILE) carries none at all.
	registry := []byte(nil)
	if command.Registry != nil {
		var err error
		if registry, err = dockerConfigJSON(command.Registry); err != nil {
			return kube.RuntimeChange{}, runtimeconfig.Materialized{}, err
		}
	}
	// Direct image releases: the control plane sends the full reference (tag or
	// digest) and digest pinning is no longer required. Public images carry no
	// Registry credential; the image is resolved and pulled on the cluster side.
	image, directImage := command.Repository+"@"+command.Digest, false
	if command.ImageRef != "" {
		image, directImage = command.ImageRef, true
	}
	change := kube.RuntimeChange{
		Release: kube.Release{
			ID:              command.ReleaseId,
			WorkspaceID:     command.WorkspaceId,
			ApplicationID:   command.ApplicationId,
			SpaceSlug:       command.SpaceSlug,
			AppName:         command.AppName,
			EnvironmentSlug: command.EnvironmentSlug,
			DeploymentName:  deployName,
			// Digest-pinned images keep the repository@digest form; direct image
			// releases use the full reference sent by the control plane. The kube
			// adapter relaxes validation for DirectImage and re-verifies the
			// reference syntax.
			Image:                image,
			DirectImage:          directImage,
			ConfigRevision:       config.GetRevision(),
			Placement:            e.options.Node,
			RegistryDockerConfig: registry,
		},
		OperationID:        command.OperationId,
		ExpectedGeneration: command.Generation,
	}
	material := runtimeconfig.Materialized{
		Variables: maps.Clone(command.MaterializedVariables),
		Files:     maps.Clone(command.MaterializedFiles),
	}
	view := runtimeconfig.View{
		WorkspaceID:   command.WorkspaceId,
		ApplicationID: command.ApplicationId,
		Revision:      config.GetRevision(),
		Confirmed:     config.GetConfirmed(),
		Type:          config.GetType(),
		Port:          config.GetPort(),
		Command:       slices.Clone(config.GetCommand()),
		Args:          slices.Clone(config.GetArgs()),
		Domains:       slices.Clone(config.GetDomains()),
	}
	for _, port := range config.GetExtraPorts() {
		view.ExtraPorts = append(view.ExtraPorts, runtimeconfig.ExtraPort{Name: port.GetName(), Port: port.GetPort()})
	}
	if probe := config.GetProbe(); probe != nil {
		override := func(ov *platformv1.RuntimeProbeOverride) *runtimeconfig.ProbeOverride {
			if ov == nil {
				return nil
			}
			return &runtimeconfig.ProbeOverride{
				Disabled:            ov.GetDisabled(),
				Path:                ov.GetPath(),
				InitialDelaySeconds: ov.GetInitialDelaySeconds(),
				PeriodSeconds:       ov.GetPeriodSeconds(),
				TimeoutSeconds:      ov.GetTimeoutSeconds(),
				FailureThreshold:    ov.GetFailureThreshold(),
			}
		}
		view.Probe = runtimeconfig.Probe{
			Path:                probe.GetPath(),
			InitialDelaySeconds: probe.GetInitialDelaySeconds(),
			PeriodSeconds:       probe.GetPeriodSeconds(),
			TimeoutSeconds:      probe.GetTimeoutSeconds(),
			FailureThreshold:    probe.GetFailureThreshold(),
			Readiness:           override(probe.GetReadiness()),
			Liveness:            override(probe.GetLiveness()),
			Startup:             override(probe.GetStartup()),
		}
	}
	if resources := config.GetResources(); resources != nil {
		view.Resources = runtimeconfig.Resources{CPURequestMilli: resources.GetCpuRequestMilli(), CPULimitMilli: resources.GetCpuLimitMilli(), MemoryRequestMiB: resources.GetMemoryRequestMib(), MemoryLimitMiB: resources.GetMemoryLimitMib()}
	}
	for _, variable := range config.GetVariables() {
		view.Variables = append(view.Variables, runtimeconfig.Variable{Name: variable.GetName(), Sensitive: variable.GetSensitive(), Configured: variable.GetConfigured()})
	}
	for _, file := range config.GetFiles() {
		view.Files = append(view.Files, runtimeconfig.ConfigFile{Path: file.GetPath(), Sensitive: file.GetSensitive(), Configured: file.GetConfigured()})
	}
	for _, volume := range config.GetVolumes() {
		view.Volumes = append(view.Volumes, runtimeconfig.Volume{Name: volume.GetName(), MountPath: volume.GetMountPath(), SizeGiB: volume.GetSizeGib()})
	}
	if hook := config.GetPreDeployHook(); hook != nil {
		view.PreDeployHook = &runtimeconfig.PreDeployHook{
			Command:        slices.Clone(hook.GetCommand()),
			Args:           slices.Clone(hook.GetArgs()),
			TimeoutSeconds: hook.GetTimeoutSeconds(),
			WorkingDir:     hook.GetWorkingDir(),
		}
	}
	if cron := config.GetCron(); cron != nil {
		view.Cron = &runtimeconfig.CronSchedule{
			Schedule:                   cron.GetSchedule(),
			TimeZone:                   cron.GetTimeZone(),
			ConcurrencyPolicy:          cron.GetConcurrencyPolicy(),
			Suspended:                  cron.GetSuspended(),
			ActiveDeadlineSeconds:      cron.GetActiveDeadlineSeconds(),
			StartingDeadlineSeconds:    cron.GetStartingDeadlineSeconds(),
			SuccessfulJobsHistoryLimit: cron.GetSuccessfulJobsHistoryLimit(),
			FailedJobsHistoryLimit:     cron.GetFailedJobsHistoryLimit(),
		}
	}
	// Replica count: an omitted count normalizes to the default (1) and is
	// frozen into both the view and the release so Apply, Observe, Start,
	// Restart and Stop — which all rebuild the RuntimeChange through this
	// translator — compute the exact same snapshot fingerprint.
	view.Replicas = runtimeconfig.EffectiveReplicas(config.GetReplicas())
	change.Release.Replicas = view.Replicas
	// Platform: canonicalized when the command carries one; empty keeps the
	// historical amd64 scheduling and legacy fingerprints untouched. Unknown
	// platforms fail closed at translation time instead of reaching the cluster.
	if raw := command.GetPlatform(); raw != "" {
		canonical, ok := platform.Effective(raw)
		if !ok {
			return kube.RuntimeChange{}, runtimeconfig.Materialized{}, fmt.Errorf("workerexec: 部署命令携带不支持的运行平台 %q", raw)
		}
		change.Release.Platform = canonical
	}
	material.View = view
	return change, material, nil
}

// runPreDeployHook implements the two-phase suspended-job barrier for
// pre-deploy hooks. When no job UID is authorized yet, it creates the
// suspended Job, emits PREPARED, and returns (false, nil) to wait for control
// plane authorization. Once authorized, it unsuspends that exact Job UID,
// polls until SUCCEEDED (emitting SUCCEEDED and returning (true, nil)) or
// terminal FAILED / PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN (returning (false, nil)
// without ever recreating the Job).
func (e *Executor) runPreDeployHook(ctx context.Context, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, material runtimeconfig.Materialized, emitter Emitter) (bool, error) {
	authorized := types.UID(command.GetAuthorizedHookJobUid())
	if authorized == "" {
		ev, err := e.runtime.PreparePreDeployHook(ctx, change, material)
		if err != nil {
			return false, err
		}
		if err := emitter.Observation(e.hookObservation(command, observationKindApplying, kube.HookPhasePrepared, string(ev.JobUID), "")); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := e.runtime.UnsuspendPreDeployHook(ctx, change, material, authorized); err != nil {
		if errors.Is(err, kube.ErrHookOutcomeUnknown) {
			return false, emitter.Observation(e.hookObservation(command, observationKindFailed, kube.HookPhaseFailed, string(authorized), hookErrorCodeOutcomeUnknown))
		}
		return false, err
	}
	ticker := time.NewTicker(e.options.ObserveInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ev, err := e.runtime.ObservePreDeployHook(ctx, change, authorized)
		if err != nil {
			if errors.Is(err, kube.ErrHookOutcomeUnknown) {
				return false, emitter.Observation(e.hookObservation(command, observationKindFailed, kube.HookPhaseFailed, string(authorized), hookErrorCodeOutcomeUnknown))
			}
			return false, err
		}
		switch ev.Phase {
		case kube.HookPhaseSucceeded:
			if err := emitter.Observation(e.hookObservation(command, observationKindApplying, kube.HookPhaseSucceeded, string(ev.JobUID), "")); err != nil {
				return false, err
			}
			return true, nil
		case kube.HookPhaseFailed:
			code := ev.ErrorCode
			if code == "" {
				code = kube.HookErrorCodeFailed
			}
			return false, emitter.Observation(e.hookObservation(command, observationKindFailed, kube.HookPhaseFailed, string(ev.JobUID), code))
		default:
			if err := emitter.Observation(e.hookObservation(command, observationKindApplying, kube.HookPhaseRunning, string(ev.JobUID), "")); err != nil {
				return false, err
			}
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (e *Executor) hookObservation(command *platformv1.WorkerDeploymentCommand, kind, phase, jobUID, errorCode string) *platformv1.WorkerDeploymentObservation {
	clusterNodeUID := command.ClusterNodeUid
	if clusterNodeUID == "" {
		clusterNodeUID = string(e.options.Node.UID)
	}
	return &platformv1.WorkerDeploymentObservation{
		WorkspaceId:        command.WorkspaceId,
		ApplicationId:      command.ApplicationId,
		OperationId:        command.OperationId,
		ReleaseId:          command.ReleaseId,
		Generation:         command.Generation,
		Seq:                0,
		ClusterNodeUid:     clusterNodeUID,
		Kind:               kind,
		ErrorCode:          errorCode,
		HookPhase:          phase,
		HookJobUid:         jobUID,
		CollectedUnixMilli: time.Now().UTC().UnixMilli(),
		EnvironmentId:      command.EnvironmentId,
		DeploymentId:       command.GetDeploymentId(),
		DeploymentName:     naming.NormalizeDeploymentSlug(command.DeploymentName),
	}
}

// observeCronLoop polls CronJob structural evidence until the operation
// converges to OBSERVED (or STOPPED when suspending) or the CronJob disappears.
func (e *Executor) observeCronLoop(ctx context.Context, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, stop bool, emitter Emitter) error {
	ticker := time.NewTicker(e.options.ObserveInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		evidence, err := e.runtime.ObserveCronJob(ctx, change)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return emitter.Observation(e.cronObservation(command, kube.CronEvidence{}, observationKindLost, ""))
			}
			return err
		}
		kind := observationKindWaitingReady
		switch {
		case stop:
			if evidence.Suspended {
				kind = observationKindStopped
			} else {
				kind = observationKindApplying
			}
		case !evidence.CorrectGeneration:
			kind = observationKindApplying
		case evidence.CorrectDigest:
			kind = observationKindObserved
		}
		if err := emitter.Observation(e.cronObservation(command, evidence, kind, "")); err != nil {
			return err
		}
		switch kind {
		case observationKindObserved, observationKindStopped:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (e *Executor) cronObservation(command *platformv1.WorkerDeploymentCommand, evidence kube.CronEvidence, kind, code string) *platformv1.WorkerDeploymentObservation {
	clusterNodeUID := command.ClusterNodeUid
	if clusterNodeUID == "" {
		clusterNodeUID = string(e.options.Node.UID)
	}
	digest := ""
	if evidence.CorrectDigest {
		digest = command.Digest
	}
	var lastSchedule, lastSuccess string
	if evidence.LastScheduleTime != nil {
		lastSchedule = evidence.LastScheduleTime.UTC().Format(time.RFC3339)
	}
	if evidence.LastSuccessfulTime != nil {
		lastSuccess = evidence.LastSuccessfulTime.UTC().Format(time.RFC3339)
	}
	return &platformv1.WorkerDeploymentObservation{
		WorkspaceId:        command.WorkspaceId,
		ApplicationId:      command.ApplicationId,
		OperationId:        command.OperationId,
		ReleaseId:          command.ReleaseId,
		Generation:         command.Generation,
		Seq:                0,
		ClusterNodeUid:     clusterNodeUID,
		DeploymentUid:      string(evidence.UID),
		Digest:             digest,
		CorrectGeneration:  evidence.CorrectGeneration,
		Kind:               kind,
		ErrorCode:          code,
		CollectedUnixMilli: time.Now().UTC().UnixMilli(),
		EnvironmentId:      command.EnvironmentId,
		DeploymentId:       command.GetDeploymentId(),
		DeploymentName:     naming.NormalizeDeploymentSlug(command.DeploymentName),
		CronObservation: &platformv1.WorkerCronObservation{
			CronjobName:        evidence.CronJobName,
			Suspended:          evidence.Suspended,
			ActiveJobs:         evidence.ActiveJobs,
			LastScheduleTime:   lastSchedule,
			LastSuccessfulTime: lastSuccess,
		},
	}
}

// TriggerCronJob starts one ad-hoc Job cloned from the slot's existing owned
// CronJob. The CronJob's labels supply the current release/generation/operation
// metadata required by kube.Runtime.TriggerCronJob's ownership checks.
func (e *Executor) TriggerCronJob(ctx context.Context, req *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error) {
	if req == nil || req.OperationId == "" || req.WorkspaceId == "" || req.ApplicationId == "" || req.CronjobName == "" {
		return &platformv1.WorkerCronTriggerResult{
			ErrorCode: "INVALID_ARGUMENT",
			Message:   "missing required cron trigger fields",
		}, nil
	}
	res := &platformv1.WorkerCronTriggerResult{
		RequestId:   req.RequestId,
		OperationId: req.OperationId,
	}
	ns := e.options.RuntimeNamespace
	if req.SpaceSlug != "" {
		ns = kube.RuntimeNamespaceForEnv(req.EnvironmentSlug, req.SpaceSlug)
	}
	cronJob, err := e.options.Client.BatchV1().CronJobs(ns).Get(ctx, req.CronjobName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			res.ErrorCode = "NOT_FOUND"
			res.Message = "cronjob not found"
			return res, nil
		}
		return res, err
	}
	if cronJob.Labels[kube.LabelManaged] != "worker" ||
		cronJob.Labels[kube.LabelWorkspace] != req.WorkspaceId ||
		cronJob.Labels[kube.LabelApplication] != req.ApplicationId ||
		cronJob.Labels[kube.LabelNodeUID] != string(e.options.Node.UID) ||
		cronJob.Labels[kube.LabelWorkloadRole] != kube.WorkloadRoleCron {
		res.ErrorCode = "FORBIDDEN"
		res.Message = "cronjob ownership verification failed"
		return res, nil
	}
	gen, err := strconv.ParseInt(cronJob.Labels[kube.LabelGeneration], 10, 64)
	if err != nil || gen < 1 {
		res.ErrorCode = "INVALID_ARGUMENT"
		res.Message = "cronjob generation label invalid"
		return res, nil
	}
	deployName := naming.NormalizeDeploymentSlug(cronJob.Labels[kube.LabelDeployment])
	if deployName == "" && req.AppName != "" {
		if trimmed, ok := strings.CutPrefix(req.CronjobName, req.AppName+"-"); ok && trimmed != "" {
			deployName = naming.NormalizeDeploymentSlug(trimmed)
		}
	}
	image := ""
	if len(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers) == 1 {
		image = cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image
	}
	change := kube.RuntimeChange{
		Release: kube.Release{
			ID:              cronJob.Labels[kube.LabelRelease],
			WorkspaceID:     req.WorkspaceId,
			ApplicationID:   req.ApplicationId,
			SpaceSlug:       req.SpaceSlug,
			AppName:         req.AppName,
			EnvironmentSlug: req.EnvironmentSlug,
			DeploymentName:  deployName,
			Image:           image,
			DirectImage:     true,
			ConfigRevision:  1,
			Placement:       e.options.Node,
		},
		OperationID:        cronJob.Labels[kube.LabelOperation],
		ExpectedGeneration: gen,
	}
	jobName, jobUID, err := e.runtime.TriggerCronJob(ctx, change, req.OperationId)
	if err != nil {
		res.ErrorCode = "TRIGGER_FAILED"
		res.Message = err.Error()
		return res, nil
	}
	res.JobName = jobName
	res.JobUid = string(jobUID)
	return res, nil
}

// observeLoop 观察运行证据并按间隔发射观察事件，直到终态或期望资源消失。
// 终态：非停止动作为 OBSERVED/FAILED，停止动作为 STOPPED；Deployment 期望资源
// NotFound 时如实上报 LOST。其余错误原样返回保留 journal 待重投。运行日志跟随
// 与指标采样挂在同生命周期的尽力而为旁路上（见 runtimecollect.go）：每轮证据
// 推给旁路，Deploy 返回或 ctx 取消时旁路统一停止并等待退出，失败绝不影响状态机。
func (e *Executor) observeLoop(ctx context.Context, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, runtimeType string, stop bool, emitter Emitter) error {
	// 运行日志/指标采集生命周期改挂部署本体（见 startRuntimeCollector）：Apply 成功
	// 即启动持久采集器，部署消失（LOST）或 STOP 时停止；不再随操作跟踪窗口结束。
	if stop {
		e.stopRuntimeCollectorForSlot(change.Release.WorkspaceID, change.Release.ApplicationID, command.EnvironmentId, change.Release.EnvironmentSlug, command.DeploymentName)
	} else {
		if err := e.startRuntimeCollector(command, change, runtimeType, emitter); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(e.options.ObserveInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		evidence, err := e.runtime.Observe(ctx, change, runtimeType)
		if err != nil {
			if apierrors.IsNotFound(err) {
				e.stopRuntimeCollectorForSlot(change.Release.WorkspaceID, change.Release.ApplicationID, command.EnvironmentId, change.Release.EnvironmentSlug, command.DeploymentName)
				return emitter.Observation(e.deploymentObservation(command, kube.RuntimeEvidence{CollectedAt: time.Now().UTC()}, observationKindLost, ""))
			}
			return err
		}
		// 旁路证据由持久采集器独立观察（collectors.go），跟踪循环不再喂第二套。
		kind, code := classifyRuntime(evidence, stop)
		// KubernetesReady 为假且已过发布进度期限时按真实状态条件上报 FAILED，
		// 让控制面走失败收尾/自动恢复；证据不足时继续保持 WAITING_READY。
		if kind == observationKindWaitingReady && e.progressDeadlineExceeded(ctx, change, evidence) {
			kind, code = observationKindFailed, "PROGRESS_DEADLINE_EXCEEDED"
		}
		if err := emitter.Observation(e.deploymentObservation(command, evidence, kind, code)); err != nil {
			return err
		}
		// 可运维性：观察不收敛时把证据缺失原因写入节点日志（不含敏感值），
		// 运维无需进集群即可判断卡在哪一项。
		if kind == observationKindWaitingReady && len(evidence.Reasons) > 0 {
			for _, reason := range evidence.Reasons {
				fmt.Fprintln(os.Stderr, "worker观察未收敛:", reason)
			}
		}
		switch kind {
		case observationKindObserved, observationKindStopped, observationKindFailed:
			// After a DEPLOY/ROLLBACK converged to OBSERVED, prune release-scoped
			// ConfigMaps/Secrets of older releases best-effort; the terminal
			// observation is already emitted and must never be failed or delayed
			// by historical GC. STOP/RESTART/RECONCILE never prune.
			if kind == observationKindObserved && (command.Action == "DEPLOY" || command.Action == "ROLLBACK") {
				e.pruneHistoricalReleases(ctx, change)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// pruneHistoricalReleases garbage-collects release-scoped ConfigMaps and
// Secrets left over from older releases after a DEPLOY/ROLLBACK converged to
// OBSERVED (see kube.DefaultKeepHistoricalReleases). Strictly best-effort:
// failures are logged to stderr and never fail or delay the already-emitted
// OBSERVED terminal state; the bounded timeout keeps the observe loop snappy.
func (e *Executor) pruneHistoricalReleases(ctx context.Context, change kube.RuntimeChange) {
	pruneCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	deleted, err := e.runtime.PruneOldReleases(pruneCtx, change, kube.DefaultKeepHistoricalReleases)
	if err != nil {
		fmt.Fprintln(os.Stderr, "worker历史发布清理失败:", deleted, err)
	}
}

// classifyRuntime 把 kube 运行证据映射为控制面观察 Kind；不发明证据之外的终态。
func classifyRuntime(evidence kube.RuntimeEvidence, stop bool) (string, string) {
	if stop {
		if evidence.Stopped {
			return observationKindStopped, ""
		}
		return observationKindApplying, ""
	}
	switch {
	case !evidence.CorrectGeneration:
		return observationKindApplying, ""
	case evidence.KubernetesReady:
		return observationKindObserved, ""
	default:
		return observationKindWaitingReady, ""
	}
}

// deploymentObservation 只映射 kube 证据：Seq 固定 0 由 workerclient.Journal
// 递增；digest 仅在镜像 ID 证据匹配钉住 digest 时如实回传；PodUID 只取当前
// 发布且就绪的 Pod；副本数按 Pod 终止态如实统计。
func (e *Executor) deploymentObservation(command *platformv1.WorkerDeploymentCommand, evidence kube.RuntimeEvidence, kind, code string) *platformv1.WorkerDeploymentObservation {
	clusterNodeUID := command.ClusterNodeUid
	if clusterNodeUID == "" {
		clusterNodeUID = string(e.options.Node.UID)
	}
	var replicas, readyReplicas int32
	podUID := ""
	for _, pod := range evidence.Pods {
		if pod.Phase != string(corev1.PodSucceeded) && pod.Phase != string(corev1.PodFailed) {
			replicas++
		}
		if pod.Ready && !pod.Deleting {
			readyReplicas++
		}
		if podUID == "" && pod.ReleaseID == command.ReleaseId && pod.Ready && !pod.Deleting {
			podUID = string(pod.UID)
		}
	}
	digest := ""
	if evidence.CorrectDigest {
		digest = command.Digest
	}
	return &platformv1.WorkerDeploymentObservation{
		WorkspaceId:        command.WorkspaceId,
		ApplicationId:      command.ApplicationId,
		OperationId:        command.OperationId,
		ReleaseId:          command.ReleaseId,
		Generation:         command.Generation,
		Seq:                0,
		ClusterNodeUid:     clusterNodeUID,
		DeploymentUid:      string(evidence.DeploymentUID),
		PodUid:             podUID,
		Digest:             digest,
		CorrectGeneration:  evidence.CorrectGeneration,
		ReadyReplicas:      readyReplicas,
		Replicas:           replicas,
		OldPodsGone:        evidence.OldPodsExited,
		ServiceEndpoints:   evidence.ServiceEndpoints,
		Kind:               kind,
		ErrorCode:          code,
		CollectedUnixMilli: evidence.CollectedAt.UnixMilli(),
		EnvironmentId:      command.EnvironmentId,
		DeploymentId:       command.GetDeploymentId(),
		DeploymentName:     naming.NormalizeDeploymentSlug(command.DeploymentName),
	}
}

// progressDeadlineExceeded uses the real Deployment condition to classify a
// rollout failure. Only a Deployment whose UID and managed labels match the
// expected generation/operation/release is trusted; read errors never produce
// FAILED.
func (e *Executor) progressDeadlineExceeded(ctx context.Context, change kube.RuntimeChange, evidence kube.RuntimeEvidence) bool {
	if evidence.DeploymentUID == "" {
		return false
	}
	// Resolve the environment- and space-derived namespace and deployment name
	// exactly like the adapter does: legacy commands (no SpaceSlug/AppName)
	// fall back to the installed fixed namespace and the ID-derived base name.
	namespace := e.options.RuntimeNamespace
	if change.Release.SpaceSlug != "" {
		namespace = kube.RuntimeNamespaceForEnv(change.Release.EnvironmentSlug, change.Release.SpaceSlug)
	}
	name := kube.DeployedNameForRelease(change.Release)
	deployment, err := e.options.Client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil || deployment.UID != evidence.DeploymentUID {
		return false
	}
	labels := deployment.Labels
	if labels[kube.LabelManaged] != "worker" || labels[kube.LabelGeneration] != strconv.FormatInt(change.ExpectedGeneration, 10) || labels[kube.LabelOperation] != change.OperationID || labels[kube.LabelRelease] != change.Release.ID {
		return false
	}
	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

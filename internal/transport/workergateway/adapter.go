package workergateway

import (
	"context"
	"crypto/x509"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

func buildIdentity(value enrollment.Identity) build.WorkerIdentity {
	return build.WorkerIdentity{ClusterID: value.ClusterID, WorkerID: value.WorkerID, CertificateSerial: value.Serial}
}
func deploymentIdentity(value enrollment.Identity, certificate *x509.Certificate) deployment.WorkerIdentity {
	return deployment.WorkerIdentity{ClusterID: value.ClusterID, WorkerID: value.WorkerID, CertificateSerial: value.Serial, CertificateSHA256: certificateHash(certificate)}
}

// sendBackup pushes one claimed database backup/restore task onto the
// cluster's live control stream. transfer_url is resolved here from the instance's
// public base URL so the dispatch never carries a host-dependent path and
// the worker needs no knowledge of the deployment topology.
func (g *Gateway) sendBackup(ctx context.Context, s *session, value backup.WorkerDispatch) error {
	if value.TaskID == "" || value.RecordID == "" || (value.Action != backup.ActionBackup && value.Action != backup.ActionRestore) || value.TransferPath == "" || value.TransferToken == "" {
		return workerprotocol.ErrProtocol
	}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	message := &platformv1.WorkerBackupCommand{TaskId: value.TaskID, RecordId: value.RecordID, Action: value.Action, WorkspaceId: value.WorkspaceID, ApplicationId: value.ApplicationID, SpaceSlug: value.SpaceSlug, AppName: value.AppName, Engine: value.Engine, ImageRef: value.ImageRef, TargetHost: value.TargetHost, TargetPort: value.TargetPort, DbUsername: value.DBUsername, DbPassword: value.DBPassword, DbName: value.DBName, TransferUrl: strings.TrimRight(g.config.PublicBaseURL, "/") + value.TransferPath, TransferToken: value.TransferToken, ExpectedSha256: value.ExpectedSHA256, DeadlineUnix: value.DeadlineUnix, EnvironmentSlug: value.EnvironmentSlug}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_BackupCommand{BackupCommand: message}})
}
func (g *Gateway) receive(ctx context.Context, s *session, message *platformv1.WorkerEnvelope) error {
	switch payload := message.Payload.(type) {
	case *platformv1.WorkerEnvelope_BackupResult:
		if g.config.Backups == nil {
			return workerprotocol.ErrProtocol
		}
		value := payload.BackupResult
		if value == nil {
			return workerprotocol.ErrProtocol
		}
		return g.config.Backups.CompleteTask(ctx, s.identity.ClusterID, backup.TaskCompletion{RecordID: value.RecordId, Action: value.Action, OK: value.Ok, SizeBytes: value.SizeBytes, SHA256: value.Sha256, ErrorCode: value.ErrorCode, Message: value.Message})
	case *platformv1.WorkerEnvelope_ApplicationCleanupResult:
		return g.receiveCleanup(ctx, s, payload.ApplicationCleanupResult)
	case *platformv1.WorkerEnvelope_SystemLogResponse:
		return g.receiveSystemLogResponse(s, payload.SystemLogResponse)
	case *platformv1.WorkerEnvelope_RuntimeLogResponse:
		return g.receiveRuntimeLogResponse(s, payload.RuntimeLogResponse)
	case *platformv1.WorkerEnvelope_RuntimePodsResponse:
		return g.receiveRuntimePodsResponse(s, payload.RuntimePodsResponse)
	case *platformv1.WorkerEnvelope_RuntimePodEventsResponse:
		return g.receiveRuntimePodEventsResponse(s, payload.RuntimePodEventsResponse)
	case *platformv1.WorkerEnvelope_RuntimePodRestartResponse:
		return g.receiveRuntimePodRestartResponse(s, payload.RuntimePodRestartResponse)
	case *platformv1.WorkerEnvelope_MachineBuildConfigResponse:
		return g.receiveMachineBuildConfigResponse(s, payload.MachineBuildConfigResponse)
	case *platformv1.WorkerEnvelope_Heartbeat:
		return g.heartbeat(ctx, s, payload.Heartbeat)
	case *platformv1.WorkerEnvelope_NodeMetricBatch:
		value := payload.NodeMetricBatch
		if value == nil {
			return workerprotocol.ErrProtocol
		}
		// 与 heartbeat 相同模式查询已登记 cluster_uid：尚未通过 nonce 资格检查的
		// worker（cluster_uid 为空）上报的批次被安全忽略，绝不让未验证的 worker
		// 持久化节点指标；已资格化的批次绑定其登记 UID 严格校验后入库。
		var registered struct {
			ClusterUID string
		}
		if err := g.config.DB.WithContext(ctx).Table("clusters").Select("cluster_uid").Where("id = ?", s.identity.ClusterID).Take(&registered).Error; err != nil {
			return err
		}
		if registered.ClusterUID == "" {
			return nil
		}
		err := IngestNodeMetricBatch(ctx, s.identity.ClusterID, registered.ClusterUID, value, g.config.NodeMetrics)
		var storageErr *nodeMetricStorageError
		if errors.As(err, &storageErr) {
			zap.L().Warn("node metric storage failed", zap.Error(err))
			return nil
		}
		return err
	case *platformv1.WorkerEnvelope_Qualification:
		return g.qualification(ctx, s, payload.Qualification)
	case *platformv1.WorkerEnvelope_ExecOutput:
		if g.config.OnExecOutput == nil {
			return workerprotocol.ErrProtocol
		}
		return g.config.OnExecOutput(payload.ExecOutput)
	case *platformv1.WorkerEnvelope_BuildEvent:
		if g.config.Builds == nil {
			return workerprotocol.ErrProtocol
		}
		value := payload.BuildEvent
		if value == nil {
			return workerprotocol.ErrProtocol
		}
		ack, err := g.config.Builds.ApplyEvent(ctx, buildIdentity(s.identity), build.Event{AttemptID: value.AttemptId, Seq: value.Seq, Kind: value.Kind, JobUID: value.JobUid, Stage: value.Stage, Digest: value.Digest, ErrorCode: value.ErrorCode, GitCommitSHA: value.GitCommitSha})
		if err != nil {
			return g.reject(s, "build-event", value.AttemptId, value.Seq, err)
		}
		return g.ack(s, "build-event", value.AttemptId, ack.Seq, ack.Duplicate, ack.State)
	case *platformv1.WorkerEnvelope_BuildLog:
		if g.config.Builds == nil {
			return workerprotocol.ErrProtocol
		}
		value := payload.BuildLog
		if value == nil || len(value.Content) > build.MaxLogChunk {
			return workerprotocol.ErrProtocol
		}
		ack, err := g.config.Builds.ApplyLog(ctx, buildIdentity(s.identity), build.LogInput{AttemptID: value.AttemptId, Seq: value.Seq, Content: value.Content})
		if err != nil {
			return g.reject(s, "build-log", value.AttemptId, value.Seq, err)
		}
		return g.ack(s, "build-log", value.AttemptId, ack.Seq, ack.Duplicate, ack.State)
	case *platformv1.WorkerEnvelope_CronTriggerResult:
		return g.receiveCronTriggerResult(s, payload.CronTriggerResult)
	case *platformv1.WorkerEnvelope_TunnelOutput:
		if payload.TunnelOutput == nil {
			return workerprotocol.ErrProtocol
		}
		return g.HandleTunnelOutput(payload.TunnelOutput)
	case *platformv1.WorkerEnvelope_DeploymentObservation:
		if g.config.Deployments == nil {
			return workerprotocol.ErrProtocol
		}
		value := payload.DeploymentObservation
		if value == nil {
			return workerprotocol.ErrProtocol
		}
		var cron *deployment.CronObservation
		if v := value.CronObservation; v != nil {
			cron = &deployment.CronObservation{CronJobName: v.CronjobName, Suspended: v.Suspended, ActiveJobs: v.ActiveJobs, LastScheduleTime: v.LastScheduleTime, LastSuccessfulTime: v.LastSuccessfulTime, ErrorCode: v.ErrorCode}
		}
		ack, err := g.config.Deployments.ApplyObservation(ctx, deploymentIdentity(s.identity, s.certificate), deployment.Observation{DeploymentID: value.DeploymentId, HookPhase: value.HookPhase, HookJobUID: value.HookJobUid, CronObservation: cron, WorkspaceID: value.WorkspaceId, ApplicationID: value.ApplicationId, EnvironmentID: value.EnvironmentId, DeploymentName: value.DeploymentName, OperationID: value.OperationId, ReleaseID: value.ReleaseId, Generation: value.Generation, Seq: value.Seq, ClusterUID: value.ClusterNodeUid, DeploymentUID: value.DeploymentUid, PodUID: value.PodUid, Digest: value.Digest, CorrectGeneration: value.CorrectGeneration, ReadyReplicas: value.ReadyReplicas, Replicas: value.Replicas, OldPodsGone: value.OldPodsGone, ServiceEndpoints: value.ServiceEndpoints, Kind: value.Kind, ErrorCode: value.ErrorCode, CollectedAt: time.UnixMilli(value.CollectedUnixMilli).UTC()})
		if err != nil {
			return g.reject(s, "deployment", value.OperationId, value.Seq, err)
		}
		return g.ack(s, "deployment", value.OperationId, ack.Seq, ack.Duplicate, ack.State)
	case *platformv1.WorkerEnvelope_RuntimeMetric:
		if g.config.Deployments == nil {
			return workerprotocol.ErrProtocol
		}
		value := payload.RuntimeMetric
		if value == nil {
			return workerprotocol.ErrProtocol
		}
		ack, err := g.config.Deployments.ApplyRuntimeMetric(ctx, deploymentIdentity(s.identity, s.certificate), deployment.RuntimeMetricInput{
			WorkspaceID:           value.WorkspaceId,
			ApplicationID:         value.ApplicationId,
			EnvironmentID:         value.EnvironmentId,
			DeploymentName:        value.DeploymentName,
			ReleaseID:             value.ReleaseId,
			Generation:            value.Generation,
			PodUID:                value.PodUid,
			CPUNanoCores:          value.CpuNanoCores,
			CPUWindowMillis:       value.CpuWindowMillis,
			MemoryWorkingSetBytes: value.MemoryWorkingSetBytes,
			NetworkRxBytesPerSec:  value.NetworkRxBytesPerSec,
			NetworkTxBytesPerSec:  value.NetworkTxBytesPerSec,
			DiskReadBytesPerSec:   value.DiskReadBytesPerSec,
			DiskWriteBytesPerSec:  value.DiskWriteBytesPerSec,
			CollectedAt:           time.UnixMilli(value.CollectedUnixMilli).UTC(),
		})
		if err != nil {
			return g.reject(s, "runtime-metric", value.PodUid, value.CollectedUnixMilli, err)
		}
		// ack.Seq 携带采集毫秒时间，worker journal 以同一序号清理待确认条目。
		return g.ack(s, "runtime-metric", value.PodUid, ack.Seq, ack.Duplicate, ack.State)
	default:
		return workerprotocol.ErrProtocol
	}
}

func (g *Gateway) ack(s *session, channel, id string, seq int64, duplicate bool, state string) error {
	return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Ack{Ack: &platformv1.WorkerAck{Channel: channel, ExecutionId: id, Seq: seq, Duplicate: duplicate, State: state}}})
}
func (g *Gateway) reject(s *session, channel, id string, seq int64, err error) error {
	code := "REJECTED"
	expectedNext := int64(0)
	if errors.Is(err, build.ErrSequence) || errors.Is(err, deployment.ErrSequence) {
		code = "SEQUENCE_CONFLICT"
		// Stateless workers resync their journal from expected_next_seq instead
		// of guessing after a restart; the deployment domain reports it through
		// SequenceConflictError.
		var seqErr *deployment.SequenceConflictError
		if errors.As(err, &seqErr) {
			expectedNext = seqErr.ExpectedNextSeq
		}
	} else if errors.Is(err, deployment.ErrPostCommitLogWrite) {
		code = "RETRY_LATER"
	}
	return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Rejection{Rejection: &platformv1.WorkerRejection{Channel: channel, ExecutionId: id, Seq: seq, Code: code, ExpectedNextSeq: expectedNext}}})
}

// maxClaimsPerScheduleTick bounds how many queued builds one schedule tick
// claims on a single worker so a multi-slot worker receives its concurrent
// builds on the same tick instead of waiting one ticker cycle per build.
const (
	maxClaimsPerScheduleTick = 8
	// maxBackupClaimsPerScheduleTick bounds how many queued database
	// backup/restore tasks one schedule tick claims per cluster; each task runs
	// a dump/restore Job on the worker, so a small batch keeps one cluster's
	// job runner from flooding while still draining a backlog quickly.
	maxBackupClaimsPerScheduleTick = 4
)

func (g *Gateway) schedule(ctx context.Context, s *session) error {
	if g.config.Builds != nil {
		pending, err := g.config.Builds.PendingDispatch(ctx, buildIdentity(s.identity), 16)
		if err != nil {
			return err
		}
		for _, value := range pending {
			if err := g.sendBuild(ctx, s, value); err != nil {
				return err
			}
		}
		// Bounded multi-claim: keep claiming until the backend reports no free
		// capacity (or the per-tick cap is reached); any other error fails the
		// tick and is reported by the caller.
		for claim := 0; claim < maxClaimsPerScheduleTick; claim++ {
			value, err := g.config.Builds.Claim(ctx, buildIdentity(s.identity))
			if errors.Is(err, build.ErrNoCapacity) {
				break
			}
			if err != nil {
				return err
			}
			if err := g.sendBuild(ctx, s, value); err != nil {
				return err
			}
		}
	}
	if g.config.Backups != nil {
		pending, err := g.config.Backups.ClaimPending(ctx, s.identity.ClusterID, maxBackupClaimsPerScheduleTick)
		if err != nil {
			return err
		}
		for _, value := range pending {
			if err := g.sendBackup(ctx, s, value); err != nil {
				return err
			}
		}
	}
	if err := g.scheduleCleanup(ctx, s); err != nil {
		return err
	}
	if g.config.Deployments != nil {
		// Bounded multi-claim mirrors the build path: keep claiming until the
		// backend reports nothing pending (or the per-tick cap is reached)
		// so a worker with several queued deployments receives them all in
		// one schedule tick instead of one per ticker cycle.
		for claim := 0; claim < maxClaimsPerScheduleTick; claim++ {
			value, err := g.config.Deployments.ClaimPending(ctx, deploymentIdentity(s.identity, s.certificate))
			if errors.Is(err, deployment.ErrNoPending) {
				break
			}
			if err != nil {
				return err
			}
			if err := g.sendDeployment(ctx, s, value); err != nil {
				return err
			}
		}
	}
	return nil
}
func (g *Gateway) sendBuild(ctx context.Context, s *session, value build.Dispatch) error {
	if value.ClusterID != s.identity.ClusterID || value.WorkerID != s.identity.WorkerID || value.AttemptID == "" || value.JobName == "" {
		return workerprotocol.ErrIdentity
	}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	// Preserve empty BuildMethod for GIT builds so the worker auto-detects
	// Dockerfile vs Railpack against the cloned tree.
	buildMethod := value.Config.EffectiveMethod()
	if value.SourceType == build.SourceTypeGit {
		buildMethod = value.Config.Method
	}
	message := &platformv1.WorkerBuildCommand{BuildId: value.BuildID, AttemptId: value.AttemptID, WorkspaceId: value.WorkspaceID, ApplicationId: value.ApplicationID, NodeId: value.ClusterID, WorkerId: value.WorkerID, Action: value.Command, StableJobName: value.JobName, JobUid: value.JobUID, SourceSnapshotId: value.SourceSnapshotID, SourceSha256: value.SourceSHA256, Dockerfile: value.Config.Dockerfile, ContextPath: value.Config.Context, BuildMethod: buildMethod, Target: value.Config.Target, BuildArgs: value.Config.Args, Repository: value.Repository, Tag: value.Tag, Platform: value.Platform, RegistryCacheMode: value.RegistryCacheMode, DeadlineUnix: value.DeadlineAt.Unix(), SpaceSlug: value.SpaceSlug}
	if value.Command == "RUN" {
		if g.config.BuildMaterial == nil {
			return workerprotocol.ErrQualification
		}
		material, err := g.config.BuildMaterial.MaterializeBuild(ctx, s.identity, value)
		if err != nil {
			return err
		}
		message.SourceGrant = material.Source
		message.GitSource = material.GitSource
		message.Registry = material.Registry
		message.Secrets = material.Secrets
		if (message.SourceGrant == nil && message.GitSource == nil) || message.Registry == nil {
			return workerprotocol.ErrQualification
		}
	}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	return g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_BuildCommand{BuildCommand: message}})
}
func (g *Gateway) sendDeployment(ctx context.Context, s *session, value deployment.Dispatch) error {
	if value.Placement.ClusterID != s.identity.ClusterID || value.Placement.WorkerID != s.identity.WorkerID {
		return workerprotocol.ErrIdentity
	}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	message := deploymentCommand(value)
	// Neither reconciliation nor scaling down requires registry credentials.
	if value.Action != deployment.Stop && value.Action != deployment.Reconcile {
		if g.config.DeploymentMaterial == nil {
			return workerprotocol.ErrQualification
		}
		credential, err := g.config.DeploymentMaterial.MaterializeDeployment(ctx, s.identity, s.certificate, value)
		if err != nil {
			return err
		}
		// Public direct-image releases carry no registry credential at all:
		// nil is expected there. Anything else missing its credential fails closed.
		if credential == nil && value.Artifact.RegistryID != "" {
			return workerprotocol.ErrQualification
		}
		message.Registry = credential
	}
	if err := g.check(ctx, s); err != nil {
		return err
	}
	envelope := &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_DeploymentCommand{DeploymentCommand: message}}
	if proto.Size(envelope) > workerprotocol.MaxStreamMessageBytes {
		zap.L().Warn("deployment command exceeds worker stream budget", zap.Int("bytes", proto.Size(envelope)), zap.String("operation_id", value.OperationID), zap.Int64("generation", value.Generation), zap.String("action", value.Action))
		if g.config.Deployments != nil && value.Action != deployment.Reconcile && value.OperationID != "" {
			if failErr := g.config.Deployments.FailOversizeDispatch(ctx, deploymentIdentity(s.identity, s.certificate), value.OperationID, value.Generation); failErr != nil {
				zap.L().Warn("failed to mark oversize deployment dispatch as failed", zap.String("operation_id", value.OperationID), zap.Error(failErr))
			}
		}
		return workerprotocol.ErrProtocol
	}
	return g.enqueue(s, envelope)
}
func probeOverrideProto(ov *runtimeconfig.ProbeOverride) *platformv1.RuntimeProbeOverride {
	if ov == nil {
		return nil
	}
	return &platformv1.RuntimeProbeOverride{
		Disabled:            ov.Disabled,
		Path:                ov.Path,
		InitialDelaySeconds: ov.InitialDelaySeconds,
		PeriodSeconds:       ov.PeriodSeconds,
		TimeoutSeconds:      ov.TimeoutSeconds,
		FailureThreshold:    ov.FailureThreshold,
	}
}

func deploymentCommand(value deployment.Dispatch) *platformv1.WorkerDeploymentCommand {
	view := value.Config.View
	config := &platformv1.RuntimeConfig{WorkspaceId: value.WorkspaceID, ApplicationId: value.ApplicationID, EnvironmentId: value.EnvironmentID, DeploymentName: view.DeploymentName, Revision: view.Revision, Confirmed: view.Confirmed, Type: view.Type, Port: view.Port, Replicas: runtimeconfig.EffectiveReplicas(view.Replicas), Command: view.Command, Args: view.Args, Domains: view.Domains, Probe: &platformv1.RuntimeProbe{Path: view.Probe.Path, InitialDelaySeconds: view.Probe.InitialDelaySeconds, PeriodSeconds: view.Probe.PeriodSeconds, TimeoutSeconds: view.Probe.TimeoutSeconds, FailureThreshold: view.Probe.FailureThreshold, Readiness: probeOverrideProto(view.Probe.Readiness), Liveness: probeOverrideProto(view.Probe.Liveness), Startup: probeOverrideProto(view.Probe.Startup)}, Resources: &platformv1.RuntimeResources{CpuRequestMilli: view.Resources.CPURequestMilli, CpuLimitMilli: view.Resources.CPULimitMilli, MemoryRequestMib: view.Resources.MemoryRequestMiB, MemoryLimitMib: view.Resources.MemoryLimitMiB}}
	if hook := view.PreDeployHook; hook != nil {
		config.PreDeployHook = &platformv1.PreDeployHook{Command: hook.Command, Args: hook.Args, TimeoutSeconds: hook.TimeoutSeconds, WorkingDir: hook.WorkingDir}
	}
	if cron := view.Cron; cron != nil {
		config.Cron = &platformv1.CronSchedule{Schedule: cron.Schedule, TimeZone: cron.TimeZone, ConcurrencyPolicy: cron.ConcurrencyPolicy, Suspended: cron.Suspended, ActiveDeadlineSeconds: cron.ActiveDeadlineSeconds, StartingDeadlineSeconds: cron.StartingDeadlineSeconds, SuccessfulJobsHistoryLimit: cron.SuccessfulJobsHistoryLimit, FailedJobsHistoryLimit: cron.FailedJobsHistoryLimit}
	}
	for _, volume := range view.Volumes {
		config.Volumes = append(config.Volumes, &platformv1.RuntimeVolume{Name: volume.Name, MountPath: volume.MountPath, SizeGib: volume.SizeGiB})
	}
	// 原始值只在 materialized 映射中；保留每项的敏感标志，worker 才能分别生成 Secret 与普通配置。
	for _, variable := range view.Variables {
		config.Variables = append(config.Variables, &platformv1.RuntimeVariable{Name: variable.Name, Sensitive: variable.Sensitive, Configured: variable.Configured})
	}
	for _, file := range view.Files {
		config.Files = append(config.Files, &platformv1.RuntimeFile{Path: file.Path, Sensitive: file.Sensitive, Configured: file.Configured})
	}
	// ExtraPorts are additional internal ClusterIP TCP ports on the same
	// Service (dual-port middleware); they never create public Ingress.
	for _, extra := range view.ExtraPorts {
		config.ExtraPorts = append(config.ExtraPorts, &platformv1.RuntimePort{Name: extra.Name, Port: extra.Port})
	}
	message := &platformv1.WorkerDeploymentCommand{DeploymentId: value.DeploymentID, SkipPreDeployHook: value.SkipPreDeployHook, AuthorizedHookJobUid: value.AuthorizedHookJobUID, WorkspaceId: value.WorkspaceID, ApplicationId: value.ApplicationID, OperationId: value.OperationID, ReleaseId: value.ReleaseID, Action: value.Action, Generation: value.Generation, NodeId: value.Placement.ClusterID, WorkerId: value.Placement.WorkerID, ClusterNodeUid: value.Placement.ClusterUID, Repository: value.Artifact.Repository, Digest: value.Artifact.Digest, Platform: value.Artifact.Platform, ImageRef: value.Artifact.ImageRef, RestartMarker: value.RestartMarker, Config: config, MaterializedVariables: value.Config.Variables, MaterializedFiles: value.Config.Files, SpaceSlug: value.SpaceSlug, AppName: value.AppName, NextEventSeq: value.NextEventSeq, EnvironmentSlug: value.EnvironmentSlug, EnvironmentId: value.EnvironmentID, DeploymentName: value.DeploymentName}
	// 入口 TLS 是控制面领取时汇聚的当下绑定；未一致绑定时如实下发 https=false，worker 不猜证书。
	if value.TLS != nil {
		message.Https = value.TLS.HTTPS
		message.TlsSecretName = value.TLS.SecretName
	}
	return message
}

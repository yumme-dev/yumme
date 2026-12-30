package transport

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"go.uber.org/zap"
)

type RuntimeConfigHandler struct {
	Service *runtimeconfigdomain.Service
	Log     *zap.Logger
}

func NewRuntimeConfigHandler(service *runtimeconfigdomain.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewRuntimeConfigServiceHandler(&RuntimeConfigHandler{service, log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(4<<20), connect.WithInterceptors(ValidationInterceptor()))...)
}
func probeOverrideMessage(ov *runtimeconfig.ProbeOverride) *platformv1.RuntimeProbeOverride {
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

func probeOverrideInput(ov *platformv1.RuntimeProbeOverride) *runtimeconfig.ProbeOverride {
	if ov == nil {
		return nil
	}
	return &runtimeconfig.ProbeOverride{
		Disabled:            ov.Disabled,
		Path:                ov.Path,
		InitialDelaySeconds: ov.InitialDelaySeconds,
		PeriodSeconds:       ov.PeriodSeconds,
		TimeoutSeconds:      ov.TimeoutSeconds,
		FailureThreshold:    ov.FailureThreshold,
	}
}

func preDeployHookMessage(h *runtimeconfig.PreDeployHook) *platformv1.PreDeployHook {
	if h == nil {
		return nil
	}
	return &platformv1.PreDeployHook{Command: h.Command, Args: h.Args, TimeoutSeconds: h.TimeoutSeconds, WorkingDir: h.WorkingDir}
}

func preDeployHookInput(h *platformv1.PreDeployHook) *runtimeconfig.PreDeployHook {
	if h == nil {
		return nil
	}
	return &runtimeconfig.PreDeployHook{Command: h.Command, Args: h.Args, TimeoutSeconds: h.TimeoutSeconds, WorkingDir: h.WorkingDir}
}

func cronScheduleMessage(c *runtimeconfig.CronSchedule) *platformv1.CronSchedule {
	if c == nil {
		return nil
	}
	return &platformv1.CronSchedule{Schedule: c.Schedule, TimeZone: c.TimeZone, ConcurrencyPolicy: c.ConcurrencyPolicy, Suspended: c.Suspended, ActiveDeadlineSeconds: c.ActiveDeadlineSeconds, StartingDeadlineSeconds: c.StartingDeadlineSeconds, SuccessfulJobsHistoryLimit: c.SuccessfulJobsHistoryLimit, FailedJobsHistoryLimit: c.FailedJobsHistoryLimit}
}

func cronScheduleInput(c *platformv1.CronSchedule) *runtimeconfig.CronSchedule {
	if c == nil {
		return nil
	}
	return &runtimeconfig.CronSchedule{Schedule: c.Schedule, TimeZone: c.TimeZone, ConcurrencyPolicy: c.ConcurrencyPolicy, Suspended: c.Suspended, ActiveDeadlineSeconds: c.ActiveDeadlineSeconds, StartingDeadlineSeconds: c.StartingDeadlineSeconds, SuccessfulJobsHistoryLimit: c.SuccessfulJobsHistoryLimit, FailedJobsHistoryLimit: c.FailedJobsHistoryLimit}
}

func runtimeMessage(v runtimeconfig.View, environmentID string) *platformv1.RuntimeConfig {
	result := &platformv1.RuntimeConfig{WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, EnvironmentId: environmentID, DeploymentName: v.DeploymentName, Revision: v.Revision, Confirmed: v.Confirmed, Type: v.Type, Port: v.Port, Replicas: runtimeconfig.EffectiveReplicas(v.Replicas), Command: v.Command, Args: v.Args, Domains: v.Domains, PreDeployHook: preDeployHookMessage(v.PreDeployHook), Cron: cronScheduleMessage(v.Cron), CreatedAt: timestamp(v.CreatedAt),
		Probe: &platformv1.RuntimeProbe{
			Path:                v.Probe.Path,
			InitialDelaySeconds: v.Probe.InitialDelaySeconds,
			PeriodSeconds:       v.Probe.PeriodSeconds,
			TimeoutSeconds:      v.Probe.TimeoutSeconds,
			FailureThreshold:    v.Probe.FailureThreshold,
			Readiness:           probeOverrideMessage(v.Probe.Readiness),
			Liveness:            probeOverrideMessage(v.Probe.Liveness),
			Startup:             probeOverrideMessage(v.Probe.Startup),
		},
		Resources: &platformv1.RuntimeResources{CpuRequestMilli: v.Resources.CPURequestMilli, CpuLimitMilli: v.Resources.CPULimitMilli, MemoryRequestMib: v.Resources.MemoryRequestMiB, MemoryLimitMib: v.Resources.MemoryLimitMiB}}
	for _, extra := range v.ExtraPorts {
		result.ExtraPorts = append(result.ExtraPorts, &platformv1.RuntimePort{Name: extra.Name, Port: extra.Port})
	}
	for _, variable := range v.Variables {
		result.Variables = append(result.Variables, &platformv1.RuntimeVariable{Name: variable.Name, Value: variable.Value, Sensitive: variable.Sensitive, Configured: variable.Configured})
	}
	for _, file := range v.Files {
		result.Files = append(result.Files, &platformv1.RuntimeFile{Path: file.Path, Content: file.Content, Sensitive: file.Sensitive, Configured: file.Configured})
	}
	for _, volume := range v.Volumes {
		result.Volumes = append(result.Volumes, &platformv1.RuntimeVolume{Name: volume.Name, MountPath: volume.MountPath, SizeGib: volume.SizeGiB})
	}
	return result
}
func (h *RuntimeConfigHandler) GetRuntimeConfig(ctx context.Context, req *connect.Request[platformv1.GetRuntimeConfigRequest]) (*connect.Response[platformv1.GetRuntimeConfigResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	var (
		value runtimeconfig.View
		envID string
	)
	if req.Msg.Revision == 0 {
		value, envID, err = h.Service.GetForSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.EnvironmentId, req.Msg.DeploymentName)
	} else {
		value, envID, err = h.Service.GetRevisionForSlot(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.EnvironmentId, req.Msg.DeploymentName, req.Msg.Revision)
	}
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetRuntimeConfigResponse{Config: runtimeMessage(value, envID)}), nil
}
func (h *RuntimeConfigHandler) SaveRuntimeConfig(ctx context.Context, req *connect.Request[platformv1.SaveRuntimeConfigRequest]) (*connect.Response[platformv1.SaveRuntimeConfigResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	msg := req.Msg
	input := runtimeconfig.Input{Type: msg.Type, Port: msg.Port, Replicas: msg.Replicas, ExpectedRevision: msg.ExpectedRevision, Confirmed: msg.Confirmed, IdempotencyKey: msg.IdempotencyKey, Command: msg.Command, Args: msg.Args, Domains: msg.Domains, PreDeployHook: preDeployHookInput(msg.PreDeployHook), Cron: cronScheduleInput(msg.Cron)}
	if msg.Probe != nil {
		input.Probe = runtimeconfig.Probe{
			Path:                msg.Probe.Path,
			InitialDelaySeconds: msg.Probe.InitialDelaySeconds,
			PeriodSeconds:       msg.Probe.PeriodSeconds,
			TimeoutSeconds:      msg.Probe.TimeoutSeconds,
			FailureThreshold:    msg.Probe.FailureThreshold,
			Readiness:           probeOverrideInput(msg.Probe.Readiness),
			Liveness:            probeOverrideInput(msg.Probe.Liveness),
			Startup:             probeOverrideInput(msg.Probe.Startup),
		}
	}
	if msg.Resources != nil {
		input.Resources = runtimeconfig.Resources{CPURequestMilli: msg.Resources.CpuRequestMilli, CPULimitMilli: msg.Resources.CpuLimitMilli, MemoryRequestMiB: msg.Resources.MemoryRequestMib, MemoryLimitMiB: msg.Resources.MemoryLimitMib}
	}
	for _, v := range msg.Variables {
		input.Variables = append(input.Variables, runtimeconfig.VariableInput{Name: v.Name, Value: v.Value, Sensitive: v.Sensitive, KeepExisting: v.KeepExisting})
	}
	for _, f := range msg.Files {
		input.Files = append(input.Files, runtimeconfig.FileInput{Path: f.Path, Content: f.Content, Sensitive: f.Sensitive, KeepExisting: f.KeepExisting})
	}
	for _, v := range msg.Volumes {
		input.Volumes = append(input.Volumes, runtimeconfig.Volume{Name: v.Name, MountPath: v.MountPath, SizeGiB: v.SizeGib})
	}
	// ExtraPorts add internal ClusterIP TCP ports on the same Service
	// (dual-port middleware); they never create public Ingress.
	for _, extra := range msg.ExtraPorts {
		input.ExtraPorts = append(input.ExtraPorts, runtimeconfig.ExtraPort{Name: extra.Name, Port: extra.Port})
	}
	value, envID, err := h.Service.SaveForSlot(ctx, p, msg.WorkspaceId, msg.ApplicationId, msg.EnvironmentId, msg.DeploymentName, input)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SaveRuntimeConfigResponse{Config: runtimeMessage(value, envID)}), nil
}

func (h *RuntimeConfigHandler) RestoreRuntimeConfig(ctx context.Context, req *connect.Request[platformv1.RestoreRuntimeConfigRequest]) (*connect.Response[platformv1.RestoreRuntimeConfigResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	msg := req.Msg
	value, envID, err := h.Service.RestoreRevisionForSlot(ctx, p, msg.WorkspaceId, msg.ApplicationId, msg.EnvironmentId, msg.DeploymentName, msg.SourceRevision, msg.ExpectedRevision, msg.IdempotencyKey)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RestoreRuntimeConfigResponse{Config: runtimeMessage(value, envID)}), nil
}

func (h *RuntimeConfigHandler) CompareRuntimeConfigs(ctx context.Context, req *connect.Request[platformv1.CompareRuntimeConfigsRequest]) (*connect.Response[platformv1.CompareRuntimeConfigsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	msg := req.Msg
	changes, err := h.Service.CompareForSlot(ctx, p, msg.WorkspaceId, msg.ApplicationId, msg.EnvironmentId, msg.DeploymentName, msg.BaseRevision, msg.TargetRevision)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.CompareRuntimeConfigsResponse{}
	for _, change := range changes {
		response.Changes = append(response.Changes, &platformv1.RuntimeConfigChange{Field: change.Field, Name: change.Name, Operation: change.Operation})
	}
	return connect.NewResponse(response), nil
}

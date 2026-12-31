package workergateway

import (
	"context"
	"errors"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
	"time"
)

func (g *Gateway) TriggerCronJob(ctx context.Context, req deployment.CronTriggerRequest) (deployment.CronTriggerResult, error) {
	if req.DeploymentName == "" || req.ReleaseID == "" || req.Generation < 1 || req.ClusterID == "" || req.OperationID == "" || req.WorkspaceID == "" || req.ApplicationID == "" || req.EnvironmentSlug == "" || req.SpaceSlug == "" || req.AppName == "" || req.CronJobName == "" {
		return deployment.CronTriggerResult{}, workerprotocol.ErrProtocol
	}
	cmd := &platformv1.WorkerCronTriggerCommand{OperationId: req.OperationID, WorkspaceId: req.WorkspaceID, ApplicationId: req.ApplicationID, EnvironmentSlug: req.EnvironmentSlug, SpaceSlug: req.SpaceSlug, AppName: req.AppName, CronjobName: req.CronJobName, DeploymentName: req.DeploymentName, ReleaseId: req.ReleaseID, Generation: req.Generation}
	result, err := g.triggerCron(ctx, req.ClusterID, cmd)
	if err != nil {
		return deployment.CronTriggerResult{}, err
	}
	return deployment.CronTriggerResult{JobName: result.JobName, JobUID: result.JobUid, ErrorCode: result.ErrorCode, Message: result.Message}, nil
}
func (g *Gateway) triggerCron(ctx context.Context, cluster string, cmd *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error) {
	id, err := security.NewID("cron")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	s := g.sessions[cluster]
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		if g.relay != nil {
			data, err := proto.Marshal(cmd)
			if err != nil {
				return nil, err
			}
			b, err := g.relay.callClusterRPCWithTimeout(ctx, cluster, rpcKindCronTrigger, data, 15*time.Second)
			if err != nil {
				return nil, err
			}
			result := new(platformv1.WorkerCronTriggerResult)
			if err = proto.Unmarshal(b, result); err != nil {
				return nil, err
			}
			return result, nil
		}
		return nil, errors.New("worker is offline")
	}
	if s.cronTriggerWaiters == nil {
		s.cronTriggerWaiters = make(map[string]chan *platformv1.WorkerCronTriggerResult)
	}
	if len(s.cronTriggerWaiters) >= 16 {
		g.mu.Unlock()
		return nil, workerprotocol.ErrSpoolFull
	}
	ch := make(chan *platformv1.WorkerCronTriggerResult, 1)
	s.cronTriggerWaiters[id] = ch
	g.mu.Unlock()
	defer func() { g.mu.Lock(); delete(s.cronTriggerWaiters, id); g.mu.Unlock() }()
	wire := proto.CloneOf(cmd)
	wire.RequestId = id
	if err = g.enqueueNonFatal(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_CronTrigger{CronTrigger: wire}}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case result := <-ch:
		if result.OperationId != cmd.OperationId {
			return nil, workerprotocol.ErrProtocol
		}
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("worker disconnected")
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
}
func (g *Gateway) receiveCronTriggerResult(s *session, result *platformv1.WorkerCronTriggerResult) error {
	if result == nil || result.RequestId == "" || len(result.RequestId) > 128 || len(result.ErrorCode) > 64 || len(result.Message) > 1024 {
		return workerprotocol.ErrProtocol
	}
	g.mu.Lock()
	ch := s.cronTriggerWaiters[result.RequestId]
	if ch != nil {
		delete(s.cronTriggerWaiters, result.RequestId)
	}
	g.mu.Unlock()
	if ch != nil {
		select {
		case ch <- proto.CloneOf(result):
		default:
		}
	}
	return nil
}

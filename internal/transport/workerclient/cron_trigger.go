package workerclient

import (
	"context"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func (c *WorkerClient) handleCronTrigger(ctx context.Context, command *platformv1.WorkerCronTriggerCommand, sem chan struct{}, outbound chan<- *platformv1.WorkerEnvelope) {
	send := func(result *platformv1.WorkerCronTriggerResult) {
		result.RequestId, result.OperationId = command.RequestId, command.OperationId
		select {
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_CronTriggerResult{CronTriggerResult: result}}:
		case <-ctx.Done():
		default:
			c.report(context.DeadlineExceeded)
		}
	}
	select {
	case sem <- struct{}{}:
		go func() {
			defer func() { <-sem }()
			result := &platformv1.WorkerCronTriggerResult{ErrorCode: "UNAVAILABLE"}
			if c.config.TriggerCronJob != nil {
				value, err := c.config.TriggerCronJob(ctx, command)
				if err != nil {
					result.Message = err.Error()
				} else if value != nil {
					result = value
				}
			}
			send(result)
		}()
	default:
		send(&platformv1.WorkerCronTriggerResult{ErrorCode: "UNAVAILABLE", Message: "cron trigger capacity exhausted"})
	}
}

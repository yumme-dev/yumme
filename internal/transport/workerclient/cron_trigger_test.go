package workerclient

import (
	"context"
	"errors"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"testing"
	"time"
)

func TestCronTriggerUnavailableAndBoundedConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fn      func(context.Context, *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error)
		message string
	}{
		{name: "missing"}, {name: "error", fn: func(context.Context, *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error) {
			return nil, errors.New("failed")
		}, message: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &WorkerClient{config: WorkerConfig{TriggerCronJob: tc.fn}}
			out := make(chan *platformv1.WorkerEnvelope, 1)
			c.handleCronTrigger(context.Background(), &platformv1.WorkerCronTriggerCommand{RequestId: "req", OperationId: "op"}, make(chan struct{}, 8), out)
			select {
			case env := <-out:
				v := env.GetCronTriggerResult()
				if v == nil || v.RequestId != "req" || v.OperationId != "op" || v.ErrorCode != "UNAVAILABLE" || v.Message != tc.message {
					t.Fatalf("unexpected response: %v", v)
				}
			case <-time.After(time.Second):
				t.Fatal("missing response")
			}
		})
	}
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	c := &WorkerClient{config: WorkerConfig{TriggerCronJob: func(context.Context, *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error) {
		started <- struct{}{}
		<-release
		return &platformv1.WorkerCronTriggerResult{}, nil
	}}}
	sem := make(chan struct{}, 8)
	out := make(chan *platformv1.WorkerEnvelope, 9)
	for i := 0; i < 8; i++ {
		c.handleCronTrigger(context.Background(), &platformv1.WorkerCronTriggerCommand{RequestId: "active", OperationId: "op"}, sem, out)
	}
	for i := 0; i < 8; i++ {
		<-started
	}
	c.handleCronTrigger(context.Background(), &platformv1.WorkerCronTriggerCommand{RequestId: "overflow", OperationId: "op"}, sem, out)
	v := (<-out).GetCronTriggerResult()
	if v.RequestId != "overflow" || v.ErrorCode != "UNAVAILABLE" {
		t.Fatalf("unexpected overflow response: %v", v)
	}
	close(release)
	for i := 0; i < 8; i++ {
		<-out
	}
}

func TestCronTriggerForwardsReleaseIdentity(t *testing.T) {
	received := make(chan *platformv1.WorkerCronTriggerCommand, 1)
	c := &WorkerClient{config: WorkerConfig{TriggerCronJob: func(_ context.Context, cmd *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error) {
		received <- cmd
		return &platformv1.WorkerCronTriggerResult{}, nil
	}}}
	out := make(chan *platformv1.WorkerEnvelope, 1)
	c.handleCronTrigger(context.Background(), &platformv1.WorkerCronTriggerCommand{RequestId: "req", OperationId: "op", DeploymentName: "default", ReleaseId: "7001", Generation: 3}, make(chan struct{}, 1), out)
	cmd := <-received
	if cmd.DeploymentName != "default" || cmd.ReleaseId != "7001" || cmd.Generation != 3 {
		t.Fatalf("identity lost: %+v", cmd)
	}
	<-out
}

package workerclient

import (
	"context"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kubeexec"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// Optional capability interface implemented by workerexec.Executor when the
// node enables the container web terminal. The worker client degrades
// gracefully when the connected executor lacks it.
type ExecCommandExecutor interface {
	HandleExecCommand(ctx context.Context, command *platformv1.WorkerExecCommand, emit kubeexec.EmitFunc) error
	CloseExecSessions()
}

// handleExecCommand feeds one container web terminal command to the exec
// session manager. OPEN returns immediately (the pods/exec stream runs on a
// background goroutine); STDIN is bounded by the manager's write timeout, so
// inline handling cannot stall the receive loop beyond that.
func (c *WorkerClient) handleExecCommand(ctx context.Context, command *platformv1.WorkerExecCommand, outbound chan<- *platformv1.WorkerEnvelope) error {
	if command == nil || command.SessionId == "" || command.Kind == "" {
		return workerprotocol.ErrProtocol
	}
	executor, ok := c.config.Executor.(ExecCommandExecutor)
	if !ok {
		// Capability not wired: emit a terminal EXIT so the browser session
		// ends cleanly instead of waiting forever.
		return c.sendExecOutput(ctx, &platformv1.WorkerExecOutput{SessionId: command.SessionId, Kind: "EXIT", ExitCode: -1, ErrorCode: "UNAVAILABLE"}, outbound)
	}
	emit := func(out *platformv1.WorkerExecOutput) error {
		return c.sendExecOutput(ctx, out, outbound)
	}
	return executor.HandleExecCommand(ctx, command, emit)
}

func (c *WorkerClient) sendExecOutput(ctx context.Context, out *platformv1.WorkerExecOutput, outbound chan<- *platformv1.WorkerEnvelope) error {
	if out == nil || out.SessionId == "" {
		return workerprotocol.ErrProtocol
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_ExecOutput{ExecOutput: out}}:
		return nil
	}
}

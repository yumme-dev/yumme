package workerclient

import (
	"context"
	"fmt"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kubeexec"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// execOutputSendTimeout bounds one exec output enqueue so a saturated worker
// stream unwinds the exec session (EXEC_FAILED) instead of parking the exec
// pipeline goroutine forever.
const execOutputSendTimeout = 5 * time.Second

// Optional capability interface implemented by workerexec.Executor when the
// node enables the container web terminal. The worker client degrades
// gracefully when the connected executor lacks it.
type ExecCommandExecutor interface {
	HandleExecCommand(ctx context.Context, command *platformv1.WorkerExecCommand, emit kubeexec.EmitFunc) error
	CloseExecSessions()
}

// handleExecCommand feeds one container web terminal command to the exec
// session manager. It runs on the dedicated exec pipeline goroutine (see
// runOnce), never inline on the stream receive loop: OPEN performs Kubernetes
// API calls, and STDIN/RESIZE/CLOSE enqueue without blocking, so the receive
// loop can never stall behind terminal traffic.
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
	timer := time.NewTimer(execOutputSendTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		// Bounded enqueue: a saturated outbound stream fails this frame
		// instead of parking the exec pipeline on a dead connection.
		return fmt.Errorf("exec output enqueue timed out after %s", execOutputSendTimeout)
	case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_ExecOutput{ExecOutput: out}}:
		return nil
	}
}

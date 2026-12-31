package workerclient

import (
	"context"
	"fmt"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kubetunnel"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// tunnelOutputSendTimeout bounds one tunnel output enqueue so a saturated
// worker mTLS stream fails cleanly instead of wedging the tunnel pipeline.
const tunnelOutputSendTimeout = 5 * time.Second

// TunnelCommandHandler is implemented by *kubetunnel.Manager.
type TunnelCommandHandler interface {
	Handle(ctx context.Context, cmd *platformv1.WorkerTunnelCommand, emit kubetunnel.EmitFunc) error
	CloseAll()
}

// TunnelDispatcher wraps a kubetunnel handler and an output emitter so Wave 2C
// worker_client.go can dispatch WorkerTunnelCommand in a few lines.
type TunnelDispatcher struct {
	handler TunnelCommandHandler
	emit    kubetunnel.EmitFunc
}

// NewTunnelDispatcher returns a dispatcher forwarding commands to handler and
// emitting outputs via emit.
func NewTunnelDispatcher(handler TunnelCommandHandler, emit kubetunnel.EmitFunc) *TunnelDispatcher {
	return &TunnelDispatcher{handler: handler, emit: emit}
}

// HandleCommand validates and dispatches one WorkerTunnelCommand.
func (d *TunnelDispatcher) HandleCommand(ctx context.Context, cmd *platformv1.WorkerTunnelCommand) error {
	if cmd == nil || cmd.SessionId == "" || cmd.Kind == "" {
		return workerprotocol.ErrProtocol
	}
	if d == nil || d.emit == nil {
		return workerprotocol.ErrProtocol
	}
	if d.handler == nil {
		return d.emit(&platformv1.WorkerTunnelOutput{
			SessionId: cmd.SessionId,
			Kind:      kubetunnel.KindError,
			ErrorCode: kubetunnel.CodeUnavailable,
			Message:   "tunnel capability unavailable",
		})
	}
	return d.handler.Handle(ctx, cmd, d.emit)
}

// CloseAll terminates every active tunnel session managed by the dispatcher.
func (d *TunnelDispatcher) CloseAll() {
	if d != nil && d.handler != nil {
		d.handler.CloseAll()
	}
}

// handleTunnelCommand dispatches one WorkerTunnelCommand through dispatcher
// and sends outputs onto outbound with a bounded enqueue timeout.
func (c *WorkerClient) handleTunnelCommand(ctx context.Context, cmd *platformv1.WorkerTunnelCommand, dispatcher *TunnelDispatcher, outbound chan<- *platformv1.WorkerEnvelope) error {
	if cmd == nil || cmd.SessionId == "" || cmd.Kind == "" {
		return workerprotocol.ErrProtocol
	}
	if dispatcher == nil {
		return c.sendTunnelOutput(ctx, &platformv1.WorkerTunnelOutput{
			SessionId: cmd.SessionId,
			Kind:      kubetunnel.KindError,
			ErrorCode: kubetunnel.CodeUnavailable,
			Message:   "tunnel capability unavailable",
		}, outbound)
	}
	return dispatcher.HandleCommand(ctx, cmd)
}

func (c *WorkerClient) sendTunnelOutput(ctx context.Context, out *platformv1.WorkerTunnelOutput, outbound chan<- *platformv1.WorkerEnvelope) error {
	if out == nil || out.SessionId == "" {
		return workerprotocol.ErrProtocol
	}
	timer := time.NewTimer(tunnelOutputSendTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("tunnel output enqueue timed out after %s", tunnelOutputSendTimeout)
	case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_TunnelOutput{TunnelOutput: out}}:
		return nil
	}
}

const tunnelCommandEnqueueTimeout = 100 * time.Millisecond

func enqueueTunnelCommand(ctx context.Context, queue chan<- *platformv1.WorkerTunnelCommand, cmd *platformv1.WorkerTunnelCommand) error {
	timer := time.NewTimer(tunnelCommandEnqueueTimeout)
	defer timer.Stop()
	select {
	case queue <- cmd:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return workerprotocol.ErrSpoolFull
	}
}

func (c *WorkerClient) failSaturatedTunnel(ctx context.Context, sessionID string, dispatcher *TunnelDispatcher, outbound chan<- *platformv1.WorkerEnvelope) {
	_ = c.sendTunnelOutput(ctx, &platformv1.WorkerTunnelOutput{SessionId: sessionID, Kind: kubetunnel.KindError, ErrorCode: "RESOURCE_EXHAUSTED", Message: "tunnel command queue saturated"}, outbound)
	_ = dispatcher.HandleCommand(ctx, &platformv1.WorkerTunnelCommand{SessionId: sessionID, Kind: kubetunnel.KindClose})
}

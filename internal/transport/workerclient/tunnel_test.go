package workerclient

import (
	"context"
	"errors"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kubetunnel"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

type fakeTunnelHandler struct {
	cmds      []*platformv1.WorkerTunnelCommand
	closedAll bool
}

func (f *fakeTunnelHandler) Handle(_ context.Context, cmd *platformv1.WorkerTunnelCommand, emit kubetunnel.EmitFunc) error {
	f.cmds = append(f.cmds, cmd)
	switch cmd.Kind {
	case kubetunnel.KindOpen:
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: kubetunnel.KindOpened})
	case kubetunnel.KindFrame:
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: kubetunnel.KindFrame, Frame: cmd.Frame})
	case kubetunnel.KindClose:
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: kubetunnel.KindClosed})
	}
	return nil
}

func (f *fakeTunnelHandler) CloseAll() { f.closedAll = true }

func TestTunnelDispatcherForwardsOpenFrameClose(t *testing.T) {
	handler := &fakeTunnelHandler{}
	var outs []*platformv1.WorkerTunnelOutput
	disp := NewTunnelDispatcher(handler, func(out *platformv1.WorkerTunnelOutput) error {
		outs = append(outs, out)
		return nil
	})

	cmds := []*platformv1.WorkerTunnelCommand{
		{SessionId: "tun-1", Kind: kubetunnel.KindOpen, TargetPort: 8080},
		{SessionId: "tun-1", Kind: kubetunnel.KindFrame, Frame: []byte("hello")},
		{SessionId: "tun-1", Kind: kubetunnel.KindClose},
	}
	for _, cmd := range cmds {
		if err := disp.HandleCommand(context.Background(), cmd); err != nil {
			t.Fatalf("HandleCommand(%s): %v", cmd.Kind, err)
		}
	}
	if len(handler.cmds) != 3 || len(outs) != 3 {
		t.Fatalf("got cmds=%d outs=%d, want 3/3", len(handler.cmds), len(outs))
	}
	if outs[0].Kind != kubetunnel.KindOpened || outs[1].Kind != kubetunnel.KindFrame || outs[2].Kind != kubetunnel.KindClosed {
		t.Fatalf("unexpected outputs: %+v", outs)
	}
	if string(outs[1].Frame) != "hello" {
		t.Fatalf("frame mismatch: %q", outs[1].Frame)
	}
	disp.CloseAll()
	if !handler.closedAll {
		t.Fatal("expected CloseAll to delegate")
	}
}

func TestTunnelDispatcherNilHandlerAndValidation(t *testing.T) {
	var outs []*platformv1.WorkerTunnelOutput
	disp := NewTunnelDispatcher(nil, func(out *platformv1.WorkerTunnelOutput) error {
		outs = append(outs, out)
		return nil
	})

	if err := disp.HandleCommand(context.Background(), nil); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("expected ErrProtocol for nil cmd, got %v", err)
	}
	if err := disp.HandleCommand(context.Background(), &platformv1.WorkerTunnelCommand{SessionId: "tun-x", Kind: kubetunnel.KindOpen}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(outs) != 1 || outs[0].Kind != kubetunnel.KindError || outs[0].ErrorCode != kubetunnel.CodeUnavailable {
		t.Fatalf("expected UNAVAILABLE error output, got %+v", outs)
	}
}

func TestTunnelQueueSaturationReturnsError(t *testing.T) {
	queue := make(chan *platformv1.WorkerTunnelCommand, 1)
	queue <- &platformv1.WorkerTunnelCommand{SessionId: "first"}
	if err := enqueueTunnelCommand(context.Background(), queue, &platformv1.WorkerTunnelCommand{SessionId: "second"}); !errors.Is(err, workerprotocol.ErrSpoolFull) {
		t.Fatalf("expected saturation, got %v", err)
	}
	handler := &fakeTunnelHandler{}
	outbound := make(chan *platformv1.WorkerEnvelope, 1)
	dispatcher := NewTunnelDispatcher(handler, func(*platformv1.WorkerTunnelOutput) error { return nil })
	(&WorkerClient{}).failSaturatedTunnel(context.Background(), "second", dispatcher, outbound)
	out := (<-outbound).GetTunnelOutput()
	if out.GetKind() != kubetunnel.KindError || out.GetErrorCode() != "RESOURCE_EXHAUSTED" || len(handler.cmds) != 1 || handler.cmds[0].Kind != kubetunnel.KindClose {
		t.Fatalf("saturation did not close session: %v %+v", out, handler.cmds)
	}
}

func TestSplitNodeMetricBatch(t *testing.T) {
	batch := &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: "cluster", Samples: make([]*platformv1.WorkerNodeMetricSample, 257)}
	chunks := splitNodeMetricBatch(batch)
	if len(chunks) != 2 || len(chunks[0].Samples) != 256 || len(chunks[1].Samples) != 1 || chunks[1].ClusterNodeUid != "cluster" {
		t.Fatalf("bad chunks: %+v", chunks)
	}
}

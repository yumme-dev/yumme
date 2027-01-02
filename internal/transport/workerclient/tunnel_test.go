package workerclient

import (
	"connectrpc.com/connect"
	"context"
	"errors"
	"fmt"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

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

type saturationTunnelHandler struct {
	started chan struct{}
	release chan struct{}
	mu      sync.Mutex
	kinds   []string
}

func (h *saturationTunnelHandler) Handle(ctx context.Context, cmd *platformv1.WorkerTunnelCommand, _ kubetunnel.EmitFunc) error {
	h.mu.Lock()
	h.kinds = append(h.kinds, cmd.Kind)
	h.mu.Unlock()
	if cmd.Kind == kubetunnel.KindOpen {
		close(h.started)
		select {
		case <-h.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
func (h *saturationTunnelHandler) CloseAll() {}

type saturationGateway struct {
	platformv1connect.UnimplementedWorkerGatewayHandler
	handler *saturationTunnelHandler
	result  chan error
}

func (g *saturationGateway) Connect(ctx context.Context, stream *connect.BidiStream[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]) error {
	_, err := stream.Receive()
	if err != nil {
		return err
	}
	if err := stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Welcome{Welcome: &platformv1.WorkerWelcome{NodeId: "node", WorkerId: "worker", ConnectionEpoch: 1, QualificationNonce: "nonce"}}}); err != nil {
		return err
	}
	send := func(cmd *platformv1.WorkerTunnelCommand) error {
		return stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: cmd}})
	}
	if err := send(&platformv1.WorkerTunnelCommand{SessionId: "saturated", Kind: kubetunnel.KindOpen}); err != nil {
		return err
	}
	select {
	case <-g.handler.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	for i := 0; i < outboundBuffer+3; i++ {
		if err := send(&platformv1.WorkerTunnelCommand{SessionId: "saturated", Kind: kubetunnel.KindFrame}); err != nil {
			return err
		}
	}
	if err := stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_MachineBuildConfigRequest{MachineBuildConfigRequest: &platformv1.WorkerMachineBuildConfigRequest{RequestId: "other"}}}); err != nil {
		return err
	}
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if msg.GetMachineBuildConfigResponse().GetRequestId() == "other" {
			break
		}
	}
	close(g.handler.release)
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if out := msg.GetTunnelOutput(); out != nil && out.Kind == kubetunnel.KindError && out.ErrorCode == "RESOURCE_EXHAUSTED" {
			break
		}
	}
	if err := send(&platformv1.WorkerTunnelCommand{SessionId: "saturated", Kind: kubetunnel.KindFrame}); err != nil {
		return err
	}
	if err := stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_MachineBuildConfigRequest{MachineBuildConfigRequest: &platformv1.WorkerMachineBuildConfigRequest{RequestId: "after"}}}); err != nil {
		return err
	}
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if msg.GetMachineBuildConfigResponse().GetRequestId() == "after" {
			break
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		g.handler.mu.Lock()
		kinds := append([]string(nil), g.handler.kinds...)
		g.handler.mu.Unlock()
		if len(kinds) >= 2 {
			if len(kinds) != 2 || kinds[0] != kubetunnel.KindOpen || kinds[1] != kubetunnel.KindClose {
				g.result <- fmt.Errorf("unexpected commands: %v", kinds)
			} else {
				g.result <- nil
			}
			<-ctx.Done()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("close not delivered")
		}
		time.Sleep(time.Millisecond * 10)
	}
}

func TestWorkerClientTunnelSaturationKeepsControlStreamAlive(t *testing.T) {
	handler := &saturationTunnelHandler{started: make(chan struct{}), release: make(chan struct{})}
	gateway := &saturationGateway{handler: handler, result: make(chan error, 1)}
	path, service := platformv1connect.NewWorkerGatewayHandler(gateway)
	mux := http.NewServeMux()
	mux.Handle(path, service)
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := &WorkerClient{http: server.Client(), config: WorkerConfig{URL: server.URL, NodeID: "node", WorkerID: "worker", Journal: journal, Tunnel: handler, HeartbeatInterval: time.Hour, RetransmitInterval: time.Hour}, active: map[string]bool{}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.runOnce(ctx) }()
	select {
	case err := <-gateway.result:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("stream ended early: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for unrelated response and tunnel close")
	}
	cancel()
	<-done
}

type terminatingTunnelHandler struct {
	mu     sync.Mutex
	frames int
}

func (h *terminatingTunnelHandler) Handle(_ context.Context, cmd *platformv1.WorkerTunnelCommand, emit kubetunnel.EmitFunc) error {
	if cmd.Kind == kubetunnel.KindFrame {
		h.mu.Lock()
		h.frames++
		h.mu.Unlock()
		return nil
	}
	if cmd.Kind == kubetunnel.KindOpen {
		kind := kubetunnel.KindClosed
		if cmd.SessionId == "session-0" {
			kind = kubetunnel.KindError
		}
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: kind})
	}
	return nil
}
func (*terminatingTunnelHandler) CloseAll() {}

type terminatingGateway struct {
	platformv1connect.UnimplementedWorkerGatewayHandler
	result chan error
}

func (g *terminatingGateway) Connect(ctx context.Context, stream *connect.BidiStream[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]) error {
	_, err := stream.Receive()
	if err != nil {
		return err
	}
	if err := stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Welcome{Welcome: &platformv1.WorkerWelcome{NodeId: "node", WorkerId: "worker", ConnectionEpoch: 1, QualificationNonce: "nonce"}}}); err != nil {
		return err
	}
	send := func(id, kind string) error {
		return stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_TunnelCommand{TunnelCommand: &platformv1.WorkerTunnelCommand{SessionId: id, Kind: kind}}})
	}
	for i := 0; i < 257; i++ {
		id := fmt.Sprintf("session-%d", i)
		if err := send(id, kubetunnel.KindOpen); err != nil {
			return err
		}
		for {
			msg, err := stream.Receive()
			if err != nil {
				return err
			}
			if out := msg.GetTunnelOutput(); out != nil && out.SessionId == id {
				want := kubetunnel.KindClosed
				if i == 0 {
					want = kubetunnel.KindError
				}
				if out.Kind != want {
					g.result <- fmt.Errorf("unexpected output: %v", out)
					return nil
				}
				break
			}
		}
		if err := send(id, kubetunnel.KindFrame); err != nil {
			return err
		}
	}
	if err := stream.Send(&platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_MachineBuildConfigRequest{MachineBuildConfigRequest: &platformv1.WorkerMachineBuildConfigRequest{RequestId: "after"}}}); err != nil {
		return err
	}
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if msg.GetMachineBuildConfigResponse().GetRequestId() == "after" {
			g.result <- nil
			<-ctx.Done()
			return nil
		}
	}
}
func TestWorkerTerminatedTunnelsReleaseCapacityAndDropLateFrames(t *testing.T) {
	handler := &terminatingTunnelHandler{}
	gateway := &terminatingGateway{result: make(chan error, 1)}
	path, service := platformv1connect.NewWorkerGatewayHandler(gateway)
	mux := http.NewServeMux()
	mux.Handle(path, service)
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := &WorkerClient{http: server.Client(), config: WorkerConfig{URL: server.URL, NodeID: "node", WorkerID: "worker", Journal: journal, Tunnel: handler, HeartbeatInterval: time.Hour, RetransmitInterval: time.Hour}, active: map[string]bool{}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.runOnce(ctx) }()
	select {
	case err := <-gateway.result:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("stream ended: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out")
	}
	cancel()
	<-done
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if handler.frames != 0 {
		t.Fatalf("delivered %d late frames", handler.frames)
	}
}

package tunnelproto

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	goruntime "runtime"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// In-memory wire pair: connects two muxes through bounded channels so flow
// control and backpressure are exercised for real.
// ---------------------------------------------------------------------------

// wirePair is a full-duplex, bounded, ordered frame transport connecting two
// muxes. Send callbacks push into bounded channels; pump goroutines deliver
// frames into the peer's Receive.
type wirePair struct {
	a2b       chan []byte
	b2a       chan []byte
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

const wireBufferedFrames = 4

func newWirePair() *wirePair {
	return &wirePair{
		a2b:  make(chan []byte, wireBufferedFrames),
		b2a:  make(chan []byte, wireBufferedFrames),
		done: make(chan struct{}),
	}
}

// attach connects mux to the wire with a pump goroutine per direction.
func (w *wirePair) attach(mux *Mux, inbound <-chan []byte, outbound chan<- []byte) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		for {
			select {
			case frame := <-inbound:
				if err := mux.Receive(frame); err != nil {
					// Session-level violations terminate the pump; the
					// owning test asserts on mux state separately.
					return
				}
			case <-w.done:
				return
			}
		}
	}()
}

// senderFor returns a SendFunc pushing encoded frames onto the wire. It
// blocks when the bounded channel is full, creating real backpressure.
func (w *wirePair) senderFor(outbound chan<- []byte) SendFunc {
	return func(frame []byte) error {
		select {
		case outbound <- frame:
			return nil
		case <-w.done:
			return fmt.Errorf("tunnelproto test: wire closed")
		}
	}
}

// close tears down the wire and waits for the pumps to exit. Idempotent.
func (w *wirePair) close() {
	w.closeOnce.Do(func() {
		close(w.done)
	})
	w.wg.Wait()
}

// newClientWorkerPair builds a client-direction and a worker-direction mux
// connected over one wire pair.
func newClientWorkerPair(t *testing.T, clientOnStream, workerOnStream StreamHandler) (*Mux, *Mux, *wirePair) {
	t.Helper()
	wire := newWirePair()

	clientCodec, err := NewPlainCodec("pair-session")
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	workerCodec, err := NewPlainCodec("pair-session")
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	client, err := NewMux(MuxConfig{Codec: clientCodec, Direction: DirectionClientToWorker, Send: wire.senderFor(wire.a2b), OnStream: clientOnStream})
	if err != nil {
		t.Fatalf("NewMux(client): %v", err)
	}
	worker, err := NewMux(MuxConfig{Codec: workerCodec, Direction: DirectionWorkerToClient, Send: wire.senderFor(wire.b2a), OnStream: workerOnStream})
	if err != nil {
		t.Fatalf("NewMux(worker): %v", err)
	}
	wire.attach(client, wire.b2a, wire.a2b)
	wire.attach(worker, wire.a2b, wire.b2a)

	t.Cleanup(func() {
		client.Close()
		worker.Close()
		wire.close()
	})
	return client, worker, wire
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------------------------------------------------------------------
// Basic echo
// ---------------------------------------------------------------------------

func TestMuxSingleStreamEcho(t *testing.T) {
	client, _, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		defer stream.Close()
		if _, err := io.Copy(stream, stream); err != nil {
			t.Errorf("echo copy: %v", err)
		}
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if stream.StreamID() != 1 {
		t.Fatalf("first client stream id = %d, want 1", stream.StreamID())
	}
	payload := []byte("hello tunnel")
	if n, err := stream.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(buf, payload) {
		t.Fatalf("echo mismatch: %q", buf)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := stream.Read(make([]byte, 8)); err != io.EOF {
		t.Fatalf("Read after half-close = %v, want io.EOF", err)
	}
}

func TestMuxEchoAcross16Streams(t *testing.T) {
	const streams = 16
	var wg sync.WaitGroup
	client, _, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		defer stream.Close()
		if _, err := io.Copy(stream, stream); err != nil {
			t.Errorf("echo copy: %v", err)
		}
	})

	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stream, err := client.OpenStream()
			if err != nil {
				t.Errorf("OpenStream[%d]: %v", i, err)
				return
			}
			payload := bytes.Repeat([]byte{byte('a' + i%26)}, 40*1024+i*1024)
			if _, err := stream.Write(payload); err != nil {
				t.Errorf("Write[%d]: %v", i, err)
				return
			}
			if err := stream.CloseWrite(); err != nil {
				t.Errorf("CloseWrite[%d]: %v", i, err)
				return
			}
			got, err := io.ReadAll(stream)
			if err != nil {
				t.Errorf("ReadAll[%d]: %v", i, err)
				return
			}
			want := 40*1024 + i*1024
			if len(got) != want {
				t.Errorf("stream %d echo length = %d, want %d", i, len(got), want)
				return
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("stream %d echo content mismatch", i)
			}
		}(i)
	}
	wg.Wait()
}

func TestMuxWorkerInitiatedStreamsUseEvenIDs(t *testing.T) {
	acceptedCh := make(chan *Stream, 1)
	_, worker, _ := newClientWorkerPair(t, func(stream *Stream) {
		acceptedCh <- stream
	}, nil)

	// The worker side opens a stream; the client accepts it.
	stream, err := worker.OpenStream()
	if err != nil {
		t.Fatalf("worker OpenStream: %v", err)
	}
	if stream.StreamID() != 2 {
		t.Fatalf("first worker stream id = %d, want 2 (even parity)", stream.StreamID())
	}
	if _, err := stream.Write([]byte("from worker")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var accepted *Stream
	select {
	case accepted = <-acceptedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for client to accept the stream")
	}
	got := make([]byte, len("from worker"))
	if _, err := io.ReadFull(accepted, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(got) != "from worker" {
		t.Fatalf("payload mismatch: %q", got)
	}
}

// ---------------------------------------------------------------------------
// Flow control
// ---------------------------------------------------------------------------

func TestMuxLargeTransferWithBackpressure(t *testing.T) {
	const totalBytes = 2 << 20 // > 1 MiB
	client, _, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		defer stream.Close()
		if _, err := io.Copy(stream, stream); err != nil {
			t.Errorf("echo copy: %v", err)
		}
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	wantSum := sha256.Sum256(payload)

	// Full-duplex: read the echo concurrently while writing, mirroring a
	// real tunnel consumer. Writing everything before reading anything
	// would deadlock an immediate echo server (both windows exhaust).
	readDone := make(chan []byte, 1)
	readErr := make(chan error, 1)
	go func() {
		got, err := io.ReadAll(stream)
		readDone <- got
		readErr <- err
	}()

	written := 0
	for written < totalBytes {
		chunk := 64 * 1024
		if written+chunk > totalBytes {
			chunk = totalBytes - written
		}
		n, werr := stream.Write(payload[written : written+chunk])
		if werr != nil {
			t.Fatalf("Write at %d: %v", written, werr)
		}
		written += n
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	select {
	case got := <-readDone:
		if rerr := <-readErr; rerr != nil {
			t.Fatalf("ReadAll: %v", rerr)
		}
		if len(got) != totalBytes {
			t.Fatalf("echo length = %d, want %d", len(got), totalBytes)
		}
		gotSum := sha256.Sum256(got)
		if gotSum != wantSum {
			t.Fatal("echo content mismatch")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("large transfer did not complete; flow control deadlocked")
	}
}

func TestMuxWriteBlocksWhenReaderStalls(t *testing.T) {
	client, _, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		// Deliberately never reads: the writer must block, not drop.
		<-stream.mux.Done()
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	payload := bytes.Repeat([]byte("x"), DefaultStreamWindow+64*1024)

	writeDone := make(chan error, 1)
	go func() {
		_, err := stream.Write(payload)
		writeDone <- err
	}()

	// With the reader stalled, the write cannot complete (window is bounded).
	select {
	case err := <-writeDone:
		t.Fatalf("Write completed while the reader was stalled (err=%v); no backpressure", err)
	case <-time.After(300 * time.Millisecond):
		// Expected: the writer is still blocked on the window.
	}

	// Closing the session aborts the blocked writer.
	client.Close()
	select {
	case err := <-writeDone:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("blocked writer error = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writer was not released by session close")
	}
}

// ---------------------------------------------------------------------------
// Stream lifecycle
// ---------------------------------------------------------------------------

func TestMuxHalfCloseSemantics(t *testing.T) {
	var serverStream *Stream
	ready := make(chan struct{})
	client, _, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		serverStream = stream
		close(ready)
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if _, err := stream.Write([]byte("before fin")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := stream.Write([]byte("after fin")); err == nil {
		t.Fatal("Write after CloseWrite must fail")
	}
	<-ready
	// The server still sees the buffered data, then EOF, and can reply.
	buf, err := io.ReadAll(serverStream)
	if err != nil {
		t.Fatalf("server ReadAll: %v", err)
	}
	if string(buf) != "before fin" {
		t.Fatalf("server payload = %q", buf)
	}
	if _, err := serverStream.Write([]byte("reply")); err != nil {
		t.Fatalf("server reply after peer half-close: %v", err)
	}
	reply := make([]byte, len("reply"))
	if _, err := io.ReadFull(stream, reply); err != nil {
		t.Fatalf("client ReadFull: %v", err)
	}
	if string(reply) != "reply" {
		t.Fatalf("reply = %q", reply)
	}
}

func TestMuxResetAbortsBothSides(t *testing.T) {
	var serverStream *Stream
	ready := make(chan struct{})
	client, worker, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		serverStream = stream
		close(ready)
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	<-ready

	// Server aborts the stream.
	serverStream.Reset(ResetCodeCancelled)

	// The client's blocked read fails with ErrStreamReset and the code.
	if _, err := stream.Read(make([]byte, 8)); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("client Read error = %v, want ErrStreamReset", err)
	}
	if code := stream.ResetCode(); code != ResetCodeCancelled {
		t.Fatalf("client ResetCode = %d, want %d", code, ResetCodeCancelled)
	}
	if _, err := stream.Write([]byte("x")); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("client Write error = %v, want ErrStreamReset", err)
	}
	waitForCondition(t, "worker stream table to drain", func() bool { return worker.ActiveStreams() == 0 })
}

func TestMuxRemoteOpenRefusedWhenNoHandler(t *testing.T) {
	// The client mux refuses remote opens (nil handler); the worker opens.
	client, worker, _ := newClientWorkerPair(t, nil, nil)

	_, err := worker.OpenStream()
	if err == nil {
		t.Fatal("worker OpenStream must fail when the client refuses")
	}
	if !errors.Is(err, ErrStreamReset) {
		t.Fatalf("error = %v, want ErrStreamReset", err)
	}
	var resetErr *StreamResetError
	if !errors.As(err, &resetErr) || resetErr.Code != ResetCodeRefused {
		t.Fatalf("error = %v, want StreamResetError with ResetCodeRefused", err)
	}
	if client.ActiveStreams() != 0 {
		t.Fatalf("refused stream leaked into the table: %d", client.ActiveStreams())
	}
}

func TestMuxMaxStreamsEnforcement(t *testing.T) {
	client, worker, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		// Hold every accepted stream open without reading.
		<-stream.mux.Done()
	})

	var streams []*Stream
	for i := 0; i < MaxStreams; i++ {
		s, err := client.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream[%d]: %v", i, err)
		}
		streams = append(streams, s)
	}
	if _, err := client.OpenStream(); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("error = %v, want ErrTooManyStreams", err)
	}

	// Remote opens beyond the cap are refused with a RESET, not an error.
	// Close one local stream first to free capacity on the worker side.
	streams[0].Reset(ResetCodeCancelled)
	waitForCondition(t, "worker capacity to free", func() bool { return worker.ActiveStreams() == MaxStreams-1 })

	extra, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream after freeing capacity: %v", err)
	}
	if extra.StreamID() == streams[0].StreamID() {
		t.Fatal("stream ids must never be reused")
	}
}

func TestMuxDuplicateOpenIsProtocolError(t *testing.T) {
	// Drive the worker mux manually to control the exact inbound frames.
	// Provide a non-nil OnStream handler so the first OPEN is accepted and
	// occupies stream slot 1.
	worker := newTestMux(t, DirectionWorkerToClient, func(s *Stream) {
		<-s.mux.Done()
	})
	peer := newPeerCodec(t, "manual")

	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1})); err != nil {
		t.Fatalf("first OPEN: %v", err)
	}
	err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1}))
	if !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("duplicate OPEN error = %v, want ErrInvalidFrame", err)
	}
}

func TestMuxRejectsWrongParityOpen(t *testing.T) {
	worker := newTestMux(t, DirectionWorkerToClient, nil)
	peer := newPeerCodec(t, "manual")
	// Workers accept odd remote IDs (client-initiated); even ones collide with local parity.
	err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 2}))
	if !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("error = %v, want ErrInvalidFrame", err)
	}
}

func TestMuxRejectsForeignDirectionFrames(t *testing.T) {
	worker := newTestMux(t, DirectionWorkerToClient, nil)
	peer := newPeerCodec(t, "manual")
	// Encode as if the worker itself had sent it — a worker may only receive
	// client-direction frames.
	err := worker.Receive(mustEncode(t, peer, &Frame{Type: FramePing, Direction: DirectionWorkerToClient}))
	if !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("error = %v, want ErrInvalidFrame", err)
	}
}

func TestMuxFlowControlViolationIsProtocolError(t *testing.T) {
	var violations error
	worker := newTestMux(t, DirectionWorkerToClient, func(s *Stream) {
		<-s.mux.Done()
	})
	peer := newPeerCodec(t, "manual")

	// Establish one remote stream (client-initiated odd ID).
	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1})); err != nil {
		t.Fatalf("Receive OPEN: %v", err)
	}

	// Send one byte more than the granted receive window.
	total := DefaultStreamWindow + 1
	sent := 0
	for sent < total {
		chunk := MaxPayloadBytes
		if sent+chunk > total {
			chunk = total - sent
		}
		err := worker.Receive(mustEncode(t, peer, &Frame{
			Type:     FrameData,
			StreamID: 1,
			Payload:  bytes.Repeat([]byte("z"), chunk),
		}))
		if err != nil {
			violations = err
			break
		}
		sent += chunk
	}
	if violations == nil || !errors.Is(violations, ErrInvalidFrame) {
		t.Fatalf("flow-control violation error = %v, want ErrInvalidFrame", violations)
	}
}

func TestMuxReceiveWindowStaysBoundedAfterConsumingBytes(t *testing.T) {
	ready := make(chan *Stream, 1)
	worker := newTestMux(t, DirectionWorkerToClient, func(s *Stream) {
		ready <- s
		<-s.mux.Done()
	})
	peer := newPeerCodec(t, "manual")

	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1})); err != nil {
		t.Fatalf("Receive OPEN: %v", err)
	}
	s := <-ready

	// Push 128 KiB and drain it completely (triggers WINDOW_UPDATE of 128 KiB).
	chunk := bytes.Repeat([]byte("a"), windowUpdateThreshold)
	for i := 0; i < windowUpdateThreshold/MaxPayloadBytes; i++ {
		if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameData, StreamID: 1, Payload: chunk[i*MaxPayloadBytes : (i+1)*MaxPayloadBytes]})); err != nil {
			t.Fatalf("push chunk %d: %v", i, err)
		}
	}
	buf := make([]byte, windowUpdateThreshold)
	if _, err := io.ReadFull(s, buf); err != nil {
		t.Fatalf("drain: %v", err)
	}

	// Now without draining again, sending DefaultStreamWindow+1 bytes must still be rejected.
	total := DefaultStreamWindow + 1
	sent := 0
	var violation error
	for sent < total {
		n := MaxPayloadBytes
		if sent+n > total {
			n = total - sent
		}
		err := worker.Receive(mustEncode(t, peer, &Frame{
			Type:     FrameData,
			StreamID: 1,
			Payload:  bytes.Repeat([]byte("b"), n),
		}))
		if err != nil {
			violation = err
			break
		}
		sent += n
	}
	if !errors.Is(violation, ErrInvalidFrame) {
		t.Fatalf("expected ErrInvalidFrame when exceeding DefaultStreamWindow after prior reads, got %v", violation)
	}
}

func TestMuxRejectsZeroStreamID(t *testing.T) {
	endpoints := []struct {
		name      string
		localDir  uint8
		remoteDir uint8
	}{
		{"client", DirectionClientToWorker, DirectionWorkerToClient},
		{"worker", DirectionWorkerToClient, DirectionClientToWorker},
	}
	frameTypes := []struct {
		name    string
		typ     FrameType
		payload []byte
	}{
		{"OPEN", FrameOpen, nil},
		{"DATA", FrameData, []byte("x")},
		{"WINDOW_UPDATE", FrameWindowUpdate, appendUint32(nil, 16)},
	}
	for _, ep := range endpoints {
		for _, ft := range frameTypes {
			t.Run(ep.name+"/"+ft.name, func(t *testing.T) {
				mux := newTestMux(t, ep.localDir, func(s *Stream) { <-s.mux.Done() })
				peer := newPeerCodec(t, "manual")
				wire := mustEncode(t, peer, &Frame{
					Type:      ft.typ,
					Direction: ep.remoteDir,
					StreamID:  0,
					Payload:   ft.payload,
				})
				if err := mux.Receive(wire); !errors.Is(err, ErrInvalidFrame) {
					t.Fatalf("%s receiving %s with StreamID=0: err=%v, want ErrInvalidFrame", ep.name, ft.name, err)
				}
			})
		}
	}
}

func TestMuxWindowUpdatePayloadValidation(t *testing.T) {
	worker := newTestMux(t, DirectionWorkerToClient, func(s *Stream) {
		<-s.mux.Done()
	})
	peer := newPeerCodec(t, "manual")
	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1})); err != nil {
		t.Fatalf("Receive OPEN: %v", err)
	}
	err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameWindowUpdate, StreamID: 1, Payload: []byte{1, 2, 3}}))
	if !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("short payload error = %v, want ErrInvalidFrame", err)
	}
	err = worker.Receive(mustEncode(t, peer, &Frame{Type: FrameWindowUpdate, StreamID: 1, Payload: appendUint32(nil, 0)}))
	if !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("zero credit error = %v, want ErrInvalidFrame", err)
	}
}

func TestMuxReadSkipsWindowUpdateAfterRemoteHalfClose(t *testing.T) {
	var mu sync.Mutex
	var sentTypes []FrameType
	peer := newPeerCodec(t, "halfclose-wu")
	decoder := mustPlainCodec(t, "halfclose-wu")

	ready := make(chan *Stream, 1)
	worker, err := NewMux(MuxConfig{
		Codec:     mustPlainCodec(t, "halfclose-wu"),
		Direction: DirectionWorkerToClient,
		Send: func(frame []byte) error {
			f, decErr := decoder.Decode(frame)
			if decErr != nil {
				return decErr
			}
			mu.Lock()
			sentTypes = append(sentTypes, f.Type)
			mu.Unlock()
			return nil
		},
		OnStream: func(s *Stream) {
			ready <- s
		},
	})
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}
	t.Cleanup(func() { _ = worker.Close() })

	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameOpen, StreamID: 1})); err != nil {
		t.Fatalf("OPEN: %v", err)
	}
	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameData, StreamID: 1, Payload: []byte("hello")})); err != nil {
		t.Fatalf("DATA: %v", err)
	}
	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FrameHalfClose, StreamID: 1})); err != nil {
		t.Fatalf("HALF_CLOSE: %v", err)
	}

	s := <-ready
	got, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, typ := range sentTypes {
		if typ == FrameWindowUpdate {
			t.Fatalf("must not emit WINDOW_UPDATE after remote HALF_CLOSE; sent=%v", sentTypes)
		}
	}
}

func TestMuxPingPong(t *testing.T) {
	// Drive the mux manually and capture what it sends back.
	var sent [][]byte
	worker, err := NewMux(MuxConfig{
		Codec:     mustPlainCodec(t, "ping"),
		Direction: DirectionWorkerToClient,
		Send: func(frame []byte) error {
			sent = append(sent, append([]byte(nil), frame...))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}
	peer := newPeerCodec(t, "ping")
	payload := []byte("ping-payload")
	if err := worker.Receive(mustEncode(t, peer, &Frame{Type: FramePing, Payload: payload})); err != nil {
		t.Fatalf("Receive PING: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("mux sent %d frames in response to PING, want 1 PONG", len(sent))
	}
	pong, err := peer.Decode(sent[0])
	if err != nil {
		t.Fatalf("Decode PONG: %v", err)
	}
	if pong.Type != FramePong || !bytes.Equal(pong.Payload, payload) {
		t.Fatalf("pong mismatch: type=%v payload=%q", pong.Type, pong.Payload)
	}
}

// ---------------------------------------------------------------------------
// Session close & cleanup
// ---------------------------------------------------------------------------

func TestMuxSessionCloseNotifiesPeer(t *testing.T) {
	var handlerDone = make(chan struct{})
	var serverGotErr error
	client, worker, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		_, serverGotErr = stream.Read(make([]byte, 16))
		close(handlerDone)
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	// Local state: the stream is aborted and the mux rejects new work.
	if _, err := stream.Read(make([]byte, 4)); !errors.Is(err, ErrClosed) {
		t.Fatalf("stream Read after close = %v, want ErrClosed", err)
	}
	if _, err := client.OpenStream(); !errors.Is(err, ErrClosed) {
		t.Fatalf("OpenStream after close = %v, want ErrClosed", err)
	}
	if err := client.Receive(mustEncode(t, mustPlainCodec(t, "pair-session"), &Frame{Type: FramePing, Direction: DirectionWorkerToClient})); !errors.Is(err, ErrClosed) {
		t.Fatalf("Receive after close = %v, want ErrClosed", err)
	}
	// Peer state: the worker handler observes the session ending and the
	// worker mux itself becomes closed without a looped close frame.
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("worker handler did not observe the session close")
	}
	if !errors.Is(serverGotErr, ErrClosed) {
		t.Fatalf("worker handler error = %v, want ErrClosed", serverGotErr)
	}
	select {
	case <-worker.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("worker mux did not close after the peer session close")
	}
	worker.Close() // idempotent against the remote-initiated close
}

func TestMuxCloseIsIdempotent(t *testing.T) {
	client, worker, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		<-stream.mux.Done()
	})
	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	_ = stream
	if err := worker.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := worker.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if worker.ActiveStreams() != 0 {
		t.Fatalf("streams left after close: %d", worker.ActiveStreams())
	}
}

func TestMuxNoGoroutineLeaks(t *testing.T) {
	baseline := goruntime.NumGoroutine()

	var handlerWG sync.WaitGroup
	client, worker, wire := newClientWorkerPair(t, nil, func(stream *Stream) {
		defer handlerWG.Done()
		defer stream.Close()
		if _, err := io.Copy(stream, stream); err != nil {
			t.Errorf("echo copy: %v", err)
		}
	})

	const streams = 8
	handlerWG.Add(streams)
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stream, err := client.OpenStream()
			if err != nil {
				t.Errorf("OpenStream[%d]: %v", i, err)
				return
			}
			if _, err := stream.Write(bytes.Repeat([]byte("y"), 8*1024)); err != nil {
				t.Errorf("Write[%d]: %v", i, err)
				return
			}
			if err := stream.CloseWrite(); err != nil {
				t.Errorf("CloseWrite[%d]: %v", i, err)
				return
			}
			if _, err := io.ReadAll(stream); err != nil {
				t.Errorf("ReadAll[%d]: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	handlerWG.Wait()

	client.Close()
	worker.Close()
	wire.close()

	waitForCondition(t, "goroutines to settle", func() bool {
		goruntime.GC()
		return goruntime.NumGoroutine() <= baseline+2
	})
}

// ---------------------------------------------------------------------------
// Manual-driving helpers
// ---------------------------------------------------------------------------

// newTestMux builds a mux whose sends are recorded but not delivered.
func newTestMux(t *testing.T, direction uint8, onStream StreamHandler) *Mux {
	t.Helper()
	mux, err := NewMux(MuxConfig{
		Codec:     mustPlainCodec(t, "manual"),
		Direction: direction,
		Send:      func([]byte) error { return nil },
		OnStream:  onStream,
	})
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	return mux
}

// newPeerCodec returns a codec of the opposite role sharing the session id,
// standing in for the peer endpoint when driving frames manually.
func newPeerCodec(t *testing.T, sessionID string) *Codec {
	t.Helper()
	codec, err := NewPlainCodec(sessionID)
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	return codec
}

func mustPlainCodec(t *testing.T, sessionID string) *Codec {
	t.Helper()
	codec, err := NewPlainCodec(sessionID)
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	return codec
}

func TestMuxSequentialStreamsReclaimSlots(t *testing.T) {
	client, worker, _ := newClientWorkerPair(t, nil, func(stream *Stream) {
		defer stream.Close()
		_, _ = io.Copy(stream, stream)
	})
	const total = MaxStreams + 8
	var lastID uint32
	for i := 0; i < total; i++ {
		s, err := client.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream[%d]: %v", i, err)
		}
		if s.StreamID() <= lastID {
			t.Fatalf("stream id did not strictly increase: %d <= %d", s.StreamID(), lastID)
		}
		lastID = s.StreamID()
		msg := []byte("ping")
		if _, err := s.Write(msg); err != nil {
			t.Fatalf("Write[%d]: %v", i, err)
		}
		if err := s.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite[%d]: %v", i, err)
		}
		got, err := io.ReadAll(s)
		if err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("ReadAll[%d] = %q, %v", i, got, err)
		}
	}
	waitForCondition(t, "all stream slots reclaimed", func() bool {
		return client.ActiveStreams() == 0 && worker.ActiveStreams() == 0
	})
}

func TestMuxAEADEcho(t *testing.T) {
	key, err := GenerateSessionKey()
	if err != nil {
		t.Fatalf("GenerateSessionKey: %v", err)
	}
	wire := newWirePair()
	clientCodec, err := NewCodec("aead-mux", key)
	if err != nil {
		t.Fatalf("NewCodec(client): %v", err)
	}
	workerCodec, err := NewCodec("aead-mux", key)
	if err != nil {
		t.Fatalf("NewCodec(worker): %v", err)
	}
	client, err := NewMux(MuxConfig{Codec: clientCodec, Direction: DirectionClientToWorker, Send: wire.senderFor(wire.a2b)})
	if err != nil {
		t.Fatalf("NewMux(client): %v", err)
	}
	worker, err := NewMux(MuxConfig{Codec: workerCodec, Direction: DirectionWorkerToClient, Send: wire.senderFor(wire.b2a), OnStream: func(stream *Stream) {
		defer stream.Close()
		_, _ = io.Copy(stream, stream)
	}})
	if err != nil {
		t.Fatalf("NewMux(worker): %v", err)
	}
	wire.attach(client, wire.b2a, wire.a2b)
	wire.attach(worker, wire.a2b, wire.b2a)
	t.Cleanup(func() {
		_ = client.Close()
		_ = worker.Close()
		wire.close()
	})

	stream, err := client.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	payload := bytes.Repeat([]byte("secret-echo-"), 4096)
	go func() {
		_, _ = stream.Write(payload)
		_ = stream.CloseWrite()
	}()
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("AEAD echo mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// mustEncode encodes frame as a peer-direction frame (defaulting Direction to
// DirectionClientToWorker when unset).
func mustEncode(t *testing.T, peer *Codec, frame *Frame) []byte {
	t.Helper()
	if frame.Direction == 0 {
		frame.Direction = DirectionClientToWorker
	}
	wire, err := peer.Encode(frame)
	if err != nil {
		t.Fatalf("peer Encode: %v", err)
	}
	return wire
}

// silence unused import guards when constants shift
var (
	_ = binary.BigEndian
	_ = fmt.Sprintf
)

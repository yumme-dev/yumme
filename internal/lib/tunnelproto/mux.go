package tunnelproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

// SendFunc delivers one fully encoded wire frame to the peer. It may block
// (backpressure) and must eventually return once the session is torn down.
type SendFunc func(frameBytes []byte) error

// StreamHandler is invoked on a fresh goroutine for every stream opened by
// the peer. Implementations must return once the stream reaches a terminal
// state (EOF, reset or session close) so Mux.Close never waits forever.
type StreamHandler func(stream *Stream)

// Mux multiplexes ordered, lossless logical streams over a single ordered
// frame transport:
//
//   - OpenStream opens a stream (FrameOpen) and blocks until the peer
//     acknowledges (FrameOpenAck), refuses (FrameReset) or the session ends.
//   - OnStream receives peer-opened streams; refusing handlers (nil) answer
//     FrameOpen with FrameReset(ResetCodeRefused).
//   - Every stream carries a bounded send/receive credit window of
//     DefaultStreamWindow bytes; FrameWindowUpdate replenishes credit as the
//     reader consumes bytes. Writes block on window availability instead of
//     dropping data.
//   - CloseWrite sends FrameHalfClose (TCP FIN semantics), Reset aborts one
//     stream with FrameReset and Close tears down the whole session with
//     FrameSessionClose.
//
// The mux spawns exactly one goroutine per accepted peer stream (running the
// StreamHandler) and no other background goroutines, so Close deterministically
// reclaims everything once handlers return.
type Mux struct {
	codec         *Codec
	direction     uint8 // direction stamped onto frames this endpoint sends
	peerDirection uint8 // direction required for frames this endpoint receives
	send          SendFunc
	onStream      StreamHandler

	mu           sync.Mutex
	closed       bool
	closeErr     error
	streams      map[uint32]*Stream
	nextStreamID uint32 // next locally initiated stream ID (parity by role)

	sendMu    sync.Mutex     // serializes encode + send so wire order matches seq order
	recvMu    sync.Mutex     // serializes Receive so frames apply in wire order
	wg        sync.WaitGroup // outstanding StreamHandler goroutines
	closeOnce sync.Once
	done      chan struct{} // closed exactly once when the session tears down
}

// MuxConfig assembles a Mux. Codec, Direction and Send are required.
type MuxConfig struct {
	// Codec encodes and decodes frames (NewCodec or NewPlainCodec).
	Codec *Codec
	// Direction stamps outgoing frames: this endpoint's role. Locally opened
	// streams take odd IDs on the client side and even IDs on the worker side.
	Direction uint8
	// Send delivers one encoded frame to the peer; may block for backpressure.
	Send SendFunc
	// OnStream handles peer-opened streams on a fresh goroutine; nil refuses
	// every remote open with FrameReset(ResetCodeRefused).
	OnStream StreamHandler
}

// NewMux validates the configuration and returns an idle multiplexer.
func NewMux(cfg MuxConfig) (*Mux, error) {
	if cfg.Codec == nil {
		return nil, fmt.Errorf("tunnelproto: mux requires a codec")
	}
	if !ValidDirection(cfg.Direction) {
		return nil, fmt.Errorf("tunnelproto: mux requires a valid direction, got %d", cfg.Direction)
	}
	if cfg.Send == nil {
		return nil, fmt.Errorf("tunnelproto: mux requires a send callback")
	}
	peer, err := PeerDirection(cfg.Direction)
	if err != nil {
		return nil, err
	}
	return &Mux{
		codec:         cfg.Codec,
		direction:     cfg.Direction,
		peerDirection: peer,
		send:          cfg.Send,
		onStream:      cfg.OnStream,
		streams:       make(map[uint32]*Stream),
		done:          make(chan struct{}),
		// Client endpoints initiate odd stream IDs, worker endpoints even,
		// so concurrent opens from both sides never collide.
		nextStreamID: localStreamIDSeed(cfg.Direction),
	}, nil
}

// localStreamIDSeed returns the first locally initiated stream ID for the
// endpoint role: clients open 1, 3, 5..., workers open 2, 4, 6...
func localStreamIDSeed(direction uint8) uint32 {
	if direction == DirectionClientToWorker {
		return 1
	}
	return 2
}

// remoteStreamParityOK reports whether id carries the parity that remote
// initiators must use for this endpoint (opposite of the local parity).
// StreamID 0 is reserved and always rejected.
func (m *Mux) remoteStreamParityOK(id uint32) bool {
	if id == 0 {
		return false
	}
	localOdd := m.direction == DirectionClientToWorker
	return isEven(id) == localOdd // remote parity is the opposite of local
}

func isEven(id uint32) bool { return id%2 == 0 }

// OpenStream opens a logical stream and blocks until the peer acknowledges
// (FrameOpenAck), refuses (FrameReset) or the session ends. The returned
// stream is ready for Read/Write once OpenStream returns.
func (m *Mux) OpenStream() (*Stream, error) {
	m.mu.Lock()
	if m.closed {
		err := m.closeErr
		m.mu.Unlock()
		return nil, err
	}
	if len(m.streams) >= MaxStreams {
		m.mu.Unlock()
		return nil, ErrTooManyStreams
	}
	id := m.nextStreamID
	if id > math.MaxUint32-2 {
		m.mu.Unlock()
		return nil, fmt.Errorf("tunnelproto: stream id space exhausted")
	}
	m.nextStreamID = id + 2
	s := newStream(m, id, true /* local */)
	m.streams[id] = s
	m.mu.Unlock()

	if err := m.sendFrame(FrameOpen, id, nil); err != nil {
		m.removeStream(id)
		s.abort(fmt.Errorf("%w: send OPEN failed: %v", ErrClosed, err))
		return nil, fmt.Errorf("tunnelproto: send OPEN: %w", err)
	}
	if err := s.waitOpen(); err != nil {
		return nil, err
	}
	return s, nil
}

// Receive decodes and dispatches one inbound wire frame. Protocol violations
// (bad framing, sequence errors, flow-control abuse, unexpected stream
// usage) are returned as errors so the session owner can terminate cleanly.
func (m *Mux) Receive(frameBytes []byte) error {
	m.recvMu.Lock()
	defer m.recvMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.mu.Unlock()

	frame, err := m.codec.Decode(frameBytes)
	if err != nil {
		return err
	}
	if frame.Direction != m.peerDirection {
		return fmt.Errorf("%w: incoming frame direction %d does not match peer direction %d", ErrInvalidFrame, frame.Direction, m.peerDirection)
	}
	if frame.Type.streamScoped() && frame.StreamID == 0 {
		return fmt.Errorf("%w: %s requires a non-zero stream id", ErrInvalidFrame, frame.Type)
	}

	switch frame.Type {
	case FrameOpen:
		return m.handleOpen(frame)
	case FrameOpenAck:
		m.withStream(frame.StreamID, func(s *Stream) { s.markOpened() })
		return nil
	case FrameData:
		return m.handleData(frame)
	case FrameWindowUpdate:
		return m.handleWindowUpdate(frame)
	case FrameHalfClose:
		m.withStream(frame.StreamID, func(s *Stream) { s.markRemoteHalfClose() })
		return nil
	case FrameReset:
		if s := m.lookup(frame.StreamID); s != nil {
			code := resetCodeOf(frame.Payload)
			m.removeStream(frame.StreamID)
			s.markReset(code)
			s.abort(ErrStreamReset)
		}
		return nil
	case FramePing:
		return m.sendFrame(FramePong, 0, frame.Payload)
	case FramePong:
		return nil // liveness replies carry no mux state
	case FrameSessionClose:
		m.teardown(ErrClosed, false /* remote already closing */)
		return nil
	default:
		return fmt.Errorf("%w: unknown frame type %d", ErrInvalidFrame, frame.Type)
	}
}

// handleOpen validates a peer-opened stream, acknowledges or refuses it and
// launches the OnStream handler on a fresh goroutine.
func (m *Mux) handleOpen(frame *Frame) error {
	if !m.remoteStreamParityOK(frame.StreamID) {
		return fmt.Errorf("%w: remote OPEN uses stream id %d with wrong parity for this endpoint", ErrInvalidFrame, frame.StreamID)
	}
	m.mu.Lock()
	if s, ok := m.streams[frame.StreamID]; ok {
		_ = s
		m.mu.Unlock()
		return fmt.Errorf("%w: duplicate OPEN for stream %d", ErrInvalidFrame, frame.StreamID)
	}
	if m.onStream == nil || len(m.streams) >= MaxStreams {
		m.mu.Unlock()
		// Refuse politely; the session itself stays healthy.
		return m.sendFrame(FrameReset, frame.StreamID, appendUint32(nil, ResetCodeRefused))
	}
	s := newStream(m, frame.StreamID, false /* remote */)
	m.streams[frame.StreamID] = s
	m.wg.Add(1) // added under mu so a racing Close observes the pending handler
	m.mu.Unlock()

	if err := m.sendFrame(FrameOpenAck, frame.StreamID, nil); err != nil {
		m.removeStream(frame.StreamID)
		s.abort(fmt.Errorf("%w: send OPEN_ACK failed: %v", ErrClosed, err))
		m.wg.Done()
		return fmt.Errorf("tunnelproto: send OPEN_ACK: %w", err)
	}
	go func() {
		defer m.wg.Done()
		m.onStream(s)
	}()
	return nil
}

// handleData applies one FrameData payload to its stream, enforcing the
// receive window granted so far.
func (m *Mux) handleData(frame *Frame) error {
	s := m.lookup(frame.StreamID)
	if s == nil {
		// In-flight bytes for a stream this side already reset are drained.
		return nil
	}
	if err := s.pushData(frame.Payload); err != nil {
		return err
	}
	return nil
}

// handleWindowUpdate grants send credit to its stream.
func (m *Mux) handleWindowUpdate(frame *Frame) error {
	if len(frame.Payload) != controlPayloadBytes {
		return fmt.Errorf("%w: WINDOW_UPDATE payload must be %d bytes, got %d", ErrInvalidFrame, controlPayloadBytes, len(frame.Payload))
	}
	credit := binary.BigEndian.Uint32(frame.Payload)
	if credit == 0 {
		return fmt.Errorf("%w: WINDOW_UPDATE credit must be positive", ErrInvalidFrame)
	}
	s := m.lookup(frame.StreamID)
	if s == nil {
		return nil
	}
	s.addSendWindow(credit)
	return nil
}

// sendFrame encodes and sends one frame for this endpoint's direction. The
// codec assigns the strict per-direction sequence; sendMu keeps wire order
// identical to sequence order.
func (m *Mux) sendFrame(t FrameType, streamID uint32, payload []byte) error {
	frame := &Frame{
		Type:      t,
		Direction: m.direction,
		StreamID:  streamID,
		Payload:   payload,
	}
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	encoded, err := m.codec.Encode(frame)
	if err != nil {
		return err
	}
	return m.send(encoded)
}

// lookup returns the stream for id, or nil when unknown.
func (m *Mux) lookup(id uint32) *Stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

// withStream runs fn with the stream for id when it still exists.
func (m *Mux) withStream(id uint32, fn func(*Stream)) {
	if s := m.lookup(id); s != nil {
		fn(s)
	}
}

// removeStream drops the stream from the table, freeing capacity.
func (m *Mux) removeStream(id uint32) {
	m.mu.Lock()
	delete(m.streams, id)
	m.mu.Unlock()
}

// Close tears down the session: every stream is aborted, peer streams are
// notified with FrameSessionClose and outstanding StreamHandler goroutines
// are waited for. Close is idempotent; it returns the teardown send error of
// the first invocation, if any.
func (m *Mux) Close() error {
	var sendErr error
	m.closeOnce.Do(func() {
		sendErr = m.teardown(ErrClosed, true)
	})
	return sendErr
}

// teardown marks the mux closed, aborts every stream with err and optionally
// notifies the peer with FrameSessionClose. It returns the notification send
// error, if any.
func (m *Mux) teardown(err error, sendCloseFrame bool) error {
	m.mu.Lock()
	if m.closed {
		closeErr := m.closeErr
		m.mu.Unlock()
		return closeErr
	}
	m.closed = true
	m.closeErr = err
	close(m.done)
	streams := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		streams = append(streams, s)
	}
	m.streams = make(map[uint32]*Stream)
	m.mu.Unlock()

	for _, s := range streams {
		s.abort(err)
	}
	var sendErr error
	if sendCloseFrame {
		sendErr = m.sendFrame(FrameSessionClose, 0, nil)
	}
	m.wg.Wait()
	return sendErr
}

// ActiveStreams reports the number of currently open streams.
func (m *Mux) ActiveStreams() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streams)
}

// Done returns a channel that is closed exactly once when the session tears
// down, whether locally (Close), by the peer (FrameSessionClose) or by a
// teardown triggered by the session owner.
func (m *Mux) Done() <-chan struct{} {
	return m.done
}

// resetCodeOf parses a FrameReset payload; empty payloads mean code 0.
func resetCodeOf(payload []byte) uint32 {
	if len(payload) == controlPayloadBytes {
		return binary.BigEndian.Uint32(payload)
	}
	return 0
}

// Stream is one logical, ordered, flow-controlled byte stream inside a
// tunnel session. It implements io.Reader and io.Writer; Write blocks while
// the send window is exhausted instead of dropping data, Read returns
// io.EOF once the peer half-closed and all buffered bytes were consumed.
//
// A Stream is safe for concurrent use by multiple goroutines.
type Stream struct {
	mux   *Mux
	id    uint32
	local bool // initiated locally (awaiting OPEN_ACK until markOpened)

	writeMu sync.Mutex // serializes Write and CloseWrite per stream

	mu sync.Mutex
	// send side
	sendWindow     int64 // remaining peer-granted send credit in bytes
	sendHalfClosed bool
	// receive side
	recvBuf          []byte
	recvReceived     uint64 // total payload bytes received on this stream
	recvGranted      uint64 // total window granted to the peer (initial + updates)
	recvConsumed     uint64 // bytes consumed since the last WINDOW_UPDATE was granted
	remoteHalfClosed bool
	// lifecycle
	opened    bool
	openReset bool
	resetCode uint32
	err       error // first terminal error (ErrStreamReset, ErrClosed, ...)

	readCond  *sync.Cond
	writeCond *sync.Cond
	openCond  *sync.Cond
}

// newStream creates a stream with a fresh receive window.
func newStream(mux *Mux, id uint32, local bool) *Stream {
	s := &Stream{
		mux:         mux,
		id:          id,
		local:       local,
		sendWindow:  DefaultStreamWindow,
		recvGranted: DefaultStreamWindow,
	}
	s.readCond = sync.NewCond(&s.mu)
	s.writeCond = sync.NewCond(&s.mu)
	s.openCond = sync.NewCond(&s.mu)
	return s
}

// StreamID returns the stream identifier.
func (s *Stream) StreamID() uint32 {
	return s.id
}

// ResetCode returns the reset code carried by the inbound FrameReset, if the
// stream was reset by the peer; otherwise 0.
func (s *Stream) ResetCode() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resetCode
}

// waitOpen blocks until the peer acknowledges the OPEN, refuses it or the
// session ends. Refusals surface as *StreamResetError carrying the code.
func (s *Stream) waitOpen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.err != nil {
			if errors.Is(s.err, ErrStreamReset) {
				return &StreamResetError{Code: s.resetCode}
			}
			return s.err
		}
		if s.opened {
			return nil
		}
		if s.openReset {
			return &StreamResetError{Code: s.resetCode}
		}
		s.openCond.Wait()
	}
}

// markOpened completes the OPEN handshake.
func (s *Stream) markOpened() {
	s.mu.Lock()
	s.opened = true
	s.mu.Unlock()
	s.openCond.Broadcast()
}

// markReset records the inbound reset code and marks the stream reset.
func (s *Stream) markReset(code uint32) {
	s.mu.Lock()
	s.resetCode = code
	s.mu.Unlock()
}

// markRemoteHalfClose records the peer's FIN and removes the stream from the
// mux table once both directions are half-closed.
func (s *Stream) markRemoteHalfClose() {
	s.mu.Lock()
	s.remoteHalfClosed = true
	bothClosed := s.sendHalfClosed
	s.mu.Unlock()
	if bothClosed {
		s.mux.removeStream(s.id)
	}
	s.readCond.Broadcast()
}

// pushData appends one inbound data payload, enforcing the granted receive
// window. A window violation is a protocol error.
func (s *Stream) pushData(payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		// Draining in-flight bytes after a local abort is pointless; the
		// caller (Receive) tolerates them silently, so just drop here.
		return nil
	}
	if s.remoteHalfClosed {
		return fmt.Errorf("%w: DATA received after HALF_CLOSE on stream %d", ErrInvalidFrame, s.id)
	}
	if s.recvReceived+uint64(len(payload)) > s.recvGranted {
		return fmt.Errorf("%w: stream %d received %d+%d bytes beyond the granted window of %d", ErrInvalidFrame, s.id, s.recvReceived, len(payload), s.recvGranted)
	}
	s.recvReceived += uint64(len(payload))
	s.recvBuf = append(s.recvBuf, payload...)
	s.readCond.Broadcast()
	return nil
}

// addSendWindow grants additional send credit and wakes blocked writers.
func (s *Stream) addSendWindow(credit uint32) {
	s.mu.Lock()
	if s.sendWindow > math.MaxInt64-int64(credit) {
		s.sendWindow = math.MaxInt64
	} else {
		s.sendWindow += int64(credit)
	}
	s.mu.Unlock()
	s.writeCond.Broadcast()
}

// Read reads up to len(p) bytes received on the stream. It blocks until data
// is available and returns io.EOF after the peer half-closed and the buffer
// drained. A peer reset returns ErrStreamReset; a closed session returns
// ErrClosed. Consumed bytes replenish the peer's send window through
// FrameWindowUpdate frames.
func (s *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	for {
		if s.err != nil {
			n := s.drainLocked(p)
			if n > 0 {
				s.mu.Unlock()
				s.replenish(n)
				return n, nil
			}
			err := s.err
			s.mu.Unlock()
			return 0, err
		}
		if n := s.drainLocked(p); n > 0 {
			var grant uint32
			s.recvConsumed += uint64(n)
			// Replenish promptly on drain, otherwise batch to reduce chatter.
			// Skip once the peer has half-closed; no further DATA can arrive.
			if !s.remoteHalfClosed && (s.recvConsumed >= windowUpdateThreshold || len(s.recvBuf) == 0) {
				grant = uint32(s.recvConsumed)
				s.recvGranted += uint64(grant)
				s.recvConsumed = 0
			}
			s.mu.Unlock()
			if grant > 0 {
				if err := s.mux.sendFrame(FrameWindowUpdate, s.id, appendUint32(nil, grant)); err != nil {
					return n, err
				}
			}
			return n, nil
		}
		if s.remoteHalfClosed {
			err := s.err
			s.mu.Unlock()
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		s.readCond.Wait()
	}
}

// drainLocked copies buffered bytes into p under s.mu.
func (s *Stream) drainLocked(p []byte) int {
	if len(s.recvBuf) == 0 {
		return 0
	}
	n := copy(p, s.recvBuf)
	s.recvBuf = s.recvBuf[n:]
	return n
}

// replenish grants back bytes that were drained without a window update
// (the terminal-error drain path in Read). Best effort: the session is
// already terminating.
func (s *Stream) replenish(n int) {
	s.mu.Lock()
	s.recvGranted += uint64(n)
	s.mu.Unlock()
}

// Write writes p to the stream, blocking while the peer-granted send window
// is exhausted. It returns the number of bytes written and the first error
// encountered (peer reset, closed session or wire send failure). Data is
// chunked into frames of at most MaxPayloadBytes.
func (s *Stream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	switch {
	case s.err != nil:
		err := s.err
		s.mu.Unlock()
		return 0, err
	case s.sendHalfClosed:
		s.mu.Unlock()
		return 0, fmt.Errorf("%w: write after close write on stream %d", ErrInvalidFrame, s.id)
	}
	s.mu.Unlock()

	sent := 0
	for sent < len(p) {
		s.mu.Lock()
		for s.err == nil && s.sendWindow <= 0 {
			s.writeCond.Wait()
		}
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return sent, err
		}
		n := int64(len(p) - sent)
		if n > s.sendWindow {
			n = s.sendWindow
		}
		if n > MaxPayloadBytes {
			n = MaxPayloadBytes
		}
		s.sendWindow -= n
		s.mu.Unlock()

		if err := s.mux.sendFrame(FrameData, s.id, p[sent:sent+int(n)]); err != nil {
			return sent, err
		}
		sent += int(n)
	}
	return sent, nil
}

// CloseWrite sends FrameHalfClose, signaling the peer that no more data will
// be written on this stream. The peer observes io.EOF after draining any
// buffered bytes; the receive direction of this stream stays open.
func (s *Stream) CloseWrite() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return err
	}
	if s.sendHalfClosed {
		s.mu.Unlock()
		return nil // idempotent
	}
	s.sendHalfClosed = true
	bothClosed := s.remoteHalfClosed
	s.mu.Unlock()

	err := s.mux.sendFrame(FrameHalfClose, s.id, nil)
	if bothClosed {
		s.mux.removeStream(s.id)
	}
	return err
}

// Close half-closes the stream (see CloseWrite). Use Reset to abort the
// stream immediately.
func (s *Stream) Close() error {
	return s.CloseWrite()
}

// Reset aborts the stream on both sides with FrameReset carrying code. All
// blocked and future Read/Write calls fail with ErrStreamReset. Reset is
// idempotent and does not send a frame if the stream already ended.
func (s *Stream) Reset(code uint32) {
	s.mu.Lock()
	alreadyEnded := s.err != nil
	if !alreadyEnded {
		s.err = ErrStreamReset
	}
	s.mu.Unlock()
	s.readCond.Broadcast()
	s.writeCond.Broadcast()
	s.openCond.Broadcast()
	if alreadyEnded {
		return
	}
	s.mux.removeStream(s.id)
	// Best effort: wire failures surface through the session owner.
	_ = s.mux.sendFrame(FrameReset, s.id, appendUint32(nil, code))
}

// abort records the first terminal error and wakes every blocked operation.
func (s *Stream) abort(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.readCond.Broadcast()
	s.writeCond.Broadcast()
	s.openCond.Broadcast()
}

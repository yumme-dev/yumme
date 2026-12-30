// Package tunnelproto implements the Yumme tunnel wire protocol: strict,
// sequenced framing with optional AES-256-GCM AEAD, plus an ordered, lossless
// multiplexer (Mux) that carries logical streams inside those frames.
//
// The package is a public library usable from the control plane, the worker
// and the CLI; it therefore depends on the Go standard library ONLY.
//
// # Wire model
//
// Every frame starts with a fixed 20-byte header followed by an optional
// payload:
//
//	version(1B=1) | frameType(1B) | flags(1B) | direction(1B)
//	streamID(4B BE) | seq(8B BE) | payloadLen(4B BE) | payload(<= MaxPayloadBytes)
//
// Both protocol modes share this header:
//
//   - Plain mode (NewPlainCodec) carries the payload verbatim and relies on
//     the surrounding TLS/mTLS transport for confidentiality. It still
//     enforces strict per-direction sequence monotonicity and length checks.
//   - AEAD mode (NewCodec) encrypts the payload with AES-256-GCM under a
//     12-byte deterministic nonce derived from (direction, seq). The AAD
//     binds a length-prefixed sessionID and the full 20-byte frame header, so
//     frames cannot be replayed into another session, direction, stream,
//     frame type, flags value, length or sequence position.
//
// # Stream multiplexing
//
// Mux layers logical streams over the frames. Each stream owns a bounded
// send/receive credit window (FrameWindowUpdate), TCP-style half-close
// (FrameHalfClose), abort (FrameReset) and session teardown
// (FrameSessionClose). Locally initiated streams use odd stream IDs on the
// client side and even stream IDs on the worker side; remotely initiated
// streams must use the opposite parity, which prevents ID collisions when
// both endpoints open streams concurrently.
//
// Security invariants enforced here (see the codec and mux sources):
//
//   - Strict per-direction send/receive sequence: seq starts at 1 and must
//     advance by exactly one per frame; any gap, replay or reorder is
//     rejected with ErrOutOfOrder.
//   - AEAD mode rejects wrong keys, wrong session IDs, tampered ciphertext,
//     wrong direction and wrong sequence placement with ErrAuthFailed.
//   - Malformed headers, unknown frame types, invalid directions and
//     oversized payloads are rejected with ErrInvalidFrame.
//   - Stream receive windows are bounded; a peer sending beyond the granted
//     window is a protocol violation.
package tunnelproto

import (
	"crypto/rand"
	"errors"
	"fmt"
)

// Protocol constants shared by every frame on the wire.
const (
	// ProtocolVersion stamps the header version byte; only version 1 exists.
	ProtocolVersion uint8 = 1
	// HeaderSize is the fixed size of the frame header in bytes.
	HeaderSize = 20
	// KeySize is the exact AES-256 session key length in bytes.
	KeySize = 32
	// MaxPayloadBytes bounds the application payload carried by one frame.
	MaxPayloadBytes = 32 << 10
	// DefaultStreamWindow is the initial per-stream send/receive credit in
	// bytes; FrameWindowUpdate replenishes it as the reader consumes bytes.
	DefaultStreamWindow = 256 << 10
	// MaxStreams bounds the number of concurrently open streams per session.
	MaxStreams = 64
	// OverheadBytes is the AES-256-GCM tag appended to the payload on the
	// wire in AEAD mode (aead.Overhead() for the constructed cipher).
	OverheadBytes = 16
	// MaxWireFrameSize bounds one fully encoded frame; callers that size
	// receive buffers (e.g. stream relays) can use it as a hard cap.
	MaxWireFrameSize = HeaderSize + MaxPayloadBytes + OverheadBytes
)

// Frame travel directions. A frame always carries the direction of its
// sender: frames from the CLI (relayed by the control plane) are
// DirectionClientToWorker, frames from the worker are
// DirectionWorkerToClient.
const (
	DirectionClientToWorker uint8 = 1
	DirectionWorkerToClient uint8 = 2
)

// ValidDirection reports whether d is one of the two protocol directions.
func ValidDirection(d uint8) bool {
	return d == DirectionClientToWorker || d == DirectionWorkerToClient
}

// PeerDirection returns the direction opposite to d.
func PeerDirection(d uint8) (uint8, error) {
	switch d {
	case DirectionClientToWorker:
		return DirectionWorkerToClient, nil
	case DirectionWorkerToClient:
		return DirectionClientToWorker, nil
	default:
		return 0, fmt.Errorf("tunnelproto: invalid direction %d", d)
	}
}

// FrameType enumerates the frame kinds of the tunnel protocol.
type FrameType uint8

// Frame types. FrameOpen/FrameOpenAck establish logical streams, FrameData
// carries stream bytes, FrameWindowUpdate grants send credit,
// FrameHalfClose is a TCP-style FIN, FrameReset aborts one stream,
// FramePing/FramePong are session-level liveness probes and
// FrameSessionClose tears down the whole session.
const (
	FrameOpen FrameType = iota + 1
	FrameOpenAck
	FrameData
	FrameWindowUpdate
	FrameHalfClose
	FrameReset
	FramePing
	FramePong
	FrameSessionClose
)

// valid reports whether t is a defined frame type.
func (t FrameType) valid() bool {
	return t >= FrameOpen && t <= FrameSessionClose
}

// streamScoped reports whether t operates on a logical stream and therefore
// requires a non-zero StreamID.
func (t FrameType) streamScoped() bool {
	switch t {
	case FrameOpen, FrameOpenAck, FrameData, FrameWindowUpdate, FrameHalfClose, FrameReset:
		return true
	default:
		return false
	}
}

// String returns the protocol name of the frame type.
func (t FrameType) String() string {
	switch t {
	case FrameOpen:
		return "OPEN"
	case FrameOpenAck:
		return "OPEN_ACK"
	case FrameData:
		return "DATA"
	case FrameWindowUpdate:
		return "WINDOW_UPDATE"
	case FrameHalfClose:
		return "HALF_CLOSE"
	case FrameReset:
		return "RESET"
	case FramePing:
		return "PING"
	case FramePong:
		return "PONG"
	case FrameSessionClose:
		return "SESSION_CLOSE"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", uint8(t))
	}
}

// Reset codes carried in the FrameReset payload as a uint32 big-endian.
const (
	ResetCodeRefused       uint32 = 1 // stream refused (capacity or policy)
	ResetCodeProtocolError uint32 = 2 // sender observed a protocol violation
	ResetCodeDialFailed    uint32 = 3 // target dial failed
	ResetCodeCancelled     uint32 = 4 // stream aborted by the local initiator
)

// controlPayloadBytes is the exact payload size of FrameWindowUpdate and
// FrameReset frames (one uint32 big-endian).
const controlPayloadBytes = 4

// windowUpdateThreshold batches receive-window replenishment: an update is
// sent once at least this many bytes were consumed, or whenever the receive
// buffer drains completely.
const windowUpdateThreshold = 128 << 10

// Sentinel errors returned by the codec and the mux. Callers should match
// with errors.Is.
var (
	// ErrOutOfOrder rejects sequence gaps, replays and reorders; the strict
	// monotonic per-direction sequence is the core anti-replay invariant.
	ErrOutOfOrder = errors.New("tunnelproto: frame sequence out of order")
	// ErrAuthFailed rejects frames failing AEAD verification (wrong key,
	// wrong session ID, tampered ciphertext or mismatched direction/seq).
	ErrAuthFailed = errors.New("tunnelproto: frame authentication failed")
	// ErrInvalidFrame rejects structurally invalid frames: bad version,
	// unknown frame type, invalid direction, malformed header or payload
	// length, oversized payloads and malformed control payloads.
	ErrInvalidFrame = errors.New("tunnelproto: invalid frame")
	// ErrClosed reports the session (mux) is closed.
	ErrClosed = errors.New("tunnelproto: session closed")
	// ErrStreamReset reports the stream was reset by the peer or locally.
	ErrStreamReset = errors.New("tunnelproto: stream reset")
	// ErrTooManyStreams reports the mux stream table is full.
	ErrTooManyStreams = errors.New("tunnelproto: too many streams")
)

// StreamResetError reports a stream refused or aborted by the peer and
// carries the peer's reset code. It wraps ErrStreamReset, so callers can
// match with errors.Is and recover the code with errors.As.
type StreamResetError struct {
	Code uint32
}

// Error implements the error interface.
func (e *StreamResetError) Error() string {
	return fmt.Sprintf("tunnelproto: stream reset (code %d)", e.Code)
}

// Unwrap exposes ErrStreamReset for errors.Is.
func (e *StreamResetError) Unwrap() error {
	return ErrStreamReset
}

// Frame is one decoded tunnel frame. Payload holds the application bytes
// (already decrypted in AEAD mode). Encode assigns Version, Flags and Seq
// itself; callers fill Type, Direction, StreamID and Payload.
type Frame struct {
	Version   uint8
	Type      FrameType
	Flags     uint8
	Direction uint8
	StreamID  uint32
	Seq       uint64
	Payload   []byte
}

// GenerateSessionKey returns a fresh KeySize-byte AES-256 session key drawn
// from crypto/rand.
func GenerateSessionKey() ([]byte, error) {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("tunnelproto: generate session key: %w", err)
	}
	return key, nil
}

// frameHeader is the parsed 20-byte frame header.
type frameHeader struct {
	version    uint8
	frameType  FrameType
	flags      uint8
	direction  uint8
	streamID   uint32
	seq        uint64
	payloadLen uint32
}

// appendHeader appends the fixed 20-byte header encoding of h to dst.
func appendHeader(dst []byte, h frameHeader) []byte {
	dst = append(dst,
		h.version,
		byte(h.frameType),
		h.flags,
		h.direction,
	)
	dst = appendUint32(dst, h.streamID)
	dst = appendUint64(dst, h.seq)
	dst = appendUint32(dst, h.payloadLen)
	return dst
}

// parseHeader parses and validates the fixed 20-byte header prefix of data.
func parseHeader(data []byte) (frameHeader, error) {
	var h frameHeader
	h.version = data[0]
	if h.version != ProtocolVersion {
		return h, fmt.Errorf("%w: unsupported protocol version %d", ErrInvalidFrame, h.version)
	}
	h.frameType = FrameType(data[1])
	if !h.frameType.valid() {
		return h, fmt.Errorf("%w: unknown frame type %d", ErrInvalidFrame, data[1])
	}
	h.flags = data[2]
	h.direction = data[3]
	if !ValidDirection(h.direction) {
		return h, fmt.Errorf("%w: invalid direction %d", ErrInvalidFrame, h.direction)
	}
	h.streamID = readUint32(data[4:])
	h.seq = readUint64(data[8:])
	h.payloadLen = readUint32(data[16:])
	return h, nil
}

// appendUint32 appends v as 4-byte big-endian.
func appendUint32(dst []byte, v uint32) []byte {
	return append(dst, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// appendUint64 appends v as 8-byte big-endian.
func appendUint64(dst []byte, v uint64) []byte {
	return append(dst, byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

func readUint32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func readUint64(b []byte) uint64 {
	return uint64(b[0])<<56 | uint64(b[1])<<48 | uint64(b[2])<<40 | uint64(b[3])<<32 |
		uint64(b[4])<<24 | uint64(b[5])<<16 | uint64(b[6])<<8 | uint64(b[7])
}

// deriveNonce builds the 12-byte AES-GCM nonce for one frame:
//
//	nonce[0]    = direction
//	nonce[1..3] = 0
//	nonce[4..11] = seq (big-endian)
//
// The nonce is deterministic and never travels on the wire; the strict
// per-direction sequence guarantees it is unique per (session, direction),
// which AES-GCM requires.
func deriveNonce(direction uint8, seq uint64) []byte {
	nonce := make([]byte, 12)
	nonce[0] = direction
	// nonce[1..3] stay zero.
	nonce[4] = byte(seq >> 56)
	nonce[5] = byte(seq >> 48)
	nonce[6] = byte(seq >> 40)
	nonce[7] = byte(seq >> 32)
	nonce[8] = byte(seq >> 24)
	nonce[9] = byte(seq >> 16)
	nonce[10] = byte(seq >> 8)
	nonce[11] = byte(seq)
	return nonce
}

// aadBytes builds the AEAD associated data binding the session ID (4-byte
// big-endian length prefix + raw bytes) together with the exact 20-byte wire
// header:
//
//	len(sessionID)(4B BE) | sessionID | header(20B)
//
// Authenticating the entire header prevents tampering with version, frameType,
// flags, direction, streamID, seq or payloadLen without failing AES-GCM.
func aadBytes(sessionID string, header []byte) []byte {
	aad := make([]byte, 0, 4+len(sessionID)+len(header))
	aad = appendUint32(aad, uint32(len(sessionID)))
	aad = append(aad, sessionID...)
	aad = append(aad, header...)
	return aad
}

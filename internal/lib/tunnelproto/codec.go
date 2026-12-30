package tunnelproto

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"sync"
)

// Codec encodes and decodes tunnel frames in one of two modes:
//
//   - AEAD mode (NewCodec): payloads are sealed with AES-256-GCM under a
//     deterministic nonce derived from (direction, seq) and an AAD binding
//     sessionID, direction and seq. Wrong keys, wrong session IDs, tampered
//     ciphertexts and mismatched direction/seq fail with ErrAuthFailed.
//   - Plain mode (NewPlainCodec): payloads travel verbatim; use it only on
//     transports that already provide confidentiality (TLS/mTLS).
//
// Both modes share the same header and enforce strict per-direction
// sequence monotonicity: the first frame in a direction must carry seq 1,
// and every following frame must advance the sequence by exactly one.
//
// A Codec is safe for concurrent use by multiple goroutines.
type Codec struct {
	mu        sync.Mutex
	sessionID string
	aead      cipher.AEAD // nil in plain mode

	// sendSeq[dir] is the sequence number assigned to the next frame sent
	// in that direction; recvSeq[dir] is the sequence number expected for
	// the next frame received in that direction. Index 0 is unused.
	sendSeq [3]uint64
	recvSeq [3]uint64
}

// NewCodec returns an AEAD-mode codec sealing frames with AES-256-GCM under
// key. The key must be exactly KeySize bytes (see GenerateSessionKey). The
// sessionID must be non-empty; it is bound into the AEAD associated data so
// frames cannot be replayed across sessions.
func NewCodec(sessionID string, key []byte) (*Codec, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("tunnelproto: session id must not be empty")
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("tunnelproto: session key must be %d bytes, got %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("tunnelproto: create AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("tunnelproto: create AES-GCM: %w", err)
	}
	return newCodec(sessionID, aead), nil
}

// NewPlainCodec returns a plain-mode codec carrying payloads verbatim for
// transports that already provide TLS/mTLS. The sessionID must be
// non-empty; plain mode still enforces strict sequence monotonicity and
// length checks but cannot itself authenticate the session identity.
func NewPlainCodec(sessionID string) (*Codec, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("tunnelproto: session id must not be empty")
	}
	return newCodec(sessionID, nil), nil
}

// newCodec assembles a codec with per-direction sequences starting at 1.
func newCodec(sessionID string, aead cipher.AEAD) *Codec {
	return &Codec{
		sessionID: sessionID,
		aead:      aead,
		sendSeq:   [3]uint64{0, 1, 1},
		recvSeq:   [3]uint64{0, 1, 1},
	}
}

// SessionID returns the session ID bound into the codec.
func (c *Codec) SessionID() string {
	return c.sessionID
}

// Encrypted reports whether the codec seals payloads with AES-256-GCM.
func (c *Codec) Encrypted() bool {
	return c.aead != nil
}

// Encode fills frame's Version, Flags and Seq, then returns the full wire
// encoding (header + payload). frame.Direction selects which per-direction
// send sequence the frame consumes and must be DirectionClientToWorker or
// DirectionWorkerToClient. The payload must not exceed MaxPayloadBytes; in
// AEAD mode the wire payload additionally carries the 16-byte GCM tag.
//
// Encode mutates frame to record the assigned sequence.
func (c *Codec) Encode(frame *Frame) ([]byte, error) {
	if frame == nil {
		return nil, fmt.Errorf("%w: frame is nil", ErrInvalidFrame)
	}
	if !frame.Type.valid() {
		return nil, fmt.Errorf("%w: unknown frame type %d", ErrInvalidFrame, frame.Type)
	}
	if !ValidDirection(frame.Direction) {
		return nil, fmt.Errorf("%w: invalid direction %d", ErrInvalidFrame, frame.Direction)
	}
	if len(frame.Payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload of %d bytes exceeds MaxPayloadBytes (%d)", ErrInvalidFrame, len(frame.Payload), MaxPayloadBytes)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	dir := frame.Direction
	seq := c.sendSeq[dir]
	if seq == 0 {
		return nil, fmt.Errorf("%w: send sequence exhausted for direction %d", ErrInvalidFrame, dir)
	}
	c.sendSeq[dir] = seq + 1

	frame.Version = ProtocolVersion
	frame.Flags = 0
	frame.Seq = seq

	wirePayloadLen := len(frame.Payload)
	if c.aead != nil {
		wirePayloadLen += c.aead.Overhead()
	}

	header := make([]byte, 0, HeaderSize)
	header = appendHeader(header, frameHeader{
		version:    ProtocolVersion,
		frameType:  frame.Type,
		flags:      0,
		direction:  dir,
		streamID:   frame.StreamID,
		seq:        seq,
		payloadLen: uint32(wirePayloadLen),
	})

	wirePayload := frame.Payload
	if c.aead != nil {
		// The nonce is deterministic from (direction, seq) and never sent;
		// the AAD binds sessionID and the full 20-byte wire header.
		wirePayload = c.aead.Seal(nil, deriveNonce(dir, seq), frame.Payload, aadBytes(c.sessionID, header))
	}

	out := make([]byte, 0, HeaderSize+len(wirePayload))
	out = append(out, header...)
	out = append(out, wirePayload...)
	return out, nil
}

// Decode parses one wire frame. It validates the header structure, the
// strict per-direction sequence and — in AEAD mode — the AEAD tag before
// returning the decoded frame with Payload holding application bytes.
//
// Rejections:
//
//   - structural problems (short input, bad version, unknown frame type,
//     invalid direction, payload length over the limit, trailing or missing
//     payload bytes) return ErrInvalidFrame;
//   - sequence gaps, replays or reorders return ErrOutOfOrder;
//   - AEAD verification failures (wrong key, wrong session ID, tampered
//     ciphertext or tampered header fields) return ErrAuthFailed.
//
// The receive sequence for the direction is only advanced on a fully
// successful decode, so a tampered frame does not burn its sequence slot.
func (c *Codec) Decode(data []byte) (*Frame, error) {
	if len(data) < HeaderSize {
		return nil, fmt.Errorf("%w: frame of %d bytes is shorter than the %d-byte header", ErrInvalidFrame, len(data), HeaderSize)
	}
	h, err := parseHeader(data)
	if err != nil {
		return nil, err
	}

	maxWirePayload := uint32(MaxPayloadBytes)
	if c.aead != nil {
		maxWirePayload += uint32(c.aead.Overhead())
	}
	if h.payloadLen > maxWirePayload {
		return nil, fmt.Errorf("%w: payload length %d exceeds the %d-byte limit", ErrInvalidFrame, h.payloadLen, maxWirePayload)
	}
	if uint32(len(data)-HeaderSize) != h.payloadLen {
		return nil, fmt.Errorf("%w: header declares %d payload bytes, frame carries %d", ErrInvalidFrame, h.payloadLen, len(data)-HeaderSize)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	expected := c.recvSeq[h.direction]
	if h.seq != expected {
		return nil, fmt.Errorf("%w: direction %d expects seq %d, got %d", ErrOutOfOrder, h.direction, expected, h.seq)
	}

	wirePayload := data[HeaderSize:]
	payload := wirePayload
	if c.aead != nil {
		if uint32(len(wirePayload)) < uint32(c.aead.Overhead()) {
			return nil, fmt.Errorf("%w: ciphertext of %d bytes is shorter than the AEAD tag", ErrAuthFailed, len(wirePayload))
		}
		plain, openErr := c.aead.Open(nil, deriveNonce(h.direction, h.seq), wirePayload, aadBytes(c.sessionID, data[:HeaderSize]))
		if openErr != nil {
			return nil, fmt.Errorf("%w: AEAD verification failed for seq %d direction %d", ErrAuthFailed, h.seq, h.direction)
		}
		if len(plain) > MaxPayloadBytes {
			return nil, fmt.Errorf("%w: decrypted payload of %d bytes exceeds MaxPayloadBytes (%d)", ErrInvalidFrame, len(plain), MaxPayloadBytes)
		}
		payload = plain
	}

	c.recvSeq[h.direction] = expected + 1
	return &Frame{
		Version:   h.version,
		Type:      h.frameType,
		Flags:     h.flags,
		Direction: h.direction,
		StreamID:  h.streamID,
		Seq:       h.seq,
		Payload:   payload,
	}, nil
}

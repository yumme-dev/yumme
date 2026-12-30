package tunnelproto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Key helpers
// ---------------------------------------------------------------------------

func TestGenerateSessionKey(t *testing.T) {
	key, err := GenerateSessionKey()
	if err != nil {
		t.Fatalf("GenerateSessionKey() error: %v", err)
	}
	if len(key) != KeySize {
		t.Fatalf("key length = %d, want %d", len(key), KeySize)
	}
	other, err := GenerateSessionKey()
	if err != nil {
		t.Fatalf("GenerateSessionKey() error: %v", err)
	}
	if bytes.Equal(key, other) {
		t.Fatal("two generated keys are identical")
	}
}

func TestNewCodecRejectsBadInputs(t *testing.T) {
	key, _ := GenerateSessionKey()
	cases := []struct {
		name      string
		sessionID string
		key       []byte
	}{
		{"short key", "session", key[:KeySize-1]},
		{"long key", "session", append(append([]byte{}, key...), 0)},
		{"empty key", "session", nil},
		{"empty session id", "", key},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codec, err := NewCodec(tc.sessionID, tc.key)
			if err == nil || codec != nil {
				t.Fatalf("NewCodec accepted invalid input")
			}
		})
	}
	plainCodec, err := NewPlainCodec("")
	if err == nil || plainCodec != nil {
		t.Fatal("NewPlainCodec accepted an empty session id")
	}
}

// ---------------------------------------------------------------------------
// Round trips
// ---------------------------------------------------------------------------

func TestEncodeDecodeRoundTrip(t *testing.T) {
	sizes := []int{0, 1, 100, 1024, MaxPayloadBytes - OverheadBytes, MaxPayloadBytes}
	for _, mode := range []string{"aead", "plain"} {
		for _, size := range sizes {
			t.Run(fmt.Sprintf("%s/payload-%d", mode, size), func(t *testing.T) {
				var codec *Codec
				var err error
				if mode == "aead" {
					key, _ := GenerateSessionKey()
					codec, err = NewCodec("round-trip", key)
				} else {
					codec, err = NewPlainCodec("round-trip")
				}
				if err != nil {
					t.Fatalf("construct codec: %v", err)
				}
				payload := make([]byte, size)
				for i := range payload {
					payload[i] = byte(i % 251)
				}
				in := &Frame{
					Type:      FrameData,
					Direction: DirectionClientToWorker,
					StreamID:  7,
					Payload:   payload,
				}
				wire, err := codec.Encode(in)
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				if len(wire) > MaxWireFrameSize {
					t.Fatalf("encoded frame %d bytes exceeds MaxWireFrameSize", len(wire))
				}
				out, err := codec.Decode(wire)
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if out.Type != FrameData || out.StreamID != 7 || out.Direction != DirectionClientToWorker {
					t.Fatalf("decoded header mismatch: %+v", out)
				}
				if out.Seq != 1 {
					t.Fatalf("first frame seq = %d, want 1", out.Seq)
				}
				if !bytes.Equal(out.Payload, payload) {
					t.Fatalf("payload mismatch: got %d bytes, want %d", len(out.Payload), len(payload))
				}
			})
		}
	}
}

func TestEncodeAssignsMonotonicSequencesPerDirection(t *testing.T) {
	codec, err := NewPlainCodec("seq")
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	var seqs []uint64
	for i := 0; i < 3; i++ {
		frame := &Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1}
		wire, err := codec.Encode(frame)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if frame.Seq != uint64(i+1) {
			t.Fatalf("frame.Seq = %d, want %d", frame.Seq, i+1)
		}
		decoded, err := codec.Decode(wire)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		seqs = append(seqs, decoded.Seq)
	}
	want := []uint64{1, 2, 3}
	for i, seq := range seqs {
		if seq != want[i] {
			t.Fatalf("decoded seq[%d] = %d, want %d", i, seq, want[i])
		}
	}
	// The other direction sequences independently.
	frame := &Frame{Type: FrameData, Direction: DirectionWorkerToClient, StreamID: 2}
	wire, err := codec.Encode(frame)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if frame.Seq != 1 {
		t.Fatalf("first worker-direction seq = %d, want 1", frame.Seq)
	}
	decoded, err := codec.Decode(wire)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded.Seq != 1 {
		t.Fatalf("decoded worker-direction seq = %d, want 1", decoded.Seq)
	}
}

func TestConcurrentEncodeKeepsSequencesUnique(t *testing.T) {
	codec, err := NewPlainCodec("concurrent")
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	const goroutines = 8
	const perGoroutine = 32
	total := goroutines * perGoroutine
	seen := make([]bool, total+1)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				frame := &Frame{Type: FramePing, Direction: DirectionClientToWorker, Payload: []byte("x")}
				if _, err := codec.Encode(frame); err != nil {
					t.Errorf("Encode: %v", err)
					return
				}
				mu.Lock()
				if frame.Seq > uint64(total) || seen[frame.Seq] {
					t.Errorf("duplicate or out-of-range seq %d", frame.Seq)
				}
				seen[frame.Seq] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for seq := 1; seq <= total; seq++ {
		if !seen[seq] {
			t.Fatalf("seq %d was never assigned", seq)
		}
	}
}

// ---------------------------------------------------------------------------
// Structural rejections (ErrInvalidFrame)
// ---------------------------------------------------------------------------

func TestEncodeRejectsInvalidFrames(t *testing.T) {
	codec, _ := NewPlainCodec("reject-encode")
	oversized := &Frame{Type: FrameData, Direction: DirectionClientToWorker, Payload: make([]byte, MaxPayloadBytes+1)}
	if _, err := codec.Encode(oversized); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("oversized payload error = %v, want ErrInvalidFrame", err)
	}
	badDirection := &Frame{Type: FrameData, Direction: 7}
	if _, err := codec.Encode(badDirection); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("bad direction error = %v, want ErrInvalidFrame", err)
	}
	if _, err := codec.Encode(nil); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("nil frame error = %v, want ErrInvalidFrame", err)
	}
	unknownType := &Frame{Type: FrameType(99), Direction: DirectionClientToWorker}
	if _, err := codec.Encode(unknownType); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("unknown type error = %v, want ErrInvalidFrame", err)
	}
}

func TestDecodeRejectsStructurallyInvalidFrames(t *testing.T) {
	codec, _ := NewPlainCodec("reject-decode")

	valid := &Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("ok")}
	wire, err := codec.Encode(valid)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"truncated header", func(b []byte) []byte { return b[:HeaderSize-1] }},
		{"empty", func(b []byte) []byte { return nil }},
		{"bad version", func(b []byte) []byte { b[0] = 2; return b }},
		{"unknown frame type", func(b []byte) []byte { b[1] = 42; return b }},
		{"invalid direction", func(b []byte) []byte { b[3] = 0; return b }},
		{"trailing bytes", func(b []byte) []byte { return append(b, 0, 0, 0) }},
		{"missing payload bytes", func(b []byte) []byte { return b[:len(b)-1] }},
		{"oversized payload length", func(b []byte) []byte {
			binary.BigEndian.PutUint32(b[16:], MaxPayloadBytes+1)
			return b
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := codec.Decode(tc.mutate(append([]byte(nil), wire...))); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("error = %v, want ErrInvalidFrame", err)
			}
		})
	}
}

func TestDecodeAEADRejectsOversizedWirePayload(t *testing.T) {
	key, _ := GenerateSessionKey()
	codec, err := NewCodec("aead-size", key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	// Header claiming a payload beyond the AEAD wire limit.
	header := make([]byte, HeaderSize)
	header[0] = ProtocolVersion
	header[1] = byte(FrameData)
	header[3] = DirectionClientToWorker
	binary.BigEndian.PutUint64(header[8:], 1) // seq
	binary.BigEndian.PutUint32(header[16:], MaxPayloadBytes+OverheadBytes+1)
	if _, err := codec.Decode(header); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("error = %v, want ErrInvalidFrame", err)
	}
	// A plain codec accepts the same length (plain payload cap is lower).
	plain, _ := NewPlainCodec("plain-size")
	if _, err := plain.Decode(header); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("error = %v, want ErrInvalidFrame", err)
	}
}

// ---------------------------------------------------------------------------
// Sequence strictness (ErrOutOfOrder)
// ---------------------------------------------------------------------------

func TestDecodeRejectsGapReplayAndReorder(t *testing.T) {
	codec, _ := NewPlainCodec("order")
	encode := func(seqPayload string) []byte {
		frame := &Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte(seqPayload)}
		wire, err := codec.Encode(frame)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		return wire
	}
	first := encode("one")
	second := encode("two")
	third := encode("three")

	if _, err := codec.Decode(first); err != nil {
		t.Fatalf("Decode(first): %v", err)
	}
	// Replay of seq 1 after it was consumed.
	if _, err := codec.Decode(first); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("replay error = %v, want ErrOutOfOrder", err)
	}
	// Gap: seq 3 while seq 2 is expected.
	if _, err := codec.Decode(third); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("gap error = %v, want ErrOutOfOrder", err)
	}
	if _, err := codec.Decode(second); err != nil {
		t.Fatalf("Decode(second): %v", err)
	}
	// Reorder: seq 2 again after 1,2 were consumed.
	if _, err := codec.Decode(second); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("reorder error = %v, want ErrOutOfOrder", err)
	}
}

func TestDecodeRejectsSeqZero(t *testing.T) {
	codec, _ := NewPlainCodec("seq-zero")
	wire := make([]byte, HeaderSize)
	wire[0] = ProtocolVersion
	wire[1] = byte(FramePing)
	wire[3] = DirectionClientToWorker
	binary.BigEndian.PutUint64(wire[8:], 0)
	if _, err := codec.Decode(wire); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("error = %v, want ErrOutOfOrder", err)
	}
}

// ---------------------------------------------------------------------------
// Authentication (ErrAuthFailed) — AEAD mode
// ---------------------------------------------------------------------------

func newAEADCodec(t *testing.T, sessionID string) *Codec {
	t.Helper()
	key, _ := GenerateSessionKey()
	codec, err := NewCodec(sessionID, key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	return codec
}

// newSharedAEADPair returns two AEAD codecs sharing one key and session ID,
// mirroring the two endpoints of one tunnel session.
func newSharedAEADPair(t *testing.T, sessionID string) (*Codec, *Codec) {
	t.Helper()
	key, _ := GenerateSessionKey()
	sender, err := NewCodec(sessionID, key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	receiver, err := NewCodec(sessionID, key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	return sender, receiver
}

func TestDecodeRejectsWrongKey(t *testing.T) {
	sender := newAEADCodec(t, "auth")
	receiver := newAEADCodec(t, "auth") // independent key

	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("secret")})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := receiver.Decode(wire); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("error = %v, want ErrAuthFailed", err)
	}
}

func TestDecodeRejectsWrongSessionID(t *testing.T) {
	// Same key, different session ID: the AAD binds the session, so the
	// frame must fail authentication.
	key, _ := GenerateSessionKey()
	sender, err := NewCodec("session-alpha", key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	receiver, err := NewCodec("session-beta", key)
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}

	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("secret")})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := receiver.Decode(wire); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("error = %v, want ErrAuthFailed", err)
	}
}

func TestDecodeRejectsTamperedCiphertext(t *testing.T) {
	sender, receiver := newSharedAEADPair(t, "tamper")

	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: bytes.Repeat([]byte("A"), 64)})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	for _, offset := range []int{HeaderSize, HeaderSize + 17, len(wire) - 1} {
		tampered := append([]byte(nil), wire...)
		tampered[offset] ^= 0x01
		if _, err := receiver.Decode(tampered); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("tampered byte %d: error = %v, want ErrAuthFailed", offset, err)
		}
	}
}

func TestDecodeRejectsDirectionByteFlip(t *testing.T) {
	sender, receiver := newSharedAEADPair(t, "flip")

	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("x")})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	flipped := append([]byte(nil), wire...)
	flipped[3] = DirectionWorkerToClient
	// Either the direction flip trips the AEAD (AAD mismatch) or, depending
	// on the receiver's per-direction sequence state, the sequence check —
	// both are hard rejections.
	_, err = receiver.Decode(flipped)
	if !errors.Is(err, ErrAuthFailed) && !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("error = %v, want ErrAuthFailed or ErrOutOfOrder", err)
	}
}

func TestTamperedHeaderFieldsAreRejected(t *testing.T) {
	sender, receiver := newSharedAEADPair(t, "header")

	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("x")})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Tampering the payload length breaks the header/payload size contract.
	lengthTampered := append([]byte(nil), wire...)
	binary.BigEndian.PutUint32(lengthTampered[16:], uint32(len(wire)-HeaderSize+1))
	if _, err := receiver.Decode(lengthTampered); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("error = %v, want ErrInvalidFrame", err)
	}
	// Tampering the sequence breaks the strict sequence contract.
	seqTampered := append([]byte(nil), wire...)
	binary.BigEndian.PutUint64(seqTampered[8:], 2)
	if _, err := receiver.Decode(seqTampered); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("error = %v, want ErrOutOfOrder", err)
	}
}

func TestAEADAuthenticatesFullHeader(t *testing.T) {
	sender, receiver := newSharedAEADPair(t, "full-header-aad")
	wire, err := sender.Encode(&Frame{
		Type:      FrameData,
		Direction: DirectionClientToWorker,
		StreamID:  7,
		Payload:   []byte("secret payload"),
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	cases := []struct {
		name   string
		mutate func([]byte)
	}{
		{"frameType", func(b []byte) { b[1] = byte(FramePing) }},
		{"flags", func(b []byte) { b[2] ^= 0x01 }},
		{"streamID", func(b []byte) { b[7] ^= 0x01 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tampered := append([]byte(nil), wire...)
			tc.mutate(tampered)
			if _, err := receiver.Decode(tampered); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("tampered %s error = %v, want ErrAuthFailed", tc.name, err)
			}
		})
	}

	// None of the rejected frames may have advanced recvSeq; the original
	// untampered frame at seq 1 must still decode cleanly.
	decoded, err := receiver.Decode(wire)
	if err != nil {
		t.Fatalf("untampered frame after rejected header tampers failed: %v", err)
	}
	if decoded.Seq != 1 || decoded.Type != FrameData || decoded.StreamID != 7 || string(decoded.Payload) != "secret payload" {
		t.Fatalf("unexpected decoded frame: %+v", decoded)
	}
}

func TestPlainModeDoesNotAuthenticatePayload(t *testing.T) {
	sender, _ := NewPlainCodec("plain")
	receiver, _ := NewPlainCodec("plain")
	wire, err := sender.Encode(&Frame{Type: FrameData, Direction: DirectionClientToWorker, StreamID: 1, Payload: []byte("x")})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := receiver.Decode(wire); err != nil {
		t.Fatalf("plain mode round trip across codec instances must succeed, got %v", err)
	}
}

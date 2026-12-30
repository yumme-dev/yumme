package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Chunked streaming AES-256-GCM for backup archives. A stream is a 33-byte
// header (magic "YMBK\x01", 16-byte random HKDF salt, 12-byte random base
// nonce) followed by length-prefixed authenticated chunks. The per-stream
// key is derived from the instance master key, so the master key itself is
// never written to a backup stream and streams stay decryptable across
// restarts as long as the master key is unchanged.
//
// Wire format (v1):
//
//	header   = "YMBK\x01" || salt[16] || baseNonce[12]                 (33 bytes)
//	chunk    = uint32BigEndian(len(ciphertext)) || finalFlag[1] || ciphertext
//	nonce(i) = baseNonce with uint64BigEndian(i) XORed into its last 8 bytes
//	aad(i)   = uint32BigEndian(len(aad)) || aad || uint64BigEndian(i) || finalFlag
//
// The encryptor uses one-chunk look-ahead framing: the final flag of a chunk
// is only known after the next chunk has been read, so exactly the last chunk
// carries finalFlag=1 and a 0-byte plaintext still emits one authenticated
// empty final chunk. The decryptor fails closed on truncation before the
// header or before the final chunk, on trailing bytes after the final chunk,
// on any chunk index regression and on any authentication failure (wrong
// key, wrong AAD or a flipped bit anywhere in the header, flags, lengths or
// ciphertext).
const (
	// StreamAEADVersionV1 is the format version baked into the HKDF info
	// string; a future format change must introduce a new version label.
	StreamAEADVersionV1 = "v1"
	// StreamChunkSize is the plaintext size of every non-final chunk.
	StreamChunkSize = 64 << 10
)

// streamMagic identifies the v1 stream format ("YMBK" + format byte 0x01).
// The fixed-size array keeps len(streamMagic) a constant expression.
var streamMagic = [5]byte{'Y', 'M', 'B', 'K', 0x01}

const (
	streamHeaderSize  = len(streamMagic) + 16 + 12
	streamFramePrefix = 4 + 1 // uint32 ciphertext length + final flag
)

// ErrStreamCorrupt reports a stream that failed validation: truncated,
// tampered, trailing garbage, or encrypted with a different key or AAD.
// Callers should map it to a user-facing "archive is unreadable" message and
// must never treat it as a retryable transport error.
var ErrStreamCorrupt = errors.New("加密流已损坏、被截断或密钥不匹配")

// streamKeyLabel is the HKDF info prefix; the caller-bound AAD completes it.
const streamKeyLabel = "yumme/backup-stream/" + StreamAEADVersionV1 + "/"

// StreamOverhead reports the total wire overhead of a stream whose plaintext
// fits a single chunk: the 33-byte header plus the frame prefix and the AEAD
// tag. Multi-chunk streams add the frame prefix and tag once per additional
// chunk.
func StreamOverhead() int {
	return streamHeaderSize + streamFramePrefix + 16
}

// streamAEAD derives the per-stream AES-256-GCM from the master key with the
// caller-bound salt and info label. The master key never leaves the package.
func streamAEAD(box *SecretBox, aad string, salt []byte) (cipher.AEAD, error) {
	if box == nil || len(box.masterKey) != secretKeySize {
		return nil, errors.New("流加密需要有效的实例主密钥")
	}
	key, err := hkdf.Key(sha256.New, box.masterKey, salt, streamKeyLabel+aad, secretKeySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// chunkNonce XORs the big-endian chunk index into the last 8 bytes of the
// base nonce, so every chunk uses a unique 96-bit nonce under one key.
func chunkNonce(base []byte, index uint64) []byte {
	nonce := slices.Clone(base)
	var suffix [8]byte
	binary.BigEndian.PutUint64(suffix[:], index)
	for i := range suffix {
		nonce[4+i] ^= suffix[i]
	}
	return nonce
}

// chunkAAD builds the per-chunk associated data: the length-prefixed stream
// AAD followed by the chunk index and final flag. Every chunk authenticates
// its position and role, so reordering, duplication and flag flips fail
// authentication instead of yielding plaintext.
func chunkAAD(aad []byte, index uint64, final byte) []byte {
	out := make([]byte, 0, 4+len(aad)+9)
	var prefix, suffix [8]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(aad)))
	out = append(out, prefix[:4]...)
	out = append(out, aad...)
	binary.BigEndian.PutUint64(suffix[:], index)
	out = append(out, suffix[:]...)
	return append(out, final)
}

// NewStreamEncryptReader returns a reader that emits the authenticated stream
// format of plain. box, aad and plain must be non-empty/non-nil; aad binds
// the stream to its purpose (backup ID), so a stream cannot be decrypted
// under a different identity even with the right key.
func NewStreamEncryptReader(box *SecretBox, aad string, plain io.Reader) (io.Reader, error) {
	if box == nil || aad == "" || plain == nil {
		return nil, errors.New("流加密需要主密钥、附加认证数据和明文输入")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	baseNonce := make([]byte, 12)
	if _, err := rand.Read(baseNonce); err != nil {
		return nil, err
	}
	aead, err := streamAEAD(box, aad, salt)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 0, streamHeaderSize)
	header = append(header, streamMagic[:]...)
	header = append(header, salt...)
	header = append(header, baseNonce...)
	return &streamEncryptReader{
		aead:      aead,
		baseNonce: baseNonce,
		aad:       []byte(aad),
		header:    header,
		out:       header, // the header is the first bytes emitted
		src:       plain,
		pending:   -1, // no look-ahead chunk buffered yet
	}, nil
}

// streamEncryptReader serializes plain into chunk frames with one-chunk
// look-ahead so the final chunk can carry finalFlag=1. Read is not safe for
// concurrent use, matching the io.Reader contract.
type streamEncryptReader struct {
	aead      cipher.AEAD
	baseNonce []byte
	aad       []byte
	header    []byte
	src       io.Reader
	out       []byte // encoded bytes not yet copied to the caller
	chunk     []byte // look-ahead plaintext of the next chunk
	pending   int    // len(chunk) once buffered; -1 before the first fill
	eof       bool   // src drained: the buffered chunk is the last one
	index     uint64 // index of the next chunk to emit
	done      bool   // final chunk emitted
	err       error
}

// fill reads the next plaintext chunk. Only io.EOF terminates the stream;
// short or failed reads surface as errors so a broken source never produces
// a silently truncated (and therefore unreadable) archive.
func (r *streamEncryptReader) fill() {
	if r.pending >= 0 {
		return
	}
	chunk := make([]byte, StreamChunkSize)
	n, err := readChunk(r.src, chunk)
	if err != nil {
		r.err = err
		return
	}
	r.chunk, r.pending = chunk[:n], n
	if n < StreamChunkSize {
		r.eof = true
	}
}

// emit encodes the next chunk frame into r.out. One-chunk look-ahead decides
// the final flag: a chunk is sealed as final only after the source is proven
// to end there, so the last chunk always carries final=1 and an empty input
// produces exactly one authenticated empty final chunk.
func (r *streamEncryptReader) emit() {
	if r.pending < 0 {
		r.fill()
		if r.err != nil {
			return
		}
	}
	if r.eof {
		r.seal(r.chunk, 1)
		r.done = true
		return
	}
	// The buffered chunk is full: read one chunk ahead to learn whether the
	// stream ends exactly here. readChunk only returns 0 bytes on a clean EOF,
	// so n == 0 proves the buffered chunk is the last one.
	next := make([]byte, StreamChunkSize)
	n, err := readChunk(r.src, next)
	if err != nil {
		r.err = err
		return
	}
	if n == 0 {
		r.eof = true
		r.seal(r.chunk, 1)
		r.done = true
		return
	}
	r.seal(r.chunk, 0)
	r.chunk, r.pending = next[:n], n
	if n < StreamChunkSize {
		r.eof = true
	}
}

// seal appends one authenticated frame: uint32 big-endian ciphertext length,
// the final flag, then the AES-256-GCM ciphertext under the chunk nonce and
// per-chunk AAD.
func (r *streamEncryptReader) seal(plaintext []byte, final byte) {
	ciphertext := r.aead.Seal(nil, chunkNonce(r.baseNonce, r.index), plaintext, chunkAAD(r.aad, r.index, final))
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(ciphertext)))
	r.out = append(r.out, prefix[:]...)
	r.out = append(r.out, final)
	r.out = append(r.out, ciphertext...)
	r.index++
}

func (r *streamEncryptReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	for len(r.out) == 0 && !r.done {
		r.emit()
		if r.err != nil {
			return 0, r.err
		}
	}
	if len(r.out) == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// readChunk fills buffer completely or until EOF. Like objectstore's
// readFull, only io.EOF ends the stream: io.ErrUnexpectedEOF and other read
// errors are failures, and a source that keeps returning (0, nil) is
// terminated with io.ErrNoProgress instead of spinning forever.
func readChunk(src io.Reader, buffer []byte) (int, error) {
	total := 0
	emptyReads := 0
	for total < len(buffer) {
		n, err := src.Read(buffer[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			if emptyReads++; emptyReads >= 100 {
				return total, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return total, nil
}

// NewStreamDecryptReader returns a reader that authenticates and decrypts a
// stream produced by NewStreamEncryptReader under the same box and aad.
// Every structural or authentication failure returns ErrStreamCorrupt
// (wrapping the cause where safe), never partially decrypted plaintext.
func NewStreamDecryptReader(box *SecretBox, aad string, cipherText io.Reader) (io.Reader, error) {
	if box == nil || aad == "" || cipherText == nil {
		return nil, errors.New("流解密需要主密钥、附加认证数据和密文输入")
	}
	return &streamDecryptReader{
		aad:   []byte(aad),
		src:   cipherText,
		box:   box,
		limit: StreamChunkSize + 16, // AEAD tag bound; refined after the header
	}, nil
}

// streamDecryptReader validates the header, then authenticates chunk frames
// in order. After the final chunk's plaintext has been delivered it probes
// the source once for trailing bytes and fails closed if any exist, so a
// caller that reads to io.EOF has consumed exactly the authenticated stream.
type streamDecryptReader struct {
	box       *SecretBox
	aad       []byte
	src       io.Reader
	limit     int // maximum accepted ciphertext length per frame
	aead      cipher.AEAD
	baseNonce []byte
	plain     []byte // decrypted plaintext not yet delivered
	index     uint64 // expected index of the next frame
	sawFinal  bool
	probed    bool
	done      bool
	err       error
}

// readFrame parses and authenticates the next chunk frame, storing its
// plaintext in r.plain. Any deviation from the v1 format is ErrStreamCorrupt.
func (r *streamDecryptReader) readFrame() {
	var prefix [streamFramePrefix]byte
	if _, err := io.ReadFull(r.src, prefix[:]); err != nil {
		if r.index == 0 {
			r.err = fmt.Errorf("%w: 流在首块之前被截断", ErrStreamCorrupt)
		} else if !r.sawFinal {
			r.err = fmt.Errorf("%w: 流在结束块之前被截断", ErrStreamCorrupt)
		} else {
			r.err = fmt.Errorf("%w: 流被截断", ErrStreamCorrupt)
		}
		return
	}
	length := binary.BigEndian.Uint32(prefix[:4])
	flag := prefix[4]
	if flag > 1 {
		r.err = fmt.Errorf("%w: 块标志必须是 0 或 1", ErrStreamCorrupt)
		return
	}
	if length > uint32(r.limit) {
		r.err = fmt.Errorf("%w: 块长度超出上限", ErrStreamCorrupt)
		return
	}
	// Non-final chunks are always exactly one full plaintext chunk: a shorter
	// non-final frame means chunks were dropped, duplicated or reordered.
	if flag == 0 && int(length) != r.limit {
		r.err = fmt.Errorf("%w: 非结束块的长度必须是整块", ErrStreamCorrupt)
		return
	}
	ciphertext := make([]byte, length)
	if _, err := io.ReadFull(r.src, ciphertext); err != nil {
		r.err = fmt.Errorf("%w: 块密文被截断", ErrStreamCorrupt)
		return
	}
	plaintext, err := r.aead.Open(nil, chunkNonce(r.baseNonce, r.index), ciphertext, chunkAAD(r.aad, r.index, flag))
	if err != nil {
		r.err = fmt.Errorf("%w: 块认证失败（密钥、附加数据或内容不匹配）: %v", ErrStreamCorrupt, err)
		return
	}
	r.plain = plaintext
	r.index++
	if flag == 1 {
		r.sawFinal = true
	}
}

// probe verifies the stream ends exactly at the final chunk by requiring EOF
// on a one-byte read; anything else is trailing garbage or a source error.
func (r *streamDecryptReader) probe() {
	r.probed = true
	var tail [1]byte
	n, err := r.src.Read(tail[:])
	if n > 0 {
		r.err = fmt.Errorf("%w: 结束块之后存在多余数据", ErrStreamCorrupt)
		return
	}
	if errors.Is(err, io.EOF) {
		r.done = true
		return
	}
	if err == nil {
		// Read contract violation; treat it as a failed probe, not EOF.
		r.err = fmt.Errorf("%w: 结束块之后存在多余数据", ErrStreamCorrupt)
		return
	}
	r.err = err
}

func (r *streamDecryptReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.aead == nil {
		// Header validation is deferred to the first Read so construction
		// stays cheap; a short or missing header fails closed here.
		var header [streamHeaderSize]byte
		if _, err := io.ReadFull(r.src, header[:]); err != nil {
			r.err = fmt.Errorf("%w: 流头缺失或被截断", ErrStreamCorrupt)
			return 0, r.err
		}
		if !slices.Equal(header[:len(streamMagic)], streamMagic[:]) {
			r.err = fmt.Errorf("%w: 流头不是 YMBK v1 格式", ErrStreamCorrupt)
			return 0, r.err
		}
		salt := header[len(streamMagic) : len(streamMagic)+16]
		r.baseNonce = slices.Clone(header[len(streamMagic)+16:])
		aead, err := streamAEAD(r.box, string(r.aad), salt)
		if err != nil {
			r.err = err
			return 0, err
		}
		r.aead = aead
		r.limit = StreamChunkSize + aead.Overhead()
	}
	for len(r.plain) == 0 {
		if r.sawFinal {
			if !r.probed {
				r.probe()
				if r.err != nil {
					return 0, r.err
				}
			}
			return 0, io.EOF
		}
		r.readFrame()
		if r.err != nil {
			return 0, r.err
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

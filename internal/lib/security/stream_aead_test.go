package security

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func testBox(t *testing.T) *SecretBox {
	t.Helper()
	encoded, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	box, err := NewSecretBox(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func roundTrip(t *testing.T, box *SecretBox, aad string, plain []byte) ([]byte, error) {
	t.Helper()
	encryptor, err := NewStreamEncryptReader(box, aad, bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("NewStreamEncryptReader: %v", err)
	}
	stream, err := io.ReadAll(encryptor)
	if err != nil {
		t.Fatalf("加密读取失败: %v", err)
	}
	decryptor, err := NewStreamDecryptReader(box, aad, bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewStreamDecryptReader: %v", err)
	}
	got, err := io.ReadAll(decryptor)
	return got, err
}

// 小流（0B/1B/整块边界）必须逐字节还原，且密文长度等于明文加上帧开销。
func TestStreamRoundTripSizes(t *testing.T) {
	box := testBox(t)
	for _, size := range []int{0, 1, 63, 64 << 10, 64<<10 + 1, 3*64<<10 + 7} {
		plain := make([]byte, size)
		if _, err := rand.Read(plain); err != nil {
			t.Fatal(err)
		}
		got, err := roundTrip(t, box, "backup/42", plain)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size=%d 往返不一致: %d 字节, err=%v", size, len(got), err)
		}
	}
}

// 密文帧结构：头 33 字节、末块 final=1、0 字节明文恰好一个空的已认证结束块。
func TestStreamFramingLayout(t *testing.T) {
	box := testBox(t)
	stream, err := io.ReadAll(mustEncryptReader(t, box, "aad", bytes.NewReader(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if len(stream) != StreamOverhead() {
		t.Fatalf("0 字节流长度=%d, want %d", len(stream), StreamOverhead())
	}
	if string(stream[:5]) != "YMBK\x01" {
		t.Fatalf("流头魔数不正确: %q", stream[:5])
	}
	if stream[streamHeaderSize+4] != 1 {
		t.Fatalf("末块 final 标志必须为 1")
	}

	plain := make([]byte, StreamChunkSize+1)
	stream, err = io.ReadAll(mustEncryptReader(t, box, "aad", bytes.NewReader(plain)))
	if err != nil {
		t.Fatal(err)
	}
	// 头 + 首块(整块, final=0) + 末块(1B, final=1)。
	want := streamHeaderSize + 2*(streamFramePrefix+16) + StreamChunkSize + 1
	if len(stream) != want {
		t.Fatalf("64KiB+1 流长度=%d, want %d", len(stream), want)
	}
	// 恰好一整块的输入：唯一的整块必须是结束块（final=1），不再追加空块。
	exact := make([]byte, StreamChunkSize)
	stream, err = io.ReadAll(mustEncryptReader(t, box, "aad", bytes.NewReader(exact)))
	if err != nil {
		t.Fatal(err)
	}
	want = streamHeaderSize + streamFramePrefix + 16 + StreamChunkSize
	if len(stream) != want {
		t.Fatalf("64KiB 流长度=%d, want %d", len(stream), want)
	}
	if stream[streamHeaderSize+4] != 1 {
		t.Fatalf("整块输入的末块 final 标志必须为 1")
	}
	if got, err := roundTrip(t, box, "aad", exact); err != nil || !bytes.Equal(got, exact) {
		t.Fatalf("整块输入往返失败: %v", err)
	}
}

// 各种篡改必须失败关闭：截断、结尾多余字节、块交换/重复、位翻转、错误 AAD、错误密钥。
func TestStreamRejectsTampering(t *testing.T) {
	box := testBox(t)
	aad := "backup/42"
	plain := make([]byte, 2*StreamChunkSize+123)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	stream, err := io.ReadAll(mustEncryptReader(t, box, aad, bytes.NewReader(plain)))
	if err != nil {
		t.Fatal(err)
	}

	decrypt := func(t *testing.T, data []byte, box *SecretBox, aad string) error {
		t.Helper()
		reader, err := NewStreamDecryptReader(box, aad, bytes.NewReader(data))
		if err != nil {
			return err
		}
		_, err = io.ReadAll(reader)
		return err
	}

	t.Run("头被截断", func(t *testing.T) {
		for _, cut := range []int{0, 1, 32} {
			if err := decrypt(t, stream[:cut], box, aad); !errors.Is(err, ErrStreamCorrupt) {
				t.Fatalf("截断到 %d 字节应返回 ErrStreamCorrupt: %v", cut, err)
			}
		}
	})
	t.Run("结束块前截断", func(t *testing.T) {
		for _, cut := range []int{33, 34, len(stream) - 1, len(stream) - 20} {
			if err := decrypt(t, stream[:cut], box, aad); !errors.Is(err, ErrStreamCorrupt) {
				t.Fatalf("截断到 %d 字节应返回 ErrStreamCorrupt: %v", cut, err)
			}
		}
	})
	t.Run("结束块后多余字节", func(t *testing.T) {
		for _, extra := range []int{1, 2, 64} {
			tampered := append(append([]byte{}, stream...), make([]byte, extra)...)
			if err := decrypt(t, tampered, box, aad); !errors.Is(err, ErrStreamCorrupt) {
				t.Fatalf("尾部多 %d 字节应返回 ErrStreamCorrupt: %v", extra, err)
			}
		}
	})
	t.Run("位翻转", func(t *testing.T) {
		positions := []int{0, 4, 20, 33, 37, 40, len(stream) / 2, len(stream) - 1}
		for _, pos := range positions {
			tampered := append([]byte{}, stream...)
			tampered[pos] ^= 0x01
			if err := decrypt(t, tampered, box, aad); !errors.Is(err, ErrStreamCorrupt) {
				t.Fatalf("翻转位置 %d 应返回 ErrStreamCorrupt: %v", pos, err)
			}
		}
	})
	t.Run("块交换与重复", func(t *testing.T) {
		swapped := append([]byte{}, stream...)
		firstChunk := 33 + streamFramePrefix + 16 + StreamChunkSize
		secondChunkEnd := firstChunk + streamFramePrefix + 16 + StreamChunkSize
		copy(swapped[33:firstChunk], stream[firstChunk:secondChunkEnd])
		copy(swapped[firstChunk:secondChunkEnd], stream[33:firstChunk])
		if err := decrypt(t, swapped, box, aad); !errors.Is(err, ErrStreamCorrupt) {
			t.Fatalf("块交换应返回 ErrStreamCorrupt: %v", err)
		}
		duplicated := append(append([]byte{}, stream[:firstChunk]...), stream[33:firstChunk]...)
		duplicated = append(duplicated, stream[firstChunk:]...)
		if err := decrypt(t, duplicated, box, aad); !errors.Is(err, ErrStreamCorrupt) {
			t.Fatalf("块重复应返回 ErrStreamCorrupt: %v", err)
		}
	})
	t.Run("错误的附加认证数据", func(t *testing.T) {
		if err := decrypt(t, stream, box, "backup/43"); !errors.Is(err, ErrStreamCorrupt) {
			t.Fatalf("错误 AAD 应返回 ErrStreamCorrupt: %v", err)
		}
	})
	t.Run("错误的密钥", func(t *testing.T) {
		if err := decrypt(t, stream, testBox(t), aad); !errors.Is(err, ErrStreamCorrupt) {
			t.Fatalf("错误密钥应返回 ErrStreamCorrupt: %v", err)
		}
	})
	t.Run("空流与非整块结束块", func(t *testing.T) {
		// 只有头、没有任何块：结束块之前被截断。
		if err := decrypt(t, stream[:33], box, aad); !errors.Is(err, ErrStreamCorrupt) {
			t.Fatalf("只有头的流应返回 ErrStreamCorrupt: %v", err)
		}
	})
}

// 分块读取（1 字节步长）与一次性读取结果一致，验证边界拷贝逻辑。
func TestStreamByteAtATimeRead(t *testing.T) {
	box := testBox(t)
	aad := "backup/7"
	plain := make([]byte, StreamChunkSize+17)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	encryptor := mustEncryptReader(t, box, aad, bytes.NewReader(plain))
	stream := make([]byte, 0, StreamOverhead()+len(plain))
	buffer := make([]byte, 1)
	for {
		n, err := encryptor.Read(buffer)
		stream = append(stream, buffer[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("加密读取: %v", err)
		}
	}
	decryptor, err := NewStreamDecryptReader(box, aad, bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 0, len(plain))
	for {
		n, err := decryptor.Read(buffer)
		got = append(got, buffer[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("解密读取: %v", err)
		}
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("逐字节读取往返不一致: %d vs %d 字节", len(got), len(plain))
	}
}

// 源读取中途失败不能产出可解密的流：加密端必须向上传递错误而不是当作结尾。
func TestStreamEncryptSourceError(t *testing.T) {
	box := testBox(t)
	encryptor, err := NewStreamEncryptReader(box, "aad", failingReader{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(encryptor); err == nil {
		t.Fatal("源读取失败必须向上传递错误")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("磁盘读取失败") }

// 同一明文两次加密产生不同的盐和基础 nonce，密文不同但都可解密。
func TestStreamUniqueCiphertexts(t *testing.T) {
	box := testBox(t)
	plain := []byte("same plaintext")
	first := mustStream(t, box, "aad", plain)
	second := mustStream(t, box, "aad", plain)
	if bytes.Equal(first, second) {
		t.Fatal("两次加密的密文不应相同（盐/nonce 必须随机）")
	}
	for i, stream := range [][]byte{first, second} {
		reader, err := NewStreamDecryptReader(box, "aad", bytes.NewReader(stream))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("第 %d 条流解密失败: %v", i+1, err)
		}
	}
}

// 参数校验：box/aad/plain 任一缺失必须立即失败。
func TestStreamArgumentValidation(t *testing.T) {
	box := testBox(t)
	if _, err := NewStreamEncryptReader(nil, "aad", bytes.NewReader(nil)); err == nil {
		t.Fatal("box 为空必须失败")
	}
	if _, err := NewStreamEncryptReader(box, "", bytes.NewReader(nil)); err == nil {
		t.Fatal("aad 为空必须失败")
	}
	if _, err := NewStreamEncryptReader(box, "aad", nil); err == nil {
		t.Fatal("plain 为空必须失败")
	}
	if _, err := NewStreamDecryptReader(nil, "aad", bytes.NewReader(nil)); err == nil {
		t.Fatal("box 为空必须失败")
	}
	if _, err := NewStreamDecryptReader(box, "", bytes.NewReader(nil)); err == nil {
		t.Fatal("aad 为空必须失败")
	}
	if _, err := NewStreamDecryptReader(box, "aad", nil); err == nil {
		t.Fatal("cipher 为空必须失败")
	}
}

// 大流（多块）通过 io.Copy 风格的非对齐读取往返。
func TestStreamLargeMultiChunkCopy(t *testing.T) {
	box := testBox(t)
	aad := "backup/big"
	plain := make([]byte, 5*StreamChunkSize)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	encryptor := mustEncryptReader(t, box, aad, bytes.NewReader(plain))
	var stream bytes.Buffer
	small := make([]byte, 1000)
	for {
		n, err := encryptor.Read(small)
		stream.Write(small[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("加密读取: %v", err)
		}
	}
	decryptor, err := NewStreamDecryptReader(box, aad, bytes.NewReader(stream.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(decryptor)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("大流往返不一致: %d 字节, err=%v", len(got), err)
	}
}

func mustEncryptReader(t *testing.T, box *SecretBox, aad string, plain io.Reader) io.Reader {
	t.Helper()
	reader, err := NewStreamEncryptReader(box, aad, plain)
	if err != nil {
		t.Fatalf("NewStreamEncryptReader: %v", err)
	}
	return reader
}

func mustStream(t *testing.T, box *SecretBox, aad string, plain []byte) []byte {
	t.Helper()
	stream, err := io.ReadAll(mustEncryptReader(t, box, aad, bytes.NewReader(plain)))
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	return stream
}

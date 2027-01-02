package security

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestEncryptedFieldEnvelope(t *testing.T) {
	box, err := NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "ENC(v1."
	value, err := box.EncryptField([]byte("敏感字段"), "record/a")
	if err != nil || !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, ")") || strings.Contains(value[len(prefix):], ".") {
		t.Fatalf("密文格式错误: %v", err)
	}
	other, err := box.EncryptField([]byte("敏感字段"), "record/a")
	if err != nil || other == value {
		t.Fatalf("每次写入必须随机加密: %v", err)
	}
	plain, err := box.DecryptField(value, "record/a")
	if err != nil || string(plain) != "敏感字段" {
		t.Fatalf("密文不能往返: %v", err)
	}
	if _, err := box.DecryptField(value, "record/b"); err == nil {
		t.Fatal("可以跨记录解密")
	}
	for _, bad := range []string{"明文", "ENC(v1.*)", "ENC(v1.master." + value[len(prefix):], "ENC(v1.other." + value[len(prefix):], strings.Replace(value, "v1.", "v2.", 1)} {
		if _, err := box.DecryptField(bad, "record/a"); err == nil {
			t.Fatal("接受了无效密文格式")
		}
	}
}

func newTestFieldCipher(t *testing.T, seed byte) (*FieldCipher, *SecretBox) {
	t.Helper()
	box, err := NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	dataKey, err := GenerateInstanceDataKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := NewFieldCipher(dataKey)
	if err != nil {
		t.Fatal(err)
	}
	return cipher, box
}

func TestFieldCipherFieldIsDeterministicPerColumn(t *testing.T) {
	cipher, _ := newTestFieldCipher(t, 9)
	plain := []byte("person@example.invalid")
	const prefix = "ENC(v2."
	value, err := cipher.EncryptField(plain, "email")
	if err != nil || !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, ")") || strings.Contains(value[len(prefix):], ".") {
		t.Fatalf("可搜索密文格式错误: %v", err)
	}
	repeated, err := cipher.EncryptField(plain, "email")
	if err != nil || repeated != value {
		t.Fatalf("相同列名和原值必须生成相同密文: %v", err)
	}
	decoded, err := cipher.DecryptField(value, "email")
	if err != nil || !bytes.Equal(decoded, plain) {
		t.Fatalf("可搜索密文不能往返: %v", err)
	}
	phone, err := cipher.EncryptField(plain, "phone")
	if err != nil || phone == value {
		t.Fatal("不同列名必须生成不同密文")
	}
	if _, err := cipher.DecryptField(value, "phone"); err == nil {
		t.Fatal("接受了其他列名的密文")
	}
	firstByte := "A"
	if value[len(prefix)] == 'A' {
		firstByte = "B"
	}
	tampered := prefix + firstByte + value[len(prefix)+1:]
	for _, bad := range []string{tampered, strings.Replace(value, "v2.", "v1.", 1), "ENC(v2.*)"} {
		if _, err := cipher.DecryptField(bad, "email"); err == nil {
			t.Fatal("接受了被修改或格式错误的密文")
		}
	}
	if _, err := cipher.DecryptField(value, ""); err == nil {
		t.Fatal("接受了空列名")
	}
}

func TestFieldCipherIsolatesKeys(t *testing.T) {
	plain := []byte("person@example.invalid")
	cipherA, _ := newTestFieldCipher(t, 9)
	cipherB, _ := newTestFieldCipher(t, 10)
	valueA, err := cipherA.EncryptField(plain, "email")
	if err != nil {
		t.Fatal(err)
	}
	valueB, err := cipherB.EncryptField(plain, "email")
	if err != nil {
		t.Fatal(err)
	}
	if valueA == valueB {
		t.Fatal("不同工作空间的相同原值必须生成不同密文")
	}
	if _, err := cipherB.DecryptField(valueA, "email"); err == nil {
		t.Fatal("密文不能跨工作空间解密")
	}
}

func TestWorkspaceFieldIndexIsFixedLengthAndPerColumn(t *testing.T) {
	cipher, _ := newTestFieldCipher(t, 9)
	index, err := cipher.FieldIndex("identifier", "匹配值")
	if err != nil || len(index) != 64 {
		t.Fatalf("索引长度=%d，错误=%v", len(index), err)
	}
	repeated, err := cipher.FieldIndex("identifier", "匹配值")
	if err != nil || repeated != index {
		t.Fatalf("同一列中的等值索引必须稳定: %v", err)
	}
	for _, change := range [][2]string{
		{"other", "匹配值"},
		{"identifier", "另一匹配值"},
	} {
		other, err := cipher.FieldIndex(change[0], change[1])
		if err != nil || len(other) != 64 || other == index {
			t.Fatalf("不同列或值必须隔离: %v", err)
		}
	}
	otherCipher, _ := newTestFieldCipher(t, 10)
	if other, err := otherCipher.FieldIndex("identifier", "匹配值"); err != nil || other == index {
		t.Fatal("不同工作空间的索引必须隔离")
	}
	if _, err := cipher.FieldIndex("", "匹配值"); err == nil {
		t.Fatal("接受了空列名")
	}
}

func TestNewFieldCipherRejectsInvalidKeyLength(t *testing.T) {
	for _, key := range [][]byte{nil, {}, make([]byte, 16), make([]byte, 64)} {
		if _, err := NewFieldCipher(key); err == nil {
			t.Fatalf("NewFieldCipher accepted invalid key length %d", len(key))
		}
	}
}

func TestEncryptedFieldLen(t *testing.T) {
	box, err := NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 1, 15, 16, 17, 64, 1024, 64 << 10, 540 << 10} {
		plain := bytes.Repeat([]byte{'x'}, size)
		got, err := box.EncryptedFieldLen(size)
		if err != nil {
			t.Fatalf("EncryptedFieldLen(%d): %v", size, err)
		}
		ciphertext, err := box.EncryptField(plain, "record/len")
		if err != nil {
			t.Fatalf("EncryptField(%d): %v", size, err)
		}
		if got != len(ciphertext) {
			t.Fatalf("size %d: EncryptedFieldLen=%d, actual EncryptField len=%d", size, got, len(ciphertext))
		}
	}
	var nilBox *SecretBox
	if _, err := nilBox.EncryptedFieldLen(0); err == nil {
		t.Fatal("expected error for nil SecretBox")
	}
	if _, err := (&SecretBox{}).EncryptedFieldLen(0); err == nil {
		t.Fatal("expected error for SecretBox with nil AEAD")
	}
	if _, err := box.EncryptedFieldLen(-1); err == nil {
		t.Fatal("expected error for negative plaintext length")
	}
}

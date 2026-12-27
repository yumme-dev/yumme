package security

import (
	"bytes"
	"encoding/base64"

	"testing"
)

func newInstanceTestBox(t *testing.T, seed byte) *SecretBox {
	t.Helper()
	box, err := NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

// Derived instance data keys must be reproducible from the master key alone,
// so a key can be re-derived on demand instead of being stored in the removed
// instance_data_keys table.
func TestDeriveInstanceDataKeyIsDeterministicAndIsolated(t *testing.T) {
	box := newInstanceTestBox(t, 5)

	first, err := box.DeriveInstanceDataKey("accounts")
	if err != nil || len(first) != 32 {
		t.Fatalf("derive instance data key: %v len %d", err, len(first))
	}
	// Identical inputs must produce identical keys.
	second, err := box.DeriveInstanceDataKey("accounts")
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("same purpose must derive identical key: %v", err)
	}
	// Different purposes must produce distinct keys.
	otherPurpose, err := box.DeriveInstanceDataKey("billing")
	if err != nil || bytes.Equal(first, otherPurpose) {
		t.Fatal("different purposes must derive distinct keys")
	}
	// Different master keys must produce distinct keys.
	otherBox := newInstanceTestBox(t, 6)
	otherKey, err := otherBox.DeriveInstanceDataKey("accounts")
	if err != nil || bytes.Equal(first, otherKey) {
		t.Fatal("different master keys must derive distinct keys")
	}
}

func TestDeriveInstanceDataKeyRejectsInvalidInput(t *testing.T) {
	box := newInstanceTestBox(t, 5)
	if _, err := box.DeriveInstanceDataKey(""); err == nil {
		t.Fatal("empty purpose must be rejected")
	}
	var nilBox *SecretBox
	if _, err := nilBox.DeriveInstanceDataKey("accounts"); err == nil {
		t.Fatal("nil box must be rejected")
	}
}

// The derived key must slot straight into NewFieldCipher: field encryption
// round-trips and equality indexes are reproducible across re-derivations, while
// a key derived for another purpose must not decrypt or match anything.
func TestDeriveInstanceDataKeyFeedsFieldCipher(t *testing.T) {
	box := newInstanceTestBox(t, 5)

	dataKey, err := box.DeriveInstanceDataKey("accounts")
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := NewFieldCipher(dataKey)
	if err != nil {
		t.Fatalf("derived key must be usable as workspace cipher key: %v", err)
	}
	encrypted, err := cipher.EncryptField([]byte("person@example.invalid"), "email")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cipher.DecryptField(encrypted, "email"); err != nil || string(got) != "person@example.invalid" {
		t.Fatalf("field roundtrip failed: %v", err)
	}

	// Re-deriving the key yields a cipher with identical ciphertexts and indexes.
	rederived, err := box.DeriveInstanceDataKey("accounts")
	if err != nil || !bytes.Equal(dataKey, rederived) {
		t.Fatal("re-derived key must equal the original")
	}
	rederivedCipher, err := NewFieldCipher(rederived)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := rederivedCipher.EncryptField([]byte("person@example.invalid"), "email"); err != nil || again != encrypted {
		t.Fatal("re-derived cipher must produce identical ciphertext")
	}
	if index, err := cipher.FieldIndex("email", "person@example.invalid"); err != nil {
		t.Fatal(err)
	} else if other, err := rederivedCipher.FieldIndex("email", "person@example.invalid"); err != nil || other != index {
		t.Fatal("re-derived cipher must produce identical field index")
	}

	// A key derived for another purpose is a different key: it must fail.
	otherKey, err := box.DeriveInstanceDataKey("billing")
	if err != nil {
		t.Fatal(err)
	}
	otherCipher, err := NewFieldCipher(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherCipher.DecryptField(encrypted, "email"); err == nil {
		t.Fatal("key derived for another purpose must not decrypt")
	}

}

func TestInstanceDataKeyDerivesDeterministicFieldCipher(t *testing.T) {
	first, err := GenerateInstanceDataKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GenerateInstanceDataKey()
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewFieldCipher(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewFieldCipher(second)
	if err != nil {
		t.Fatal(err)
	}
	one, err := a.EncryptField([]byte("person@example.invalid"), "email")
	if err != nil {
		t.Fatal(err)
	}
	two, err := a.EncryptField([]byte("person@example.invalid"), "email")
	if err != nil || one != two {
		t.Fatal("同一数据密钥、列和原值必须得到同一密文")
	}
	if other, err := b.EncryptField([]byte("person@example.invalid"), "email"); err != nil || other == one {
		t.Fatal("不同数据密钥必须得到不同密文")
	}
	if _, err := b.DecryptField(one, "email"); err == nil {
		t.Fatal("别的数据密钥必须解密失败")
	}
	if got, err := a.DecryptField(one, "email"); err != nil || string(got) != "person@example.invalid" {
		t.Fatalf("解密失败: %v", err)
	}
}

func TestAuthKeysStableAndSeparated(t *testing.T) {
	first := newInstanceTestBox(t, 1)
	restarted := newInstanceTestBox(t, 1)
	derive := func(b *SecretBox) [][]byte {
		t.Helper()
		keys, err := b.DeriveAuthKeys()
		if err != nil {
			t.Fatal(err)
		}
		return [][]byte{keys.Session, keys.CSRF, keys.OAuth}
	}
	// Encrypt before deriving authentication keys to check the storage key remains unchanged.
	ciphertext, err := first.Encrypt([]byte("payload"), "test")
	if err != nil {
		t.Fatal(err)
	}
	keys, after, other := derive(first), derive(restarted), derive(newInstanceTestBox(t, 2))
	for i, k := range keys {
		if len(k) != 32 || !bytes.Equal(k, after[i]) || bytes.Equal(k, other[i]) || bytes.Equal(k, first.masterKey) {
			t.Fatalf("unexpected derivation for key %d", i)
		}
		for _, prior := range keys[:i] {
			if bytes.Equal(k, prior) {
				t.Fatal("authentication purposes share a key")
			}
		}
	}
	plain, err := restarted.Decrypt(ciphertext, "test")
	if err != nil || string(plain) != "payload" {
		t.Fatal("stored ciphertext did not survive restart")
	}
}

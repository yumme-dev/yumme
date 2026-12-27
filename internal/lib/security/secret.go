package security

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/tink-crypto/tink-go/v2/daead/subtle"
)

const secretKeySize = 32

// NewID 使用操作系统随机源；失败必须向上传递，不能降级为时间戳。
func NewID(prefix string) (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(bytes), nil
}

func NewToken(prefix string) (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(bytes), nil
}

func Digest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

// GenerateKey 使用系统随机源生成可直接用于 SecretBox 的标准 Base64 密钥。
func GenerateKey() (string, error) {
	var key [secretKeySize]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key[:]), nil
}

type SecretBox struct {
	// masterKey is a private defensive copy of the configured master key.
	// It backs deterministic HKDF derivations (instance data keys, build
	// source grant MACs); callers can never mutate the box's key material.
	masterKey []byte
	aead      cipher.AEAD
	siv       *subtle.AESSIV
}

// NewSecretBox takes an independent 32-byte base64-encoded master key.
// siv is reserved for searchable log fields; searchable database fields use
// purpose-specific derived data keys (see searchable_field.go).
func NewSecretBox(encodedKey string) (*SecretBox, error) {
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != secretKeySize {
		return nil, errors.New("主密钥必须为 Base64 编码的 32 字节随机值")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sivKey, err := hkdf.Key(sha256.New, key, nil, "yumme/log-field/aes-siv/v3", subtle.AESSIVKeySize)
	if err != nil {
		return nil, err
	}
	siv, err := subtle.NewAESSIV(sivKey)
	if err != nil {
		return nil, err
	}
	return &SecretBox{masterKey: bytes.Clone(key), aead: aead, siv: siv}, nil
}

// AuthKeys contains only purpose-specific secrets. The root stays in SecretBox.
type AuthKeys struct {
	Session, CSRF, OAuth []byte
}

// DeriveAuthKeys binds each protocol to a distinct, versioned HKDF label.
// Labels must stay identical across restarts and replicas. Changing a label
// invalidates that protocol's credentials without changing database encryption.
func (b *SecretBox) DeriveAuthKeys() (AuthKeys, error) {
	if b == nil || len(b.masterKey) != secretKeySize {
		return AuthKeys{}, errors.New("invalid master key")
	}
	derive := func(label string) ([]byte, error) {
		return hkdf.Key(sha256.New, b.masterKey, nil, label, secretKeySize)
	}
	session, err := derive("yumme/session/v1")
	if err != nil {
		return AuthKeys{}, err
	}
	csrf, err := derive("yumme/csrf/v1")
	if err != nil {
		return AuthKeys{}, err
	}
	oauth, err := derive("yumme/oauth/v1")
	if err != nil {
		return AuthKeys{}, err
	}
	return AuthKeys{Session: session, CSRF: csrf, OAuth: oauth}, nil
}

// Encrypt 用资源身份和版本作为附加认证数据，防止密文跨应用或版本替换。
func (b *SecretBox) Encrypt(plaintext []byte, identity string) ([]byte, error) {
	if b == nil || b.aead == nil || identity == "" {
		return nil, errors.New("秘密加密配置或资源身份无效")
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, []byte(identity)), nil
}

func (b *SecretBox) Decrypt(encrypted []byte, identity string) ([]byte, error) {
	if b == nil || b.aead == nil || identity == "" || len(encrypted) < b.aead.NonceSize() {
		return nil, errors.New("秘密密文或资源身份无效")
	}
	nonce, ciphertext := encrypted[:b.aead.NonceSize()], encrypted[b.aead.NonceSize():]
	plaintext, err := b.aead.Open(nil, nonce, ciphertext, []byte(identity))
	if err != nil {
		return nil, fmt.Errorf("秘密解密失败: %w", err)
	}
	return plaintext, nil
}

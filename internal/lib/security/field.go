package security

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	fieldEnvelopePrefix           = "ENC(v1."
	searchableFieldEnvelopePrefix = "ENC(v2."
	logFieldAADPrefix             = "yumme/log-field/v3/"
)

// EncryptField 将随机密文包装为带格式版本的文本，密文按资源身份认证。
func (b *SecretBox) EncryptField(plaintext []byte, identity string) (string, error) {
	encrypted, err := b.Encrypt(plaintext, identity)
	if err != nil {
		return "", err
	}
	return encodeFieldEnvelope(fieldEnvelopePrefix, encrypted), nil
}

// EncryptedFieldLen returns the exact encoded envelope length produced by
// EncryptField for a plaintext of length plaintextLen.
func (b *SecretBox) EncryptedFieldLen(plaintextLen int) (int, error) {
	if b == nil || b.aead == nil {
		return 0, errors.New("加密配置无效")
	}
	if plaintextLen < 0 {
		return 0, errors.New("明文长度无效")
	}
	return len(fieldEnvelopePrefix) + base64.StdEncoding.EncodedLen(b.aead.NonceSize()+plaintextLen+b.aead.Overhead()) + 1, nil
}

func (b *SecretBox) DecryptField(value, identity string) ([]byte, error) {
	encrypted, err := decodeFieldEnvelope(fieldEnvelopePrefix, value)
	if err != nil {
		return nil, err
	}
	return b.Decrypt(encrypted, identity)
}

// EncryptSearchableLogField 按日志字段名生成可精确匹配的密文。
// 同一字段名和字段值产生相同密文，跨日志事件可关联。
func (b *SecretBox) EncryptSearchableLogField(plaintext []byte, field string) (string, error) {
	aad, err := b.logFieldAAD(field)
	if err != nil {
		return "", err
	}
	return b.encryptSearchableLogField(plaintext, aad)
}

// DecryptSearchableLogField 使用写入日志时的字段名还原字段值。
func (b *SecretBox) DecryptSearchableLogField(value, field string) ([]byte, error) {
	aad, err := b.logFieldAAD(field)
	if err != nil {
		return nil, err
	}
	return b.decryptSearchableLogField(value, aad)
}

func (b *SecretBox) encryptSearchableLogField(plaintext, aad []byte) (string, error) {
	encrypted, err := b.siv.EncryptDeterministically(plaintext, aad)
	if err != nil {
		return "", err
	}
	return encodeFieldEnvelope(searchableFieldEnvelopePrefix, encrypted), nil
}

func (b *SecretBox) decryptSearchableLogField(value string, aad []byte) ([]byte, error) {
	encrypted, err := decodeFieldEnvelope(searchableFieldEnvelopePrefix, value)
	if err != nil {
		return nil, err
	}
	return b.siv.DecryptDeterministically(encrypted, aad)
}

func (b *SecretBox) logFieldAAD(field string) ([]byte, error) {
	if b == nil || b.siv == nil || field == "" {
		return nil, errors.New("可搜索日志字段的加密配置或字段名无效")
	}
	// 长度前缀消除字段名拼接歧义。
	return fmt.Appendf(nil, "%s%d:%s", logFieldAADPrefix, len(field), field), nil
}

func encodeFieldEnvelope(prefix string, encrypted []byte) string {
	return prefix + base64.StdEncoding.EncodeToString(encrypted) + ")"
}

func decodeFieldEnvelope(prefix, value string) ([]byte, error) {
	payload, prefixOK := strings.CutPrefix(value, prefix)
	payload, suffixOK := strings.CutSuffix(payload, ")")
	if !prefixOK || !suffixOK || strings.ContainsAny(payload, "\r\n") {
		return nil, errors.New("字段密文格式无效")
	}
	encrypted, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil {
		return nil, errors.New("字段密文编码无效")
	}
	return encrypted, nil
}

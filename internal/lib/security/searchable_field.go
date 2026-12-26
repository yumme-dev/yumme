package security

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/tink-crypto/tink-go/v2/daead/subtle"
)

const (
	fieldDataKeySize = 32

	fieldAADPrefix       = "yumme/workspace-field/v3/"
	fieldIndexHKDFLabel  = "yumme/workspace-field-index/v1"
	fieldSIVHKDFLabel    = "yumme/workspace-field/aes-siv/v3"
	fieldIndexHMACFormat = "%d:%s%s"

	// instanceDataKeyHKDFLabelPrefix is the HKDF info prefix for deriving
	// instance-level data keys; the purpose is appended so different purposes
	// yield independent keys from the same master key.
	instanceDataKeyHKDFLabelPrefix = "yumme/instance-data-key/v1/"
)

// GenerateInstanceDataKey produces an independent data key.
func GenerateInstanceDataKey() ([]byte, error) {
	data := make([]byte, fieldDataKeySize)
	if _, err := rand.Read(data); err != nil {
		return nil, err
	}
	return data, nil
}

// DeriveInstanceDataKey deterministically derives a 32-byte instance-level data key
// from the master key via HKDF-SHA256 for the given purpose (e.g. "accounts").
// Identical inputs always produce identical keys, so the key can be re-derived on
// demand instead of being persisted; different purposes or master keys yield
// independent keys. The returned key is usable directly with NewFieldCipher.
func (b *SecretBox) DeriveInstanceDataKey(purpose string) ([]byte, error) {
	if purpose == "" {
		return nil, errors.New("实例数据密钥用途无效")
	}
	if b == nil || len(b.masterKey) != secretKeySize {
		return nil, errors.New("secret box master key is invalid")
	}
	return hkdf.Key(sha256.New, b.masterKey, nil, instanceDataKeyHKDFLabelPrefix+purpose, fieldDataKeySize)
}

// FieldCipher protects searchable fields under a purpose-specific key.
type FieldCipher struct {
	siv      *subtle.AESSIV
	indexKey []byte
}

// NewFieldCipher derives separate field encryption and index keys.
func NewFieldCipher(dataKey []byte) (*FieldCipher, error) {
	if len(dataKey) != fieldDataKeySize {
		return nil, errors.New("实例数据密钥长度无效")
	}
	sivKey, err := hkdf.Key(sha256.New, dataKey, nil, fieldSIVHKDFLabel, subtle.AESSIVKeySize)
	if err != nil {
		return nil, err
	}
	siv, err := subtle.NewAESSIV(sivKey)
	if err != nil {
		return nil, err
	}
	indexKey, err := hkdf.Key(sha256.New, dataKey, nil, fieldIndexHKDFLabel, 32)
	if err != nil {
		return nil, err
	}
	return &FieldCipher{siv: siv, indexKey: indexKey}, nil
}

// EncryptField binds deterministic ciphertext to its column for equality lookups.
func (c *FieldCipher) EncryptField(plaintext []byte, column string) (string, error) {
	aad, err := c.fieldAAD(column)
	if err != nil {
		return "", err
	}
	encrypted, err := c.siv.EncryptDeterministically(plaintext, aad)
	if err != nil {
		return "", err
	}
	return encodeFieldEnvelope(searchableFieldEnvelopePrefix, encrypted), nil
}

// DecryptField requires the original column name.
func (c *FieldCipher) DecryptField(value, column string) ([]byte, error) {
	aad, err := c.fieldAAD(column)
	if err != nil {
		return nil, err
	}
	encrypted, err := decodeFieldEnvelope(searchableFieldEnvelopePrefix, value)
	if err != nil {
		return nil, err
	}
	return c.siv.DecryptDeterministically(encrypted, aad)
}

// FieldIndex computes a fixed-length index for this column and value.
func (c *FieldCipher) FieldIndex(column, value string) (string, error) {
	if c == nil || len(c.indexKey) == 0 || column == "" {
		return "", errors.New("字段索引配置或列名无效")
	}
	mac := hmac.New(sha256.New, c.indexKey)
	// Prefix the column length to distinguish it from the complete value.
	_, _ = fmt.Fprintf(mac, fieldIndexHMACFormat, len(column), column, value)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func (c *FieldCipher) fieldAAD(column string) ([]byte, error) {
	if c == nil || c.siv == nil || column == "" {
		return nil, errors.New("字段加密配置或列名无效")
	}
	// Length-prefix the column to avoid ambiguous concatenation.
	return fmt.Appendf(nil, "%s%d:%s", fieldAADPrefix, len(column), column), nil
}

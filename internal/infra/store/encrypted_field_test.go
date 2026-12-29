package store

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"log"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type indexedFieldRecord struct {
	ID         string
	Workspace  string
	Value      string `gorm:"serializer:encrypted" json:"-"`
	ValueIndex string
}

func (indexedFieldRecord) TableName() string { return "indexed_field_records" }

func (r indexedFieldRecord) EncryptionIdentity(column string) string {
	if r.Workspace == "" || r.ID == "" {
		return ""
	}
	return "indexed_field_records/" + column + "/" + r.Workspace + "/" + r.ID
}

func TestEncryptedFieldIndexedLookup(t *testing.T) {
	db := openIsolatedStore(t)
	if err := db.Exec(`CREATE TABLE indexed_field_records (
        id TEXT PRIMARY KEY, workspace TEXT NOT NULL, value TEXT NOT NULL, value_index TEXT NOT NULL
    )`).Error; err != nil {
		t.Fatal(err)
	}
	box, keys := newTestKeyring(t)
	spaceACipher, err := keys.InstanceCipher(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	spaceBCipher, err := keys.InstanceCipher(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	workspaceIndex := NewEncryptedFieldIndex(spaceACipher, "value_index")
	for _, record := range []indexedFieldRecord{
		{ID: "a", Workspace: "space-a", Value: "示例敏感值"},
		{ID: "b", Workspace: "space-a", Value: "示例敏感值"},
		{ID: "c", Workspace: "space-a", Value: "另一值"},
		{ID: "d", Workspace: "space-b", Value: "示例敏感值"},
	} {
		index := NewEncryptedFieldIndex(spaceACipher, "value_index")
		if record.Workspace == "space-b" {
			index = NewEncryptedFieldIndex(spaceBCipher, "value_index")
		}
		valueIndex, err := index.Value(record.Value)
		if err != nil {
			t.Fatal(err)
		}
		record.ValueIndex = valueIndex
		if err := WithFieldEncryption(db, box).Create(&record).Error; err != nil {
			t.Fatal(err)
		}
	}
	var ciphertexts []string
	if err := db.Table("indexed_field_records").Where("id IN ?", []string{"a", "b"}).Pluck("value", &ciphertexts).Error; err != nil {
		t.Fatal(err)
	}
	if len(ciphertexts) != 2 || ciphertexts[0] == ciphertexts[1] || !strings.HasPrefix(ciphertexts[0], "ENC(") || !strings.HasPrefix(ciphertexts[1], "ENC(") {
		t.Fatal("相同值的两行必须保存不同的 ENC 密文")
	}
	for _, test := range []struct {
		values []string
		want   string
	}{
		{values: []string{"示例敏感值"}, want: "ab"},
		{values: []string{"示例敏感值", "另一值"}, want: "abc"},
		{values: []string{"不存在"}},
	} {
		query, err := workspaceIndex.Where(WithFieldEncryption(db, box), test.values...)
		if err != nil {
			t.Fatal(err)
		}
		var matched []indexedFieldRecord
		if err := query.Order("id").Find(&matched).Error; err != nil {
			t.Fatal(err)
		}
		var ids strings.Builder
		for _, row := range matched {
			ids.WriteString(row.ID)
			want := "示例敏感值"
			if row.ID == "c" {
				want = "另一值"
			}
			if row.Value != want {
				t.Fatal("查询结果未自动解密")
			}
		}
		if ids.String() != test.want {
			t.Fatalf("查询结果=%s, 期待=%s", ids.String(), test.want)
		}
	}
	updated := indexedFieldRecord{ID: "c", Workspace: "space-a", Value: "新值"}
	updatedIndex, err := workspaceIndex.Value(updated.Value)
	if err != nil {
		t.Fatal(err)
	}
	updated.ValueIndex = updatedIndex
	if err := WithFieldEncryption(db, box).Model(&updated).Select("Value", "ValueIndex").Updates(&updated).Error; err != nil {
		t.Fatal(err)
	}
	query, err := workspaceIndex.Where(WithFieldEncryption(db, box), "新值")
	if err != nil {
		t.Fatal(err)
	}
	var found indexedFieldRecord
	if err := query.Take(&found).Error; err != nil || found.ID != "c" || found.Value != "新值" {
		t.Fatalf("更新后的密文和索引必须可查询: %v", err)
	}
	if err := db.First(&indexedFieldRecord{}, "id = ?", "a").Error; err == nil {
		t.Fatal("未注入密钥时读取敏感模型必须失败")
	}
	if err := WithFieldEncryption(db, box).Select("value").Take(&indexedFieldRecord{}, "id = ?", "a").Error; err == nil {
		t.Fatal("缺少资源身份的投影必须失败")
	}
	if err := db.Exec("UPDATE indexed_field_records SET value = ? WHERE id = ?", ciphertexts[0], "b").Error; err != nil {
		t.Fatal(err)
	}
	if err := WithFieldEncryption(db, box).First(&indexedFieldRecord{}, "id = ?", "b").Error; err == nil || err == gorm.ErrRecordNotFound {
		t.Fatal("移动密文到其他资源必须解密失败")
	}
}

func TestEncryptedFieldRejectsUnsafeWritesWithoutLoggingPlaintext(t *testing.T) {
	db := openIsolatedStore(t)
	if err := db.Exec(`CREATE TABLE indexed_field_records (
        id TEXT PRIMARY KEY, workspace TEXT NOT NULL, value TEXT NOT NULL, value_index TEXT NOT NULL
    )`).Error; err != nil {
		t.Fatal(err)
	}
	var trace bytes.Buffer
	db = db.Session(&gorm.Session{Logger: logger.New(log.New(&trace, "", 0), logger.Config{LogLevel: logger.Info})})
	const plaintext = "应当从错误和日志隐藏的值"
	for _, write := range []func() error{
		func() error {
			return db.Create(&indexedFieldRecord{ID: "a", Workspace: "space-a", Value: plaintext}).Error
		},
		func() error {
			return db.Model(&indexedFieldRecord{}).Create(map[string]any{"id": "b", "workspace": "space-a", "value": plaintext}).Error
		},
		func() error {
			fields := map[string]any{"id": "b", "workspace": "space-a", "value": plaintext}
			return db.Model(&indexedFieldRecord{}).Create(&fields).Error
		},
		func() error {
			rows := []map[string]any{{"id": "b", "workspace": "space-a", "value": plaintext}}
			return db.Model(&indexedFieldRecord{}).Create(&rows).Error
		},
		func() error {
			return db.Model(&indexedFieldRecord{}).Where("id = ?", "a").Update("Value", plaintext).Error
		},
		func() error {
			return db.Model(&indexedFieldRecord{}).Where("id = ?", "a").UpdateColumn("value", plaintext).Error
		},
		func() error {
			return db.Model(&indexedFieldRecord{}).Where("id = ?", "a").Updates(struct{ Value string }{Value: plaintext}).Error
		},
	} {
		trace.Reset()
		err := write()
		if err == nil || strings.Contains(err.Error(), plaintext) || strings.Contains(trace.String(), plaintext) {
			t.Fatal("不安全的写入必须失败，且错误和 SQL 日志不能带明文")
		}
	}
}

func newTestKeyring(t *testing.T) (*security.SecretBox, *InstanceKeyring) {
	t.Helper()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box, NewInstanceKeyring(box)
}

// nullableSecretRecord exercises the encrypted_null serializer with pointer
// columns plus the legacy encrypted_siv_null string column.
type nullableSecretRecord struct {
	ID      string  `gorm:"column:id;primaryKey"`
	Owner   string  `gorm:"column:owner"`
	Secret  *string `gorm:"column:secret;type:text;serializer:encrypted_null"`
	SecretB *[]byte `gorm:"column:secret_b;type:text;serializer:encrypted_null"`
	Contact string  `gorm:"column:contact;type:text;serializer:encrypted_siv_null" json:"-"`
}

func (nullableSecretRecord) TableName() string { return "nullable_secret_records" }

func (r nullableSecretRecord) EncryptionIdentity(column string) string {
	if r.Owner == "" || r.ID == "" {
		return ""
	}
	return "nullable_secret_records/" + column + "/" + r.Owner + "/" + r.ID
}

func (nullableSecretRecord) EncryptedFieldInstance() string { return "nullable-secret-test" }

// nullableSecretRawRecord is the CHECK-free mirror used to inspect the exact
// value the serializer hands to the driver when encryption fails.
type nullableSecretRawRecord struct {
	ID     string  `gorm:"column:id;primaryKey"`
	Owner  string  `gorm:"column:owner"`
	Secret *string `gorm:"column:secret;type:text;serializer:encrypted_null"`
}

func (nullableSecretRawRecord) TableName() string { return "nullable_secret_raw_records" }

const nullableSecretTableSQL = `CREATE TABLE nullable_secret_records (
        id TEXT PRIMARY KEY, owner TEXT NOT NULL,
        secret TEXT CHECK (secret IS NULL OR (char_length(secret) BETWEEN 48 AND 87428 AND secret ~ '^ENC[(]v1[.][A-Za-z0-9+/]+={0,2}[)]$')),
        secret_b TEXT CHECK (secret_b IS NULL OR (char_length(secret_b) BETWEEN 48 AND 87428 AND secret_b ~ '^ENC[(]v1[.][A-Za-z0-9+/]+={0,2}[)]$')),
        contact TEXT CHECK (contact IS NULL OR contact ~ '^ENC[(]v2[.]')
    )`

func TestEncryptedNullSerializerRoundTrip(t *testing.T) {
	db := openIsolatedStore(t)
	if err := db.Exec(nullableSecretTableSQL).Error; err != nil {
		t.Fatal(err)
	}
	box, keys := newTestKeyring(t)
	sealed := WithFieldEncryption(db.Session(&gorm.Session{NewDB: true}), box, keys)

	// nil pointers write SQL NULL even without any key context; a NULL row also
	// reads back without the key context and restores nil pointers.
	if err := db.Create(&nullableSecretRecord{ID: "a", Owner: "owner-a"}).Error; err != nil {
		t.Fatalf("nil pointer row must be writable without key context: %v", err)
	}
	var nullRow nullableSecretRecord
	if err := db.Take(&nullRow, "id = ?", "a").Error; err != nil {
		t.Fatalf("NULL row must be readable without key context: %v", err)
	}
	if nullRow.Secret != nil || nullRow.SecretB != nil || nullRow.Contact != "" {
		t.Fatalf("NULL row must restore empty values: %+v", nullRow)
	}

	// Sensitive empty string: a non-nil pointer to "" must encrypt (not become
	// NULL) and round-trip as a non-nil pointer to "".
	empty := ""
	emptyBytes := []byte(nil)
	if err := sealed.Create(&nullableSecretRecord{ID: "b", Owner: "owner-a", Secret: &empty, SecretB: &emptyBytes, Contact: ""}).Error; err != nil {
		t.Fatalf("sensitive empty values must be accepted: %v", err)
	}
	var rawEmpty struct {
		Secret  sql.NullString
		SecretB sql.NullString
		Contact sql.NullString
	}
	if err := db.Raw(`SELECT secret, secret_b, contact FROM nullable_secret_records WHERE id = 'b'`).Scan(&rawEmpty).Error; err != nil {
		t.Fatal(err)
	}
	if !rawEmpty.Secret.Valid || !strings.HasPrefix(rawEmpty.Secret.String, "ENC(v1.") {
		t.Fatalf("sensitive empty string must store ENC(v1.…), got %v", rawEmpty.Secret)
	}
	if !rawEmpty.SecretB.Valid || !strings.HasPrefix(rawEmpty.SecretB.String, "ENC(v1.") {
		t.Fatalf("sensitive empty bytes must store ENC(v1.…), got %v", rawEmpty.SecretB)
	}
	if rawEmpty.Contact.Valid {
		t.Fatalf("encrypted_siv_null non-regression: empty contact must still write NULL, got %q", rawEmpty.Contact.String)
	}
	var emptyRow nullableSecretRecord
	if err := sealed.Take(&emptyRow, "id = ?", "b").Error; err != nil {
		t.Fatalf("encrypted row must decrypt: %v", err)
	}
	if emptyRow.Secret == nil || *emptyRow.Secret != "" || emptyRow.SecretB == nil || len(*emptyRow.SecretB) != 0 || emptyRow.Contact != "" {
		t.Fatalf("sensitive empty round-trip failed: %+v", emptyRow)
	}

	// Non-empty secrets round-trip with distinct random ciphertexts.
	secretOne := "sensitive-token-one"
	secretTwo := "sensitive-token-two"
	if err := sealed.Create(&nullableSecretRecord{ID: "c", Owner: "owner-a", Secret: &secretOne}).Error; err != nil {
		t.Fatal(err)
	}
	if err := sealed.Create(&nullableSecretRecord{ID: "d", Owner: "owner-b", Secret: &secretTwo}).Error; err != nil {
		t.Fatal(err)
	}
	var rawCiphertexts []string
	if err := db.Raw(`SELECT secret FROM nullable_secret_records WHERE id IN ('c','d') ORDER BY id`).Scan(&rawCiphertexts).Error; err != nil {
		t.Fatal(err)
	}
	if len(rawCiphertexts) != 2 || rawCiphertexts[0] == rawCiphertexts[1] || !strings.HasPrefix(rawCiphertexts[0], "ENC(v1.") {
		t.Fatalf("non-empty secrets must store distinct ENC(v1.…): %v", rawCiphertexts)
	}
	var roundTrips []nullableSecretRecord
	if err := sealed.Where("id IN ?", []string{"c", "d"}).Order("id").Find(&roundTrips).Error; err != nil {
		t.Fatal(err)
	}
	if len(roundTrips) != 2 || roundTrips[0].Secret == nil || *roundTrips[0].Secret != secretOne || roundTrips[1].Secret == nil || *roundTrips[1].Secret != secretTwo {
		t.Fatalf("non-empty secret round-trip failed: %+v", roundTrips)
	}

	// Clearing a value goes back to SQL NULL without requiring the key.
	cleared := nullableSecretRecord{ID: "c", Owner: "owner-a"}
	if err := db.Model(&cleared).Select("secret", "secret_b").Updates(&cleared).Error; err != nil {
		t.Fatalf("clearing a pointer value must write NULL without key context: %v", err)
	}
	var isNull bool
	if err := db.Raw(`SELECT secret IS NULL FROM nullable_secret_records WHERE id = 'c'`).Scan(&isNull).Error; err != nil {
		t.Fatal(err)
	}
	if !isNull {
		t.Fatal("cleared pointer column must be SQL NULL")
	}
}

func TestEncryptedNullSerializerFailsClosedWithoutKey(t *testing.T) {
	db := openIsolatedStore(t)
	if err := db.Exec(nullableSecretTableSQL).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE nullable_secret_raw_records (
        id TEXT PRIMARY KEY, owner TEXT NOT NULL, secret TEXT
    )`).Error; err != nil {
		t.Fatal(err)
	}
	// Without the encryption context a non-nil sensitive value must fail closed:
	// the serializer hands "ENC(invalid)" to the driver so the production column
	// CHECK rejects the write without leaking the plaintext.
	const plaintext = "secret-that-must-not-leak"
	plaintextRaw := plaintext
	leaking := &nullableSecretRecord{ID: "x", Owner: "owner-x", Secret: &plaintextRaw}
	if err := db.Create(leaking).Error; err == nil {
		t.Fatal("non-nil sensitive value without key context must be rejected")
	} else if strings.Contains(err.Error(), plaintext) {
		t.Fatalf("driver error must not leak plaintext: %v", err)
	}
	var rows int64
	if err := db.Raw(`SELECT count(*) FROM nullable_secret_records WHERE id = 'x'`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatal("rejected write must not leave a row")
	}

	// Raw serializer behavior: assert the exact failed value handed to the driver
	// via a CHECK-free mirror table.
	if err := db.Create(&nullableSecretRawRecord{ID: "x", Owner: "owner-x", Secret: &plaintextRaw}).Error; err != nil {
		t.Fatalf("mirror table without CHECK must accept the failed value: %v", err)
	}
	var rawStored sql.NullString
	if err := db.Raw(`SELECT secret FROM nullable_secret_raw_records WHERE id = 'x'`).Scan(&rawStored).Error; err != nil {
		t.Fatal(err)
	}
	if !rawStored.Valid || rawStored.String != "ENC(invalid)" {
		t.Fatalf("failed serializer value = %v, want \"ENC(invalid)\"", rawStored)
	}

	// Non-regression: encrypted_siv_null keeps writing NULL for the empty string
	// even when only the box (no keyring) is attached, so key-less clearing of
	// contact fields stays possible.
	box2, _ := newTestKeyring(t)
	ctx := WithFieldEncryption(db.Session(&gorm.Session{NewDB: true}), box2)
	if err := ctx.Create(&nullableSecretRecord{ID: "y", Owner: "owner-y", Contact: ""}).Error; err != nil {
		t.Fatalf("encrypted_siv_null empty value must write NULL without a keyring: %v", err)
	}
	var contact sql.NullString
	if err := db.Raw(`SELECT contact FROM nullable_secret_records WHERE id = 'y'`).Scan(&contact).Error; err != nil {
		t.Fatal(err)
	}
	if contact.Valid {
		t.Fatalf("encrypted_siv_null non-regression failed: empty contact stored %q", contact.String)
	}
}

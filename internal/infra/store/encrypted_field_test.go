package store

import (
	"bytes"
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

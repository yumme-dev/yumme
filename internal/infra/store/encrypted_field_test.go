package store

import (
	"bytes"
	"encoding/base64"
	"log"
	"strconv"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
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
	box, keys := newTestKeyring(t, db)
	// workspaces.id 是 BIGINT，种子行的主键必须是数字；记录里的 Workspace 文本列与它无关。
	spaceACipher := seedWorkspaceWithKey(t, db, keys, "11", "space-a")
	spaceBCipher := seedWorkspaceWithKey(t, db, keys, "12", "space-b")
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

type searchableFieldRecord struct {
	ID          int64
	WorkspaceID int64
	Email       string `gorm:"serializer:encrypted_siv" json:"-"`
}

func (searchableFieldRecord) TableName() string { return "searchable_field_records" }

func (r searchableFieldRecord) EncryptedFieldWorkspace() string {
	if r.WorkspaceID == 0 {
		return ""
	}
	return strconv.FormatInt(r.WorkspaceID, 10)
}

// newTestKeyring 建立主密钥加密器与工作空间密钥环。
func newTestKeyring(t *testing.T, db *gorm.DB) (*security.SecretBox, *WorkspaceKeyring) {
	t.Helper()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box, NewWorkspaceKeyring(db, box)
}

// seedWorkspaceWithKey 插入带数据密钥的工作空间行，返回预热后的字段加密器。
func seedWorkspaceWithKey(t *testing.T, db *gorm.DB, keys *WorkspaceKeyring, id, slug string) *security.WorkspaceCipher {
	t.Helper()
	wrapped, cipher, err := NewWorkspaceDataKey(keys.Box(), id)
	if err != nil {
		t.Fatal(err)
	}
	row := model.Workspace{ID: id, Name: "空间" + id, Slug: slug, Status: "ACTIVE", Revision: 1, EncryptedDataKey: wrapped}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	keys.Prime(id, cipher)
	return cipher
}

func TestSearchableFieldLookup(t *testing.T) {
	db := openIsolatedStore(t)
	if err := db.Exec(`CREATE TABLE searchable_field_records (
        id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
        workspace_id BIGINT NOT NULL,
        email TEXT NOT NULL CHECK (email LIKE 'ENC(v2.%)')
    )`).Error; err != nil {
		t.Fatal(err)
	}
	box, keys := newTestKeyring(t, db)
	seedWorkspaceWithKey(t, db, keys, "1", "space-1")
	seedWorkspaceWithKey(t, db, keys, "2", "space-2")
	const email = "person@example.invalid"
	const other = "other@example.invalid"
	records := []searchableFieldRecord{
		{WorkspaceID: 1, Email: email},
		{WorkspaceID: 1, Email: email},
		{WorkspaceID: 1, Email: other},
		{WorkspaceID: 2, Email: email},
	}
	if err := WithFieldEncryption(db, box, keys).Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	var ciphertexts []string
	if err := db.Table("searchable_field_records").Order("id").Pluck("email", &ciphertexts).Error; err != nil {
		t.Fatal(err)
	}
	if len(ciphertexts) != 4 || ciphertexts[0] != ciphertexts[1] || ciphertexts[0] == ciphertexts[2] || ciphertexts[0] == ciphertexts[3] {
		t.Fatal("同一空间同列的等值密文必须一致，其他值与其他空间必须区分")
	}
	for _, test := range []struct {
		values []string
		count  int
	}{
		{values: []string{email}, count: 2},
		{values: []string{email, other}, count: 3},
		{values: []string{"missing@example.invalid"}},
		{},
	} {
		query, err := WhereSearchableField(db, keys, "1", "email", test.values...)
		if err != nil {
			t.Fatal(err)
		}
		var found []searchableFieldRecord
		if err := query.Order("id").Find(&found).Error; err != nil || len(found) != test.count {
			t.Fatalf("匹配行数=%d，期待=%d，错误=%v", len(found), test.count, err)
		}
		for _, row := range found {
			if row.WorkspaceID != 1 || row.Email != records[row.ID-1].Email {
				t.Fatal("查询未按指定空间匹配并解密")
			}
		}
	}
	updated := records[2]
	updated.Email = "new@example.invalid"
	if err := WithFieldEncryption(db, box, keys).Model(&updated).Select("Email").Updates(&updated).Error; err != nil {
		t.Fatal(err)
	}
	query, err := WhereSearchableField(db, keys, "1", "email", updated.Email)
	if err != nil {
		t.Fatal(err)
	}
	var found searchableFieldRecord
	if err := query.Take(&found).Error; err != nil || found != updated {
		t.Fatalf("更新后的密文必须可查询并解密: %v", err)
	}
	if err := db.Model(&updated).Update("Email", email).Error; err == nil || !strings.Contains(err.Error(), "必须通过结构体写入") {
		t.Fatal("必须拦截绕过标签的写入")
	}
	// 跨空间搬移密文：不同空间密钥不同，认证必须失败。
	if err := db.Exec("UPDATE searchable_field_records SET email = ? WHERE id = ?", ciphertexts[0], records[3].ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := WithFieldEncryption(db, box, keys).First(&searchableFieldRecord{}, records[3].ID).Error; err == nil {
		t.Fatal("跨空间替换密文必须解密失败")
	}
	// 缺少数据密钥的空间必须拒绝写入。
	if err := WithFieldEncryption(db, box, keys).Create(&searchableFieldRecord{WorkspaceID: 9, Email: email}).Error; err == nil {
		t.Fatal("缺少数据密钥的空间必须拒绝写入")
	}
}

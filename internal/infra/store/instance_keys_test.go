package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// TestInstanceKeyDerivationIsDeterministicAndShared 验证 HKDF 实例数据密钥的
// 共享契约：实例级密钥由主密钥按用途直接派生，不落库；共享同一主密钥的密钥环
// （模拟多个控制面实例）无需数据库协调就得到同一把密钥，EnsureInstanceKey 只是
// 预热缓存，不产生任何写入。
func TestInstanceKeyDerivationIsDeterministicAndShared(t *testing.T) {
	db := openIsolatedStore(t)
	box, first := newTestKeyring(t, db)
	second := NewWorkspaceKeyring(db, box)
	ctx := context.Background()

	ciphertexts := map[string]bool{}
	for _, keyring := range []*WorkspaceKeyring{first, second} {
		if err := keyring.EnsureInstanceKey(ctx, model.InstanceKeyAccounts); err != nil {
			t.Fatal(err)
		}
		cipher, err := keyring.InstanceCipher(ctx, model.InstanceKeyAccounts)
		if err != nil {
			t.Fatal(err)
		}
		encrypted, err := cipher.EncryptField([]byte("person@example.invalid"), "email")
		if err != nil {
			t.Fatal(err)
		}
		ciphertexts[encrypted] = true
	}
	if len(ciphertexts) != 1 {
		t.Fatal("共享同一主密钥的密钥环必须派生出同一把实例数据密钥")
	}

	// 密钥环路径必须与直接调用 security.DeriveInstanceDataKey 完全一致。
	dataKey, err := box.DeriveInstanceDataKey(model.InstanceKeyAccounts)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := security.NewWorkspaceCipher(dataKey)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := first.InstanceCipher(ctx, model.InstanceKeyAccounts)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := direct.EncryptField([]byte("same"), "email")
	right, _ := shared.EncryptField([]byte("same"), "email")
	if left != right {
		t.Fatal("密钥环必须使用主密钥 HKDF 派生的那把实例数据密钥")
	}

	// 派生不依赖数据库：没有 db 句柄的密钥环同样能取到实例密钥。
	nilDB, err := NewWorkspaceKeyring(nil, box).InstanceCipher(ctx, model.InstanceKeyAccounts)
	if err != nil {
		t.Fatalf("实例密钥派生不应依赖数据库: %v", err)
	}
	nilLeft, _ := nilDB.EncryptField([]byte("same"), "email")
	if nilLeft != left {
		t.Fatal("有无数据库句柄必须派生同一把密钥")
	}

	// EnsureInstanceKey 预热缓存，重复调用不换密钥。
	if err := first.EnsureInstanceKey(ctx, model.InstanceKeyAccounts); err != nil {
		t.Fatal(err)
	}
	again, err := first.InstanceCipher(ctx, model.InstanceKeyAccounts)
	if err != nil {
		t.Fatal(err)
	}
	repeated, _ := again.EncryptField([]byte("same"), "email")
	if repeated != left {
		t.Fatal("重复预热不得更换密钥")
	}
}

// TestInstanceKeysAreIndependentAcrossPurposesAndMasterKeys 验证不同用途、不同
// 主密钥派生互相独立；缺主密钥或空用途必须报错。
func TestInstanceKeysAreIndependentAcrossPurposesAndMasterKeys(t *testing.T) {
	db := openIsolatedStore(t)
	_, keys := newTestKeyring(t, db)
	ctx := context.Background()

	if _, err := keys.InstanceCipher(ctx, ""); err == nil {
		t.Fatal("用途为空必须报错")
	}
	if _, err := NewWorkspaceKeyring(db, nil).InstanceCipher(ctx, model.InstanceKeyAccounts); err == nil {
		t.Fatal("缺少主密钥加密器必须报错")
	}

	accounts, err := keys.InstanceCipher(ctx, model.InstanceKeyAccounts)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := keys.InstanceCipher(ctx, "reports")
	if err != nil {
		t.Fatal(err)
	}
	accountLeft, _ := accounts.EncryptField([]byte("same"), "email")
	reportRight, _ := reports.EncryptField([]byte("same"), "email")
	if accountLeft == reportRight {
		t.Fatal("不同用途必须派生不同的数据密钥")
	}

	// 换一把主密钥：同一用途派生出不同的密钥，密文无法互认。
	otherBox, err := security.NewSecretBox("AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	if err != nil {
		t.Fatal(err)
	}
	otherAccounts, err := NewWorkspaceKeyring(db, otherBox).InstanceCipher(ctx, model.InstanceKeyAccounts)
	if err != nil {
		t.Fatal(err)
	}
	otherLeft, _ := otherAccounts.EncryptField([]byte("same"), "email")
	if otherLeft == accountLeft {
		t.Fatal("不同主密钥必须派生不同的实例数据密钥")
	}
}

// newContactStore 建立带实例数据密钥和两个账号（id 1、2）的隔离库。
func newContactStore(t *testing.T) (*gorm.DB, *security.SecretBox, *WorkspaceKeyring) {
	t.Helper()
	db := openIsolatedStore(t)
	box, keys := newTestKeyring(t, db)
	if err := keys.EnsureInstanceKey(context.Background(), model.InstanceKeyAccounts); err != nil {
		t.Fatal(err)
	}
	for _, user := range []model.User{{ID: "1", Username: "alice"}, {ID: "2", Username: "bob"}} {
		user.PasswordHash, user.Status, user.AuthVersion = "unused", model.UserActive, 1
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	return db, box, keys
}

func setContact(db *gorm.DB, box *security.SecretBox, keys *WorkspaceKeyring, id string, fields []string, email, phone string) error {
	contact := model.UserContact{ID: id, Email: email, Phone: phone}
	return WithFieldEncryption(db, box, keys).Model(&contact).Select(fields).Updates(&contact).Error
}

func rawContact(t *testing.T, db *gorm.DB, id string) (email, phone *string) {
	t.Helper()
	var row struct{ Email, Phone *string }
	if err := db.Table("users").Select("email, phone").Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Email, row.Phone
}

func TestUserContactIsEncryptedNullableAndSearchable(t *testing.T) {
	db, box, keys := newContactStore(t)
	const aliceEmail, bobEmail, phone = "alice@example.invalid", "bob@example.invalid", "+8613800138000"

	// 联系方式列初始为 NULL：读出为空串，而且不需要密钥。
	var empty model.UserContact
	if err := db.Take(&empty, "id = ?", "1").Error; err != nil || empty.Email != "" || empty.Phone != "" {
		t.Fatalf("NULL 必须还原为空串且不依赖密钥: %v %+v", err, empty)
	}

	if err := setContact(db, box, keys, "1", []string{"Email", "Phone"}, aliceEmail, phone); err != nil {
		t.Fatal(err)
	}
	email, stored := rawContact(t, db, "1")
	for column, value := range map[string]*string{"email": email, "phone": stored} {
		if value == nil || !strings.HasPrefix(*value, "ENC(v2.") {
			t.Fatalf("%s 必须以 ENC(v2.…) 密文保存: %v", column, value)
		}
		if strings.Contains(*value, "alice") || strings.Contains(*value, "8613800138000") {
			t.Fatalf("%s 的密文不能含明文", column)
		}
	}
	var got model.UserContact
	if err := WithFieldEncryption(db, box, keys).Take(&got, "id = ?", "1").Error; err != nil || got.Email != aliceEmail || got.Phone != phone {
		t.Fatalf("读取必须自动解密: %v %+v", err, got)
	}

	// 同一规范化原值得到同一密文，所以邮箱的唯一约束能判重；错误里不能带出明文。
	err := setContact(db, box, keys, "2", []string{"Email"}, aliceEmail, "")
	var pgError *pgconn.PgError
	if err == nil || !errors.As(err, &pgError) || pgError.ConstraintName != "uk_users_email" || strings.Contains(err.Error(), aliceEmail) {
		t.Fatalf("同一邮箱写到第二个账号必须被 uk_users_email 拒绝: %v", err)
	}
	if err := setContact(db, box, keys, "2", []string{"Email", "Phone"}, bobEmail, phone); err != nil {
		t.Fatalf("手机号不要求唯一: %v", err)
	}

	for _, test := range []struct {
		column string
		values []string
		want   []string
	}{
		{column: "email", values: []string{aliceEmail}, want: []string{"1"}},
		{column: "email", values: []string{aliceEmail, bobEmail, "none@example.invalid"}, want: []string{"1", "2"}},
		{column: "email", values: []string{"none@example.invalid"}},
		{column: "phone", values: []string{phone}, want: []string{"1", "2"}},
	} {
		query, err := WhereInstanceSearchableField(db.Model(&model.UserContact{}), keys, model.InstanceKeyAccounts, test.column, test.values...)
		if err != nil {
			t.Fatal(err)
		}
		var found []model.UserContact
		if err := query.Order("id").Find(&found).Error; err != nil || len(found) != len(test.want) {
			t.Fatalf("%s 匹配 %v: 行数=%d 期待=%d 错误=%v", test.column, test.values, len(found), len(test.want), err)
		}
		for i, row := range found {
			if row.ID != test.want[i] || (test.column == "email" && row.Email == "") || (test.column == "phone" && row.Phone != phone) {
				t.Fatalf("匹配结果或解密不符: %+v", row)
			}
		}
	}

	// 清空写 NULL，不影响另一列；清空不需要密钥。
	if err := setContact(db, box, keys, "1", []string{"Email"}, "", ""); err != nil {
		t.Fatal(err)
	}
	email, stored = rawContact(t, db, "1")
	if email != nil || stored == nil {
		t.Fatalf("清空邮箱必须写 NULL 且手机号不变: email=%v phone=%v", email, stored)
	}
	if err := db.Model(&model.UserContact{ID: "1"}).Select("Phone").Updates(&model.UserContact{ID: "1"}).Error; err != nil {
		t.Fatalf("清空不应依赖密钥: %v", err)
	}
	if _, stored = rawContact(t, db, "1"); stored != nil {
		t.Fatal("没有密钥环时也必须能清空手机号")
	}
}

func TestUserContactWriteFailsClosed(t *testing.T) {
	db, box, keys := newContactStore(t)
	const plaintext = "alice@example.invalid"
	if err := setContact(db, box, keys, "1", []string{"Email"}, plaintext, ""); err != nil {
		t.Fatal(err)
	}
	before, _ := rawContact(t, db, "1")

	// 没有加密上下文的非空写入：不能静默写成 NULL 丢掉旧值，也不能写出明文，必须被格式约束拒绝。
	err := db.Model(&model.UserContact{ID: "1"}).Select("Email").Updates(&model.UserContact{ID: "1", Email: "other@example.invalid"}).Error
	var pgError *pgconn.PgError
	if err == nil || !errors.As(err, &pgError) || pgError.Code != "23514" || strings.Contains(err.Error(), "other@example.invalid") {
		t.Fatalf("缺少加密上下文的写入必须被 CHECK 拒绝且不带明文: %v", err)
	}
	// 主密钥不一致的密钥环读同一行：解密必须失败关闭，不能返回乱码或静默清空。
	otherBox, err := security.NewSecretBox("AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	if err != nil {
		t.Fatal(err)
	}
	var broken model.UserContact
	if err := WithFieldEncryption(db, otherBox, NewWorkspaceKeyring(db, otherBox)).Take(&broken, "id = ?", "1").Error; err == nil {
		t.Fatalf("用错误主密钥读取必须失败关闭: %+v", broken)
	}
	if after, _ := rawContact(t, db, "1"); after == nil || before == nil || *after != *before {
		t.Fatal("读取失败不能改动已有密文")
	}
	// 绕过结构体标签的写法同样被拦截。
	err = db.Model(&model.UserContact{}).Where("id = ?", "1").Update("Email", plaintext).Error
	if err == nil || !strings.Contains(err.Error(), "必须通过结构体写入") {
		t.Fatalf("必须拦截绕过标签的写入: %v", err)
	}
}

package store

import (
	"testing"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 创建空间先插入行、再在同事务回填封装后的数据密钥（封装身份含自增 ID）。
// 零值的 EncryptedDataKey 必须落成 NULL：写入空串会违反 workspaces_encrypted_data_key_check，
// 所有新空间都建不出来。该检查用 DryRun 生成 SQL，不连接数据库，所以不设置
// TEST_DATABASE_URL 的默认 go test 也能发现回归。
func TestWorkspaceInsertDoesNotWriteEmptyDataKey(t *testing.T) {
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 port=1 user=u dbname=d sslmode=disable"}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	result := db.Create(&model.Workspace{Name: "n", Slug: "s", Description: "d", Status: model.ResourceActive, Revision: 1})
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	for _, value := range result.Statement.Vars {
		if text, ok := value.(string); ok && text == "" {
			t.Fatalf("INSERT 绑定了空串参数，会违反 workspaces_encrypted_data_key_check: %s", result.Statement.SQL.String())
		}
	}
}

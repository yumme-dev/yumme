package store

import (
	"context"
	"errors"
	"reflect"

	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

type fieldEncryption struct {
	box  *security.SecretBox
	keys *WorkspaceKeyring
}

type fieldEncryptionKey struct{}

// EncryptedFieldIdentity 由随机加密模型的值接收者实现。身份必须绑定列和资源，缺少身份列时返回空串。
type EncryptedFieldIdentity interface {
	EncryptionIdentity(column string) string
}

// EncryptedFieldWorkspace 由可搜索加密模型的值接收者实现，返回行所属工作空间 ID，
// 缺少归属时返回空串。读取时该列必须先于密文列完成扫描。
type EncryptedFieldWorkspace interface {
	EncryptedFieldWorkspace() string
}

// EncryptedFieldInstance 由不属于任何工作空间的可搜索加密模型（如账号）的值接收者实现，
// 返回实例数据密钥的用途（如 model.InstanceKeyAccounts）。实现了它的模型只用实例数据密钥，
// 不再按工作空间取密钥。
type EncryptedFieldInstance interface {
	EncryptedFieldInstance() string
}

// WithFieldEncryption 注入主密钥加密器与可选的工作空间密钥环，保留原事务和请求上下文。
// keys 仅供 encrypted_siv 可搜索字段使用；只有 encrypted 随机加密字段时可以省略。
func WithFieldEncryption(tx *gorm.DB, box *security.SecretBox, keys ...*WorkspaceKeyring) *gorm.DB {
	var keyring *WorkspaceKeyring
	if len(keys) > 0 {
		keyring = keys[0]
	}
	return tx.WithContext(context.WithValue(tx.Statement.Context, fieldEncryptionKey{}, fieldEncryption{box: box, keys: keyring}))
}

type encryptedSerializer struct {
	searchable bool
	// nullable 用于可空的可搜索列：空串写成 SQL NULL，读到 NULL 还原为空串。
	nullable bool
}

func init() {
	schema.RegisterSerializer("encrypted", encryptedSerializer{})
	schema.RegisterSerializer("encrypted_siv", encryptedSerializer{searchable: true})
	// 可选的联系方式等字段：与 encrypted_siv 相同，但列允许为 NULL，空串即 NULL。
	schema.RegisterSerializer("encrypted_siv_null", encryptedSerializer{searchable: true, nullable: true})
}

// failedValue 是加密失败时交给驱动的值。非空列返回 SQL NULL，由 NOT NULL 约束拒绝写入；
// 可空列写 NULL 会静默丢掉原值，所以返回一个必然违反 ENC 格式 CHECK 的占位串，让数据库拒绝。
func (s encryptedSerializer) failedValue() any {
	if s.nullable {
		return "ENC(invalid)"
	}
	return nil
}

// searchableCipher 按模型声明的密钥归属取字段加密器：实现了 EncryptedFieldInstance 的模型用
// 实例数据密钥，否则按 EncryptedFieldWorkspace 返回的工作空间取密钥。
func searchableCipher(ctx context.Context, cfg fieldEncryption, record reflect.Value) (*security.WorkspaceCipher, error) {
	if cfg.keys == nil {
		return nil, errors.New("缺少工作空间密钥环或模型空间身份")
	}
	if instance, ok := record.Interface().(EncryptedFieldInstance); ok {
		purpose := instance.EncryptedFieldInstance()
		if purpose == "" {
			return nil, errors.New("缺少可搜索字段的实例密钥用途")
		}
		return cfg.keys.InstanceCipher(ctx, purpose)
	}
	owner, _ := record.Interface().(EncryptedFieldWorkspace)
	if owner == nil {
		return nil, errors.New("缺少工作空间密钥环或模型空间身份")
	}
	workspaceID := owner.EncryptedFieldWorkspace()
	if workspaceID == "" {
		return nil, errors.New("缺少可搜索字段的工作空间身份")
	}
	return cfg.keys.Cipher(ctx, workspaceID)
}

// fieldContext 解析当前记录的加密上下文：随机加密返回主密钥加密器与资源身份，
// 可搜索加密返回工作空间字段加密器。
func (s encryptedSerializer) fieldContext(ctx context.Context, field *schema.Field, record reflect.Value) (*security.SecretBox, *security.WorkspaceCipher, string, error) {
	cfg, _ := ctx.Value(fieldEncryptionKey{}).(fieldEncryption)
	if !record.CanInterface() {
		return nil, nil, "", errors.New("缺少加密字段的模型记录")
	}
	if s.searchable {
		cipher, err := searchableCipher(ctx, cfg, record)
		if err != nil {
			return nil, nil, "", err
		}
		return nil, cipher, "", nil
	}
	owner, _ := record.Interface().(EncryptedFieldIdentity)
	if cfg.box == nil || owner == nil {
		return nil, nil, "", errors.New("缺少字段加密器或模型身份")
	}
	identity := owner.EncryptionIdentity(field.DBName)
	if identity == "" {
		return nil, nil, "", errors.New("缺少加密字段的资源身份")
	}
	return cfg.box, nil, identity, nil
}

func (s encryptedSerializer) Value(ctx context.Context, field *schema.Field, record reflect.Value, value any) (any, error) {
	var plain []byte
	switch v := value.(type) {
	case string:
		plain = []byte(v)
	case []byte:
		plain = v
	default:
		return s.failedValue(), nil
	}
	// 可空列的空值直接写 NULL，不需要密钥，也就不会因为取不到密钥而拒绝清空。
	if s.nullable && len(plain) == 0 {
		return nil, nil
	}
	box, cipher, identity, err := s.fieldContext(ctx, field, record)
	if err != nil {
		// 驱动包装 Valuer 错误时会打印原始参数，所以不返回 error，改由约束拒绝写入。
		return s.failedValue(), nil
	}
	var encoded string
	if s.searchable {
		encoded, err = cipher.EncryptField(plain, field.DBName)
	} else {
		encoded, err = box.EncryptField(plain, identity)
	}
	if err != nil {
		return s.failedValue(), nil
	}
	return encoded, nil
}

// guardEncryptedFieldWrite 拦截绕过加密模型标签的写法。
func guardEncryptedFieldWrite(tx *gorm.DB) {
	model := tx.Statement.Schema
	dest := reflect.Indirect(reflect.ValueOf(tx.Statement.Dest))
	if model == nil || !dest.IsValid() {
		return
	}
	if dest.Kind() == reflect.Struct {
		if dest.Type() == model.ModelType {
			return
		}
		for _, field := range model.Fields {
			if _, encrypted := field.Serializer.(encryptedSerializer); encrypted {
				_ = tx.AddError(errors.New("加密模型的写入必须使用同一模型类型"))
				return
			}
		}
		return
	}
	check := func(values map[string]any) {
		for column := range values {
			if field := model.LookUpField(column); field != nil {
				if _, encrypted := field.Serializer.(encryptedSerializer); encrypted {
					_ = tx.AddError(errors.New("加密字段必须通过结构体写入"))
					return
				}
			}
		}
	}
	switch values := dest.Interface().(type) {
	case map[string]any:
		check(values)
	case []map[string]any:
		for _, row := range values {
			check(row)
			if tx.Error != nil {
				return
			}
		}
	}
}

func (s encryptedSerializer) Scan(ctx context.Context, field *schema.Field, record reflect.Value, dbValue any) error {
	if dbValue == nil && s.nullable {
		// NULL 还原为空值，不需要密钥。
		return setPlainValue(ctx, field, record, nil)
	}
	box, cipher, identity, err := s.fieldContext(ctx, field, record)
	if err != nil {
		return err
	}
	var encoded string
	switch value := dbValue.(type) {
	case string:
		encoded = value
	case []byte:
		encoded = string(value)
	default:
		return errors.New("加密字段数据库类型须为非空 TEXT")
	}
	var plain []byte
	if s.searchable {
		plain, err = cipher.DecryptField(encoded, field.DBName)
	} else {
		plain, err = box.DecryptField(encoded, identity)
	}
	if err != nil {
		return err
	}
	return setPlainValue(ctx, field, record, plain)
}

// setPlainValue 把解密后的原值写回模型字段；plain 为 nil 表示空值（可空列读到 NULL）。
func setPlainValue(ctx context.Context, field *schema.Field, record reflect.Value, plain []byte) error {
	value := field.ReflectValueOf(ctx, record)
	switch value.Type() {
	case reflect.TypeFor[string]():
		value.SetString(string(plain))
	case reflect.TypeFor[[]byte]():
		value.SetBytes(plain)
	default:
		return errors.New("加密字段须为 string 或 []byte")
	}
	return nil
}

// WhereSearchableField 用工作空间密钥添加同一加密列的等值查询，并为结果模型注入解密上下文。
// 调用方仍须应用业务权限条件。
func WhereSearchableField(tx *gorm.DB, keys *WorkspaceKeyring, workspaceID, column string, plaintexts ...string) (*gorm.DB, error) {
	if keys == nil || workspaceID == "" || column == "" {
		return nil, errors.New("缺少工作空间密钥环、空间身份或列名")
	}
	cipher, err := keys.Cipher(tx.Statement.Context, workspaceID)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(plaintexts))
	for i, plaintext := range plaintexts {
		value, err := cipher.EncryptField([]byte(plaintext), column)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	return WithFieldEncryption(tx, keys.Box(), keys).Where(clause.IN{Column: clause.Column{Name: column}, Values: values}), nil
}

// WhereInstanceSearchableField 用实例数据密钥添加同一加密列的等值查询，并为结果模型注入解密上下文，
// 供不属于任何工作空间的模型（如账号）使用。写入与查询须使用相同的规范化规则，调用方仍须应用业务权限条件。
func WhereInstanceSearchableField(tx *gorm.DB, keys *WorkspaceKeyring, purpose, column string, plaintexts ...string) (*gorm.DB, error) {
	if keys == nil || purpose == "" || column == "" {
		return nil, errors.New("缺少密钥环、实例密钥用途或列名")
	}
	cipher, err := keys.InstanceCipher(tx.Statement.Context, purpose)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(plaintexts))
	for i, plaintext := range plaintexts {
		value, err := cipher.EncryptField([]byte(plaintext), column)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	return WithFieldEncryption(tx, keys.Box(), keys).Where(clause.IN{Column: clause.Column{Name: column}, Values: values}), nil
}

// EncryptedFieldIndex 绑定等值查询索引列，索引值由工作空间数据密钥派生的 HMAC 生成。
type EncryptedFieldIndex struct {
	cipher *security.WorkspaceCipher
	column clause.Column
}

func NewEncryptedFieldIndex(cipher *security.WorkspaceCipher, column string) EncryptedFieldIndex {
	return EncryptedFieldIndex{cipher: cipher, column: clause.Column{Name: column}}
}

// Value 生成独立的索引列值。索引和原值应在同一条写入语句中更新。
func (i EncryptedFieldIndex) Value(plaintext string) (string, error) {
	if i.column.Name == "" {
		return "", errors.New("缺少加密字段索引列")
	}
	return i.cipher.FieldIndex(i.column.Name, plaintext)
}

// Where 对一个或多个明文做等值匹配。调用方仍须应用查询的业务权限条件。
func (i EncryptedFieldIndex) Where(tx *gorm.DB, plaintexts ...string) (*gorm.DB, error) {
	values := make([]any, len(plaintexts))
	for n, plaintext := range plaintexts {
		value, err := i.Value(plaintext)
		if err != nil {
			return nil, err
		}
		values[n] = value
	}
	return tx.Where(clause.IN{Column: i.column, Values: values}), nil
}

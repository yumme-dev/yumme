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
	keys *InstanceKeyring
}

type fieldEncryptionKey struct{}

// EncryptedFieldIdentity 由随机加密模型的值接收者实现。身份必须绑定列和资源，缺少身份列时返回空串。
type EncryptedFieldIdentity interface {
	EncryptionIdentity(column string) string
}

// EncryptedFieldInstance 由不属于任何工作空间的可搜索加密模型（如账号）的值接收者实现，
// 返回实例数据密钥的用途（如 model.InstanceKeyAccounts）。实现了它的模型只用实例数据密钥，
// 不再按工作空间取密钥。
type EncryptedFieldInstance interface {
	EncryptedFieldInstance() string
}

// WithFieldEncryption preserves the transaction and attaches the master key box.
// Searchable fields also require the instance keyring.
func WithFieldEncryption(tx *gorm.DB, box *security.SecretBox, keys ...*InstanceKeyring) *gorm.DB {
	var keyring *InstanceKeyring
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
	// Optional contact fields: same as encrypted_siv, but the column allows NULL,
	// and the empty string is written as NULL.
	schema.RegisterSerializer("encrypted_siv_null", encryptedSerializer{searchable: true, nullable: true})
	// Optional random-encryption columns (e.g. shared variable secrets): pointer
	// fields distinguish SQL NULL from a sensitive empty value, so a non-nil
	// pointer (even *new(string)) always encrypts and needs the key context.
	schema.RegisterSerializer("encrypted_null", encryptedSerializer{nullable: true})
}

// failedValue 是加密失败时交给驱动的值。非空列返回 SQL NULL，由 NOT NULL 约束拒绝写入；
// 可空列写 NULL 会静默丢掉原值，所以返回一个必然违反 ENC 格式 CHECK 的占位串，让数据库拒绝。
func (s encryptedSerializer) failedValue() any {
	if s.nullable {
		return "ENC(invalid)"
	}
	return nil
}

func searchableCipher(ctx context.Context, cfg fieldEncryption, record reflect.Value) (*security.FieldCipher, error) {
	if cfg.keys == nil {
		return nil, errors.New("缺少实例密钥环")
	}
	if instance, ok := record.Interface().(EncryptedFieldInstance); ok {
		purpose := instance.EncryptedFieldInstance()
		if purpose == "" {
			return nil, errors.New("缺少可搜索字段的实例密钥用途")
		}
		return cfg.keys.InstanceCipher(ctx, purpose)
	}
	return nil, errors.New("缺少实例密钥用途")
}

// fieldContext resolves the encryption context for the current record: random
// encryption uses the master key box and resource identity; searchable columns
// use a purpose-specific field cipher.
func (s encryptedSerializer) fieldContext(ctx context.Context, field *schema.Field, record reflect.Value) (*security.SecretBox, *security.FieldCipher, string, error) {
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
	pointer := false
	switch v := value.(type) {
	case string:
		plain = []byte(v)
	case []byte:
		plain = v
	case *string:
		pointer = true
		if v == nil {
			// A nil pointer maps to SQL NULL without key context, so clearing the
			// value never fails just because the key is unavailable.
			return nil, nil
		}
		plain = []byte(*v)
	case *[]byte:
		pointer = true
		if v == nil {
			return nil, nil
		}
		plain = *v
	default:
		return s.failedValue(), nil
	}
	// Nullable non-pointer columns keep mapping the empty value to SQL NULL. Pointer
	// columns distinguish NULL from a sensitive empty value: a non-nil pointer (even
	// to "") always encrypts, so the two states stay reversible on the database side.
	if s.nullable && !pointer && len(plain) == 0 {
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
		// NULL restores the empty value (nil pointer or empty string) without a key.
		return setPlainValue(ctx, field, record, true, nil)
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
	// An empty plaintext decrypts to a nil slice; the null flag stays false so
	// pointer fields keep a non-nil pointer to the empty value.
	return setPlainValue(ctx, field, record, false, plain)
}

// setPlainValue writes the decrypted plaintext back to the model field. null
// marks the SQL NULL state of a nullable column: pointer fields restore a nil
// pointer, plain string/[]byte fields restore their empty value.
func setPlainValue(ctx context.Context, field *schema.Field, record reflect.Value, null bool, plain []byte) error {
	value := field.ReflectValueOf(ctx, record)
	switch value.Type() {
	case reflect.TypeFor[string]():
		value.SetString(string(plain))
	case reflect.TypeFor[[]byte]():
		value.SetBytes(plain)
	case reflect.TypeFor[*string]():
		if null {
			value.SetZero()
		} else {
			decoded := string(plain)
			value.Set(reflect.ValueOf(&decoded))
		}
	case reflect.TypeFor[*[]byte]():
		if null {
			value.SetZero()
		} else {
			decoded := make([]byte, len(plain))
			copy(decoded, plain)
			value.Set(reflect.ValueOf(&decoded))
		}
	default:
		return errors.New("encrypted fields must be string, []byte, or the matching pointer type")
	}
	return nil
}

// WhereInstanceSearchableField 用实例数据密钥添加同一加密列的等值查询，并为结果模型注入解密上下文，
// 供不属于任何工作空间的模型（如账号）使用。写入与查询须使用相同的规范化规则，调用方仍须应用业务权限条件。
func WhereInstanceSearchableField(tx *gorm.DB, keys *InstanceKeyring, purpose, column string, plaintexts ...string) (*gorm.DB, error) {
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

// EncryptedFieldIndex binds an equality lookup to its column and instance cipher.
type EncryptedFieldIndex struct {
	cipher *security.FieldCipher
	column clause.Column
}

func NewEncryptedFieldIndex(cipher *security.FieldCipher, column string) EncryptedFieldIndex {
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

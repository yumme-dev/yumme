package identity

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// ErrContactsDisabled 表示服务没有注入联系方式加密所需的密钥环。联系方式不会以明文落库，
// 所以缺少密钥环时拒绝读写，而不是降级。
var ErrContactsDisabled = errors.New("联系方式加密未启用")

const maxEmailLength = 254

// 手机号规范化为 E.164：加号、国家码和号码共 7 至 15 位数字，不含分隔符。
var phonePattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// ContactInput 是联系方式的更新输入。nil 表示保持不变，指向空串表示清除。
type ContactInput struct {
	Email *string
	Phone *string
}

// ContactView 是联系方式的明文视图，只在授权通过的请求内短暂存在，不进入日志与审计。
type ContactView struct {
	Email string
	Phone string
}

// EnableContacts 注入联系方式加密所需的密钥环。邮箱和手机号用实例数据密钥（用途 accounts）
// 加密，该密钥须已由 keys.EnsureInstanceKey 创建。
func (s *Service) EnableContacts(keys *store.WorkspaceKeyring) { s.keys = keys }

// normalizeEmail 去掉首尾空白并转小写，空串表示清除。写入与等值查询必须使用同一规范化，
// 否则同一个邮箱会产生不同密文，唯一约束和等值匹配都会失效。
func normalizeEmail(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	address, err := mail.ParseAddress(value)
	if len(value) > maxEmailLength || err != nil || address.Name != "" || address.Address != value {
		return "", fmt.Errorf("%w: 邮箱格式无效，最长 %d 字节", authorization.ErrInvalid, maxEmailLength)
	}
	return value, nil
}

// normalizePhone 去掉空格、连字符、括号和点后要求 E.164 国际格式，空串表示清除。
func normalizePhone(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	invalid := fmt.Errorf("%w: 手机号需使用国际格式，如 +8613800138000", authorization.ErrInvalid)
	var normalized strings.Builder
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
			normalized.WriteRune(r)
		case r == '+' && normalized.Len() == 0:
			normalized.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
			// 常见的书写分隔符，规范化时忽略。
		default:
			return "", invalid
		}
	}
	if !phonePattern.MatchString(normalized.String()) {
		return "", invalid
	}
	return normalized.String(), nil
}

// contactConflict 把邮箱唯一约束冲突转换成业务冲突，其余错误原样返回。
func contactConflict(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" && pgError.ConstraintName == "uk_users_email" {
		return fmt.Errorf("%w: 该邮箱已被其他账号使用", authorization.ErrConflict)
	}
	return err
}

// SetContact 更新当前登录账号自己的联系方式。只接受会话身份，访问令牌与 OAuth 令牌不能读写个人信息。
// 原值规范化后用实例数据密钥加密保存，审计只记录发生了更新，不记录内容。
func (s *Service) SetContact(ctx context.Context, supplied authorization.Principal, input ContactInput) error {
	if s.keys == nil {
		return ErrContactsDisabled
	}
	if supplied.IsBearer() {
		return authorization.ErrDenied
	}
	var contact model.UserContact
	var selected []string
	if input.Email != nil {
		email, err := normalizeEmail(*input.Email)
		if err != nil {
			return err
		}
		contact.Email = email
		selected = append(selected, "Email")
	}
	if input.Phone != nil {
		phone, err := normalizePhone(*input.Phone)
		if err != nil {
			return err
		}
		contact.Phone = phone
		selected = append(selected, "Phone")
	}
	if len(selected) == 0 {
		return fmt.Errorf("%w: 至少提供邮箱或手机号之一", authorization.ErrInvalid)
	}
	return s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		contact.ID = p.UserID
		result := store.WithFieldEncryption(tx, s.keys.Box(), s.keys).Model(&contact).Select(selected).Updates(&contact)
		if result.Error != nil {
			return contactConflict(result.Error)
		}
		if result.RowsAffected != 1 {
			return authorization.ErrNotFound
		}
		return audit.Record(tx, p.UserID, "account.contact.update", "user", p.UserID, nil, nil)
	})
}

// GetContact 读取当前登录账号自己的联系方式，未设置的项返回空串。只接受会话身份。
func (s *Service) GetContact(ctx context.Context, supplied authorization.Principal) (ContactView, error) {
	if s.keys == nil {
		return ContactView{}, ErrContactsDisabled
	}
	if supplied.IsBearer() {
		return ContactView{}, authorization.ErrDenied
	}
	var result ContactView
	err := s.Access.Do(ctx, supplied, false, func(tx *gorm.DB, p authorization.Principal) error {
		var contact model.UserContact
		if err := store.WithFieldEncryption(tx, s.keys.Box(), s.keys).Take(&contact, "id = ?", p.UserID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		result = ContactView{Email: contact.Email, Phone: contact.Phone}
		return nil
	})
	return result, err
}

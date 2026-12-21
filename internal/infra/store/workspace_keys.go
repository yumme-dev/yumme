package store

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// WorkspaceKeyring 按工作空间加载数据密钥并缓存派生的字段加密器。
// 数据密钥保存在 workspaces 行内（主密钥封装密文），只在创建空间的事务中
// 写入、之后不再更新，因此读取走独立连接池，避免在 GORM 序列化器回调内
// 重入当前事务；缓存仅存进程内存，重启后按需重载。删除空间行即销毁密钥。
//
// 不属于任何工作空间的数据（如账号联系方式）使用实例级数据密钥：每个用途
// 由主密钥经 HKDF 直接派生，不落库，同一主密钥与用途永远得到同一把密钥。
type WorkspaceKeyring struct {
	db            *gorm.DB
	box           *security.SecretBox
	mu            sync.RWMutex
	cache         map[string]*security.WorkspaceCipher
	instanceCache map[string]*security.WorkspaceCipher
}

// NewWorkspaceKeyring 用主密钥加密器构造密钥环。
func NewWorkspaceKeyring(db *gorm.DB, box *security.SecretBox) *WorkspaceKeyring {
	return &WorkspaceKeyring{db: db, box: box, cache: make(map[string]*security.WorkspaceCipher), instanceCache: make(map[string]*security.WorkspaceCipher)}
}

// InstanceCipher 返回实例级数据密钥对应的字段加密器。实例级密钥由主密钥按
// 用途经 HKDF 直接派生，不查询数据库、不落库；同一主密钥与用途总是得到同一
// 把密钥，进程重启后可直接重新派生。派生失败必须报错，不能回退到其他密钥。
func (k *WorkspaceKeyring) InstanceCipher(_ context.Context, purpose string) (*security.WorkspaceCipher, error) {
	if k == nil || k.box == nil || purpose == "" {
		return nil, errors.New("密钥环配置或实例数据密钥用途无效")
	}
	k.mu.RLock()
	cipher, ok := k.instanceCache[purpose]
	k.mu.RUnlock()
	if ok {
		return cipher, nil
	}
	dataKey, err := k.box.DeriveInstanceDataKey(purpose)
	if err != nil {
		return nil, errors.New("实例数据密钥派生失败：主密钥无效或用途为空")
	}
	cipher, err = security.NewWorkspaceCipher(dataKey)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.instanceCache[purpose] = cipher
	k.mu.Unlock()
	return cipher, nil
}

// EnsureInstanceKey 预热某个用途的实例级密钥缓存。密钥由 HKDF 按需派生，
// 没有数据库写入；保留该入口只是让启动流程不必关心缓存细节。派生失败必须报错。
func (k *WorkspaceKeyring) EnsureInstanceKey(ctx context.Context, purpose string) error {
	_, err := k.InstanceCipher(ctx, purpose)
	return err
}

// Box 返回持有主密钥的加密器，供查询等场景注入解密上下文。
func (k *WorkspaceKeyring) Box() *security.SecretBox { return k.box }

// Prime 把建空间事务内生成的字段加密器写入缓存，使同进程的后续写入立即可用。
// 其他控制面实例在下一次字段读写时按需从数据库加载，不要求额外同步。
func (k *WorkspaceKeyring) Prime(workspaceID string, cipher *security.WorkspaceCipher) {
	if k == nil || workspaceID == "" || cipher == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.cache[workspaceID] = cipher
}

// Cipher 返回工作空间的字段加密器；空间缺失、密钥为空或解封失败必须报错，
// 不能回退到其他密钥。
func (k *WorkspaceKeyring) Cipher(ctx context.Context, workspaceID string) (*security.WorkspaceCipher, error) {
	if k == nil || k.db == nil || k.box == nil || workspaceID == "" {
		return nil, errors.New("工作空间密钥环配置或空间身份无效")
	}
	k.mu.RLock()
	cipher, ok := k.cache[workspaceID]
	k.mu.RUnlock()
	if ok {
		return cipher, nil
	}
	var row struct {
		EncryptedDataKey *string
	}
	if err := k.db.WithContext(ctx).Model(&model.Workspace{}).Select("encrypted_data_key").Where("id = ?", workspaceID).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("工作空间 %s 不存在", workspaceID)
		}
		return nil, err
	}
	if row.EncryptedDataKey == nil || *row.EncryptedDataKey == "" {
		return nil, fmt.Errorf("工作空间 %s 缺少数据密钥", workspaceID)
	}
	dataKey, err := k.box.UnwrapWorkspaceDataKey(workspaceID, *row.EncryptedDataKey)
	if err != nil {
		return nil, fmt.Errorf("工作空间 %s 数据密钥解封失败: %w", workspaceID, err)
	}
	cipher, err = security.NewWorkspaceCipher(dataKey)
	if err != nil {
		return nil, err
	}
	k.Prime(workspaceID, cipher)
	return cipher, nil
}

// NewWorkspaceDataKey 生成工作空间数据密钥：返回按空间身份封装的密文与可立即
// 使用的字段加密器。调用方在创建空间的同一事务内把密文写入 workspaces 行。
func NewWorkspaceDataKey(box *security.SecretBox, workspaceID string) (string, *security.WorkspaceCipher, error) {
	if box == nil || workspaceID == "" {
		return "", nil, errors.New("缺少数据密钥的主密钥加密器或空间身份")
	}
	dataKey, err := security.GenerateWorkspaceDataKey()
	if err != nil {
		return "", nil, err
	}
	wrapped, err := box.WrapWorkspaceDataKey(workspaceID, dataKey)
	if err != nil {
		return "", nil, err
	}
	cipher, err := security.NewWorkspaceCipher(dataKey)
	if err != nil {
		return "", nil, err
	}
	return wrapped, cipher, nil
}

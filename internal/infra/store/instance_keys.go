package store

import (
	"context"
	"errors"
	"sync"

	"github.com/yumme-dev/yumme/internal/lib/security"
)

// InstanceKeyring caches only purpose-specific, derived instance keys.
type InstanceKeyring struct {
	box           *security.SecretBox
	mu            sync.RWMutex
	instanceCache map[string]*security.FieldCipher
}

// NewInstanceKeyring creates a cache backed by the master key.
func NewInstanceKeyring(box *security.SecretBox) *InstanceKeyring {
	return &InstanceKeyring{box: box, instanceCache: make(map[string]*security.FieldCipher)}
}

// InstanceCipher derives the key for this purpose on demand without database access.
func (k *InstanceKeyring) InstanceCipher(_ context.Context, purpose string) (*security.FieldCipher, error) {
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
	defer clear(dataKey)
	cipher, err = security.NewFieldCipher(dataKey)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.instanceCache[purpose] = cipher
	k.mu.Unlock()
	return cipher, nil
}

// EnsureInstanceKey warms the cache and reports derivation failures at startup.
func (k *InstanceKeyring) EnsureInstanceKey(ctx context.Context, purpose string) error {
	_, err := k.InstanceCipher(ctx, purpose)
	return err
}

// Box returns the master key box for field encryption.
func (k *InstanceKeyring) Box() *security.SecretBox { return k.box }

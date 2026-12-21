package buildsecret

import (
	"sort"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Resolve 由新构建受理事务调用，先完成用户BuildWrite与所有资源归属授权。
// SHARE 行锁与停用/替换的UPDATE锁串行，禁用先提交时不得冻结为新构建输入。
// The single-table baseline keeps one current value per secret, so every
// resolved Ref freezes that row; refs must be unique and belong to (ws, app).
func (s *Service) Resolve(tx *gorm.DB, space, app string, requested []Ref) ([]Ref, error) {
	if len(requested) > 32 {
		return nil, authorization.ErrInvalid
	}
	ordered := append([]Ref(nil), requested...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].SecretID < ordered[j].SecretID })
	result := make([]Ref, 0, len(ordered))
	seen := make(map[string]bool, len(ordered))
	for _, ref := range ordered {
		if ref.SecretID == "" || seen[ref.SecretID] {
			return nil, authorization.ErrInvalid
		}
		seen[ref.SecretID] = true
		var secret secretRecord
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&secret, "workspace_id = ? AND application_id = ? AND id = ? AND status = 'ACTIVE'", space, app, ref.SecretID).Error; err != nil {
			return nil, mapError(err)
		}
		if ref.Name != "" && ref.Name != secret.Name {
			return nil, authorization.ErrInvalid
		}
		result = append(result, Ref{SecretID: secret.ID, Name: secret.Name})
	}
	return result, nil
}

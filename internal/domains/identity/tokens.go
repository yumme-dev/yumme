package identity

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

func (s *Service) CreateToken(ctx context.Context, supplied authorization.Principal, input CreateTokenInput) (NewToken, error) {
	if supplied.IsBearer() {
		return NewToken{}, authorization.ErrDenied
	}
	input.Name = strings.TrimSpace(input.Name)
	if len(input.Name) == 0 || len(input.Name) > 100 {
		return NewToken{}, authorization.ErrInvalid
	}
	rawScopes := input.Scopes
	if len(rawScopes) == 0 {
		rawScopes = authscope.DefaultReadOnlyScopes()
	}
	canonicalScopes, err := authscope.Canonicalize(rawScopes)
	if err != nil {
		return NewToken{}, fmt.Errorf("%w: %v", authorization.ErrInvalid, err)
	}
	now := time.Now().UTC()
	if input.ExpiresAt.IsZero() {
		input.ExpiresAt = now.Add(30 * 24 * time.Hour)
	}
	if !input.ExpiresAt.After(now) || input.ExpiresAt.After(now.Add(90*24*time.Hour)) {
		return NewToken{}, fmt.Errorf("%w: 凭证有效期最长90天", authorization.ErrInvalid)
	}
	plain, err := security.NewToken("ym_pat_")
	if err != nil {
		return NewToken{}, err
	}
	var token model.AccessToken
	err = s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if !p.InstanceAdmin && authscope.HasPlatformScope(canonicalScopes) {
			return authorization.ErrDenied
		}
		token = model.AccessToken{UserID: p.UserID, Name: input.Name, TokenHash: security.Digest(plain), AuthVersion: p.AuthVersion, Scopes: canonicalScopes, ExpiresAt: input.ExpiresAt}
		if err := tx.Create(&token).Error; err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, p.UserID, "account.token.create", "access_token", token.ID, nil, nil, map[string]any{"scopes": token.Scopes})
	})
	if err != nil {
		return NewToken{}, err
	}
	return NewToken{Plaintext: plain, Token: tokenView(token)}, nil
}

func tokenView(token model.AccessToken) TokenView {
	return TokenView{ID: token.ID, Name: token.Name, Scopes: slices.Clone(token.Scopes), ExpiresAt: token.ExpiresAt, CreatedAt: token.CreatedAt, RevokedAt: token.RevokedAt, LastUsedAt: token.LastUsedAt}
}

func (s *Service) ListTokens(ctx context.Context, supplied authorization.Principal) ([]TokenView, error) {
	result := make([]TokenView, 0)
	err := s.Access.Do(ctx, supplied, false, func(tx *gorm.DB, p authorization.Principal) error {
		if p.IsBearer() {
			return authorization.ErrDenied
		}
		var tokens []model.AccessToken
		if err := tx.Where("user_id = ?", p.UserID).Order("created_at DESC").Limit(1000).Find(&tokens).Error; err != nil {
			return err
		}
		for _, token := range tokens {
			result = append(result, tokenView(token))
		}
		return nil
	})
	return result, err
}

func (s *Service) RevokeToken(ctx context.Context, supplied authorization.Principal, tokenID string) error {
	return s.Access.Do(ctx, supplied, true, func(tx *gorm.DB, p authorization.Principal) error {
		if p.IsBearer() {
			return authorization.ErrDenied
		}
		// 即使是全局管理员，也不能撤销或查看其他用户拥有的凭证。
		var token model.AccessToken
		if err := tx.First(&token, "id = ? AND user_id = ?", tokenID, p.UserID).Error; err != nil {
			return authorization.ErrNotFound
		}
		if token.RevokedAt != nil {
			return nil
		}
		if err := tx.Model(&token).Update("revoked_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		return audit.Record(tx, p.UserID, "account.token.revoke", "access_token", token.ID, nil, nil)
	})
}

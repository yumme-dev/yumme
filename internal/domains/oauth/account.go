package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
)

// cimdClientRetention is the retention period for CIMD unverified publisher
// clients that never established an authorization: consent flows finish within
// minutes, so rows still ungranted past this window are residue of anonymous
// authorize attempts and get converged by the cleanup loop.
const cimdClientRetention = 24 * time.Hour

type Connection struct {
	AllowWrite bool      `json:"allowWrite"`
	ID         string    `json:"id"`
	ClientID   string    `json:"clientId"`
	Resource   string    `json:"resource"`
	Scopes     []string  `json:"scopes"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Revoked    bool      `json:"revoked"`
}

type connectionRecord struct {
	Grant          grantRecord `gorm:"embedded"`
	ClientProtocol string      `gorm:"column:client_protocol_id"`
}

func (s *Service) ListConnections(ctx context.Context, p authorization.Principal) ([]Connection, error) {
	result := []Connection{}
	if p.IsBearer() {
		return nil, authorization.ErrDenied
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		var grants []connectionRecord
		if err := tx.Table("oauth_grants AS g").Select("g.*, c.client_id AS client_protocol_id").Joins("JOIN oauth_clients c ON c.id = g.oauth_client_id").Where("g.user_id = ?", current.UserID).Order("g.created_at DESC, g.id").Limit(100).Find(&grants).Error; err != nil {
			return err
		}
		for _, row := range grants {
			value := row.Grant
			result = append(result, Connection{AllowWrite: value.AllowWrite, ID: strconv.FormatInt(value.ID, 10), ClientID: row.ClientProtocol, Resource: value.Resource, Scopes: value.Scopes, CreatedAt: value.CreatedAt, ExpiresAt: value.ExpiresAt, Revoked: value.RevokedAt != nil})
		}
		return nil
	})
	return result, err
}
func (s *Service) RevokeConnection(ctx context.Context, p authorization.Principal, id string) error {
	if p.IsBearer() {
		return authorization.ErrDenied
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		grantID := parseResourceID(id)
		if grantID == 0 {
			return authorization.ErrNotFound
		}
		var grant grantRecord
		if err := tx.First(&grant, "id = ? AND user_id = ?", grantID, current.UserID).Error; err != nil {
			return authorization.ErrNotFound
		}
		now := time.Now().UTC()
		if err := tx.Model(&grant).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&protocolRecord{}).Where("grant_id = ?", grantID).Update("active", false).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "account.oauth.revoke", "oauth_grant", id, nil, nil)
	})
}
func (s *Service) SetClientActive(ctx context.Context, p authorization.Principal, id string, active bool) error {
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var client clientRecord
		if err := tx.First(&client, "client_id = ?", id).Error; err != nil {
			return authorization.ErrNotFound
		}
		if err := tx.Model(&client).Update("active", active).Error; err != nil {
			return err
		}
		if !active {
			now := time.Now().UTC()
			if err := tx.Model(&grantRecord{}).Where("oauth_client_id = ? AND revoked_at IS NULL", client.ID).Update("revoked_at", now).Error; err != nil {
				return err
			}
			if err := tx.Model(&protocolRecord{}).Where("grant_id IN (SELECT id FROM oauth_grants WHERE oauth_client_id = ?)", client.ID).Update("active", false).Error; err != nil {
				return err
			}
		}
		return audit.Record(tx, current.UserID, "instance.oauth.client.status", "oauth_client", id, nil, nil)
	})
}

func (s *Service) Metadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"issuer": s.base, "authorization_endpoint": s.base + "/oauth/authorize", "token_endpoint": s.base + "/oauth/token", "revocation_endpoint": s.base + "/oauth/revoke", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{authorization.OAuthAccessScope, OfflineAccess}, "authorization_response_iss_parameter_supported": true, "client_id_metadata_document_supported": true})
}
func (s *Service) ProtectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"resource": s.base + "/mcp", "authorization_servers": []string{s.base}, "scopes_supported": []string{authorization.OAuthAccessScope, OfflineAccess}, "bearer_methods_supported": []string{"header"}})
}
func (s *Service) WWWAuthenticate() string {
	return fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, s.base)
}

// CleanupExpiredRequests converges the remaining PG-side ephemeral residue of
// the anonymous authorize path: CIMD unverified publisher clients that never
// established an authorization (see cimdClientRetention) and expired or
// consumed oauth_sessions rows (PruneExpiredSessions). Consent requests and
// OIDC login states live in Redis with fixed TTLs and need no cleanup here.
// Deletes of expired rows never affect in-flight flows; consumption is
// protected by atomic single-use consume plus ConsumedAt-style expiry inside
// the payloads. Called by the control plane background cleanup loop.
func (s *Service) CleanupExpiredRequests(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 1000 {
		return 0, authorization.ErrInvalid
	}
	db := s.db.WithContext(ctx)
	// Expiry comparison uses the database clock (store.NowPlusSeconds dual
	// dialect wrapper); only rows still active are converged (disabling is an
	// admin decision, deletion would resurrect CIMD clients via re-registration),
	// and only without any oauth_grants reference, avoiding dangling grants.
	ungranted := db.Model(&clientRecord{}).Select("id").
		Where("source = ?", clientSourceCIMD).
		Where("active = TRUE").
		Where("created_at < ?", store.NowPlusSeconds(db, -int(cimdClientRetention.Seconds()))).
		Where("id NOT IN (?)", db.Model(&grantRecord{}).Select("oauth_client_id")).
		Order("created_at, id").Limit(limit)
	result := db.Where("id IN (?)", ungranted).Delete(&clientRecord{})
	removed := result.RowsAffected
	if result.Error != nil {
		return removed, result.Error
	}
	pruned, err := s.PruneExpiredSessions(ctx, time.Now().UTC())
	return removed + pruned, err
}

// Package oauth embeds the Fosite protocol handlers and persistence into the
// control plane instead of adding a separate identity process.
package oauth

import (
	"strconv"
	"time"

	"github.com/ory/fosite"
)

type clientRecord struct {
	ID           int64  `gorm:"column:id;primaryKey;autoIncrement"`
	ClientID     string `gorm:"column:client_id"`
	Name         string
	Source       string
	RedirectURIs []string `gorm:"serializer:json;type:jsonb"`
	Scopes       []string `gorm:"serializer:json;type:jsonb"`
	Resources    []string `gorm:"serializer:json;type:jsonb"`
	Active       bool
	CreatedAt    time.Time
	UpdatedAt    time.Time `gorm:"column:updated_at"`
	CreatedBy    string    `gorm:"column:created_by;default:null"`
	UpdatedBy    string    `gorm:"column:updated_by;default:null"`
}

func (clientRecord) TableName() string { return "oauth_clients" }
func (c clientRecord) fositeClient() fosite.Client {
	return &fosite.DefaultClient{ID: c.ClientID, RedirectURIs: c.RedirectURIs, Scopes: c.Scopes, Audience: c.Resources, Public: true, GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}}
}

type grantRecord struct {
	AllowWrite  bool  `gorm:"column:allow_write"`
	ID          int64 `gorm:"column:id;primaryKey;autoIncrement"`
	UserID      int64
	ClientID    int64 `gorm:"column:oauth_client_id"`
	Resource    string
	Scopes      []string `gorm:"serializer:json;type:jsonb"`
	AuthVersion int64
	ExpiresAt   time.Time
	RevokedAt   *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time `gorm:"column:updated_at"`
	CreatedBy   string    `gorm:"column:created_by;default:null"`
	UpdatedBy   string    `gorm:"column:updated_by;default:null"`
}

func (grantRecord) TableName() string { return "oauth_grants" }

// protocolRecord is one row of oauth_sessions (exempt from updated_at/by:
// protocol token storage managed by Fosite). GrantID links the session family
// to its oauth_grants row; ExpiresAt drives the background pruning of expired
// rows and consumed code/pkce records.
type protocolRecord struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement"`
	Kind      string    `gorm:"column:kind"`
	Signature string    `gorm:"column:signature"`
	GrantID   int64     `gorm:"column:grant_id"`
	Payload   []byte    `gorm:"type:jsonb"`
	Active    bool      `gorm:"column:active"`
	ExpiresAt time.Time `gorm:"column:expires_at"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

func (protocolRecord) TableName() string { return "oauth_sessions" }

// oidcProviderRecord maps the runtime-editable oidc_providers table. The
// client secret is only stored encrypted (ENC(v1.…) via SecretBox) with the
// provider name as resource identity; no plaintext ever leaves the request.
type oidcProviderRecord struct {
	ID                    int64    `gorm:"column:id;primaryKey;autoIncrement"`
	Name                  string   `gorm:"column:name"`
	DisplayName           string   `gorm:"column:display_name"`
	Issuer                string   `gorm:"column:issuer"`
	ClientID              string   `gorm:"column:client_id"`
	EncryptedClientSecret string   `gorm:"column:encrypted_client_secret"`
	Scopes                []string `gorm:"serializer:json;type:jsonb"`
	Enabled               bool     `gorm:"column:enabled"`
	AutoProvision         bool     `gorm:"column:auto_provision"`
	CreatedAt             time.Time
	UpdatedAt             time.Time
	CreatedBy             string `gorm:"column:created_by;default:null"`
	UpdatedBy             string `gorm:"column:updated_by;default:null"`
}

func (oidcProviderRecord) TableName() string { return "oidc_providers" }

type oidcBindingRecord struct {
	ID         int64  `gorm:"column:id;primaryKey;autoIncrement"`
	ProviderID *int64 `gorm:"column:bound_provider_id"`
	Issuer     string `gorm:"column:issuer"`
	Subject    string `gorm:"column:subject"`
	UserID     int64  `gorm:"column:user_id"`
	CreatedAt  time.Time
}

// oidc_identity_bindings is exempt from updated_at/updated_by: the mapping is
// immutable; rebind by delete and recreate.
func (oidcBindingRecord) TableName() string { return "oidc_identity_bindings" }

type session struct {
	fosite.DefaultSession
	GrantID           int64     `json:"grant_id"`
	Resource          string    `json:"resource"`
	AuthVersion       int64     `json:"auth_version"`
	ExpiresAtAbsolute time.Time `json:"expires_at_absolute"`
}

// parseResourceID accepts only the canonical decimal form of a positive
// integer ID carried by the protocol.
func parseResourceID(value string) int64 {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
		return 0
	}
	return id
}

func (s *session) Clone() fosite.Session {
	copy := *s
	copy.ExpiresAt = make(map[fosite.TokenType]time.Time, len(s.ExpiresAt))
	for key, value := range s.ExpiresAt {
		copy.ExpiresAt[key] = value
	}
	return &copy
}

// Neither a rotation nor its access token can outlive the original grant.
func (s *session) SetExpiresAt(kind fosite.TokenType, value time.Time) {
	if (kind == fosite.RefreshToken || kind == fosite.AccessToken) && !s.ExpiresAtAbsolute.IsZero() && value.After(s.ExpiresAtAbsolute) {
		value = s.ExpiresAtAbsolute
	}
	s.DefaultSession.SetExpiresAt(kind, value)
}

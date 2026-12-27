package oauth

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// oidcCallbackPath is the fixed browser redirect target of the transport
// layer; it must stay in sync with the OIDC callback route registration there.
// The oidc_providers table deliberately has no redirect column: the redirect is
// always derived from the instance public base URL, so a provider row can never
// redirect the browser anywhere else.
const oidcCallbackPath = "/auth/oidc/callback"

// defaultOIDCScopes is applied when a provider is created without explicit
// scopes; it matches the oidc_providers scopes column default.
var defaultOIDCScopes = []string{"openid", "profile", "email"}

var ErrOIDCProvider = errors.New("external OIDC provider configuration is invalid")

// providerNamePattern matches the oidc_providers name CHECK.
var providerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// oidcUsernamePattern is the same normalized username shape as the identity
// domain requires for local accounts.
var oidcUsernamePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,62}$`)

// oidcProviderSecretIdentity is the SecretBox resource identity binding the
// encrypted client secret to its provider: a ciphertext copied to another
// provider row (or another secret) fails authentication on decryption.
func oidcProviderSecretIdentity(name string) string {
	return "oidc-provider/" + name + "/client-secret"
}

// OIDCProviderConfig is the startup bootstrap seed shape. It remains accepted
// for server wiring; rows are seeded once into oidc_providers and never
// overwritten, so runtime edits survive restarts.
type OIDCProviderConfig struct{ Name, Issuer, ClientID, ClientSecret, RedirectURI string }

type OIDCProviderInput struct {
	Name          string
	DisplayName   string
	Issuer        string
	ClientID      string
	ClientSecret  string
	Scopes        []string
	Enabled       bool
	AutoProvision bool
}

// OIDCProviderUpdateInput carries partial updates: nil pointers and a nil
// Scopes slice keep the stored value. Name is immutable — it is the lookup key
// used by the login transport and the secret encryption identity.
type OIDCProviderUpdateInput struct {
	DisplayName   *string
	Issuer        *string
	ClientID      *string
	ClientSecret  *string
	Scopes        []string
	Enabled       *bool
	AutoProvision *bool
}

// OIDCProviderView is the admin view of one provider. It never contains the
// client secret, not even its ciphertext.
type OIDCProviderView struct {
	ID               int64
	Name             string
	DisplayName      string
	Issuer           string
	ClientID         string
	SecretConfigured bool
	Scopes           []string
	Enabled          bool
	AutoProvision    bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// PublicOIDCProviderView is the unauthenticated login-page projection: only
// enabled providers, only display fields.
type PublicOIDCProviderView struct {
	Name        string
	DisplayName string
}

// oidcDiscoveryCache caches verified IdP discovery metadata keyed by provider
// row identity (ID, issuer, updated_at). Any runtime edit of the row changes
// updated_at and forces a fresh discovery on the next request — editing or
// disabling a provider takes effect immediately, without a restart.
type oidcDiscoveryCache struct {
	mu      sync.Mutex
	entries map[int64]oidcDiscoveryEntry
}

type oidcDiscoveryEntry struct {
	issuer    string
	updatedAt time.Time
	provider  *externalProvider
}

func newOIDCDiscoveryCache() *oidcDiscoveryCache {
	return &oidcDiscoveryCache{entries: make(map[int64]oidcDiscoveryEntry)}
}

func (c *oidcDiscoveryCache) lookup(id int64, issuer string, updatedAt time.Time) *externalProvider {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[id]
	if !ok || entry.issuer != issuer || !entry.updatedAt.Equal(updatedAt) {
		return nil
	}
	return entry.provider
}

func (c *oidcDiscoveryCache) store(id int64, issuer string, updatedAt time.Time, provider *externalProvider) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[id] = oidcDiscoveryEntry{issuer: issuer, updatedAt: updatedAt, provider: provider}
}

func (c *oidcDiscoveryCache) evict(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
}

// validateOIDCConfig validates the startup bootstrap seed. RedirectURI is
// accepted for server wiring compatibility but ignored: the redirect is always
// derived from the public base URL (see oidcCallbackPath).
func (s *Service) validateOIDCConfig(config OIDCProviderConfig) error {
	if !providerNamePattern.MatchString(config.Name) || config.ClientID == "" || !s.trustedEndpoint(config.Issuer) {
		return authorization.ErrInvalid
	}
	if config.RedirectURI != "" {
		redirect, _ := url.Parse(config.RedirectURI)
		if !strings.HasPrefix(config.RedirectURI, s.base+"/") || redirect.RawQuery != "" || redirect.Fragment != "" {
			return authorization.ErrInvalid
		}
	}
	return nil
}

// seedOIDCProviders upserts the bootstrap seed into oidc_providers (existing
// rows are never overwritten). Startup fails loudly on invalid configuration
// or when secrets cannot be encrypted.
func (s *Service) seedOIDCProviders(ctx context.Context, configs []OIDCProviderConfig) error {
	for _, config := range configs {
		if err := s.validateOIDCConfig(config); err != nil {
			return err
		}
		encrypted, err := s.encryptOIDCClientSecret(config.Name, config.ClientSecret)
		if err != nil {
			return err
		}
		record := oidcProviderRecord{Name: config.Name, DisplayName: config.Name, Issuer: config.Issuer, ClientID: config.ClientID, EncryptedClientSecret: encrypted, Scopes: slices.Clone(defaultOIDCScopes), Enabled: true}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&record).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) validateOIDCProviderInput(input OIDCProviderInput) error {
	scopes := input.Scopes
	if scopes == nil {
		scopes = defaultOIDCScopes
	}
	return s.validateOIDCProviderRecord(input.Name, input.DisplayName, input.Issuer, input.ClientID, scopes)
}

// validateOIDCProviderRecord mirrors the oidc_providers CHECK constraints and
// adds the endpoint trust rules: issuer/auth/token/jwks endpoints must be
// HTTPS (or loopback HTTP in explicit dev mode), so provider rows can never
// aim the browser or the server at interior addresses.
func (s *Service) validateOIDCProviderRecord(name, displayName, issuer, clientID string, scopes []string) error {
	if !providerNamePattern.MatchString(name) {
		return ErrOIDCProvider
	}
	if displayName = strings.TrimSpace(displayName); displayName == "" || len(displayName) > 128 {
		return ErrOIDCProvider
	}
	if len(issuer) < 9 || len(issuer) > 512 || !(strings.HasPrefix(issuer, "https://") || strings.HasPrefix(issuer, "http://")) || !s.trustedEndpoint(issuer) {
		return ErrOIDCProvider
	}
	if clientID = strings.TrimSpace(clientID); clientID == "" || len(clientID) > 256 {
		return ErrOIDCProvider
	}
	if len(scopes) == 0 || len(scopes) > 16 {
		return ErrOIDCProvider
	}
	hasOpenID := false
	for _, scope := range scopes {
		if scope == "" || len(scope) > 128 || strings.ContainsAny(scope, " \t\r\n") {
			return ErrOIDCProvider
		}
		if scope == "openid" {
			hasOpenID = true
		}
	}
	if !hasOpenID {
		return ErrOIDCProvider
	}
	return nil
}

func oidcProviderView(record oidcProviderRecord) OIDCProviderView {
	return OIDCProviderView{ID: record.ID, Name: record.Name, DisplayName: record.DisplayName, Issuer: record.Issuer, ClientID: record.ClientID, SecretConfigured: record.EncryptedClientSecret != "", Scopes: slices.Clone(record.Scopes), Enabled: record.Enabled, AutoProvision: record.AutoProvision, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt}
}

func (s *Service) encryptOIDCClientSecret(name, secret string) (string, error) {
	if s.box == nil || name == "" {
		return "", ErrOIDCProvider
	}
	return s.box.EncryptField([]byte(secret), oidcProviderSecretIdentity(name))
}

func (s *Service) decryptOIDCClientSecret(record *oidcProviderRecord) (string, error) {
	if s.box == nil {
		return "", ErrOIDC
	}
	plain, err := s.box.DecryptField(record.EncryptedClientSecret, oidcProviderSecretIdentity(record.Name))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func isUniqueViolation(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError) && pgError.Code == "23505"
}

// CreateOIDCProvider registers one runtime-editable external OIDC provider
// (instance admin only). The client secret is encrypted at rest and never
// returned by any view.
func (s *Service) CreateOIDCProvider(ctx context.Context, p authorization.Principal, input OIDCProviderInput) (OIDCProviderView, error) {
	if err := s.validateOIDCProviderInput(input); err != nil {
		return OIDCProviderView{}, err
	}
	encrypted, err := s.encryptOIDCClientSecret(input.Name, input.ClientSecret)
	if err != nil {
		return OIDCProviderView{}, err
	}
	scopes := input.Scopes
	if scopes == nil {
		scopes = slices.Clone(defaultOIDCScopes)
	}
	var view OIDCProviderView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		record := oidcProviderRecord{Name: input.Name, DisplayName: strings.TrimSpace(input.DisplayName), Issuer: input.Issuer, ClientID: strings.TrimSpace(input.ClientID), EncryptedClientSecret: encrypted, Scopes: scopes, Enabled: input.Enabled, AutoProvision: input.AutoProvision}
		if err := tx.Create(&record).Error; err != nil {
			if isUniqueViolation(err) {
				return authorization.ErrConflict
			}
			return err
		}
		view = oidcProviderView(record)
		return audit.Record(tx, current.UserID, "instance.oidc.provider.create", "oidc_provider", record.Name, nil, nil)
	})
	if err != nil {
		return OIDCProviderView{}, err
	}
	return view, nil
}

// UpdateOIDCProvider edits a provider by numeric ID (instance admin only).
// Edits bump updated_at, which invalidates the discovery cache: the next
// login request re-reads discovery — hot reload without restart. Disabling
// immediately blocks new login starts.
func (s *Service) UpdateOIDCProvider(ctx context.Context, p authorization.Principal, id string, input OIDCProviderUpdateInput) (OIDCProviderView, error) {
	providerID := parseResourceID(id)
	if providerID == 0 {
		return OIDCProviderView{}, authorization.ErrNotFound
	}
	var view OIDCProviderView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var record oidcProviderRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&record, "id = ?", providerID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		merged := record
		if input.DisplayName != nil {
			merged.DisplayName = strings.TrimSpace(*input.DisplayName)
		}
		if input.Issuer != nil {
			merged.Issuer = *input.Issuer
		}
		if input.ClientID != nil {
			merged.ClientID = strings.TrimSpace(*input.ClientID)
		}
		if input.Scopes != nil {
			merged.Scopes = input.Scopes
		}
		if input.Enabled != nil {
			merged.Enabled = *input.Enabled
		}
		if input.AutoProvision != nil {
			merged.AutoProvision = *input.AutoProvision
		}
		if err := s.validateOIDCProviderRecord(merged.Name, merged.DisplayName, merged.Issuer, merged.ClientID, merged.Scopes); err != nil {
			return err
		}
		updates := merged
		if input.ClientSecret != nil {
			encrypted, err := s.encryptOIDCClientSecret(record.Name, *input.ClientSecret)
			if err != nil {
				return err
			}
			updates.EncryptedClientSecret = encrypted
		}
		if err := tx.Model(&oidcProviderRecord{}).Where("id = ?", providerID).Select("DisplayName", "Issuer", "ClientID", "Scopes", "Enabled", "AutoProvision", "EncryptedClientSecret").Updates(&updates).Error; err != nil {
			if isUniqueViolation(err) {
				return authorization.ErrConflict
			}
			return err
		}
		if err := tx.First(&record, "id = ?", providerID).Error; err != nil {
			return err
		}
		view = oidcProviderView(record)
		return audit.Record(tx, current.UserID, "instance.oidc.provider.update", "oidc_provider", record.Name, nil, nil)
	})
	if err != nil {
		return OIDCProviderView{}, err
	}
	s.oidcCache.evict(providerID)
	return view, nil
}

// DeleteOIDCProvider removes a provider (instance admin only). Existing
// oidc_identity_bindings keep their issuer/subject for audit traceability, but
// logins can no longer start because the provider row is gone.
func (s *Service) DeleteOIDCProvider(ctx context.Context, p authorization.Principal, id string) error {
	providerID := parseResourceID(id)
	if providerID == 0 {
		return authorization.ErrNotFound
	}
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var record oidcProviderRecord
		if err := tx.First(&record, "id = ?", providerID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if err := tx.Delete(&record).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "instance.oidc.provider.delete", "oidc_provider", record.Name, nil, nil)
	})
	if err != nil {
		return err
	}
	s.oidcCache.evict(providerID)
	return nil
}

// ListOIDCProviders lists every provider (including disabled ones) for the
// instance admin view, ordered by name. Secrets are never projected.
func (s *Service) ListOIDCProviders(ctx context.Context, p authorization.Principal) ([]OIDCProviderView, error) {
	result := []OIDCProviderView{}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstanceRead(current); err != nil {
			return err
		}
		var records []oidcProviderRecord
		if err := tx.Order("name ASC").Limit(200).Find(&records).Error; err != nil {
			return err
		}
		for _, record := range records {
			result = append(result, oidcProviderView(record))
		}
		return nil
	})
	return result, err
}

// ListPublicOIDCProviders is the unauthenticated login-page list: only enabled
// providers and only display fields.
func (s *Service) ListPublicOIDCProviders(ctx context.Context) ([]PublicOIDCProviderView, error) {
	var records []oidcProviderRecord
	if err := s.db.WithContext(ctx).Select("name", "display_name").Where("enabled = TRUE").Order("name ASC").Limit(64).Find(&records).Error; err != nil {
		return nil, err
	}
	result := make([]PublicOIDCProviderView, 0, len(records))
	for _, record := range records {
		result = append(result, PublicOIDCProviderView{Name: record.Name, DisplayName: record.DisplayName})
	}
	return result, nil
}

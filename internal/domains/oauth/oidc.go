package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	xoauth2 "golang.org/x/oauth2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrOIDC = errors.New("external login failed or the identity is not explicitly bound")

// Provisioning-only sentinel errors kept private: callers surface ErrOIDC so
// the login page never distinguishes configuration races from bad logins.
var (
	errOIDCUsernameTaken = errors.New("oidc provisioned username already taken")
	errOIDCBindingTaken  = errors.New("oidc identity binding already exists")
)

type externalProvider struct {
	config   xoauth2.Config
	verifier *oidc.IDTokenVerifier
	client   *http.Client
}
type OIDCStart struct {
	URL       string
	ExpiresAt time.Time
}

// trustedEndpoint allows only HTTPS (or loopback HTTP in explicit dev mode)
// without user info or fragments: issuer, authorization, token and JWKS
// endpoints can never aim at interior or metadata addresses.
func (s *Service) trustedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.Fragment == "" && (u.Scheme == "https" || s.allowLoopback && u.Scheme == "http" && isLoopback(u.Hostname()))
}

// enabledOIDCProvider loads one enabled provider row by name; disabled or
// unknown providers are indistinguishable to the login flow.
func (s *Service) enabledOIDCProvider(ctx context.Context, name string) (*oidcProviderRecord, error) {
	var record oidcProviderRecord
	if err := s.db.WithContext(ctx).First(&record, "name = ? AND enabled = TRUE", name).Error; err != nil {
		return nil, ErrOIDC
	}
	return &record, nil
}

// discoverOIDC resolves and caches IdP discovery metadata per provider row
// identity (see oidcDiscoveryCache): editing or disabling a provider in the DB
// takes effect on the next request without restart. Only verified endpoints
// are cached; a broken identity source must not prevent local login.
func (s *Service) discoverOIDC(ctx context.Context, record *oidcProviderRecord) (*externalProvider, error) {
	if cached := s.oidcCache.lookup(record.ID, record.Issuer, record.UpdatedAt); cached != nil {
		return cached, nil
	}
	secret, err := s.decryptOIDCClientSecret(record)
	if err != nil {
		return nil, ErrOIDC
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return ErrOIDC }}
	ctx = oidc.ClientContext(ctx, client)
	discovered, err := oidc.NewProvider(ctx, record.Issuer)
	if err != nil {
		return nil, ErrOIDC
	}
	endpoint := discovered.Endpoint()
	var discovery struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if discovered.Claims(&discovery) != nil || !s.trustedEndpoint(discovery.JWKSURI) || !s.trustedEndpoint(endpoint.AuthURL) || !s.trustedEndpoint(endpoint.TokenURL) {
		return nil, ErrOIDC
	}
	external := &externalProvider{
		config:   xoauth2.Config{ClientID: record.ClientID, ClientSecret: secret, RedirectURL: s.base + oidcCallbackPath, Endpoint: endpoint, Scopes: slices.Clone(record.Scopes)},
		verifier: discovered.Verifier(&oidc.Config{ClientID: record.ClientID}),
		client:   client,
	}
	s.oidcCache.store(record.ID, record.Issuer, record.UpdatedAt, external)
	return external, nil
}

// StartOIDC begins one team login: the browserBinding must come from a secure
// cookie produced by the HTTP adapter, never from arbitrary user parameters.
// The login state (nonce hash, PKCE verifier) lives in Redis under
// yumme:oidc:login:<sha256(state)> with a 5m TTL; this service never creates a
// web login session — the resulting Principal is handed to the session layer
// which establishes and rotates cookies.
func (s *Service) StartOIDC(ctx context.Context, name, browserBinding string) (OIDCStart, error) {
	if enabled, err := s.Enabled(ctx); err != nil || !enabled {
		return OIDCStart{}, ErrOIDC
	}
	record, err := s.enabledOIDCProvider(ctx, name)
	if err != nil || len(browserBinding) < 32 || len(browserBinding) > 1024 {
		return OIDCStart{}, ErrOIDC
	}
	provider, err := s.discoverOIDC(ctx, record)
	if err != nil {
		return OIDCStart{}, err
	}
	state, err := security.NewToken("oidcs_")
	if err != nil {
		return OIDCStart{}, err
	}
	nonce, err := security.NewToken("oidcn_")
	if err != nil {
		return OIDCStart{}, err
	}
	verifier, err := security.NewToken("")
	if err != nil {
		return OIDCStart{}, err
	}
	now := time.Now().UTC()
	payload, err := encodeEphemeral(oidcLoginState{ProviderName: name, BrowserBindingHash: security.Digest(browserBinding), NonceHash: security.Digest(nonce), PKCEVerifier: verifier, ExpiresAt: now.Add(oidcLoginTTL)})
	if err != nil {
		return OIDCStart{}, err
	}
	if err := s.ephemeral.set(ctx, oidcLoginKey(state), payload, oidcLoginTTL); err != nil {
		return OIDCStart{}, err
	}
	hash := sha256.Sum256([]byte(verifier))
	target := provider.config.AuthCodeURL(state, oidc.Nonce(nonce), xoauth2.SetAuthURLParam("code_challenge", base64.RawURLEncoding.EncodeToString(hash[:])), xoauth2.SetAuthURLParam("code_challenge_method", "S256"))
	return OIDCStart{URL: target, ExpiresAt: now.Add(oidcLoginTTL)}, nil
}

// CompleteOIDC finishes one team login. The state is consumed atomically
// (single use) before the IdP is contacted: network failures require a fresh
// login, the same code/state can never be retried or raced. A wrong browser
// binding is rejected before consumption, so it cannot burn a valid state.
// When the (issuer, subject) pair has no binding and the provider allows JIT
// auto-provisioning, the local account is created in the same transaction as
// its identity binding; without auto-provisioning only explicitly bound
// identities can log in.
func (s *Service) CompleteOIDC(ctx context.Context, name, state, code, browserBinding string) (authorization.Principal, error) {
	if enabled, err := s.Enabled(ctx); err != nil || !enabled {
		return authorization.Principal{}, ErrOIDC
	}
	if len(state) > 1024 || len(code) == 0 || len(code) > 4096 || len(browserBinding) < 32 || len(browserBinding) > 1024 {
		return authorization.Principal{}, ErrOIDC
	}
	raw, err := s.ephemeral.get(ctx, oidcLoginKey(state))
	if err != nil {
		return authorization.Principal{}, ErrOIDC
	}
	if raw == "" {
		return authorization.Principal{}, ErrOIDC
	}
	var stored oidcLoginState
	if json.Unmarshal([]byte(raw), &stored) != nil || stored.ProviderName != name || !stored.ExpiresAt.After(time.Now()) {
		return authorization.Principal{}, ErrOIDC
	}
	if subtle.ConstantTimeCompare([]byte(stored.BrowserBindingHash), []byte(security.Digest(browserBinding))) != 1 {
		return authorization.Principal{}, ErrOIDC
	}
	consumed, err := s.ephemeral.consume(ctx, oidcLoginKey(state))
	if err != nil || consumed == "" {
		return authorization.Principal{}, ErrOIDC
	}
	record, err := s.enabledOIDCProvider(ctx, name)
	if err != nil {
		return authorization.Principal{}, ErrOIDC
	}
	provider, err := s.discoverOIDC(ctx, record)
	if err != nil {
		return authorization.Principal{}, err
	}
	ctx = oidc.ClientContext(ctx, provider.client)
	token, err := provider.config.Exchange(ctx, code, xoauth2.SetAuthURLParam("code_verifier", stored.PKCEVerifier))
	if err != nil {
		return authorization.Principal{}, ErrOIDC
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok || len(rawID) > 64<<10 {
		return authorization.Principal{}, ErrOIDC
	}
	verified, err := provider.verifier.Verify(ctx, rawID)
	if err != nil || verified.Subject == "" || len(verified.Subject) > 1024 || subtle.ConstantTimeCompare([]byte(stored.NonceHash), []byte(security.Digest(verified.Nonce))) != 1 {
		return authorization.Principal{}, ErrOIDC
	}
	var binding oidcBindingRecord
	var user model.User
	err = s.db.WithContext(ctx).First(&binding, "issuer=? AND subject=?", record.Issuer, verified.Subject).Error
	switch {
	case err == nil:
		if err := s.db.WithContext(ctx).First(&user, "id=? AND status=?", binding.UserID, model.UserActive).Error; err != nil {
			return authorization.Principal{}, ErrOIDC
		}
	case errors.Is(err, gorm.ErrRecordNotFound):
		if !record.AutoProvision {
			return authorization.Principal{}, ErrOIDC
		}
		if user, err = s.provisionOIDCUser(ctx, record, verified); err != nil {
			return authorization.Principal{}, err
		}
	default:
		return authorization.Principal{}, ErrOIDC
	}
	supplied := authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion}
	var result authorization.Principal
	err = s.access.Do(ctx, supplied, false, func(tx *gorm.DB, current authorization.Principal) error {
		// Re-check inside the transaction in case OAuth/OIDC was disabled mid-exchange.
		policy, err := store.ReadInstancePolicy(tx)
		if err != nil {
			return err
		}
		if !policy.OAuthEnabled {
			return ErrOIDC
		}
		if err := audit.Record(tx, current.UserID, "account.oidc.login", "user", current.UserID, nil, nil); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, err
}

// oidcProvisionEmail returns the sanitized email when the IdP verified it; an
// empty result leaves users.email NULL (the contact is optional by design).
func oidcProvisionEmail(email string, verified bool) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if !verified || email == "" || len(email) > 254 || strings.ContainsAny(email, " \t\r\n") || !strings.Contains(email, "@") {
		return ""
	}
	return email
}

// deriveOIDCUsername builds a local username candidate from the IdP claims:
// preferred_username, then the email local part, then the subject. The value
// is normalized to the same shape as local usernames
// (^[a-z][a-z0-9._-]{0,62}$); conflicts are resolved by the caller with a
// short random suffix.
func deriveOIDCUsername(preferred, email, subject string) string {
	source := strings.ToLower(strings.TrimSpace(preferred))
	if source == "" && email != "" {
		if at := strings.IndexByte(email, '@'); at > 0 {
			source = strings.ToLower(strings.TrimSpace(email[:at]))
		}
	}
	if source == "" {
		source = strings.ToLower(strings.TrimSpace(subject))
	}
	var builder strings.Builder
	for _, r := range source {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			builder.WriteRune(r)
		default:
			builder.WriteByte('_')
		}
	}
	value := strings.Trim(builder.String(), "._-")
	if value == "" {
		value = "user"
	}
	if value[0] < 'a' || value[0] > 'z' {
		value = "u" + value
	}
	if len(value) > 55 {
		value = value[:55]
	}
	if !oidcUsernamePattern.MatchString(value) {
		value = "user"
	}
	return value
}

func randomHexSuffix() (string, error) {
	buf := make([]byte, 3)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// provisionOIDCUser creates the local account for a first login when the
// provider allows JIT auto-provisioning. One transaction creates the users row
// (password_hash NULL — the account has no local password), the
// oidc_identity_bindings row (unique issuer+subject, provider_id set) and the
// provisioning audit fact. An IdP-verified email is stored encrypted with the
// instance accounts key. Username collisions get a random suffix; a concurrent
// first login of the same identity loses the binding unique race, rolls back
// and adopts the winner's account.
func (s *Service) provisionOIDCUser(ctx context.Context, provider *oidcProviderRecord, verified *oidc.IDToken) (model.User, error) {
	var claims struct {
		PreferredUsername string `json:"preferred_username"`
		Email             string `json:"email"`
		EmailVerified     bool   `json:"email_verified"`
	}
	_ = verified.Claims(&claims)
	email := oidcProvisionEmail(claims.Email, claims.EmailVerified)
	base := deriveOIDCUsername(claims.PreferredUsername, claims.Email, verified.Subject)
	for attempt := 0; attempt < 5; attempt++ {
		username := base
		if attempt > 0 {
			suffix, err := randomHexSuffix()
			if err != nil {
				return model.User{}, err
			}
			username = base + "-" + suffix
		}
		user, err := s.provisionOIDCUserOnce(ctx, provider, verified.Subject, username, email)
		if err == nil {
			return user, nil
		}
		if errors.Is(err, errOIDCUsernameTaken) {
			continue
		}
		if errors.Is(err, errOIDCBindingTaken) {
			// Another request provisioned the same identity first; adopt it.
			return s.lookupBoundUser(ctx, provider.Issuer, verified.Subject)
		}
		return model.User{}, err
	}
	return model.User{}, ErrOIDC
}

func (s *Service) provisionOIDCUserOnce(ctx context.Context, provider *oidcProviderRecord, subject, username, email string) (model.User, error) {
	var user model.User
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Prevent JIT provisioning if OAuth/OIDC was disabled during the IdP round-trip.
		policy, err := store.ReadInstancePolicy(tx)
		if err != nil {
			return err
		}
		if !policy.OAuthEnabled {
			return ErrOIDC
		}
		user = model.User{Username: username, Status: model.UserActive, AuthVersion: 1}
		if err := tx.Create(&user).Error; err != nil {
			if isUniqueViolation(err) {
				return errOIDCUsernameTaken
			}
			return err
		}
		binding := oidcBindingRecord{ProviderID: &provider.ID, Issuer: provider.Issuer, Subject: subject, UserID: parseResourceID(user.ID)}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&binding)
		if result.Error != nil {
			if isUniqueViolation(result.Error) {
				return errOIDCBindingTaken
			}
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errOIDCBindingTaken
		}
		if email != "" && s.box != nil && s.keys != nil {
			contact := model.UserContact{ID: user.ID, Email: email}
			result := store.WithFieldEncryption(tx, s.box, s.keys).Model(&contact).Select("Email").Updates(&contact)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errors.New("oidc provisioning contact write failed")
			}
		}
		return audit.Record(tx, "", "account.oidc.provision", "user", user.ID, nil, nil)
	})
	if err != nil {
		return model.User{}, err
	}
	return user, nil
}

func (s *Service) lookupBoundUser(ctx context.Context, issuer, subject string) (model.User, error) {
	var binding oidcBindingRecord
	if err := s.db.WithContext(ctx).First(&binding, "issuer=? AND subject=?", issuer, subject).Error; err != nil {
		return model.User{}, ErrOIDC
	}
	var user model.User
	if err := s.db.WithContext(ctx).First(&user, "id=? AND status=?", binding.UserID, model.UserActive).Error; err != nil {
		return model.User{}, ErrOIDC
	}
	return user, nil
}

// BindExternalIdentity lets only instance admins bind a configured provider's
// issuer/subject to an existing user. Emails are never read, no user is
// created, no workspace membership is added; an existing binding can never be
// silently transferred. The binding row carries provider_id from the
// oidc_providers table.
func (s *Service) BindExternalIdentity(ctx context.Context, p authorization.Principal, providerName, subject, userID string) error {
	var record oidcProviderRecord
	if err := s.db.WithContext(ctx).First(&record, "name = ?", providerName).Error; err != nil {
		return authorization.ErrInvalid
	}
	boundUserID := parseResourceID(userID)
	if subject == "" || len(subject) > 1024 || boundUserID == 0 {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var user model.User
		if err := tx.First(&user, "id=? AND status=?", boundUserID, model.UserActive).Error; err != nil {
			return authorization.ErrNotFound
		}
		value := oidcBindingRecord{ProviderID: &record.ID, Issuer: record.Issuer, Subject: subject, UserID: boundUserID}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&value)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			var previous oidcBindingRecord
			if err := tx.First(&previous, "issuer=? AND subject=?", value.Issuer, subject).Error; err != nil {
				return err
			}
			if previous.UserID != boundUserID {
				return authorization.ErrConflict
			}
			return nil
		}
		return audit.Record(tx, current.UserID, "instance.oidc.bind", "user", userID, nil, nil)
	})
}

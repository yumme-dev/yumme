package oauth

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ory/fosite"
	"github.com/ory/fosite/compose"
	"github.com/ory/fosite/handler/oauth2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const CLIClientID = "yumme-cli"
const OfflineAccess = "offline_access"
const MaxOfflineDays = 30
const accessLifetime = 15 * time.Minute

// oauthClientSources must satisfy the oauth_clients source CHECK
// (MANUAL / CIMD): first-party and admin-registered clients both map to
// MANUAL, only CIMD-discovered clients use CIMD.
const (
	clientSourceManual = "MANUAL"
	clientSourceCIMD   = "CIMD"
)

var ErrClient = errors.New("OAuth client metadata is invalid")

type Config struct {
	OfflineMaxDays        int
	PublicBaseURL         string
	HMACSecret            []byte
	AllowInsecureLoopback bool
	// Redis keeps ephemeral OAuth consent requests and OIDC login states out
	// of local disk so the control plane stays stateless. nil (unit tests)
	// falls back to an in-process TTL map with identical semantics.
	Redis *goredis.Client
	// Box encrypts oidc_providers.client_secret at rest (ENC(v1.…) with the
	// provider name as resource identity) and provisions encrypted JIT
	// account emails. Required when OIDCProviders bootstrap seeds are given.
	Box *security.SecretBox
	// OIDCProviders optionally seeds the oidc_providers table at startup
	// (existing rows are never overwritten). Runtime edits go through
	// CreateOIDCProvider / UpdateOIDCProvider and take effect without restart.
	OIDCProviders []OIDCProviderConfig
}

type Service struct {
	offlineMaxDays int
	db             *gorm.DB
	access         *authorization.Access
	identity       *identity.Service
	store          *storage
	provider       fosite.OAuth2Provider
	strategy       oauth2.CoreStrategy
	base           string
	allowLoopback  bool
	box            *security.SecretBox
	keys           *store.InstanceKeyring
	ephemeral      *ephemeralStore
	oidcCache      *oidcDiscoveryCache
}

func NewService(db *gorm.DB, access *authorization.Access, identityService *identity.Service, config Config) (*Service, error) {
	if config.OfflineMaxDays == 0 {
		config.OfflineMaxDays = MaxOfflineDays
	}
	if config.OfflineMaxDays < 1 || config.OfflineMaxDays > MaxOfflineDays {
		return nil, authorization.ErrInvalid
	}
	parsed, err := url.Parse(config.PublicBaseURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" && parsed.Path != "/" || len(config.HMACSecret) < 32 || db == nil || access == nil || identityService == nil {
		return nil, authorization.ErrInvalid
	}
	if parsed.Scheme != "https" && !(config.AllowInsecureLoopback && parsed.Scheme == "http" && isLoopback(parsed.Hostname())) {
		return nil, authorization.ErrInvalid
	}
	if len(config.OIDCProviders) > 0 && config.Box == nil {
		return nil, errors.New("OIDC bootstrap providers require the field encryption box")
	}
	base := strings.TrimRight(config.PublicBaseURL, "/")
	service := &Service{offlineMaxDays: config.OfflineMaxDays, db: db, access: access, identity: identityService, base: base, allowLoopback: config.AllowInsecureLoopback, box: config.Box, ephemeral: newEphemeralStore(config.Redis), oidcCache: newOIDCDiscoveryCache()}
	if config.Box != nil {
		// The instance accounts data key encrypts optional JIT-provisioned
		// emails; the server already ensures it exists, this keeps standalone
		// constructions (tests) self-sufficient. Idempotent.
		service.keys = store.NewInstanceKeyring(config.Box)
		if err := service.keys.EnsureInstanceKey(context.Background(), model.InstanceKeyAccounts); err != nil {
			return nil, err
		}
	}
	service.store = &storage{db: db, ephemeral: service.ephemeral}
	configuration := &fosite.Config{GlobalSecret: bytes.Clone(config.HMACSecret), AccessTokenLifespan: accessLifetime, AuthorizeCodeLifespan: 5 * time.Minute, RefreshTokenLifespan: MaxOfflineDays * 24 * time.Hour, EnforcePKCE: true, EnforcePKCEForPublicClients: true, RefreshTokenScopes: []string{OfflineAccess}, MinParameterEntropy: 16, ScopeStrategy: authscope.FositeScopeStrategy, AudienceMatchingStrategy: fosite.ExactAudienceMatchingStrategy, SanitationWhiteList: []string{"code_challenge", "code_challenge_method", "redirect_uri", "resource"}, RedirectSecureChecker: func(_ context.Context, u *url.URL) bool {
		return u.Scheme == "https" || u.Scheme == "http" && isLoopback(u.Hostname())
	}}
	strategy := compose.NewOAuth2HMACStrategy(configuration)
	provider := compose.Compose(configuration, service.store, strategy, compose.OAuth2AuthorizeExplicitFactory, compose.OAuth2RefreshTokenGrantFactory, compose.OAuth2TokenIntrospectionFactory, compose.OAuth2TokenRevocationFactory, compose.OAuth2PKCEFactory)
	service.provider = provider
	service.strategy = strategy
	// The first-party CLI is a public client with no embedded client secret;
	// Fosite matches the loopback port per RFC8252.
	client := clientRecord{ClientID: CLIClientID, Name: "Yumme CLI", Source: clientSourceManual, RedirectURIs: []string{"http://127.0.0.1/callback", "http://[::1]/callback"}, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp, authscope.ScopePlatform, OfflineAccess}, Resources: []string{base + "/api"}, Active: true}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&client).Error; err != nil {
		return nil, err
	}
	if err := service.seedOIDCProviders(context.Background(), config.OIDCProviders); err != nil {
		return nil, err
	}
	return service, nil
}
func isLoopback(host string) bool { ip := net.ParseIP(host); return ip != nil && ip.IsLoopback() }
func (s *Service) validateResource(resource string) error {
	if resource == s.base+"/api" || resource == s.base+"/mcp" {
		return nil
	}
	return fosite.ErrInvalidRequest.WithHint("resource must be the canonical API or remote MCP address of this instance")
}
func (s *Service) checkGrant(tx *gorm.DB, grant grantRecord) error {
	if grant.RevokedAt != nil || !grant.ExpiresAt.After(time.Now()) {
		return authorization.ErrUnauthenticated
	}
	var user model.User
	if err := tx.First(&user, "id = ?", grant.UserID).Error; err != nil {
		return authorization.ErrUnauthenticated
	}
	if user.Status != model.UserActive || user.AuthVersion != grant.AuthVersion {
		return authorization.ErrUnauthenticated
	}
	var client clientRecord
	if err := tx.First(&client, "id = ? AND active = TRUE", grant.ClientID).Error; err != nil {
		return authorization.ErrUnauthenticated
	}
	if !slices.Contains(client.Resources, grant.Resource) {
		return authorization.ErrUnauthenticated
	}
	if len(authscope.BusinessScopes(grant.Scopes)) == 0 {
		return authorization.ErrUnauthenticated
	}
	for _, scope := range grant.Scopes {
		if !authscope.FositeScopeStrategy(client.Scopes, scope) {
			return authorization.ErrUnauthenticated
		}
	}
	return nil
}

// VerifyPrincipal is registered explicitly by the parent via
// Access.SetOAuthVerifier. Scopes always come from the database, never from
// the supplied principal.
func (s *Service) VerifyPrincipal(tx *gorm.DB, supplied authorization.Principal) (authorization.Principal, error) {
	grantID := parseResourceID(supplied.OAuthGrantID)
	if supplied.AuthKind != "oauth" || grantID == 0 || supplied.OAuthTokenSignature == "" {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	var grant grantRecord
	if err := tx.First(&grant, "id = ? AND user_id = ? AND resource = ?", grantID, supplied.UserID, supplied.Audience).Error; err != nil {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	if err := s.checkGrant(tx, grant); err != nil {
		return authorization.Principal{}, err
	}
	grantBusiness, err := authscope.Canonicalize(authscope.BusinessScopes(grant.Scopes))
	if err != nil {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	ctx := context.WithValue(tx.Statement.Context, txKey{}, &transaction{db: tx})
	req, err := s.store.GetAccessTokenSession(ctx, supplied.OAuthTokenSignature, &session{})
	if err != nil || parseResourceID(req.GetID()) != grant.ID || !req.GetSession().GetExpiresAt(fosite.AccessToken).After(time.Now()) {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	tokenScopes, err := authscope.Canonicalize(authscope.BusinessScopes(req.GetGrantedScopes()))
	if err != nil || !authscope.SatisfiesAll(grantBusiness, tokenScopes) {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	return authorization.Principal{AuthKind: "oauth", Scopes: tokenScopes, UserID: strconv.FormatInt(grant.UserID, 10), AuthVersion: grant.AuthVersion, Audience: grant.Resource, OAuthGrantID: strconv.FormatInt(grant.ID, 10), OAuthTokenSignature: supplied.OAuthTokenSignature}, nil
}
func (s *Service) Authenticate(ctx context.Context, bearer, expectedResource string) (authorization.Principal, error) {
	if len(bearer) > 4096 || bearer == "" {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	_, request, err := s.provider.IntrospectToken(ctx, bearer, fosite.AccessToken, &session{})
	if err != nil {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	sess, ok := request.GetSession().(*session)
	if !ok || sess.Resource != expectedResource {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	supplied := authorization.Principal{AuthKind: "oauth", UserID: sess.Subject, AuthVersion: sess.AuthVersion, OAuthGrantID: strconv.FormatInt(sess.GrantID, 10), OAuthTokenSignature: s.strategy.AccessTokenSignature(ctx, bearer), Audience: expectedResource}
	var result authorization.Principal
	err = s.access.Do(ctx, supplied, false, func(_ *gorm.DB, p authorization.Principal) error { result = p; return nil })
	return result, err
}

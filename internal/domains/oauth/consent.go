package oauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ory/fosite"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	platformsession "github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func splitScopes(value string) []string { return strings.Fields(value) }
func (s *Service) Authorize(w http.ResponseWriter, r *http.Request) {
	enabled, err := s.Enabled(r.Context())
	if err != nil {
		http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
		return
	}
	if !enabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != "GET" {
		http.Error(w, "method not allowed", 405)
		return
	}
	if len(r.URL.RawQuery) > 16<<10 {
		http.Error(w, "request too large", 400)
		return
	}
	values := r.URL.Query()
	if len(values["resource"]) != 1 || values.Get("audience") != "" {
		writeAuthorizeFailure(w, fosite.ErrInvalidRequest)
		return
	}
	if err := s.validateResource(values.Get("resource")); err != nil {
		writeAuthorizeFailure(w, err)
		return
	}
	// When scope is omitted, default to the least-privilege read-only scopes
	// and allow the user to adjust within the client's registered scopes.
	scopeExplicit := values.Get("scope") != ""
	if !scopeExplicit {
		values.Set("scope", strings.Join(authscope.DefaultReadOnlyScopes(), " "))
	}
	if err := s.ensureClient(r.Context(), values.Get("client_id"), values.Get("resource")); err != nil {
		writeAuthorizeFailure(w, fosite.ErrInvalidClient)
		return
	}
	copy := r.Clone(r.Context())
	copy.URL = cloneURL(r.URL)
	copy.URL.RawQuery = values.Encode()
	request, err := s.provider.NewAuthorizeRequest(r.Context(), copy)
	if err != nil {
		s.provider.WriteAuthorizeError(r.Context(), w, request, err)
		return
	}
	if !request.GetResponseTypes().ExactOne("code") || values.Get("code_challenge_method") != "S256" || values.Get("code_challenge") == "" {
		s.provider.WriteAuthorizeError(r.Context(), w, request, fosite.ErrInvalidRequest)
		return
	}
	token, err := security.NewToken("req_")
	if err != nil {
		http.Error(w, "authorization service unavailable", 500)
		return
	}
	now := time.Now().UTC()
	payload, err := encodeEphemeral(consentRequest{Parameters: values, ScopeExplicit: scopeExplicit, ExpiresAt: now.Add(consentTTL)})
	if err != nil || s.ephemeral.set(r.Context(), consentKey(token), payload, consentTTL) != nil {
		http.Error(w, "authorization service unavailable", 500)
		return
	}
	if _, err := browserPrincipal(r.Context()); err != nil {
		http.Redirect(w, r, "/login?return_request="+url.QueryEscape(token), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/authorize?request_id="+url.QueryEscape(token), http.StatusSeeOther)
}
func cloneURL(value *url.URL) *url.URL { copy := *value; return &copy }

// writeAuthorizeFailure handles failures that cannot safely construct a fosite
// authorize request: client_id or redirect_uri is not verified yet, so we must
// never redirect to the untrusted callback, and must not call fosite's error
// writer with a nil request (it panics into a bare 500). Return a standard
// OAuth error shape with 400 instead.
func writeAuthorizeFailure(w http.ResponseWriter, err error) {
	code := "invalid_request"
	if errors.Is(err, fosite.ErrInvalidClient) {
		code = "invalid_client"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}
func browserPrincipal(ctx context.Context) (authorization.Principal, error) {
	p, err := authorization.FromContext(ctx)
	if err != nil || p.IsBearer() {
		return authorization.Principal{}, authorization.ErrUnauthenticated
	}
	return p, nil
}

type ConsentView struct {
	OfflineMaxDays  int      `json:"offlineMaxDays"`
	RequestID       string   `json:"requestId"`
	CSRFToken       string   `json:"csrfToken"`
	FormCSRFToken   string   `json:"formCsrfToken"`
	ClientID        string   `json:"clientId"`
	ClientName      string   `json:"clientName"`
	ClientSource    string   `json:"clientSource"`
	Resource        string   `json:"resource"`
	RequestedScopes []string `json:"requestedScopes"`
	AllowedScopes   []string `json:"allowedScopes"`
	DefaultScopes   []string `json:"defaultScopes"`
	OfflineAccess   bool     `json:"offlineAccess"`
	DefaultOffline  bool     `json:"defaultOffline"`
}

func offlineRequested(form url.Values) (bool, error) {
	values, present := form["offline_access"]
	if !present {
		return false, nil
	}
	if len(values) != 1 {
		return false, authorization.ErrInvalid
	}
	switch values[0] {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, authorization.ErrInvalid
	}
}

func parseSubmittedScopes(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.FieldsFunc(value, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
		}) {
			out = append(out, part)
		}
	}
	return out
}

func filterNonPlatform(scopes []string) []string {
	return slices.DeleteFunc(slices.Clone(scopes), authscope.IsPlatformScope)
}

func offlineDays(form url.Values, limit int) (int, error) {
	values, present := form["offline_days"]
	if !present {
		return limit, nil
	}
	if len(values) != 1 {
		return 0, authorization.ErrInvalid
	}
	days, err := strconv.Atoi(values[0])
	if err != nil || days < 1 || days > limit || strconv.Itoa(days) != values[0] {
		return 0, authorization.ErrInvalid
	}
	return days, nil
}

// Consent GET returns the review DTO for the real frontend; POST only accepts
// requestID/CSRF/decision/allowWrite/offlineAccess/offlineDays, client/resource/redirect/scopes are
// restored from the verified request kept in the ephemeral store.
//
// The consent record lives in Redis (10m TTL) instead of a PG table. The
// single-use property comes from an atomic consume: we validate first (so a
// wrong CSRF token does not burn the request), then atomically consume before
// issuing any grant. A transient failure after consumption burns the request;
// the user restarts the authorize flow, which mirrors the OIDC login contract.
func (s *Service) Consent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// fetch follows the cross-site OAuth callback by default; only return to
	// the client after it explicitly requested the manual redirect mode.
	if r.Method == http.MethodPost && r.Header.Get("X-Yumme-Response-Mode") != "manual" {
		http.Error(w, "manual redirect must be explicitly requested", http.StatusBadRequest)
		return
	}
	p, err := browserPrincipal(r.Context())
	if err != nil {
		http.Error(w, "login required", 401)
		return
	}
	if r.Method == "GET" {
		s.consentView(w, r, p)
		return
	}
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	// The consent form is submitted as multipart FormData by browsers; ParseForm
	// alone misses the multipart csrf_token, which would 403 the whole real
	// browser consent flow.
	if err := r.ParseMultipartForm(16 << 10); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		http.Error(w, "invalid request", 400)
		return
	}
	if r.Header.Get("Origin") != s.base {
		http.Error(w, "request origin mismatch", 403)
		return
	}
	var authorize fosite.AuthorizeRequester
	var response fosite.AuthorizeResponder
	err = s.access.Do(r.Context(), p, false, func(tx *gorm.DB, current authorization.Principal) error {
		var stored consentRequest
		raw, err := s.ephemeral.get(r.Context(), consentKey(r.Form.Get("request_id")))
		if err != nil {
			return err
		}
		if raw == "" || json.Unmarshal([]byte(raw), &stored) != nil {
			return authorization.ErrNotFound
		}
		userID := parseResourceID(current.UserID)
		if userID == 0 || stored.UserID == nil || *stored.UserID != userID || !stored.ExpiresAt.After(time.Now()) || subtle.ConstantTimeCompare([]byte(stored.CSRFHash), []byte(security.Digest(r.Form.Get("csrf_token")))) != 1 {
			return authorization.ErrDenied
		}
		var client clientRecord
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&client, "client_id = ? AND active = TRUE", stored.Parameters.Get("client_id")).Error; err != nil {
			return err
		}
		ctx := context.WithValue(tx.Statement.Context, txKey{}, &transaction{db: tx})
		params := cloneValues(stored.Parameters)
		var grantedBusiness []string
		var grantOffline bool
		if r.Form.Get("decision") == "allow" {
			submitted := parseSubmittedScopes(r.PostForm["scope"])
			var err error
			grantedBusiness, err = authscope.Canonicalize(submitted)
			if err != nil {
				return authorization.ErrDenied
			}
			if !current.InstanceAdmin && authscope.HasPlatformScope(grantedBusiness) {
				return authorization.ErrDenied
			}
			clientBusiness := authscope.BusinessScopes(client.Scopes)
			requestedBusiness := authscope.BusinessScopes(splitScopes(stored.Parameters.Get("scope")))
			allowedScopes := clientBusiness
			if stored.ScopeExplicit {
				allowedScopes = requestedBusiness
			}
			if !authscope.SatisfiesAll(allowedScopes, grantedBusiness) || !authscope.SatisfiesAll(clientBusiness, grantedBusiness) {
				return authorization.ErrDenied
			}
			wantOffline, err := offlineRequested(r.PostForm)
			if err != nil {
				return err
			}
			grantOffline = wantOffline && slices.Contains(splitScopes(stored.Parameters.Get("scope")), OfflineAccess)
			if !stored.ScopeExplicit {
				params.Set("scope", strings.Join(grantedBusiness, " "))
				if slices.Contains(splitScopes(stored.Parameters.Get("scope")), OfflineAccess) {
					params.Set("scope", params.Get("scope")+" "+OfflineAccess)
				}
			}
		}
		req := &http.Request{Method: "GET", URL: &url.URL{Scheme: "https", Host: "placeholder", Path: "/oauth/authorize", RawQuery: params.Encode()}, Header: http.Header{}}
		authorize, err = s.provider.NewAuthorizeRequest(ctx, req)
		if err != nil {
			return err
		}
		if r.Form.Get("decision") != "allow" {
			if _, err := s.ephemeral.consume(r.Context(), consentKey(r.Form.Get("request_id"))); err != nil {
				return err
			}
			return nil
		}
		grantedScopes := slices.Clone(grantedBusiness)
		if grantOffline {
			grantedScopes = append(grantedScopes, OfflineAccess)
		}
		if err := validateOAuthScopes(grantedScopes); err != nil {
			return err
		}
		// Recheck the live switch for both short-lived and offline grants.
		policy, err := store.ReadInstancePolicy(tx)
		if err != nil {
			return err
		}
		if !policy.OAuthEnabled {
			return authorization.ErrDenied
		}
		lifetime := accessLifetime
		if grantOffline {
			// The administrator may have lowered the cap after the consent page opened.
			days, err := offlineDays(r.PostForm, int(policy.OAuthOfflineMaxDays))
			if err != nil {
				return err
			}
			lifetime = time.Duration(days) * 24 * time.Hour
		}
		// Atomic single-use consumption: with two concurrent valid consents
		// only the first sees the value; the loser must restart the flow.
		consumed, err := s.ephemeral.consume(r.Context(), consentKey(r.Form.Get("request_id")))
		if err != nil {
			return err
		}
		if consumed == "" {
			return authorization.ErrDenied
		}
		now := time.Now().UTC()
		grant := grantRecord{UserID: userID, ClientID: client.ID, Resource: stored.Parameters.Get("resource"), Scopes: grantedScopes, AuthVersion: current.AuthVersion, CreatedAt: now, ExpiresAt: now.Add(lifetime)}
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}
		id := strconv.FormatInt(grant.ID, 10)
		authorize.SetID(id)
		for _, scope := range grantedScopes {
			authorize.GrantScope(scope)
		}
		authorize.GrantAudience(grant.Resource)
		sess := &session{DefaultSession: fosite.DefaultSession{Subject: current.UserID}, GrantID: grant.ID, Resource: grant.Resource, AuthVersion: current.AuthVersion, ExpiresAtAbsolute: grant.ExpiresAt}
		response, err = s.provider.NewAuthorizeResponse(ctx, authorize, sess)
		if err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "account.oauth.authorize", "oauth_grant", id, nil, nil, map[string]any{"scopes": grant.Scopes})
	})
	if err != nil {
		if authorize != nil {
			s.provider.WriteAuthorizeError(r.Context(), w, authorize, fosite.ErrAccessDenied)
		} else {
			http.Error(w, "authorization request invalid or expired", 403)
		}
		return
	}
	if response == nil {
		s.provider.WriteAuthorizeError(r.Context(), w, authorize, fosite.ErrAccessDenied)
		return
	}
	// RFC9207 returns an explicit issuer; the CLI must check both state and issuer.
	response.GetParameters().Set("iss", s.base)
	s.provider.WriteAuthorizeResponse(r.Context(), w, authorize, response)
}
func (s *Service) consentView(w http.ResponseWriter, r *http.Request, p authorization.Principal) {
	var view ConsentView
	err := s.access.Do(r.Context(), p, false, func(tx *gorm.DB, current authorization.Principal) error {
		token := r.URL.Query().Get("request_id")
		var stored consentRequest
		raw, err := s.ephemeral.get(r.Context(), consentKey(token))
		if err != nil {
			return err
		}
		if raw == "" || json.Unmarshal([]byte(raw), &stored) != nil {
			return authorization.ErrNotFound
		}
		userID := parseResourceID(current.UserID)
		if userID == 0 || !stored.ExpiresAt.After(time.Now()) || stored.UserID != nil && *stored.UserID != userID {
			return authorization.ErrDenied
		}
		csrf, err := security.NewToken("csrf_")
		if err != nil {
			return err
		}
		stored.UserID = &userID
		stored.CSRFHash = security.Digest(csrf)
		payload, err := encodeEphemeral(stored)
		if err != nil {
			return err
		}
		// update keeps the surviving TTL and fails atomically when the record
		// expired in between.
		updated, err := s.ephemeral.update(r.Context(), consentKey(token), payload)
		if err != nil {
			return err
		}
		if !updated {
			return authorization.ErrNotFound
		}
		var client clientRecord
		if err := tx.First(&client, "client_id = ? AND active = TRUE", stored.Parameters.Get("client_id")).Error; err != nil {
			return err
		}
		if err := s.validateResource(stored.Parameters.Get("resource")); err != nil {
			return authorization.ErrDenied
		}
		requestedAll := splitScopes(stored.Parameters.Get("scope"))
		requestedBusiness, err := authscope.Canonicalize(authscope.BusinessScopes(requestedAll))
		if err != nil {
			return authorization.ErrDenied
		}
		allowedRaw := authscope.BusinessScopes(client.Scopes)
		if stored.ScopeExplicit {
			allowedRaw = requestedBusiness
		}
		if !current.InstanceAdmin {
			allowedRaw = filterNonPlatform(allowedRaw)
		}
		allowedScopes, err := authscope.Canonicalize(allowedRaw)
		if err != nil {
			return authorization.ErrDenied
		}
		defaultScopes := authscope.ReadOnlySubset(allowedScopes)
		if client.ClientID == CLIClientID {
			filtered := make([]string, 0, len(requestedBusiness))
			for _, scope := range requestedBusiness {
				if !current.InstanceAdmin && authscope.IsPlatformScope(scope) {
					continue
				}
				if authscope.Satisfies(allowedScopes, scope) {
					filtered = append(filtered, scope)
				}
			}
			if canonical, err := authscope.Canonicalize(filtered); err == nil {
				defaultScopes = canonical
			}
		}
		hasOffline := slices.Contains(requestedAll, OfflineAccess)
		policy, err := store.ReadInstancePolicy(tx)
		if err != nil {
			return err
		}
		if !policy.OAuthEnabled {
			return authorization.ErrDenied
		}
		view = ConsentView{
			OfflineMaxDays:  int(policy.OAuthOfflineMaxDays),
			RequestID:       token,
			CSRFToken:       csrf,
			ClientID:        client.ClientID,
			ClientName:      client.Name,
			ClientSource:    client.Source,
			Resource:        stored.Parameters.Get("resource"),
			RequestedScopes: requestedBusiness,
			AllowedScopes:   allowedScopes,
			DefaultScopes:   defaultScopes,
			OfflineAccess:   hasOffline,
			DefaultOffline:  client.ClientID == CLIClientID && hasOffline,
			FormCSRFToken:   platformsession.CSRFToken(r.Context()),
		}
		return nil
	})
	if err != nil {
		http.Error(w, "authorization request invalid or expired", 403)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(view)
}
func cloneValues(values url.Values) url.Values {
	out := make(url.Values, len(values))
	for key, list := range values {
		out[key] = slices.Clone(list)
	}
	return out
}
func validateOAuthScopes(scopes []string) error {
	if _, err := authscope.CanonicalizeOAuth(scopes); err != nil {
		return authorization.ErrDenied
	}
	return nil
}

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/clientip"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

// Git webhook public endpoint: POST /webhooks/git/:token. The route runs
// outside the cookie session and CSRF middleware; the webhook token plus its
// HMAC signature are the only credentials. Request bodies are capped at 1 MiB
// and each (client IP, token) pair is rate limited in memory. Tokens that
// cannot be a stored token at all are rejected before rate-limit accounting
// so junk floods never populate the limiter table.
const (
	gitWebhookMaxBodyBytes = 1 << 20
	// gitWebhookRatePerMinute bounds webhook events per (IP, token) pair to a
	// modest sustained rate with a burst for multi-commit pushes.
	gitWebhookRatePerMinute = 30
	gitWebhookRateBurst     = 10
	gitWebhookMaxIDLen      = 100
)

// webhookTokenPattern mirrors the migration CHECK on
// application_git_sources.webhook_token (^\[A-Za-z0-9_-\]{24,128}$): anything
// failing it cannot exist in the database, so it is rejected before the rate
// limiter and never occupies a limiter entry.
var webhookTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{24,128}$`)

// GitWebhookHandler verifies provider push webhooks and turns them into Git
// builds attributed to the stored trigger user.
type GitWebhookHandler struct {
	Sources   *gitsource.Service
	Builds    *build.Service
	DB        *gorm.DB
	Log       *zap.Logger
	clientIPs *clientip.Resolver
	limits    *webhookLimiter
}

// NewGitWebhookHandler wires the public webhook route. clientIPs resolves the
// true client address behind trusted reverse proxies (X-Forwarded-For right
// to left, skipping trusted CIDRs); nil falls back to the peer address.
func NewGitWebhookHandler(sources *gitsource.Service, builds *build.Service, db *gorm.DB, log *zap.Logger, clientIPs *clientip.Resolver) *GitWebhookHandler {
	return &GitWebhookHandler{Sources: sources, Builds: builds, DB: db, Log: log, clientIPs: clientIPs, limits: newWebhookLimiter()}
}

// ServeHTTP implements the public webhook route. Rejections are plain HTTP so
// providers see a clean status: 401 for unauthenticated events, 429 when rate
// limited, 200 {"ignored":…} for authentic pushes that must not build, and
// 202 with the created build otherwise.
func (h *GitWebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, gitsource.WebhookURLPath)
	if token == "" || strings.Contains(token, "/") || !webhookTokenPattern.MatchString(token) {
		// Reject structurally impossible tokens before rate-limit accounting:
		// a flood of junk paths never populates the limiter table.
		gitWebhookUnauthorized(w)
		return
	}
	if !h.limits.allow(h.clientIP(r), token) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	payload, err := io.ReadAll(io.LimitReader(r.Body, gitWebhookMaxBodyBytes+1))
	if err != nil || len(payload) > gitWebhookMaxBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	event, err := h.Sources.VerifyAndParseWebhook(token, r.Header, payload)
	if errors.Is(err, gitsource.ErrWebhookUnauthorized) {
		gitWebhookUnauthorized(w)
		return
	}
	if err != nil {
		// Signature verified but the event row disappeared or decrypt failed:
		// report a generic failure without internals.
		h.Log.Error("git webhook verification failed", zap.Error(err))
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if event.Ignored {
		gitWebhookJSON(w, http.StatusOK, map[string]any{"ignored": true, "reason": event.Reason})
		return
	}
	principal, ok := h.loadTriggerActor(r.Context(), event.TriggerUserID)
	if !ok {
		// The attributed editor/creator no longer exists or is inactive; the
		// push was authentic but no build actor remains.
		gitWebhookJSON(w, http.StatusOK, map[string]any{"ignored": true, "reason": "trigger user unavailable"})
		return
	}
	// The 30-table baseline stores the execution policy as the
	// instance_settings execution_policy group; the live row revision is the
	// same policy revision every other call site reads through inventory.
	_, policyRevision, err := inventory.LoadExecutionPolicy(h.DB.WithContext(r.Context()))
	if err != nil || policyRevision < 1 {
		h.Log.Error("git webhook policy revision lookup failed", zap.Error(err))
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	view, err := h.Builds.CreateGitBuild(r.Context(), principal, event.WorkspaceID, event.ApplicationID, build.GitBuildInput{
		RepoURL:                event.RepoURL,
		Branch:                 event.Branch,
		CommitSHA:              event.CommitSHA,
		AutoDeploy:             event.AutoDeploy,
		ExpectedPolicyRevision: policyRevision,
		// Provider redeliveries collapse onto the same build via this key.
		IdempotencyKey: "webhook:" + event.CommitSHA + ":" + truncateWebhookID(event.DeliveryID),
	})
	if errors.Is(err, authorization.ErrConflict) {
		gitWebhookJSON(w, http.StatusOK, map[string]any{"ignored": true, "reason": "conflicting redelivery"})
		return
	}
	if err != nil {
		// Transient failures (database, policy store) return 5xx so the
		// provider retries the delivery.
		h.Log.Error("git webhook build creation failed", zap.Error(err))
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := h.Sources.RecordTrigger(r.Context(), event.WorkspaceID, event.ApplicationID, event.CommitSHA); err != nil {
		// The build is accepted; the bookkeeping update must not fake a
		// provider-side failure, but it is logged for operations.
		h.Log.Error("git webhook trigger recording failed", zap.Error(err))
	}
	gitWebhookJSON(w, http.StatusAccepted, map[string]string{"buildId": view.ID, "state": view.State})
}

// loadTriggerActor resolves the webhook's build actor from the users table;
// the principal carries only the identity fields CreateGitBuild re-verifies
// inside its own transaction.
func (h *GitWebhookHandler) loadTriggerActor(ctx context.Context, userID string) (authorization.Principal, bool) {
	if userID == "" {
		return authorization.Principal{}, false
	}
	var user struct {
		ID          string
		Status      string
		AuthVersion int64
	}
	err := h.DB.WithContext(ctx).Table("users").Select("id, status, auth_version").Where("id = ?", userID).Take(&user).Error
	if err != nil || user.Status != "ACTIVE" {
		return authorization.Principal{}, false
	}
	return authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion}, true
}

func truncateWebhookID(value string) string {
	if len(value) > gitWebhookMaxIDLen {
		return value[:gitWebhookMaxIDLen]
	}
	return value
}

func gitWebhookUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func gitWebhookJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// clientIP extracts the rate-limit source address: behind trusted proxies
// (RemoteAddr inside a trusted CIDR) it is the first untrusted element of
// X-Forwarded-For read right to left; otherwise the peer host. With no
// trusted CIDRs configured every request counts on its peer address, so a
// single proxy cannot collapse all providers onto one limiter key.
func (h *GitWebhookHandler) clientIP(r *http.Request) string {
	return h.clientIPs.FromRequest(r)
}

// webhookLimiter is a small bounded in-memory rate limiter keyed by
// (client IP, webhook token). Entries idle past the eviction window are
// dropped lazily; the map never grows past maxWebhookLimiterEntries.
type webhookLimiter struct {
	mu      sync.Mutex
	entries map[string]*webhookLimitEntry
}

type webhookLimitEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

const (
	maxWebhookLimiterEntries = 4096
	webhookLimiterIdle       = 10 * time.Minute
)

func newWebhookLimiter() *webhookLimiter {
	return &webhookLimiter{entries: make(map[string]*webhookLimitEntry)}
}

func (l *webhookLimiter) allow(clientIP, token string) bool {
	l.mu.Lock()
	now := time.Now()
	if len(l.entries) >= maxWebhookLimiterEntries {
		// First drop entries idle past the eviction window.
		for id, entry := range l.entries {
			if now.Sub(entry.lastSeen) > webhookLimiterIdle {
				delete(l.entries, id)
			}
		}
		// Still full: evict the least recently seen entry instead of
		// rejecting. A flood of distinct unauthenticated tokens then evicts
		// itself FIFO-style and can never wedge legitimate providers out
		// for the whole idle window.
		if len(l.entries) >= maxWebhookLimiterEntries {
			oldestID := ""
			var oldest time.Time
			for id, entry := range l.entries {
				if oldestID == "" || entry.lastSeen.Before(oldest) {
					oldestID, oldest = id, entry.lastSeen
				}
			}
			if oldestID != "" {
				delete(l.entries, oldestID)
			}
		}
	}
	key := clientIP + "/" + token
	entry := l.entries[key]
	if entry == nil {
		if len(l.entries) >= maxWebhookLimiterEntries {
			l.mu.Unlock()
			return false
		}
		entry = &webhookLimitEntry{limiter: rate.NewLimiter(rate.Every(time.Minute/time.Duration(gitWebhookRatePerMinute)), gitWebhookRateBurst)}
		l.entries[key] = entry
	}
	entry.lastSeen = now
	limiter := entry.limiter
	l.mu.Unlock()
	return limiter.Allow()
}

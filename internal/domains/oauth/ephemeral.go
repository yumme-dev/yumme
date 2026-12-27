package oauth

import (
	"context"
	"encoding/json"
	"net/url"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// Ephemeral protocol state lives in Redis with fixed TTLs so the control plane
// stays stateless across restarts: OAuth consent requests (10m) and OIDC login
// redirects (5m) never outlive their protocol windows and are consumed exactly
// once. When Redis is nil (pure unit tests without Redis), a mutex-protected
// in-memory TTL map keeps the same semantics inside a single process.

const (
	consentKeyPrefix   = "yumme:oauth:req:"
	oidcLoginKeyPrefix = "yumme:oidc:login:"
	assertionKeyPrefix = "yumme:oauth:assert:"

	consentTTL   = 10 * time.Minute
	oidcLoginTTL = 5 * time.Minute
)

// updateEphemeralLua rewrites an ephemeral value only while the key still
// exists, keeping the surviving TTL. A plain GET+SET pair could recreate an
// expired key without TTL and leak it forever; the script makes the
// read-modify-write of the consent CSRF binding atomic.
const updateEphemeralLua = `local v=redis.call('GET',KEYS[1]);if not v then return false end;redis.call('SET',KEYS[1],ARGV[1],'KEEPTTL');return v`

// Ephemeral keys hash their random token/state so a Redis snapshot or key
// listing never exposes usable protocol values.
func consentKey(token string) string   { return consentKeyPrefix + security.Digest(token) }
func oidcLoginKey(state string) string { return oidcLoginKeyPrefix + security.Digest(state) }
func assertionKey(jti string) string   { return assertionKeyPrefix + security.Digest(jti) }

type ephemeralStore struct {
	redis  *goredis.Client
	mu     sync.Mutex
	memory map[string]memoryEntry
}

type memoryEntry struct {
	value     string
	expiresAt time.Time
}

// maxMemoryEntries triggers a lazy purge of expired entries so pure unit-test
// runs without Redis stay bounded.
const maxMemoryEntries = 4096

func newEphemeralStore(client *goredis.Client) *ephemeralStore {
	return &ephemeralStore{redis: client, memory: make(map[string]memoryEntry)}
}

func (s *ephemeralStore) set(ctx context.Context, key, value string, ttl time.Duration) error {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.memory) >= maxMemoryEntries {
			s.sweepLocked(time.Now())
		}
		s.memory[key] = memoryEntry{value: value, expiresAt: time.Now().Add(ttl)}
		return nil
	}
	return s.redis.Set(ctx, key, value, ttl).Err()
}

// get returns "" when the key is absent or expired.
func (s *ephemeralStore) get(ctx context.Context, key string) (string, error) {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry, ok := s.memory[key]
		if !ok || time.Now().After(entry.expiresAt) {
			delete(s.memory, key)
			return "", nil
		}
		return entry.value, nil
	}
	value, err := s.redis.Get(ctx, key).Result()
	if err != nil {
		if goredis.Nil == err {
			return "", nil
		}
		return "", err
	}
	return value, nil
}

// update atomically replaces the value of an existing key while preserving its
// TTL. It reports false when the key is absent or expired.
func (s *ephemeralStore) update(ctx context.Context, key, value string) (bool, error) {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry, ok := s.memory[key]
		if !ok || time.Now().After(entry.expiresAt) {
			delete(s.memory, key)
			return false, nil
		}
		s.memory[key] = memoryEntry{value: value, expiresAt: entry.expiresAt}
		return true, nil
	}
	result, err := s.redis.Eval(ctx, updateEphemeralLua, []string{key}, value).Text()
	if err != nil {
		// Lua false (key absent) surfaces as redis.Nil.
		if goredis.Nil == err {
			return false, nil
		}
		return false, err
	}
	return result != "", nil
}

// consume atomically reads and deletes the key: exactly one caller ever sees
// the value, which implements single-use semantics for consent requests and
// OIDC login states.
func (s *ephemeralStore) consume(ctx context.Context, key string) (string, error) {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry, ok := s.memory[key]
		if !ok {
			return "", nil
		}
		delete(s.memory, key)
		if time.Now().After(entry.expiresAt) {
			return "", nil
		}
		return entry.value, nil
	}
	value, err := s.redis.GetDel(ctx, key).Result()
	if err != nil {
		if goredis.Nil == err {
			return "", nil
		}
		return "", err
	}
	return value, nil
}

// setIfNotExists stores the value only when the key is absent (Redis SET NX EX
// semantics) and reports whether it claimed the key. Client assertion JTIs use
// this for replay detection without any persistent table.
func (s *ephemeralStore) setIfNotExists(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	if s.redis == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry, ok := s.memory[key]
		if ok && time.Now().Before(entry.expiresAt) {
			return false, nil
		}
		if len(s.memory) >= maxMemoryEntries {
			s.sweepLocked(time.Now())
		}
		s.memory[key] = memoryEntry{value: value, expiresAt: time.Now().Add(ttl)}
		return true, nil
	}
	return s.redis.SetNX(ctx, key, value, ttl).Result()
}

func (s *ephemeralStore) sweepLocked(now time.Time) {
	for key, entry := range s.memory {
		if now.After(entry.expiresAt) {
			delete(s.memory, key)
		}
	}
}

// consentRequest is the JSON payload of one OAuth consent flow stored under
// yumme:oauth:req:<sha256(token)>.
type consentRequest struct {
	Parameters    url.Values `json:"parameters"`
	ScopeExplicit bool       `json:"scope_explicit,omitempty"`
	UserID        *int64     `json:"user_id,omitempty"`
	CSRFHash      string     `json:"csrf_hash,omitempty"`
	ExpiresAt     time.Time  `json:"expires_at"`
}

// oidcLoginState is the JSON payload of one OIDC login redirect stored under
// yumme:oidc:login:<sha256(state)>.
type oidcLoginState struct {
	ProviderName       string    `json:"provider"`
	BrowserBindingHash string    `json:"browser_binding"`
	NonceHash          string    `json:"nonce"`
	PKCEVerifier       string    `json:"pkce_verifier"`
	ExpiresAt          time.Time `json:"expires_at"`
}

func encodeEphemeral(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

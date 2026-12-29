package platformops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

// UpgradeCacheTTL bounds how long a successful release feed snapshot stays
// cached in memory before refreshing; force-refresh calls bypass the cache.
const UpgradeCacheTTL = 10 * time.Minute

// UpgradeBodyLimit caps the release feed response read to prevent oversized
// payloads from exhausting memory.
const UpgradeBodyLimit = 64 << 10

// upgradeHTTPTimeout matches the historical default release-feed client
// timeout used when no explicit client is configured.
const upgradeHTTPTimeout = 5 * time.Second

// Observer aggregates the worker-gateway relay callbacks plus the immutable
// upgrade configuration. Relay callbacks are nil when the control plane has
// no worker gateway; every operation then fails closed with
// ErrGatewayUnavailable. Upgrade* fields come from startup configuration and
// never change at runtime.
type Observer struct {
	ReadClusterMachines          func(string) (*platformv1.ClusterMachinesReport, time.Time)
	ReadSystemComponents         func(string) (*platformv1.SystemComponentsReport, time.Time)
	ReadSystemComponentLogs      func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error)
	ConfigureClusterMachineBuild func(context.Context, string, *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error)
	PruneBuildCache              func(context.Context, string, *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error)
	TriggerPlatformUpgrade       func(context.Context, string, *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error)
	SystemStatusEnabled          bool
	// UpgradeImagePrefix is the platform self-upgrade image repository
	// prefix; empty falls back to buildinfo.DefaultPlatformImagePrefix.
	UpgradeImagePrefix string
	// UpgradeCheckDisabled turns off the online release check (offline
	// deployments); manually triggered upgrades are unaffected.
	UpgradeCheckDisabled bool
	// UpgradeReleasesURL overrides the GitHub Releases API address (tests and
	// mirrors); empty falls back to the default address.
	UpgradeReleasesURL string
	// UpgradeHTTPClient overrides the release check HTTP client (test
	// injection); nil builds a client with a five second timeout.
	UpgradeHTTPClient *http.Client
}

// ReleaseSnapshot is the newest successfully parsed release feed entry.
// Tag is empty whenever the feed could not be fetched or parsed.
type ReleaseSnapshot struct {
	Tag         string
	URL         string
	PublishedAt string
	FetchedAt   time.Time
}

// FetchRelease fetches and parses the GitHub-style latest-release feed.
// Network, status and parse failures return an empty snapshot so callers can
// degrade gracefully in offline environments instead of failing the RPC.
func FetchRelease(ctx context.Context, client *http.Client, releasesURL string) (ReleaseSnapshot, error) {
	if client == nil {
		client = &http.Client{Timeout: upgradeHTTPTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return ReleaseSnapshot{}, err
	}
	req.Header.Set("User-Agent", "yumme-server")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return ReleaseSnapshot{}, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, UpgradeBodyLimit))
	if readErr != nil {
		return ReleaseSnapshot{}, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return ReleaseSnapshot{}, errors.New("release endpoint status " + resp.Status)
	}
	var payload struct {
		TagName     string `json:"tag_name"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
	}
	if jsonErr := json.Unmarshal(body, &payload); jsonErr != nil || payload.TagName == "" {
		return ReleaseSnapshot{}, errors.New("release payload invalid")
	}
	return ReleaseSnapshot{Tag: payload.TagName, URL: payload.HTMLURL, PublishedAt: payload.PublishedAt, FetchedAt: time.Now()}, nil
}

// ReleaseCache is a process-lifetime, mutex-guarded cache of the newest
// release feed snapshot. Embed one instance per server process so repeated
// upgrade checks do not hammer the release source. Safe for concurrent use.
type ReleaseCache struct {
	mu   sync.Mutex
	snap *ReleaseSnapshot
}

// Fetch returns the cached snapshot while it is younger than
// UpgradeCacheTTL, otherwise fetches and parses releasesURL. Failures return
// an empty snapshot and keep the last good snapshot cached.
func (c *ReleaseCache) Fetch(ctx context.Context, client *http.Client, releasesURL string, force bool) ReleaseSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.snap != nil && time.Since(c.snap.FetchedAt) < UpgradeCacheTTL {
		return *c.snap
	}
	snap, err := FetchRelease(ctx, client, releasesURL)
	if err == nil {
		c.snap = &snap
	}
	return snap
}

// rfc3339 renders an observation time the way the proto contract expects:
// zero times collapse to the empty string, everything else is UTC RFC3339.
func rfc3339(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

package workerclient

import (
	"context"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// buildCachePruneConcurrency bounds BuildKit cache prunes relayed over
	// the stream to one: prunes are disk-heavy maintenance, and a second
	// concurrent prune would only fight the first for I/O.
	buildCachePruneConcurrency = 1
	// buildCachePruneTimeout bounds one full prune round trip (pool refresh
	// + buildctl across every target daemon); the caller-per-target timeout
	// in workerexec keeps each daemon bounded inside this envelope.
	buildCachePruneTimeout = 80 * time.Second
	// platformUpgradeConcurrency bounds platform self-upgrades to one: two
	// overlapping upgrade flows would race the migration Job and the
	// Deployment re-imaging.
	platformUpgradeConcurrency = 1
	// platformUpgradeTimeout bounds one full upgrade round trip (validation
	// + migration Job polling + both Deployment updates); it must comfortably
	// exceed the default 90s migration budget so the inner timeout surfaces
	// first as a structured MIGRATION_FAILED/timeout response.
	platformUpgradeTimeout = 110 * time.Second
)

// handleBuildCachePruneRequest runs one BuildKit cache prune relayed over the
// worker mTLS stream, then answers with the per-target results and the total
// reclaimed bytes. Like machine build configs, execution runs in a bounded
// goroutine so the receive loop never blocks; a nil callback answers
// UNAVAILABLE and a missing request id is dropped (nothing to correlate).
// A prune arriving while another is still running answers UNAVAILABLE
// immediately instead of queueing behind it.
func (c *WorkerClient) handleBuildCachePruneRequest(ctx context.Context, req *platformv1.WorkerBuildCachePruneRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerBuildCachePruneRequest)
	sendResp := func(resp *platformv1.WorkerBuildCachePruneResponse) {
		if resp == nil {
			resp = &platformv1.WorkerBuildCachePruneResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: resp}}:
		}
	}
	if c.config.PruneBuildCache == nil {
		go sendResp(&platformv1.WorkerBuildCachePruneResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.buildCachePruneSem == nil {
		c.buildCachePruneSem = make(chan struct{}, buildCachePruneConcurrency)
	}
	sem := c.buildCachePruneSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerBuildCachePruneResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE", Message: "another cache prune is already running"})
		return
	}

	go func() {
		defer func() { <-sem }()
		pruneCtx, cancel := context.WithTimeout(ctx, buildCachePruneTimeout)
		defer cancel()
		sendResp(c.config.PruneBuildCache(pruneCtx, copied))
	}()
}

// handlePlatformUpgradeRequest runs one controlled platform self-upgrade
// relayed over the worker mTLS stream: validate the release, run the one-shot
// migration Job, then re-image the yumme-system Deployments. Execution runs
// in a bounded goroutine so the receive loop never blocks; a nil callback
// answers UNAVAILABLE, a missing request id is dropped, and an upgrade
// arriving while another is still running answers UNAVAILABLE immediately.
func (c *WorkerClient) handlePlatformUpgradeRequest(ctx context.Context, req *platformv1.WorkerPlatformUpgradeRequest, outbound chan<- *platformv1.WorkerEnvelope) {
	if req == nil || req.RequestId == "" {
		return
	}
	copied := proto.Clone(req).(*platformv1.WorkerPlatformUpgradeRequest)
	sendResp := func(resp *platformv1.WorkerPlatformUpgradeResponse) {
		if resp == nil {
			resp = &platformv1.WorkerPlatformUpgradeResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"}
		}
		if resp.RequestId == "" {
			resp.RequestId = copied.RequestId
		}
		select {
		case <-ctx.Done():
		case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_PlatformUpgradeResponse{PlatformUpgradeResponse: resp}}:
		}
	}
	if c.config.UpgradePlatform == nil {
		go sendResp(&platformv1.WorkerPlatformUpgradeResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE"})
		return
	}

	c.mu.Lock()
	if c.platformUpgradeSem == nil {
		c.platformUpgradeSem = make(chan struct{}, platformUpgradeConcurrency)
	}
	sem := c.platformUpgradeSem
	c.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		go sendResp(&platformv1.WorkerPlatformUpgradeResponse{RequestId: copied.RequestId, ErrorCode: "UNAVAILABLE", Message: "another platform upgrade is already running"})
		return
	}

	go func() {
		defer func() { <-sem }()
		upgradeCtx, cancel := context.WithTimeout(ctx, platformUpgradeTimeout)
		defer cancel()
		sendResp(c.config.UpgradePlatform(upgradeCtx, copied))
	}()
}

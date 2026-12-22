package server

import (
	"context"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// leaseKeyPrefix namespaces every background-loop lease key so the control
// plane never collides with other Redis users sharing the instance.
const leaseKeyPrefix = "yumme:lease:"

// leaseRoundTripTimeout bounds each Redis round-trip so a slow or wedged
// Redis cannot stall a lifecycle loop goroutine beyond one tick.
const leaseRoundTripTimeout = 2 * time.Second

// acquireLeaseScript grants the lease only when it is free or already held
// by the calling owner; the SET refreshes the sliding PX TTL atomically.
var acquireLeaseScript = goredis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur or cur == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
return 0
`)

// releaseLeaseScript deletes the lease only when the calling owner still
// holds it, so a late release from an expired owner never steals a lease
// that has already been handed to another replica.
var releaseLeaseScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// redisLease implements fail-closed leader election for the control-plane
// background singleton loops across multiple replicas. With Redis configured,
// at most one replica runs each named loop per tick; with a nil client every
// caller acquires, preserving single-replica and test behavior. Redis errors
// return (false, err) so an outage never makes every replica run external
// probes or sweeps at once.
type redisLease struct {
	client *goredis.Client
	owner  string
	prefix string
}

// newRedisLease returns a lease handle keyed by the given owner identity;
// an empty owner generates a process-unique ID. A nil client degrades to
// always-acquire (single-replica or Redis-less test deployments).
func newRedisLease(client *goredis.Client, owner string) *redisLease {
	if owner == "" {
		id, err := security.NewID("lease")
		if err != nil {
			// crypto/rand failure is practically unreachable on supported
			// platforms; fall back to a wall-clock ID rather than failing
			// assembly over a uniqueness nicety.
			id = "lease_" + time.Now().UTC().Format("20060102T150405.000000000")
		}
		owner = id
	}
	return &redisLease{client: client, owner: owner, prefix: leaseKeyPrefix}
}

// TryAcquireOrRenew reports whether this owner holds the named lease after
// atomically acquiring or renewing it for the given TTL. A nil receiver or
// nil client always succeeds. Redis errors fail closed: the caller skips the
// tick instead of duplicating external work across replicas.
func (l *redisLease) TryAcquireOrRenew(ctx context.Context, name string, ttl time.Duration) (bool, error) {
	if l == nil || l.client == nil {
		return true, nil
	}
	roundTrip, cancel := context.WithTimeout(ctx, leaseRoundTripTimeout)
	defer cancel()
	granted, err := acquireLeaseScript.Run(roundTrip, l.client, []string{l.prefix + name}, l.owner, ttl.Milliseconds()).Int()
	if err != nil {
		return false, err
	}
	return granted == 1, nil
}

// Release drops the named lease when this owner still holds it. It uses a
// fresh background context because graceful shutdown calls it after the
// lifecycle context is already canceled; handing the loops to surviving
// replicas without waiting out the TTL is exactly the point.
func (l *redisLease) Release(ctx context.Context, name string) {
	if l == nil || l.client == nil {
		return
	}
	roundTrip, cancel := context.WithTimeout(ctx, leaseRoundTripTimeout)
	defer cancel()
	_ = releaseLeaseScript.Run(roundTrip, l.client, []string{l.prefix + name}, l.owner).Err()
}

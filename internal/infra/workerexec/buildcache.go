// BuildKit cache pruning across the discovered BuildPool backends: the
// worker relays a control-plane prune request onto every Ready yumme-buildkit
// daemon via `buildctl --addr <addr> prune [--all]`, bounds concurrency so a
// fleet-wide prune never saturates the nodes, and parses the reclaimed-space
// summary from each daemon's output. Failures are per-target: one unhealthy
// daemon never masks the bytes reclaimed elsewhere.
package workerexec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

const (
	// pruneConcurrency bounds simultaneous buildctl invocations; pruning is
	// disk-heavy, so fanning out to every backend at once would starve the
	// daemons' own workloads.
	pruneConcurrency = 4
	// defaultPruneTimeout bounds one buildctl round trip when the caller
	// leaves PerTargetTimeout unset.
	defaultPruneTimeout = 60 * time.Second
	// maxPruneOutputBytes bounds the captured buildctl combined output per
	// target so pathological daemon chatter cannot balloon the response.
	maxPruneOutputBytes = 64 << 10
	// maxPruneMessageLength bounds per-target failure messages carried on the
	// wire (buildctl errors quote paths and can be arbitrarily long).
	maxPruneMessageLength = 256
)

// BuildctlPruneFunc runs one `buildctl --addr <addr> prune [--all]` round
// trip and returns the daemon's combined output; tests substitute it instead
// of shelling out to a real buildctl binary.
type BuildctlPruneFunc func(ctx context.Context, addr string, all bool) (output string, err error)

// BuildCachePruneOptions assembles the prune execution knobs. The zero value
// is valid: buildctl resolves from PATH and each target gets the default
// timeout.
type BuildCachePruneOptions struct {
	// BuildctlPath is the buildctl binary path; empty falls back to
	// "buildctl" resolved from PATH.
	BuildctlPath string
	// Prune replaces the real buildctl invocation (used by tests). When nil,
	// exec.CommandContext drives the buildctl binary.
	Prune BuildctlPruneFunc
	// PerTargetTimeout bounds one buildctl invocation; <= 0 uses
	// defaultPruneTimeout (60s).
	PerTargetTimeout time.Duration
}

// PruneBuildCache runs `buildctl prune` across the pool's Ready backends and
// aggregates the reclaimed bytes. When req.MachineName is set only that
// node's daemon is pruned; an unknown or not-ready name answers NOT_FOUND.
// Every attempted target — succeeded or failed — lands in Results (in sorted
// node order); all-failure collapses to a top-level UNAVAILABLE while a
// single success keeps ErrorCode empty. Never returns nil.
func PruneBuildCache(ctx context.Context, pool *BuildPool, opts BuildCachePruneOptions, req *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse {
	if req == nil {
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "INVALID_ARGUMENT", Message: "cache prune request is required"}
	}
	name := strings.TrimSpace(req.MachineName)
	if name != "" && (len(name) > 253 || !nodeNamePattern.MatchString(name)) {
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "INVALID_ARGUMENT", Message: fmt.Sprintf("machine name %q is not a valid Kubernetes node name", req.MachineName)}
	}
	if pool == nil {
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "UNAVAILABLE", Message: "build pool unavailable"}
	}
	backends := pool.ReadyBackends(ctx)
	if name != "" {
		filtered := backends[:0]
		for _, backend := range backends {
			if backend.NodeName == name {
				filtered = append(filtered, backend)
			}
		}
		backends = filtered
		if len(backends) == 0 {
			return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "NOT_FOUND", Message: fmt.Sprintf("node %s has no ready BuildKit daemon", name)}
		}
	} else if len(backends) == 0 {
		return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: "UNAVAILABLE", Message: "no ready BuildKit daemon available"}
	}

	prune := opts.Prune
	if prune == nil {
		prune = buildctlPrune(opts.BuildctlPath)
	}
	timeout := opts.PerTargetTimeout
	if timeout <= 0 {
		timeout = defaultPruneTimeout
	}

	results := make([]*platformv1.BuildCachePruneTarget, len(backends))
	// Bounded worker fan-out: at most pruneConcurrency daemons are pruned at
	// once; results keep the sorted backend order via direct index writes.
	indices := make(chan int)
	var wg sync.WaitGroup
	for worker := 0; worker < pruneConcurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				backend := backends[i]
				target := &platformv1.BuildCachePruneTarget{MachineName: backend.NodeName, Endpoint: backend.Addr}
				pruneCtx, cancel := context.WithTimeout(ctx, timeout)
				output, err := prune(pruneCtx, backend.Addr, req.All)
				cancel()
				if err != nil {
					target.Message = boundedPruneMessage(err, output)
				} else {
					target.Ok = true
					target.ReclaimedBytes = ParseBuildctlReclaimedBytes(output)
				}
				results[i] = target
			}
		}()
	}
	for i := range backends {
		indices <- i
	}
	close(indices)
	wg.Wait()

	response := &platformv1.WorkerBuildCachePruneResponse{Results: results}
	failed := 0
	for _, target := range results {
		if target.Ok {
			response.TotalReclaimedBytes += target.ReclaimedBytes
		} else {
			failed++
		}
	}
	if failed == len(results) {
		response.ErrorCode = "UNAVAILABLE"
		response.Message = "all BuildKit cache prune targets failed"
	}
	return response
}

// buildctlPrune wraps the real buildctl binary invocation: `buildctl --addr
// <addr> prune [--all]`, combined output bounded to maxPruneOutputBytes.
func buildctlPrune(buildctlPath string) BuildctlPruneFunc {
	return func(ctx context.Context, addr string, all bool) (string, error) {
		binary := buildctlPath
		if strings.TrimSpace(binary) == "" {
			binary = "buildctl"
		}
		args := []string{"--addr", addr, "prune"}
		if all {
			args = append(args, "--all")
		}
		cmd := exec.CommandContext(ctx, binary, args...)
		captured := &boundedBuffer{limit: maxPruneOutputBytes}
		cmd.Stdout = captured
		cmd.Stderr = captured
		err := cmd.Run()
		return captured.String(), err
	}
}

// boundedBuffer captures up to limit bytes of combined command output and
// discards the overflow, so a chatty daemon cannot balloon the response.
type boundedBuffer struct {
	limit  int
	buffer bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buffer.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buffer.Write(p[:remaining])
		} else {
			b.buffer.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buffer.String() }

// boundedPruneMessage folds the prune failure into a bounded wire message:
// the error text first, then as much captured buildctl output as fits.
func boundedPruneMessage(err error, output string) string {
	message := err.Error()
	if trimmed := strings.TrimSpace(output); trimmed != "" {
		message += ": " + trimmed
	}
	if len(message) > maxPruneMessageLength {
		message = message[:maxPruneMessageLength]
	}
	return message
}

// parseReclaimedSize parses one size token into bytes. SI prefixes
// (kB/MB/GB/TB) use 1000^n and IEC prefixes (KiB/MiB/GiB/TiB) use 1024^n,
// matching BuildKit's units.BytesSize formatting; the unit comparison is
// case-insensitive so "KB" and "kB" behave identically.
func parseReclaimedSize(token string) (int64, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return 0, false
	}
	split := -1
	for i, r := range token {
		if (r < '0' || r > '9') && r != '.' {
			if i == 0 {
				return 0, false
			}
			split = i
			break
		}
	}
	if split < 0 {
		return 0, false
	}
	value, err := strconv.ParseFloat(token[:split], 64)
	if err != nil {
		return 0, false
	}
	unit := strings.ToLower(token[split:])
	var multiplier float64
	switch unit {
	case "b":
		multiplier = 1
	case "kb":
		multiplier = 1000
	case "kib":
		multiplier = 1024
	case "mb":
		multiplier = 1000 * 1000
	case "mib":
		multiplier = 1024 * 1024
	case "gb":
		multiplier = 1000 * 1000 * 1000
	case "gib":
		multiplier = 1024 * 1024 * 1024
	case "tb":
		multiplier = 1000 * 1000 * 1000 * 1000
	case "tib":
		multiplier = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	return int64(math.Round(value * multiplier)), true
}

// ParseBuildctlReclaimedBytes extracts the reclaimed-space total from a
// `buildctl prune` summary line such as "Total:\t123.4MB". It scans every
// line case-sensitively for the "Total:" prefix (BuildKit prints exactly one)
// and returns 0 gracefully when the output carries no parseable summary.
func ParseBuildctlReclaimedBytes(output string) int64 {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "Total:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(trimmed, "Total:"))
		if len(fields) == 0 || len(fields) > 2 {
			continue
		}
		// The number and unit may be separated ("1.5 GiB") or glued
		// ("123.4MB"); joining without spaces normalizes both shapes.
		if reclaimed, ok := parseReclaimedSize(strings.Join(fields, "")); ok {
			return reclaimed
		}
	}
	return 0
}

// compile-time guard that boundedBuffer keeps obeying io.Writer.
var _ io.Writer = (*boundedBuffer)(nil)

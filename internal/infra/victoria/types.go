// Package victoria provides the observability storage facade for Yumme: one
// LogStore for build logs, runtime container logs and build/runtime events,
// and one MetricStore for runtime CPU/memory samples. Two implementations
// exist: Client, which talks to VictoriaLogs and VictoriaMetrics over plain
// HTTP, and MemoryStore, a bounded in-process store for tests and dev/fallback
// mode without external Victoria services.
//
// The package uses only the Go standard library. Every value derived from
// potentially user-controlled strings is escaped before it is embedded into
// LogsQL or PromQL, so arbitrary workspace, application, pod or search strings
// can never inject query syntax.
//
// Query semantics shared by every implementation:
//   - WorkspaceID and ApplicationID are mandatory on every write and query
//     (ErrMissingScope otherwise); they are the tenant scoping keys.
//   - Results are sorted chronologically ascending by timestamp, with Seq and
//     stable tiebreakers after it.
//   - Limit <= 0 means DefaultQueryLimit; any Limit above MaxQueryLimit is
//     clamped. After sorting ascending, at most Limit entries are returned:
//     log and event queries keep the oldest Limit entries (callers bound the
//     window with Since/Until/AfterSeq for forward pagination), while metric
//     queries keep the newest Limit samples in ascending CollectedAt order.
//   - Since/Until bounds are inclusive on both ends.
package victoria

import (
	"context"
	"errors"
	"time"
)

// Stream names stored in the `stream` field of VictoriaLogs entries. Build and
// runtime logs use the first two names; EventEntry.Stream must be one of the
// event streams.
const (
	StreamBuildLog           = "build_log"
	StreamRuntimeLog         = "runtime_log"
	StreamBuildEvent         = "build_event"
	StreamRuntimeObservation = "runtime_observation"
)

// Metric names exported to VictoriaMetrics for runtime observation samples.
// All three series of one sample share the labels workspace_id,
// application_id, release_id, generation and pod_uid and carry the explicit
// millisecond timestamp of the sample.
const (
	MetricCPUNanoCores          = "yumme_runtime_cpu_nano_cores"
	MetricCPUWindowMillis       = "yumme_runtime_cpu_window_millis"
	MetricMemoryWorkingSetBytes = "yumme_runtime_memory_working_set_bytes"
)

// Sizing defaults shared by every implementation.
const (
	// DefaultQueryLimit applies when a query sets Limit <= 0.
	DefaultQueryLimit = 1000
	// MaxQueryLimit caps Limit regardless of the caller-supplied value.
	MaxQueryLimit = 10000
)

var (
	// ErrMissingScope is returned when a write or query does not carry the
	// mandatory workspace and application scope.
	ErrMissingScope = errors.New("victoria: workspace_id and application_id must be set")
	// ErrInvalidStream is returned when an event write or query names a stream
	// other than StreamBuildEvent or StreamRuntimeObservation.
	ErrInvalidStream = errors.New("victoria: event stream must be build_event or runtime_observation")
	// ErrMissingTimestamp is returned when a write carries a zero timestamp;
	// log entries and samples cannot be stored without a collection time.
	ErrMissingTimestamp = errors.New("victoria: entry timestamp must be set")
	// ErrNotConfigured is returned by Client methods whose endpoint URL was
	// left empty in Config; a Client may be built with only one endpoint.
	ErrNotConfigured = errors.New("victoria: endpoint URL is not configured")
)

// BuildLogEntry is one build log chunk belonging to a build attempt. Content
// is the raw chunk text as reported by the build worker; Truncated marks
// chunks that were cut to satisfy the protocol size limit.
type BuildLogEntry struct {
	WorkspaceID   string
	ApplicationID string
	BuildID       string
	AttemptID     string
	// Seq is the chunk sequence number inside the attempt; it starts at 1 and
	// is contiguous per (AttemptID).
	Seq       int64
	Content   string
	Truncated bool
	// Timestamp is the control-plane clock time at ingestion.
	Timestamp time.Time
}

// BuildLogQuery selects build log chunks. BuildID is an optional additional
// filter; entries with Seq > AfterSeq are returned for forward pagination
// (AfterSeq = 0 disables the filter, which is equivalent for Seq starting at 1).
type BuildLogQuery struct {
	WorkspaceID   string
	ApplicationID string
	BuildID       string
	AfterSeq      int64
	Limit         int
}

// RuntimeLogEntry is one runtime container log chunk as reported by an
// authenticated worker. The log stream identity is the tuple (WorkspaceID,
// ApplicationID, EnvironmentID, DeploymentName, PodUID, Container,
// RestartCount); Seq is contiguous inside that stream and starts at 1.
type RuntimeLogEntry struct {
	WorkspaceID   string
	ApplicationID string
	// EnvironmentID optionally scopes the entry to one deployment environment.
	// Empty means legacy/unscoped for backward compatibility.
	EnvironmentID string
	// DeploymentName optionally scopes the entry to one deployment slot
	// (normalized slug, "default" for the built-in slot) of the environment.
	// Empty means legacy/unscoped for backward compatibility.
	DeploymentName string
	// ReleaseID is the release the entry is attributed to.
	ReleaseID    string
	PodUID       string
	Container    string
	RestartCount int32
	Seq          int64
	Content      string
	Truncated    bool
	Timestamp    time.Time
}

// RuntimeLogQuery selects runtime log chunks. Every non-empty field is applied
// as a filter; Search performs a case-sensitive substring match on the log
// content. Since and Until are inclusive.
type RuntimeLogQuery struct {
	WorkspaceID   string
	ApplicationID string
	// EnvironmentID optionally filters entries to one deployment environment;
	// empty matches all entries (including legacy entries without environment_id).
	EnvironmentID string
	// DeploymentName optionally filters entries to one deployment slot; empty
	// matches all entries (including legacy entries without deployment_name).
	DeploymentName string
	ReleaseID      string
	PodUID         string
	Container      string
	Search         string
	Since          time.Time
	Until          time.Time
	Limit          int
}

// EventEntry is one domain event, either from the build kernel
// (StreamBuildEvent, RefID = attempt id) or the deployment runtime observation
// kernel (StreamRuntimeObservation, RefID = operation id). Kind names the
// event type and Payload carries its structured body; Seq is contiguous
// inside (Stream, RefID) and starts at 1.
type EventEntry struct {
	Stream        string
	WorkspaceID   string
	ApplicationID string
	// EnvironmentID optionally scopes runtime observation events to one
	// deployment environment; empty means legacy/unscoped.
	EnvironmentID string
	// DeploymentName optionally scopes runtime observation events to one
	// deployment slot; empty means legacy/unscoped.
	DeploymentName string
	RefID          string
	Seq            int64
	Kind           string
	Payload        map[string]any
	Timestamp      time.Time
}

// EventQuery selects events. Stream must be empty (both event streams are
// returned) or one of StreamBuildEvent / StreamRuntimeObservation; RefID is an
// optional additional filter.
type EventQuery struct {
	Stream         string
	WorkspaceID    string
	ApplicationID  string
	EnvironmentID  string
	DeploymentName string
	RefID          string
	Limit          int
}

// RuntimeMetricSample is one runtime CPU/memory observation collected on a pod
// and reported by a worker. The idempotency key is (EnvironmentID,
// DeploymentName, PodUID, CollectedAt): the same key always denotes the same
// sample, matching the worker journal reconciliation contract.
type RuntimeMetricSample struct {
	WorkspaceID   string
	ApplicationID string
	// EnvironmentID optionally scopes the sample to one deployment environment;
	// empty means legacy/unscoped.
	EnvironmentID string
	// DeploymentName optionally scopes the sample to one deployment slot;
	// empty means legacy/unscoped.
	DeploymentName        string
	ReleaseID             string
	Generation            int64
	PodUID                string
	CPUNanoCores          int64
	CPUWindowMillis       int64
	MemoryWorkingSetBytes int64
	// CollectedAt is the worker-reported collection time; stored with
	// millisecond precision.
	CollectedAt time.Time
}

// RuntimeMetricQuery selects raw metric samples. Every non-empty field is
// applied as a filter; Since and Until bound CollectedAt inclusively. Step is
// accepted for API compatibility with downsampling-aware callers but is
// intentionally ignored: both implementations always return exact raw samples
// without downsampling loss.
type RuntimeMetricQuery struct {
	WorkspaceID   string
	ApplicationID string
	// EnvironmentID optionally filters samples to one deployment environment;
	// empty matches all samples (including legacy samples without environment_id).
	EnvironmentID string
	// DeploymentName optionally filters samples to one deployment slot;
	// empty matches all samples (including legacy samples without deployment_name).
	DeploymentName string
	ReleaseID      string
	PodUID         string
	Since          time.Time
	Until          time.Time
	Step           time.Duration
	Limit          int
}

// LogStore persists and queries build logs, runtime container logs and domain
// events. All implementations must be safe for concurrent use.
type LogStore interface {
	WriteBuildLog(ctx context.Context, entries ...BuildLogEntry) error
	QueryBuildLogs(ctx context.Context, q BuildLogQuery) ([]BuildLogEntry, error)
	WriteRuntimeLog(ctx context.Context, entries ...RuntimeLogEntry) error
	QueryRuntimeLogs(ctx context.Context, q RuntimeLogQuery) ([]RuntimeLogEntry, error)
	// LatestRuntimeLog returns the highest-seq runtime log entry for the exact
	// (workspace, app, pod, container, restartCount) stream, or (nil, nil) when
	// the stream has no stored entries.
	LatestRuntimeLog(ctx context.Context, workspaceID, applicationID, podUID, container string, restartCount int32) (*RuntimeLogEntry, error)
	WriteEvent(ctx context.Context, entries ...EventEntry) error
	QueryEvents(ctx context.Context, q EventQuery) ([]EventEntry, error)
}

// MetricStore persists and queries runtime CPU/memory samples. All
// implementations must be safe for concurrent use.
type MetricStore interface {
	WriteRuntimeMetric(ctx context.Context, samples ...RuntimeMetricSample) error
	QueryRuntimeMetrics(ctx context.Context, q RuntimeMetricQuery) ([]RuntimeMetricSample, error)
}

// Compile-time interface conformance for both implementations.
var (
	_ LogStore    = (*Client)(nil)
	_ MetricStore = (*Client)(nil)
	_ LogStore    = (*MemoryStore)(nil)
	_ MetricStore = (*MemoryStore)(nil)
)

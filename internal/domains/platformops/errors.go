package platformops

import (
	"context"
	"errors"
)

// Sentinel errors classify platform-operations failures so the ConnectRPC
// transport and the MCP entry point map them onto their respective error
// models consistently. Wrap them via typed() to attach the user-facing
// message while keeping errors.Is matching.
var (
	// ErrSystemStatusDisabled means system component observability or
	// platform self-upgrade is disabled by instance configuration.
	ErrSystemStatusDisabled = errors.New("platformops: system status disabled")
	// ErrGatewayUnavailable means the worker gateway relay is not wired on
	// this control plane.
	ErrGatewayUnavailable = errors.New("platformops: worker gateway unavailable")
	// ErrInvalidArgument rejects malformed operation input.
	ErrInvalidArgument = errors.New("platformops: invalid argument")
	// ErrNotFound mirrors a worker-reported missing target machine or workload.
	ErrNotFound = errors.New("platformops: not found")
	// ErrForbidden mirrors a worker-reported authorization rejection.
	ErrForbidden = errors.New("platformops: forbidden")
	// ErrUnavailable means the worker is offline, timed out or reported an
	// unrecoverable transient failure.
	ErrUnavailable = errors.New("platformops: unavailable")
	// ErrMigrationFailed aborts a platform upgrade after a failed database
	// migration; running services stay untouched and the failure is not
	// audited as a completed upgrade.
	ErrMigrationFailed = errors.New("platformops: migration failed")
	// ErrPreconditionFailed mirrors a worker-reported failed precondition:
	// the target state changed since the request was built (e.g. an
	// expected_node_uid mismatch) or a guard rejected the operation (e.g. an
	// unverified static BuildKit backend). Callers must refresh state before
	// retrying; the failure is never audited as a success.
	ErrPreconditionFailed = errors.New("platformops: precondition failed")
	// ErrCanceled means the caller canceled the relayed operation.
	ErrCanceled = errors.New("platformops: canceled")
	// ErrDeadlineExceeded means the relayed operation missed its deadline.
	ErrDeadlineExceeded = errors.New("platformops: deadline exceeded")
	// ErrClusterSelectorUnsupported fails closed when an explicit non-default
	// cluster_id is requested before a cluster resolver is wired; requests
	// are never silently routed to the default cluster.
	ErrClusterSelectorUnsupported = errors.New("platformops: cluster selector unsupported")
)

// typedError pairs a sentinel classification with the exact user-facing
// message. Error() renders only the message so Connect and MCP responses keep
// the historical Chinese copy verbatim, while errors.Is still matches the
// sentinel for transport-level code mapping.
type typedError struct {
	sentinel error
	message  string
}

func (e *typedError) Error() string { return e.message }
func (e *typedError) Unwrap() error { return e.sentinel }

// typed wraps a sentinel with a user-facing message.
func typed(sentinel error, message string) error {
	return &typedError{sentinel: sentinel, message: message}
}

// relayError classifies worker mTLS relay failures. Cancelation and deadline
// errors keep their original text; every other failure degrades to the
// generic offline hint without leaking relay internals.
func relayError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return typed(ErrCanceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return typed(ErrDeadlineExceeded, err.Error())
	default:
		return typed(ErrUnavailable, "运行节点的 worker 尚未在线或响应超时，请稍后重试。")
	}
}

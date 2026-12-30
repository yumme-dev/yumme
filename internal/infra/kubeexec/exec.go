// Package kubeexec runs interactive container terminals on the worker side
// (Kubernetes pods/exec via client-go tools/remotecommand). It is the execution
// kernel of the Container Web Terminal and is security-critical:
//
//   - It only executes against the application runtime namespace derived from
//     the space slug ("prod-<space_slug>"); system namespaces are denied.
//   - It only attaches to pods carrying the full Yumme ownership label set
//     (managed-by + workspace + application + deployment); a pod missing any
//     label or with mismatched identity is rejected.
//   - The shell invocation is a strict allowlist; arbitrary commands never
//     reach pods/exec.
//
// The control plane stays stateless: sessions live in worker memory, terminal
// input/output is relayed over the existing worker mTLS stream, and nothing is
// persisted to disk.
package kubeexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// Exec stream kinds, mirroring api/platform/v1/worker.proto.
const (
	KindOpen   = "OPEN"
	KindStdin  = "STDIN"
	KindResize = "RESIZE"
	KindClose  = "CLOSE"

	KindOpened = "OPENED"
	KindStdout = "STDOUT"
	KindExit   = "EXIT"
)

// Error codes surfaced on failed OPEN (no OPENED is emitted) and on EXIT.
const (
	CodeForbidden   = "FORBIDDEN"
	CodeInvalid     = "INVALID"
	CodeNotFound    = "NOT_FOUND"
	CodeUnavailable = "UNAVAILABLE"
	CodeExecFailed  = "EXEC_FAILED"
	CodeIdleTimeout = "IDLE_TIMEOUT"
	CodeShutdown    = "SHUTDOWN"
)

// TerminalMaxCols and TerminalMaxRows bound RESIZE dimensions after clamping.
const (
	TerminalMaxCols = 500
	TerminalMaxRows = 500
)

const (
	// DefaultMaxSessions bounds concurrent exec sessions per worker process.
	DefaultMaxSessions = 16
	// DefaultIdleTimeout terminates sessions with no input/output activity.
	DefaultIdleTimeout = 15 * time.Minute

	// managedBy is the ownership label value stamped by kube.Adapter on every
	// runtime pod (see kube.labelsFor); redeclared here so this package does
	// not depend on adapter internals.
	managedBy = "worker"

	// defaultCols/defaultRows are used when an OPEN carries no terminal size.
	defaultCols = 80
	defaultRows = 24

	// stdoutChunk caps each emitted STDOUT frame at 16 KiB.
	stdoutChunk = 16 << 10
	// maxStdinBytes bounds a single STDIN payload; larger payloads are truncated.
	maxStdinBytes = 64 << 10
	// stdinQueueDepth bounds queued STDIN payloads per session. The payloads
	// are drained by one dedicated writer goroutine, so the worker receive
	// loop never blocks on a slow container and no per-write goroutines are
	// spawned; surplus input is dropped when the queue is full.
	stdinQueueDepth = 64
	// resizeQueueDepth bounds queued resize events; surplus resizes are dropped.
	resizeQueueDepth = 8
)

// Sentinel errors; wireErrorCode maps them to the codes above.
var (
	// ErrForbidden denies system namespaces, invalid space slugs, pods without
	// the full ownership label set, and shell allowlist violations.
	ErrForbidden = errors.New("terminal target denied by ownership policy")
	ErrInvalid   = errors.New("terminal exec command invalid")
	ErrNotFound  = errors.New("no eligible application pod found")
	// ErrUnavailable reports the worker-side session capacity is exhausted.
	ErrUnavailable = errors.New("terminal session capacity exhausted")
)

// EmitFunc relays WorkerExecOutput frames onto the worker mTLS stream.
type EmitFunc func(*platformv1.WorkerExecOutput) error

// streamFactory builds the pods/exec transport for one session. Injectable so
// tests exercise the full lifecycle without a real apiserver.
type streamFactory func(namespace, podName, container string, command []string) (remotecommand.Executor, error)

// Options are all explicitly injected; the worker entrypoint constructs them.
type Options struct {
	// Client is the restricted in-cluster Kubernetes client.
	Client kubernetes.Interface
	// RESTConfig backs the default pods/exec transport (SPDY/WebSocket).
	RESTConfig *rest.Config
	// MaxSessions caps concurrent exec sessions; defaults to DefaultMaxSessions.
	MaxSessions int
	// IdleTimeout terminates sessions without input/output activity;
	// defaults to DefaultIdleTimeout.
	IdleTimeout time.Duration
	// StreamFactory overrides the pods/exec transport builder (tests only).
	StreamFactory streamFactory
}

// Manager owns the worker-side exec session table. Sessions are in-memory only
// and terminate with the worker process; nothing touches local disk.
type Manager struct {
	client        kubernetes.Interface
	restConfig    *rest.Config
	streamFactory streamFactory
	maxSessions   int
	idleTimeout   time.Duration

	mu       sync.Mutex
	sessions map[string]*execSession
}

// execSession is one live pods/exec stream.
type execSession struct {
	id        string
	namespace string
	podName   string
	container string

	ctx    context.Context
	cancel context.CancelFunc

	reader  io.ReadCloser  // stdin pipe reader handed to pods/exec
	stdin   io.WriteCloser // stdin pipe writer fed by the dedicated writer goroutine
	stdinCh chan []byte    // bounded STDIN queue drained by the writer goroutine
	resize  chan remotecommand.TerminalSize

	// idle fires the idle timeout; reset on every STDIN/RESIZE command.
	idle *time.Timer

	mu     sync.Mutex
	reason string
}

// NewManager validates options and returns an empty session table.
func NewManager(opts Options) (*Manager, error) {
	if opts.Client == nil {
		return nil, fmt.Errorf("%w: kubeexec requires an explicit Kubernetes client", ErrInvalid)
	}
	if opts.RESTConfig == nil && opts.StreamFactory == nil {
		return nil, fmt.Errorf("%w: kubeexec requires a REST config or an injected stream factory", ErrInvalid)
	}
	maxSessions := opts.MaxSessions
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessions
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	factory := opts.StreamFactory
	if factory == nil {
		factory = defaultStreamFactory(opts.Client, opts.RESTConfig)
	}
	return &Manager{
		client:        opts.Client,
		restConfig:    opts.RESTConfig,
		streamFactory: factory,
		maxSessions:   maxSessions,
		idleTimeout:   idleTimeout,
		sessions:      make(map[string]*execSession),
	}, nil
}

// defaultStreamFactory returns the production pods/exec transport builder:
// WebSocket exec with SPDY fallback (client-go FallbackExecutor).
func defaultStreamFactory(client kubernetes.Interface, config *rest.Config) streamFactory {
	return func(namespace, podName, container string, command []string) (remotecommand.Executor, error) {
		request := client.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(namespace).
			Name(podName).
			SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: container,
				Command:   command,
				Stdin:     true,
				Stdout:    true,
				Stderr:    false,
				TTY:       true,
			}, scheme.ParameterCodec)
		execURL := request.URL()
		spdy, spdyErr := remotecommand.NewSPDYExecutor(config, http.MethodPost, execURL)
		websocketExec, wsErr := remotecommand.NewWebSocketExecutor(config, http.MethodPost, execURL.String())
		switch {
		case spdyErr == nil && wsErr == nil:
			// Prefer WebSocket exec; fall back to SPDY when the apiserver
			// rejects the upgrade (older clusters, restrictive proxies).
			fallback, fallbackErr := remotecommand.NewFallbackExecutor(websocketExec, spdy, func(error) bool { return true })
			if fallbackErr != nil {
				return spdy, nil
			}
			return fallback, nil
		case spdyErr == nil:
			return spdy, nil
		case wsErr == nil:
			return websocketExec, nil
		default:
			return nil, spdyErr
		}
	}
}

// HandleCommand dispatches one WorkerExecCommand onto the session table.
//
// Contract for the worker stream loop: transient conditions (unknown session,
// denied target, exhausted capacity) are relayed to the browser via EXIT
// frames and reported with a nil error, so the worker control stream stays
// healthy. Only protocol-level problems (unknown kind, missing session id,
// cancelled context) return an error.
func (m *Manager) HandleCommand(ctx context.Context, cmd *platformv1.WorkerExecCommand, emit EmitFunc) error {
	if cmd == nil || emit == nil {
		return fmt.Errorf("%w: exec command and emit callback are required", ErrInvalid)
	}
	switch cmd.Kind {
	case KindOpen:
		return m.open(ctx, cmd, emit)
	case KindStdin:
		return m.stdin(ctx, cmd)
	case KindResize:
		return m.resizeSession(cmd)
	case KindClose:
		return m.closeSession(cmd)
	default:
		return fmt.Errorf("%w: unknown exec command kind %q", ErrInvalid, cmd.Kind)
	}
}

// open validates and resolves the target, registers the session (enforcing
// MaxSessions), then streams pods/exec on a background goroutine.
func (m *Manager) open(ctx context.Context, cmd *platformv1.WorkerExecCommand, emit EmitFunc) error {
	if cmd.SessionId == "" {
		return fmt.Errorf("%w: OPEN requires a session id", ErrInvalid)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	session, err := m.register(cmd.SessionId, ctx)
	if err != nil {
		_ = emit(exitFrame(cmd.SessionId, -1, wireErrorCode(err)))
		return nil
	}
	namespace, podName, container, resolveErr := m.resolveTargetPod(ctx, cmd)
	if resolveErr == nil {
		var command []string
		command, resolveErr = resolveShellCommand(cmd.Command)
		if resolveErr == nil {
			session.namespace, session.podName, session.container = namespace, podName, container
			// OPEN also seeds the terminal size so the shell starts sized.
			m.enqueueInitialSize(session, cmd.Cols, cmd.Rows)
			go m.stream(session, command, emit)
			return nil
		}
	}
	// Denial or resolution failure: release the reserved slot and relay the
	// reason to the browser. The control stream itself stays healthy.
	m.remove(session)
	_ = emit(exitFrame(cmd.SessionId, -1, wireErrorCode(resolveErr)))
	return nil
}

// stream runs pods/exec with a TTY, bounded stdout frames, stdin pipe and
// resize queue; it emits OPENED once the transport is ready and EXIT on end.
func (m *Manager) stream(session *execSession, command []string, emit EmitFunc) {
	defer m.remove(session)
	executor, err := m.streamFactory(session.namespace, session.podName, session.container, command)
	if err != nil {
		emitSessionExit(session, emit, -1, CodeExecFailed)
		return
	}
	if emitErr := emit(&platformv1.WorkerExecOutput{SessionId: session.id, Kind: KindOpened}); emitErr != nil {
		// Worker stream is gone; stop before touching the pod.
		return
	}
	streamErr := executor.StreamWithContext(session.ctx, remotecommand.StreamOptions{
		Stdin:             session.reader,
		Stdout:            &emitWriter{sessionID: session.id, emit: emit},
		Tty:               true,
		TerminalSizeQueue: session,
	})
	exitCode, code := exitStatus(streamErr, session.reasonValue())
	emitSessionExit(session, emit, exitCode, code)
}

// stdin hands one bounded payload to the session's dedicated stdin writer
// goroutine. The enqueue never blocks: when the queue is full (a container
// that stopped reading stdin), the payload is dropped and the worker control
// stream stays healthy.
func (m *Manager) stdin(_ context.Context, cmd *platformv1.WorkerExecCommand) error {
	if cmd.SessionId == "" {
		return fmt.Errorf("%w: STDIN requires a session id", ErrInvalid)
	}
	session := m.lookup(cmd.SessionId)
	if session == nil {
		// Session may have just exited; dropping the payload keeps the
		// control stream healthy while EXIT reaches the browser.
		return nil
	}
	session.touch(m.idleTimeout)
	if len(cmd.Stdin) == 0 {
		return nil
	}
	payload := cmd.Stdin
	if len(payload) > maxStdinBytes {
		payload = payload[:maxStdinBytes]
	}
	select {
	case session.stdinCh <- payload:
	default:
		// Queue full: drop this keystroke burst; the session stays alive
		// until the idle timeout or an explicit CLOSE.
	}
	return nil
}

// resizeSession clamps and enqueues one terminal resize event.
func (m *Manager) resizeSession(cmd *platformv1.WorkerExecCommand) error {
	if cmd.SessionId == "" {
		return fmt.Errorf("%w: RESIZE requires a session id", ErrInvalid)
	}
	session := m.lookup(cmd.SessionId)
	if session == nil {
		return nil
	}
	session.touch(m.idleTimeout)
	m.enqueueSize(session, cmd.Cols, cmd.Rows)
	return nil
}

// enqueueInitialSize seeds the terminal size for OPEN; zero values fall back
// to the 80x24 default so the shell starts with a usable geometry.
func (m *Manager) enqueueInitialSize(session *execSession, cols, rows uint32) {
	if cols == 0 {
		cols = defaultCols
	}
	if rows == 0 {
		rows = defaultRows
	}
	m.enqueueSize(session, cols, rows)
}

// enqueueSize clamps dimensions and drops the event when the queue is full.
func (m *Manager) enqueueSize(session *execSession, cols, rows uint32) {
	size := remotecommand.TerminalSize{
		Width:  clampDimension(cols, defaultCols, TerminalMaxCols),
		Height: clampDimension(rows, defaultRows, TerminalMaxRows),
	}
	select {
	case session.resize <- size:
	default:
		// Queue full: drop this update, the next resize wins.
	}
}

// closeSession cancels the session and closes stdin so pods/exec unwinds.
func (m *Manager) closeSession(cmd *platformv1.WorkerExecCommand) error {
	if cmd.SessionId == "" {
		return fmt.Errorf("%w: CLOSE requires a session id", ErrInvalid)
	}
	session := m.lookup(cmd.SessionId)
	if session == nil {
		// Idempotent: a duplicate CLOSE after cleanup is not a protocol error.
		return nil
	}
	session.setReason(KindClose)
	session.cancel()
	_ = session.stdin.Close()
	return nil
}

// CloseAll terminates every live session; called when the worker disconnects
// or the process shuts down. Sessions remove themselves once pods/exec ends.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	sessions := make([]*execSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.sessions = make(map[string]*execSession)
	m.mu.Unlock()
	for _, session := range sessions {
		session.setReason(CodeShutdown)
		session.cancel()
		_ = session.stdin.Close()
	}
}

// ActiveSessions reports the current session count (metrics/diagnostics).
func (m *Manager) ActiveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// register reserves capacity and inserts the session shell before pod
// resolution, so concurrent OPEN commands cannot exceed MaxSessions.
func (m *Manager) register(sessionID string, parent context.Context) (*execSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[sessionID]; exists {
		return nil, fmt.Errorf("%w: duplicate session id", ErrInvalid)
	}
	if len(m.sessions) >= m.maxSessions {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(parent)
	reader, writer := io.Pipe()
	session := &execSession{
		id:      sessionID,
		ctx:     ctx,
		cancel:  cancel,
		reader:  reader,
		stdin:   writer,
		stdinCh: make(chan []byte, stdinQueueDepth),
		resize:  make(chan remotecommand.TerminalSize, resizeQueueDepth),
		idle:    nil,
	}
	// Closing the reader when the session ends releases the pods/exec stdin
	// copier even if it is parked in Read.
	go func() {
		<-ctx.Done()
		_ = reader.Close()
	}()
	// Dedicated stdin writer: the only goroutine that writes the pipe, so
	// STDIN payloads are applied strictly in order and a blocked write can
	// never stall the worker receive loop or leak per-write goroutines. It
	// exits when the session context ends or the pipe closes (CLOSE,
	// removal, CloseAll unblock a pending Write with an error).
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case payload := <-session.stdinCh:
				if _, err := writer.Write(payload); err != nil {
					// Pipe closed: pods/exec is gone; drop queued input.
					return
				}
			}
		}
	}()
	// Idle watchdog: a plain Timer plus a draining touch() avoids the
	// AfterFunc Reset race where an already-fired callback still cancels.
	timer := time.NewTimer(m.idleTimeout)
	go func() {
		select {
		case <-timer.C:
			session.setReason(CodeIdleTimeout)
			session.cancel()
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}()
	session.idle = timer
	m.sessions[sessionID] = session
	return session, nil
}

// remove releases the reserved slot and stops the idle timer.
func (m *Manager) remove(session *execSession) {
	if session == nil {
		return
	}
	m.mu.Lock()
	if current, ok := m.sessions[session.id]; ok && current == session {
		delete(m.sessions, session.id)
	}
	m.mu.Unlock()
	if session.idle != nil {
		session.idle.Stop()
	}
	session.cancel()
	_ = session.stdin.Close()
}

func (m *Manager) lookup(sessionID string) *execSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[sessionID]
}

// resolveTargetPod enforces the ownership security gate and returns the exact
// namespace/pod/container the terminal may attach to.
//
// Security invariants:
//  1. namespace is always derived as "<env>-<space>" (defaulting to "prod");
//     system namespaces and slugs the control plane could never have created
//     are denied.
//  2. The pod must carry the full ownership label set with exact values
//     (managed-by, workspace, application, deployment). An empty deployment
//     name normalizes to the built-in "default" slot, so pods missing the
//     yumme.dev/deployment label are always denied.
//  3. An explicitly requested pod must additionally be Running; automatic
//     selection prefers Running+Ready pods and falls back to Running.
func (m *Manager) resolveTargetPod(ctx context.Context, cmd *platformv1.WorkerExecCommand) (namespace, podName, container string, err error) {
	if cmd.SpaceSlug == "" || cmd.WorkspaceId == "" || cmd.ApplicationId == "" {
		return "", "", "", fmt.Errorf("%w: space slug, workspace id and application id are required", ErrInvalid)
	}
	// Slugs violating the platform naming rules (or hitting the reserved
	// system list, which includes kube-system and yumme-system) can never
	// belong to a real space: deny before touching the cluster.
	if !naming.ValidWorkspaceSlug(cmd.SpaceSlug) {
		return "", "", "", fmt.Errorf("%w: space slug does not map to a provisioned workspace", ErrForbidden)
	}
	if cmd.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(cmd.EnvironmentSlug) {
		return "", "", "", fmt.Errorf("%w: environment slug does not map to a provisioned environment", ErrForbidden)
	}
	if cmd.DeploymentName != "" && !naming.ValidDeploymentSlug(cmd.DeploymentName) {
		return "", "", "", fmt.Errorf("%w: deployment name is invalid", ErrForbidden)
	}
	deployName := naming.NormalizeDeploymentSlug(cmd.DeploymentName)
	if len(validation.IsValidLabelValue(cmd.WorkspaceId)) != 0 || len(validation.IsValidLabelValue(cmd.ApplicationId)) != 0 {
		return "", "", "", fmt.Errorf("%w: workspace/application ids are not valid ownership labels", ErrInvalid)
	}
	namespace = kube.RuntimeNamespaceForEnv(cmd.EnvironmentSlug, cmd.SpaceSlug)
	// Defense in depth: the derivation above already validates both slugs,
	// but keep the explicit system-namespace and runtime-namespace gates so
	// this boundary is obvious to future readers and audits.
	if namespace == "yumme-system" || namespace == "kube-system" || !kube.ValidRuntimeNamespace(namespace) {
		return "", "", "", fmt.Errorf("%w: namespace %q is a protected system namespace", ErrForbidden, namespace)
	}
	ownership := labels.Set{
		kube.LabelManaged:     managedBy,
		kube.LabelWorkspace:   cmd.WorkspaceId,
		kube.LabelApplication: cmd.ApplicationId,
		kube.LabelDeployment:  deployName,
	}
	var pod *corev1.Pod
	if cmd.PodName != "" {
		fetched, getErr := m.client.CoreV1().Pods(namespace).Get(ctx, cmd.PodName, metav1.GetOptions{})
		if getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				return "", "", "", fmt.Errorf("fetch terminal pod: %w", getErr)
			}
			// Fallback: allow targeting a specific replica by Kubernetes Pod UID
			// (discovered by the console from runtime logs/metrics), strictly
			// scoped to pods matching this application's ownership labels.
			fetched = nil
			pods, listErr := m.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(ownership).String()})
			if listErr != nil {
				return "", "", "", fmt.Errorf("list terminal pods: %w", listErr)
			}
			for i := range pods.Items {
				if string(pods.Items[i].UID) == cmd.PodName {
					candidate := pods.Items[i]
					fetched = &candidate
					break
				}
			}
			if fetched == nil {
				return "", "", "", ErrNotFound
			}
		}
		if !ownsPod(fetched, ownership) || fetched.Status.Phase != corev1.PodRunning {
			return "", "", "", ErrForbidden
		}
		if !terminalAllowedPod(fetched) {
			return "", "", "", ErrForbidden
		}
		pod = fetched
	} else {
		pods, listErr := m.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(ownership).String()})
		if listErr != nil {
			return "", "", "", fmt.Errorf("list terminal pods: %w", listErr)
		}
		candidates := make([]corev1.Pod, 0, len(pods.Items))
		for i := range pods.Items {
			if terminalAllowedPod(&pods.Items[i]) {
				candidates = append(candidates, pods.Items[i])
			}
		}
		chosen := pickTerminalPod(candidates)
		if chosen == nil {
			return "", "", "", ErrNotFound
		}
		pod = chosen
	}
	// The pod object from the Get/List above already carries the spec, so no
	// second round trip is needed to resolve the container.
	var resolveErr error
	container, resolveErr = resolveContainer(pod, cmd.Container)
	if resolveErr != nil {
		return "", "", "", resolveErr
	}
	return namespace, pod.Name, container, nil
}

// resolveShellCommand maps the OPEN command onto the strict shell allowlist.
// Empty defaults to /bin/sh; anything else is rejected so arbitrary command
// injection can never reach pods/exec.
func resolveShellCommand(command []string) ([]string, error) {
	allowed := map[string]bool{"/bin/sh": true, "/bin/bash": true, "sh": true, "bash": true}
	if len(command) == 0 {
		return []string{"/bin/sh"}, nil
	}
	if len(command) == 1 && allowed[command[0]] {
		return []string{command[0]}, nil
	}
	return nil, fmt.Errorf("%w: command must be a single shell binary (sh/bash)", ErrForbidden)
}

// resolveContainer validates the requested container or falls back to the
// first container in the pod spec.
func resolveContainer(pod *corev1.Pod, requested string) (string, error) {
	if len(pod.Spec.Containers) == 0 {
		return "", fmt.Errorf("%w: pod has no containers", ErrInvalid)
	}
	if requested == "" {
		return pod.Spec.Containers[0].Name, nil
	}
	for _, candidate := range pod.Spec.Containers {
		if candidate.Name == requested {
			return requested, nil
		}
	}
	return "", fmt.Errorf("%w: container %q not found in pod", ErrInvalid, requested)
}

// ownsPod reports whether the pod carries exactly the expected ownership
// labels; missing or mismatched labels deny the attach.
func ownsPod(pod *corev1.Pod, expected labels.Set) bool {
	for key, value := range expected {
		if pod.Labels[key] != value {
			return false
		}
	}
	return true
}

// terminalAllowedPod denies terminal access to auxiliary workloads: pre-deploy
// hook pods, cron pods, and any Job-owned pod (including legacy Job-owned pods
// without a workload-role label). Regular app pods and legacy pods without
// the role label stay attachable.
func terminalAllowedPod(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	switch pod.Labels[kube.LabelWorkloadRole] {
	case kube.WorkloadRoleHook, kube.WorkloadRoleCron:
		return false
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "Job" {
			return false
		}
	}
	return true
}

// pickTerminalPod prefers the first Running+Ready pod, falling back to the
// first Running pod matching the ownership selector.
func pickTerminalPod(pods []corev1.Pod) *corev1.Pod {
	var running *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if podReady(pod) {
			return pod
		}
		if running == nil {
			running = pod
		}
	}
	return running
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// emitWriter relays pods/exec stdout as bounded STDOUT frames.
type emitWriter struct {
	sessionID string
	emit      EmitFunc
}

func (w *emitWriter) Write(p []byte) (int, error) {
	for offset := 0; offset < len(p); {
		end := min(offset+stdoutChunk, len(p))
		frameErr := w.emit(&platformv1.WorkerExecOutput{SessionId: w.sessionID, Kind: KindStdout, Data: p[offset:end]})
		if frameErr != nil {
			return offset, frameErr
		}
		offset = end
	}
	return len(p), nil
}

// touch resets the idle timer on legitimate session activity. Stop + drain
// before Reset prevents a pending tick from firing after fresh input.
func (s *execSession) touch(idleTimeout time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idle == nil {
		return
	}
	if !s.idle.Stop() {
		select {
		case <-s.idle.C:
		default:
		}
	}
	s.idle.Reset(idleTimeout)
}

// setReason records the first terminal reason for this session; later close
// paths never overwrite an already recorded reason.
func (s *execSession) setReason(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason == "" {
		s.reason = reason
	}
}

func (s *execSession) reasonValue() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// Next implements remotecommand.TerminalSizeQueue: it blocks for the next
// resize event and returns nil when the session is over.
func (s *execSession) Next() *remotecommand.TerminalSize {
	select {
	case size := <-s.resize:
		return &size
	case <-s.ctx.Done():
		return nil
	}
}

// exitStatus maps the pods/exec stream result onto an EXIT code and error code.
func exitStatus(err error, reason string) (int32, string) {
	switch {
	case err == nil:
		return 0, ""
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Session terminated locally: CLOSE is a clean exit, other reasons
		// (idle timeout, worker shutdown) surface their own codes.
		switch reason {
		case CodeIdleTimeout:
			return 0, CodeIdleTimeout
		case CodeShutdown:
			return 0, CodeShutdown
		default:
			return 0, ""
		}
	default:
		var exitErr utilexec.ExitError
		if errors.As(err, &exitErr) {
			return int32(exitErr.ExitStatus()), ""
		}
		return -1, CodeExecFailed
	}
}

// emitSessionExit emits the terminal EXIT frame, tolerating a dead stream.
func emitSessionExit(session *execSession, emit EmitFunc, exitCode int32, code string) {
	_ = emit(exitFrame(session.id, exitCode, code))
}

// exitFrame builds an EXIT output carrying exit code and error code; Data is
// reserved for STDOUT bytes and stays empty here.
func exitFrame(sessionID string, exitCode int32, code string) *platformv1.WorkerExecOutput {
	return &platformv1.WorkerExecOutput{SessionId: sessionID, Kind: KindExit, ExitCode: exitCode, ErrorCode: code}
}

// wireErrorCode maps sentinel errors onto EXIT error codes.
func wireErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrForbidden):
		return CodeForbidden
	case errors.Is(err, ErrInvalid):
		return CodeInvalid
	case errors.Is(err, ErrNotFound):
		return CodeNotFound
	case errors.Is(err, ErrUnavailable):
		return CodeUnavailable
	default:
		return CodeExecFailed
	}
}

func clampDimension(value uint32, fallback, maximum int) uint16 {
	if value == 0 {
		return uint16(fallback)
	}
	clamped := int(value)
	if clamped < 1 {
		clamped = 1
	}
	if clamped > maximum {
		clamped = maximum
	}
	return uint16(clamped)
}

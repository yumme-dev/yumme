// Package kubetunnel implements the worker-side Kubernetes pods/portforward
// tunnel adapter. It terminates tunnelproto sessions carried over the worker
// mTLS stream, enforces strict pod ownership and eligibility rules, and opens
// SPDY port-forward data streams directly to target pod ports without opening
// any host listening socket on the worker.
//
// Control plane <-> worker traffic is already protected by mTLS, so each
// session initializes tunnelproto.NewPlainCodec(sessionID) while still
// enforcing strict per-direction sequence monotonicity, header validation,
// and bounded per-stream flow control.
package kubetunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Tunnel command and output kinds, mirroring api/platform/v1/worker.proto.
const (
	KindOpen  = "OPEN"
	KindFrame = "FRAME"
	KindClose = "CLOSE"

	KindOpened = "OPENED"
	KindClosed = "CLOSED"
	KindError  = "ERROR"
)

// Error codes surfaced on WorkerTunnelOutput.ErrorCode.
const (
	CodeForbidden     = "FORBIDDEN"
	CodeInvalid       = "INVALID"
	CodeNotFound      = "NOT_FOUND"
	CodeUnavailable   = "UNAVAILABLE"
	CodeProtocolError = "PROTOCOL_ERROR"
	CodeOutOfOrder    = "OUT_OF_ORDER"
	CodeIdleTimeout   = "IDLE_TIMEOUT"
	CodeDialFailed    = "DIAL_FAILED"
	CodeShutdown      = "SHUTDOWN"
)

const (
	// DefaultMaxSessions bounds concurrent tunnel sessions per worker process.
	DefaultMaxSessions = 16
	// DefaultIdleTimeout terminates sessions with no inbound FRAME activity.
	DefaultIdleTimeout = 15 * time.Minute

	managedBy = "worker"

	// Local copies of workload-role constants so this package has zero
	// cross-branch coupling with cron/hook kube changes.
	labelWorkloadRole         = "yumme.dev/workload-role"
	workloadRolePreDeployHook = "pre-deploy-hook"
	workloadRoleCronJob       = "cronjob"

	minTargetPort = 1
	maxTargetPort = 65535
)

// Sentinel errors mapped onto wire error codes via wireErrorCode.
var (
	ErrForbidden   = errors.New("tunnel target denied by ownership policy")
	ErrInvalid     = errors.New("tunnel command invalid")
	ErrNotFound    = errors.New("no eligible application pod found")
	ErrUnavailable = errors.New("tunnel session capacity exhausted")
)

// EmitFunc delivers one WorkerTunnelOutput onto the worker mTLS stream.
type EmitFunc func(*platformv1.WorkerTunnelOutput) error

// PortForwardDialer opens a bidirectional byte stream directly to (podName, port)
// in namespace without binding any host port on the worker.
type PortForwardDialer func(ctx context.Context, namespace, podName string, port int32) (io.ReadWriteCloser, error)

// Options configures a Manager. Client is required; either DialTarget or
// RestConfig must be provided.
type Options struct {
	Client      kubernetes.Interface
	RestConfig  *rest.Config
	MaxSessions int
	IdleTimeout time.Duration
	DialTarget  PortForwardDialer
}

// Manager owns the worker-side in-memory tunnel session table. Nothing is
// written to local disk.
type Manager struct {
	client      kubernetes.Interface
	dialTarget  PortForwardDialer
	maxSessions int
	idleTimeout time.Duration

	mu         sync.Mutex
	sessions   map[string]*tunnelSession
	teardownWG sync.WaitGroup
}

type tunnelSession struct {
	id        string
	namespace string
	podName   string
	port      int32

	ctx      context.Context
	cancel   context.CancelFunc
	emit     *safeEmitter
	activity chan struct{} // buffered (cap 1); signals frame activity to idle watchdog

	mu     sync.Mutex
	mux    *tunnelproto.Mux
	closed bool

	closeOnce sync.Once
	wg        sync.WaitGroup
}

type safeEmitter struct {
	mu sync.Mutex
	fn EmitFunc
}

func (e *safeEmitter) send(out *platformv1.WorkerTunnelOutput) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fn(out)
}

// NewManager validates options and returns an empty session manager.
func NewManager(opts Options) (*Manager, error) {
	if opts.Client == nil {
		return nil, fmt.Errorf("%w: kubetunnel requires a Kubernetes client", ErrInvalid)
	}
	if opts.RestConfig == nil && opts.DialTarget == nil {
		return nil, fmt.Errorf("%w: kubetunnel requires a REST config or DialTarget hook", ErrInvalid)
	}
	maxSessions := opts.MaxSessions
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessions
	}
	if maxSessions < 0 {
		return nil, fmt.Errorf("%w: MaxSessions must be positive", ErrInvalid)
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	if idleTimeout < 0 {
		return nil, fmt.Errorf("%w: IdleTimeout must be positive", ErrInvalid)
	}
	dialer := opts.DialTarget
	if dialer == nil {
		dialer = newSPDYPortForwardDialer(opts.Client, opts.RestConfig)
	}
	return &Manager{
		client:      opts.Client,
		dialTarget:  dialer,
		maxSessions: maxSessions,
		idleTimeout: idleTimeout,
		sessions:    make(map[string]*tunnelSession),
	}, nil
}

// Handle dispatches one WorkerTunnelCommand onto the session table.
//
// Policy denials, invalid OPEN parameters, capacity exhaustion, and per-session
// protocol errors are reported via WorkerTunnelOutput ERROR frames and return
// nil so the worker mTLS control stream stays healthy.
func (m *Manager) Handle(ctx context.Context, cmd *platformv1.WorkerTunnelCommand, emit EmitFunc) error {
	if cmd == nil || emit == nil {
		return fmt.Errorf("%w: tunnel command and emit callback are required", ErrInvalid)
	}
	switch cmd.Kind {
	case KindOpen:
		return m.handleOpen(ctx, cmd, emit)
	case KindFrame:
		return m.handleFrame(cmd)
	case KindClose:
		return m.handleClose(cmd)
	default:
		if cmd.SessionId != "" {
			_ = emit(errorOutput(cmd.SessionId, CodeInvalid, "unknown tunnel command kind"))
			return nil
		}
		return fmt.Errorf("%w: unknown tunnel command kind %q", ErrInvalid, cmd.Kind)
	}
}

func (m *Manager) handleOpen(ctx context.Context, cmd *platformv1.WorkerTunnelCommand, emit EmitFunc) error {
	if cmd.SessionId == "" {
		_ = emit(errorOutput("", CodeInvalid, "session id is required"))
		return nil
	}
	if ctx.Err() != nil {
		_ = emit(errorOutput(cmd.SessionId, CodeShutdown, "context cancelled"))
		return nil
	}
	if err := validateOpenParams(cmd); err != nil {
		_ = emit(errorOutput(cmd.SessionId, wireErrorCode(err), safeMessage(err)))
		return nil
	}

	emitter := &safeEmitter{fn: emit}
	session, err := m.reserve(ctx, cmd.SessionId, emitter)
	if err != nil {
		_ = emitter.send(errorOutput(cmd.SessionId, wireErrorCode(err), safeMessage(err)))
		return nil
	}

	namespace, podName, resolveErr := m.resolveTargetPod(ctx, cmd)
	if resolveErr != nil {
		m.release(session)
		_ = emitter.send(errorOutput(cmd.SessionId, wireErrorCode(resolveErr), safeMessage(resolveErr)))
		return nil
	}

	codec, err := tunnelproto.NewPlainCodec(cmd.SessionId)
	if err != nil {
		m.release(session)
		_ = emitter.send(errorOutput(cmd.SessionId, CodeInvalid, "invalid session id"))
		return nil
	}

	session.namespace = namespace
	session.podName = podName
	session.port = cmd.TargetPort

	mux, err := tunnelproto.NewMux(tunnelproto.MuxConfig{
		Codec:     codec,
		Direction: tunnelproto.DirectionWorkerToClient,
		Send: func(frameBytes []byte) error {
			return emitter.send(&platformv1.WorkerTunnelOutput{
				SessionId: session.id,
				Kind:      KindFrame,
				Frame:     frameBytes,
			})
		},
		OnStream: func(stream *tunnelproto.Stream) {
			m.bridgeStream(session, stream)
		},
	})
	if err != nil {
		m.release(session)
		_ = emitter.send(errorOutput(cmd.SessionId, CodeProtocolError, "failed to initialize tunnel mux"))
		return nil
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		_ = mux.Close()
		m.release(session)
		return nil
	}
	session.mux = mux
	session.mu.Unlock()

	if err := emitter.send(&platformv1.WorkerTunnelOutput{
		SessionId: session.id,
		Kind:      KindOpened,
	}); err != nil {
		m.terminateSession(session, "", "")
		return nil
	}

	// Start idle watchdog and remote-close watcher once the session is live.
	session.startWatchers(m, m.idleTimeout)
	return nil
}

func (m *Manager) handleFrame(cmd *platformv1.WorkerTunnelCommand) error {
	if cmd.SessionId == "" {
		return nil
	}
	session := m.lookup(cmd.SessionId)
	if session == nil {
		// Late frame for an already-closed session; ignore cleanly.
		return nil
	}
	session.mu.Lock()
	mux := session.mux
	closed := session.closed
	session.mu.Unlock()
	if closed {
		return nil
	}
	if mux == nil {
		// OPEN is still resolving; reject frame without corrupting the session.
		_ = session.emit.send(errorOutput(session.id, CodeInvalid, "session is not open yet"))
		m.terminateSession(session, "", "")
		return nil
	}

	session.touch()
	if err := mux.Receive(cmd.Frame); err != nil {
		if errors.Is(err, tunnelproto.ErrClosed) {
			m.terminateSession(session, KindClosed, "")
			return nil
		}
		code := CodeProtocolError
		if errors.Is(err, tunnelproto.ErrOutOfOrder) {
			code = CodeOutOfOrder
		}
		_ = session.emit.send(errorOutput(session.id, code, safeMessage(err)))
		m.terminateSession(session, "", "")
		return nil
	}
	return nil
}

func (m *Manager) handleClose(cmd *platformv1.WorkerTunnelCommand) error {
	if cmd.SessionId == "" {
		return nil
	}
	session := m.lookup(cmd.SessionId)
	if session == nil {
		return nil
	}
	m.terminateSession(session, KindClosed, "")
	return nil
}

// CloseAll terminates every active session and waits for session watchers,
// stream bridges, and async teardown goroutines to unwind.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	sessions := make([]*tunnelSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessions = make(map[string]*tunnelSession)
	m.mu.Unlock()

	for _, s := range sessions {
		s.terminate(KindClosed, CodeShutdown)
	}
	m.teardownWG.Wait()
}

// ActiveSessions reports the number of currently active (or opening) sessions.
func (m *Manager) ActiveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

func (m *Manager) reserve(parent context.Context, sessionID string, emit *safeEmitter) (*tunnelSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[sessionID]; exists {
		return nil, fmt.Errorf("%w: duplicate session id", ErrInvalid)
	}
	if len(m.sessions) >= m.maxSessions {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(parent)
	s := &tunnelSession{
		id:       sessionID,
		ctx:      ctx,
		cancel:   cancel,
		emit:     emit,
		activity: make(chan struct{}, 1),
	}
	m.sessions[sessionID] = s
	return s, nil
}

func (m *Manager) release(s *tunnelSession) {
	m.mu.Lock()
	if cur, ok := m.sessions[s.id]; ok && cur == s {
		delete(m.sessions, s.id)
	}
	m.mu.Unlock()

	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	s.cancel()
}

func (m *Manager) spawnTerminate(s *tunnelSession, emitKind, errCode string) {
	m.teardownWG.Add(1)
	go func() {
		defer m.teardownWG.Done()
		m.terminateSession(s, emitKind, errCode)
	}()
}

func (m *Manager) lookup(sessionID string) *tunnelSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[sessionID]
}

func (m *Manager) terminateSession(s *tunnelSession, emitKind, errCode string) {
	m.mu.Lock()
	if cur, ok := m.sessions[s.id]; ok && cur == s {
		delete(m.sessions, s.id)
	}
	m.mu.Unlock()

	s.terminate(emitKind, errCode)
}

func (s *tunnelSession) terminate(emitKind, errCode string) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		mux := s.mux
		s.mu.Unlock()

		s.cancel()
		if mux != nil {
			_ = mux.Close()
		}
		switch emitKind {
		case KindClosed:
			_ = s.emit.send(&platformv1.WorkerTunnelOutput{
				SessionId: s.id,
				Kind:      KindClosed,
				ErrorCode: errCode,
			})
		case KindError:
			_ = s.emit.send(errorOutput(s.id, errCode, "session closed"))
		}
	})
	s.wg.Wait()
}

func (s *tunnelSession) startWatchers(m *Manager, idleTimeout time.Duration) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	mux := s.mux
	s.mu.Unlock()

	// Idle timeout watchdog: this goroutine owns timer exclusively; touch()
	// signals activity via the buffered channel to avoid concurrent Timer calls.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		timer := time.NewTimer(idleTimeout)
		defer func() {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}()
		for {
			select {
			case <-s.activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				m.spawnTerminate(s, KindError, CodeIdleTimeout)
				return
			case <-s.ctx.Done():
				return
			}
		}
	}()

	// Watch for remote FrameSessionClose closing the mux.
	if mux != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			select {
			case <-mux.Done():
				// Spawn tracked teardown out-of-band so s.wg.Wait inside
				// terminate does not deadlock against this watcher goroutine.
				m.spawnTerminate(s, KindClosed, "")
			case <-s.ctx.Done():
			}
		}()
	}
}

func (s *tunnelSession) touch() {
	select {
	case s.activity <- struct{}{}:
	default:
	}
}

func (m *Manager) bridgeStream(session *tunnelSession, stream *tunnelproto.Stream) {
	target, err := m.dialTarget(session.ctx, session.namespace, session.podName, session.port)
	if err != nil {
		stream.Reset(tunnelproto.ResetCodeDialFailed)
		return
	}
	defer func() { _ = target.Close() }()

	// Closing target on session cancellation unblocks io.Copy immediately.
	stopClose := make(chan struct{})
	var closeOnce sync.Once
	closeTarget := func() {
		closeOnce.Do(func() { _ = target.Close() })
	}
	go func() {
		select {
		case <-session.ctx.Done():
			closeTarget()
		case <-stopClose:
		}
	}()

	type halfCloser interface {
		CloseWrite() error
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// Client stream -> target pod.
	go func() {
		defer wg.Done()
		_, copyErr := io.Copy(target, stream)
		if copyErr != nil {
			closeTarget()
			stream.Reset(tunnelproto.ResetCodeCancelled)
			return
		}
		if hc, ok := target.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()

	// Target pod -> client stream.
	go func() {
		defer wg.Done()
		_, copyErr := io.Copy(stream, target)
		if copyErr != nil {
			closeTarget()
			stream.Reset(tunnelproto.ResetCodeCancelled)
			return
		}
		_ = stream.CloseWrite()
	}()

	wg.Wait()
	close(stopClose)
	closeTarget()
}

func validateOpenParams(cmd *platformv1.WorkerTunnelCommand) error {
	if cmd.WorkspaceId == "" || cmd.ApplicationId == "" || cmd.SpaceSlug == "" {
		return fmt.Errorf("%w: workspace id, application id and space slug are required", ErrInvalid)
	}
	if cmd.TargetPort < minTargetPort || cmd.TargetPort > maxTargetPort {
		return fmt.Errorf("%w: target port must be in 1..65535", ErrInvalid)
	}
	if len(validation.IsValidLabelValue(cmd.WorkspaceId)) != 0 || len(validation.IsValidLabelValue(cmd.ApplicationId)) != 0 {
		return fmt.Errorf("%w: workspace/application ids are not valid label values", ErrInvalid)
	}
	if !naming.ValidWorkspaceSlug(cmd.SpaceSlug) {
		return fmt.Errorf("%w: space slug does not map to a provisioned workspace", ErrForbidden)
	}
	if cmd.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(cmd.EnvironmentSlug) {
		return fmt.Errorf("%w: environment slug does not map to a provisioned environment", ErrForbidden)
	}
	if cmd.DeploymentName != "" && !naming.ValidDeploymentSlug(cmd.DeploymentName) {
		return fmt.Errorf("%w: deployment name is invalid", ErrForbidden)
	}
	return nil
}

func (m *Manager) resolveTargetPod(ctx context.Context, cmd *platformv1.WorkerTunnelCommand) (string, string, error) {
	namespace := kube.RuntimeNamespaceForEnv(cmd.EnvironmentSlug, cmd.SpaceSlug)
	if !kube.ValidRuntimeNamespace(namespace) {
		return "", "", fmt.Errorf("%w: namespace %q is not a valid runtime namespace", ErrForbidden, namespace)
	}

	deployName := naming.NormalizeDeploymentSlug(cmd.DeploymentName)
	ownership := labels.Set{
		kube.LabelManaged:     managedBy,
		kube.LabelWorkspace:   cmd.WorkspaceId,
		kube.LabelApplication: cmd.ApplicationId,
		kube.LabelDeployment:  deployName,
	}

	pods, err := m.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(ownership).String(),
	})
	if err != nil {
		return "", "", fmt.Errorf("list tunnel pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return "", "", ErrNotFound
	}

	var firstErr error
	for i := range pods.Items {
		pod := &pods.Items[i]
		if checkErr := m.verifyPodEligible(ctx, namespace, pod, ownership, cmd.TargetPort); checkErr != nil {
			if firstErr == nil || errors.Is(checkErr, ErrForbidden) {
				firstErr = checkErr
			}
			continue
		}
		return namespace, pod.Name, nil
	}
	if firstErr != nil {
		return "", "", firstErr
	}
	return "", "", ErrNotFound
}

func (m *Manager) verifyPodEligible(ctx context.Context, namespace string, pod *corev1.Pod, ownership labels.Set, targetPort int32) error {
	if !ownsLabels(pod.Labels, ownership) {
		return fmt.Errorf("%w: pod ownership labels mismatch", ErrForbidden)
	}
	if isForbiddenWorkloadRole(pod.Labels) {
		return fmt.Errorf("%w: workload role is not eligible for tunneling", ErrForbidden)
	}
	if hasJobOwner(pod.OwnerReferences) {
		return fmt.Errorf("%w: job-owned pod is not eligible for tunneling", ErrForbidden)
	}
	if pod.Spec.HostNetwork {
		return fmt.Errorf("%w: hostNetwork pod is not eligible for tunneling", ErrForbidden)
	}
	if pod.DeletionTimestamp != nil {
		return fmt.Errorf("%w: pod is terminating", ErrForbidden)
	}
	if pod.Status.Phase != corev1.PodRunning || !podReady(pod) {
		return fmt.Errorf("%w: pod is not running and ready", ErrForbidden)
	}
	if err := m.verifyDeploymentOwnerChain(ctx, namespace, pod, ownership); err != nil {
		return err
	}
	if !portDeclared(pod, targetPort) {
		return fmt.Errorf("%w: target port %d is not declared on any container", ErrForbidden, targetPort)
	}
	return nil
}

func (m *Manager) verifyDeploymentOwnerChain(ctx context.Context, namespace string, pod *corev1.Pod, ownership labels.Set) error {
	rsRef := controllerOwnerRef(pod.OwnerReferences, "ReplicaSet")
	if rsRef == nil || rsRef.Name == "" {
		return fmt.Errorf("%w: pod is missing controller ReplicaSet owner", ErrForbidden)
	}
	rs, err := m.client.AppsV1().ReplicaSets(namespace).Get(ctx, rsRef.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w: owning ReplicaSet not accessible", ErrForbidden)
	}
	if rsRef.UID != "" && rs.UID != rsRef.UID {
		return fmt.Errorf("%w: ReplicaSet UID mismatch", ErrForbidden)
	}
	if !ownsLabels(rs.Labels, ownership) || isForbiddenWorkloadRole(rs.Labels) {
		return fmt.Errorf("%w: ReplicaSet ownership labels mismatch", ErrForbidden)
	}
	if hasJobOwner(rs.OwnerReferences) {
		return fmt.Errorf("%w: ReplicaSet has Job owner", ErrForbidden)
	}

	depRef := controllerOwnerRef(rs.OwnerReferences, "Deployment")
	if depRef == nil || depRef.Name == "" {
		return fmt.Errorf("%w: ReplicaSet is missing controller Deployment owner", ErrForbidden)
	}
	dep, err := m.client.AppsV1().Deployments(namespace).Get(ctx, depRef.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w: owning Deployment not accessible", ErrForbidden)
	}
	if depRef.UID != "" && dep.UID != depRef.UID {
		return fmt.Errorf("%w: Deployment UID mismatch", ErrForbidden)
	}
	if !ownsLabels(dep.Labels, ownership) || isForbiddenWorkloadRole(dep.Labels) {
		return fmt.Errorf("%w: Deployment ownership labels mismatch", ErrForbidden)
	}
	return nil
}

func ownsLabels(actual map[string]string, expected labels.Set) bool {
	for k, v := range expected {
		if actual[k] != v {
			return false
		}
	}
	return true
}

func isForbiddenWorkloadRole(actual map[string]string) bool {
	role := actual[labelWorkloadRole]
	return role == workloadRolePreDeployHook || role == workloadRoleCronJob
}

func hasJobOwner(refs []metav1.OwnerReference) bool {
	for _, ref := range refs {
		if ref.Kind == "Job" {
			return true
		}
	}
	return false
}

func controllerOwnerRef(refs []metav1.OwnerReference, kind string) *metav1.OwnerReference {
	for i := range refs {
		ref := &refs[i]
		if ref.Controller != nil && *ref.Controller && ref.Kind == kind {
			return ref
		}
	}
	return nil
}

func podReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func portDeclared(pod *corev1.Pod, targetPort int32) bool {
	for _, container := range pod.Spec.Containers {
		for _, port := range container.Ports {
			if port.ContainerPort == targetPort {
				return true
			}
		}
	}
	return false
}

func errorOutput(sessionID, code, message string) *platformv1.WorkerTunnelOutput {
	return &platformv1.WorkerTunnelOutput{
		SessionId: sessionID,
		Kind:      KindError,
		ErrorCode: code,
		Message:   message,
	}
}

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
		return CodeDialFailed
	}
}

func safeMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrForbidden),
		errors.Is(err, ErrInvalid),
		errors.Is(err, ErrNotFound),
		errors.Is(err, ErrUnavailable),
		errors.Is(err, tunnelproto.ErrOutOfOrder),
		errors.Is(err, tunnelproto.ErrInvalidFrame),
		errors.Is(err, tunnelproto.ErrAuthFailed):
		return err.Error()
	default:
		return "tunnel error"
	}
}

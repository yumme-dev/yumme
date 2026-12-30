package kubetunnel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	testNS         = "prod-team"
	testSpaceSlug  = "team"
	testEnvSlug    = "prod"
	testWorkspace  = "ws-1"
	testApp        = "app-1"
	testDeploySlot = "default"
	testDepName    = "web-default"
	testRSName     = "web-default-rs"
	testPodName    = "web-default-pod"
	testDepUID     = types.UID("dep-uid-1")
	testRSUID      = types.UID("rs-uid-1")
	testPort       = int32(8080)
)

func boolPtr(v bool) *bool { return &v }

func ownershipLabels() map[string]string {
	return map[string]string{
		kube.LabelManaged:     managedBy,
		kube.LabelWorkspace:   testWorkspace,
		kube.LabelApplication: testApp,
		kube.LabelDeployment:  testDeploySlot,
	}
}

func cloneLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func validObjects() (*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testDepName,
			Namespace: testNS,
			UID:       testDepUID,
			Labels:    cloneLabels(ownershipLabels()),
		},
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testRSName,
			Namespace: testNS,
			UID:       testRSUID,
			Labels:    cloneLabels(ownershipLabels()),
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind:       "Deployment",
					Name:       testDepName,
					UID:        testDepUID,
					Controller: boolPtr(true),
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: testNS,
			Labels:    cloneLabels(ownershipLabels()),
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind:       "ReplicaSet",
					Name:       testRSName,
					UID:        testRSUID,
					Controller: boolPtr(true),
				},
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					Ports: []corev1.ContainerPort{
						{ContainerPort: testPort},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	return dep, rs, pod
}

func validOpenCmd(sessionID string) *platformv1.WorkerTunnelCommand {
	return &platformv1.WorkerTunnelCommand{
		SessionId:       sessionID,
		Kind:            KindOpen,
		WorkspaceId:     testWorkspace,
		ApplicationId:   testApp,
		SpaceSlug:       testSpaceSlug,
		EnvironmentSlug: testEnvSlug,
		DeploymentName:  testDeploySlot,
		TargetPort:      testPort,
	}
}

type outputCollector struct {
	mu   sync.Mutex
	msgs []*platformv1.WorkerTunnelOutput
	ch   chan *platformv1.WorkerTunnelOutput
}

func newOutputCollector() *outputCollector {
	return &outputCollector{ch: make(chan *platformv1.WorkerTunnelOutput, 256)}
}

func (c *outputCollector) emit(out *platformv1.WorkerTunnelOutput) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, out)
	c.mu.Unlock()
	select {
	case c.ch <- out:
	default:
	}
	return nil
}

func (c *outputCollector) list() []*platformv1.WorkerTunnelOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*platformv1.WorkerTunnelOutput, len(c.msgs))
	copy(out, c.msgs)
	return out
}

func (c *outputCollector) waitForKind(t *testing.T, kind string) *platformv1.WorkerTunnelOutput {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-c.ch:
			if msg.Kind == kind {
				return msg
			}
		case <-deadline:
			t.Fatalf("timed out waiting for output kind %q; saw %d outputs", kind, len(c.list()))
		}
	}
}

func startTCPEchoServer(t *testing.T) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func noopDialer(context.Context, string, string, int32) (io.ReadWriteCloser, error) {
	return nil, errors.New("unexpected dial")
}

func TestOwnershipDenialMatrix(t *testing.T) {
	now := metav1.Now()

	cases := []struct {
		name     string
		setup    func(*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod) []runtime.Object
		mutate   func(*platformv1.WorkerTunnelCommand)
		wantCode string
	}{
		{
			name:     "wrong workspace",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.WorkspaceId = "ws-other" },
			wantCode: CodeNotFound,
		},
		{
			name:     "wrong application",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.ApplicationId = "app-other" },
			wantCode: CodeNotFound,
		},
		{
			name:     "wrong deployment slot",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.DeploymentName = "canary" },
			wantCode: CodeNotFound,
		},
		{
			name:     "system namespace kube-system",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.SpaceSlug = "kube-system" },
			wantCode: CodeForbidden,
		},
		{
			name:     "system namespace yumme-system",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.SpaceSlug = "yumme-system" },
			wantCode: CodeForbidden,
		},
		{
			name:     "invalid port zero",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.TargetPort = 0 },
			wantCode: CodeInvalid,
		},
		{
			name:     "invalid port overflow",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.TargetPort = 65536 },
			wantCode: CodeInvalid,
		},
		{
			name:     "missing required space slug",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.SpaceSlug = "" },
			wantCode: CodeInvalid,
		},
		{
			name: "pre-deploy-hook pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.Labels[labelWorkloadRole] = workloadRolePreDeployHook
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "cronjob pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.Labels[labelWorkloadRole] = workloadRoleCronJob
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "job-owned pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.OwnerReferences = append(p.OwnerReferences, metav1.OwnerReference{
					Kind: "Job", Name: "migrate-job", UID: "job-uid",
				})
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "hostNetwork pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.Spec.HostNetwork = true
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "unready pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.Status.Conditions = []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				}
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "pending pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.Status.Phase = corev1.PodPending
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "deleting pod denied",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.DeletionTimestamp = &now
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name:     "undeclared port denied",
			mutate:   func(c *platformv1.WorkerTunnelCommand) { c.TargetPort = 9090 },
			wantCode: CodeForbidden,
		},
		{
			name: "missing replicaset owner chain",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				p.OwnerReferences = nil
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "missing deployment owner on replicaset",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				r.OwnerReferences = nil
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "replicaset label mismatch",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				r.Labels[kube.LabelWorkspace] = "ws-evil"
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "deployment label mismatch",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				d.Labels[kube.LabelApplication] = "app-evil"
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "deployment uid mismatch",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				d.UID = types.UID("different-uid")
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "replicaset empty uid fails closed",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				r.UID = ""
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "deployment empty uid fails closed",
			setup: func(d *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				d.UID = ""
				return []runtime.Object{d, r, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "missing replicaset object",
			setup: func(d *appsv1.Deployment, _ *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				return []runtime.Object{d, p}
			},
			wantCode: CodeForbidden,
		},
		{
			name: "missing deployment object",
			setup: func(_ *appsv1.Deployment, r *appsv1.ReplicaSet, p *corev1.Pod) []runtime.Object {
				return []runtime.Object{r, p}
			},
			wantCode: CodeForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dep, rs, pod := validObjects()
			objs := []runtime.Object{dep, rs, pod}
			if tc.setup != nil {
				objs = tc.setup(dep, rs, pod)
			}
			client := fake.NewClientset(objs...)
			mgr, err := NewManager(Options{Client: client, DialTarget: noopDialer})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.CloseAll()

			cmd := validOpenCmd("sess-deny")
			if tc.mutate != nil {
				tc.mutate(cmd)
			}
			out := newOutputCollector()
			if err := mgr.Handle(context.Background(), cmd, out.emit); err != nil {
				t.Fatalf("Handle must return nil on denial, got %v", err)
			}
			msgs := out.list()
			if len(msgs) != 1 || msgs[0].Kind != KindError {
				t.Fatalf("expected single ERROR output, got %+v", msgs)
			}
			if msgs[0].ErrorCode != tc.wantCode {
				t.Fatalf("error code = %q, want %q (msg=%q)", msgs[0].ErrorCode, tc.wantCode, msgs[0].Message)
			}
			if mgr.ActiveSessions() != 0 {
				t.Fatalf("session slot leaked after denial: %d", mgr.ActiveSessions())
			}
		})
	}
}

func TestMultiStreamEchoOverFakeDialer(t *testing.T) {
	echoAddr := startTCPEchoServer(t)
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)

	var dialCount int
	var dialMu sync.Mutex
	mgr, err := NewManager(Options{
		Client: client,
		DialTarget: func(ctx context.Context, namespace, podName string, port int32) (io.ReadWriteCloser, error) {
			if namespace != testNS || podName != testPodName || port != testPort {
				t.Errorf("unexpected dial target %s/%s:%d", namespace, podName, port)
			}
			dialMu.Lock()
			dialCount++
			dialMu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.CloseAll()

	const sessionID = "sess-echo"
	ctx := context.Background()

	var clientMux *tunnelproto.Mux
	emit := func(out *platformv1.WorkerTunnelOutput) error {
		switch out.Kind {
		case KindFrame:
			if clientMux != nil {
				return clientMux.Receive(out.Frame)
			}
		}
		return nil
	}

	collector := newOutputCollector()
	muxReady := make(chan struct{})
	combinedEmit := func(out *platformv1.WorkerTunnelOutput) error {
		_ = collector.emit(out)
		if out.Kind == KindFrame {
			<-muxReady
			return clientMux.Receive(out.Frame)
		}
		return nil
	}

	clientCodec, err := tunnelproto.NewPlainCodec(sessionID)
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}
	clientMux, err = tunnelproto.NewMux(tunnelproto.MuxConfig{
		Codec:     clientCodec,
		Direction: tunnelproto.DirectionClientToWorker,
		Send: func(frame []byte) error {
			return mgr.Handle(ctx, &platformv1.WorkerTunnelCommand{
				SessionId: sessionID,
				Kind:      KindFrame,
				Frame:     frame,
			}, combinedEmit)
		},
	})
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}
	close(muxReady)
	_ = emit

	if err := mgr.Handle(ctx, validOpenCmd(sessionID), combinedEmit); err != nil {
		t.Fatalf("OPEN: %v", err)
	}
	collector.waitForKind(t, KindOpened)
	if mgr.ActiveSessions() != 1 {
		t.Fatalf("active sessions = %d, want 1", mgr.ActiveSessions())
	}

	const numStreams = 8
	var wg sync.WaitGroup
	for i := 0; i < numStreams; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := clientMux.OpenStream()
			if err != nil {
				t.Errorf("OpenStream[%d]: %v", i, err)
				return
			}
			payload := bytes.Repeat([]byte{byte('A' + i)}, 48*1024+i*128)
			errCh := make(chan error, 1)
			go func() {
				_, werr := s.Write(payload)
				if werr == nil {
					werr = s.CloseWrite()
				}
				errCh <- werr
			}()
			got, rerr := io.ReadAll(s)
			if werr := <-errCh; werr != nil {
				t.Errorf("stream %d write: %v", i, werr)
				return
			}
			if rerr != nil {
				t.Errorf("stream %d read: %v", i, rerr)
				return
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("stream %d echo mismatch: got %d bytes, want %d", i, len(got), len(payload))
			}
		}(i)
	}
	wg.Wait()

	dialMu.Lock()
	if dialCount != numStreams {
		t.Fatalf("dialCount = %d, want %d", dialCount, numStreams)
	}
	dialMu.Unlock()

	if err := clientMux.Close(); err != nil {
		t.Fatalf("clientMux.Close: %v", err)
	}
	collector.waitForKind(t, KindClosed)
	deadline := time.Now().Add(3 * time.Second)
	for mgr.ActiveSessions() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("active sessions after close = %d, want 0", mgr.ActiveSessions())
	}
}

func TestSessionCapAndIdempotentCloseAndCloseAll(t *testing.T) {
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)
	mgr, err := NewManager(Options{
		Client:      client,
		MaxSessions: 2,
		DialTarget:  noopDialer,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	out := newOutputCollector()
	for _, id := range []string{"s1", "s2"} {
		if err := mgr.Handle(context.Background(), validOpenCmd(id), out.emit); err != nil {
			t.Fatalf("OPEN %s: %v", id, err)
		}
	}
	// Duplicate ID rejected without disturbing live session.
	if err := mgr.Handle(context.Background(), validOpenCmd("s1"), out.emit); err != nil {
		t.Fatalf("dup OPEN: %v", err)
	}
	// Third distinct session exceeds MaxSessions.
	if err := mgr.Handle(context.Background(), validOpenCmd("s3"), out.emit); err != nil {
		t.Fatalf("cap OPEN: %v", err)
	}
	if mgr.ActiveSessions() != 2 {
		t.Fatalf("active sessions = %d, want 2", mgr.ActiveSessions())
	}
	msgs := out.list()
	if msgs[2].Kind != KindError || msgs[2].ErrorCode != CodeInvalid {
		t.Fatalf("dup OPEN output = %+v, want ERROR/%s", msgs[2], CodeInvalid)
	}
	if msgs[3].Kind != KindError || msgs[3].ErrorCode != CodeUnavailable {
		t.Fatalf("cap OPEN output = %+v, want ERROR/%s", msgs[3], CodeUnavailable)
	}

	// Idempotent CLOSE on s1.
	closeCmd := &platformv1.WorkerTunnelCommand{SessionId: "s1", Kind: KindClose}
	if err := mgr.Handle(context.Background(), closeCmd, out.emit); err != nil {
		t.Fatalf("first CLOSE: %v", err)
	}
	if err := mgr.Handle(context.Background(), closeCmd, out.emit); err != nil {
		t.Fatalf("second CLOSE: %v", err)
	}
	if mgr.ActiveSessions() != 1 {
		t.Fatalf("active sessions after closing s1 = %d, want 1", mgr.ActiveSessions())
	}

	// CloseAll tears down remaining session s2.
	mgr.CloseAll()
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("active sessions after CloseAll = %d, want 0", mgr.ActiveSessions())
	}
}

func TestIdleTimeoutEnforced(t *testing.T) {
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)
	mgr, err := NewManager(Options{
		Client:      client,
		IdleTimeout: 60 * time.Millisecond,
		DialTarget:  noopDialer,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.CloseAll()

	out := newOutputCollector()
	if err := mgr.Handle(context.Background(), validOpenCmd("s-idle"), out.emit); err != nil {
		t.Fatalf("OPEN: %v", err)
	}
	msg := out.waitForKind(t, KindError)
	if msg.ErrorCode != CodeIdleTimeout {
		t.Fatalf("error code = %q, want %q", msg.ErrorCode, CodeIdleTimeout)
	}
	deadline := time.Now().Add(2 * time.Second)
	for mgr.ActiveSessions() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("idle session was not removed: %d", mgr.ActiveSessions())
	}
}

func TestIdleTimerConcurrentActivityRace(t *testing.T) {
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)
	mgr, err := NewManager(Options{
		Client:      client,
		IdleTimeout: 35 * time.Millisecond,
		DialTarget:  noopDialer,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.CloseAll()

	const sessionID = "s-idle-race"
	out := newOutputCollector()
	if err := mgr.Handle(context.Background(), validOpenCmd(sessionID), out.emit); err != nil {
		t.Fatalf("OPEN: %v", err)
	}
	out.waitForKind(t, KindOpened)

	clientCodec, err := tunnelproto.NewPlainCodec(sessionID)
	if err != nil {
		t.Fatalf("NewPlainCodec: %v", err)
	}

	// Drive rapid sequential PING frames (serialized per sequence order) plus
	// concurrent touch calls over > 3x idleTimeout to verify the session stays
	// alive under active traffic with zero timer races.
	sess := mgr.lookup(sessionID)
	if sess == nil {
		t.Fatal("expected live session")
	}
	stopTouch := make(chan struct{})
	var touchWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		touchWG.Add(1)
		go func() {
			defer touchWG.Done()
			for {
				select {
				case <-stopTouch:
					return
				default:
					sess.touch()
					time.Sleep(2 * time.Millisecond)
				}
			}
		}()
	}

	deadline := time.Now().Add(120 * time.Millisecond)
	for time.Now().Before(deadline) {
		wire, encErr := clientCodec.Encode(&tunnelproto.Frame{
			Type:      tunnelproto.FramePing,
			Direction: tunnelproto.DirectionClientToWorker,
		})
		if encErr != nil {
			t.Fatalf("Encode PING: %v", encErr)
		}
		if err := mgr.Handle(context.Background(), &platformv1.WorkerTunnelCommand{
			SessionId: sessionID,
			Kind:      KindFrame,
			Frame:     wire,
		}, out.emit); err != nil {
			t.Fatalf("Handle FRAME: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stopTouch)
	touchWG.Wait()

	if mgr.ActiveSessions() != 1 {
		t.Fatalf("session terminated prematurely while active; active=%d", mgr.ActiveSessions())
	}

	// Once traffic stops, the idle watchdog must terminate cleanly with IDLE_TIMEOUT.
	msg := out.waitForKind(t, KindError)
	if msg.ErrorCode != CodeIdleTimeout {
		t.Fatalf("error code = %q, want %q", msg.ErrorCode, CodeIdleTimeout)
	}
	waitDeadline := time.Now().Add(2 * time.Second)
	for mgr.ActiveSessions() != 0 && time.Now().Before(waitDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("idle session was not removed: %d", mgr.ActiveSessions())
	}
}

func TestMalformedAndOutOfOrderFrames(t *testing.T) {
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)

	for _, tc := range []struct {
		name     string
		frame    func(t *testing.T, id string) []byte
		wantCode string
	}{
		{
			name: "malformed short frame",
			frame: func(_ *testing.T, _ string) []byte {
				return []byte{1, 2, 3}
			},
			wantCode: CodeProtocolError,
		},
		{
			name: "out of order frame seq 2 before seq 1",
			frame: func(t *testing.T, id string) []byte {
				c, _ := tunnelproto.NewPlainCodec(id)
				_, _ = c.Encode(&tunnelproto.Frame{Type: tunnelproto.FramePing, Direction: tunnelproto.DirectionClientToWorker})
				f2, err := c.Encode(&tunnelproto.Frame{Type: tunnelproto.FramePing, Direction: tunnelproto.DirectionClientToWorker})
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				return f2
			},
			wantCode: CodeOutOfOrder,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, err := NewManager(Options{Client: client, DialTarget: noopDialer})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.CloseAll()

			id := "s-bad"
			out := newOutputCollector()
			if err := mgr.Handle(context.Background(), validOpenCmd(id), out.emit); err != nil {
				t.Fatalf("OPEN: %v", err)
			}
			if err := mgr.Handle(context.Background(), &platformv1.WorkerTunnelCommand{
				SessionId: id,
				Kind:      KindFrame,
				Frame:     tc.frame(t, id),
			}, out.emit); err != nil {
				t.Fatalf("FRAME must return nil, got %v", err)
			}
			msg := out.waitForKind(t, KindError)
			if msg.ErrorCode != tc.wantCode {
				t.Fatalf("error code = %q, want %q", msg.ErrorCode, tc.wantCode)
			}
			if mgr.ActiveSessions() != 0 {
				t.Fatalf("session not closed after bad frame: %d", mgr.ActiveSessions())
			}
		})
	}
}

func TestDialFailureResetsStreamWithoutKillingSession(t *testing.T) {
	dep, rs, pod := validObjects()
	client := fake.NewClientset(dep, rs, pod)
	mgr, err := NewManager(Options{
		Client: client,
		DialTarget: func(context.Context, string, string, int32) (io.ReadWriteCloser, error) {
			return nil, errors.New("connection refused")
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.CloseAll()

	const sessionID = "s-dial-fail"
	ctx := context.Background()
	var clientMux *tunnelproto.Mux
	muxReady := make(chan struct{})
	out := newOutputCollector()
	emit := func(m *platformv1.WorkerTunnelOutput) error {
		_ = out.emit(m)
		if m.Kind == KindFrame {
			<-muxReady
			return clientMux.Receive(m.Frame)
		}
		return nil
	}
	codec, _ := tunnelproto.NewPlainCodec(sessionID)
	clientMux, err = tunnelproto.NewMux(tunnelproto.MuxConfig{
		Codec:     codec,
		Direction: tunnelproto.DirectionClientToWorker,
		Send: func(frame []byte) error {
			return mgr.Handle(ctx, &platformv1.WorkerTunnelCommand{
				SessionId: sessionID,
				Kind:      KindFrame,
				Frame:     frame,
			}, emit)
		},
	})
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}
	close(muxReady)

	if err := mgr.Handle(ctx, validOpenCmd(sessionID), emit); err != nil {
		t.Fatalf("OPEN: %v", err)
	}
	out.waitForKind(t, KindOpened)

	s, err := clientMux.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if _, err := s.Read(make([]byte, 8)); !errors.Is(err, tunnelproto.ErrStreamReset) {
		t.Fatalf("expected ErrStreamReset on dial failure, got %v", err)
	}
	if mgr.ActiveSessions() != 1 {
		t.Fatalf("session must stay alive on single-stream dial failure, got %d", mgr.ActiveSessions())
	}
}

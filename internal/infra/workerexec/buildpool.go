// Multi-node BuildKit pool for concurrent host builds: Discovery lists the
// yumme-buildkit DaemonSet pods, joins them with their Kubernetes nodes'
// allocatable resources, labels, taints, and annotations, and derives one
// build-slot capacity per node. Acquire implements cache-aware sticky
// routing: a build prefers the node it used last (layer cache affinity),
// then the consistent-hash primary, and only spills over to the
// least-utilized node when neither has a free slot. Workers without any
// Ready DaemonSet pod degrade gracefully to the single static BuildKit
// endpoint from the installation configuration.
package workerexec

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// BuildkitNamespace is the namespace where the yumme-buildkit DaemonSet
	// runs; discovery never reads pods outside it.
	BuildkitNamespace = "yumme-system"
	// BuildkitPodLabelSelector selects the yumme-buildkit DaemonSet pods.
	BuildkitPodLabelSelector = "app.kubernetes.io/name=yumme-buildkit"
	// buildkitPort is the BuildKit daemon port inside each DaemonSet pod.
	buildkitPort = "1234"
	// buildPoolRefreshTTL bounds how often Acquire re-queries the Kubernetes
	// API for backend changes; the heartbeat's explicit Refresh always queries.
	buildPoolRefreshTTL = 10 * time.Second
)

// BuildBackend is one discovered (or fallback) BuildKit endpoint with its
// current slot usage. Capacity comes from the node's effective build
// concurrency; Active counts in-flight Acquire slots. Arch is the node's CPU
// architecture ("amd64"/"arm64"), used for strict multi-arch build routing.
type BuildBackend struct {
	NodeName string
	Addr     string
	Arch     string
	// NodeUID is the Kubernetes node UID of the discovered backend node; it
	// binds every destructive single-machine decision (cache pruning) to the
	// exact cluster node the control plane saw. Empty on the static fallback
	// backend and on discovered pods whose node row was missing at discovery
	// time — both are refused for single-machine pruning.
	NodeUID  string
	Capacity int
	Active   int
	Ready    bool
	// isFallback marks the single static endpoint backend (never discovered
	// from a DaemonSet pod); unexported on purpose — routing policy only.
	isFallback bool
}

// IsFallback reports whether this backend is the single static endpoint from
// the installation configuration instead of a DaemonSet-discovered node
// daemon. Static endpoints carry no verifiable node UID binding, so callers
// must refuse them for per-node destructive operations.
func (b BuildBackend) IsFallback() bool { return b.isFallback }

// BuildPoolOptions carries everything the pool needs from the worker
// assembly; nothing is read from the environment.
type BuildPoolOptions struct {
	// Client performs the Kubernetes discovery reads. A nil client degrades
	// to the single static fallback endpoint (capacity from ManualConcurrency
	// or 1).
	Client kubernetes.Interface
	// Namespace defaults to BuildkitNamespace ("yumme-system").
	Namespace string
	// FallbackAddr is the static BuildKit endpoint (options.BuildKitAddr);
	// used whenever no Ready DaemonSet pod exists.
	FallbackAddr string
	// DefaultNodeName names the fallback backend (the worker's own node or
	// the cluster placeholder).
	DefaultNodeName string
	// ManualConcurrency is the --build-concurrency flag: >0 pins the total
	// pool capacity in fallback mode and caps it in DaemonSet mode. 0 = auto.
	ManualConcurrency int
}

// BuildPool tracks Ready BuildKit backends and hands out per-build slots.
// Kubernetes reads happen outside the routing mutex; the snapshot swap is
// atomic, and a failed discovery keeps the previous snapshot. Safe for
// concurrent use.
type BuildPool struct {
	options BuildPoolOptions

	refreshMu sync.Mutex
	mu        sync.Mutex
	// notify broadcasts slot availability: waiters hold the channel snapshot
	// and wake when release() or a snapshot swap closes it.
	notify   chan struct{}
	backends map[string]*BuildBackend
	// activeByNode is the single source of truth for in-flight build slots per
	// node, so Refresh() snapshot swaps can never orphan a release() callback.
	activeByNode     map[string]int
	lastBackendByApp map[string]string
	lastRefresh      time.Time
	// lastRefreshOK records whether the last Refresh finished with a
	// successful discovery; a stale snapshot kept after a failed discovery
	// still serves Acquire routing but must fail closed for destructive
	// per-node operations that need a verified-fresh NodeUID binding.
	lastRefreshOK bool
}

// NewBuildPool assembles a pool; it starts empty and refreshes lazily on the
// first Acquire or heartbeat.
func NewBuildPool(options BuildPoolOptions) *BuildPool {
	if options.Namespace == "" {
		options.Namespace = BuildkitNamespace
	}
	return &BuildPool{
		options:          options,
		notify:           make(chan struct{}),
		backends:         map[string]*BuildBackend{},
		activeByNode:     map[string]int{},
		lastBackendByApp: map[string]string{},
	}
}

// Refresh re-discovers BuildKit backends. It is serialized (no concurrent
// duplicate discovery), never blocks the routing mutex on Kubernetes reads,
// and keeps the last snapshot when discovery fails so transient API errors
// never strand running builds. Safe for concurrent use.
func (p *BuildPool) Refresh(ctx context.Context) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	backends, ok := p.discover(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case ok:
		p.applySnapshotLocked(backends)
	case len(p.backends) == 0:
		// No prior snapshot and discovery failed: degrade to the single
		// static endpoint so builds keep flowing.
		p.applySnapshotLocked([]BuildBackend{newFallbackBackend(p.options, 1)})
	}
	p.lastRefresh = time.Now()
	p.lastRefreshOK = ok
}

// Acquire reserves one build slot on a backend chosen by cache-aware sticky
// routing and returns its buildctl address plus the node name. The returned
// release function is idempotent and wakes waiters when a slot frees. When
// every Ready backend is full, Acquire blocks until a release, a snapshot
// change, or ctx cancellation.
func (p *BuildPool) Acquire(ctx context.Context, appID string) (addr, nodeName string, release func(), err error) {
	return p.AcquireForPlatform(ctx, appID, "")
}

// AcquireForPlatform reserves one build slot like Acquire, but when any Ready
// backend serves the target platform's architecture, candidates are strictly
// restricted to that architecture: linux/arm64 builds only land on arm64
// BuildKit nodes and linux/amd64 builds only on amd64 nodes. An empty (or
// unsupported) targetPlatform keeps the legacy arch-agnostic routing. When a
// platform is requested and the cluster runs discovered DaemonSet backends
// but none matches its architecture, the call fails fast with a non-retryable
// error instead of blocking forever; the static fallback endpoint is exempt
// (single-node workers have exactly one daemon of a fixed architecture).
func (p *BuildPool) AcquireForPlatform(ctx context.Context, appID, targetPlatform string) (addr, nodeName string, release func(), err error) {
	if appID == "" {
		return "", "", nil, errors.New("workerexec: 构建 pool 需要应用标识")
	}
	wantArch := ""
	if targetPlatform != "" {
		_, arch, ok := platform.Parse(targetPlatform)
		if !ok {
			return "", "", nil, fmt.Errorf("workerexec: 不支持的构建平台 %q", targetPlatform)
		}
		wantArch = arch
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", "", nil, err
		}
		p.ensureFresh(ctx)
		p.mu.Lock()
		backend := p.pickLocked(appID, wantArch)
		if backend == nil {
			// Fail fast when a strict arch request can never be satisfied by the
			// discovered backends; blocking forever would strand the build.
			if wantArch != "" && p.hasDaemonSetBackendsLocked() && !p.hasReadyArchLocked(wantArch) {
				p.mu.Unlock()
				return "", "", nil, fmt.Errorf("workerexec: 集群中没有匹配 %s 架构的就绪 BuildKit 构建节点", targetPlatform)
			}
			notify := p.notify
			p.mu.Unlock()
			select {
			case <-notify:
			case <-ctx.Done():
				return "", "", nil, ctx.Err()
			}
			continue
		}
		acquiredAddr := backend.Addr
		acquiredNode := backend.NodeName
		p.activeByNode[acquiredNode]++
		backend.Active = p.activeByNode[acquiredNode]
		p.lastBackendByApp[appID] = acquiredNode
		p.mu.Unlock()
		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				if n := p.activeByNode[acquiredNode]; n > 1 {
					p.activeByNode[acquiredNode] = n - 1
				} else {
					delete(p.activeByNode, acquiredNode)
				}
				if current := p.backends[acquiredNode]; current != nil {
					current.Active = p.activeByNode[acquiredNode]
				}
				p.broadcastLocked()
				p.mu.Unlock()
			})
		}
		return acquiredAddr, acquiredNode, release, nil
	}
}

// ReportedBuildCapacity sums Capacity across Ready backends: the worker's
// total concurrent build slots. Fallback mode reports at least 1; a cluster
// with build nodes explicitly disabled (all NONE role, no fallback) reports 0.
func (p *BuildPool) ReportedBuildCapacity() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	for _, backend := range p.backends {
		if backend.Ready {
			total += backend.Capacity
		}
	}
	return total
}

// ActiveByNode returns the live active-build count per Kubernetes node name;
// nodes without in-flight builds are omitted.
func (p *BuildPool) ActiveByNode() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	active := make(map[string]int, len(p.activeByNode))
	for name, count := range p.activeByNode {
		if count > 0 {
			active[name] = count
		}
	}
	return active
}

// ReadyBackends returns a fresh snapshot of Ready BuildKit backends in
// sorted NodeName order. Administrative flows (BuildKit cache pruning) call
// it instead of re-implementing discovery: Refresh first keeps the snapshot
// current, then the Ready entries are copied under the routing mutex so the
// caller can iterate them without holding any pool locks. Safe for
// concurrent use.
func (p *BuildPool) ReadyBackends(ctx context.Context) []BuildBackend {
	p.Refresh(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readySnapshotLocked()
}

// ReadyBackendsFresh refreshes the snapshot like ReadyBackends and additionally
// reports whether that snapshot comes from a successful discovery. Destructive
// per-node operations (BuildKit cache pruning) must refuse the result when
// fresh=false: a snapshot kept from before a failed discovery carries stale
// NodeUID bindings that could target a same-name node replacement. Safe for
// concurrent use.
func (p *BuildPool) ReadyBackendsFresh(ctx context.Context) ([]BuildBackend, bool) {
	p.Refresh(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readySnapshotLocked(), p.lastRefreshOK
}

// readySnapshotLocked copies the Ready backends in sorted node-name order;
// callers must hold p.mu.
func (p *BuildPool) readySnapshotLocked() []BuildBackend {
	ready := p.readyBackendsLocked()
	snapshot := make([]BuildBackend, 0, len(ready))
	for _, backend := range ready {
		snapshot = append(snapshot, *backend)
	}
	return snapshot
}

// ensureFresh lazily refreshes the snapshot under a TTL so Acquire never
// hammers the Kubernetes API, and never blocks the caller's mutex during the
// round trip.
func (p *BuildPool) ensureFresh(ctx context.Context) {
	p.mu.Lock()
	fresh := !p.lastRefresh.IsZero() && time.Since(p.lastRefresh) < buildPoolRefreshTTL
	p.mu.Unlock()
	if fresh || ctx.Err() != nil {
		return
	}
	p.Refresh(ctx)
}

// pickLocked selects a backend with a free slot by priority:
//  1. the app's last-used backend when it still has a free slot (layer cache
//     affinity), then
//  2. the consistent-hash primary for the app (rendezvous hashing), then
//  3. the least-utilized backend with a free slot (fair spill-over).
//
// wantArch applies strict multi-arch routing: when at least one Ready backend
// serves the requested architecture, the whole candidate set is restricted to
// that architecture (sticky affinity included) so builds never land on a
// daemon of the wrong architecture. When no backend matches, the full
// candidate set applies and the caller decides between waiting and the
// non-retryable arch-mismatch error (the static fallback endpoint stays
// usable regardless of the requested architecture).
func (p *BuildPool) pickLocked(appID, wantArch string) *BuildBackend {
	if len(p.backends) == 0 {
		return nil
	}
	ready := p.readyBackendsLocked()
	if wantArch != "" {
		filtered := make([]*BuildBackend, 0, len(ready))
		for _, backend := range ready {
			if backend.Arch == wantArch {
				filtered = append(filtered, backend)
			}
		}
		switch {
		case len(filtered) > 0:
			// Strict multi-arch routing: candidates are restricted to the
			// requested architecture (sticky affinity included) so builds never
			// land on a daemon of the wrong architecture.
			ready = filtered
		case p.hasDaemonSetBackendsLocked():
			// Discovered backends exist but none matches: return nil so the
			// caller fails fast instead of silently serving a wrong-arch daemon.
			return nil
		default:
			// Static fallback only: single-node workers have exactly one daemon
			// of a fixed arch; serve it regardless of the requested platform.
		}
	}
	if len(ready) == 0 {
		return nil
	}
	if name, ok := p.lastBackendByApp[appID]; ok {
		for _, backend := range ready {
			if backend.NodeName == name && backend.Capacity > 0 && backend.Active < backend.Capacity {
				return backend
			}
		}
	}
	var primary *BuildBackend
	var best uint64
	for _, backend := range ready {
		if backend.Capacity <= 0 {
			continue
		}
		if score := rendezvousScore(appID, backend.NodeName); primary == nil || score > best {
			primary, best = backend, score
		}
	}
	if primary != nil && primary.Active < primary.Capacity {
		return primary
	}
	var chosen *BuildBackend
	for _, backend := range ready {
		if backend.Capacity <= 0 || backend.Active >= backend.Capacity {
			continue
		}
		if chosen == nil || lessUtilized(backend, chosen) {
			chosen = backend
		}
	}
	return chosen
}

// hasDaemonSetBackendsLocked reports whether the snapshot contains at least
// one Ready DaemonSet-discovered backend (as opposed to only the static
// fallback endpoint).
func (p *BuildPool) hasDaemonSetBackendsLocked() bool {
	for _, backend := range p.backends {
		if backend.Ready && !backend.isFallback {
			return true
		}
	}
	return false
}

// hasReadyArchLocked reports whether at least one Ready backend serves the
// given architecture ("amd64"/"arm64").
func (p *BuildPool) hasReadyArchLocked(arch string) bool {
	for _, backend := range p.backends {
		if backend.Ready && backend.Arch == arch {
			return true
		}
	}
	return false
}

// readyBackendsLocked lists Ready backends in stable (node-name) order.
func (p *BuildPool) readyBackendsLocked() []*BuildBackend {
	ready := make([]*BuildBackend, 0, len(p.backends))
	for _, backend := range p.backends {
		if backend.Ready {
			ready = append(ready, backend)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].NodeName < ready[j].NodeName })
	return ready
}

// applySnapshotLocked atomically swaps in a new snapshot, carrying in-flight
// Active counts from activeByNode across refreshes, pruning app affinity for
// backends that disappeared, and waking blocked waiters so they re-evaluate
// against the new snapshot.
func (p *BuildPool) applySnapshotLocked(backends []BuildBackend) {
	snapshot := make(map[string]*BuildBackend, len(backends))
	for i := range backends {
		backend := backends[i]
		backend.Active = p.activeByNode[backend.NodeName]
		snapshot[backend.NodeName] = &backend
	}
	p.backends = snapshot
	for app, node := range p.lastBackendByApp {
		if _, ok := snapshot[node]; !ok {
			delete(p.lastBackendByApp, app)
		}
	}
	p.broadcastLocked()
}

// broadcastLocked wakes every waiter blocked on slot availability.
func (p *BuildPool) broadcastLocked() {
	close(p.notify)
	p.notify = make(chan struct{})
}

// discover lists the DaemonSet pods and joins them with node facts. It
// returns ok=false only when the pod list itself fails (the caller then keeps
// the previous snapshot); zero Ready pods yield the single fallback backend.
func (p *BuildPool) discover(ctx context.Context) ([]BuildBackend, bool) {
	if p.options.Client == nil {
		return []BuildBackend{newFallbackBackend(p.options, p.fallbackCapacity(ctx, nil))}, true
	}
	pods, err := p.options.Client.CoreV1().Pods(p.options.Namespace).List(ctx, metav1.ListOptions{LabelSelector: BuildkitPodLabelSelector})
	if err != nil {
		return nil, false
	}
	var ready []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == "" || pod.Status.PodIP == "" || !podReady(pod) {
			continue
		}
		ready = append(ready, *pod)
	}
	if len(ready) == 0 {
		// Admins disable building cluster-wide by setting the build-node role to
		// NONE on every node (removing yumme.dev/build-node=true): with zero
		// build-labeled nodes in a populated cluster, report zero capacity
		// instead of pretending the static fallback endpoint can host builds.
		nodes, err := p.options.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err == nil && len(nodes.Items) > 0 && !anyBuildNode(nodes.Items) {
			return []BuildBackend{}, true
		}
		return []BuildBackend{newFallbackBackend(p.options, p.fallbackCapacity(ctx, p.options.Client))}, true
	}
	nodes, err := p.options.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		// Fail closed once Ready pods exist: without the node list we cannot
		// bind NodeUID to the backends, and a nil-UID backend must never reach
		// destructive per-node operations. The caller keeps the previous
		// snapshot and flags the refresh as failed (ReadyBackendsFresh).
		return nil, false
	}
	nodeByName := make(map[string]corev1.Node, len(nodes.Items))
	for i := range nodes.Items {
		nodeByName[nodes.Items[i].Name] = nodes.Items[i]
	}
	byNode := make(map[string]int, len(ready))
	backends := make([]BuildBackend, 0, len(ready))
	for i := range ready {
		pod := &ready[i]
		capacity := 1
		arch := ""
		var nodeUID string
		if node, found := nodeByName[pod.Spec.NodeName]; found {
			_, _, _, capacity = ParseNodeBuildConfig(node)
			nodeUID = string(node.UID)
			// Multi-arch routing facts: prefer the stable well-known label,
			// then the node's reported architecture, then this worker's own arch
			// when the API omits both.
			arch = node.Labels["kubernetes.io/arch"]
			if arch == "" {
				arch = node.Status.NodeInfo.Architecture
			}
		}
		if arch == "" {
			arch = runtime.GOARCH
		}
		// Multiple pods per node (DaemonSet rollout overlap) must not stack
		// capacity on one backend or the node ends up 2x oversubscribed; the
		// first Ready pod wins the endpoint address and the node keeps its
		// single effective capacity (the max across the overlapping pods).
		if idx, ok := byNode[pod.Spec.NodeName]; ok {
			if capacity > backends[idx].Capacity {
				backends[idx].Capacity = capacity
			}
			continue
		}
		byNode[pod.Spec.NodeName] = len(backends)
		backends = append(backends, BuildBackend{
			NodeName: pod.Spec.NodeName,
			Addr:     "tcp://" + net.JoinHostPort(pod.Status.PodIP, buildkitPort),
			NodeUID:  nodeUID,
			Arch:     arch,
			Capacity: capacity,
			Ready:    true,
		})
	}
	sort.Slice(backends, func(i, j int) bool { return backends[i].NodeName < backends[j].NodeName })
	// --build-concurrency caps the total concurrency across all DaemonSet
	// backends deterministically (sorted node order), keeping as much
	// per-node capacity as the cap allows.
	if manual := p.options.ManualConcurrency; manual > 0 {
		remaining := manual
		for i := range backends {
			if remaining <= 0 {
				backends[i].Capacity = 0
				continue
			}
			if backends[i].Capacity > remaining {
				backends[i].Capacity = remaining
			}
			remaining -= backends[i].Capacity
		}
	}
	return backends, true
}

// fallbackCapacity derives the static endpoint's capacity: the manual flag
// wins, else the auto-derived value from the worker's own (or the first
// listed) node, else 1.
func (p *BuildPool) fallbackCapacity(ctx context.Context, client kubernetes.Interface) int {
	if p.options.ManualConcurrency > 0 {
		return p.options.ManualConcurrency
	}
	if client == nil {
		return 1
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 {
		return 1
	}
	for i := range nodes.Items {
		if nodes.Items[i].Name == p.options.DefaultNodeName {
			_, recommended, _, _ := ParseNodeBuildConfig(nodes.Items[i])
			return recommended
		}
	}
	_, recommended, _, _ := ParseNodeBuildConfig(nodes.Items[0])
	return recommended
}

// newFallbackBackend builds the single static backend used when no Ready
// DaemonSet pod exists. Its architecture is this worker's own: single-node
// workers run exactly one node-level BuildKit daemon of a fixed architecture.
func newFallbackBackend(options BuildPoolOptions, capacity int) BuildBackend {
	if capacity < 1 {
		capacity = 1
	}
	return BuildBackend{NodeName: options.DefaultNodeName, Addr: options.FallbackAddr, Arch: runtime.GOARCH, Capacity: capacity, Ready: true, isFallback: true}
}

// anyBuildNode reports whether at least one cluster node is labeled as
// build-capable (yumme.dev/build-node=true). An empty or unlabeled node list
// keeps the legacy fallback behavior.
func anyBuildNode(nodes []corev1.Node) bool {
	for i := range nodes {
		if nodes[i].Labels[buildconcurrency.LabelBuildNode] == buildconcurrency.LabelBuildNodeValue {
			return true
		}
	}
	return false
}

// podReady reports the standard PodReady condition; pods already terminating
// (DeletionTimestamp set) never count as build capacity.
func podReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == corev1.PodReady {
			return pod.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

// rendezvousScore is the max-weight rendezvous hash score of one (app, node)
// pair: the same app deterministically prefers the same node while the node
// set is unchanged, preserving BuildKit layer cache affinity.
func rendezvousScore(appID, nodeName string) uint64 {
	hash := fnv.New64a()
	hash.Write([]byte(appID))
	hash.Write([]byte{':'})
	hash.Write([]byte(nodeName))
	return hash.Sum64()
}

// lessUtilized orders backends by utilization ratio, then active count, then
// node name, so spill-over spreads builds fairly and deterministically.
func lessUtilized(a, b *BuildBackend) bool {
	if ratioA, ratioB := float64(a.Active)/float64(a.Capacity), float64(b.Active)/float64(b.Capacity); ratioA != ratioB {
		return ratioA < ratioB
	}
	if a.Active != b.Active {
		return a.Active < b.Active
	}
	return a.NodeName < b.NodeName
}

// manualConcurrencyBounds reports whether value fits the --build-concurrency
// flag domain (0 = auto, 1..MaxManualConcurrency).
func manualConcurrencyBounds(value int) bool {
	return value >= 0 && value <= buildconcurrency.MaxManualConcurrency
}
